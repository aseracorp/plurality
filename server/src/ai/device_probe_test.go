package ai

import (
	"context"
	"testing"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// The chat-path bug this fixes (production 2026-12-07, conversation
// e4e93ea594c801b3): the thread is locked to the desktop app (client_lock
// NB03) and that app holds the live device claim, but no conversation SSE
// stream is attached. One watchdog fires, the memo arms, and every later
// device call answers "the device did not answer its previous call" — while
// the app is online, refreshing its claim every ~30s, and perfectly able to
// run a command. Nothing in the loop ever asked it. The agent burned 30
// minutes concluding its own device was dead.

func TestDeviceProbePolicy(t *testing.T) {
	cases := []struct {
		name                string
		advertised          bool
		hasConversationConn bool
		askMode             bool
		lockedToClaim       bool
		memoArmed           bool
		want                bool
	}{
		// The bug: advertised, no stream, locked to the claiming app, memo armed.
		{"locked chat with armed memo probes", true, false, false, true, true, true},
		// Outside the memo window the call is dispatched normally — no ping.
		{"memo not armed: nothing to rescue", true, false, false, true, false, false},
		// The streaming path is the common one (the app streams the chat it
		// locks). One wedged call armed the memo, and dispatching the next
		// one into the wedge costs 90s + a provider round-trip; the probe
		// costs 20s and clears the memo when the app is alive.
		{"stream attached + armed memo: probe", true, true, false, true, true, true},
		// ask mode needs a human click; a probe would execute it unattended.
		{"ask mode: never probe", true, false, true, true, true, false},
		// The claim's app is not the conversation's owner: pinging it answers a
		// question nobody asked.
		{"not locked to the claim: no probe", true, false, false, false, true, false},
		// Nothing can run a shell, so there is nothing to ping.
		{"tool not advertised: no probe", false, false, false, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deviceProbePolicy(tc.advertised, tc.hasConversationConn, tc.askMode, tc.lockedToClaim, tc.memoArmed)
			if got != tc.want {
				t.Fatalf("deviceProbePolicy(adv=%v, conv=%v, ask=%v, locked=%v, memo=%v) = %v, want %v",
					tc.advertised, tc.hasConversationConn, tc.askMode, tc.lockedToClaim, tc.memoArmed, got, tc.want)
			}
		})
	}
}

func TestConversationLockedToClient(t *testing.T) {
	locked := &utils.Conversation{ModelSelected: utils.ModelSelected{
		ClientLock: &utils.ClientLock{ID: "NB03", Label: "NB03"},
	}}
	if !conversationLockedToClient(locked, "NB03") {
		t.Fatal("a conversation locked to NB03 is locked to NB03")
	}
	if conversationLockedToClient(locked, "web-tab") {
		t.Fatal("a conversation locked to NB03 is not locked to another client")
	}
	unlocked := &utils.Conversation{}
	if conversationLockedToClient(unlocked, "NB03") {
		t.Fatal("an unowned conversation is locked to nobody")
	}
	if conversationLockedToClient(locked, "") {
		t.Fatal("an empty client id matches nobody, not even a locked conversation")
	}
	if conversationLockedToClient(nil, "NB03") {
		t.Fatal("no conversation is locked to nobody")
	}
}

// An answered probe clears the memo and costs nothing else: the probe is not
// persisted, because a tool row without a matching assistant tool_calls entry
// would be sent to the provider and rejected.
func TestProbeDeviceChannelAnswerClearsMemo(t *testing.T) {
	dev, stat := withCleanRegistries(t)

	w := &syncWriter{}
	app := fakeApp(t, stat, "u1", "nb03", w)
	defer stat.Remove(app)
	dev.Claim("u1", "nb03", app.ConnID, "", []utils.FunctionToolsRequest{{Name: "shell_client__exec"}}, time.Minute)

	ctx := context.WithValue(context.Background(), "userID", "u1")
	conv := newTestConv("u1", "conv-probe", shellCall())
	conv.ModelSelected.ClientLock = &utils.ClientLock{ID: "nb03", Label: "NB03"}
	clientToolTimeouts.note("conv-probe", "u1")

	ar := NewActiveRequest("conv-probe", "u1", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()

	// A simulated device that answers the probe frame.
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(3 * time.Second)
		seen := 0
		for time.Now().Before(deadline) {
			frames := w.statusFrames(nil)
			for i := seen; i < len(frames); i++ {
				if frames[i].Type != DeviceToolRequestType || frames[i].DeviceTool == nil {
					continue
				}
				if dev.Resolve(frames[i].RequestID, "u1", frames[i].DeviceTool.ToolCallID, frames[i].DeviceTool.Name, "plurality-device-probe", "") {
					return
				}
			}
			seen = len(frames)
			time.Sleep(5 * time.Millisecond)
		}
	}()

	if !ar.probeDeviceChannel(ctx, &conv) {
		t.Fatal("a device that answers the probe must be reported live")
	}
	<-done
	if clientToolTimeouts.recentlyTimedOut("conv-probe", "u1") {
		t.Fatal("an answered probe must clear the unresponsive memo")
	}
	if len(conv.Messages) != 2 {
		t.Fatalf("the probe must not be persisted as a tool row (provider would reject it): %d messages", len(conv.Messages))
	}

	// The frame the app received is a bounded, side-effect-free shell call.
	var frame *StatusEvent
	for _, f := range w.statusFrames(nil) {
		if f.Type == DeviceToolRequestType {
			c := f
			frame = &c
			break
		}
	}
	if frame == nil || frame.DeviceTool == nil {
		t.Fatal("no device_tool_request frame was sent")
	}
	if frame.DeviceTool.Name != deviceProbeToolName {
		t.Fatalf("probe tool = %q, want %q", frame.DeviceTool.Name, deviceProbeToolName)
	}
	if frame.DeviceTool.Arguments != deviceProbeArguments {
		t.Fatalf("probe arguments = %q, want %q", frame.DeviceTool.Arguments, deviceProbeArguments)
	}
	if frame.DeviceTool.TimeoutSeconds != int(deviceProbeTimeout/time.Second) {
		t.Fatalf("probe timeout = %ds, want %ds", frame.DeviceTool.TimeoutSeconds, int(deviceProbeTimeout/time.Second))
	}
	if dev.PendingCount() != 0 {
		t.Fatalf("probe must clean up its pending request, %d held", dev.PendingCount())
	}
}

// A device that ignores the ping keeps the memo armed — and discovering that
// costs the probe bound, not the dispatch budget.
func TestProbeDeviceChannelUnansweredKeepsMemo(t *testing.T) {
	dev, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "u1", "nb03", w)
	defer stat.Remove(app)
	dev.Claim("u1", "nb03", app.ConnID, "", []utils.FunctionToolsRequest{{Name: "shell_client__exec"}}, time.Minute)

	ctx := context.WithValue(context.Background(), "userID", "u1")
	conv := newTestConv("u1", "conv-dead", shellCall())
	clientToolTimeouts.note("conv-dead", "u1")

	ar := NewActiveRequest("conv-dead", "u1", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()

	started := time.Now()
	if ar.probeDeviceChannel(ctx, &conv) {
		t.Fatal("a device that never answers must not be reported live")
	}
	if elapsed := time.Since(started); elapsed > deviceProbeTimeout+2*time.Second {
		t.Fatalf("a probe must cost the probe bound (%v), got %v", deviceProbeTimeout, elapsed)
	}
	if !clientToolTimeouts.recentlyTimedOut("conv-dead", "u1") {
		t.Fatal("an unanswered probe must leave the memo armed")
	}
}

// A claim that cannot run a shell (a web tab, a phone, a desktop with the tool
// off) has nothing to probe: the fast-fail stays, with no 20s paid for it.
func TestProbeDeviceChannelSkippedWhenShellNotClaimed(t *testing.T) {
	dev, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "u1", "web-tab", w)
	defer stat.Remove(app)
	dev.Claim("u1", "web-tab", app.ConnID, "", []utils.FunctionToolsRequest{{Name: "filesystem_client__fs_read"}}, time.Minute)

	ctx := context.WithValue(context.Background(), "userID", "u1")
	conv := newTestConv("u1", "conv-noshell", shellCall())
	clientToolTimeouts.note("conv-noshell", "u1")

	ar := NewActiveRequest("conv-noshell", "u1", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()

	started := time.Now()
	if ar.probeDeviceChannel(ctx, &conv) {
		t.Fatal("an app that does not advertise a shell cannot answer a probe")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("no probe should be sent at all, took %v", elapsed)
	}
	if len(w.statusFrames(nil)) != 0 {
		t.Fatal("no device frame may be sent to an app that cannot run it")
	}
}
