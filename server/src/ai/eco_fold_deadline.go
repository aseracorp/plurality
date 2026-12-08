package ai

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// eco_fold_deadline.go — the fold's memory of a summariser that could not finish.
//
// WHY THIS EXISTS. The stage-1 summariser replays the conversation's own prefix
// so the answer is a cache hit (buildSummaryRequestFromView — the owner's
// design, and the reason a fold is affordable at all). The price of that shape
// is that the summary request is as large as the context it exists to shrink:
// live, conv 968e6f85aa33fe06c2beee68 on 2026-12-08 shipped 446 rows /
// ~222913 tokens to summarise 257 rows. On a 20B model behind one slot that is
// minutes of queue plus minutes of prefill, and the client's ceiling
// (summaryHTTPTimeout) bounds the ROUND-TRIP, not the GPU's work: the engine
// finished the prompt (9298 tokens generated) and Plurality had already gone.
//
// A missed deadline is not a transient like a 500. It says the summariser cannot
// afford THIS prefix at THIS size, and between folds the prefix only grows. So
// re-issuing the same call on the next tick re-pays the same minutes of GPU for
// the same discarded answer. Measured on the live conversation: two 231234-token
// prompts and 18298 output tokens spent inside one fold, both thrown away, and
// then the tick re-fired it again because the machine-render fold missed its
// target ("the last fold missed its target, compacting again", #229) — a loop
// with no memory, until the user cancelled the turn by hand.
//
// THE RULE. When a fold's summariser misses its deadline, remember the prefix
// size it missed at. While the replayable prefix is at or above that size, the
// fold skips the LLM and goes straight to the machine render: it costs no GPU,
// it still shrinks the representation (the render's own "provably shrinks" cap),
// and the rows are never lost. The memory CLEARS ITSELF as soon as the prefix
// is smaller than what failed — which is what a successful machine fold does —
// so the next fold pays for the model again. Nothing expires on a timer: the
// predicate is a comparison against the very quantity that caused the failure.
//
// It is per-conversation, in memory, and deliberately NOT durable: a restart
// re-tries the model, which is the right behaviour after the queue and the
// conversation have both moved on.

// summariserDeadlineMiss remembers, per conversation, the replayable-prefix size
// at which the fold's summariser last blew its ceiling.
type summariserDeadlineMiss struct {
	mu     sync.Mutex
	misses map[string]int
}

var foldDeadlineMisses = &summariserDeadlineMiss{misses: make(map[string]int)}

// record notes that summarising a prefix of `prefixTokens` did not finish
// inside the ceiling. Only deadline/timeout failures qualify — see
// foldSummariserDeadlineMissed.
func (m *summariserDeadlineMiss) record(conversationID string, prefixTokens int) {
	if conversationID == "" || prefixTokens <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// The WORST (largest) prefix seen: a smaller recorded miss would let a
	// fold re-try a call bigger than the one that just failed.
	if prefixTokens > m.misses[conversationID] {
		m.misses[conversationID] = prefixTokens
	}
}

// affordSummariser reports whether the fold should pay for the model. It does
// when nothing has failed yet, or when the prefix to replay is now SMALLER than
// the prefix that failed — the failure's own measure, read against today's size.
func (m *summariserDeadlineMiss) affordSummariser(conversationID string, prefixTokens int) bool {
	if conversationID == "" {
		return true
	}
	m.mu.Lock()
	missed, seen := m.misses[conversationID]
	m.mu.Unlock()
	if !seen || missed <= 0 {
		return true
	}
	return prefixTokens < missed
}

// size is the accessor for the log line: the number that failed is the number
// the operator needs to see next to the number being attempted now.
func (m *summariserDeadlineMiss) size(conversationID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.misses[conversationID]
}

// forget is the test/reset hook: a conversation whose fold succeeded needs no
// memory, and a restart drops the whole map by construction.
func (m *summariserDeadlineMiss) forget(conversationID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.misses, conversationID)
}

// foldDeadlineMissSize is the package-level accessor used by durableFold's log.
func foldDeadlineMissSize(conversationID string) int {
	return foldDeadlineMisses.size(conversationID)
}

// foldSummariserDeadlineMissed reports whether a stage-1 failure is a deadline
// (the summariser could not finish in time) rather than a transient the next
// tick should simply retry.
//
// Deliberately narrow. A proxy that is DOWN ("AI proxy is not ready") or a
// non-200 says nothing about affordability, and the next fold should try the
// model again — those failures cost nothing when they fail fast. Only a ceiling
// that was reached says "this is too big to finish".
func foldSummariserDeadlineMissed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// The streamed path's equivalent of a ceiling: the engine stopped sending.
	// Wiring this is not cosmetic — without it the gate below never engages on a
	// stalled engine and the loop this file exists to stop comes back silently,
	// because a stalled stream is now the NORMAL way a summary fails to finish.
	//
	// context.Canceled is deliberately NOT in this list: a cancelled turn or a
	// shutting-down server teaches nothing about affordability, and recording it
	// would silence the summariser because someone pressed stop.
	if errors.Is(err, ErrStreamIdleTimeout) {
		return true
	}
	// net/http re-wraps a mid-flight deadline into a *url.Error whose message
	// carries the phrase and loses the sentinel, so the string is the only
	// thing left to test.
	return strings.Contains(err.Error(), "context deadline exceeded")
}
