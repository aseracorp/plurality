package ai

import (
	"testing"
)

// The end-to-end shape of fix #2: once the summariser has missed its ceiling at
// a given prefix size, the NEXT fold must not post a model request at all — and
// must still fold, because a fold that skips the model is only a win if the
// rows it evicts are still represented afterwards.
//
// Driven through the production entry point (CompactConversationMachineOnly with
// a chat target, the shape tool_loop.go uses on context-length recovery) so the
// gate is exercised where it lives, inside durableFold, not beside it.
func TestFoldSkipsTheSummariserAfterADeadlineMissAndStillFolds(t *testing.T) {
	ctx, _, convID := ucDB(t)
	t.Cleanup(func() { foldDeadlineMisses.forget(convID) })
	model := ucSeedActionModel(t, "uc-deadline-gate", 262_144, nil)

	var posts []StandardChatRequest
	echo := &appendEchoRows{}
	srv := newAppendProbeProxy(t, &posts, "GATE-SECTION-77f2", echo)
	oldBase, prevReady := LiteLLMBaseURL, litellmReady.Load()
	LiteLLMBaseURL = srv.URL
	litellmReady.Store(true)
	t.Cleanup(func() {
		LiteLLMBaseURL = oldBase
		litellmReady.Store(prevReady)
	})

	gen := ucChainHistory("gate generation one", 60, 2_000)
	echo.rows = ucUserTexts(gen)
	ucPush(t, ctx, convID, gen...)
	view := ucLLMView(t, ctx, convID)
	conv := ucConvOf(t, ctx, convID, view, model)
	target := ucTarget(conv, model)

	// --- fold 1: nothing recorded, so the model is asked ----------------------
	if _, err := CompactConversationMachineOnly(ctx, convID, view, PriorSummaryFromView(view), 4, target); err != nil {
		t.Fatalf("fold 1: %v", err)
	}
	if len(posts) == 0 {
		t.Fatal("fold 1 posted no summary request: the fixture never reaches the summariser, so it cannot prove the gate")
	}
	askedBefore := len(posts)

	// More history, so fold 2 has a real fold set: without it the entry point
	// returns "nothing to fold" and the test would prove nothing about the gate.
	gen2 := ucChainHistory("gate generation two", 60, 2_000)
	echo.rows = ucUserTexts(gen2)
	ucPush(t, ctx, convID, gen2...)

	// --- the failure the live conversation actually hit -----------------------
	// The prefix the summariser could not finish, measured the way durableFold
	// measures it.
	missedAt := SentViewTokens(ucLLMView(t, ctx, convID))
	foldDeadlineMisses.record(convID, missedAt)

	// --- fold 2: same size or bigger, so the model must NOT be asked ----------
	view = ucLLMView(t, ctx, convID)
	before := len(posts)
	folded, err := CompactConversationMachineOnly(ctx, convID, view, PriorSummaryFromView(view), 4, target)
	if err != nil {
		t.Fatalf("fold 2: %v", err)
	}
	if len(posts) != before {
		t.Fatalf("the fold paid for the model again after a deadline miss at the same prefix size: %d new posts (asked %d before)", len(posts)-before, askedBefore)
	}
	if folded <= 0 {
		t.Fatal("the gate skipped the model AND skipped the fold: the evicted rows would have no representation")
	}
	if got := ucSummaryText(t, ctx, convID); got == "" {
		t.Fatal("fold 2 stored no roll-up: the machine render must still write the archive")
	}

	// --- and the gate is open again once the memory is gone -------------------
	// The memory is in-process by design: after a restart the queue and the
	// conversation have both moved on, so the fold pays for the model again.
	// Whether a fold then ASKS is pinned above by fold 1 (nothing recorded, so
	// the summariser was posted to) and the size comparison is pinned in both
	// directions by TestFoldDeadlineMemoryBlocksAtOrAboveTheFailedPrefixOnly —
	// asserting a third fold here would only re-test the boundary picker.
	foldDeadlineMisses.forget(convID)
	if live := SentViewTokens(ucLLMView(t, ctx, convID)); !foldDeadlineMisses.affordSummariser(convID, live) {
		t.Fatalf("the gate is still closed after the memory was dropped (view %d tokens): one timeout would silence the summariser for the life of the process", live)
	}
}
