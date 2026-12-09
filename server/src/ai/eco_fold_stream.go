package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/azukaar/plurality/src/utils"
)

// eco_fold_stream.go — the fold's summary request is streamed, like every other
// LLM call Plurality makes.
//
// WHY. A Stream:false completion moves ZERO bytes until the last token exists,
// so every timeout in the chain that means "did I read anything recently?" is
// secretly asking "is the whole answer finished?" — the wrong question, and one
// that a healthy engine answers "no" to while it is still working. The deployed
// build paid for the same 231234-token prompt TWICE because of it (conv
// 968e6f85aa33fe06c2beee68, 2026-12-08):
//
//	Plurality  600s ceiling  -> gave up                     11:07:19
//	headroom  ~900s read    -> ReadTimeout at server.py:2654  11:12:22
//	                         -> _retry_request, status 502, duration_ms=902945
//	engine     never failed  -> ptok 231234, reused 231229 / read 5,
//	                           out 9298, dur 356.5s   ...then served the RETRY:
//	                         -> reused 231234 / read 0,  out 9000, dur 376.8s
//
// `reused 231229` is the proof the engine was healthy: the KV prefix cache hit
// essentially fully, so the replay design worked. The time went to queue (ftok
// 117s, one KV slot shared with live chat) plus 9298 output tokens at ~34 tok/s.
// Nothing was broken; the caller just could not see it working.
//
// Streaming fixes the class, not the number. Bytes flowing (a) removes the
// false read timeout at every hop and the duplicate bill that follows it,
// (b) makes time-to-first-token observable, so a 419s QUEUE stops being
// indistinguishable from a dead connection, and (c) lets the bound be placed on
// PROGRESS — idle time between chunks — instead of on the round-trip.
//
// The old one-shot path is kept as an escape hatch rather than deleted: a
// backend that mishandles `stream` would otherwise take the fold down with it,
// and one config flag is a cheaper recovery than a revert.

// summaryStreamClient is the streaming summariser's client.
//
// Client.Timeout MUST be 0 here. That field bounds the whole round-trip
// INCLUDING body reading, so on a streaming call it would cut healthy
// generations short exactly like the transport bound did before — the failure
// mode the last fix removed, moved from ResponseHeaderTimeout to Client.Timeout.
// The shared streaming client already documents the same rule ("no overall
// deadline: SSE streams can run for minutes"). What bounds a streamed summary
// instead: the per-chunk idle bound (summaryStreamIdleTimeout) and the fold's
// own ceiling on the context (summariserCallContext).
//
// ResponseHeaderTimeout keeps a REAL header budget: under streaming the headers
// arrive before generation, so it is time-to-first-byte and belongs at the
// proxy's accept time, not at the answer's. The clone is deliberate —
// summaryTransport()'s header budget is sized for the one-shot path and shared
// with a test that pins it.
var summaryStreamClient = &http.Client{
	Timeout:   0,
	Transport: summaryStreamTransport(),
}

// summaryStreamTransport is the streaming summariser's transport: the same
// clone-the-shared-one approach as summaryTransport (so keep-alive connections
// to the proxy are reused), with the header budget set for a stream. Guarded
// like summaryTransport — this runs in a package-level initialiser and a panic
// here would take the server down.
func summaryStreamTransport() *http.Transport {
	tr, ok := summaryTransport().(*http.Transport)
	if !ok {
		return &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: summaryStreamHeaderBudget,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   8,
		}
	}
	tr.ResponseHeaderTimeout = summaryStreamHeaderBudget
	return tr
}

// summaryStreamHeaderBudget bounds ONLY the wait for response headers on a
// streamed summary — i.e. the proxy accepting the request. 90s is the same
// bound the shared streaming client uses for live chat, which is the right
// comparison: a proxy that has not answered in 90s is not answering.
const summaryStreamHeaderBudget = 90 * time.Second

// summaryStreamed reports whether the fold's summary call should stream.
//
// DEFAULT ON. Streaming is what every other LLM call in Plurality already does
// (the chat path sets Stream:true on StandardChatRequest); the fold's summary
// was the one that was not, and that is what billed the same prompt twice.
//
// The kill switch is the operator-facing idiom this repo already uses for
// runtime behaviour (see MAX_LOOP_ITERATIONS in tool_loop.go), NOT a model
// param: ModelEntry carries no Params, and the failure mode being switched is
// the wire protocol rather than a model's temperament. Anything other than an
// explicit off value streams.
func summaryStreamed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ECO_FOLD_SUMMARY_STREAM"))) {
	case "off", "false", "0", "no", "none":
		return false
	}
	return true
}

// summaryStreamIdleTimeout is how long a streamed summary may stay silent
// between bytes before it is considered dead.
//
// DERIVED, not invented. It is exactly twice the chat path's rule for the same
// model (StreamProcessor.streamIdleTimeout: 6 min for the slow-prefill /
// serialised families, 2 min otherwise). Twice, because a fold's summary rides
// the queue BEHIND live chat on a single KV slot — measured ftok=117s of queue
// before a byte moved — so the fold's patience is the chat path's plus the
// queue it waits in. A model already known to prefill slowly therefore gets a
// patience that acknowledges queue+prefill, and a cloud model that goes silent
// for 4 minutes is broken, not thinking.
func summaryStreamIdleTimeout(model string) time.Duration {
	chat := 2 * time.Minute
	// isSlowPrefillModel, not modelRequiresSerialization: the latter's
	// authoritative input is the `serialize` param on a utils.Model, and the
	// summariser has only a model NAME (the fold builds StandardChatRequest, not
	// a utils.Model). Matching on the name is the same rule the chat path falls
	// back to; it just cannot see a per-deployment override.
	if isSlowPrefillModel(strings.ToLower(model)) {
		chat = 6 * time.Minute
	}
	return 2 * chat
}

// postSummaryRequest sends a fold summarisation request and returns the answer.
//
// It is the single post point for EVERY fold summary shape (stage-1 prefix
// replay, stage-1 megacave body, stage-2, stage-3 archive edit) because all of
// them come through GenerateCheckpointSummaryFromRequest. Streaming is decided
// here, once, so no builder can forget it and the two paths cannot drift.
func postSummaryRequest(ctx context.Context, req StandardChatRequest) (string, error) {
	// THE FOLD QUEUES BEHIND THE USER, LIKE EVERY OTHER LLM CALL.
	//
	// The chat path serialises on the capacity-1 GPU slot
	// (utils.DoLLMHTTPWithRetryHeld, held across the whole stream for a
	// slow-prefill model). The fold's summariser went straight to
	// summaryStreamClient.Do (see the note at the top of eco_summarize.go:
	// deliberately no retry storm) and so skipped the slot along with the
	// serialisation. On a single-KV-slot backend that is not a smaller cost, it
	// is the same cost paid by whoever is not holding the slot — measured live
	// the morning of 2026-12-09, one GPU, one owner, one two-message
	// conversation: ttfb 153278ms, then 146951ms, then a completion that
	// returned 0 bytes at 300s, while a fold replayed 183K tokens
	// (msgs=260, tok_out=7416, total_ms=320353) against the same engine.
	//
	// Acquiring here, at the ONE post point every fold shape comes through, is
	// what makes "no builder can forget it" true of the slot as well as of
	// streaming. Cloud models are excluded on purpose: CloudLLMSem exists
	// precisely so a slow local prefill never sits in front of a hosted call
	// (see utils.CloudLLMSem), and a fold summarised by a cloud model contends
	// with nothing on this box.
	if isSlowPrefillModel(strings.ToLower(req.Model)) {
		if err := utils.AcquireLLMSlot(ctx); err != nil {
			return "", fmt.Errorf("the fold summariser never got the model slot: %w", err)
		}
		defer utils.ReleaseLLMSlot()
	}
	if summaryStreamed() {
		req.Stream = true
		// Ask for the usage chunk: it is where prompt/completion token counts
		// and the response cost live, and a streamed answer otherwise reports
		// none of them (the one-shot path read them from the body).
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
		return postSummaryRequestStreamed(ctx, req)
	}
	req.Stream = false
	return postSummaryRequestOneShot(ctx, req)
}

// postSummaryRequestStreamed reads the answer from an SSE stream.
func postSummaryRequestStreamed(ctx context.Context, req StandardChatRequest) (string, error) {
	body := marshalNoEscape(req)
	if len(body) == 0 {
		return "", fmt.Errorf("cannot marshal the summary request")
	}
	url := ChatCompletionURLForName(req.Model) + "/v1/chat/completions"
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	ApplyChatOptimizationHeaders(req.Model, httpReq)

	resp, err := summaryStreamClient.Do(httpReq.WithContext(ctx))
	if err != nil {
		utils.Error("[EcoSummary] streamed summary request failed", err)
		return "", fmt.Errorf("summary request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		utils.Error("[EcoSummary] streamed summary request rejected", nil, strconv.Itoa(resp.StatusCode), headOf(string(out), 400))
		return "", fmt.Errorf("summary request failed with status %d", resp.StatusCode)
	}

	// A backend that answers application/json to stream:true is saying "I do not
	// stream", and the correct answer is to accept that rather than fail the
	// fold: the request was still served. Reading such a body as SSE would find
	// no `data: ` line and report a truncated stream, so a perfectly good
	// summary would be thrown away — which is the failure this whole change is
	// trying to remove. The Content-Type is the backend's own statement about
	// the wire format, so it is what we test.
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		utils.Log("[EcoSummary] backend answered a stream request as %q — reading it as one-shot", ct)
		return readOneShotSummaryBody(resp)
	}

	idle := summaryStreamIdleTimeout(req.Model)
	var (
		sb   strings.Builder
		ptok int
		otok int
	)
	done, err := readStandardSSE(ctx, resp.Body, idle, func(chunk AIChunk) {
		if chunk.Usage.CompletionTokens > 0 {
			otok = chunk.Usage.CompletionTokens
		}
		if chunk.Usage.PromptTokens > 0 {
			ptok = chunk.Usage.PromptTokens
		}
		if len(chunk.Choices) == 0 {
			return
		}
		if c := chunk.Choices[0].Delta.Content; c != "" {
			sb.WriteString(c)
		} else if chunk.Choices[0].Text != "" {
			sb.WriteString(chunk.Choices[0].Text)
		}
	})
	if err != nil {
		utils.Error("[EcoSummary] streamed summary failed", err, "bytes", sb.Len(), "prompt_tokens", ptok)
		return "", fmt.Errorf("summary request failed: %w", err)
	}
	if !done {
		// The stream ended without [DONE]: the answer was cut short mid-sentence.
		// Storing it would silently replace the conversation's history with a
		// partial summary, which is the one failure a fold must not have.
		utils.Error("[EcoSummary] streamed summary truncated", nil, "bytes", sb.Len(), "completion_tokens", otok)
		return "", fmt.Errorf("%w: summary stream ended without [DONE] after %d bytes", ErrStreamTruncated, sb.Len())
	}

	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", fmt.Errorf("empty summary content")
	}
	utils.Log("[EcoSummary] streamed summary ok: prompt %d tokens, %d tokens out, %d chars", ptok, otok, len(text))
	return text, nil
}

// postSummaryRequestOneShot is the pre-streaming path, kept as the per-model
// escape hatch (summaryStreamed). Its constraints are the ones its transport and
// summary_transport_test.go describe: headers arrive only when the WHOLE answer
// exists, so the header budget must equal the round-trip budget.
func postSummaryRequestOneShot(ctx context.Context, req StandardChatRequest) (string, error) {
	body := marshalNoEscape(req)
	if len(body) == 0 {
		return "", fmt.Errorf("cannot marshal the summary request")
	}
	url := ChatCompletionURLForName(req.Model) + "/v1/chat/completions"
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	ApplyChatOptimizationHeaders(req.Model, httpReq)

	resp, err := summaryHTTPClient.Do(httpReq.WithContext(ctx))
	if err != nil {
		utils.Error("[EcoSummary] summary request failed", err)
		return "", fmt.Errorf("summary request failed: %w", err)
	}
	defer resp.Body.Close()
	return readOneShotSummaryBody(resp)
}

// readOneShotSummaryBody parses a non-streaming completion response. Shared with
// the streamed path for the case where the backend ignored stream:true.
func readOneShotSummaryBody(resp *http.Response) (string, error) {
	out, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<24))
	if readErr != nil {
		return "", fmt.Errorf("summary response unreadable: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		utils.Error("[EcoSummary] summary request rejected", nil, strconv.Itoa(resp.StatusCode), headOf(string(out), 400))
		return "", fmt.Errorf("summary request failed with status %d", resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return "", fmt.Errorf("failed to parse summary response: %w", err)
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("no choices in summary response")
	}
	text := strings.TrimSpace(result.Choices[0].Message.Content)
	if text == "" {
		return "", fmt.Errorf("empty summary content")
	}
	return text, nil
}
