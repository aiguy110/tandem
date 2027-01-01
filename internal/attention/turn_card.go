package attention

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// TurnCardPath is the daemon route the tandem-control MCP's turn_card_set tool
// uses.
const TurnCardPath = "/internal/attention/turn-card"

// Bounds of the text a script puts on a turn's card, in characters.
const (
	TurnSummaryLimit = 240
	TurnDetailLimit  = 600
)

// Clearing rules: what the user does that clears a finished turn's card.
// Dismissing it and closing the session always do.
const (
	ClearOnRead    = "read" // the default; a reply clears it too
	ClearOnReply   = "reply"
	ClearOnDismiss = "dismiss"
)

// TurnPolicy is how a script wants a finished turn's card shown and cleared
// (docs/notification-policy.md). Unset fields leave that to Tandem.
//
//ts:name TurnCardPolicy
//ts:export
type TurnPolicy struct {
	Bin     string   `json:"bin,omitempty" ts:"TurnBin"`
	Score   *float64 `json:"score,omitempty"`
	Folded  *bool    `json:"folded,omitempty"`
	Summary string   `json:"summary,omitempty"`
	Detail  string   `json:"detail,omitempty"`
	ClearOn string   `json:"clearOn,omitempty" ts:"'read' | 'reply' | 'dismiss'"`
}

// ClearsOn returns the card's clearing rule.
func (d *TurnDetails) ClearsOn() string {
	if d.Policy == nil || d.Policy.ClearOn == "" {
		return ClearOnRead
	}
	return d.Policy.ClearOn
}

// Held reports whether the card outlives turns the user did not start.
func (d *TurnDetails) Held() bool { return d.ClearsOn() != ClearOnRead && !d.Handled.Active() }

// Placement returns the verdict as the rail shows it: with what a script set,
// unless the user corrected it. It is nil without a verdict.
func (d *TurnDetails) Placement() *TurnTriage {
	if d.Triage == nil || d.Triage.Corrected || d.Policy == nil {
		return d.Triage
	}
	placed, p := *d.Triage, d.Policy
	if p.Bin != "" {
		placed.Bin = p.Bin
	}
	if p.Score != nil {
		placed.Score = *p.Score
	}
	if p.Folded != nil {
		placed.Folded = *p.Folded
	}
	return &placed
}

// What can happen to a finished turn's card.
const (
	TurnRead      = "read"
	TurnReplied   = "replied"
	TurnDismissed = "dismissed"
	TurnReplaced  = "replaced" // by a newer turn's card
)

// TurnChange is something that happened to a finished turn's card.
type TurnChange struct {
	SessionID string
	PromptID  string
	Change    string
	// Cleared is false when the card stays: its clearing rule asks for
	// something else, or the user set a reminder on it.
	Cleared bool
	// Chain is what led to the script run that caused the change, if one did.
	Chain []string
}

// TurnCardRequest sets parts of one turn's card, named as events name the
// turn. Fields left out keep their value.
type TurnCardRequest struct {
	RunID     string   `json:"runId"`
	SessionID string   `json:"sessionId"`
	PromptID  string   `json:"promptId"`
	Bin       string   `json:"bin,omitempty"`
	Score     *float64 `json:"score,omitempty"`
	Folded    *bool    `json:"folded,omitempty"`
	Summary   *string  `json:"summary,omitempty"` // "" removes it
	Detail    *string  `json:"detail,omitempty"`  // "" removes it
	ClearOn   string   `json:"clearOn,omitempty"`
	// Chain is what led to the run, for the events the change publishes.
	Chain []string `json:"-"`
}

// TurnCardResult says whether the card was updated and, if not, why.
type TurnCardResult struct {
	Updated bool   `json:"updated"`
	Why     string `json:"why,omitempty"`
}

// Validate checks everything but the bin, and removes line breaks from the
// summary and detail.
func (r *TurnCardRequest) Validate() error {
	for _, text := range []struct {
		name  string
		value **string
		limit int
	}{{"summary", &r.Summary, TurnSummaryLimit}, {"detail", &r.Detail, TurnDetailLimit}} {
		if *text.value == nil {
			continue
		}
		line := strings.Join(strings.Fields(**text.value), " ")
		if utf8.RuneCountInString(line) > text.limit {
			return fmt.Errorf("%s must be at most %d characters", text.name, text.limit)
		}
		*text.value = &line
	}
	switch {
	case r.SessionID == "" || r.PromptID == "":
		return errors.New("sessionId and promptId are required")
	case r.Bin == "" && r.Score == nil && r.Folded == nil && r.Summary == nil && r.Detail == nil && r.ClearOn == "":
		return errors.New("set at least one of bin, score, folded, summary, detail and clearOn")
	case r.Score != nil && (*r.Score < 0 || *r.Score > 1):
		return errors.New("score must be from 0 to 1")
	}
	switch r.ClearOn {
	case "", ClearOnRead, ClearOnReply, ClearOnDismiss:
		return nil
	}
	return errors.New("clearOn must be read, reply or dismiss")
}

// Apply returns p with the fields the request sets. p may be nil.
func (r *TurnCardRequest) Apply(p *TurnPolicy) *TurnPolicy {
	var out TurnPolicy
	if p != nil {
		out = *p
	}
	if r.Bin != "" {
		out.Bin = r.Bin
	}
	if r.Score != nil {
		out.Score = r.Score
	}
	if r.Folded != nil {
		out.Folded = r.Folded
	}
	if r.Summary != nil {
		out.Summary = *r.Summary
	}
	if r.Detail != nil {
		out.Detail = *r.Detail
	}
	if r.ClearOn != "" {
		out.ClearOn = r.ClearOn
	}
	return &out
}
