package attention

import (
	"crypto/subtle"
	"encoding/json"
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
	// Triage is the verdict on a finished turn, when there is one.
	Triage *TurnTriage `json:"triage,omitempty"`
	// Handled is set while a mark keeps a finished turn out of the rail.
	Handled *TurnHandled `json:"handled,omitempty"`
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
		Triage: turnTriage(item), Handled: turnHandled(item), CoveredByRequest: turnCoveredBy(item),
	}
}

// ListHandler serves local attention summaries to clients with the daemon token.
func (f *Feed) ListHandler(token string) http.Handler {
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
		badQuery := func(message string) {
			w.WriteHeader(http.StatusBadRequest)
			_ = respond.Encode(map[string]string{"error": message})
		}

		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			badQuery("invalid query")
			return
		}
		state := query.Get("state")
		switch state {
		case "":
			state = "open"
		case "open", "resolved", "all":
		default:
			badQuery("state must be open, resolved, or all")
			return
		}
		var since int64
		if query.Has("since") {
			since, err = strconv.ParseInt(query.Get("since"), 10, 64)
			if err != nil {
				badQuery("since must be an integer Unix timestamp in milliseconds")
				return
			}
		}
		var blocking *bool
		if query.Has("blocking") {
			value := query.Get("blocking")
			if value != "true" && value != "false" {
				badQuery("blocking must be true or false")
				return
			}
			parsed := value == "true"
			blocking = &parsed
		}

		items := f.List(state, since, blocking)
		summaries := make([]listItem, len(items))
		for i, item := range items {
			summaries[i] = attentionSummary(item)
		}
		_ = respond.Encode(struct {
			Items []listItem `json:"items"`
		}{Items: summaries})
	})
}
