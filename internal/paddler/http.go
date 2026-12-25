package paddler

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aiguy110/tandem/internal/paddlermcp"
)

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.opts.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.opts.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	op := strings.TrimPrefix(r.URL.Path, paddlermcp.Path)
	var req struct {
		ProposalRequest
		SessionID string  `json:"sessionId"`
		Text      string  `json:"text"`
		Old       string  `json:"old"`
		New       *string `json:"new"`
		Reason    string  `json:"reason"`
		Path      string  `json:"path"`
		Content   string  `json:"content"`
	}
	w.Header().Set("Content-Type", "application/json")
	respond := json.NewEncoder(w)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = respond.Encode(map[string]string{"error": "invalid paddler tool arguments: " + err.Error()})
		return
	}
	var result any
	var err error
	switch op {
	case "propose":
		result, err = s.Propose(r.Context(), req.SessionID, req.ProposalRequest)
	case "memory_add", "memory_remove":
		result, err = s.memory(r.Context(), req.SessionID, op, req.Text, "", req.Reason)
	case "memory_patch":
		if req.New == nil {
			err = errors.New("memory_patch requires new replacement text")
		} else {
			result, err = s.memory(r.Context(), req.SessionID, op, req.Old, *req.New, req.Reason)
		}
	case paddlermcp.ToolNoteRead:
		result, err = s.noteRead(r.Context(), req.SessionID, req.Path)
	case paddlermcp.ToolNoteWrite:
		result, err = s.noteWrite(r.Context(), req.SessionID, req.Path, req.Content, req.Reason)
	default:
		w.WriteHeader(http.StatusNotFound)
		_ = respond.Encode(map[string]string{"error": "unknown paddlers operation"})
		return
	}
	if err != nil {
		// A cap error includes MEMORY.md, which should not be copied into logs.
		slog.Warn("paddler tool rejected", "action", op, "session_id", req.SessionID)
		w.WriteHeader(http.StatusBadRequest)
		_ = respond.Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = respond.Encode(result)
}
