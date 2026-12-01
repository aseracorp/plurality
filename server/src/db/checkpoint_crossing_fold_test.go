package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/utils"
)

// checkpoint_crossing_fold_test.go — THE CROSSING FOLD (checkpoints.go: the
// block under "THE FLOOR KEEPS THE USER ROW. IT DOES NOT KEEP THE WALL BEHIND
// IT.", the crossing gate that sets crossKeep, and the
// `if i == crossKeep { continue }` in the fold-set builder).
//
// The floor (lastUserIdx) protects the ONE row that carries the user's ask.
// Read literally as `firstKeptIdx = lu` it ALSO keeps every row AFTER the user
// row, which for a single-user-row conversation (a sub-agent run, a long
// single-task session — production conv fb3a4de4204d715e90863d9f, 2026-11-28
// 12:55:43: 656 rows, 476 already archived, ONE user row, sent view 460686
// tokens against a 262144 window: "boundary 11 of 180 buys only 1672 tokens
// (< floor 2500) — not compaction") is the entire tool wall: an unshrinkable
// tail shipping "context length exceeded and no durable shrink" every turn.
//
// THE CROSSING FOLD keeps `lu` LIVE and folds the compactable assistant/tool
// rows BEHIND it. Legal by the floor's own construction: rows (lu, len) contain
// no user row at all. The fold set goes to the UPDATE as row IDs
// (foldSetRowIDs) and the pair sits at MIN(seq)-2 over EVERY row, so a
// NON-CONTIGUOUS fold set is expressible with no schema change.
//
// GATED ON ONE CONDITION: crossing is offered ONLY when stopping at the floor
// folds NOTHING — countCompactableBefore(lu) == 0 &&
// countCompactableAfter(lu) > 0. Where there IS material before the newest user
// row the ordinary contiguous fold runs and crosses nothing.
//
// Harness: the existing frozen-compaction helpers (openFrozenDB / frozenCtx /
// seedConv / appendRows / userMsg / asstMsg / toolMsg / compactedRowIDs /
// checkpointRows / idSet / head) and captureLog from
// checkpoint_bootstrap_subagent_test.go. Rows go in through insertMessage, the
// fold is CompactConversationDurable, the LLM-facing view (the `compacted = 0`
// query the next request ships) is read back through
// GetConversationByIdInternal, the client view through GetConversationById.
//
// THE SLICE THE FOLD IS CALLED WITH is the RAW stored history
// (GetConversationByIdIncludeCompacted) — the shape the caller passes, per the
// fold-set builder's own comment ("the caller's slice (includeCompacted)
// carries" rows an earlier fold already marked). That is the slice in which the
// conversation's only user row sits at index 1, behind a fat prefix row an
// earlier fold already took: the seq-ordered history the boundary indexes.

// Distinctive tokens so the stored roll-up is probeable by substring and so
// "which rows are live" is answered by identity, not by position.
const crossingAskToken = "CROSSING_ASK_the_users_only_ask"
const crossingAsk2Token = "CROSSING_ASK2_the_second_turn"
const crossingAsk0Token = "CROSSING_ASK0_already_archived_ask"
const crossingWallToken = "CROSSING_WALL_fat_row"
const crossingPrefixToken = "CROSSING_PREFIX_already_compacted"

const crossingRowChars = 400

// crossingWall builds n assistant(with tool_calls) + tool rows, ALL fat, each
// carrying a token tagged by index, so the caller can count them, probe the
// roll-up for the oldest and newest of them, and assert exactly which stay live.
func crossingWall(n int) []utils.Message {
	out := make([]utils.Message, 0, 2*n)
	for i := 0; i < n; i++ {
		tag := itoaTest(i)
		callID := "cross_wall_" + tag
		out = append(out,
			asstMsg(fmt.Sprintf("%s_asst_%s|%s", crossingWallToken, tag, strings.Repeat("a", crossingRowChars)),
				callID, "system_tools__shell_exec"),
			toolMsg("system_tools__shell_exec",
				fmt.Sprintf("%s_tool_%s|%s", crossingWallToken, tag, strings.Repeat("x", crossingRowChars)),
				callID),
		)
	}
	return out
}

// crossingFatPrefix is the material an EARLIER fold already took: fat rows with
// no tool_calls (so they leave no orphan tool half anywhere). markPrefixCompacted
// flags them compacted = 1 directly, standing in for "a prior pass folded
// these", so the fixture's compactable material sits exactly where the crossing
// gate needs it.
func crossingFatPrefix(n int) []utils.Message {
	out := make([]utils.Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, asstMsg(crossingPrefixToken+"_"+itoaTest(i)+"|"+strings.Repeat("p", crossingRowChars), "", ""))
	}
	return out
}

func markPrefixCompacted(t *testing.T, db *sql.DB, convID string, rows []utils.Message) []int64 {
	t.Helper()
	ids := make([]int64, 0, len(rows))
	for _, m := range rows {
		ids = append(ids, dbRowID(m.ID))
	}
	if len(ids) == 0 {
		return ids
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]interface{}, 0, len(ids)+1)
	args = append(args, convID)
	for _, id := range ids {
		args = append(args, id)
	}
	if _, err := db.Exec(`UPDATE messages SET compacted = 1 WHERE conversation_id = ? AND id IN (`+ph+`)`, args...); err != nil {
		t.Fatalf("mark prefix compacted: %v", err)
	}
	return ids
}

// wallCallIDs collects the tool_call ids of wall rows, so a live wall row in the
// LLM view is recognised by identity.
func wallCallIDs(rows []utils.Message) map[string]bool {
	out := map[string]bool{}
	for _, m := range rows {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				out[tc.ID] = true
			}
		}
		if m.Role == "tool" {
			out[m.ToolCallID] = true
		}
	}
	return out
}

// crossingView is the LLM-facing view (compacted = 0 rows, pair included) as
// the crossing fold must leave it.
type crossingView struct {
	liveUserTexts  []string
	liveWallIDs    []string
	checkpointRows int
	liveTotal      int
}

// llmView reads the LLM-facing view — the same `compacted = 0` slice the next
// request ships — and classifies it.
func llmView(t *testing.T, ctx context.Context, convID string, wallIDs map[string]bool) crossingView {
	t.Helper()
	conv, err := GetConversationByIdInternal(ctx, convID)
	if err != nil {
		t.Fatalf("load LLM view: %v", err)
	}
	var v crossingView
	for _, m := range conv.Messages {
		if m.Compacted {
			t.Fatalf("LLM view served a folded row (id=%s) — a folded row must be invisible to the request", m.ID)
		}
		v.liveTotal++
		if IsCheckpointMessage(m) {
			v.checkpointRows++
			continue
		}
		switch m.Role {
		case "user":
			v.liveUserTexts = append(v.liveUserTexts, m.TextContent())
		case "assistant":
			for _, tc := range m.ToolCalls {
				if wallIDs[tc.ID] {
					v.liveWallIDs = append(v.liveWallIDs, tc.ID)
				}
			}
		case "tool":
			if wallIDs[m.ToolCallID] {
				v.liveWallIDs = append(v.liveWallIDs, m.ToolCallID)
			}
		}
	}
	return v
}

// crossingShape renders a slice as "idx:role[c](cp)" so a fixture-shape failure
// prints what the slice the fold actually received looks like.
func crossingShape(msgs []utils.Message) string {
	var b strings.Builder
	for i, m := range msgs {
		fmt.Fprintf(&b, "%d:%s", i, m.Role)
		if m.Compacted {
			b.WriteString("[c]")
		}
		if IsCheckpointMessage(m) {
			b.WriteString("(cp)")
		}
		b.WriteString(" ")
	}
	return b.String()
}

// foldInput is the slice the fold is called with: the RAW stored history in seq
// order, compacted rows included — the shape the caller passes (see the
// fold-set builder's comment) and the slice the caller's boundary indexes.
func foldInput(t *testing.T, ctx context.Context, convID string) []utils.Message {
	t.Helper()
	conv, err := GetConversationByIdIncludeCompacted(ctx, convID)
	if err != nil {
		t.Fatalf("load fold input: %v", err)
	}
	return conv.Messages
}

// rowIDsOf snapshots the DB row ids of a fixture slice.
func rowIDsOf(rows []utils.Message) []int64 {
	out := make([]int64, 0, len(rows))
	for _, m := range rows {
		out = append(out, dbRowID(m.ID))
	}
	return out
}

// crossingGateTrace replays the clamp arithmetic of CompactConversationDurable
// (checkpoints.go) over the fixture slice so a RED run names WHICH step refused
// the fold, the way the guard log lines name a 0-row fold. TEST ONLY.
//
// The reachability claim it prints:
//
//	preClamp  = foldFrom, after the checkpoint/tool skips
//	lu        = lastUserIdx(messages)   (the floor)
//	  if lu <= 0 -> guard NO_USER_ROW_FLOOR returns: the gate below is not reached
//	  else if preClamp > lu -> firstKeptIdx = lu        (the clamp)
//	then: if firstKeptIdx >= len(messages) || firstKeptIdx <= 0 { ...crossKeep... }
//
// With lu > 0 the clamp runs first, and lu is a valid index, so firstKeptIdx
// lands in (0, len): `firstKeptIdx >= len` is false (it is <= lu < len) and
// `firstKeptIdx <= 0` is false (preClamp >= foldFrom > 0, and lu > 0). The
// crossing gate is therefore DEAD CODE, and the crossing set — the `i ==
// crossKeep` fold — can never be built for ANY slice.
func crossingGateTrace(messages []utils.Message, foldFrom int) string {
	n := len(messages)
	preClamp := foldFrom
	if preClamp > n {
		preClamp = n
	}
	for preClamp < n && IsCheckpointMessage(messages[preClamp]) {
		preClamp++
	}
	for preClamp < n && messages[preClamp].Role == "tool" {
		preClamp++
	}
	lu := lastUserIdx(messages)
	postClamp := preClamp
	if lu > 0 && preClamp > lu {
		postClamp = lu
	}
	before, after := countCompactableBefore(messages, lu), countCompactableAfter(messages, lu)
	gate := postClamp >= n || postClamp <= 0
	return fmt.Sprintf(
		"gate arithmetic on this fixture: foldFrom=%d sliceLen=%d preClamp(firstKeptIdx after the cp/tool skips)=%d lastUserIdx=%d "+
			"-> the clamp 'else if firstKeptIdx > lu' sets firstKeptIdx=%d, so the crossing gate 'firstKeptIdx >= len(%d) || firstKeptIdx <= 0' evaluates to %v. "+
			"The gate's own material condition IS satisfied (compactableBefore=%d == 0, compactableAfter=%d > 0), so this is exactly the unshrinkable tail "+
			"the crossing fold exists for — and the clamp above the gate is what keeps the gate unreachable for every slice with a user row at a valid index.",
		foldFrom, n, preClamp, lu, postClamp, n, gate, before, after)
}

// TestCrossingFoldKeepsTheUserRowLive is THE crossing shape: the conversation's
// ONLY non-checkpoint user row sits at slice index 1, every row after it is a
// fat assistant-with-tool_calls / tool row, and the caller asks to fold
// everything (foldFrom = len(messages)). Pre-change this returned 0 rows via
// guard LIVE_WINDOW_EMPTY — the shape of the live trace conv
// a44a43258742259a60be242d, "durable fold removed 0 rows (cutoff=67 of 68)".
//
// The crossing fold must keep the user row LIVE (so the window is never empty)
// and fold every compactable assistant/tool row BEHIND it, minting the pair
// that carries the wall.
//
// The row at index 0 is fat and ALREADY compacted = 1 (an earlier fold's
// material), so stopping at the floor folds NOTHING — the one condition the
// crossing is gated on.
func TestCrossingFoldKeepsTheUserRowLive(t *testing.T) {
	const user = "cx_live"
	db := openFrozenDB(t, user)
	ctx := frozenCtx(user)
	convID := "c_cross_live"
	seedConv(t, db, convID)

	// index 0: the fat prefix row an earlier fold took; index 1: the ask;
	// indexes 2..: the wall.
	prefix := appendRows(t, db, convID, crossingFatPrefix(1)...)
	prefixIDs := markPrefixCompacted(t, db, convID, prefix)
	ask := appendRows(t, db, convID,
		userMsg(crossingAskToken+" "+strings.Repeat("q", crossingRowChars)))[0]
	askID := dbRowID(ask.ID)
	wall := appendRows(t, db, convID, crossingWall(4)...) // 8 fat assistant/tool rows
	wallIDs := rowIDsOf(wall)
	ids := wallCallIDs(wall)

	// Fixture IS the unshrinkable tail: floor at index 1, nothing compactable
	// BEFORE it, the whole wall AFTER it.
	input := foldInput(t, ctx, convID)
	if len(input) != 2+len(wall) {
		t.Fatalf("input has %d rows, want %d\nshape: %s", len(input), 2+len(wall), crossingShape(input))
	}
	floor := lastUserIdx(input)
	if floor != 1 {
		t.Fatalf("fixture: lastUserIdx=%d, want 1 (the ONLY non-checkpoint user row at index 1)\nshape: %s",
			floor, crossingShape(input))
	}
	if before := countCompactableBefore(input, floor); before != 0 {
		t.Fatalf("fixture: %d compactable rows before the floor — the ordinary fold would have material, so the crossing must NOT be offered\nshape: %s",
			before, crossingShape(input))
	}
	if after := countCompactableAfter(input, floor); after != len(wall) {
		t.Fatalf("fixture: %d compactable rows behind the floor, want %d\nshape: %s",
			after, len(wall), crossingShape(input))
	}

	buf := captureLog(t)
	folded, err := CompactConversationDurable(ctx, convID, input, len(input), nil)
	logged := buf.String()
	if err != nil {
		t.Fatalf("fold: %v\nlog:\n%s", err, logged)
	}

	// (1) The crossing folds the WALL, and exactly the wall.
	if folded == 0 {
		t.Fatalf("folded 0 rows — the crossing did not fire, so the floor at index 1 kept the whole %d-row wall LIVE and the sent view can never shrink (the unshrinkable tail: context-length-exceeded every turn).\ninput: %s\n%s\nlog:\n%s",
			len(wall), crossingShape(input), crossingGateTrace(input, len(input)), logged)
	}
	if folded != len(wall) {
		t.Fatalf("folded %d rows, want %d (every assistant/tool row behind the floor).\ninput: %s\n%s\nlog:\n%s",
			folded, len(wall), crossingShape(input), crossingGateTrace(input, len(input)), logged)
	}
	if !strings.Contains(logged, "crossing the user-row floor") {
		t.Fatalf("a crossing fold must LOG that it crossed the floor — the live 0-row fold was unattributable on 2026-11-21.\nlog:\n%s", logged)
	}
	for _, refused := range []string{"guard LIVE_WINDOW_EMPTY", "guard EMPTY_FOLD_SET", "guard NO_USER_ROW_FLOOR"} {
		if strings.Contains(logged, refused) {
			t.Fatalf("the fold was refused by %s — the crossing set is the only fold this shape can ever get.\ninput: %s\nlog:\n%s",
				refused, crossingShape(input), logged)
		}
	}

	// (2) Exactly the wall rows are newly flagged. The floor's user row is NOT.
	marked := idSet(compactedRowIDs(t, db, convID))
	for _, id := range wallIDs {
		if !marked[id] {
			t.Fatalf("wall row %d stayed live — the crossing set must cover every compactable row behind the floor", id)
		}
	}
	if marked[askID] {
		t.Fatalf("the user row (id=%d) was folded — the crossing keeps the newest user row LIVE (compacted=0)", askID)
	}
	if len(marked) != len(wallIDs)+len(prefixIDs) {
		t.Fatalf("%d rows marked compacted, want %d (the %d wall rows plus the %d rows the fixture pre-marked)",
			len(marked), len(wallIDs)+len(prefixIDs), len(wallIDs), len(prefixIDs))
	}

	// (3) The LLM view the next request ships: the pair + the user row, and
	// ZERO rows from the folded wall.
	v := llmView(t, ctx, convID, ids)
	if v.checkpointRows != 2 {
		t.Fatalf("%d checkpoint rows in the LLM view, want 2 (the crossing mints the pair that carries the wall)", v.checkpointRows)
	}
	if len(v.liveUserTexts) != 1 || !strings.Contains(v.liveUserTexts[0], crossingAskToken) {
		t.Fatalf("live user rows: %q — want exactly the one ask row, LIVE", v.liveUserTexts)
	}
	if len(v.liveWallIDs) != 0 {
		t.Fatalf("%d rows of the folded wall are still in the request (%v) — the fold shrank nothing",
			len(v.liveWallIDs), v.liveWallIDs)
	}
	if v.liveTotal != 3 {
		t.Fatalf("LLM view has %d rows, want 3 (the pair + the live user row)", v.liveTotal)
	}

	// (4) The wall is REPRESENTED: a non-empty roll-up naming its content.
	p := checkpointRows(t, db, convID)
	if strings.TrimSpace(p.Summary) == "" {
		t.Fatalf("the pair carries no roll-up — the %d folded wall rows are represented by nothing", folded)
	}
	if !strings.Contains(p.Summary, crossingWallToken) {
		t.Fatalf("the roll-up names none of the folded wall rows:\n%s", head(p.Summary, 400))
	}
	for _, tag := range []string{"_asst_0", "_tool_" + itoaTest(len(wall)/2-1)} {
		if !strings.Contains(p.Summary, crossingWallToken+tag) {
			t.Fatalf("the roll-up is missing the %s wall row (oldest and newest of the folded pairs must both be represented):\n%s",
				tag, head(p.Summary, 400))
		}
	}
	if strings.Contains(p.Summary, crossingAskToken) {
		t.Fatalf("the roll-up carries the LIVE user row's text — the ask stays in the live window, it does not move into the summary:\n%s",
			head(p.Summary, 400))
	}

	// NON-DESTRUCTIVE: the client view keeps every row, folded ones flagged.
	client, err := GetConversationById(ctx, convID)
	if err != nil {
		t.Fatalf("client load: %v", err)
	}
	if want := 2 + len(wall); len(client.Messages) != want {
		t.Fatalf("client view has %d rows, want the full %d — the fold is non-destructive", len(client.Messages), want)
	}
	t.Logf("crossing fold: folded %d wall rows, kept the user row live, pair minted, LLM view %d rows, client %d rows",
		folded, v.liveTotal, len(client.Messages))
}

// TestCrossingFoldRefusedWhenOrdinaryFoldHasMaterial: the SAME wall, plus a
// SECOND user row near the END, so compactable rows exist BEFORE the newest
// user row. The crossing is gated on "stopping at the floor folds nothing", so
// it must NOT be offered: the ordinary contiguous prefix fold runs (folded >
// 0), it takes the rows BEFORE the floor only, and the newest user row — the
// floor — stays LIVE with everything behind it untouched.
func TestCrossingFoldRefusedWhenOrdinaryFoldHasMaterial(t *testing.T) {
	const user = "cx_material"
	db := openFrozenDB(t, user)
	ctx := frozenCtx(user)
	convID := "c_cross_material"
	seedConv(t, db, convID)

	headRows := appendRows(t, db, convID,
		userMsg(crossingAsk0Token),
		asstMsg(crossingWallToken+"_head|"+strings.Repeat("a", crossingRowChars), "cross_head", "system_tools__shell_exec"),
		toolMsg("system_tools__shell_exec", crossingWallToken+"_head_tool|"+strings.Repeat("x", crossingRowChars), "cross_head"),
		userMsg(crossingAskToken+" "+strings.Repeat("q", crossingRowChars)),
	)
	askOldID := dbRowID(headRows[3].ID)
	wallA := appendRows(t, db, convID, crossingWall(3)...)
	askNew := appendRows(t, db, convID,
		userMsg(crossingAsk2Token+" "+strings.Repeat("w", crossingRowChars)))[0]
	askNewID := dbRowID(askNew.ID)
	wallB := appendRows(t, db, convID, crossingWall(2)...)
	ids := wallCallIDs(append(append([]utils.Message{}, wallA...), wallB...))

	input := foldInput(t, ctx, convID)
	floor := lastUserIdx(input)
	if input[floor].Role != "user" || !strings.Contains(input[floor].TextContent(), crossingAsk2Token) {
		t.Fatalf("fixture: the floor must be the SECOND (newest) user row, got %q\nshape: %s",
			input[floor].Role, crossingShape(input))
	}
	before := countCompactableBefore(input, floor)
	if before == 0 {
		t.Fatalf("fixture: no compactable rows before the floor — this must be the shape where the ordinary fold HAS material\nshape: %s",
			crossingShape(input))
	}

	buf := captureLog(t)
	folded, err := CompactConversationDurable(ctx, convID, input, len(input), nil)
	logged := buf.String()
	if err != nil {
		t.Fatalf("fold: %v\nlog:\n%s", err, logged)
	}
	if folded == 0 {
		t.Fatalf("folded 0 rows: the ordinary fold has %d compactable rows before the floor, so it must run.\ninput: %s\nlog:\n%s",
			before, crossingShape(input), logged)
	}
	if strings.Contains(logged, "crossing the user-row floor") {
		t.Fatalf("the crossing fired on a conversation the ordinary fold CAN shrink — crossing is only for the unshrinkable tail.\nlog:\n%s", logged)
	}

	// The floor — the newest user row — stays live, and nothing BEHIND it moved:
	// the ordinary fold stops at the floor, and the crossing (the only fold that
	// reaches behind it) was refused.
	marked := idSet(compactedRowIDs(t, db, convID))
	if marked[askNewID] {
		t.Fatalf("the newest user row (id=%d) was folded — the live window must stay anchored on the user's newest ask", askNewID)
	}
	for _, m := range wallB {
		if marked[dbRowID(m.ID)] {
			t.Fatalf("wall row %s BEHIND the newest user row was folded — with the crossing refused, the ordinary prefix fold may only take rows BEFORE the floor", m.ID)
		}
	}
	for _, m := range wallA {
		if !marked[dbRowID(m.ID)] {
			t.Fatalf("wall row %s before the floor was NOT folded — the ordinary contiguous prefix fold must take it", m.ID)
		}
	}
	if folded != before {
		t.Fatalf("folded %d rows, want %d (exactly the compactable prefix before the floor)", folded, before)
	}

	// THE OLD ASK: the ordinary fold is the CONTIGUOUS PREFIX up to the floor, so
	// it takes the OLDER user row with it. That is long-standing behaviour, pinned
	// by checkpoint_frozen_test.go (TestDurableFrozenFoldViews counts folded user
	// rows in foldedSeen; the 3-round pair-stability test folds U1/U2 the same
	// way), and it is non-destructive: the row keeps its place in the client view
	// and is represented by the roll-up. Asserted explicitly so the crossing is
	// never the only fold that can cross a user row.
	if !marked[askOldID] {
		t.Fatalf("the older user row (id=%d) was NOT folded — the ordinary prefix fold has always taken user rows below the floor into the roll-up", askOldID)
	}
	client, err := GetConversationById(ctx, convID)
	if err != nil {
		t.Fatalf("client load: %v", err)
	}
	var clientAskCopies int
	for _, m := range client.Messages {
		if dbRowID(m.ID) == askOldID && m.Role == "user" {
			clientAskCopies++
		}
	}
	if clientAskCopies != 1 {
		t.Fatalf("the older ask row is in the CLIENT view %d times, want 1 — folding is a flag, never a delete", clientAskCopies)
	}

	// The newest ask is the live user row; wallA left the request, wallB (behind
	// the refused floor) is still in it.
	v := llmView(t, ctx, convID, ids)
	if len(v.liveUserTexts) != 1 || !strings.Contains(v.liveUserTexts[0], crossingAsk2Token) {
		t.Fatalf("live user rows: %q, want exactly the newest ask (%s) — the floor must stay live",
			v.liveUserTexts, crossingAsk2Token)
	}
	behind := wallCallIDs(wallB)
	for _, id := range v.liveWallIDs {
		if !behind[id] {
			t.Fatalf("wall row %s from the folded prefix is still in the request", id)
		}
	}
	if len(v.liveWallIDs) != len(wallB) {
		t.Fatalf("%d rows behind the floor are live, want the %d wall rows the crossing refused to fold",
			len(v.liveWallIDs), len(wallB))
	}
	if v.checkpointRows != 2 {
		t.Fatalf("%d checkpoint rows, want 2 (the ordinary fold mints the pair)", v.checkpointRows)
	}
	p := checkpointRows(t, db, convID)
	if !strings.Contains(p.Summary, crossingWallToken) {
		t.Fatalf("the roll-up names none of the folded rows:\n%s", head(p.Summary, 400))
	}
	if !strings.Contains(p.Summary, crossingAsk0Token) {
		t.Fatalf("the roll-up lost the user row the ordinary prefix fold took:\n%s", head(p.Summary, 400))
	}
	t.Logf("ordinary fold with material: folded %d rows, pair minted, newest ask + %d rows behind the floor kept live",
		folded, len(wallB))
}

// TestCrossingFoldNotOfferedWhenNothingBehind: the crossing needs rows BEHIND
// the floor. A conversation that is a fat prefix ALREADY compacted = 1 plus the
// user row and NOTHING after it has no fold at all: 0 rows folded, and a
// refusal writes NOTHING (no pair minted, no row newly flagged, live window
// untouched).
func TestCrossingFoldNotOfferedWhenNothingBehind(t *testing.T) {
	const user = "cx_behind"
	db := openFrozenDB(t, user)
	ctx := frozenCtx(user)
	convID := "c_cross_behind"
	seedConv(t, db, convID)

	prefix := appendRows(t, db, convID, crossingFatPrefix(1)...)
	prefixIDs := markPrefixCompacted(t, db, convID, prefix)
	ask := appendRows(t, db, convID,
		userMsg(crossingAskToken+" "+strings.Repeat("q", crossingRowChars)))[0]
	askID := dbRowID(ask.ID)

	input := foldInput(t, ctx, convID)
	floor := lastUserIdx(input)
	if len(input) != 2 || floor != 1 {
		t.Fatalf("fixture: want the user row at index 1 of a 2-row slice (one compacted prefix row, nothing after it), got lastUserIdx=%d of %d\nshape: %s",
			floor, len(input), crossingShape(input))
	}
	if after := countCompactableAfter(input, floor); after != 0 {
		t.Fatalf("fixture: %d compactable rows behind the floor, want 0\nshape: %s",
			after, crossingShape(input))
	}

	buf := captureLog(t)
	folded, err := CompactConversationDurable(ctx, convID, input, len(input), nil)
	logged := buf.String()
	if err != nil {
		t.Fatalf("fold: %v\nlog:\n%s", err, logged)
	}
	if folded != 0 {
		t.Fatalf("folded %d rows — nothing sits behind the floor, so any fold would empty the live window", folded)
	}
	if strings.Contains(logged, "crossing the user-row floor") {
		t.Fatalf("the crossing fired with 0 rows behind the floor — it exists to fold the wall BEHIND the user row.\nlog:\n%s", logged)
	}

	// A refusal writes NOTHING: no pair, no newly flagged row.
	if p := checkpointRows(t, db, convID); p.Count != 0 {
		t.Fatalf("a 0-row fold minted %d checkpoint rows — a refusal must write NOTHING", p.Count)
	}
	marked := idSet(compactedRowIDs(t, db, convID))
	if marked[askID] {
		t.Fatalf("the user row (id=%d) was folded by a 0-row fold", askID)
	}
	if len(marked) != len(prefixIDs) {
		t.Fatalf("%d rows marked compacted, want the %d the fixture pre-marked (a refusal flags nothing new)",
			len(marked), len(prefixIDs))
	}
	for _, id := range prefixIDs {
		if !marked[id] {
			t.Fatalf("the 0-row fold un-marked row %d", id)
		}
	}
	v := llmView(t, ctx, convID, map[string]bool{})
	if v.liveTotal != 1 || len(v.liveUserTexts) != 1 || !strings.Contains(v.liveUserTexts[0], crossingAskToken) {
		t.Fatalf("LLM view after the refusal: %d rows / user rows %q, want the ask row alone", v.liveTotal, v.liveUserTexts)
	}
	t.Logf("no material behind the floor: 0 rows folded, pair untouched, live window = the ask row")
}
