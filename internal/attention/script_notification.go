package attention

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	ScriptNotificationPath = "/internal/attention/script-notification"
	ScriptNotificationKind = "script_notification"
)

type ScriptNotificationLink struct {
	Dashboard string `json:"dashboard,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	Params    string `json:"params,omitempty"`
}

type ScriptNotificationRequest struct {
	RunID   string                 `json:"runId"`
	Key     string                 `json:"key"`
	Title   string                 `json:"title"`
	Message string                 `json:"message,omitempty"`
	Link    ScriptNotificationLink `json:"link"`
	// Score places the card among judged turns, on the scale of TurnTriage.Score.
	Score *float64 `json:"score,omitempty"`
}

type ScriptNotificationResult struct {
	ID string `json:"id"`
}

type ScriptNotificationDetails struct {
	Script  string                 `json:"script"`
	Version string                 `json:"version"`
	Link    ScriptNotificationLink `json:"link"`
	Score   *float64               `json:"score,omitempty"`
}

func (r *ScriptNotificationRequest) Validate() error {
	r.Title = strings.TrimSpace(r.Title)
	if !keyPattern.MatchString(r.Key) {
		return errors.New("key must be a lowercase slug of 1–40 characters")
	}
	if r.Title == "" || utf8.RuneCountInString(r.Title) > 80 || utf8.RuneCountInString(r.Message) > 200 {
		return errors.New("title must be 1–80 characters and message at most 200")
	}
	if r.Score != nil && (*r.Score < 0 || *r.Score > 1) {
		return errors.New("score must be from 0 to 1")
	}
	link := &r.Link
	if (link.Dashboard == "") == (link.SessionID == "") || (link.Params != "" && link.Dashboard == "") {
		return errors.New("link must name exactly one dashboard or session; only dashboards accept params")
	}
	if len(link.Params) > 2048 || strings.HasPrefix(link.Params, "?") {
		return errors.New("params must be a query string of at most 2048 bytes without a leading ?")
	}
	params, err := url.ParseQuery(link.Params)
	if err != nil {
		return errors.New("params is not a valid query string")
	}
	link.Params = params.Encode()
	return nil
}

// OpenScriptNotification clears only the version the user opened. Another
// script post or another browser opening the same version can win the race.
func (f *Feed) OpenScriptNotification(id, version string) error {
	f.mu.Lock()
	deliver := false
	defer f.unlockAndDeliver(&deliver)
	item, exists := f.open[id]
	if !exists {
		return nil
	}
	if item.Kind != ScriptNotificationKind || version == "" {
		return errors.New("open requires a script notification version")
	}
	var detail ScriptNotificationDetails
	if err := json.Unmarshal(item.Details, &detail); err != nil {
		return err
	}
	if detail.Version != version {
		slog.Debug("newer script notification left open", "id", id)
		return nil
	}
	var err error
	deliver, err = f.resolveLocked(item, "opened")
	if err == nil {
		slog.Info("script notification opened", "id", id)
	}
	return err
}
