package ai

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// The fold's two deadline defects, live on conv 968e6f85aa33fe06c2beee68,
// 2026-12-08. Both cost the user a conversation that re-paid minutes of GPU for
// an answer it threw away, until they cancelled the turn by hand.
//
//  1. One ceiling covered TWO calls. summariserCallContext stamped
//     summaryHTTPTimeout on the fold's context, and
//     GenerateCheckpointSummaryFromRequest stamps the same ceiling per call.
//     The parent's clock starts first, so it always expires first and the
//     per-call ceiling is unreachable: stage 1's second shape inherits whatever
//     the first consumed. On the live conversation the prefix replay ate the
//     whole budget (419 s queued + 356 s generating, prompt 231234 tokens), so
//     the fallback was issued with NO budget left and never reached the network.
//
//  2. No memory of it. The fold fell back to the machine render, the render
//     missed the target (view 166276 vs target 157333), and #229's rule then
//     re-fired the fold — "the last fold missed its target, compacting again" —
//     which re-issued the same doomed 231234-token summariser call.

// Fix #1: the fold's parent context may not expire before stage 1's SECOND
// shape has had a full ceiling of its own. Each call bounds itself at
// summaryHTTPTimeout, so a parent stamped at that same length is consumed
// entirely by the first call and the fallback runs with no budget at all —
// which is what happened live at 11:07:19.
func TestFoldSummariserContextLeavesTheSecondShapeACeiling(t *testing.T) {
	parent, cancel := summariserCallContext(context.Background())
	defer cancel()
	dl, ok := parent.Deadline()
	if !ok {
		t.Fatal("summariserCallContext bounds nothing: a fold that reaches stage 3 could spend " +
			"five summary calls times the ceiling on one user turn")
	}
	left := time.Until(dl)
	if left <= summaryHTTPTimeout {
		t.Fatalf("the fold's parent ceiling is %v, no more than ONE summary call (%v): stage 1 runs two "+
			"shapes on this context, so the first can consume it all and the megacave-body fallback is "+
			"issued with no budget left — the 11:07:19 live failure", left, summaryHTTPTimeout)
	}
	c2, cancel2 := summariserCallContext(parent)
	defer cancel2()
	d2, ok := c2.Deadline()
	if !ok {
		t.Fatal("a nested summariserCallContext lost its own ceiling")
	}
	// The nested ceiling may not run past the fold's: a child must not extend
	// the phase it is called from.
	if d2.After(dl.Add(time.Second)) {
		t.Fatalf("a nested summariserCallContext extended the fold's ceiling: %v vs %v", d2, dl)
	}
}

// The context must drop the CALLER's deadline (the tick's 45 s DB budget is not
// a chat-completion budget) while keeping a ceiling of its own.
func TestFoldSummariserContextDropsCallersDeadline(t *testing.T) {
	tight, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	got, cancelGot := summariserCallContext(tight)
	defer cancelGot()
	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("summariserCallContext must keep a ceiling of its own")
	}
	if left := time.Until(dl); left <= 100*time.Millisecond {
		t.Fatalf("the fold inherited the caller's deadline (%v left): the tick's DB budget turned "+
			"every fold into a machine-only fallback", left)
	}
	if got.Err() != nil {
		t.Fatalf("summariserCallContext must survive an already-expired caller (WithoutCancel): %v", got.Err())
	}
}

// The values the storage layer needs must survive the detach: durableFold reads
// ctx.Value("userID") through durableWriteContext, and a context that dropped
// the values would fail every fold with "user ID not found".
func TestFoldSummariserContextKeepsRequestValues(t *testing.T) {
	parent := context.WithValue(context.Background(), "userID", "sam")
	got, cancel := summariserCallContext(parent)
	defer cancel()
	if got.Value("userID") != "sam" {
		t.Fatalf("summariserCallContext dropped the userID the storage layer needs: %v", got.Value("userID"))
	}
	// And a cancelled caller must not cancel the fold: the write has to land.
	caller, cancelCaller := context.WithCancel(context.Background())
	fold, cancelFold := summariserCallContext(caller)
	defer cancelFold()
	cancelCaller()
	if fold.Err() != nil {
		t.Fatalf("a cancelled turn aborted the fold: %v", fold.Err())
	}
}

func TestFoldDeadlineFailureClassification(t *testing.T) {
	// The live error string, verbatim from the 11:07:19 log line.
	live := fmt.Errorf(`summary request failed: Post "http://127.0.0.1:8787/v1/chat/completions": context deadline exceeded`)
	stage1 := fmt.Errorf("stage 1: prefix replay: %v; megacave body: %w", live, live)
	if !foldSummariserDeadlineMissed(live) {
		t.Fatal("the live error is a deadline and must be recorded")
	}
	if !foldSummariserDeadlineMissed(stage1) {
		t.Fatal("attemptFoldCompress joins both shapes' errors; the deadline must survive the join")
	}
	if !foldSummariserDeadlineMissed(context.DeadlineExceeded) {
		t.Fatal("context.DeadlineExceeded itself must classify as a deadline")
	}
	if !foldSummariserDeadlineMissed(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)) {
		t.Fatal("a wrapped context.DeadlineExceeded must classify as a deadline")
	}
	// A proxy that is down or answering 500 says nothing about affordability:
	// those fail fast, cost no GPU, and the next fold should try the model.
	for _, transient := range []error{
		errors.New("AI proxy is not ready"),
		errors.New("summary request failed: 502 Bad Gateway"),
		errors.New("the summariser answered with an empty checkpoint"),
		nil,
	} {
		if foldSummariserDeadlineMissed(transient) {
			t.Fatalf("%q must NOT be recorded as a deadline miss: it fails fast and costs no GPU", transient)
		}
	}
}

// Fix #2: the memory. It records the WORST prefix, blocks at or above it, and
// re-opens itself below it — no timer, no counter, the failure's own measure.
func TestFoldDeadlineMemoryBlocksAtOrAboveTheFailedPrefixOnly(t *testing.T) {
	m := &summariserDeadlineMiss{misses: map[string]int{}}
	const conv, failed = "conv-A", 231_234

	if !m.affordSummariser(conv, 10_000) {
		t.Fatal("a conversation that never failed must use the model")
	}
	m.record(conv, failed)

	for _, size := range []int{failed, failed + 1, 300_000} {
		if m.affordSummariser(conv, size) {
			t.Fatalf("prefix %d >= the failed %d: the fold must skip the model, not pay minutes of GPU for a discarded answer", size, failed)
		}
	}
	// The machine render folds rows, so the next replay is smaller. That is the
	// only thing that re-opens the gate.
	if !m.affordSummariser(conv, failed-1) {
		t.Fatal("a prefix SMALLER than the one that failed must try the model again")
	}
	// A second failure at a smaller prefix must not weaken the first: the
	// largest seen governs, or a fold re-tries a call bigger than the one that
	// just timed out.
	m.record(conv, 50_000)
	if m.affordSummariser(conv, failed) {
		t.Fatal("recording a smaller miss must not lower the recorded worst")
	}
	m.forget(conv)
	if !m.affordSummariser(conv, 10_000_000) {
		t.Fatal("after forget the conversation must use the model")
	}
	// A conversation with no id can never be gated.
	m.record("", failed)
	if !m.affordSummariser("", failed) {
		t.Fatal("an empty conversation id must never be gated")
	}
}

// Recording is only triggered by a deadline, so gate the durableFold path that
// records: a machine render after a NON-deadline failure must not close the
// gate, or a single proxy restart would silence the summariser forever.
func TestFoldGateRecordsOnlyDeadlineFailures(t *testing.T) {
	const conv, size = "conv-B", 200_000
	for _, e := range []error{
		errors.New("AI proxy is not ready"),
		errors.New("summary request failed: 503 Service Unavailable"),
	} {
		if foldSummariserDeadlineMissed(e) {
			t.Fatalf("refusing to record %q is what keeps a proxy restart from silencing the summariser", e)
		}
	}
	if foldSummariserDeadlineMissed(errors.New("summary request failed: context deadline exceeded")) {
		foldDeadlineMisses.record(conv, size)
	}
	defer foldDeadlineMisses.forget(conv)
	if foldDeadlineMisses.affordSummariser(conv, size) {
		t.Fatal("a deadline failure must close the gate at that prefix size")
	}
}
