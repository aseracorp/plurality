package ai

import (
	"context"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// deviceProbeToolName is the tool a liveness probe runs. It is a device shell,
// because the probe's question is exactly "can this app spawn a process and
// POST a result back" — which is what a wedged isolate stops being able to do.
const deviceProbeToolName = "shell_client__exec"

// deviceProbeTimeout bounds the probe. Short on purpose: it is a ping, not a
// command, and the turn should learn the truth in seconds rather than paying
// the full dispatch budget (deviceToolTimeout, 180s) to find out.
const deviceProbeTimeout = 20 * time.Second

// deviceProbeArguments is the probe's tool arguments: one echo. No side
// effects, no writes, no network share — safe to send unattended to a device
// the server is about to declare dead.
const deviceProbeArguments = `{"command":"echo plurality-device-probe","operation":"exec"}`

// deviceProbePolicy reports whether a client-tool call this loop is about to
// fast-fail should first be answered by a liveness probe over the device
// channel.
//
// The case it fixes (production 2026-12-07, conversation e4e93ea594c801b3): the
// chat is locked to the desktop app (client_lock NB03) and that app holds the
// live device claim, but no conversation SSE stream is attached — the user reads
// the thread in a window that does not stream, or the stream dropped. The
// reachability check passes (a live claim exists), the memo fires, and every
// call answers "the device did not answer its previous call". The app was
// online and refreshing its claim every ~30s the whole time: it had been
// abandoned mid-batch by a watchdog, and nothing ever asked it a question
// again. The agent spent 30 minutes concluding its own device was dead, and the
// user was told to restart an app that was working.
//
// Probing is right here and nowhere else:
//   - advertised + live claim: a device CAN answer;
//   - no conversation client: nothing is parked, no approval prompt is pending,
//     so there is no path to displace and no viewer to confuse;
//   - locked to the claiming client: the app that owns this conversation's tool
//     execution is the app being probed. An unlocked chat has no owner to ping,
//     and a chat locked to a DIFFERENT client than the claim belongs to that
//     client's device — probing the claim's device there answers a question
//     nobody asked;
//   - "ask" mode: needs a human click, and a probe would execute a tool the
//     user configured to require one.
//
// memoArmed is the trigger. Outside the memo window the call is dispatched
// normally, which is already a probe of sorts; inside it, this is the difference
// between "the device is dead" and a two-second check of whether it is.
func deviceProbePolicy(advertised, hasConversationClient, askMode, lockedToClaim, memoArmed bool) bool {
	if !advertised || askMode || !lockedToClaim {
		return false
	}
	// The streaming path needs the probe too (production 2026-12-11, this
	// thread): the app streams the chat, ONE device call wedges its isolate,
	// the watchdog arms the memo, and every later call dispatches into the
	// same wedge - 90s stall + a provider round-trip per iteration, with no
	// probe, because !hasConversationClient excluded the streaming path from
	// the memo check entirely. A chat streaming from the CLAIMING app is the
	// same app: when the memo is armed, ping it before paying the stall.
	_ = hasConversationClient
	return memoArmed
}

// conversationLockedToClient reports whether a conversation's client-tool lock
// belongs to clientID. An unowned conversation (no lock) is locked to nobody,
// including an empty clientID.
func conversationLockedToClient(conv *utils.Conversation, clientID string) bool {
	if conv == nil || clientID == "" {
		return false
	}
	lock := conv.ModelSelected.ClientLock
	return lock != nil && lock.ID == clientID
}

// probeDeviceChannel asks the user's claiming app one bounded, side-effect-free
// question and reports whether it answered.
//
// It is deliberately NOT persisted as a tool row: a tool message whose call id
// has no matching assistant tool_calls entry would be sent to the provider on
// the next turn and rejected. The tool_use / tool_result pair is broadcast so
// viewers see the probe and its chip closes, and the history stays
// provider-valid.
//
// An answered probe clears the unresponsive memo — for this conversation and
// for the user's device generally, because one app is one isolate — so the next
// real call is dispatched instead of fast-failed. A probe that is not answered
// leaves the memo armed and costs 20s, not 180s.
func (ar *ActiveRequest) probeDeviceChannel(ctx context.Context, conversation *utils.Conversation) bool {
	claim := DeviceRegistry.ClaimForUser(ar.UserID)
	if claim == nil || claim.ClientID == "" {
		return false
	}
	if !DeviceRegistry.ClaimedTool(deviceProbeToolName, ar.UserID) {
		// The claiming app cannot run a shell unattended (a web tab, a phone, a
		// desktop with the tool off). Nothing to probe; keep the fast-fail.
		return false
	}

	tc := utils.ToolCall{
		ID:   "probe_" + utils.GenerateRandomString(12),
		Type: "function",
		Function: utils.FunctionCall{
			Name:      deviceProbeToolName,
			Arguments: deviceProbeArguments,
		},
	}

	requestID := utils.GenerateRandomString(16)
	results, cleanup := DeviceRegistry.RegisterPending(requestID, ar.UserID, ar.ConversationID, tc.ID, tc.Function.Name, deviceProbeTimeout)
	defer cleanup()
	// Same in-flight guard as a real dispatch, so the probe's tool_use cannot be
	// answered by a viewer echoing a refusal.
	ar.markDeviceDispatched(tc.ID)
	defer ar.clearDeviceDispatched(tc.ID)

	enrichToolCallMetadata(&tc)
	ar.Broadcast(SSEEvent{
		Type:             "tool_use",
		ToolCall:         &tc,
		IsServer:         false,
		DeviceDispatched: true,
		ConversationID:   ar.ConversationID,
	})
	ar.BroadcastStatus("tool_use", tc.Function.Name)

	if !StatusRegistry.BroadcastToClient(ar.UserID, claim.ClientID, StatusEvent{
		ConversationID: ar.ConversationID,
		State:          string(ar.State),
		Type:           DeviceToolRequestType,
		RequestID:      requestID,
		DeviceTool: &DeviceToolRequest{
			ConversationID: ar.ConversationID,
			ToolCallID:     tc.ID,
			Name:           tc.Function.Name,
			Arguments:      deviceProbeArguments,
			TimeoutSeconds: int(deviceProbeTimeout / time.Second),
			Source:         deviceToolSource(conversation),
		},
	}) {
		// The claim's socket is gone; nobody can answer.
		return false
	}

	timer := time.NewTimer(deviceProbeTimeout)
	defer timer.Stop()

	var outcome string
	answered := false
	select {
	case res := <-results:
		// The app answered: its isolate is not parked. Drop the memo so this
		// batch's calls — and every later run of this user — are dispatched.
		answered = true
		clientToolTimeouts.clear(ar.ConversationID, ar.UserID)
		outcome = "device answered the probe: " + firstLine(combineDeviceToolResult(res.Result, res.Err))
		utils.Log("[LLMLoop] device probe answered for %s on client %s — device is live, memo cleared (%s)",
			ar.ConversationID, claim.ClientID, firstLine(combineDeviceToolResult(res.Result, res.Err)))
	case <-timer.C:
		outcome = "device did not answer the probe within " + deviceProbeTimeout.String()
		utils.Log("[LLMLoop] device probe unanswered for %s on client %s after %v — device stays marked unresponsive",
			ar.ConversationID, claim.ClientID, deviceProbeTimeout)
	case <-ctx.Done():
		outcome = "probe cancelled"
	case <-ar.Ctx.Done():
		outcome = "probe cancelled"
	}

	// Close the chip the tool_use above opened. Transient on purpose: the probe
	// is not a provider-visible tool call, so nothing is persisted, and a viewer
	// that never saw the result renders a call that goes on forever.
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     tc.ID,
		ToolName:       tc.Function.Name,
		ToolResult:     outcome,
		IsServer:       false,
		ConversationID: ar.ConversationID,
	})
	return answered
}
