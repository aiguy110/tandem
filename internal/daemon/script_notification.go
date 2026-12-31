package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/store"
)

type scriptNotificationHandler struct {
	feed     *attention.Feed
	db       *store.Store
	token    string
	runName  func(id string) string
	runChain func(id string) []string
}

func (h scriptNotificationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.token)) != 1 {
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
	var req attention.ScriptNotificationRequest
	fail := func(status int, message string) {
		slog.Warn("script notification refused", "run_id", req.RunID, "status", status, "error", message)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid notification request")
		return
	}
	name := h.runName(req.RunID)
	if name == "" {
		fail(http.StatusForbidden, "only running automation scripts can post notifications")
		return
	}
	if err := req.Validate(); err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	run, err := h.db.AutomationRun(req.RunID)
	if err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	if req.Link.Dashboard != "" {
		p, err := h.db.Paddler(req.Link.Dashboard)
		if err != nil {
			fail(http.StatusInternalServerError, err.Error())
			return
		}
		if p == nil || p.Status == "archived" || p.DashboardArtifactID == "" {
			fail(http.StatusBadRequest, "dashboard is not pinned on this host")
			return
		}
	} else {
		s, err := h.db.Session(req.Link.SessionID)
		if err != nil {
			fail(http.StatusInternalServerError, err.Error())
			return
		}
		if s == nil || s.ClosedAt != nil {
			fail(http.StatusBadRequest, "session is not open on this host")
			return
		}
	}

	// Script path, not manifest name or run ID, owns saved-script cards across runs and worktrees.
	path := run.ScriptPath
	if run.Trigger == "evaluate" {
		path += ":" + run.SourceHash
	}
	scope := sha256.Sum256([]byte(run.RepositoryID + "\x00" + path))
	subject := fmt.Sprintf("script:%x", scope)
	id := attention.ScriptNotificationKind + ":" + subject + ":" + req.Key
	details, err := json.Marshal(attention.ScriptNotificationDetails{Script: name, Version: rand.Text(), Link: req.Link, Score: req.Score})
	if err == nil {
		err = h.feed.Raise(attention.Item{ID: id, Kind: attention.ScriptNotificationKind, Subject: subject, SourceRef: req.Key,
			Title: req.Title, Message: req.Message, Severity: "success", Details: details, Chain: h.runChain(req.RunID)})
	}
	if err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	slog.Info("script notification posted", "id", id, "run_id", req.RunID, "script", run.ScriptPath)
	_ = json.NewEncoder(w).Encode(attention.ScriptNotificationResult{ID: id})
}
