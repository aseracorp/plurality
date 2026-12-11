package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/azukaar/plurality/src/ai_tools"
	"github.com/azukaar/plurality/src/db"
	"github.com/azukaar/plurality/src/mcp"
	"github.com/azukaar/plurality/src/storage"
	"github.com/azukaar/plurality/src/utils"
)

// clientToolIsAdvertised reports whether the client executing tools for this
// conversation advertised a handler for the given tool name in this request.
// A client tool that was NOT advertised is unanswerable: the model
// hallucinated the name (production case: strata-swift emitted `write_file`
// and `filesystem_server__fs_edit` — neither exists; the real tools are
// fs_read / fs_write — and the loop parked for the full 90s stall watchdog
// before synthesizing a generic timeout). Failing such calls fast with a
// precise error lets the LLM self-correct on the very next iteration
// instead of stalling the turn.
func clientToolIsAdvertised(name string, clientSideTools []utils.FunctionToolsRequest) bool {
	for _, tool := range clientSideTools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

// alwaysEnabledServerTools are server-side tools that GetRequests force-includes
// regardless of the per-model tool picker (or that are gated by separate
// context flags), so their execution is never blocked by the enablement check.
var alwaysEnabledServerTools = map[string]bool{
	ai_tools.WaitToolID:        true,
	ai_tools.NotifyToolID:      true,
	"conversation_attachments": true,
	"read_document":            true,
	"search_document":          true,
	"retrieve_server_skill":    true,
}

// isToolEnabled reports whether the conversation's model selection enables the
// named server-side tool in this request. GetRequests only ADVERTISES enabled
// tools (plus the force-included set), but the model can still hallucinate a
// call to a tool it was never shown. Historically any server-side tool was
// executed unconditionally: the ask/auto split only distinguished "ask" from
// everything-else, so a DISABLED tool whose name is absent from the Tools map
// fell through as auto-run — e.g. update_important_memory kept writing global
// memory even after the user disabled the tool in the picker. Mirror the
// client-side "advertised" fast-fail and refuse to run disabled tools.
func (ar *ActiveRequest) isToolEnabled(payload ChatPayload, name string) bool {
	if alwaysEnabledServerTools[name] {
		return true
	}
	ms := payload.ModelSelected.Text
	if ms == nil || len(ms.Tools) == 0 {
		// No enabled-tool set on this request: only force-included tools run.
		return false
	}
	mode, ok := ms.Tools[name]
	return ok && mode != "off"
}

// RunLLMLoop is the autonomous server-side LLM loop. It runs as a goroutine
// that outlives the HTTP connection. It calls the LLM, processes tool calls,
// and broadcasts all events to connected SSE clients.
//
// The loop continues until:
//   - The LLM returns a response with no tool calls (normal completion)
//   - Client-side tool calls are needed (state set to waiting_for_tool)
//   - The context is canceled (user cancellation or timeout)
func (ar *ActiveRequest) RunLLMLoop(ctx context.Context, conversation utils.Conversation, payload ChatPayload) {
	defer ar.cleanup(ctx)

	utils.Log("[LLMLoop] Starting for conversation %s with %d connected clients", ar.ConversationID, ar.ClientCount())

	// Runaway-loop guard: count LLM iterations in this request. A workflow
	// can legitimately loop dozens to hundreds of times (tool → LLM → tool
	// …) while making real progress — e.g. a 60-iteration continue-turn was
	// observed on 2026-10-14 where the previous hard cap of 60 halted a
	// conversation mid-task (screenshots, history rewrite, PR prep all
	// done; the guard killed it before the final store PR update). A stuck
	// conversation, by contrast, repeats the *same* tool call against a
	// conversation that never changes. We can't cheaply detect "same" here,
	// so the cap exists purely to bound the damage (observed pre-#56:
	// "Cosmos Init Refactor" ran for hours, pushing ~5,000 messages and a
	// 550 MB WAL before the container was killed).
	//
	// Budget is configurable via MAX_LOOP_ITERATIONS and defaults well above
	// any observed healthy turn, so legitimate long runs are not interrupted.
	// WAL checkpointing (#56) keeps disk churn bounded while a run is in
	// progress. The long_task reminder cap (LongTaskMaxReminders) bounds the
	// "keep going" nudge path; this bounds everything else.
	maxLoopIterations := maxLoopIterationsFromEnv()
	iterations := 0

	// Zero-progress stall guard: a healthy loop persists at least one
	// message per iteration (the streamed assistant message plus any tool
	// results). A stuck conversation — the model re-emitting the same tool
	// calls that were already dropped as duplicates, tools failing before
	// anything reaches the DB, or a provider returning empty completions
	// with tool calls — can spin the LLM loop back-to-back with no
	// persisted growth. MAX_LOOP_ITERATIONS bounds it eventually, but each
	// iteration is a full provider round-trip plus JSON/DB work, so 150 hot
	// iterations still burn several minutes of whole cores (observed: a
	// production instance pinned at ~415% CPU for 24h+). Halt a few
	// consecutive zero-progress iterations in instead and let the user
	// resume.
	//
	// Configurable per-deployment via LOOP_PROGRESS_STALL_LIMIT, mirroring
	// MAX_LOOP_ITERATIONS.
	progressStallLimit := progressStallLimitFromEnv()
	zeroProgressStreak := 0

	// Retry guard for zero-byte idle timeouts (see ErrStreamIdleTimeout).
	// Bounded so a genuinely dead provider cannot spin the loop forever;
	// each retry re-issues the request against a fresh stream.
	maxStreamRetries := 2
	streamRetries := 0

	// Durable-fold budget for this turn (context-length recovery). Bounded
	// so a fold that removes nothing cannot spin the loop: after
	// ultracaveMaxFoldsPerTurn folds the recovery falls through to the
	// in-memory trim and then to the error path.
	ultracaveFoldsThisTurn := 0
	// guardOverrideUsed bounds the guard-forecast override to ONE per loop
	// (see contextRecoveryExhausted at the recovery site).
	guardOverrideUsed := false

	// Retry guard for empty completions: the stream ended cleanly (provider
	// sent [DONE]) but produced no text and no tool calls. finalizeStream
	// skips persisting those, so a retry needs no cleanup. Bounded like
	// maxStreamRetries; after the budget is exhausted we surface an honest
	// assistant message instead of looping or going silently idle.
	maxEmptyRetries := 2
	emptyCompletionRetries := 0

	for {
		select {
		case <-ar.Ctx.Done():
			ar.flushPartialResponse(ctx, conversation)
			return
		default:
		}

		iterations++
		// Tail state at the START of this iteration, before the LLM call below
		// persists anything. Used by the zero-progress guard to tell "the user
		// queued a new prompt mid-turn" (real work) from "the model re-emits the
		// same call" (a spin).
		tailAtIterStart := tailIsUserMessage(conversation.Messages)

		if iterations > maxLoopIterations {
			// A prompt queued during the last iteration is unanswered. Spending
			// one more iteration on it beats telling the user the budget ran out
			// while their message sits in the DB with no reply.
			if tailIsUserMessage(conversation.Messages) {
				utils.Log("[LLMLoop] iteration budget (%d) reached for %s with a queued prompt — spending one iteration on it", maxLoopIterations, ar.ConversationID)
				maxLoopIterations++
			} else {
				utils.Log("[LLMLoop] iteration budget (%d) exceeded for conversation %s after %d productive iterations — going idle (runaway loop guard)", maxLoopIterations, ar.ConversationID, iterations-1)
				ar.Broadcast(SSEEvent{
					Type:           "text",
					Content:        fmt.Sprintf("(This turn exceeded the %d-step loop budget and was paused to guard against a runaway loop. If work was still in progress, send a message to continue — the state is preserved.)", maxLoopIterations),
					ConversationID: ar.ConversationID,
				})
				ar.setState(ctx, utils.StateIdle)
				ar.BroadcastStatus("", "")
				ar.Broadcast(SSEEvent{
					Type:           "done",
					ConversationID: ar.ConversationID,
					Title:          conversation.Title,
				})
				return
			}
		}

		// Snapshot the persisted-message count at the start of this
		// iteration. After the stream + tool execution, growth means real
		// forward progress; no growth means the loop is spinning.
		iterStartMsgCount := len(conversation.Messages)

		model := SelectModel(payload.ModelSelected, conversation)
		ar.Model = model

		ar.ResetBuffer()
		ar.BroadcastStatus("typing", "")
		utils.Log("[LLMLoop] Calling LLM with model %s", model.Name)
		response, metrics, err := SendChatCompletion(ar.Ctx, model, conversation, payload)
		if metrics != nil {
			ar.CompressBefore = metrics.HrBefore
			ar.CompressAfter = metrics.HrAfter
		}
		if err != nil {
			if ar.Ctx.Err() != nil {
				ar.flushPartialResponse(ctx, conversation)
				return
			}
			if isContextLengthError(err) {
				// The conversation outgrew the model's context window. Compaction
				// is DURABLE first: the in-memory trim (CompactConversationForContext)
				// is discarded by the next DB reload, so a long conversation
				// re-inflated and re-hit the context-length guard on EVERY turn
				// (observed: 381k tokens vs 131k limit, every "continue" resuming
				// straight back into the same provider error).
				//
				// Order, and why:
				//   1. DURABLE fold (db.CompactConversationDurable, machine-only,
				//      no LLM): rows are FLAGGED compacted and the deterministic
				//      megacave roll-up stands in for them, so the shrink survives
				//      the reload and every later request. The boundary comes from
				//      UltracaveOverflowFoldFrom — the same target arithmetic the eco
				//      trigger uses, clamped so it never folds the newest user turn
				//      and never starts the live window on an orphan tool row.
				//   2. Reload via db.GetConversationByIdInternal, which is the
				//      LLM-facing view (folded rows already excluded).
				//   3. Only if the durable fold folded 0 rows (boundary refused:
				//      everything foldable is already folded) refine the roll-up
				//      with the model, in place — see RefineRollupSummary. There is
				//      no in-memory trim any more: a lossy per-request trim is the
				//      silent history loss this subsystem exists to prevent.
				utils.Error("[LLMLoop] context length exceeded — compacting history durably and retrying", err)
				before := len(conversation.Messages)
				// The fold's LLM-first summary needs the CONVERSATION'S CHAT MODEL and
				// the payload shape the loop's requests carried, so the summary
				// request replays the prefix the backend already has cached.
				foldTarget := foldSummaryTarget{
					model:   model,
					payload: payload,
				}
				reloaded, foldedRows, foldErr := ultracaveDurableFoldForLoop(userContextFor(ar.UserID), ar.ConversationID, conversation.Messages, ultracaveFoldsThisTurn, foldTarget)
				if foldErr != nil {
					utils.Error("[LLMLoop] durable fold failed", foldErr)
				}
				if foldedRows > 0 && reloaded != nil {
					ultracaveFoldsThisTurn++
					conversation.Messages = reloaded
					after := len(conversation.Messages)
					utils.Log("[LLMLoop] durable fold for %s: %d rows folded, history %d -> %d messages (view ≈%d tokens, fold #%d)",
						ar.ConversationID, foldedRows, before, after, SentViewTokens(conversation.Messages), ultracaveFoldsThisTurn)
					ar.Broadcast(SSEEvent{
						Type:           "text",
						Content:        fmt.Sprintf("(The conversation was too long for the model's context window — %d of its oldest messages were archived into the durable summary, which replaces them in new requests. The full transcript stays in your history. Retrying …)", foldedRows),
						ConversationID: ar.ConversationID,
					})
					continue
				}
				// Nothing durable could be folded (0 rows): every foldable row is
				// already folded, so the ONLY thing left that can shrink the view
				// is the roll-up itself. Refine it with the model — one more
				// summariser pass over the existing checkpoint, asked to drop what
				// is no longer in active use — and rewrite that text IN PLACE.
				//
				// This replaces the ephemeral in-memory trim that used to sit here.
				// That trim dropped whole live turns from the request without
				// recording it: the user kept the full transcript in the client and
				// the model answered from a fragment, and the announced text claimed
				// a compaction that the next DB reload undid. A roll-up refine is
				// durable, it summarises text that already stands in for rows the
				// DB has marked compacted (so no live turn is touched), and it keeps
				// the pair's row ids and seq layout — the prompt head's identity
				// survives, only its content changes, and it changes once.
				refined, refineErr := RefineRollupSummary(userContextFor(ar.UserID), ar.ConversationID, conversation.Messages, foldTarget.model, foldTarget.payload)
				if refineErr != nil {
					utils.Error("[LLMLoop] roll-up refine failed", refineErr)
				}
				if refined {
					reloaded2, rlErr := db.GetConversationByIdInternal(userContextFor(ar.UserID), ar.ConversationID)
					if rlErr == nil && reloaded2 != nil {
						after := len(reloaded2.Messages)
						utils.Log("[LLMLoop] roll-up refined durably: view %d -> %d messages (≈%d tokens)", before, after, SentViewTokens(reloaded2.Messages))
						ar.Broadcast(SSEEvent{
							Type:           "text",
							Content:        "(The conversation was too long for the model's context window — the summary of its earlier, already-archived turns was rewritten to a shorter one. Retrying …)",
							ConversationID: ar.ConversationID,
						})
						conversation.Messages = reloaded2.Messages
						continue
					}
				}
				// THE GUARD'S FORECAST MAY NOT KILL THE TURN (2026-11-27). Two
				// sources reach this recovery via isContextLengthError: the
				// provider's own context_length_exceeded — a measured fact — and
				// the preemptive guard's estimate, a forecast. When the forecast
				// finds nothing left to shrink, the request ships un-shrunken and
				// the provider decides. Observed on a NEW conversation, 6 rows,
				// 27K tokens on the wire: the guard estimated 523348 tokens, the
				// fold refused (its floor is the newest user row, at seq 0), the
				// refine had no checkpoint pair — and the user was told a 27K
				// conversation does not fit a 262144 window, and the turn died.
				// The provider answered that same request at 33645 tokens, 100%
				// cache hit. One override per loop: if the provider then refuses,
				// the recovery runs with a true overflow and takes the honest
				// terminal path below.
				if contextRecoveryExhausted(err, guardOverrideUsed) {
					guardOverrideUsed = true
					payload.GuardOverride = true
					utils.Error("[LLMLoop] the guard's estimate found nothing to shrink — shipping the request and letting the provider decide", err)
					ar.Broadcast(SSEEvent{
						Type:           "text",
						Content:        "(Nothing left to archive on this turn — sending the request as it is. If the model refuses it, the conversation is genuinely too long for this window.)",
						ConversationID: ar.ConversationID,
					})
					continue
				}
				// Both durable moves are exhausted: the rows that could be folded
				// are folded, and the roll-up cannot be shortened (no pair, no room
				// in the window for a summariser round-trip, or the model refused).
				// Say so and fail the turn. The in-memory trim is gone: a request
				// built from a silently shortened history answers from a fragment
				// while the user watches the full transcript, which is the failure
				// this subsystem exists to make impossible.
				utils.Error("[LLMLoop] context length exceeded and no durable shrink is available", nil)
				ar.Broadcast(SSEEvent{
					Type:           "text",
					Content:        "(The conversation is too long for this model's context window and it cannot be shortened further: every foldable turn is already archived and the archive summary cannot shrink inside this window. Start a new conversation, or switch to a model with a larger context window.)",
					ConversationID: ar.ConversationID,
				})
				return
				// Compaction left the history unchanged — fall through to the
				// error path rather than looping forever.
			}
			utils.Error("[LLMLoop] Error calling LLM", err)
			ar.Broadcast(SSEEvent{
				Type:           "error",
				Content:        err.Error(),
				ConversationID: ar.ConversationID,
			})
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			return
		}

		// Process the streaming response (always OpenAI format via LiteLLM)
		sp := NewStreamProcessor(ar, model, conversation)
		assistantMessage, err := sp.ProcessStandardStream(ar.Ctx, response.(io.ReadCloser))
		if err != nil {
			utils.Error("[LLMLoop] Error processing stream", err)
			if ar.Ctx.Err() != nil {
				ar.flushPartialResponse(ctx, conversation)
				return
			}
			// The stream ended in an error (e.g. SSE idle timeout holding no
			// bytes — see idleTimeoutReader). A zero-byte stall does NOT mean
			// the model is dead: since the provider accepted the request
			// (200 OK) and no bytes ever arrived, nothing was emitted and the
			// turn state is intact. Retry a bounded number of times instead of
			// giving up — the workflow must not stop dead in the water because
			// one slow local prefill exceeded the idle window. Only after the
			// retries are exhausted do we mark the turn errored and go idle so
			// the UI shows the failure instead of hanging forever.
			if errors.Is(err, ErrStreamIdleTimeout) && streamRetries < maxStreamRetries {
				streamRetries++
				utils.Log("[LLMLoop] stream idle (no bytes) for %s — retry %d/%d", ar.ConversationID, streamRetries, maxStreamRetries)
				ar.Broadcast(SSEEvent{
					Type:           "text",
					Content:        fmt.Sprintf("(The model went silent — retrying (%d/%d)…)", streamRetries, maxStreamRetries),
					ConversationID: ar.ConversationID,
				})
				continue
			}
			// Stream retries exhausted on a zero-byte idle stall. Persist an
			// honest notice so the conversation shows what happened even
			// after a client reload (a bare error Broadcast is not stored),
			// then go idle — the turn state is intact and the user can send
			// "continue" to resume. On a slow self-hosted model the retries
			// already re-issued the prompt; serialization (LLMSem held for
			// the whole stream) prevents the concurrent-prefill pile-up that
			// used to cause these stalls in the first place.
			if errors.Is(err, ErrStreamIdleTimeout) {
				utils.Log("[LLMLoop] stream idle retries exhausted for %s — persisting notice and going idle", ar.ConversationID)
				notice := utils.Message{
					Role:      "assistant",
					Content:   utils.NewTextContent(fmt.Sprintf("The model did not respond within %d attempt(s) (silent stream). Your work is preserved — send \"continue\" to resume.", streamRetries+1)),
					Timestamp: time.Now().Format(time.RFC3339),
					Model:     ar.Model,
				}
				if updated, _, pushErr := db.PushMessage(ctx, conversation, notice); pushErr == nil {
					conversation = updated
					ar.Broadcast(SSEEvent{
						Type:           "text",
						Content:        notice.Content.TextContent(),
						ConversationID: ar.ConversationID,
					})
				} else {
					utils.Error("[LLMLoop] failed to persist idle-timeout notice", pushErr)
				}
			}
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			ar.Broadcast(SSEEvent{
				Type:           "error",
				Content:        err.Error(),
				ConversationID: ar.ConversationID,
			})
			return
		}

		utils.Log("[LLMLoop] Stream complete. Text length: %d, Tool calls: %d", len(ar.TextBuffer.String()), len(assistantMessage.ToolCalls))

		// Refresh conversation from DB (finalizeStream already pushed the assistant message)
		// Use the internal variant so any eco checkpoint pair is included —
		// the staged eco resolver (resolveEcoContextCompaction) handles
		// whether to keep or drop it based on the user's eco toggle.
		updatedConversation, err := db.GetConversationByIdInternal(ctx, ar.ConversationID)
		if err != nil {
			utils.Error("[LLMLoop] Error refreshing conversation from DB", err)
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			return
		}
		conversation = *updatedConversation
		// Keep ar.ModelSelected in sync with the persisted conversation so
		// BroadcastStatus (which is read by all sidebar clients via the global
		// status stream) carries the latest lock / folder / eco snapshot.
		ar.ModelSelected = conversation.ModelSelected

		// If no tool calls, we're done
		if len(assistantMessage.ToolCalls) == 0 {
			// Empty completion: the stream ended cleanly ([DONE]) but the
			// model emitted neither text nor tools. finalizeStream skipped
			// persisting it, so nothing has been saved and retrying is free.
			// This covers providers that "complete" with zero output (a
			// degenerate [DONE], an empty choices array, a swallowed finish
			// reason). Retry a bounded number of times with a visible notice,
			// then surface an honest message instead of silently going idle.
			if isEmptyCompletion(assistantMessage) && emptyCompletionRetries < maxEmptyRetries {
				emptyCompletionRetries++
				utils.Log("[LLMLoop] empty completion (no text, no tool calls) for %s — retry %d/%d", ar.ConversationID, emptyCompletionRetries, maxEmptyRetries)
				ar.Broadcast(SSEEvent{
					Type:           "text",
					Content:        fmt.Sprintf("(The model returned an empty response — retrying (%d/%d)…)", emptyCompletionRetries, maxEmptyRetries),
					ConversationID: ar.ConversationID,
				})
				continue
			}

			// Retries exhausted and the model still produced nothing. Surface
			// it as a real, persisted assistant message so the conversation
			// shows what happened instead of looking halted — then fall
			// through to the normal idle+done path below.
			if isEmptyCompletion(assistantMessage) {
				utils.Log("[LLMLoop] empty completion persisted after %d attempt(s) for %s — surfacing notice", emptyCompletionRetries+1, ar.ConversationID)
				notice := utils.Message{
					Role:      "assistant",
					Content:   utils.NewTextContent(fmt.Sprintf("The model returned an empty response after %d attempt(s). This can happen when the model stalls or the provider drops the completion. Please try again, or ask me to continue.", emptyCompletionRetries+1)),
					Timestamp: time.Now().Format(time.RFC3339),
					Model:     ar.Model,
				}
				updated, _, err := db.PushMessage(ctx, conversation, notice)
				if err != nil {
					utils.Error("[LLMLoop] failed to persist empty-completion notice", err)
				} else {
					conversation = updated
					ar.Broadcast(SSEEvent{
						Type:           "text",
						Content:        notice.Content.TextContent(),
						ConversationID: ar.ConversationID,
					})
				}
			}

			// Adopt a user message that landed while this turn was streaming.
			// The conversation was just refreshed from the DB, so if it now
			// ends with a user message we have not answered, going idle would
			// silently drop it (the client that queued it adopted this loop and
			// is listening on it, expecting an answer). Looping back answers it
			// in THIS loop, which is the whole point: a queued follow-up must
			// never spawn a second concurrent loop.
			//
			// Self-limiting: continuing is only possible when the last message
			// is from the user, and the iteration below always persists an
			// assistant reply, so the tail can only be consumed once.
			if tailIsUserMessage(conversation.Messages) {
				utils.Log("[LLMLoop] tail user message queued during turn for %s — continuing to answer it", ar.ConversationID)
				continue
			}

			// If a long_task list still has outstanding items, inject a
			// synthetic tool result that reminds the LLM to keep going.
			// Returns true when a reminder was injected — in that case we
			// loop back to the LLM instead of going idle.
			if injectLongTaskReminder(ctx, ar, &conversation) {
				continue
			}

			utils.Log("[LLMLoop] No tool calls, setting idle and broadcasting done")
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			modelSelectedSnap := conversation.ModelSelected
			ar.Broadcast(SSEEvent{
				Type:           "done",
				ConversationID: ar.ConversationID,
				Title:          conversation.Title,
				ModelSelected:  &modelSelectedSnap,
			})

			// Auto-generate title for new conversations
			if conversation.Title == "New Chat" {
				titleMsSnap := conversation.ModelSelected
				go func() {
					title, icon, err := generateTitleAndIcon(ctx, conversation)
					if err != nil {
						utils.Error("[LLMLoop] Auto title generation failed", err)
						return
					}
					utils.Log("[LLMLoop] Auto-generated title for %s: %s", ar.ConversationID, title)
					StatusRegistry.BroadcastToUser(ar.UserID, StatusEvent{
						ConversationID: ar.ConversationID,
						State:          string(utils.StateIdle),
						Title:          title,
						Icon:           icon,
						ModelSelected:  &titleMsSnap,
					})
				}()
			}

			// Eco-mode rolling-checkpoint compaction. Spawned at the end of
			// the LLM loop so it can read the just-recorded assistant
			// prompt_tokens. Uses an independent user-scoped context so a
			// client disconnect doesn't interrupt the summary call.
			go runEcoSummary(userContextFor(ar.UserID), ar.ConversationID)

			return
		}

		// Drop tool calls that already have a tool result in THIS TURN — the
		// stream processor pushes synthetic failure results for tool calls
		// whose args were truncated, so re-dispatching them here would just
		// produce duplicate results in DB. Scope to the turn: providers reuse
		// short tool-call ids ("call_0") across turns, so a whole-history
		// lookup would wrongly treat every old "call_0" result as this turn's
		// result and drop the fresh call — the workflow then re-issues the
		// same call forever (crash loop). Unique minted ids make the
		// turn-scoped lookup exact.
		existingResults := make(map[string]bool, len(assistantMessage.ToolCalls))
		// The last user message demarcates this turn: only tool results
		// persisted after it belong to the calls we just received. Results
		// from earlier turns (same provider id "call_0") must never count.
		for i := len(conversation.Messages) - 1; i >= 0; i-- {
			m := conversation.Messages[i]
			if m.Role == "user" {
				break
			}
			if m.Role == "tool" && m.ToolCallID != "" {
				existingResults[m.ToolCallID] = true
			}
		}
		if len(existingResults) > 0 {
			remaining := make([]utils.ToolCall, 0, len(assistantMessage.ToolCalls))
			for _, tc := range assistantMessage.ToolCalls {
				if !existingResults[tc.ID] {
					remaining = append(remaining, tc)
				}
			}
			assistantMessage.ToolCalls = remaining
		}

		// Categorize tool calls: server-side vs client-side
		serverTools, clientTools := categorizeToolCalls(ar.UserID, assistantMessage.ToolCalls)

		// Fast-fail client tools that can never be answered. Two cases:
		//   1) The client did NOT advertise the tool in this request - the
		//      model hallucinated the name (production: `write_file` and
		//      `filesystem_server__fs_edit` from strata-swift; the real
		//      tools are fs_read / fs_write).
		//   2) Nobody can run it: no SSE client is attached to this loop AND
		//      no live app of this user is on the status stream - a cron run,
		//      a background sub-agent, or a watchdog resume nobody re-attached.
		// Both get a precise synthetic error result immediately so the LLM
		// self-corrects on the next iteration instead of stalling.
		//
		// Case (2) needs a bounded grace window. The stall watchdog resumes a
		// parked loop on a FRESH ActiveRequest, which starts with zero clients;
		// a live desktop client (status stream connected, per-conversation
		// stream re-attaching right now) would otherwise be failed instantly,
		// burning one provider round-trip per iteration on a conversation whose
		// device is present. See clientToolReattachGrace.
		if len(clientTools) > 0 {
			var executable []utils.ToolCall
			// The reattach wait is paid once per tool batch, not per call.
			reattachChecked := false
			hasClientNow := false
			// The liveness probe below is paid once per batch as well: an app
			// that does not answer a ping will not answer a second one.
			probed := false
			for _, tc := range clientTools {
				advertised := clientToolIsAdvertised(tc.Function.Name, payload.ClientSideTools)
				hasConversationClient := ar.ClientCount() > 0
				// A live device claim makes the tool dispatchable WITHOUT a
				// conversation stream, so the reattach grace must not be paid
				// for it (the stream is not coming, the channel is already open).
				//
				// It is consulted with a stream attached too, which is the
				// chat-path gap this fixes (production 2026-11-20, conversation
				// f533e88d: a browser tab streaming the chat has no device
				// shell - web has no Process.start - so the app shipped no
				// shell def, the Registry stub was still advertised to the
				// model, and the loop parked on a client that can NEVER run the
				// tool: 90s stall, watchdog timeout, every retry identical. The
				// user's desktop app held a live claim the whole time.)
				hasDeviceClaim := advertised && DeviceRegistry.ClaimedTool(tc.Function.Name, ar.UserID)
				if advertised && !hasConversationClient && !hasDeviceClaim && !reattachChecked {
					reattachChecked = true
					hasClientNow = ar.waitForClient(clientToolReattachGrace)
				}
				if advertised && !hasConversationClient {
					hasConversationClient = hasClientNow
				}
				hasStatusClient := StatusRegistry.HasClientForUser(ar.UserID)
				if !clientToolUnreachable(advertised, hasConversationClient, hasStatusClient, hasDeviceClaim) {
					// The device answered its LAST call badly: the stall
					// watchdog synthesized a timeout for this conversation, so
					// the device isolate is parked (blocked syscall, sleeping
					// share, laptop asleep, client quit). A live status stream
					// makes the call look executable, and dispatching it would
					// burn a second full stall budget with an identical
					// outcome. Fail fast inside the memo window; the window
					// expires so a recovered device works again on its own.
					// Skipped only while no SSE client is attached to this loop:
					// a client that just re-attached its stream is very likely
					// the device coming back, and that call is worth the 90s
					// gamble — a device that is truly wedged re-arms the memo
					// via the watchdog, so the worst case is one probe per
					// window, not one per iteration.
					if advertised && clientToolTimeouts.recentlyTimedOut(ar.ConversationID, ar.UserID) {
						// "The device is dead" is only honest if the device is
						// actually unreachable. When this conversation is locked to
						// the app holding the live claim, that app is ONLINE — it
						// refreshes its claim every ~30s — and the memo can be pure
						// residue: the app was abandoned mid-batch by a watchdog and
						// nothing has asked it a question since. Ask it, with one
						// side-effect-free ping, before telling the model the device
						// is dead. Answered → memo cleared, call dispatched.
						// Unanswered → the fast-fail stands, and the probe cost 20s
						// instead of the 180s a real dispatch would have cost.
						if !probed && deviceProbePolicy(
							advertised,
							hasConversationClient,
							clientToolModeIsAsk(payload, tc.Function.Name),
							conversationLockedToClient(&conversation, StatusRegistry.ClientIDForUser(ar.UserID)),
							true,
						) {
							probed = true
							if ar.probeDeviceChannel(ctx, &conversation) {
								executable = append(executable, tc)
								continue
							}
						}
						msg := clientToolDeviceUnresponsive(tc.Function.Name)
						utils.Log("[LLMLoop] client tool %s skipped for %s: device timed out within the last %v (stream attached: %v)", tc.Function.Name, ar.ConversationID, clientToolTimeoutMemoWindow, hasConversationClient)
						synthesizeClientToolResult(ctx, ar, &conversation, tc, msg)
						continue
					}
					executable = append(executable, tc)
					continue
				}
				if advertised && hasStatusClient {
					// Live app, no stream, grace expired: this is the signature of
					// the loop-spinning stall, so make it findable in production.
					utils.Log("[LLMLoop] client tool %s unreachable for %s: user has a live status stream but no conversation stream attached after %v", tc.Function.Name, ar.ConversationID, clientToolReattachGrace)
				}
				msg := "Error: tool '" + tc.Function.Name + "' cannot be executed by this client"
				if !advertised {
					if ai_tools.IsClientSideToolName(tc.Function.Name) {
						// A REAL device tool, simply not advertised: this loop has no
						// client attached, and device tools are only advertised by an
						// app that streams this conversation (jobs.RunPrompt builds a
						// payload without ClientSideTools, so cron/background runs
						// never have them). Saying "the model invented the name" here
						// sent agents down a false "app is offline" diagnosis on
						// 2026-11-19 while the app was in fact running and logged in.
						msg += ": device tools need a live app streaming THIS conversation, and this run has none — background/cron runs never advertise them. The app being running and logged in is not enough. Do not retry this tool from here: hand the device work to a conversation the user opens in the app (conversations__create_conversation), or use a server-side tool."
					} else {
						msg += ": it was not advertised in this request (the model may have invented the name)."
					}
				} else {
					msg += ": no client is connected to this conversation and no live app of this user can run it."
				}
				msg += " If you need filesystem access, retry with a server-side tool (e.g. filesystem_server__fs_read / filesystem_server__fs_write) or one of the tools advertised in this conversation."
				synthesizeClientToolResult(ctx, ar, &conversation, tc, msg)
			}
			clientTools = executable
		}

		// Strict-validate client tool args against the schemas the client
		// advertised in this request. Invalid calls are short-circuited with
		// a synthetic tool-result so the LLM can self-correct on the next
		// turn, and removed from clientTools so the device never executes
		// them.
		if len(clientTools) > 0 {
			var validClient []utils.ToolCall
			for _, tc := range clientTools {
				schema := schemaForClientTool(tc.Function.Name, payload.ClientSideTools)
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				if len(schema) == 0 {
					validClient = append(validClient, tc)
					continue
				}
				ok, errMsg := ai_tools.ValidateToolCallArgs(tc.Function.Name, schema, args)
				if ok {
					validClient = append(validClient, tc)
					continue
				}

				toolMessage := utils.Message{
					Role:       "tool",
					Content:    utils.NewTextContent(errMsg),
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Timestamp:  time.Now().Format(time.RFC3339),
				}
				ar.Broadcast(SSEEvent{
					Type:           "tool_result",
					ToolCallID:     tc.ID,
					ToolName:       tc.Function.Name,
					ToolResult:     errMsg,
					IsServer:       false,
					ConversationID: ar.ConversationID,
				})
				updatedConv, _, pushErr := db.PushMessage(ctx, conversation, toolMessage)
				if pushErr != nil {
					utils.Error("[LLMLoop] Error saving client-tool validation error to DB", pushErr)
				} else {
					conversation = updatedConv
				}
			}
			clientTools = validClient
		}

		// Device channel: dispatch client tools IN PLACE when this loop has no
		// conversation SSE client attached (docs/device-channel.md).
		//
		// This is the whole point of the feature. A background run has no
		// stream to deliver a tool_use event to, so parking in
		// waiting_for_tool — the chat path's behaviour — is what made every
		// cron/webhook/sub-agent device call stall 90s and then synthesize a
		// timeout. With a live claim the app is reachable on the app-wide
		// status stream, so the loop blocks here, the device executes, the
		// result is persisted, and the loop continues to the LLM exactly as it
		// does for a batch of server-side tools.
		//
		// Gated on ar.ClientCount() == 0: the chat path (broadcast tool_use,
		// park, stall watchdog) is untouched and stays byte-identical.
		//
		// Sequential on purpose: the device serialises shell work, and two
		// concurrent device calls racing on the same app (e.g. two fs_write of
		// the same file) is a data race on the user's disk.
		//
		// Also covers the CHAT case, which is the bug this fixes: a stream IS
		// attached, but the streaming app did not advertise the tool, so that
		// client cannot run it. Two real shapes: a web tab (no shell, no
		// folder tools) and a desktop window whose picker has the tool off,
		// while the user's other, capable app holds the live claim. Routing the
		// call to the claim answers it in seconds instead of parking the turn
		// on a client that will never answer. A tool the streaming client DID
		// advertise keeps the chat path byte-for-byte, so the normal desktop
		// case is untouched and consent stays with the client the user picked.
		if len(clientTools) > 0 {
			var parkable []utils.ToolCall
			for _, tc := range clientTools {
				// Only a LIVE CLAIM makes a call dispatchable: an unclaimed
				// client tool keeps the pre-existing path (park + stall
				// watchdog) untouched, byte-for-byte.
				if !DeviceRegistry.ClaimedTool(tc.Function.Name, ar.UserID) {
					parkable = append(parkable, tc)
					continue
				}
				if !deviceChannelSteersCall(
					ar.ClientCount() > 0,
					clientToolIsAdvertised(tc.Function.Name, payload.ClientSideTools),
					clientToolModeIsAsk(payload, tc.Function.Name),
					conversationLockedToClient(&conversation, StatusRegistry.ClientIDForUser(ar.UserID)),
				) {
					parkable = append(parkable, tc)
					continue
				}
				// "ask" needs an interactive human. A background run has nobody
				// to approve it, and parking in waiting_for_approval would sit
				// until the watchdog times the turn out. Synthesize an
				// explanatory result instead of executing: auto-approving an
				// ask-mode tool would defeat the user's consent setting.
				if clientToolModeIsAsk(payload, tc.Function.Name) {
					utils.Log("[LLMLoop] device tool %s skipped for %s: mode is 'ask' and this run has no interactive client to approve it", tc.Function.Name, ar.ConversationID)
					synthesizeClientToolResult(ctx, ar, &conversation, tc, deviceToolAskModeError(tc.Function.Name))
					continue
				}
				// Blocks in place. Whether the device answers, times out, or the
				// request is cancelled, a tool row is persisted — the model sees
				// an answer for this call and the loop continues to the LLM with
				// all results in place, like a batch of server-side tools.
				if _, ok := ar.dispatchDeviceTool(ctx, &conversation, tc, payload, deviceToolTimeout); !ok {
					utils.Log("[LLMLoop] device tool %s not completed for %s", tc.Function.Name, ar.ConversationID)
				}
			}
			clientTools = parkable
		}

		// Split server tools into auto-execute vs needs-approval
		var askServerTools []utils.ToolCall
		if payload.ModelSelected.Text != nil && len(payload.ModelSelected.Text.Tools) > 0 {
			var autoServerTools []utils.ToolCall
			for i := range serverTools {
				mode := payload.ModelSelected.Text.Tools[serverTools[i].Function.Name]
				if mode == "ask" {
					askServerTools = append(askServerTools, serverTools[i])
				} else {
					autoServerTools = append(autoServerTools, serverTools[i])
				}
			}
			serverTools = autoServerTools
		}

		// Execute auto server-side tools
		cancelled := false
		for i := range serverTools {
			tc := &serverTools[i]
			enrichToolCallMetadata(tc)

			var resultContent utils.MessageContent

			select {
			case <-ar.Ctx.Done():
				cancelled = true
				resultContent = utils.NewTextContent("Cancelled by user")
			default:
				ar.BroadcastStatus("tool_use", tc.Function.Name)
				msSnap := conversation.ModelSelected
				ar.Broadcast(SSEEvent{
					Type:           "tool_use",
					ToolCall:       tc,
					IsServer:       true,
					ConversationID: ar.ConversationID,
					ModelSelected:  &msSnap,
				})

				resultContent = executeServerTool(ar.Ctx, ar, *tc, payload)
			}

			// Extract blobs from tool result before saving
			toolMessage := utils.Message{
				Role:       "tool",
				Content:    resultContent,
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Timestamp:  time.Now().Format(time.RFC3339),
			}
			if !cancelled {
				if err := storage.ExtractBlobsFromMessage(ar.UserID, &toolMessage); err != nil {
					utils.Error("[LLMLoop] Error extracting blobs from tool result", err)
				}

				ar.Broadcast(SSEEvent{
					Type:           "tool_result",
					ToolCallID:     tc.ID,
					ToolName:       tc.Function.Name,
					ToolResult:     toolMessage.TextContent(),
					IsServer:       true,
					ConversationID: ar.ConversationID,
				})
			}

			updatedConv, _, pushErr := db.PushMessage(ctx, conversation, toolMessage)
			if pushErr != nil {
				utils.Error("[LLMLoop] Error saving tool result to DB", pushErr)
			} else {
				conversation = updatedConv
			}
		}

		// If a wait tool was called, pause the loop in place until the timer
		// elapses (or the request is cancelled), then inject a 'Timer is done'
		// signal and loop back to the LLM. Done in-place rather than handed
		// off to a separate goroutine so the existing ActiveRequest and its
		// SSE clients stay attached for the resume.
		waitSeconds := 0
		for _, tc := range serverTools {
			if tc.Function.Name == ai_tools.WaitToolID {
				if s := ai_tools.ParseWaitSeconds(tc.Function.Arguments); s > waitSeconds {
					waitSeconds = s
				}
			}
		}
		if waitSeconds > 0 && !cancelled {
			utils.Log("[LLMLoop] wait tool called for %ds — pausing loop in place", waitSeconds)
			if !pauseForWait(ctx, ar, &conversation, waitSeconds) {
				ar.flushPartialResponse(ctx, conversation)
				return
			}
			continue
		}

		// If cancelled, also fill in results for ask-server and client-side tools, then stop
		if cancelled {
			allRemaining := append(askServerTools, clientTools...)
			for i := range allRemaining {
				tc := &allRemaining[i]
				toolMessage := utils.Message{
					Role:       "tool",
					Content:    utils.NewTextContent("Cancelled by user"),
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Timestamp:  time.Now().Format(time.RFC3339),
				}
				updatedConv, _, pushErr := db.PushMessage(ctx, conversation, toolMessage)
				if pushErr != nil {
					utils.Error("[LLMLoop] Error saving cancelled tool result to DB", pushErr)
				} else {
					conversation = updatedConv
				}
			}
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			return
		}

		// If there are ask-server tools or client-side tools, pause and wait.
		// We stamp the conversation's current ModelSelected onto every
		// tool_use event here so any *other* connected client receives the
		// current lock holder before they'd race to dispatch the client-side
		// tools themselves.
		if len(askServerTools) > 0 || len(clientTools) > 0 {
			msSnap := conversation.ModelSelected
			for i := range askServerTools {
				tc := &askServerTools[i]
				enrichToolCallMetadata(tc)
				ar.Broadcast(SSEEvent{
					Type:           "tool_use",
					ToolCall:       tc,
					IsServer:       true,
					ConversationID: ar.ConversationID,
					ModelSelected:  &msSnap,
				})
			}
			for _, toolCall := range clientTools {
				tc := toolCall
				ar.Broadcast(SSEEvent{
					Type:           "tool_use",
					ToolCall:       &tc,
					IsServer:       false,
					ConversationID: ar.ConversationID,
					ModelSelected:  &msSnap,
				})
			}

			// Use waiting_for_approval if any tool (server or client) is in "ask" mode
			waitState := utils.StateWaitingForTool
			hasAskTools := len(askServerTools) > 0
			if !hasAskTools && payload.ModelSelected.Text != nil {
				for _, tc := range clientTools {
					if payload.ModelSelected.Text.Tools[tc.Function.Name] == "ask" {
						hasAskTools = true
						break
					}
				}
			}
			if hasAskTools {
				waitState = utils.StateWaitingForApproval
			}
			ar.setState(ctx, waitState)
			doneSnap := conversation.ModelSelected
			ar.Broadcast(SSEEvent{
				Type:           "state_change",
				State:          string(waitState),
				ConversationID: ar.ConversationID,
				ModelSelected:  &doneSnap,
			})
			ar.Broadcast(SSEEvent{
				Type:           "done",
				ConversationID: ar.ConversationID,
				ModelSelected:  &doneSnap,
			})
			// Wait for the client to POST tool results / approvals — but not
			// forever. A disconnected or unresponsive client would otherwise
			// strand this conversation in waiting_for_tool / waiting_for_approval
			// indefinitely (observed: "Modbus Template Updates" sat parked for
			// 9+ hours on 2026-09-29→30 because the shell_client__exec result
			// from seq 4274 never arrived). Arm a stall watchdog that
			// synthesizes a timeout result and resumes the loop, so the model
			// can self-correct (e.g. fall back to a server-side tool).
			go armClientToolWatchdog(userContextFor(ar.UserID), ar, &conversation, clientTools, payload.ClientSideTools)
			return
		}

		// Zero-progress stall detection. If this iteration persisted nothing
		// (conversation.Messages did not grow), and we are about to loop
		// back to the LLM anyway, treat consecutive repeats as a stuck spin.
		// Legitimate progress always persists at least the assistant message
		// (finalizeStream) and every executed tool result, so any healthy
		// workflow resets the streak every iteration.
		if len(conversation.Messages) == iterStartMsgCount {
			zeroProgressStreak++
		} else {
			zeroProgressStreak = 0
		}
		// A prompt that arrived during this iteration is queued work, not a
		// spin: the zero-LLM-progress path (all tools executed server-side, the
		// results pushed as messages) legitimately persists 0 messages and a
		// long tool chain can hit the limit, which would drop the queued prompt
		// with a false "stopped making progress" notice.
		if !tailAtIterStart && tailIsUserMessage(conversation.Messages) {
			zeroProgressStreak = 0
		}
		if zeroProgressStreak >= progressStallLimit {
			utils.Log("[LLMLoop] zero-progress stall: %d consecutive iteration(s) persisted no messages for conversation %s — going idle (stall guard)", zeroProgressStreak, ar.ConversationID)
			ar.Broadcast(SSEEvent{
				Type:           "text",
				Content:        fmt.Sprintf("(This conversation stopped making progress after %d step(s) — the loop was paused to stop burning resources. If work was still in progress, send a message to continue — the state is preserved.)", progressStallLimit),
				ConversationID: ar.ConversationID,
			})
			ar.setState(ctx, utils.StateIdle)
			ar.BroadcastStatus("", "")
			ar.Broadcast(SSEEvent{
				Type:           "done",
				ConversationID: ar.ConversationID,
				Title:          conversation.Title,
			})
			return
		}

		// All tools were server-side — loop back to LLM with results
		utils.Log("[LLMLoop] All server tools executed, looping back to LLM")
	}
}

// clientToolStallTimeout is how long the LLM loop waits for a client-side
// tool result before the stall watchdog synthesizes a timeout and resumes.
const clientToolStallTimeout = 90 * time.Second

// clientToolReattachGrace is how long the dispatch path waits for a client to
// re-attach its conversation stream before declaring a client tool
// unexecutable. The stall watchdog resumes a parked loop on a FRESH
// ActiveRequest, which starts with zero SSE clients attached; the app is alive
// (its per-user status stream is connected) and is re-attaching via
// /chat/stream. Failing the tool instantly in that window synthesizes an
// error the model acts on ("no client is connected") while the device is in
// fact about to execute the call — the observed effect is the loop burning a
// full provider round-trip per iteration on a conversation whose device is
// present. A bounded grace window lets the call reach the device and keeps
// the fast-fail for genuinely headless runs (cron, background sub-agents).
const clientToolReattachGrace = 5 * time.Second

// deviceChannelSteersCall reports whether a client-tool call whose tool is
// advertised by the user's live device claim should be dispatched over the
// channel by THIS loop, given what is attached to it. Extracted so the policy
// is unit-testable, like clientToolUnreachable.
//
// Only reached when the claim advertises the tool, so the question is purely
// "who executes it":
//
//   - no conversation stream (background run): steer. This is the #196 case.
//   - stream attached AND that client advertised the tool: do NOT steer. The
//     streaming app is the executor the user chose, and the chat path (broadcast
//     tool_use, park, stall watchdog, approval UI) stays byte-identical for it.
//   - stream attached but the client did NOT advertise the tool: steer. That
//     client cannot run it — a web tab has no device shell at all, and a desktop
//     window whose picker has the tool off cannot dispatch it either. Parking on
//     it is the stall this fixes: 90s, watchdog timeout, same result every retry.
//   - "ask" mode with a stream attached: do NOT steer. The approval prompt lives
//     on the attached client, and steering would auto-execute a call the user
//     configured to require a click.
//   - stream attached, tool advertised, chat LOCKED to the claiming app: steer.
//     Same executor, sturdier transport (see the function body).
func deviceChannelSteersCall(hasConversationClient, advertisedByStreamClient, askMode, lockedToClaim bool) bool {
	if !hasConversationClient {
		// Background run: steer. A caller with ask mode for this tool answers it
		// with the explicit "needs approval, nobody to approve it" result, so
		// steering never auto-executes — it just makes the refusal immediate
		// instead of parking the turn until the stall watchdog.
		return true
	}
	// "ask" needs the approval prompt on the attached client. Auto-executing a
	// call the user configured to require a click would defeat that setting.
	if askMode {
		return false
	}
	if !advertisedByStreamClient {
		return true
	}
	// The attached client CAN run the call, so the chat path is chosen: the loop
	// parks, the app executes its batch, and the app's ONE `tool_results` POST
	// resumes the loop. That path has a reliability ceiling the channel does
	// not: the batch's POST must arrive inside the server's stall budget
	// (clientToolStallTimeout, 90s), and the app's foreground shell bound is
	// 60s + spawn + drain + handoff margin (shell_service.dart) — a long
	// command, or a second call queued behind a wedged one, lands the POST
	// after the watchdog. Production 2026-12-07 (conversation e4e93ea594c801b3):
	// the app ran the command, the POST arrived ~95s after dispatch, the
	// watchdog synthesized "Client did not respond within 1m30s", that answer
	// armed the device-unresponsive memo, and every device call in the thread
	// and in its sub-agents fast-failed for the rest of the window.
	//
	// The device channel has no such ceiling: dispatch blocks in place with its
	// own 180s budget, the result is persisted by the server when it arrives,
	// and a lost POST is retried client-side (device_channel.dart _postResult).
	// So steer whenever the claiming app IS the app this conversation is locked
	// to — that is the executor the user picked, so consent is unchanged and
	// only the transport is upgraded. A chat locked to a DIFFERENT client keeps
	// the chat path byte-for-byte: work must not migrate to another device.
	return lockedToClaim
}

// clientToolUnreachable reports whether a client-side tool call must be
// short-circuited with a synthetic error instead of dispatched. Extracted from
// the loop so the policy is unit-testable.
//
//   - unadvertised: the client did not advertise this tool in the request that
//     started this loop, so no device handler exists (the model invented the
//     name). Always fail fast, whatever the connection state.
//   - no conversation client AND no status-stream client AND no live device
//     claim for this user: nobody can run it. Fail fast (cron / background
//     runs / a resumed loop that nobody re-attached).
//   - advertised + live claim: dispatchable over the device channel, no
//     conversation stream needed.
//   - otherwise: dispatch. A live app for this user exists, so give its
//     stream time to attach.
//
// hasDeviceClaim is the app-wide device channel (docs/device-channel.md): the
// user's live claim advertises device tools even with no conversation stream,
// so a background run (cron, webhook, sub-agent) can dispatch them. When a
// claim exists the reattach grace is not paid — the channel works without a
// conversation stream, so waiting for one that will never arrive only burns
// clientToolReattachGrace per batch.
func clientToolUnreachable(advertised, hasConversationClient, hasStatusClient, hasDeviceClaim bool) bool {
	if !advertised {
		return true
	}
	if hasDeviceClaim {
		return false
	}
	return !hasConversationClient && !hasStatusClient
}

// armClientToolWatchdog runs in the background while the LLM loop is parked
// waiting for the client to POST results for client-side tools. If the client
// never delivers (disconnected tab, missed event, offline device), the
// conversation would otherwise sit in waiting_for_tool / waiting_for_approval
// indefinitely — the "Modbus Template Updates" stall on 2026-09-29→30 (a
// shell_client__exec result from seq 4274 never arrived; the conversation
// sat parked 21:42 → 06:55 until a fresh user message poked it back to life).
//
// On timeout it pushes a synthetic "Client did not respond within 90s" tool
// result for every still-outstanding client tool call, then re-launches the
// LLM loop exactly like a client tool_results POST would (HandleChat /
// HandleApprove path). The model sees the timeout and can self-correct —
// e.g. fall back to a server-side tool — instead of stalling forever.
func armClientToolWatchdog(ctx context.Context, ar *ActiveRequest, conv *utils.Conversation, clientTools []utils.ToolCall, clientSideTools []utils.FunctionToolsRequest) {
	select {
	case <-time.After(clientToolStallTimeout):
	case <-ar.Ctx.Done():
		return // cancelled or superseded
	}

	// Re-check: only synthesize results for tool calls that still have no
	// matching tool row in the DB (the client may have delivered late).
	outstanding := make([]utils.ToolCall, 0, len(clientTools))
	for _, tc := range clientTools {
		if !hasToolResult(ctx, conv.ID, tc.ID) {
			outstanding = append(outstanding, tc)
		}
	}
	if len(outstanding) == 0 {
		return // everything arrived — nothing to do
	}

	utils.Log("[LLMLoop] client tool stall: %d tool call(s) unanswered for %v — synthesizing timeout result", len(outstanding), clientToolStallTimeout)

	// Load the freshest conversation (may contain late client results or a
	// new user message from another tab).
	cur, err := db.GetConversationByIdInternal(ctx, conv.ID)
	if err != nil {
		utils.Error("[LLMLoop] client tool watchdog: could not reload conversation", err)
		return
	}

	// Remember this for the dispatch path: a device that did not answer one
	// call will not answer the next, and re-dispatching burns a fresh 90s per
	// iteration. Cleared when a result does arrive (HandleChat), and expires
	// with the window so a recovered device is usable again. Keyed by the user
	// as well as the conversation: the wedge is a property of the device (one
	// app, one isolate), so one thread must not be the only one that knows.
	clientToolTimeouts.note(cur.ID, ar.UserID)

	now := time.Now().Format(time.RFC3339)
	for _, tc := range outstanding {
		// Skip if a tool row for this call appeared while we were waiting.
		if hasToolResult(ctx, cur.ID, tc.ID) {
			continue
		}
		toolMsg := utils.Message{
			Role:       "tool",
			Content:    utils.NewTextContent("Client did not respond within " + clientToolStallTimeout.String() + ". The client-side tool was not executed. If this task still needs doing, retry with a server-side tool (e.g. system_tools__shell_exec) or ask the user."),
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Timestamp:  now,
		}
		updated, _, pushErr := db.PushMessage(ctx, *cur, toolMsg)
		if pushErr != nil {
			utils.Error("[LLMLoop] client tool watchdog: failed to push timeout result", pushErr)
			continue
		}
		cur = &updated
	}

	// Re-launch the loop (mirrors HandleChat / HandleApprove). The old
	// ActiveRequest was already cleaned up when its loop returned, so a new
	// one is safe to register.
	model := SelectModel(ar.ModelSelected, *cur)
	persistCtx := userContextFor(ar.UserID)
	newAR := NewActiveRequest(cur.ID, ar.UserID, model, ar.ModelSelected)
	cancelCtx, cancelFunc := context.WithCancel(persistCtx)
	newAR.Ctx = cancelCtx
	newAR.Cancel = cancelFunc
	// Atomically claim the resume slot: if the client (or a new /chat)
	// already registered a fresh request while we were synthesizing results,
	// that loop is authoritative and this watchdog must stand down.
	if !RequestRegistry.SetIfAbsent(cur.ID, newAR) {
		utils.Log("[LLMLoop] client tool watchdog: conversation %s already has an active request — standing down", cur.ID)
		return
	}
	if err := db.UpdateConversationState(persistCtx, cur.ID, utils.StateProcessing); err != nil {
		utils.Error("[LLMLoop] client tool watchdog: error setting state", err)
	}

	// Verify the memo before letting it stand for a full window. "The device
	// did not answer" is a claim about the DEVICE, and when this conversation
	// is locked to the app holding the live claim, that app is online — it
	// refreshes its claim every ~30s. Ping it with one side-effect-free echo:
	// if it answers, probeDeviceChannel clears the memo and the model's next
	// call is dispatched instead of fast-failed. Production 2026-12-07: a
	// command that outlived the stall budget armed the memo, and for the next
	// 30 minutes every device call in the thread — and in its sub-agents —
	// answered "the device did not answer its previous call" while the app
	// answered a trivial call in seconds.
	//
	// Fire-and-forget: the resume must not pay the probe's bound, and the
	// resume's own loop re-reads the memo on its next client-tool batch, so a
	// probe that lands in between turns that batch from fast-fail to dispatch.
	if deviceProbePolicy(true, false, false,
		conversationLockedToClient(cur, StatusRegistry.ClientIDForUser(ar.UserID)), true) {
		go newAR.probeDeviceChannel(persistCtx, cur)
	}

	utils.Log("[LLMLoop] client tool watchdog: resuming conversation %s with %d timeout result(s)", cur.ID, len(outstanding))
	newAR.RunLLMLoop(persistCtx, *cur, ChatPayload{
		ConversationID:  cur.ID,
		ModelSelected:   ar.ModelSelected,
		ClientSideTools: clientSideTools,
		AvailableSkills: nil,
	})
}

// synthesizeClientToolResult broadcasts and persists a tool-result message for
// a client-side call the server decided not to dispatch (unadvertised name,
// nobody connected, device recently timed out). Shared so every fast-fail path
// behaves identically: the model sees a tool row, the UI shows it, and the DB
// stays consistent so hasToolResult / turn-scoped dedup agree.
func synthesizeClientToolResult(ctx context.Context, ar *ActiveRequest, conversation *utils.Conversation, tc utils.ToolCall, msg string) {
	toolMessage := utils.Message{
		Role:       "tool",
		Content:    utils.NewTextContent(msg),
		ToolCallID: tc.ID,
		Name:       tc.Function.Name,
		Timestamp:  time.Now().Format(time.RFC3339),
	}
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     tc.ID,
		ToolName:       tc.Function.Name,
		ToolResult:     msg,
		IsServer:       false,
		ConversationID: ar.ConversationID,
	})
	if conversation == nil {
		// Nothing to persist into — the broadcast above is the whole point, and
		// dereferencing a nil conversation would panic the loop goroutine.
		return
	}
	updatedConv, _, pushErr := db.PushMessage(ctx, *conversation, toolMessage)
	if pushErr != nil {
		utils.Error("[LLMLoop] Error saving fast-fail client-tool error to DB", pushErr)
	} else {
		*conversation = updatedConv
	}
}

// DeviceToolRequestType is the StatusEvent.Type of a device-channel frame.
// Legacy status events use "" and are serialized byte-identically to before.
const DeviceToolRequestType = "device_tool_request"

// clientToolModeIsAsk reports whether this request's model selection puts the
// named tool in "ask" mode — i.e. a human has to approve the call.
func clientToolModeIsAsk(payload ChatPayload, name string) bool {
	if payload.ModelSelected.Text == nil {
		return false
	}
	return payload.ModelSelected.Text.Tools[name] == "ask"
}

// deviceToolSource labels a dispatch for the app's UI: "background" for runs
// triggered without a user in front of the screen (cron, webhook, sub-agent),
// "chat" otherwise. The app uses it for the "background run used your device"
// indicator, so an unattended device call is never invisible.
//
// TriggerType is the stored provenance of the conversation (see
// db.SetConversationTrigger), so the label survives a watchdog resume, which
// loses the payload it was launched with.
func deviceToolSource(conversation *utils.Conversation) string {
	if conversation == nil {
		return "chat"
	}
	switch conversation.TriggerType {
	case "cron", "webhook", "sub_agent", "conversation":
		return "background"
	default:
		return "chat"
	}
}

// dispatchDeviceTool routes one client-side tool call to the user's app over
// the device channel and blocks until the device answers, the dispatch times
// out, or the request is cancelled. The server NEVER executes the tool — it
// sends the frame, waits, and persists the answer.
//
// Returns the tool result and true when the device answered. Every non-ok path
// (no reachable socket, timeout, cancellation) persists an explanatory tool
// row so the model sees an answer for this call and the loop can continue
// instead of parking forever.
//
// All writes go through StatusClient.Send (bounded queue) and the existing
// setSSEWriteDeadline machinery, so a stalled status client can never freeze
// this loop: Send returns false and the client is dropped, which is exactly
// the incident that wedged workflows on 2026-11-16 (a blocking Flush inside
// the loop froze the conversation for minutes).
func (ar *ActiveRequest) dispatchDeviceTool(ctx context.Context, conversation *utils.Conversation, tc utils.ToolCall, payload ChatPayload, timeout time.Duration) (string, bool) {
	claim := DeviceRegistry.ClaimForUser(ar.UserID)
	if claim == nil || claim.ClientID == "" {
		// Caller checked; a claim can lapse between the check and here (lazy
		// expiry). Fail fast, do not dispatch into nothing.
		synthesizeClientToolResult(ctx, ar, conversation, tc, deviceToolNoChannelError(tc.Function.Name))
		return "", false
	}

	requestID := utils.GenerateRandomString(16)
	results, cleanup := DeviceRegistry.RegisterPending(requestID, ar.UserID, ar.ConversationID, tc.ID, tc.Function.Name, timeout)
	defer cleanup() // the pending entry must not outlive this wait
	// Announce the wait BEFORE the tool_use broadcast: a viewer of this
	// conversation that echoes the call back as a tool result (a web tab's
	// validation refusal is the common case) is refused at the API boundary,
	// so the loop is never cancelled out from under the device. Cleared on the
	// way out, so a later genuine result for a reused call id is accepted.
	ar.markDeviceDispatched(tc.ID)
	defer ar.clearDeviceDispatched(tc.ID)

	// Ask the app for progress while we wait (P4). Without this a long device
	// call is silent on every surface: the sidebar shows a plain tool_use, the
	// banner shows "running", and a viewer reconnecting mid-call sees nothing.
	// That silence is what read as "device dead" on 2026-12-07.
	stopHeartbeats := ar.startDeviceHeartbeats(ctx, requestID, claim.ClientID, deviceHeartbeatInterval)
	defer stopHeartbeats()

	enrichToolCallMetadata(&tc)
	msSnap := conversation.ModelSelected
	// tool_use for any viewer / reconnect (is_server: false — the device runs
	// it), and the compact status event so the sidebar shows the activity.
	//
	// device_dispatched tells a viewer this call belongs to the device channel
	// and not to it: ChatService must not queue it as its own pendingClient-
	// Tool. That is exactly what produced the validation-refusal echo that
	// cancelled the loop waiting for the device's real answer. Old clients
	// ignore the key.
	ar.Broadcast(SSEEvent{
		Type:             "tool_use",
		ToolCall:         &tc,
		IsServer:         false,
		DeviceDispatched: true,
		ConversationID:   ar.ConversationID,
		ModelSelected:    &msSnap,
	})
	ar.BroadcastStatus("tool_use", tc.Function.Name)

	args := tc.Function.Arguments
	if args == "" {
		args = "{}"
	}
	sent := StatusRegistry.BroadcastToClient(ar.UserID, claim.ClientID, StatusEvent{
		ConversationID: ar.ConversationID,
		State:          string(ar.State),
		Type:           DeviceToolRequestType,
		RequestID:      requestID,
		DeviceTool: &DeviceToolRequest{
			ConversationID: ar.ConversationID,
			ToolCallID:     tc.ID,
			Name:           tc.Function.Name,
			Arguments:      args,
			TimeoutSeconds: int(timeout / time.Second),
			Source:         deviceToolSource(conversation),
		},
	})
	if !sent {
		// The claim's socket is gone (stalled client dropped by Send, or the
		// app disconnected between the claim and this dispatch). No point
		// waiting: nobody can answer, and a 180s wait is pure dead time.
		synthesizeClientToolResult(ctx, ar, conversation, tc, deviceToolUnreachableSocketError(tc.Function.Name, claim.ClientID))
		return "", false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-results:
		text := combineDeviceToolResult(res.Result, res.Err)
		// An answered call proves the device isolate is not parked: drop the
		// unresponsive memo so the next call is dispatched normally (same
		// semantics as HandleChat clearing it on a chat tool result).
		clientToolTimeouts.clear(ar.ConversationID, ar.UserID)
		ar.persistDeviceToolResult(ctx, conversation, tc, text)
		return text, true

	case <-timer.C:
		// Same semantics as the stall watchdog: record the miss so the loop
		// does not burn the whole dispatch budget again on the next call, and
		// tell the model exactly why so it stops re-issuing device calls.
		//
		// A device that REPORTED progress is not an unresponsive device: it was
		// alive and working, the command just outgrew the dispatch budget.
		// Arming the memo on that evidence is what fast-failed every later
		// device call in the thread on 2026-12-07, while nb03 was busy running
		// the commands. Progress is evidence of life, so it suppresses the memo.
		if snippet, _, reported := DeviceRegistry.LastProgress(requestID); reported && snippet != "" {
			utils.Log("[LLMLoop] device channel: %s exceeded %v on %s with progress reported ('%s') — NOT arming the unresponsive memo",
				tc.Function.Name, timeout, ar.ConversationID, clampProgressText(snippet, 80))
			synthesizeDeviceWorkInProgress(ctx, ar, conversation, tc, timeout, snippet)
			return "", false
		}
		clientToolTimeouts.note(ar.ConversationID, ar.UserID)
		utils.Log("[LLMLoop] device channel: %s unanswered for %v on %s — synthesizing timeout result", tc.Function.Name, timeout, ar.ConversationID)
		synthesizeClientToolResult(ctx, ar, conversation, tc, deviceToolTimeoutError(tc.Function.Name, timeout))
		return "", false

	case <-ar.Ctx.Done():
		// Cancelled (user stop, superseded loop). Fill the call in so the
		// history has no dangling tool call, mirroring the loop's cancel path.
		synthesizeClientToolResult(ctx, ar, conversation, tc, "Cancelled by user")
		return "", false
	}
}

// persistDeviceToolResult stores the device's answer as a tool message and
// broadcasts tool_result, exactly as a chat device call does — so a viewer
// reconnecting later sees the same turn shape.
func (ar *ActiveRequest) persistDeviceToolResult(ctx context.Context, conversation *utils.Conversation, tc utils.ToolCall, text string) {
	toolMessage := utils.Message{
		Role:       "tool",
		Content:    utils.NewTextContent(text),
		ToolCallID: tc.ID,
		Name:       tc.Function.Name,
		Timestamp:  time.Now().Format(time.RFC3339),
	}
	userID := ar.UserID
	if userID == "" && conversation != nil {
		userID = conversation.UserID
	}
	if userID != "" {
		if err := storage.ExtractBlobsFromMessage(userID, &toolMessage); err != nil {
			utils.Error("[LLMLoop] Error extracting blobs from device tool result", err)
		}
	}
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     tc.ID,
		ToolName:       tc.Function.Name,
		ToolResult:     toolMessage.TextContent(),
		IsServer:       false,
		ConversationID: ar.ConversationID,
	})
	if conversation == nil {
		return
	}
	updatedConv, _, pushErr := db.PushMessage(ctx, *conversation, toolMessage)
	if pushErr != nil {
		utils.Error("[LLMLoop] Error saving device tool result to DB", pushErr)
	} else {
		*conversation = updatedConv
	}
}

// deviceToolTimeoutError is the device-channel timeout result. It mirrors the
// stall watchdog's wording (the model already knows how to react to it) and
// states the device-channel cost, not the chat-path one.
func deviceToolTimeoutError(toolName string, timeout time.Duration) string {
	return "Error: tool '" + toolName + "' was sent to the user's device over the device channel and the device did not answer within " + timeout.String() + ". The device is asleep, offline, its app is not connected, or the command itself is blocked. Do not retry it from here: use a server-side tool (e.g. system_tools__shell_exec, filesystem_server__fs_read) or hand the work to a conversation the user opens in the app."
}

// deviceToolWorkInProgressError is the device-channel timeout result when the
// app DID report progress. The device is alive and working; the command simply
// outgrew the dispatch budget.
//
// Wording matters: the plain timeout text reads "device asleep, offline, app
// not connected", which an agent acts on by abandoning the device for the rest
// of the memo window. That is the wrong conclusion for a busy machine, and it
// was the observed behaviour on 2026-12-07 (nb03 was mid-build on commands that
// had already been reported as running).
func deviceToolWorkInProgressError(toolName string, timeout time.Duration, snippet string) string {
	out := "Error: tool '" + toolName + "' is still RUNNING on the user's device: the device reported progress, so it is alive, but the command exceeded the device channel's " + timeout.String() + " answer budget."
	if snippet != "" {
		out += " Last report from the device: " + snippet
	}
	out += " The command was NOT abandoned by the device — it keeps running there. Do NOT re-run it (a re-run executes it a second time), and do NOT treat the device as offline. Tell the user the command is still running on their machine, and that its output will not arrive in this run. If you need the result here, ask the user to check the device, or run the command with a shorter scope (operation: start, then poll with status)."
	return out
}

// synthesizeDeviceWorkInProgress fills the call with the in-progress wording.
// Mirrors synthesizeClientToolResult; kept separate so the memo-suppressing
// timeout path stays readable in dispatchDeviceTool.
func synthesizeDeviceWorkInProgress(ctx context.Context, ar *ActiveRequest, conversation *utils.Conversation, tc utils.ToolCall, timeout time.Duration, snippet string) {
	synthesizeClientToolResult(ctx, ar, conversation, tc,
		deviceToolWorkInProgressError(tc.Function.Name, timeout, clampProgressText(snippet, deviceProgressMaxChars)))
}

// deviceToolAskModeError explains that an ask-mode tool cannot run unattended.
func deviceToolAskModeError(toolName string) string {
	return "Error: tool '" + toolName + "' requires user approval ('ask' mode) and this run has no interactive client to approve it. Use a server-side tool instead (e.g. system_tools__shell_exec, filesystem_server__fs_read), or hand this to a conversation the user opens in the app so they can approve it."
}

// deviceToolNoChannelError covers a claim that lapsed mid-dispatch.
func deviceToolNoChannelError(toolName string) string {
	return "Error: tool '" + toolName + "' was not dispatched: the device claim expired (the app stopped refreshing its device channel, so its device is unreachable). Use a server-side tool (e.g. system_tools__shell_exec, filesystem_server__fs_read) or hand the work to a conversation the user opens in the app."
}

// deviceToolUnreachableSocketError covers a claim whose connection cannot
// receive the frame (socket gone / stalled client dropped).
func deviceToolUnreachableSocketError(toolName, clientID string) string {
	return "Error: tool '" + toolName + "' was not dispatched: the app connection for client_id '" + clientID + "' is not writable (closed or stalled), so the device cannot receive the call. Use a server-side tool (e.g. system_tools__shell_exec, filesystem_server__fs_read) or hand the work to a conversation the user opens in the app."
}

// tailIsUserMessage reports whether the conversation ends with a user
// message, i.e. there is a queued prompt nothing has answered yet.
func tailIsUserMessage(messages []utils.Message) bool {
	if len(messages) == 0 {
		return false
	}
	return messages[len(messages)-1].Role == "user"
}

// isEmptyCompletion reports whether a streamed assistant message is
// completely empty: no text, no tool calls. Such completions are retried
// (bounded) by RunLLMLoop and then surfaced as an honest notice instead of
// silently going idle; see the empty-completion block in the loop. Kept as a
// predicate so both the loop and its tests share one definition.
func isEmptyCompletion(msg utils.Message) bool {
	return msg.TextContent() == "" && len(msg.ToolCalls) == 0
}

// hasToolResult reports whether a tool row with the given tool_call_id exists
// for the conversation (used to avoid double-synthesizing late-arriving results).
func hasToolResult(ctx context.Context, conversationID string, toolCallID string) bool {
	conv, err := db.GetConversationByIdInternal(ctx, conversationID)
	if err != nil {
		return false
	}
	for _, m := range conv.Messages {
		if m.Role == "tool" && m.ToolCallID == toolCallID {
			return true
		}
	}
	return false
}

// enrichToolCallMetadata populates the Loading and IconURL fields from the tool registry.
func enrichToolCallMetadata(tc *utils.ToolCall) {
	tool, ok := ai_tools.GetTool(tc.Function.Name)
	if ok {
		tc.Loading = tool.LoadingString
		tc.IconURL = tool.IconURL
	}
}

// schemaForClientTool returns the raw JSON Schema for a client-side tool, as
// advertised by the client in this request. Empty result skips validation —
// the client either declared no schema or didn't include the tool at all
// (which is itself an LLM hallucination but handled downstream).
func schemaForClientTool(name string, defs []utils.FunctionToolsRequest) json.RawMessage {
	for i := range defs {
		if defs[i].Name != name {
			continue
		}
		params := defs[i].Parameters
		if params == nil {
			params = defs[i].InputSchema
		}
		if params == nil {
			return nil
		}
		raw, err := json.Marshal(params)
		if err != nil {
			return nil
		}
		return raw
	}
	return nil
}

// categorizeToolCalls splits tool calls into server-side (server-side MCP or
// builtin registry) and client-side. MCP is checked first so that a namespaced
// MCP tool (e.g. "foo__search_web") is not mistakenly matched to a builtin
// with the same bare name. Registry entries with ClientSide: true (e.g.
// shell_client__exec) are routed to the client even though GetTool finds them.
func categorizeToolCalls(userID string, toolCalls []utils.ToolCall) (serverTools, clientTools []utils.ToolCall) {
	for _, tc := range toolCalls {
		if mcp.IsMCPTool(userID, tc.Function.Name) {
			serverTools = append(serverTools, tc)
			continue
		}
		if builtin, isBuiltin := ai_tools.GetTool(tc.Function.Name); isBuiltin {
			if builtin.ClientSide {
				clientTools = append(clientTools, tc)
			} else {
				serverTools = append(serverTools, tc)
			}
			continue
		}
		clientTools = append(clientTools, tc)
	}
	return
}

// executeServerTool runs a server-side tool.
// MCP tools are checked first (so namespaced MCP names don't collide with
// builtins); builtin tools come from ai_tools.Registry.
func executeServerTool(ctx context.Context, ar *ActiveRequest, toolCall utils.ToolCall, payload ChatPayload) (result utils.MessageContent) {
	defer func() {
		if r := recover(); r != nil {
			utils.Error(fmt.Sprintf("[LLMLoop] Tool %s panicked: %v", toolCall.Function.Name, r), nil)
			result = utils.NewTextContent(fmt.Sprintf("Error: tool %s encountered an internal error", toolCall.Function.Name))
		}
	}()

	// Check MCP first — namespaced names must match exactly before we
	// try stripping the namespace for a builtin lookup.
	if mcp.IsMCPTool(ar.UserID, toolCall.Function.Name) {
		if !ar.isToolEnabled(payload, toolCall.Function.Name) {
			return utils.NewTextContent("Error: tool '" + toolCall.Function.Name + "' is not enabled in this conversation (it was not in the advertised tool set). Ask the user to enable it in the tool picker if you need it.")
		}
		args := toolCall.Function.Arguments
		if args == "" {
			args = "{}"
		}
		if schema, ok := mcp.GetToolInputSchema(ar.UserID, toolCall.Function.Name); ok {
			if ok, errMsg := ai_tools.ValidateToolCallArgs(toolCall.Function.Name, schema, args); !ok {
				return utils.NewTextContent(errMsg)
			}
		}
		return mcp.CallTool(ctx, ar.UserID, toolCall.Function.Name, args, ar.ConversationID)
	}

	tool, ok := ai_tools.GetTool(toolCall.Function.Name)
	if !ok {
		return utils.NewTextContent("Tool not found: " + toolCall.Function.Name)
	}
	if !ar.isToolEnabled(payload, toolCall.Function.Name) {
		return utils.NewTextContent("Error: tool '" + toolCall.Function.Name + "' is not enabled in this conversation (it was not in the advertised tool set). Ask the user to enable it in the tool picker if you need it.")
	}

	args := toolCall.Function.Arguments
	if args == "" {
		args = "{}"
	}

	// Validate args against the declared schema BEFORE any server-side
	// injection (e.g. generate_image's _fs_read_enabled / model below) so
	// internal flags don't accidentally trip the unknown-param check.
	if schema := ai_tools.SchemaForBuiltinTool(toolCall.Function.Name); len(schema) > 0 {
		if ok, errMsg := ai_tools.ValidateToolCallArgs(toolCall.Function.Name, schema, args); !ok {
			return utils.NewTextContent(errMsg)
		}
	}

	// Fetch current conversation — all tools receive it. Tools may inspect
	// raw history (read_message etc.), so use the internal variant; if a
	// tool returns conversation slices back to the LLM it's already inside
	// the LLM context so eco checkpoints are fine.
	conv, convErr := db.GetConversationByIdInternal(ctx, ar.ConversationID)
	if convErr != nil {
		utils.Error("[LLMLoop] Error loading conversation for tool execution", convErr)
		return utils.NewTextContent("Error: could not load conversation data")
	}

	// Inject user's selected image model and the fs_read gate into args.
	// The gate flag tells the image tool's Exec it's allowed to honor a 'path'
	// argument — required because the schema-only gate in GetRequests can be
	// bypassed by a hallucinated parameter.
	if tool.ToolID == "generate_image" {
		var argsMap map[string]string
		if err := json.Unmarshal([]byte(args), &argsMap); err == nil {
			if argsMap == nil {
				argsMap = make(map[string]string)
			}
			// Edit vs generate: an attachment/path means there's an input image,
			// so swap in the image-edit model (mirrors SelectModel's text→vision
			// swap). Fall back to the generation model if no edit model is set.
			isEdit := argsMap["attachment"] != "" || argsMap["path"] != ""
			if isEdit && payload.ModelSelected.ImageEdit != nil && payload.ModelSelected.ImageEdit.Name != "" {
				argsMap["model"] = payload.ModelSelected.ImageEdit.Name
			} else if payload.ModelSelected.ImageGen != nil && payload.ModelSelected.ImageGen.Name != "" {
				argsMap["model"] = payload.ModelSelected.ImageGen.Name
			}
			if payload.ModelSelected.Text != nil {
				if _, ok := payload.ModelSelected.Text.Tools["filesystem_server"+mcp.NamespaceSeparator+"fs_read"]; ok {
					argsMap["_fs_read_enabled"] = "true"
				}
			}
			if newArgs, err := json.Marshal(argsMap); err == nil {
				args = string(newArgs)
			}
		}
	}

	return tool.Exec(ctx, args, *conv)
}

// setState updates the conversation state in both the ActiveRequest and the DB.
func (ar *ActiveRequest) setState(ctx context.Context, state utils.ConversationState) {
	ar.State = state
	if err := db.UpdateConversationState(ctx, ar.ConversationID, state); err != nil {
		utils.Error("[LLMLoop] Error updating conversation state", err)
	}
}

// flushPartialResponse saves whatever text was produced so far to the DB on cancellation.
func (ar *ActiveRequest) flushPartialResponse(ctx context.Context, conversation utils.Conversation) {
	text := strings.TrimSpace(ar.TextBuffer.String())
	if text == "" {
		ar.setState(ctx, utils.StateIdle)
		ar.BroadcastStatus("", "")
		return
	}

	partialMessage := utils.Message{
		Role:      "assistant",
		Content:   utils.NewTextContent(text),
		Timestamp: time.Now().Format(time.RFC3339),
		Model:     ar.Model,
	}
	db.PushMessage(ctx, conversation, partialMessage)
	ar.setState(ctx, utils.StateIdle)
	ar.BroadcastStatus("", "")
}

// cleanup removes the ActiveRequest from the registry and closes all clients.
func (ar *ActiveRequest) cleanup(ctx context.Context) {
	// Identity-safe unregister. A loop that was superseded (its context
	// cancelled by a takeover) must NOT drop the ActiveRequest that replaced
	// it: a blind Remove left the surviving loop invisible to
	// cancel/reconnect, so the next POST saw an empty registry and launched a
	// second loop on the same conversation. Two live loops broadcasting to
	// the same client is the "answered me multiple times at once" symptom
	// (see Register/RemoveIfCurrent in active_requests.go).
	RequestRegistry.RemoveIfCurrent(ar.ConversationID, ar)
	ar.CloseAllClients()
}

// injectLongTaskReminder checks the latest long_task state and, when there are
// unfinished tasks and the reminder cap hasn't been hit, appends a synthetic
// assistant + tool message pair to the conversation so the LLM sees the open
// list on the next iteration. Returns true when a reminder was injected.
//
// The synthetic pair is necessary because OpenAI rejects a 'tool' role
// message that doesn't immediately follow an 'assistant' message with a
// matching tool_calls[].id — so we manufacture both halves.
func injectLongTaskReminder(ctx context.Context, ar *ActiveRequest, conv *utils.Conversation) bool {
	state := ai_tools.ReadLongTaskState(conv.Messages)
	if !state.HasOutstanding() {
		return false
	}
	// A paused list intentionally suppresses the nudge loop — the AI chose
	// to defer the work and any reminder mechanism (cron, user follow-up)
	// is handled outside this loop.
	if state.Paused {
		utils.Log("[LLMLoop] long_task is paused (reason=%q), skipping reminder with %d open task(s)", state.PauseReason, openCount(state))
		return false
	}
	if state.RemindersUsed >= ai_tools.LongTaskMaxReminders {
		// Reminder cap reached with outstanding tasks. Do NOT go silently
		// idle: the LLM would keep answering with empty text (no tool calls,
		// no reminder, no work) and the conversation looks dead to the user.
		// Instead, auto-pause the list and surface an explanatory message so
		// the user sees why work stopped and the LLM can resume/clear the
		// list on the next turn.
		return pauseBlockedLongTask(ctx, ar, conv, state)
	}

	state.RemindersUsed++
	open := openTitles(state)
	state.Nudge = fmt.Sprintf(
		"You still have %d outstanding task(s): %s. Continue working on them. If they can no longer be completed, call long_task with operation='clear'. If you are unable to complete them right now, call long_task with operation='pause' to pause them and set a reminder for later. You can also use \"wait\" tool if the blocker is time eg. waiting for process to complete, or a particular time.",
		len(open),
		strings.Join(open, "; "),
	)
	resultBody := ai_tools.FormatStateJSON(state)

	syntheticID := fmt.Sprintf("longtask_reminder_%d", time.Now().UnixNano())
	tc := utils.ToolCall{
		ID:   syntheticID,
		Type: "function",
		Function: utils.FunctionCall{
			Name:      "long_task",
			Arguments: `{"operation":"_reminder"}`,
		},
	}
	enrichToolCallMetadata(&tc)

	assistantMsg := utils.Message{
		Role:      "assistant",
		ToolCalls: []utils.ToolCall{tc},
		Timestamp: time.Now().Format(time.RFC3339),
	}
	toolMsg := utils.Message{
		Role:       "tool",
		Content:    utils.NewTextContent(resultBody),
		ToolCallID: syntheticID,
		Name:       "long_task",
		Timestamp:  time.Now().Format(time.RFC3339),
	}

	updated, _, err := db.PushMessage(ctx, *conv, assistantMsg)
	if err != nil {
		utils.Error("[LLMLoop] long_task reminder: failed to push assistant msg", err)
		return false
	}
	updated, _, err = db.PushMessage(ctx, updated, toolMsg)
	if err != nil {
		utils.Error("[LLMLoop] long_task reminder: failed to push tool msg", err)
		return false
	}
	*conv = updated

	ar.Broadcast(SSEEvent{
		Type:           "tool_use",
		ToolCall:       &tc,
		IsServer:       true,
		ConversationID: ar.ConversationID,
	})
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     syntheticID,
		ToolName:       "long_task",
		ToolResult:     resultBody,
		IsServer:       true,
		ConversationID: ar.ConversationID,
	})

	utils.Log("[LLMLoop] long_task reminder injected (%d/%d), %d open task(s)", state.RemindersUsed, ai_tools.LongTaskMaxReminders, len(open))
	return true
}

// pauseBlockedLongTask resolves a long_task list whose reminder budget has
// been exhausted while tasks are still open. Left as-is, every subsequent
// turn ends with an empty completion ("Text length: 0, Tool calls: 0") and
// the conversation silently goes idle — the user sees no work and no error.
//
// This auto-pauses the list with a reason and pushes a plain assistant
// message explaining what happened, so:
//   - the user sees a real (non-empty) final message instead of a dead turn
//   - the persisted state flips to Paused, which stops the nudge loop
//   - on the next user turn the LLM sees the paused list in context and can
//     call long_task resume/clear (or the user can tell it to)
//
// Returns false: the caller should proceed to idle (the explanatory message
// is already in the conversation).
func pauseBlockedLongTask(ctx context.Context, ar *ActiveRequest, conv *utils.Conversation, state ai_tools.LongTaskState) bool {
	open := openTitles(state)

	state.Paused = true
	state.PauseReason = "reminder cap reached; tasks left open across " + strconv.Itoa(state.RemindersUsed) + " reminders"
	state.Nudge = ""
	resultBody := ai_tools.FormatStateJSON(state)

	assistantMsg := utils.Message{
		Role: "assistant",
		Content: utils.NewTextContent(fmt.Sprintf(
			"The following open task(s) could not be completed after %d reminders: %s. The task list has been automatically paused. Say \"continue\" to resume, or give new instructions.",
			state.RemindersUsed,
			strings.Join(open, "; "),
		)),
		Timestamp: time.Now().Format(time.RFC3339),
	}
	// Persist the paused state as a synthetic long_task tool result so the
	// LLM sees it on the next turn, plus the explanatory assistant message.
	syntheticID := fmt.Sprintf("longtask_paused_%d", time.Now().UnixNano())
	toolMsg := utils.Message{
		Role:       "tool",
		Content:    utils.NewTextContent(resultBody),
		ToolCallID: syntheticID,
		Name:       "long_task",
		Timestamp:  time.Now().Format(time.RFC3339),
	}

	updated, _, err := db.PushMessage(ctx, *conv, assistantMsg)
	if err == nil {
		updated, _, err = db.PushMessage(ctx, updated, toolMsg)
	}
	if err != nil {
		utils.Error("[LLMLoop] long_task auto-pause: failed to persist state", err)
		return false
	}
	*conv = updated

	ar.Broadcast(SSEEvent{
		Type:           "text",
		Content:        assistantMsg.TextContent(),
		ConversationID: ar.ConversationID,
	})
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     syntheticID,
		ToolName:       "long_task",
		ToolResult:     resultBody,
		IsServer:       true,
		ConversationID: ar.ConversationID,
	})

	utils.Log("[LLMLoop] long_task auto-paused after reminder cap (%d/%d), %d open task(s): %s", state.RemindersUsed, ai_tools.LongTaskMaxReminders, len(open), strings.Join(open, "; "))
	return false
}

func openTitles(s ai_tools.LongTaskState) []string {
	out := make([]string, 0, len(s.Tasks))
	for _, t := range s.Tasks {
		if !t.Done {
			out = append(out, t.ID+": "+t.Title)
		}
	}
	return out
}

func openCount(s ai_tools.LongTaskState) int {
	n := 0
	for _, t := range s.Tasks {
		if !t.Done {
			n++
		}
	}
	return n
}

// pauseForWait sleeps the LLM loop in place until the requested duration has
// elapsed, then appends a synthetic assistant + tool message pair carrying a
// "Timer is done" result so the LLM sees a fresh signal on the next iteration.
//
// Returns true on normal completion, false if the request was cancelled
// mid-wait (in which case the caller should bail out of the loop).
//
// Running in-place keeps the same ActiveRequest, goroutine and SSE clients
// attached across the wait — anything broadcast here streams live to the
// open chat. The synthetic pair mirrors the long_task reminder shape because
// OpenAI rejects a 'tool' role message that doesn't immediately follow an
// 'assistant' message with a matching tool_call.id, so we manufacture both
// halves.
func pauseForWait(ctx context.Context, ar *ActiveRequest, conv *utils.Conversation, seconds int) bool {
	select {
	case <-time.After(time.Duration(seconds) * time.Second):
	case <-ar.Ctx.Done():
		return false
	}

	resumeID := fmt.Sprintf("wait_resume_%d", time.Now().UnixNano())
	resumeTC := utils.ToolCall{
		ID:   resumeID,
		Type: "function",
		Function: utils.FunctionCall{
			Name:      ai_tools.WaitToolID,
			Arguments: fmt.Sprintf(`{"seconds":%d,"_resume":true}`, seconds),
		},
	}
	enrichToolCallMetadata(&resumeTC)

	resumeBody, _ := json.Marshal(map[string]interface{}{
		"completed":       true,
		"elapsed_seconds": seconds,
		"status":          "Timer is done. Continue with your task.",
	})

	assistantMsg := utils.Message{
		Role:      "assistant",
		ToolCalls: []utils.ToolCall{resumeTC},
		Timestamp: time.Now().Format(time.RFC3339),
	}
	toolMsg := utils.Message{
		Role:       "tool",
		Content:    utils.NewTextContent(string(resumeBody)),
		ToolCallID: resumeID,
		Name:       ai_tools.WaitToolID,
		Timestamp:  time.Now().Format(time.RFC3339),
	}

	updated, _, err := db.PushMessage(ctx, *conv, assistantMsg)
	if err != nil {
		utils.Error("[Wait] failed to push synthetic assistant message", err)
		return false
	}
	updated, _, err = db.PushMessage(ctx, updated, toolMsg)
	if err != nil {
		utils.Error("[Wait] failed to push synthetic tool result", err)
		return false
	}
	*conv = updated

	ar.Broadcast(SSEEvent{
		Type:           "tool_use",
		ToolCall:       &resumeTC,
		IsServer:       true,
		ConversationID: ar.ConversationID,
	})
	ar.Broadcast(SSEEvent{
		Type:           "tool_result",
		ToolCallID:     resumeID,
		ToolName:       ai_tools.WaitToolID,
		ToolResult:     string(resumeBody),
		IsServer:       true,
		ConversationID: ar.ConversationID,
	})

	return true
}

// defaultMaxLoopIterations is the per-request LLM iteration budget for
// RunLLMLoop. It is read once per loop start (so the env var can be tuned
// without a rebuild) and can be overridden with MAX_LOOP_ITERATIONS — the
// runaway-loop guard's safety valve must stay human-controllable.
const defaultMaxLoopIterations = 150

func maxLoopIterationsFromEnv() int {
	v := os.Getenv("MAX_LOOP_ITERATIONS")
	if v == "" {
		return defaultMaxLoopIterations
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		utils.Log("[LLMLoop] ignoring invalid MAX_LOOP_ITERATIONS=%q, using default %d", v, defaultMaxLoopIterations)
		return defaultMaxLoopIterations
	}
	return n
}

// defaultProgressStallLimit is how many consecutive LLM iterations may
// persist zero messages before RunLLMLoop halts itself (see the zero-progress
// stall guard in RunLLMLoop). Three is chosen to absorb transient single
// no-op iterations (e.g. one duplicated tool call dropped) without letting a
// real spin run on. Overridable with LOOP_PROGRESS_STALL_LIMIT.
const defaultProgressStallLimit = 3

func progressStallLimitFromEnv() int {
	v := os.Getenv("LOOP_PROGRESS_STALL_LIMIT")
	if v == "" {
		return defaultProgressStallLimit
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		utils.Log("[LLMLoop] ignoring invalid LOOP_PROGRESS_STALL_LIMIT=%q, using default %d", v, defaultProgressStallLimit)
		return defaultProgressStallLimit
	}
	return n
}

// ultracaveMaxFoldsPerTurn bounds the durable folds one turn may request
// from the context-length recovery path. A fold that removes rows makes the
// next request smaller, so 2 is ample headroom; the cap is there for the
// pathological shape where the view keeps measuring over the window for
// another reason (a huge tool schema, a giant single message), where an
// uncapped loop would fold, retry, fail, fold again, forever.
const ultracaveMaxFoldsPerTurn = 2

// foldSummaryTarget carries the chat model + chat payload the fold's LLM-first
// summarisation attempt needs. It is optional on the fold entry points: omit it
// and the summariser is skipped, so the fold is the machine-only render.
type foldSummaryTarget struct {
	model   utils.Model
	payload ChatPayload
}

// ultracaveDurableFoldForLoop is the context-length recovery fold: it marks
// the foldable rows compacted in the DB and returns the RELOADED LLM-facing
// view, so the shrink is what the next request actually carries instead of a
// local slice the next DB reload throws away.
//
// The summary is LLM-first (see durableFold): the conversation's CHAT model
// writes the checkpoint of the rows it is about to lose, on a replay of its own
// cached prefix; any failure falls back to the deterministic machine-only
// render. This is the context-EXCEEDED path, so the summary request itself may
// be over the window — summaryOutputTokens sizes its max_tokens from the
// window and attemptFoldSummary refuses the call when the budget collapses, in
// which case the fold is machine-only, which costs no prefill at all.
//
// Returns (view, rowsFolded, err). rowsFolded == 0 with a nil view means
// "nothing can be folded safely" — the caller then falls back to the
// in-memory trim. A fold that reports 0 rows leaves the checkpoint pair
// byte-identical, so a no-progress turn never rewrites the prompt head.
func ultracaveDurableFoldForLoop(ctx context.Context, conversationID string, messages []utils.Message, foldsSoFar int, target ...foldSummaryTarget) ([]utils.Message, int, error) {
	if foldsSoFar >= ultracaveMaxFoldsPerTurn {
		return nil, 0, nil
	}
	// Budget the fold against the live tail + the roll-up it carries, and
	// fold with the SAME arithmetic as the eco trigger. The prior roll-up
	// comes from the slice we are about to fold (see PriorSummaryFromView:
	// db.GetCheckpoint wedges the single-connection pool).
	prior := PriorSummaryFromView(messages)
	chatModel := utils.Model{}
	payload := ChatPayload{ConversationID: conversationID}
	if len(target) > 0 {
		chatModel = target[0].model
		payload = target[0].payload
		payload.ConversationID = conversationID
	}
	folded, err := CompactConversationMachineOnly(ctx, conversationID, messages, prior, 24, foldSummaryTarget{model: chatModel, payload: payload})
	if err != nil {
		return nil, 0, err
	}
	if folded == 0 {
		return nil, 0, nil
	}
	reloaded, err := db.GetConversationByIdInternal(ctx, conversationID)
	if err != nil {
		// The rows ARE folded, so the shrink is durable; only the local view
		// could not be re-read. Report 0 rows so the caller bounds THIS
		// request in memory rather than resending the pre-fold slice.
		utils.Error("[LLMLoop] reload after durable fold failed", err)
		return nil, 0, err
	}
	return reloaded.Messages, folded, nil
}
