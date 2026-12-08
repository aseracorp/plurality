package ai

import (
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
)

// deviceToolProgressRequest is the body of
// POST /chat/device-tool-progress/{request_id}.
type deviceToolProgressRequest struct {
	// Snippet is the output collected so far for the call the app is running.
	// Optional: an empty snippet still reports liveness and elapsed time.
	Snippet string `json:"snippet"`
}

// HandleDeviceToolProgress lets the app report progress on a device call it is
// executing, so a long-running command is visible to the sidebar, the activity
// banner, and any viewer who reconnects mid-call.
//
// Without this, a 55s device command produces no event at all between dispatch
// and result: the app looks idle while its machine is busy, and the agent
// reads silence as a dead device (the 2026-12-07 signature). Progress is
// advisory — it never resolves, cancels, or extends the call.
//
// Answers 404 when the request is unknown, expired, answered, or belongs to
// another user. The app ignores the response; progress is fire-and-forget.
func HandleDeviceToolProgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	userID, ok := r.Context().Value("userID").(string)
	if !ok || userID == "" {
		http.Error(w, "User not authenticated", http.StatusUnauthorized)
		return
	}
	requestID := mux.Vars(r)["request_id"]
	if requestID == "" {
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}

	var req deviceToolProgressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Tolerate an empty body: a liveness ping with no snippet is valid.
		if r.ContentLength != 0 {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
	}

	if !ReportDeviceProgress(requestID, userID, req.Snippet) {
		// Plain 404: normal control flow — the call already resolved, timed
		// out, or was never this user's. Nothing to report to.
		http.Error(w, "No pending device tool request", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}
