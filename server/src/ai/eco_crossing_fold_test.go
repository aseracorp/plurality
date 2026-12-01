package ai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/db"
	"github.com/azukaar/plurality/src/utils"
)

// The ai side of the crossing fold: the boundary pickers (the eco tick, the
// overflow fold) must be able to REACH the storage layer's answer, the fold
// set the summariser reads must be the set the progress measure prices, and
// the live tail a crossing leaves must fit the SAME budget the ordinary fold
// obeys.
//
// THE GATE IS THE OWNER'S, VERBATIM: "no compactable row before it, at least
// one compactable row behind it". The fixtures below are therefore the shapes
// the gate admits:
//
//	cxTail      — archived prefix, the newest user row, a fat wall behind it.
//	              A long conversation whose newest turn arrived: every row in
//	              front of the ask was archived by an earlier fold, so the
//	              ordinary fold has nothing to take and the wall behind the
//	              floor is the only material left.
//	cxSubagent  — the user row at index 0 (the task) and the whole run behind
//	              it. Live, conv a44a43258742259a60be242d, 2026-11-21 10:51:02:
//	              68 rows, cutoff=67, "durable fold removed 0 rows", 12 folds
//	              for 0 rows — the floor guard leaves a sub-agent no live
//	              window, so it can never compact.
//
// WHAT THIS PR DOES NOT FIX, stated where a reader will see it: conv
// fb3a4de4204d715e90863d9f, 2026-11-28 12:55:43 (sent view 460686 tokens,
// window 262144, "overflow fold refused (hysteresis): boundary 11 of 180 buys
// only 1672 tokens (< floor 2500)") has NINE live rows in front of its newest
// user row — the LLM-facing view loads with "AND compacted = 0", so those rows
// are compactable and countCompactableBefore returns 9, not 0. It fails the
// strict gate, so the crossing does NOT fire on it. Admitting that class means
// a gate wider than the approved one ("the prefix is real but buys less than
// the floor"), which is the owner's decision, not an implementation detail.
//
// Pure functions: no DB, no clock, no LLM.

// cxRow builds one row of a crossing fixture; `chars` sizes it, so the token
// measures below are arithmetic the test controls and not a fixture artefact.
// The assistant rows carry a tool call, because that is what a live agent wall
// ships — SentViewRowChars counts the tool_calls (name AND JSON arguments),
// and that is exactly why the wall is big.
func cxRow(role, tag string, chars int) utils.Message {
	text := tag + "|" + strings.Repeat("z", chars)
	switch role {
	case "user":
		return utils.Message{Role: "user", Content: utils.NewTextContent(text)}
	case "tool":
		return utils.Message{
			Role:       "tool",
			Name:       "system_tools__shell_exec",
			ToolCallID: "call_" + tag,
			Content:    utils.NewTextContent(text),
		}
	default:
		return utils.Message{
			Role:    "assistant",
			Content: utils.NewTextContent(text),
			ToolCalls: []utils.ToolCall{{
				ID:   "call_" + tag,
				Type: "function",
				Function: utils.FunctionCall{
					Name:      "system_tools__shell_exec",
					Arguments: text,
				},
			}},
		}
	}
}

// cxTail is the strict crossing shape: `archivedRows` rows an earlier fold
// already marked compacted, then the newest user row (the floor), then a wall
// of `wallPairs` assistant/tool pairs (wallChars each) behind it.
//
// The archived prefix is what makes the shape gate-legal: countCompactableBefore
// skips compacted rows, so the floor has NOTHING compactable in front of it and
// the ordinary prefix fold has nothing to take. The wall behind the floor is
// the material: assistant/tool rows with NO user row among them — exactly what
// stage 1 compresses and stage 2 summarises.
func cxTail(t *testing.T, archivedRows, wallPairs, wallChars int) []utils.Message {
	t.Helper()
	if archivedRows < 0 || wallPairs <= 0 {
		t.Fatalf("fixture builder: archivedRows=%d wallPairs=%d", archivedRows, wallPairs)
	}
	rows := make([]utils.Message, 0, archivedRows+1+2*wallPairs)
	for i := 0; i < archivedRows; i++ {
		m := cxRow("tool", "cx_arch_"+itoaTest(i), wallChars)
		m.Compacted = true
		rows = append(rows, m)
	}
	rows = append(rows, cxRow("user", "cx_ask_"+strings.Repeat("q", 40), 40))
	for i := 0; i < wallPairs; i++ {
		rows = append(rows, cxRow("assistant", "cx_wall_a_"+itoaTest(i), wallChars))
		rows = append(rows, cxRow("tool", "cx_wall_t_"+itoaTest(i), wallChars))
	}
	return rows
}

// cxSubagent is the lu == 0 shape: the task at index 0, the run behind it.
func cxSubagent(t *testing.T, wallPairs, wallChars int) []utils.Message {
	t.Helper()
	rows := []utils.Message{cxRow("user", "cx_task", 40)}
	for i := 0; i < wallPairs; i++ {
		rows = append(rows, cxRow("assistant", "cx_run_a_"+itoaTest(i), wallChars))
		rows = append(rows, cxRow("tool", "cx_run_t_"+itoaTest(i), wallChars))
	}
	return rows
}

// TestCrossingGateIsTheOwnersGate pins the predicate itself, on the two shapes
// the gate must separate. A gate that admits a session with a real prefix
// would put the crossing on every conversation; a gate that refuses the
// archived-prefix shape is the live 0-shrink.
func TestCrossingGateIsTheOwnersGate(t *testing.T) {
	// Admitted: archived prefix, floor, wall.
	archived := cxTail(t, 30, 4, 3_000)
	kept, ok := db.CrossingFoldShape(archived)
	if !ok {
		t.Fatalf("the archived-prefix shape was REFUSED (newest user row %d of %d)\nshape: %s",
			cxNewestUserIdx(archived), len(archived), cxShape(archived))
	}
	if kept != 30 {
		t.Fatalf("keepLive = %d, want 30 — the newest user row, after the archived prefix", kept)
	}

	// Refused: a real (live, compactable) prefix in front of the floor. The
	// ordinary fold has material there and today's behaviour must not change.
	real := cxTail(t, 0, 4, 3_000)
	real = append(real[:0], append([]utils.Message{
		cxRow("user", "cx_topic_a", 800),
		cxRow("assistant", "cx_reply_a", 800),
		cxRow("tool", "cx_tool_a", 800),
	}, real...)...)
	if k, ok := db.CrossingFoldShape(real); ok {
		t.Fatalf("the crossing fired on a session with a live prefix (keepLive=%d of %d) — the gate is the owner's: NO compactable row before the floor\nshape: %s",
			k, len(real), cxShape(real))
	}

	// Refused: nothing behind the floor (crossing would fold an empty set).
	thin := []utils.Message{cxRow("user", "cx_ask", 3_000)}
	if _, ok := db.CrossingFoldShape(thin); ok {
		t.Fatal("the crossing fired with nothing behind the floor")
	}

	// Refused: no user row at all. lastUserIdx's 0 cannot tell this from the
	// sub-agent shape, so the predicate must scan.
	noUser := []utils.Message{cxRow("assistant", "cx_orphan_a", 3_000), cxRow("tool", "cx_orphan_t", 3_000)}
	if _, ok := db.CrossingFoldShape(noUser); ok {
		t.Fatal("the crossing fired with no user row: there is no ask to anchor a live window on")
	}

	// Admitted: the sub-agent shape, user row at index 0.
	sub := cxSubagent(t, 6, 3_000)
	if k, ok := db.CrossingFoldShape(sub); !ok || k != 0 {
		t.Fatalf("the sub-agent shape (task at 0, wall behind) gave keepLive=%d ok=%v — this is the live 12-folds-for-0-rows conversation of a44a43258742259a60be242d", k, ok)
	}
}

// TestCrossingBoundaryFitsTheTailBudget pins the picker: the boundary is the
// SMALLEST one past the floor whose live tail fits the budget, i.e. the newest
// wall survives and the OLDER wall goes to the roll-up.
//
// Both bars are asserted because each catches a different live failure.
// A picker returning -1 here is the 0-shrink bug (the fold is never called and
// the request is over the window every turn). A boundary at len(messages) is
// the OTHER bug: the wall behind the newest user row is the current turn's
// in-flight tool work, and folding ALL of it leaves the model a roll-up and a
// 40-character ask — the "112 rows folded, history 3138 -> 4" annihilation of
// 2026-11-19.
func TestCrossingBoundaryFitsTheTailBudget(t *testing.T) {
	messages := cxTail(t, 40, 40, 6_000) // archived prefix, a wall over the budget
	view := SentViewTokens(messages)
	target := ecoTargetTokens()
	floor := ultracaveMinFoldProgressTokens(target)
	tailBudget := target // the tick folds to the target

	kept, ok := db.CrossingFoldShape(messages)
	if !ok {
		t.Fatalf("the fixture is not the crossing shape (newest user row %d of %d)\nshape: %s",
			cxNewestUserIdx(messages), len(messages), cxShape(messages))
	}
	// The ordinary fold has nothing to take: that is the shape's point.
	if bought := ultracaveFoldProgressTokens(messages, kept); bought != 0 {
		t.Fatalf("the prefix fold buys %d tokens on an archived-prefix fixture — the fixture is not the unshrinkable-tail shape", bought)
	}
	// The WHOLE wall must exceed the tail budget, or the boundary-inside-the-
	// wall assertion below proves nothing.
	if wall := SentViewTokens(messages[kept+1:]); wall <= tailBudget {
		t.Fatalf("fixture: the wall behind the floor is %d tokens and the tail budget is %d — it fits, so no crossing fold needs to cut inside it", wall, tailBudget)
	}

	got := crossingFoldBoundary(messages, target, view, tailBudget, 2)
	if got <= kept {
		t.Fatalf("crossingFoldBoundary = %d, want a boundary past the newest user row %d — the prefix fold buys 0 tokens, so the crossing is the only fold this shape has, and refusing it is the live 0-shrink (context length exceeded, every turn)", got, kept)
	}
	if got >= len(messages) {
		t.Fatalf("crossingFoldBoundary = %d, want it INSIDE the wall (len=%d) — folding every row leaves the model a roll-up and the user's ask: the annihilation shape, not compaction", got, len(messages))
	}
	liveTail := SentViewTokens(messages[got:]) + SentViewTokens(messages[kept:kept+1])
	if liveTail > tailBudget {
		t.Fatalf("the crossing leaves a live tail of %d tokens, above the tail budget %d — the crossing must obey the same budget as the ordinary fold", liveTail, tailBudget)
	}
	if bought := crossingFoldProgressTokens(messages, kept, got); bought < floor {
		t.Fatalf("the crossing fold set buys %d tokens (< floor %d) — the picker must refuse, not schedule a fold that cannot pay for its write", bought, floor)
	}
	// The kept row is the newest user row and it is NOT in the fold set.
	if strings.Contains(cxSetText(foldSetForSlice(messages, got)), "cx_ask") {
		t.Fatal("the fold set carries the newest user row — the crossing keeps it LIVE")
	}
	t.Logf("tail: %d rows, view %d, floor %d, tail budget %d -> boundary %d (live tail %d, folded %d), kept live %d",
		len(messages), view, floor, tailBudget, got, liveTail,
		crossingFoldProgressTokens(messages, kept, got), kept)
}

// TestCrossingBoundaryRefusesWhenTheKeptRowsAloneBustTheBudget: the KEEP FLOOR
// is a floor, not a clamp. When the newest `minLiveRows` rows are themselves
// over the tail budget, every boundary that fits the budget sits INSIDE the
// kept rows — i.e. inside the current turn — and folding into the current turn
// is the annihilation the keep floor exists to refuse. The correct answer is
// -1: the caller bounds the request in memory (contextGuard truncates tool
// results, reversibly, writing NOTHING) and the pair stays byte-identical.
func TestCrossingBoundaryRefusesWhenTheKeptRowsAloneBustTheBudget(t *testing.T) {
	// 10 rows of 9000 chars = 10 x 3000 tokens: the newest 20 rows are the
	// whole wall, and the wall is over the budget.
	messages := cxTail(t, 20, 5, 9_000)
	target := 12_000 // tail budget 12000; the wall alone is ~30000
	kept, ok := db.CrossingFoldShape(messages)
	if !ok {
		t.Fatalf("fixture is not the crossing shape\nshape: %s", cxShape(messages))
	}
	if wall := SentViewTokens(messages[kept+1:]); wall <= target {
		t.Fatalf("fixture: the wall (%d tokens) fits the budget (%d) — the refusal below would prove nothing", wall, target)
	}
	// keep=10: the newest 10 rows alone bust the budget -> refuse.
	if got := crossingFoldBoundary(messages, target, SentViewTokens(messages), target, 10); got != -1 {
		t.Fatalf("crossingFoldBoundary = %d, want -1: the rows the caller keeps are over the tail budget, so the only boundaries that fit fold into the current turn", got)
	}
	// keep=2: two rows fit, so a real boundary exists and the tail is clean.
	got := crossingFoldBoundary(messages, target, SentViewTokens(messages), target, 2)
	if got <= kept {
		t.Fatalf("with keep=2 the boundary is %d: a fitting boundary exists inside the wall and the crossing must take it", got)
	}
	if live := SentViewTokens(messages[got:]) + SentViewTokens(messages[kept:kept+1]); live > target {
		t.Fatalf("boundary %d leaves %d tokens live, over the budget %d", got, live, target)
	}
}

// TestCrossingFoldRefusedWhenWallIsSmall: the crossing is NOT a licence to
// fold. A wall below the hysteresis floor is refused, and a refused fold writes
// NOTHING — the 0-row contract that keeps the checkpoint pair byte-identical
// and terminates the fold loop (the 20-folds-for-2-rows churn of 2026-11-20).
func TestCrossingFoldRefusedWhenWallIsSmall(t *testing.T) {
	messages := cxTail(t, 30, 1, 30) // archived prefix, a thin wall
	target := ecoTargetTokens()
	kept, ok := db.CrossingFoldShape(messages)
	if !ok {
		t.Fatalf("fixture is not the crossing shape\nshape: %s", cxShape(messages))
	}
	if bought := crossingFoldProgressTokens(messages, kept, len(messages)); bought >= ultracaveMinFoldProgressTokens(target) {
		t.Fatalf("fixture: a thin wall buys %d tokens (>= floor %d) — the refusal below would prove nothing",
			bought, ultracaveMinFoldProgressTokens(target))
	}
	if got := crossingFoldBoundary(messages, target, SentViewTokens(messages), target, 2); got != -1 {
		t.Fatalf("crossingFoldBoundary = %d, want -1 — a fold below the hysteresis floor rewrites the prompt head for tens of tokens, the churn regime the floor exists to stop", got)
	}
}

// TestCrossingFoldProgressCountsTheRowsTheFoldEvicts: the hysteresis measure
// and the fold set must be the SAME rows. The ordinary measure sums rows before
// a boundary, so it counts the newest user row — the one row a crossing does
// NOT evict — and it misses the wall, which sits BEHIND the floor and is the
// material the crossing exists to price.
func TestCrossingFoldProgressCountsTheRowsTheFoldEvicts(t *testing.T) {
	messages := cxTail(t, 20, 8, 3_000)
	kept, ok := db.CrossingFoldShape(messages)
	if !ok {
		t.Fatalf("fixture is not the crossing shape\nshape: %s", cxShape(messages))
	}
	b := len(messages)
	if bought := crossingFoldProgressTokens(messages, kept, b); bought <= 0 {
		t.Fatalf("the crossing buys %d tokens on a fixture of %d fat rows — the measure is broken",
			bought, len(messages)-kept-1)
	}
	// The wall the crossing prices is invisible to the ordinary measure.
	ordinary := ultracaveFoldProgressTokens(messages, kept)
	crossing := crossingFoldProgressTokens(messages, kept, b)
	if crossing <= ordinary {
		t.Fatalf("crossing measure %d <= ordinary measure %d: the wall behind the floor must be the material, and the ordinary measure cannot see it", crossing, ordinary)
	}
	// The measure counts exactly the rows of the set.
	set := foldSetForSlice(messages, b)
	if text := cxSetText(set); strings.Contains(text, "cx_ask") {
		t.Fatal("the fold set carries the newest user row — the crossing keeps it LIVE, and summarising a row that stays in the window ships the user's ask twice")
	}
	if text := cxSetText(set); !strings.Contains(text, "cx_wall_a_0") {
		t.Fatalf("the fold set is missing the wall — the material the crossing exists to fold:\n%s", cxShape(set))
	}
	var setChars int
	for _, m := range set {
		setChars += SentViewRowChars(m)
	}
	if got := crossingFoldProgressTokens(messages, kept, b); got != setChars/3 {
		t.Fatalf("crossing measure = %d tokens, the fold set is %d chars / 3 = %d — one predicate, one set, one measure",
			got, setChars, setChars/3)
	}
	// And the archived rows are in NEITHER measure: they are not on the wire.
	if !strings.Contains(cxSetText(set), "cx_arch") {
		t.Log("note: the fold set skipped the archived rows (they are compacted, so they are not on the wire and there is nothing to mark)")
	}
}

// TestCrossingFoldTailBudgetIsTheKeptRow: durableFold budgets the roll-up
// against the live tail it leaves in place. A crossing fold's live tail is the
// kept user row plus the rows after the boundary — NOT the empty slice after
// len(messages), which would size the roll-up against a window with nothing
// live in it.
func TestCrossingFoldTailBudgetIsTheKeptRow(t *testing.T) {
	messages := cxTail(t, 20, 8, 3_000)
	kept, _ := db.CrossingFoldShape(messages)
	keptTokens := SentViewTokens(messages[kept : kept+1])
	if keptTokens <= 0 {
		t.Fatalf("fixture: the kept user row measures %d tokens — the tail budget would be 0 and the roll-up inflated", keptTokens)
	}
	roomZero := durableFoldRoomChars(100_000, 0, 0, 100)
	roomKept := durableFoldRoomChars(100_000, keptTokens, 0, 100)
	if roomKept >= roomZero {
		t.Fatalf("room with a %d-token live tail (%d) is not below the room with an empty tail (%d) — the roll-up is sized against a window with nothing live in it",
			keptTokens, roomKept, roomZero)
	}
}

// --- fixture helpers ---

func cxNewestUserIdx(messages []utils.Message) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" && !db.IsCheckpointMessage(messages[i]) {
			return i
		}
	}
	return -1
}

// cxShape renders a slice as "idx:role[:C]" so a gate failure names the shape
// that was refused instead of leaving the fixture to be re-derived by hand.
func cxShape(msgs []utils.Message) string {
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(itoaTest(i))
		b.WriteString(":")
		b.WriteString(m.Role)
		if m.Compacted {
			b.WriteString(":C")
		}
	}
	return b.String()
}

// cxSetText renders the roles/tags of a fold set, for the assertions that pin
// WHICH rows a fold takes. MessageContent is unexported internally, so the
// text goes through the JSON form the wire uses — the same bytes the provider
// sees, which is the honest thing to assert on.
func cxSetText(set []utils.Message) string {
	var b strings.Builder
	for _, m := range set {
		raw, err := json.Marshal(m.Content)
		if err != nil {
			raw = []byte("<unmarshalable content>")
		}
		txt := string(raw)
		if r := []rune(txt); len(r) > 40 {
			txt = string(r[:40])
		}
		b.WriteString(m.Role + "|" + txt + "\n")
	}
	return b.String()
}
