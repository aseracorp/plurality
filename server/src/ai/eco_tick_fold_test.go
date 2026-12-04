package ai

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/db"
	"github.com/azukaar/plurality/src/utils"
)

// eco_tick_fold_test.go — the NO-CHECKPOINT-PAIR path, i.e. the path EVERY
// NEW CONVERSATION runs on. Live evidence, conv a44a43258742259a60be242d
// (sub-agent, 68 rows seq 0..67, sum(compacted)=0, NO pair, max
// prompt_tokens 52709), /app/data/server.log 2026-11-21:
//
//	10:51:02 [Eco] conv a44a43258742259a60be242d BOOTSTRAP compaction: sent view 46331
//	               tokens over tail budget (100000 chars) with no checkpoint pair,
//	               lastPT=52709 below trigger=150000 — compacting toward target=50000
//	10:51:02 [Eco] conv a44a43258742259a60be242d cutoff=67 (of 68 messages), prior checkpoint end=-1
//	10:51:47 [Eco] conv a44a43258742259a60be242d durable fold removed 0 rows (cutoff=67 of 68)
//	12:35:19 [Eco] capping tail by budget: kept 15 msgs / 221162 chars (budget 100000, start idx 530)
//
// Three defects pinned here:
//   - capTail's tool/assistant-wall fallback anchor was unbounded: 221162
//     chars shipped on a 100000-char budget (TestCapTailToolWallBoundedByBudget);
//   - the tick fold's boundary came from findCutoffIndex's prompt_tokens
//     arithmetic even with NO pair, so targetDrop=2709 picked cutoff=67 of 68
//     — fold EVERYTHING older than the newest turn — on a view (46331) that
//     already fit the target (50000) (TestTickFoldBoundaryNoPair*);
//   - the fold must obey the hysteresis floor, or it rewrites the prompt
//     head every turn for ~2 rows (cache_read=24137 FLAT across 8 turns
//     while tok_before grew 31949 -> 107780, ttfb_ms 4475 -> 74034)
//     (TestTickFoldBoundaryHysteresisRefusesTinyFold).

// captureStdlibLog redirects the standard logger (utils.Log writes through
// log.Println) into a buffer for the duration of the test.
func captureStdlibLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })
	return &buf
}

// wallTurn2: an assistant(tool_call)+tool row pair with NO user row — the
// mid-turn shape of an agent chat.
func wallTurn2(n, chars int) []utils.Message {
	callID := "wall2_" + itoa(n)
	asst := utils.Message{Role: "assistant", Content: utils.NewTextContent("wall " + itoa(n))}
	asst.ToolCalls = []utils.ToolCall{{ID: callID, Type: "function",
		Function: utils.FunctionCall{Name: "system_tools__shell_exec", Arguments: "{}"}}}
	tool := mkMsg("tool", strings.Repeat("z", chars), "system_tools__shell_exec")
	tool.ToolCallID = callID
	return []utils.Message{asst, tool}
}

// liveSubagentShape builds the exact storage shape of the live conversation:
// the ONLY user row is seq 0 (the sub-agent task), every later row is
// assistant/tool, the newest assistant carries maxPT as prompt_tokens.
func liveSubagentShape(rows, chars, maxPT int) []utils.Message {
	msgs := []utils.Message{{Role: "user", Content: utils.NewTextContent("sub-agent task")}}
	assts := 0
	for i := 1; i < rows; i++ {
		if i%2 == 0 {
			m := mkMsg("tool", strings.Repeat("x", chars), "system_tools__shell_exec")
			msgs = append(msgs, m)
			continue
		}
		m := mkMsg("assistant", strings.Repeat("a", chars), "")
		assts++
		m.PromptTokens = maxPT * assts / 32
		msgs = append(msgs, m)
	}
	if len(msgs) > 1 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "assistant" {
				msgs[i].PromptTokens = maxPT
				break
			}
		}
	}
	return msgs
}

// bootTurn: user -> assistant(tool_call) -> tool(result), one complete turn.
// LIVES HERE since the bootstrap-cap tests were removed; the no-pair fold
// fixtures below are its only users.
func bootTurn(n int, toolChars int) []utils.Message {
	callID := "call_" + itoa(n)
	user := utils.Message{Role: "user", Content: utils.NewTextContent("turn " + itoa(n))}
	asst := utils.Message{Role: "assistant", Content: utils.NewTextContent("run " + itoa(n))}
	asst.ToolCalls = []utils.ToolCall{{ID: callID, Type: "function",
		Function: utils.FunctionCall{Name: "system_tools__shell_exec", Arguments: "{}"}}}
	tool := mkMsg("tool", strings.Repeat("r", toolChars), "system_tools__shell_exec")
	tool.ToolCallID = callID
	return []utils.Message{user, asst, tool}
}

// TestTickFoldBoundarySubagentShapeCrosses: the live 68-row shape (user row
// ONLY at 0).
//
// THE OLD INVARIANT WAS "REFUSE IT LOUDLY", and pre-crossing that was the right
// answer for the storage layer: the newest-user-row FLOOR leaves no legal live
// window, so the fold returned 0 rows. What that cost is in /app/data/server.log
// for conv a44a43258742259a60be242d, 2026-11-21 10:51:02: a SUB-AGENT
// conversation, 68 rows, cutoff=67 of 68, "durable fold removed 0 rows" — the
// tick asked for a fold 12 times and the request never shrank, because a
// sub-agent run has ONE user row (the task) and its whole history is the tool
// wall BEHIND the floor.
//
// The crossing fold changes the invariant: the shape is FOLDABLE, keeping the
// task row LIVE and folding the wall behind it. Refusing it is now the bug, so
// the assertion is inverted, and it is inverted on the boundary picker (the
// pure function), which is where the refusal lived.
func TestTickFoldBoundarySubagentShapeCrosses(t *testing.T) {
	msgs := liveSubagentShape(100, 2_100, 52_709)
	if SentViewTokens(msgs) <= 50_000 {
		t.Fatalf("fixture must be over the fold target: %d tokens", SentViewTokens(msgs))
	}
	lu := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && !db.IsCheckpointMessage(msgs[i]) {
			lu = i
			break
		}
	}
	if lu != 0 {
		t.Fatalf("fixture: the sub-agent shape is the user row ONLY at index 0, got %d", lu)
	}
	got := tickFoldBoundary(msgs, 52_709, 50_000, -1)
	// The tick folds TOWARD THE TARGET, so the boundary lands INSIDE the wall:
	// the task row stays live, the OLDER wall goes to the roll-up, the newest
	// rows stay live. len(msgs) would fold the whole wall (annihilation);
	// anything at or below lu is the old refusal this test replaces.
	if got <= lu {
		t.Fatalf("sub-agent shape gave boundary %d, want one PAST the floor %d — the newest user row is the FLOOR and the whole wall is BEHIND it, so the crossing is the ONLY fold this shape can get. Refusing it is the live 12-folds-for-0-rows loop of conv a44a43258742259a60be242d.", got, lu)
	}
	if got >= len(msgs) {
		t.Fatalf("sub-agent shape gave boundary %d, want it INSIDE the wall (len=%d) — folding every row leaves the model the task and a roll-up: the annihilation shape, not compaction", got, len(msgs))
	}
}

// TestEcoTickFoldsSubagentBootstrapShape: the whole tick, end to end, on the
// live shape.
//
// THE OLD INVARIANT WAS "REFUSE LOUDLY, MINT NO PAIR", and the reason it was
// right is in /app/data/server.log for conv a44a43258742259a60be242d,
// 2026-11-21 10:51:02: the tick asked for a fold (cutoff=67 of 68), the storage
// layer refused (NO_USER_ROW_FLOOR) and printed NOTHING, and the conversation
// grew without ever shrinking — the loop ran 12 times for 0 rows.
//
// The crossing fold changes what the right answer is: a sub-agent run has ONE
// user row (the task) and its entire history is the tool wall BEHIND the floor,
// so the crossing — task row LIVE, wall folded — is the only durable shrink it
// can get. The invariants this test guarded are asserted in their surviving
// form: the machine-only fold is deterministic, the refusal contract (a fold
// that cannot pay for its write writes nothing) is tested by
// TestCrossingFoldRefusedWhenWallIsSmall, and the durable effect of a fold that
// DOES pay for itself is asserted here.
func TestEcoTickFoldsSubagentBootstrapShape(t *testing.T) {
	ctx, d, convID := ucDB(t)
	if _, err := d.Exec(`UPDATE conversations SET model_selected = ? WHERE id = ?`,
		`{"eco_mode":true}`, convID); err != nil {
		t.Fatalf("set eco mode: %v", err)
	}
	ucPush(t, ctx, convID, liveSubagentShape(100, 2_100, 120_000)...)
	before := ucLLMView(t, ctx, convID)
	beforeTokens := SentViewTokens(before)

	buf := captureStdlibLog(t)
	runEcoSummary(ctx, convID)
	logged := buf.String()

	after := ucLLMView(t, ctx, convID)
	// THE SHRINK: the tick must remove a real fraction of the wire, which is
	// what the live shape never did (12 folds, 0 rows, view 46331 tokens flat).
	afterTokens := SentViewTokens(after)
	if afterTokens >= beforeTokens {
		t.Fatalf("the tick removed nothing from the sub-agent shape: view %d -> %d tokens. The newest user row is the FLOOR and the whole wall is behind it, so the crossing (keep the task live, fold the wall) is the only durable shrink this conversation has; refusing it is the live 12-folds-for-0-rows loop.\nlog:\n%s",
			beforeTokens, afterTokens, logged[max(0, len(logged)-2_000):])
	}
	// THE TASK ROW STAYS LIVE: the crossing keeps the newest user row in the
	// window, so the sub-agent's instruction is never summarised away.
	liveUserRows := 0
	for _, m := range after {
		if m.Role == "user" && !db.IsCheckpointMessage(m) {
			liveUserRows++
		}
	}
	if liveUserRows != 1 {
		t.Fatalf("%d live user rows after the fold, want exactly 1 (the task) — the crossing keeps the newest user row LIVE", liveUserRows)
	}
	// THE WALL GOES TO THE ROLL-UP: the pair exists and carries content.
	pairRows := 0
	for _, m := range after {
		if db.IsCheckpointMessage(m) {
			pairRows++
		}
	}
	if pairRows != 2 {
		t.Fatalf("%d checkpoint rows after the fold, want 2 (the crossing mints the pair that carries the wall)", pairRows)
	}
	if txt := ucSummaryText(t, ctx, convID); strings.TrimSpace(txt) == "" {
		t.Fatalf("the pair carries no roll-up — %d tokens folded are represented by nothing", beforeTokens-afterTokens)
	}
	// The tick says which fold it ran, so the live 0-row fold stays attributable.
	if !strings.Contains(logged, "crossing fold") {
		t.Fatalf("the tick must log the crossing fold by name (the live fold was unattributable).\nlog:\n%s", logged[max(0, len(logged)-2_000):])
	}
	t.Logf("sub-agent shape: view %d -> %d tokens, task row live, pair minted, %d tokens folded to the roll-up",
		beforeTokens, afterTokens, beforeTokens-afterTokens)
}

// TestTickFoldBoundaryNoPairRefusesFittingView: the NO-PAIR RULE in its
// refusing direction. lastPT=12000 > target 10000 makes findCutoffIndex's
// arithmetic (targetDrop=2000) happily return a late cutoff — that is exactly
// how a 46331-token view with lastPT=52709 got cutoff=67 of 68 on a brand-new
// conversation. When the SENT VIEW (the measure the frozen path ships) already
// fits the target, the answer is -1: no fold, pair byte-identical.
func TestTickFoldBoundaryNoPairRefusesFittingView(t *testing.T) {
	var msgs []utils.Message
	for i := 0; i < 12; i++ {
		tr := bootTurn(i, 2_000)
		tr[1].PromptTokens = 1_000 * (i + 1)
		msgs = append(msgs, tr...)
	}
	target := 10_000
	view := SentViewTokens(msgs)
	if view > target {
		t.Fatalf("fixture must FIT the target: view %d tokens > %d", view, target)
	}
	lastPT := 12_000
	if cut := findCutoffIndex(msgs, lastPT, target, -1); cut <= 0 {
		t.Fatalf("fixture must be a shape the PT arithmetic cuts (got %d) — that is what the no-pair rule exists to ignore", cut)
	}
	if got := tickFoldBoundary(msgs, lastPT, target, -1); got != -1 {
		t.Fatalf("no-pair view %d fitting target %d: boundary %d, want -1 — folding here churns the prompt head "+
			"(live: view 46331 < target 50000, cutoff=67 of 68, conv a44a43258742259a60be242d 10:51:02)",
			view, target, got)
	}
}

// TestTickFoldBoundaryNoPairUsesBootstrapCutoff: the NO-PAIR RULE in its
// folding direction — the boundary comes ONLY from bootstrapCutoff (the char
// measure the view ships), and the PT arithmetic's late cutoff (fold
// everything older than the newest turn) is NOT used.
func TestTickFoldBoundaryNoPairUsesBootstrapCutoff(t *testing.T) {
	var msgs []utils.Message
	for i := 0; i < 60; i++ {
		tr := bootTurn(i, 2_000)
		tr[1].PromptTokens = 500 * (i + 1)
		msgs = append(msgs, tr...)
	}
	target := 10_000
	view := SentViewTokens(msgs)
	if view <= target {
		t.Fatalf("fixture must be over target: view %d tokens", view)
	}
	lastPT := 30_000
	ptCutoff := findCutoffIndex(msgs, lastPT, target, -1)
	if ptCutoff < 0 {
		t.Fatal("fixture must be a shape the PT arithmetic cuts")
	}
	want := bootstrapCutoff(msgs, target)
	if want <= 0 {
		t.Fatal("bootstrapCutoff must give a boundary on an over-target view")
	}
	got := tickFoldBoundary(msgs, lastPT, target, -1)
	if got != want {
		t.Fatalf("no-pair boundary = %d, want bootstrapCutoff %d (findCutoffIndex gives %d)", got, want, ptCutoff)
	}
	if got >= ptCutoff {
		t.Fatalf("boundary %d is not older-side than the PT cutoff %d — the fold must not fold-everything-toward-target", got, ptCutoff)
	}
	if msgs[got].Role != "user" {
		t.Fatalf("boundary %d lands on %q, must land on a user row", got, msgs[got].Role)
	}
	if bought := ultracaveFoldProgressTokens(msgs, got); bought < ultracaveMinFoldProgressTokens() {
		t.Fatalf("accepted boundary %d buys %d tokens, under the hysteresis floor %d",
			got, bought, ultracaveMinFoldProgressTokens())
	}
	t.Logf("no-pair boundary: bootstrap %d (PT arithmetic wanted %d), buys %d tokens (floor %d)",
		got, ptCutoff, ultracaveFoldProgressTokens(msgs, got), ultracaveMinFoldProgressTokens())
}

// TestTickFoldBoundaryHysteresisRefusesTinyFold: gate 4. A view barely over
// the target whose boundary buys a token-trickle (the 2026-11-20 c363b2b3
// churn: 20 folds x ~2 rows, live rows 1828 -> 1855 UP) is REFUSED. No write,
// pair byte-identical, cache intact.
func TestTickFoldBoundaryHysteresisRefusesTinyFold(t *testing.T) {
	var msgs []utils.Message
	for i := 0; i < 100; i++ {
		msgs = append(msgs, utils.Message{Role: "user", Content: utils.NewTextContent(strings.Repeat("u", 10))})
		for k := 0; k < 4; k++ {
			msgs = append(msgs, mkMsg("assistant", strings.Repeat("a", 300), ""))
		}
	}
	view := SentViewTokens(msgs)
	target := view - 100 // the churn regime: over target by a hair
	if view <= target {
		t.Fatalf("fixture must be over target: view %d", view)
	}
	got := tickFoldBoundary(msgs, 0, target, -1)
	if got != -1 {
		t.Fatalf("boundary %d buys %d tokens, under the floor %d — hysteresis must refuse it (view %d, target %d)",
			got, ultracaveFoldProgressTokens(msgs, got), ultracaveMinFoldProgressTokens(), view, target)
	}
}
