package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/azukaar/plurality/src/utils"
	"github.com/gorilla/mux"
)

// P4: a long device call must not be silent.
//
// Production signature (2026-12-07, conversation e4e93ea594c801b3): the app's
// foreground shell bound is 60s and the server's stall watchdog is 90s, so a
// 55s command produced NO event between dispatch and result. The user watched
// an idle app while its machine was busy, and the agent read the silence as a
// dead device. These tests pin both halves of the fix: the server asking the
// app for progress while it waits, and the app's answer reaching viewers.

// progressFrames returns frames of the progress types, in order.
func progressFrames(w *syncWriter) []StatusEvent {
	var out []StatusEvent
	for _, f := range w.statusFrames(nil) {
		if f.Type == DeviceToolProgressType || f.Type == DeviceToolHeartbeatType {
			out = append(out, f)
		}
	}
	return out
}

func (w *syncWriter) progressUntil(t *testing.T, typ string, n int) []StatusEvent {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var got []StatusEvent
		for _, f := range w.statusFrames(nil) {
			if f.Type == typ {
				got = append(got, f)
			}
		}
		if len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func TestClampProgressTextKeepsTailOnRuneBoundary(t *testing.T) {
	ascii := strings.Repeat("x", 1000)
	got := clampProgressText(ascii, 400)
	if len(got) != 400 {
		t.Fatalf("ascii clamp len = %d, want 400", len(got))
	}
	if !strings.HasPrefix(got, "…") {
		t.Errorf("clamped text should mark truncation, got %q", got[:4])
	}

	// Multi-byte output must never be cut mid-character: PowerShell writes
	// UTF-8/UTF-16, and a split rune arrives as replacement garbage.
	multi := strings.Repeat("ä", 500)
	clamped := clampProgressText(multi, 20)
	if strings.Contains(clamped, "\uFFFD") {
		t.Errorf("clamped multi-byte text contains a split rune: %q", clamped)
	}
	if len(clamped) > 20 {
		t.Errorf("clamped byte size = %d, cap is 20", len(clamped))
	}
	if !strings.HasSuffix(clamped, "ä") {
		t.Errorf("tail must be kept, got %q", clamped)
	}

	if clampProgressText("short", 400) != "short" {
		t.Error("text under the cap must pass through untouched")
	}
	if clampProgressText("anything", 0) != "" {
		t.Error("a cap of 0 must yield empty text")
	}
}

func TestReportDeviceProgressPublishesToViewers(t *testing.T) {
	_, stat := withCleanRegistries(t)

	w := &syncWriter{}
	app := fakeApp(t, stat, "user-p", "app-p", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-1", "user-p", "conv-1", "call-1", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()
	t.Cleanup(func() {
		select {
		case <-results:
		default:
		}
	})

	if !ReportDeviceProgress("req-1", "user-p", "Compiling 40 of 120 files") {
		t.Fatal("progress on a live pending request must be accepted")
	}

	frames := w.progressUntil(t, DeviceToolProgressType, 1)
	if frames == nil {
		t.Fatal("no progress frame reached the status client")
	}
	ev := frames[0]
	if ev.RequestID != "req-1" || ev.ConversationID != "conv-1" {
		t.Errorf("frame routing = %q/%q, want req-1/conv-1", ev.RequestID, ev.ConversationID)
	}
	if ev.DeviceProgress == nil {
		t.Fatal("frame must carry device_progress")
	}
	if ev.DeviceProgress.Name != "shell_client__exec" {
		t.Errorf("name = %q, want shell_client__exec", ev.DeviceProgress.Name)
	}
	if ev.DeviceProgress.Snippet != "Compiling 40 of 120 files" {
		t.Errorf("snippet = %q", ev.DeviceProgress.Snippet)
	}
	// Elapsed is measured from dispatch, so a viewer can tell "2s in" from
	// "55s in" — the difference between "starting" and "about to be killed".
	if ev.DeviceProgress.ElapsedSeconds < 0 {
		t.Errorf("elapsed_seconds = %d, want >= 0", ev.DeviceProgress.ElapsedSeconds)
	}
}

func TestReportDeviceProgressSnippetIsCapped(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-cap", "app-cap", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-cap", "user-cap", "conv-cap", "call-cap", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()
	t.Cleanup(func() {
		select {
		case <-results:
		default:
		}
	})

	if !ReportDeviceProgress("req-cap", "user-cap", strings.Repeat("z", 5000)) {
		t.Fatal("progress accepted")
	}
	frames := w.progressUntil(t, DeviceToolProgressType, 1)
	if frames == nil {
		t.Fatal("no progress frame")
	}
	if len([]rune(frames[0].DeviceProgress.Snippet)) > deviceProgressMaxChars {
		t.Errorf("snippet len = %d, cap is %d",
			len([]rune(frames[0].DeviceProgress.Snippet)), deviceProgressMaxChars)
	}
}

func TestReportDeviceProgressRejectsUnknownAndForeignRequests(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-p", "app-p", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-1", "user-p", "conv-1", "call-1", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()
	t.Cleanup(func() {
		select {
		case <-results:
		default:
		}
	})

	// Unknown request: a heartbeat racing the dispatch timeout, or a replayed
	// frame. Nothing to report to.
	if ReportDeviceProgress("nope", "user-p", "x") {
		t.Error("progress for an unknown request must be rejected")
	}
	// Another user's request: progress is authorized like the result POST.
	if ReportDeviceProgress("req-1", "attacker", "x") {
		t.Error("progress for another user's request must be rejected")
	}
	if ReportDeviceProgress("req-1", "", "x") {
		t.Error("an unauthenticated report must be rejected")
	}
	// After resolve the request is gone: a late heartbeat must not publish.
	DeviceRegistry.Resolve("req-1", "user-p", "call-1", "shell_client__exec", "done", "")
	if ReportDeviceProgress("req-1", "user-p", "late") {
		t.Error("progress after the call resolved must be rejected")
	}
	for _, f := range progressFrames(w) {
		if f.Type == DeviceToolProgressType {
			t.Errorf("rejected reports must publish nothing, got %+v", f)
			break
		}
	}
}

func TestStartDeviceHeartbeatsAsksAppWhileWaiting(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-hb", "app-hb", w)
	defer stat.Remove(app)

	ar := NewActiveRequest("conv-hb", "user-hb", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := ar.startDeviceHeartbeats(ctx, "req-hb", "app-hb", 15*time.Millisecond)
	frames := w.progressUntil(t, DeviceToolHeartbeatType, 3)
	if frames == nil {
		t.Fatalf("expected >=3 heartbeat frames while waiting, got %d", len(progressFrames(w)))
	}
	for _, f := range frames {
		if f.RequestID != "req-hb" || f.ConversationID != "conv-hb" {
			t.Errorf("heartbeat routing = %q/%q, want req-hb/conv-hb", f.RequestID, f.ConversationID)
		}
	}

	before := len(w.statusFrames(nil))
	stop()
	stop() // idempotent: a deferred stop after an explicit one must not panic
	time.Sleep(150 * time.Millisecond)
	// Compare counts, not contents: frames sent before stop() are legitimately
	// in the writer's buffer, and re-scanning them would fail on the old ones.
	for _, f := range w.statusFrames(nil)[before:] {
		if f.Type == DeviceToolHeartbeatType {
			t.Error("no heartbeat may be sent after stop()")
			break
		}
	}
}

func TestStartDeviceHeartbeatsStopsWhenClientIsGone(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-gone", "app-gone", w)

	ar := NewActiveRequest("conv-gone", "user-gone", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()

	stop := ar.startDeviceHeartbeats(context.Background(), "req-g", "app-gone", 10*time.Millisecond)
	w.progressUntil(t, DeviceToolHeartbeatType, 1)

	// The status client is dropped (stalled socket, app disconnected): the
	// heartbeat must stop, and must never stall the dispatch waiting on it.
	stat.Remove(app)
	time.Sleep(150 * time.Millisecond)
	stop()

	seen := 0
	for _, f := range w.statusFrames(nil) {
		if f.Type == DeviceToolHeartbeatType {
			seen++
		}
	}
	if seen > 3 {
		t.Errorf("heartbeat kept sending to a dropped client: %d frames", seen)
	}
}

func TestStartDeviceHeartbeatsNoopsWithoutTarget(t *testing.T) {
	ar := NewActiveRequest("c", "u", utils.Model{Name: "m"}, utils.ModelSelected{})
	cases := []struct {
		name, requestID, clientID string
		interval                  time.Duration
	}{
		{"no client", "req", "", time.Second},
		{"no request", "", "client", time.Second},
		{"no interval", "req", "client", 0},
	}
	for _, tc := range cases {
		stop := ar.startDeviceHeartbeats(context.Background(), tc.requestID, tc.clientID, tc.interval)
		if stop == nil {
			t.Errorf("%s: a stop func must be returned so defer is safe", tc.name)
			continue
		}
		stop()
	}
}

func TestHandleDeviceToolProgressRoute(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-api", "app-api", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-api", "user-api", "conv-api", "call-api", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()
	t.Cleanup(func() {
		select {
		case <-results:
		default:
		}
	})

	router := mux.NewRouter()
	router.Handle("/chat/device-tool-progress/{request_id}", http.HandlerFunc(HandleDeviceToolProgress))

	post := func(body, userID, requestID string) int {
		req := httptest.NewRequest(http.MethodPost, "/chat/device-tool-progress/"+requestID, strings.NewReader(body))
		ctx := context.WithValue(req.Context(), "userID", userID)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(ctx))
		return rec.Code
	}

	if code := post(`{"snippet":"running build"}`, "user-api", "req-api"); code != 200 {
		t.Errorf("live request: got %d, want 200", code)
	}
	// A liveness ping with no body is valid: elapsed time alone is the report.
	if code := post("", "user-api", "req-api"); code != 200 {
		t.Errorf("empty body: got %d, want 200", code)
	}
	if code := post(`{"snippet":"x"}`, "user-api", "gone"); code != 404 {
		t.Errorf("unknown request: got %d, want 404", code)
	}
	if code := post(`{"snippet":"x"}`, "intruder", "req-api"); code != 404 {
		t.Errorf("foreign user: got %d, want 404", code)
	}
	if code := post(`{not json}`, "user-api", "req-api"); code != 400 {
		t.Errorf("malformed body: got %d, want 400", code)
	}
	if code := post(`{}`, "", "req-api"); code != 401 {
		t.Errorf("unauthenticated: got %d, want 401", code)
	}
}

func TestDeviceProgressFrameIsAdvisory(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "user-adv", "app-adv", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-adv", "user-adv", "conv-adv", "call-adv", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()

	if !ReportDeviceProgress("req-adv", "user-adv", "halfway") {
		t.Fatal("progress accepted")
	}
	select {
	case res := <-results:
		t.Fatalf("progress must NOT resolve the call, got %q", res.Result)
	default:
	}

	// The call still resolves normally afterwards, exactly once.
	if !DeviceRegistry.Resolve("req-adv", "user-adv", "call-adv", "shell_client__exec", "final", "") {
		t.Fatal("the call must still resolve after a progress report")
	}
	res := <-results
	if res.Result != "final" {
		t.Errorf("result = %q, want final", res.Result)
	}
}

// TestLegacyStatusEventUnchangedByProgress guards the wire contract in
// sse_events_device_test: the new device_progress field must be omitempty, so
// every legacy sidebar frame serializes byte-for-byte as before.
func TestLegacyStatusEventUnchangedByProgress(t *testing.T) {
	ev := StatusEvent{ConversationID: "abc", State: "processing", Activity: "typing"}
	got, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(got), "device_progress") {
		t.Errorf("legacy frame must not carry device_progress: %s", got)
	}
	want := `{"conversation_id":"abc","state":"processing","activity":"typing"}`
	if string(got) != want {
		t.Errorf("legacy frame changed\n got: %s\nwant: %s", got, want)
	}
}

// --- progress-aware timeout ---

// TestDispatchTimeoutWithProgressDoesNotArmMemo is the P1 half of the
// progress feature.
//
// Production 2026-12-07 (conversation e4e93ea594c801b3, nb03): device calls
// that exceeded the dispatch budget armed the device-unresponsive memo even
// though the app was demonstrably alive and executing, so every LATER device
// call in the thread fast-failed with no attempt — the agent concluded "this
// device is dead" while its machine was busy. Reported progress is evidence of
// life, so it must suppress the memo.
func TestDispatchTimeoutWithProgressDoesNotArmMemo(t *testing.T) {
	useRealTempDB(t)
	dev, stat := withCleanRegistries(t)

	w := &syncWriter{}
	app := fakeApp(t, stat, "u1", "app-1", w)
	defer stat.Remove(app)
	dev.Claim("u1", "app-1", app.ConnID, "", []utils.FunctionToolsRequest{{Name: "shell_client__exec"}}, time.Minute)

	ctx := context.WithValue(context.Background(), "userID", "u1")
	ar := NewActiveRequest("conv-prog", "u1", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()
	conv := newTestConv("u1", "conv-prog", shellCall())
	seedConversation(t, conv)

	// Report progress once the frame lands, then let the budget expire. The
	// budget is generous (2s): the frame reaches the writer through the
	// status client's queue, so under -race the report needs real time to
	// arrive before the dispatch expires — a 300ms budget made this flaky, and
	// flakiness here would hide exactly the regression this test guards.
	go func() {
		req := w.deviceFrameUntil()
		if req == nil {
			return
		}
		ReportDeviceProgress(req.RequestID, "u1", "building 40 of 120 files")
	}()

	result, ok := ar.dispatchDeviceTool(ctx, &conv, shellCall(), dispatchPayload("true"), 2*time.Second)
	if ok {
		t.Fatal("a call that never answered must not report success")
	}
	if result != "" {
		t.Fatalf("timed-out call returns no result, got %q", result)
	}

	if clientToolTimeouts.recentlyTimedOut("conv-prog", "u1") {
		t.Fatal("reported progress proves the device is alive: the unresponsive memo must NOT arm")
	}
	text := lastToolText(conv)
	if !strings.Contains(text, "still RUNNING") {
		t.Fatalf("timeout text must say the work is in progress, got %q", text)
	}
	if !strings.Contains(text, "building 40 of 120 files") {
		t.Fatalf("timeout text must quote the device's report, got %q", text)
	}
	// The plain timeout text sends the agent to server-side tools and tells it
	// the device is unreachable; that conclusion must not appear on this path.
	for _, banned := range []string{"did not answer within", "not connected", "asleep"} {
		if strings.Contains(text, banned) {
			t.Errorf("in-progress text must not claim the device is unreachable (%s): %q", banned, text)
		}
	}
}

// TestDispatchTimeoutWithoutProgressArmsMemo keeps the honest default: silence
// is a miss, and the memo must arm so the loop stops burning the budget.
func TestDispatchTimeoutWithoutProgressArmsMemo(t *testing.T) {
	useRealTempDB(t)
	dev, stat := withCleanRegistries(t)

	w := &syncWriter{}
	app := fakeApp(t, stat, "u1", "app-silent", w)
	defer stat.Remove(app)
	dev.Claim("u1", "app-silent", app.ConnID, "", []utils.FunctionToolsRequest{{Name: "shell_client__exec"}}, time.Minute)

	ctx := context.WithValue(context.Background(), "userID", "u1")
	ar := NewActiveRequest("conv-silent", "u1", utils.Model{Name: "m"}, utils.ModelSelected{})
	defer ar.Cancel()
	conv := newTestConv("u1", "conv-silent", shellCall())
	seedConversation(t, conv)

	if _, ok := ar.dispatchDeviceTool(ctx, &conv, shellCall(), dispatchPayload("true"), 200*time.Millisecond); ok {
		t.Fatal("unanswered call must not report success")
	}
	if !clientToolTimeouts.recentlyTimedOut("conv-silent", "u1") {
		t.Fatal("silence is a miss: the memo must arm so the next call fails fast")
	}
	if !strings.Contains(lastToolText(conv), "did not answer within") {
		t.Fatalf("silent timeout result must explain the miss: %q", lastToolText(conv))
	}
}

// TestLastProgressDistinguishesSilenceFromGone is the contract the timeout
// branch depends on: "the app reported nothing" and "the call is gone" are
// different facts, and only the first one is a live device.
func TestLastProgressDistinguishesSilenceFromGone(t *testing.T) {
	_, stat := withCleanRegistries(t)
	w := &syncWriter{}
	app := fakeApp(t, stat, "u-lp", "app-lp", w)
	defer stat.Remove(app)

	results, cleanup := DeviceRegistry.RegisterPending(
		"req-lp", "u-lp", "conv-lp", "call-lp", "shell_client__exec", 30*time.Second,
	)
	defer cleanup()
	t.Cleanup(func() {
		select {
		case <-results:
		default:
		}
	})

	// Live, nothing reported yet.
	snippet, _, ok := DeviceRegistry.LastProgress("req-lp")
	if !ok {
		t.Fatal("a live request must be readable")
	}
	if snippet != "" {
		t.Fatalf("nothing was reported, snippet must be empty, got %q", snippet)
	}

	if !ReportDeviceProgress("req-lp", "u-lp", "halfway") {
		t.Fatal("report accepted")
	}
	snippet, at, ok := DeviceRegistry.LastProgress("req-lp")
	if !ok || snippet != "halfway" {
		t.Fatalf("reported progress must be readable, got %q/%v", snippet, ok)
	}
	if at.IsZero() {
		t.Error("the report's timestamp must be recorded, so the nudge can say how fresh it is")
	}

	DeviceRegistry.Resolve("req-lp", "u-lp", "call-lp", "shell_client__exec", "done", "")
	if _, _, ok := DeviceRegistry.LastProgress("req-lp"); ok {
		t.Error("a resolved call must read as gone, not as a silent live device")
	}
	if _, _, ok := DeviceRegistry.LastProgress("never-existed"); ok {
		t.Error("an unknown request must read as gone")
	}
}
