package attention

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
)

// ListPath is the daemon route the tandem-control MCP uses to read attention.
const ListPath = "/internal/attention/list"

// listItem is the agent-facing projection. It deliberately excludes source
// payloads, even when the browser is allowed to see them.
type listItem struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Subject    string `json:"subject"`
	SourceRef  string `json:"sourceRef"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Severity   string `json:"severity"`
	HostID     string `json:"hostId"`
	HostName   string `json:"hostName"`
	Blocking   bool   `json:"blocking"`
	RaisedAt   int64  `json:"raisedAt"`
	ResolvedAt int64  `json:"resolvedAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	Resolution string `json:"resolution"`
	// PromptID is the prompt whose turn an open turn card shows. With
	// Subject, the session, it names the turn to read or mark.
	PromptID string `json:"promptId,omitempty"`
	// Triage is the verdict on a finished turn, when there is one.
	Triage *TurnTriage `json:"triage,omitempty"`
	// Handled is set while a mark keeps a finished turn out of the rail.
	Handled *TurnHandled `json:"handled,omitempty"`
	// Policy is what a script set on a finished turn's card.
	Policy *TurnPolicy `json:"policy,omitempty"`
	// CoveredByRequest is set while an open request hides a finished turn.
	CoveredByRequest string `json:"coveredByRequest,omitempty"`
}

func attentionSummary(item Item) listItem {
	title, message := item.Title, item.Message
	switch item.Kind {
	case "permission":
		title, message = "Permission required", ""
	case "secret_request":
		title, message = "Secret requested", ""
	case "message_to_owner":
		title, message = "Message to the user", ""
	}
	return listItem{
		ID: item.ID, Kind: item.Kind, Subject: item.Subject, SourceRef: item.SourceRef,
		Title: title, Message: message, Severity: item.Severity, Blocking: item.Blocking,
		HostID: item.HostID, HostName: item.HostName, RaisedAt: item.RaisedAt,
		ResolvedAt: item.ResolvedAt, ExpiresAt: item.ExpiresAt, Resolution: item.Resolution,
		Triage: turnTriage(item), Handled: turnHandled(item), Policy: turnPolicy(item), CoveredByRequest: turnCoveredBy(item),
	}
}

// ListQuery selects attention items.
type ListQuery struct {
	State    string `json:"state,omitempty"` // "open" (the default), "resolved" or "all"
	Since    int64  `json:"since,omitempty"`
	Blocking *bool  `json:"blocking,omitempty"`
}

// Validate checks the query and fills in its defaults.
func (q *ListQuery) Validate() error {
	switch q.State {
	case "":
		q.State = "open"
	case "open", "resolved", "all":
	default:
		return errors.New("state must be open, resolved, or all")
	}
	return nil
}

// Summaries is a list of items as agents see them.
type Summaries struct {
	Items []listItem `json:"items"`
}

// Summaries returns this host's items that q selects.
func (f *Feed) Summaries(q ListQuery) Summaries {
	items := f.List(q.State, q.Since, q.Blocking)
	summaries := make([]listItem, len(items))
	for i, item := range items {
		summaries[i] = attentionSummary(item)
		if item.Kind != TurnKind || item.ResolvedAt != 0 || f.EndedPrompt == nil {
			continue
		}
		var details TurnDetails
		if json.Unmarshal(item.Details, &details) != nil {
			continue
		}
		if details.PromptID != "" {
			summaries[i].PromptID = details.PromptID
			continue
		}
		promptID, err := f.EndedPrompt(item.Subject, details.Seq)
		if err != nil {
			slog.Error("turn card listed without its prompt", "session_id", item.Subject, "seq", details.Seq, "error", err)
		}
		summaries[i].PromptID = promptID
	}
	return Summaries{Items: summaries}
}

// RemoteList lists the items of the named host. local reports that this host
// was named.
type RemoteList func(ctx context.Context, host string, q ListQuery) (summaries json.RawMessage, local bool, err error)

// ListHandler serves attention summaries to clients with the daemon token.
func (f *Feed) ListHandler(token string, remote RemoteList) http.Handler {
	authorization := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), authorization) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		respond := json.NewEncoder(w)
		fail := func(status int, message string) {
			w.WriteHeader(status)
			_ = respond.Encode(map[string]string{"error": message})
		}
		badQuery := func(message string) { fail(http.StatusBadRequest, message) }

		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			badQuery("invalid query")
			return
		}
		q := ListQuery{State: query.Get("state")}
		if err := q.Validate(); err != nil {
			badQuery(err.Error())
			return
		}
		if query.Has("since") {
			q.Since, err = strconv.ParseInt(query.Get("since"), 10, 64)
			if err != nil {
				badQuery("since must be an integer Unix timestamp in milliseconds")
				return
			}
		}
		if query.Has("blocking") {
			value := query.Get("blocking")
			if value != "true" && value != "false" {
				badQuery("blocking must be true or false")
				return
			}
			parsed := value == "true"
			q.Blocking = &parsed
		}
		if host := query.Get("host"); host != "" {
			summaries, local, err := remote(r.Context(), host, q)
			if err != nil {
				slog.Warn("another host's attention not listed", "host", host, "error", err)
				fail(http.StatusBadGateway, err.Error())
				return
			}
			if !local {
				slog.Info("another host's attention listed", "host", host, "state", q.State, "bytes", len(summaries))
				_, _ = w.Write(summaries)
				return
			}
		}
		_ = respond.Encode(f.Summaries(q))
	})
}
