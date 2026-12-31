package attention

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// HandledPath is the daemon route the tandem-control MCP's turn_mark_handled
// tool uses.
const HandledPath = "/internal/attention/handled"

// HandledReasonLimit bounds a mark's reason, in characters.
const HandledReasonLimit = 200

// TurnHandled says that a script or paddler dealt with a turn, so its card
// leaves the rail for the Handled list (docs/session-overview.md). The card
// stays open and the session unread.
type TurnHandled struct {
	By        HandledBy  `json:"by"`
	Reason    string     `json:"reason"`
	CoveredBy *CoveredBy `json:"coveredBy,omitempty"`
	At        int64      `json:"at"` // Unix milliseconds
	// UndoneAt is when the user put the card back, or 0. The mark is kept so
	// that a script's retry does not hide the card again.
	UndoneAt int64 `json:"undoneAt,omitempty"`
}

// Active reports whether the mark keeps its card out of the rail.
func (h *TurnHandled) Active() bool { return h != nil && h.UndoneAt == 0 }

// HandledBy is who marked a turn.
type HandledBy struct {
	Host string `json:"host,omitempty"` // its host's node ID, unless this one
	Kind string `json:"kind"`           // "script" or "paddler"
	ID   string `json:"id"`             // the script's run or the paddler's slug
	Name string `json:"name"`
}

// CoveredBy is where the user finds what a handled turn said: a paddler's
// dashboard, or a turn in another session. The daemon fills in Name.
type CoveredBy struct {
	// Host is where that is. In a request it is any name of the host and
	// defaults to the caller's; in a mark, a node ID unless it is this host.
	Host      string `json:"host,omitempty"`
	Dashboard string `json:"dashboard,omitempty"` // the paddler's slug
	SessionID string `json:"sessionId,omitempty"`
	PromptID  string `json:"promptId,omitempty"`
	Name      string `json:"name,omitempty"`
}

// HandleRequest marks one turn, named as events do.
type HandleRequest struct {
	CallerID  string     `json:"callerId,omitempty"` // a script run or a session
	Host      string     `json:"host,omitempty"`     // the turn's host; "" is this one
	SessionID string     `json:"sessionId"`
	PromptID  string     `json:"promptId"`
	Reason    string     `json:"reason"`
	CoveredBy *CoveredBy `json:"coveredBy,omitempty"`
}

// RemoteHandleRequest is a HandleRequest by a script or paddler on another
// host, which has checked and named it. Hosts in it are node IDs.
type RemoteHandleRequest struct {
	HandleRequest
	By HandledBy `json:"by"`
}

// HandleResult says whether the card was marked and, if not, why.
type HandleResult struct {
	Handled bool   `json:"handled"`
	Why     string `json:"why,omitempty"`
}

// Validate checks what needs no lookup, and puts the reason on one line. Each
// host must be written the same way wherever it is named.
func (r *HandleRequest) Validate() error {
	r.Reason = strings.Join(strings.Fields(r.Reason), " ")
	switch c := r.CoveredBy; {
	case r.SessionID == "" || r.PromptID == "":
		return fmt.Errorf("sessionId and promptId are required")
	case r.Reason == "":
		return fmt.Errorf("reason is required")
	case utf8.RuneCountInString(r.Reason) > HandledReasonLimit:
		return fmt.Errorf("reason must be at most %d characters", HandledReasonLimit)
	case c == nil:
	case (c.Dashboard != "") == (c.SessionID != "") || (c.SessionID != "") != (c.PromptID != ""):
		return fmt.Errorf("coveredBy needs either dashboard, or sessionId and promptId")
	case c.SessionID == r.SessionID && c.Host == r.Host:
		return fmt.Errorf("a turn cannot be covered by its own session")
	}
	return nil
}

// IsHandled reports whether a finished turn's card is in the Handled list.
func IsHandled(item Item) bool { return turnHandled(item) != nil }

// turnHandled returns the active mark on a finished turn's card, or nil.
func turnHandled(item Item) *TurnHandled {
	var details TurnDetails
	if item.Kind != TurnKind || len(item.Details) == 0 || json.Unmarshal(item.Details, &details) != nil || !details.Handled.Active() {
		return nil
	}
	return details.Handled
}
