package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// eco_fold_stream_test.go — proofs for the streamed fold summary.
//
// The failure these tests exist over is measured, not hypothetical: conv
// 968e6f85aa33fe06c2beee68 on 2026-12-08, where a Stream:false summary of
// 231234 prompt tokens was still generating healthily (out 9298, dur 356.5s)
// while Plurality gave up at 600s, and headroom's read timeout gave up at
// ~900s and then RETRIED the identical payload (reused 231234 / read 0,
// out 9000, dur 376.8s). Every test here is a shape of "the engine is slow and
// healthy" or "the answer arrived incomplete" — the two cases a fold must tell
// apart, and the one thing that must never happen: storing half an answer.

// summarySSEFrames renders OpenAI-style SSE frames the way a proxy does: one `data: `
// line per chunk, then the [DONE] sentinel.
func summarySSEFrames(text string, chunk int) string {
	var b strings.Builder
	r := []rune(text)
	for i := 0; i < len(r); i += chunk {
		end := i + chunk
		if end > len(r) {
			end = len(r)
		}
		frame, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]string{"content": string(r[i:end])}}},
		})
		b.WriteString("data: " + string(frame) + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// summariserStub routes the summariser at a local server and records what it was
// asked. LiteLLMBaseURL + litellmReady are the same two knobs the other fold
// tests use, so nothing here depends on test-only seams in production code.
type summariserStub struct {
	mu     sync.Mutex
	bodies []StandardChatRequest
	served int
	// replay, when set, answers based on the decoded request. Read under mu
	// because the handler runs on the server's goroutine.
	replay func(http.ResponseWriter, StandardChatRequest)
}

func (s *summariserStub) requests() []StandardChatRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]StandardChatRequest(nil), s.bodies...)
}

func (s *summariserStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.served
}

func stubSummariser(t *testing.T, handle func(http.ResponseWriter)) *summariserStub {
	t.Helper()
	st := &summariserStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req StandardChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.Lock()
		st.bodies = append(st.bodies, req)
		st.served++
		if st.replay != nil {
			st.replay(w, req)
			st.mu.Unlock()
			return
		}
		st.mu.Unlock()
		if handle != nil {
			handle(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "stub"}}},
		})
	}))
	oldBase, prevReady := LiteLLMBaseURL, litellmReady.Load()
	LiteLLMBaseURL = srv.URL
	litellmReady.Store(true)
	t.Cleanup(func() {
		srv.Close()
		LiteLLMBaseURL = oldBase
		litellmReady.Store(prevReady)
	})
	return st
}

// TestStreamedSummarySurvivesAQueueThatOutlivesTheHeaderBudget is the live
// conversation at second scale.
//
// A fold summary waits behind live chat for a single KV slot: measured ftok
// 117s before a byte moved, then minutes generating. Under Stream:false that
// silence IS the answer's arrival time, so any bound below it is a coin flip on
// GPU queue depth. Under streaming the headers arrive at once and the queue
// becomes an ordinary idle gap, which the idle budget absorbs.
func TestStreamedSummarySurvivesAQueueThatOutlivesTheHeaderBudget(t *testing.T) {
	const queuedFor = 500 * time.Millisecond
	st := stubSummariser(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // headers now, while the engine is still queued
		}
		time.Sleep(queuedFor)
		fmt.Fprint(w, summarySSEFrames("the compacted checkpoint of the conversation", 8))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	})

	got, err := GenerateCheckpointSummaryFromRequest(context.Background(),
		StandardChatRequest{Model: "fake-stream-model"})
	if err != nil {
		t.Fatalf("a queued-but-healthy summary must succeed once it streams: %v", err)
	}
	if !strings.Contains(got, "compacted checkpoint") {
		t.Fatalf("answer lost: %q", got)
	}
	if st.count() != 1 {
		t.Fatalf("calls %d, want 1 — a duplicate request is what billed the prompt twice", st.count())
	}
}

// TestFoldSummaryAsksForUsageOnTheStream: the usage chunk is where prompt and
// completion token counts live. A streamed answer without them leaves the fold
// blind to what it cost — which is how the 9298-tokens-generated against a
// 3731-token budget went unnoticed in the first place.
func TestFoldSummaryAsksForUsageOnTheStream(t *testing.T) {
	st := stubSummariser(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"usage":{"prompt_tokens":231234,"completion_tokens":9298}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	if _, err := GenerateCheckpointSummaryFromRequest(context.Background(),
		StandardChatRequest{Model: "fake-stream-model"}); err != nil {
		t.Fatalf("post failed: %v", err)
	}
	reqs := st.requests()
	if len(reqs) == 0 {
		t.Fatal("stub saw no request")
	}
	last := reqs[len(reqs)-1]
	if !last.Stream {
		t.Fatal("fold summary shipped stream:false")
	}
	if last.StreamOptions == nil || !last.StreamOptions.IncludeUsage {
		t.Fatal("stream_options.include_usage not set: the streamed answer would report no token counts")
	}
}

// TestStreamedSummaryRejectsATruncatedStream: a summary that ends without
// [DONE] is HALF an answer. Storing it would replace the conversation's history
// with a partial one while reporting success — the one failure a fold must not
// have.
func TestStreamedSummaryRejectsATruncatedStream(t *testing.T) {
	stubSummariser(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"half a"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":" summary"}}]}`+"\n\n")
		// No [DONE]. The connection just ends, as it does when a proxy dies.
	})

	_, err := GenerateCheckpointSummaryFromRequest(context.Background(),
		StandardChatRequest{Model: "fake-stream-model"})
	if err == nil {
		t.Fatal("a summary stream without [DONE] was accepted — a partial checkpoint would be stored as the whole thing")
	}
	if !strings.Contains(err.Error(), "without [DONE]") {
		t.Fatalf("want the truncation error, got: %v", err)
	}
	// A truncated answer is NOT evidence the prefix is unaffordable — it says the
	// connection died. The gate must not silence the summariser over it.
	if foldSummariserDeadlineMissed(err) {
		t.Fatalf("a truncated stream must not record a deadline miss (the prefix may be fine): %v", err)
	}
	if !errors.Is(err, ErrStreamTruncated) {
		t.Fatalf("want ErrStreamTruncated, so a dead connection is never confused with a stalled engine: %v", err)
	}
}

// TestStreamedSummaryAcceptsABackendThatIgnoresStream: a backend that answers
// application/json to stream:true still SERVED the request. Failing the fold
// over the media type would throw away a good summary — the exact waste this
// change removes. Content-Type is the backend's own statement about the wire
// format, so it is what we honour.
func TestStreamedSummaryAcceptsABackendThatIgnoresStream(t *testing.T) {
	stubSummariser(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "one-shot answer"}}},
		})
	})

	got, err := GenerateCheckpointSummaryFromRequest(context.Background(),
		StandardChatRequest{Model: "fake-json-model"})
	if err != nil {
		t.Fatalf("a backend that does not stream must still be usable: %v", err)
	}
	if got != "one-shot answer" {
		t.Fatalf("answer = %q", got)
	}
}

// TestReadStandardSSEBoundsTheGapNotTheRoundTrip is the idle bound tested on the
// reader itself, with no HTTP timing in the way: bytes flow, then stop.
//
// This is what replaces the flat wall-clock ceiling — a stalled engine is
// detected in one idle window, and a slow one is left alone however long it
// takes up to the fold's own ceiling.
func TestReadStandardSSEBoundsTheGapNotTheRoundTrip(t *testing.T) {
	stall := make(chan struct{})
	body := &blockingReader{first: `data: {"choices":[{"delta":{"content":"first"}}]}` + "\n\n", stall: stall}

	start := time.Now()
	done, err := readStandardSSE(context.Background(), body, 200*time.Millisecond, nil)
	close(stall)
	if err == nil {
		t.Fatal("a stalled stream must be an error, not a clean end")
	}
	if done {
		t.Fatal("a stalled stream must not report [DONE]")
	}
	if !strings.Contains(err.Error(), "idle timeout") {
		t.Fatalf("want the idle-timeout error, got: %v", err)
	}
	// The bound fires on the GAP, not after a round-trip ceiling.
	if spent := time.Since(start); spent > 3*time.Second {
		t.Fatalf("idle bound took %v — it must fire on the gap, not on the ceiling", spent)
	}
}

// blockingReader yields one frame, then blocks until told to stop.
type blockingReader struct {
	first string
	stall chan struct{}
	read  bool
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		return copy(p, r.first), nil
	}
	<-r.stall
	return 0, context.DeadlineExceeded
}

// TestIdleTimeoutCountsAsADeadlineMiss is the gate's wiring to streaming.
//
// Under a one-shot call, "could not finish" surfaced only as a context deadline.
// Under streaming it surfaces as ErrStreamIdleTimeout, so if that sentinel were
// not recognised the gate would stop firing and the loop this change is about —
// re-paying minutes of GPU for the same discarded answer on every tick — would
// come back silently.
func TestIdleTimeoutCountsAsADeadlineMiss(t *testing.T) {
	if !foldSummariserDeadlineMissed(fmt.Errorf("summary request failed: %w", ErrStreamIdleTimeout)) {
		t.Fatal("ErrStreamIdleTimeout must count as a deadline miss, or the gate never engages on a stalled engine")
	}
	// A user cancel is NOT a missed deadline: nothing about affordability was
	// learned, and recording it would silence the summariser because someone
	// pressed stop.
	if foldSummariserDeadlineMissed(context.Canceled) {
		t.Fatal("a cancelled summary must not record a deadline miss")
	}
}

// TestFoldSummaryStreamsByDefault pins the DEFAULT, since that part of this
// change is a policy decision rather than a bug fix.
func TestFoldSummaryStreamsByDefault(t *testing.T) {
	t.Setenv("ECO_FOLD_SUMMARY_STREAM", "")
	if !summaryStreamed() {
		t.Fatal("the fold summary must stream by default")
	}
	for _, off := range []string{"off", "false", "0", "no", "none", "OFF"} {
		t.Setenv("ECO_FOLD_SUMMARY_STREAM", off)
		if summaryStreamed() {
			t.Fatalf("ECO_FOLD_SUMMARY_STREAM=%q must opt out", off)
		}
	}
	// Anything else keeps streaming: a typo must not silently resurrect the
	// shape that billed the prompt twice.
	t.Setenv("ECO_FOLD_SUMMARY_STREAM", "yess-pls")
	if !summaryStreamed() {
		t.Fatal("an unrecognised value must not disable streaming")
	}
}

// TestPostSummaryRequestOverridesWhateverTheBuilderSet: the wire format is
// decided in ONE place. Without this, a future stage could reintroduce the
// one-shot path by setting the field again and nothing would notice.
func TestPostSummaryRequestOverridesWhateverTheBuilderSet(t *testing.T) {
	// Format-aware: answer in whichever format the request asked for, so both
	// legs of this test run against one stub.
	st := stubSummariser(t, nil)
	st.replay = func(w http.ResponseWriter, asked StandardChatRequest) {
		if asked.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, summarySSEFrames("ok", 4))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "ok"}}},
		})
	}
	t.Setenv("ECO_FOLD_SUMMARY_STREAM", "")

	if _, err := postSummaryRequest(context.Background(), StandardChatRequest{
		Model:  "fake-model",
		Stream: false, // a builder pinning one-shot by hand must not get through
	}); err != nil {
		t.Fatalf("post failed: %v", err)
	}
	if got := st.requests(); len(got) == 0 || !got[len(got)-1].Stream {
		t.Fatalf("postSummaryRequest shipped stream:false — the fold must stream by default")
	}

	// And the escape hatch reaches the wire when an operator asks for it.
	t.Setenv("ECO_FOLD_SUMMARY_STREAM", "off")
	if _, err := postSummaryRequest(context.Background(), StandardChatRequest{Model: "fake-model"}); err != nil {
		t.Fatalf("one-shot path failed: %v", err)
	}
	if got := st.requests(); len(got) == 0 || got[len(got)-1].Stream {
		t.Fatal("ECO_FOLD_SUMMARY_STREAM=off must produce stream:false")
	}
}

// TestStreamSummaryClientHasNoWholeRoundTripTimeout guards the trap this change
// could walk straight into: http.Client.Timeout bounds the round-trip INCLUDING
// body reading, so setting it on a streaming client reproduces the exact defect
// being fixed, one field over.
func TestStreamSummaryClientHasNoWholeRoundTripTimeout(t *testing.T) {
	if summaryStreamClient.Timeout != 0 {
		t.Fatalf("summaryStreamClient.Timeout = %v: on a streaming call that field cuts healthy "+
			"generations short mid-stream — the same failure ResponseHeaderTimeout caused one-shot",
			summaryStreamClient.Timeout)
	}
	tr, ok := summaryStreamClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", summaryStreamClient.Transport)
	}
	// Under streaming, headers arrive BEFORE generation, so the header budget is
	// a time-to-first-byte bound and must stay at that scale.
	if tr.ResponseHeaderTimeout > summaryStreamHeaderBudget {
		t.Fatalf("ResponseHeaderTimeout %v exceeds the streaming budget %v — a larger value means nobody "+
			"re-examined whether headers still mean 'answer ready'",
			tr.ResponseHeaderTimeout, summaryStreamHeaderBudget)
	}
	if summaryStreamClient == summaryHTTPClient {
		t.Fatal("the streamed and one-shot paths share a client: their timeout semantics differ, so one " +
			"Client.Timeout cannot serve both")
	}
}

// TestSummaryStreamIdleIsDerivedFromTheChatRule: the number is the chat path's
// own model-aware rule, doubled for the queue a fold waits in. A constant here
// would be a guess, and the deployed queue alone was 117s.
func TestSummaryStreamIdleIsDerivedFromTheChatRule(t *testing.T) {
	for _, name := range []string{"gpt-4o", "strata-swift:foo"} {
		sp := NewStreamProcessor(&ActiveRequest{}, utils.Model{Name: name}, utils.Conversation{})
		if got, want := summaryStreamIdleTimeout(name), 2*sp.streamIdleTimeout(); got != want {
			t.Fatalf("%s: idle %v, want 2x the chat rule %v", name, got, want)
		}
	}
	if summaryStreamIdleTimeout("strata-swift:foo") <= summaryStreamIdleTimeout("gpt-4o") {
		t.Fatal("the family that prefills slowly must get MORE patience, not the same")
	}
	// The queue a fold waits in has to be part of the number, not an afterthought.
	if summaryStreamIdleTimeout("gpt-4o") < 3*time.Minute {
		t.Fatalf("idle budget %v cannot cover the measured 117s queue plus a first token",
			summaryStreamIdleTimeout("gpt-4o"))
	}
}
