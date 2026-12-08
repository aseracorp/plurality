package ai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/azukaar/plurality/src/utils"
)

// SSEEvent is the unified event type streamed to clients over SSE.
type SSEEvent struct {
	Type       string          `json:"type"`                   // "text", "tool_use", "tool_result", "state_change", "done", "error"
	Content    string          `json:"content,omitempty"`      // text chunk for "text" events
	ToolCall   *utils.ToolCall `json:"tool_call,omitempty"`    // for "tool_use" events
	ToolCallID string          `json:"tool_call_id,omitempty"` // for "tool_result" events
	ToolName   string          `json:"tool_name,omitempty"`    // for "tool_result" events
	ToolResult string          `json:"tool_result,omitempty"`  // for "tool_result" events
	IsServer   bool            `json:"is_server"`              // true = server-side tool, false = client must execute
	// DeviceDispatched marks a "tool_use" the loop routed to the user's app
	// over the device channel (docs/device-channel.md). omitempty, so every
	// existing frame is byte-identical. A viewer that receives it must NOT
	// queue the call as its own pending client tool: the channel owns the
	// execution, and echoing a result back cancels the loop awaiting the real
	// answer.
	DeviceDispatched bool         `json:"device_dispatched,omitempty"`
	ConversationID   string       `json:"conversation_id"`
	State            string       `json:"state,omitempty"` // for "state_change" events
	Model            *utils.Model `json:"model,omitempty"`
	TotalTokens      int          `json:"total_tokens,omitempty"`
	PromptTokens     int          `json:"prompt_tokens,omitempty"`
	CompletionTokens int          `json:"completion_tokens,omitempty"`
	ResponseCost     float64      `json:"response_cost,omitempty"`
	CompressionRatio float64      `json:"compression_ratio,omitempty"`
	Title            string       `json:"title,omitempty"`

	// ModelSelected is the conversation's current per-conversation settings
	// snapshot — tools, eco mode, attached folder, and client lock. Populated
	// on "tool_use" events (so other connected clients see the lock holder
	// before they'd race to execute the tool) and on "done" events (so
	// folder / eco / tool / model swaps round-trip to every viewer).
	ModelSelected *utils.ModelSelected `json:"model_selected,omitempty"`
}

// safeFlush calls Flush on an http.Flusher and converts any panic into an
// error. A Flush on a ResponseWriter whose HTTP handler has already returned
// (net/http finalizes the connection and can race the writer goroutine) or on
// a response that was closed / hijacked underneath us can panic instead of
// returning an error. If that panic propagates out of the SSE writer
// goroutine the client is left registered forever — a zombie stream that
// leaks memory and makes the conversation look stuck. Converting the panic
// into an error lets the caller drop the client cleanly (close Done), exactly
// as it would for a failed write.
func safeFlush(flusher http.Flusher) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("flush panicked: %v", r)
		}
	}()
	flusher.Flush()
	return nil
}

// safeWrite writes bytes to an http.ResponseWriter and converts a panic into
// an error. safeFlush covers Flush(); the write itself needs the same
// protection. When net/http finalizes a ResponseWriter underneath a
// late/asynchronous writer goroutine — the handler returned, the transport
// died, the connection was hijacked, the client went away mid-flush — the
// next write panics on the nilled internal buffer ("invalid memory address or
// nil pointer dereference") rather than returning an error. fmt.Fprintf has
// no recover of its own, so without this the panic is only caught by the SSE
// writer goroutine's blanket recover, which logs a scary line and drops the
// event. Covering the write turns the same event into a plain write error the
// caller already handles: exit the writer, close Done, deregister.
func safeWrite(w io.Writer, p []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("write panicked: %v", r)
		}
	}()
	_, err = w.Write(p)
	return err
}

// WriteSSEEvent serializes an SSEEvent and writes it to an HTTP response writer.
func WriteSSEEvent(w http.ResponseWriter, event SSEEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if err := safeWrite(w, []byte("data: "+string(data)+"\n\n")); err != nil {
		return err
	}
	if flusher, ok := w.(http.Flusher); ok {
		if err := safeFlush(flusher); err != nil {
			return err
		}
	}
	return nil
}

// StatusEvent is a lightweight event for the global status stream.
// No content, no tool results — just enough for UI indicators, plus the
// device-channel frame (Type == "device_tool_request") addressed to one app.
//
// Byte-compatibility contract: every device field is omitempty, so a legacy
// status event (Type == "") serializes byte-identically to what the app has
// always read. Pinned by TestLegacyStatusEventJSONIsUnchanged: the sidebar
// parses these on every conversation of every user, and an added
// "type": "" key would churn every frame for no reason.
type StatusEvent struct {
	ConversationID string `json:"conversation_id"`
	State          string `json:"state"`               // "processing", "idle", "waiting_for_tool"
	Activity       string `json:"activity,omitempty"`  // "typing", "tool_use"
	ToolName       string `json:"tool_name,omitempty"` // only when activity is "tool_use"
	Title          string `json:"title,omitempty"`     // set when title is generated server-side
	Icon           string `json:"icon,omitempty"`      // set when icon is generated server-side

	// Type is "" for the legacy status frame above, or "device_tool_request"
	// for a device tool call addressed to the client whose client_id this
	// frame was targeted at (see statusRegistry.BroadcastToClient).
	Type string `json:"type,omitempty"`
	// RequestID identifies this dispatch; the app posts the result to
	// POST /chat/device-tool-result/<request_id> and echoes tool_call_id /
	// name back so the server can verify it is answering the right call.
	RequestID string `json:"request_id,omitempty"`
	// DeviceTool is the call payload. Only present with
	// Type == "device_tool_request".
	DeviceTool *DeviceToolRequest `json:"device_tool,omitempty"`
	// DeviceProgress is the app's progress on a call it is executing. Only
	// present with Type == "device_tool_progress" (server → viewers), sent so a
	// long-running device call is visible instead of silent. Advisory: it never
	// resolves, cancels, or extends a call. Old clients ignore the key.
	DeviceProgress *DeviceProgressInfo `json:"device_progress,omitempty"`

	// ModelSelected is the conversation's current per-conversation settings
	// snapshot, broadcast on the global status stream so any client with the
	// sidebar open (not necessarily watching this conversation's SSE) stays
	// in sync — including the client lock holder so the "locked on X" banner
	// updates everywhere without a full reload.
	ModelSelected *utils.ModelSelected `json:"model_selected,omitempty"`
}

// DeviceToolRequest is the device-channel payload of a StatusEvent: one
// client-side tool call the app is asked to execute unattended, plus what it
// needs to answer back and to time itself out.
type DeviceToolRequest struct {
	ConversationID string `json:"conversation_id"`
	ToolCallID     string `json:"tool_call_id"`
	Name           string `json:"name"`
	// Arguments is the RAW JSON argument string from the model. The app
	// validates it against the schema it advertised in its claim before
	// executing, so a malformed call never reaches the shell.
	Arguments string `json:"arguments"`
	// TimeoutSeconds is how long the server will wait for the result. The app
	// must finish (and post) inside it; past it the server synthesizes an
	// error result and arms the device-unresponsive memo.
	TimeoutSeconds int `json:"timeout_seconds"`
	// Source is "background" (cron / webhook / sub-agent run) or "chat".
	Source string `json:"source"`
}

// WriteStatusEvent serializes a StatusEvent and writes it as SSE.
func WriteStatusEvent(w http.ResponseWriter, event StatusEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if err := safeWrite(w, []byte("data: "+string(data)+"\n\n")); err != nil {
		return err
	}
	if flusher, ok := w.(http.Flusher); ok {
		if err := safeFlush(flusher); err != nil {
			return err
		}
	}
	return nil
}

// SetSSEHeaders configures the response writer for SSE streaming.
func SetSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Transfer-Encoding", "chunked")
}
