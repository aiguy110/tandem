package turnread

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Path is the daemon route the tandem-control MCP's turn_read tool uses.
const Path = "/internal/turns/read"

// Request names a turn as events do, by session and prompt ID.
type Request struct {
	RunID     string `json:"runId"`
	SessionID string `json:"sessionId"`
	PromptID  string `json:"promptId"`
	// ToolChars bounds each tool input and output; nil means DefaultToolChars.
	ToolChars *int `json:"toolChars,omitempty"`
}

// Handler serves Read to script runs that active reports as running. The
// user's approval of the tool is checked where the script calls it.
func Handler(token string, db Store, active func(runID string) bool) http.Handler {
	authorization := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), authorization) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		var req Request
		fail := func(status int, message string) {
			slog.Warn("turn read refused", "run_id", req.RunID, "session_id", req.SessionID, "prompt_id", req.PromptID, "status", status, "error", message)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			fail(http.StatusBadRequest, "invalid request body")
			return
		}
		if !active(req.RunID) {
			fail(http.StatusForbidden, "only a running automation script can read turns")
			return
		}
		if req.SessionID == "" || req.PromptID == "" {
			fail(http.StatusBadRequest, "sessionId and promptId are required")
			return
		}
		toolChars := DefaultToolChars
		if req.ToolChars != nil {
			toolChars = *req.ToolChars
		}
		if toolChars < 0 || toolChars > MaxToolChars {
			fail(http.StatusBadRequest, "toolChars must be from 0 to 20000")
			return
		}
		started := time.Now()
		turn, err := Read(db, req.SessionID, req.PromptID, toolChars)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrNotFound) {
				status = http.StatusNotFound
			}
			fail(status, err.Error())
			return
		}
		slog.Info("script read a turn", "run_id", req.RunID, "session_id", req.SessionID, "prompt_id", req.PromptID, "entries", len(turn.Entries), "ended", turn.Ended, "duration_ms", time.Since(started).Milliseconds())
		_ = json.NewEncoder(w).Encode(turn)
	})
}
