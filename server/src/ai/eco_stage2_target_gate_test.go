package ai

import (
	"strings"
	"testing"
)

// TestArchiveShrinkIsTheLever pins the owner's rule: the target is the DECISIVE
// factor for invoking stage 2 and stage 3, not a signal to do the same thing
// again. A stage that shrinks only the archive runs when the archive is over the
// room the live tail leaves. Never otherwise.
//
// The live shape this refuses (conv 968e6f85aa33fe06c2beee68, 2026-12-09): stage
// 1 left the view at 77285 tokens with 68 live rows against target 50000, so the
// keep-level is 150000 chars and the tail alone is 231855. The old gate asked
// only "is the view still over target?", which is true for EVERY possible summary
// because the tail is already over it — so stage 2 replayed 260 messages (7416
// output tokens, 320s), could only grow the archive, and its own gate then sent
// stage 3 into a deadline. Three calls, nineteen minutes, one row folded.
func TestArchiveShrinkIsTheLever(t *testing.T) {
	const keep = 50000 * summaryCharsPerToken // the live deployment: 150000 chars
	cases := []struct {
		name        string
		archive     int
		tail        int
		target      int
		wantRefused bool
		why         string
	}{
		{
			name:        "the live failure: the tail alone is over the keep-level",
			archive:     90_000,
			tail:        77285 * summaryCharsPerToken,
			target:      keep,
			wantRefused: true,
			why:         "keep-level",
		},
		{
			name:        "a tail exactly at the keep-level leaves no room",
			archive:     90_000,
			tail:        keep,
			target:      keep,
			wantRefused: true,
			why:         "keep-level",
		},
		{
			name:        "archive inside the room the tail leaves: not the fat part",
			archive:     60_000,
			tail:        20000 * summaryCharsPerToken,
			target:      keep,
			wantRefused: true,
			why:         "not the fat part",
		},
		{
			name:        "archive over the room: the healthy escalation, must run",
			archive:     200_000,
			tail:        20000 * summaryCharsPerToken,
			target:      keep,
			wantRefused: false,
		},
		{
			name:        "a fat archive runs even with a hair of room",
			archive:     90_001,
			tail:        keep - 1,
			target:      keep,
			wantRefused: false,
		},
		{
			name:        "no configured keep-level: nothing to be decisive about",
			archive:     10_000_000,
			tail:        10_000_000,
			target:      0,
			wantRefused: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason := archiveShrinkIsTheLever(c.archive, c.tail, c.target)
			if got := reason != ""; got != c.wantRefused {
				t.Fatalf("archiveShrinkIsTheLever(archive=%d, tail=%d, target=%d) = %q, want refused=%v",
					c.archive, c.tail, c.target, reason, c.wantRefused)
			}
			if c.why != "" && !strings.Contains(reason, c.why) {
				t.Fatalf("the refusal must name %q, got %q", c.why, reason)
			}
		})
	}
}

// TestLadderStageGatesReadTheViewTheTickReads keeps the tick's numbers and the
// stages' numbers honest to each other, in their own units (the tick counts
// tokens, the lever counts chars): both look at the SAME view and must agree on
// where the overshoot lives.
//
// Reading the live trace this way is what locates the defect INSIDE one fold
// pass rather than across ticks: at 77285 the tick already stands down on its
// own midpoint bar (77285*2 < 50000+216000), so the waste was never a re-fire —
// it was stage 2 and stage 3, both invoked against a gap neither can close.
func TestLadderStageGatesReadTheViewTheTickReads(t *testing.T) {
	const keepChars = 50000 * summaryCharsPerToken
	if !tickNeedsFold(182495, 173127, 216000, 50000) {
		t.Fatal("the tick must fire pre-fold (view 173127 >= midpoint 133000): the fold was right, the stage gates were not")
	}
	if tickNeedsFold(182495, 77285, 216000, 50000) {
		t.Fatal("the tick must NOT re-fire at 77285 (midpoint 133000) — that bar already works")
	}
	if reason := archiveShrinkIsTheLever(90_000, 173127*summaryCharsPerToken, keepChars); reason == "" {
		t.Fatal("with the tail over the keep-level the archive stages must refuse: same view, same verdict as the tick")
	}
	if reason := archiveShrinkIsTheLever(400_000, 20000*summaryCharsPerToken, keepChars); reason != "" {
		t.Fatalf("a fat archive with a short tail must be allowed to shrink: %q", reason)
	}
}
