package messaging

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
)

// Path is the prefix of the agent-facing HTTP bridge used by the
// tandem-messages MCP server (internal/messagesmcp).
const Path = "/internal/messages/"

// ServeHTTP serves POST /internal/messages/<tool> for ACP agents' MCP bridge.
// Every request carries the calling agent's session ID and the daemon's
// bearer token. A failure is {"error": "..."} with a 4xx status; the error
// text starts with the machine-readable code (for example "no_link: ...").
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	want, got := "Bearer "+s.opts.Token, r.Header.Get("Authorization")
	if s.opts.Token == "" || len(want) != len(got) || subtle.ConstantTimeCompare([]byte(want), []byte(got)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	tool := strings.TrimPrefix(r.URL.Path, Path)
	var req struct {
		SessionID      string `json:"sessionId"`
		Query          string `json:"query"`
		To             string `json:"to"`
		Body           string `json:"body"`
		ThreadID       string `json:"threadId"`
		TimeoutMinutes int    `json:"timeoutMinutes"`
		ExpectsReply   bool   `json:"expectsReply"`
		Progress       bool   `json:"progress"`
		RequestID      string `json:"requestId"`
		Reason         string `json:"reason"`
		Card           string `json:"card"`
		// File is a file to send along; Data is base64 in the request.
		File *struct {
			Name string `json:"name"`
			Data []byte `json:"data"`
		} `json:"file"`
	}
	limit := int64(1 << 20)
	if tool == "send" {
		limit = MaxSendBytes
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ErrInvalid + ": invalid request body"})
		return
	}
	log := slog.With("tool", tool, "session_id", req.SessionID)
	var (
		value any
		err   error
	)
	switch tool {
	case "directory":
		var entries []DirectoryEntry
		entries, err = s.Directory(r.Context(), req.SessionID, req.Query)
		value = map[string]any{"agents": nonNil(entries)}
	case "send":
		if req.File != nil {
			if req.ExpectsReply || req.Progress {
				err = &Rejection{Code: ErrInvalid, Message: "a message with a file cannot use expectsReply or progress"}
			} else {
				value, err = s.SendFile(r.Context(), req.SessionID, req.To, req.Body, req.ThreadID, File{Name: req.File.Name, Data: req.File.Data})
			}
			break
		}
		value, err = s.SendMessage(r.Context(), req.SessionID, req.To, req.Body, req.ThreadID, req.ExpectsReply, req.Progress, req.TimeoutMinutes)
	// ask, reply and decline are no longer offered to agents; they remain for
	// agents whose tool list predates that.
	case "ask":
		value, err = s.Ask(r.Context(), req.SessionID, req.To, req.Body, req.TimeoutMinutes)
	case "reply":
		value, err = s.Reply(r.Context(), req.SessionID, req.RequestID, req.Body)
	case "decline":
		value, err = s.Decline(r.Context(), req.SessionID, req.RequestID, req.Reason)
	case "request_link":
		value, err = s.RequestLinkWait(r.Context(), req.SessionID, req.To, req.Reason)
	case "set_card":
		if err = s.SetCard(req.SessionID, req.Card); err == nil {
			value = map[string]any{}
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown messages operation"})
		return
	}
	if err != nil {
		var rej *Rejection
		status := http.StatusInternalServerError
		msg := err.Error()
		if errors.As(err, &rej) {
			status = http.StatusBadRequest
		}
		log.Warn("agent messages tool failed", "status", status, "error", msg)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func nonNil[T any](entries []T) []T {
	if entries == nil {
		return []T{}
	}
	return entries
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
