package ai

import "testing"

// TestWindowPolicyTargetDeductsTheOverhead pins the target formula:
//
//	target = (trigger - promptOverheadTokens) * 2/3 + promptOverheadTokens
//
// The 2/3 applies to the HISTORY share only. The system prompt (20-40K tokens,
// measured live) plus the tool schemas ride on every request and folding cannot
// shrink them, so charging them to history makes the ratio a fiction and folds
// far harder than intended.
//
// Worked example (the user's): a 150000-token trigger and a 30000-token system
// prompt give (150000-30000)*2/3 + 30000 = 110000 — the fold keeps 80000 tokens
// of history plus the 30000 the request costs by itself.
func TestWindowPolicyTargetDeductsTheOverhead(t *testing.T) {
	for _, trigger := range []int{60_000, 100_000, 150_000, 216_000, 258_048} {
		got := windowPolicyTargetTokens(trigger)
		want := (trigger-promptOverheadTokens)*2/3 + promptOverheadTokens
		if trigger <= promptOverheadTokens {
			want = trigger * 2 / 3
		}
		if got != want {
			t.Fatalf("trigger %d: target %d, want %d", trigger, got, want)
		}
		if got >= trigger {
			t.Fatalf("trigger %d: target %d sits at/above the trigger — the fold would have nothing to remove", trigger, got)
		}
		// The HISTORY share of the target is exactly 2/3 of the history share of
		// the trigger: the ratio applies to what compaction can shrink.
		histIn := trigger - promptOverheadTokens
		histOut := got - promptOverheadTokens
		if histIn > 0 {
			if d := histOut*3 - histIn*2; d > 3 || d < -3 {
				t.Fatalf("trigger %d: history share %d is not 2/3 of %d (delta %d)", trigger, histOut, histIn, d)
			}
		}
		// The target is NOT 2/3 of the trigger: the overhead is added back whole,
		// so it is strictly more than the naive form.
		if naive := trigger * 2 / 3; got <= naive {
			t.Fatalf("trigger %d: target %d <= naive 2/3 %d — the overhead must be added back, not taxed", trigger, got, naive)
		}
	}
	// The formula is exercised above for the case it owns: NO usable configured
	// target. With one, the configured target wins — see
	// TestConfiguredTargetGovernsOverTheWindowFormula.
	trig2, tgt2 := ecoWindowPolicy(150_000, 0, 262_144)
	if want := (trig2-promptOverheadTokens)*2/3 + promptOverheadTokens; tgt2 != want {
		t.Fatalf("262144 window, no configured target: got %d, want %d from the trigger %d", tgt2, want, trig2)
	}
	t.Logf("262144 -> trigger %d target %d (naive 2/3 would be %d)", trig2, tgt2, trig2*2/3)
}

// TestConfiguredTargetGovernsOverTheWindowFormula pins the operator's authority
// over the target.
//
// The trigger is a statement about WHEN to act, and only the model's window can
// say when: 150000 on a 128K model can never fire, and 150000 on a 262144 model
// folds a 147K conversation to a fragment. So the window policy raises it.
//
// The target is a statement about how much context the operator wants to KEEP,
// and the window does not get to overrule it. Raising it is not free, because
// the fold's hysteresis floor is a fraction of the TARGET
// (ultracaveMinFoldProgressPercent): raising 50000 to 157333 raises the floor
// from 2500 to 7867, and a fold that buys less than the floor is REFUSED. Live
// trace, conv fb3a4de4204d715e90863d9f, 2026-11-28 12:55:43:
//
//	view 460686 tokens, target 157333, boundary 11 of 180 buys only 1672 tokens
//	(< floor 2500, 5% of target) — not compaction; pair stays byte-identical
//
// i.e. a conversation at 1.75x its window where no fold is legal at all. The
// configured target keeps the floor where the operator put it.
func TestConfiguredTargetGovernsOverTheWindowFormula(t *testing.T) {
	// The deployment's own pair: config 150000/50000 on a 262144 window.
	trig, tgt := ecoWindowPolicy(150_000, 50_000, 262_144)
	if tgt != 50_000 {
		t.Fatalf("configured target 50000 was overridden to %d (window %d) — the operator's KEEP-level is not the window's to set", tgt, 262_144)
	}
	if trig <= 150_000 {
		t.Fatalf("trigger %d: the window must still RAISE the trigger (150000 on 262144 sits at 57%% of the window)", trig)
	}
	// THE FLOOR FOLLOWS THE TARGET, and that is half the point. The hysteresis
	// floor is ultracaveMinFoldProgressPercent of the target, so raising the
	// target 50000 -> 157333 raised the floor 2500 -> 7866 and made whole
	// classes of fold illegal. The configured target keeps the floor at 2500:
	// three times more folds are legal than the raised number allowed.
	floor := ultracaveMinFoldProgressTokens(tgt)
	if floor != 2_500 {
		t.Fatalf("target %d must give a progress floor of %d%% = 2500, got %d", tgt, ultracaveMinFoldProgressPercent, floor)
	}
	if raised := ultracaveMinFoldProgressTokens(157_333); raised != 7_866 {
		t.Fatalf("the raised target's floor must be 7866 (5%% of 157333), got %d", raised)
	}
	// And the honest limit of what the target change buys: the live refusal
	// "boundary 11 of 180 buys only 1672 tokens" is refused at floor 2500
	// AS WELL. That fold is not blocked by the floor being 7866; it is blocked
	// because the storage layer clamps the fold boundary to the newest user
	// row, and everything the view carries sits AFTER that row. The floor is
	// doing its job — 1672 tokens is not compaction. The unshrinkable tail
	// needs the crossing fold (see TestCrossingFoldKeepsTheUserRowLive).
	if floor <= 1_672 {
		t.Fatalf("floor %d at target %d: a 1672-token fold would be legal, so this test's premise about the live refusal is wrong", floor, tgt)
	}
	// A configured target above the (raised) trigger is not usable: a fold with
	// nothing to remove is refused by that same floor, so it falls back.
	if _, tgt := ecoWindowPolicy(150_000, 300_000, 262_144); tgt >= trig {
		t.Fatalf("target at/above trigger %d: got %d — must fall back to a foldable target", trig, tgt)
	}
}

// TestUnknownWindowKeepsTheConfiguredPair pins the case the operator asked
// about: a model that declares NO context window. There the window has no basis
// to invent a policy, so the configured pair must survive untouched — the
// target in config is the target that is used.
func TestUnknownWindowKeepsTheConfiguredPair(t *testing.T) {
	trig, tgt := ecoWindowPolicy(150_000, 50_000, 0)
	if trig != 150_000 || tgt != 50_000 {
		t.Fatalf("unknown window: got (%d,%d), want the configured (150000,50000)", trig, tgt)
	}
	// Degenerate configured pairs still cannot survive: target >= trigger means
	// the fold has nothing to remove.
	for _, cfg := range [][2]int{{150_000, 150_000}, {150_000, 200_000}, {150_000, 0}} {
		_, tgt := ecoWindowPolicy(cfg[0], cfg[1], 0)
		if tgt <= 0 || tgt >= cfg[0] {
			t.Fatalf("configured %+v on an unknown window left target %d — must fall back below the trigger", cfg, tgt)
		}
	}
}

// TestTickTargetArmWhenTheFoldMissedTarget pins the second stage: a conversation
// that has a checkpoint pair fires the tick when its sent view is above
// compaction's target, even below the trigger — the target IS the bar, so
// "target not reached" is the trigger. Bounded by the fold's progress floor,
// below which a fold cannot pay for its write and the tick must stay quiet.
func TestTickTargetArmWhenTheFoldMissedTarget(t *testing.T) {
	const trigger, target = 216_000, 157_333
	floor := ultracaveMinFoldProgressTokens(target)

	// Below the trigger and at the bar: quiet.
	if tickNeedsFold(150_000, target, trigger, target) {
		t.Fatalf("a view exactly at the target must not fire the tick")
	}
	// The live miss: a fold landed at 213534 against a 157333 target, and the
	// next tick must notice. Midpoint (157333+216000)/2 = 186666.
	if !tickNeedsFold(150_000, 213_534, trigger, target) {
		t.Fatalf("a view of 213534 against a 157333 target must fire the tick — " +
			"the last fold missed its target and nothing else in the gate notices (live, conv d8c14767fd8381fee14229d7, 2026-11-29 23:46:07)",
		)
	}
	// Over the bar by less than the floor: the fold cannot pay for the write.
	if tickNeedsFold(150_000, target+floor/2, trigger, target) {
		t.Fatalf("a view under the progress floor must not fire the tick — the fold would be refused every turn")
	}
	// Over the floor but under the MIDPOINT: a fold here is real work, and the
	// context still has room. Firing here is the fold-a-turn-later churn that
	// rewrites the prompt head and pins cache_read at 21521.
	if tickNeedsFold(150_000, target+floor, trigger, target) {
		t.Fatalf("a view at target+floor (%d) sits under the midpoint %d — the tick must stay quiet",
			target+floor, (target+trigger)/2)
	}
	// The trigger arm still governs with a pair present.
	if !tickNeedsFold(trigger+1, 10, trigger, target) {
		t.Fatalf("lastPT over the trigger must fire regardless of the target")
	}
}

// TestTickTargetArmAppliesToANewConversation closes the gap the owner named:
// the target arm used to be passed ONLY when a checkpoint pair existed, so a
// young conversation sat invisible from its target (config 50000) to the
// raised trigger (216000) — ~166K tokens of growth the tick logged
// "both below trigger - skip" through, with the only compaction left being the
// emergency one the preemptive guard raises inside the LLM loop. Measured on
// conv d8c14767fd8381fee14229d7: 15:39:45 → 15:49:45, 17:14:22 → 17:24:22,
// 23:46:07 → 23:56:07, ten minutes each on the user's turn.
//
// With the configured target now the real target, the arm's midpoint is
// (50000+216000)/2 = 133000, comfortably under the guard's emergency line
// (~214631 on a 262144 window), so a young conversation folds at 133K instead
// of at the provider's refusal.
func TestTickTargetArmAppliesToANewConversation(t *testing.T) {
	const trigger, target = 216_000, 50_000
	// Just above the target, well under the midpoint: quiet, and correct —
	// folding here would be the every-turn churn.
	if tickNeedsFold(60_000, 60_000, trigger, target) {
		t.Fatalf("a view of 60000 against target 50000 sits under the midpoint %d — the tick must stay quiet",
			(target+trigger)/2)
	}
	// Past the midpoint: fires, with NO pair in sight. The gate passes the
	// target unconditionally now, and the fold it fires is the bootstrap fold.
	if !tickNeedsFold(120_000, 140_000, trigger, target) {
		t.Fatalf("a view of 140000 (over the midpoint %d) must fire the tick — the alternative is the "+
			"guard's emergency fold at ~214631, ten minutes of the user's turn", (target+trigger)/2)
	}
	// No target at all (caller passes none): the trigger alone governs.
	if tickNeedsFold(120_000, 140_000, trigger) {
		t.Fatalf("with no target the trigger alone governs")
	}
}
