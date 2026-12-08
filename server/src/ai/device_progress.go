package ai

import (
	"context"
	"sync"
	"time"
)

// DeviceToolProgressType is the StatusEvent.Type of a progress frame: "the app
// is executing this call, N seconds in, output so far". Advisory — it can
// never resolve, cancel, or extend a call.
const DeviceToolProgressType = "device_tool_progress"

// DeviceToolHeartbeatType is the StatusEvent.Type the server sends to the app
// when it wants progress for a request it is waiting on. The app answers with
// POST /chat/device-tool-progress/{request_id}.
const DeviceToolHeartbeatType = "device_tool_heartbeat"

// deviceHeartbeatInterval is how often the server asks for progress.
//
// Why this exists: a long device call is SILENCE. The app's foreground shell
// bound is 60s and the server's stall watchdog is 90s, so a 55s command emits
// no event at all — the user sees an idle app, and the agent reads an
// unresponsive device. On 2026-12-07 that ambiguity was read as "the device is
// dead", and the agent abandoned the device for the rest of the memo window.
// A bounded progress event turns "no answer" into "still running, 55s in,
// output so far: …" for the sidebar, the banner, and a reconnecting viewer.
//
// 25s gives ~3 reports inside the app's 60s foreground bound and ~7 inside the
// channel's 180s dispatch budget, without flooding the status stream.
const deviceHeartbeatInterval = 25 * time.Second

// deviceProgressMaxChars caps the carried snippet: it rides the status stream
// to every sidebar, so it stays small. The full output arrives with the result.
const deviceProgressMaxChars = 400

// DeviceProgressInfo is the progress payload of a status event.
type DeviceProgressInfo struct {
	Name           string `json:"name"`
	ElapsedSeconds int    `json:"elapsed_seconds"`
	// Snippet is the tail of the output collected so far, empty when the app
	// has nothing to report yet.
	Snippet string `json:"snippet,omitempty"`
}

// clampProgressText caps a snippet at [max] BYTES, keeping the tail: the newest
// output is the interesting part of a long run. Truncation happens on a rune
// boundary, so multi-byte output (PowerShell writes UTF-8/UTF-16) never splits
// mid-character and arrives as U+FFFD replacement garbage.
//
// Bytes, not runes: this text rides the status stream to every sidebar, so the
// cap exists to bound the frame size.
func clampProgressText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	const ellipsis = "…"
	if max <= len(ellipsis) {
		return ""
	}
	budget := max - len(ellipsis)
	// Walk runes from the END, collecting the newest ones that fit.
	r := []rune(s)
	start := len(r)
	for i := len(r) - 1; i >= 0; i-- {
		nb := len(string(r[i]))
		if nb > budget {
			break
		}
		budget -= nb
		start = i
	}
	return ellipsis + string(r[start:])
}

// startDeviceHeartbeats asks the app for progress on a dispatched call at a
// fixed interval, so a long-running device call is visible instead of silent.
//
// The returned stop function must be called (defer) when the call resolves.
// It is idempotent, and no frame is sent after it. Sending is best-effort: a
// dropped status client ends the heartbeat, never the call.
func (ar *ActiveRequest) startDeviceHeartbeats(
	ctx context.Context, requestID, clientID string, interval time.Duration,
) func() {
	if requestID == "" || clientID == "" || interval <= 0 {
		return func() {}
	}
	// Resolved here, not inside the goroutine: the goroutine outlives this call
	// by design, and reading the mutable package-level registry from it would
	// race any reassignment (tests swap it; a future multi-tenant init could).
	reg := StatusRegistry
	stop := make(chan struct{})
	var once sync.Once
	stopNow := func() { once.Do(func() { close(stop) }) }

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Send returns false when the client was dropped (stalled
				// socket): stop asking rather than queueing into a dead queue.
				if !reg.BroadcastToClient(ar.UserID, clientID, StatusEvent{
					Type:           DeviceToolHeartbeatType,
					RequestID:      requestID,
					ConversationID: ar.ConversationID,
				}) {
					return
				}
			}
		}
	}()
	return stopNow
}

// ReportDeviceProgress publishes an app's progress on a device call it is
// executing, so the sidebar and any viewer of that conversation can see the
// call is alive. Called by the app over
// POST /chat/device-tool-progress/{request_id}.
//
// Returns false when the request is unknown, expired, already answered, or
// belongs to another user — the app ignores the response.
func ReportDeviceProgress(requestID, userID, snippet string) bool {
	if requestID == "" || userID == "" {
		return false
	}
	conversationID, name, elapsed, ok := DeviceRegistry.recordProgress(requestID, userID, snippet)
	if !ok {
		return false
	}
	// Broadcast OUTSIDE the registry lock: the documented lock order is
	// StatusRegistry.mu -> DeviceRegistry.mu, never the reverse.
	StatusRegistry.BroadcastToUser(userID, StatusEvent{
		Type:           DeviceToolProgressType,
		RequestID:      requestID,
		ConversationID: conversationID,
		DeviceProgress: &DeviceProgressInfo{
			Name:           name,
			ElapsedSeconds: int(elapsed / time.Second),
			Snippet:        clampProgressText(snippet, deviceProgressMaxChars),
		},
	})
	return true
}

// recordProgress stamps a live pending request with the app's report and
// returns its routing snapshot.
//
// Write-locked, not RLock: `progress`/`progressAt` are shared with the stall
// nudge's reader, so an RLock write here would be a data race. The broadcast
// happens in the caller, after the lock is released.
func (r *deviceRegistry) recordProgress(requestID, userID, snippet string) (string, string, time.Duration, bool) {
	now := time.Now()
	capped := clampProgressText(snippet, deviceProgressMaxChars)

	r.mu.Lock()
	p := r.pending[requestID]
	if p == nil || !p.live(now) || p.UserID != userID {
		r.mu.Unlock()
		return "", "", 0, false
	}
	p.progress = capped
	p.progressAt = now
	conversationID, name, elapsed := p.ConversationID, p.Name, now.Sub(p.CreatedAt)
	r.mu.Unlock()
	return conversationID, name, elapsed, true
}

// LastProgress returns what the app most recently reported about a device call,
// and when. ok is false when the entry is gone — resolved, or deleted by the
// dispatch's cleanup — which is a different fact from "exists and stayed
// silent", and the timeout branch needs to tell them apart.
//
// Deliberately NOT gated on live(): the dispatch's timeout branch reads this
// at the deadline instant, where ExpiresAt has just passed and a live() check
// would read a busy device as a dead one — the exact misdiagnosis this whole
// path exists to prevent. Existence is the right gate: the entry is deleted
// when the call resolves, so a stale read cannot outlive the call.
func (r *deviceRegistry) LastProgress(requestID string) (snippet string, at time.Time, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p := r.pending[requestID]
	if p == nil {
		return "", time.Time{}, false
	}
	return p.progress, p.progressAt, true
}
