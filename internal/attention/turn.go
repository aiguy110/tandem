package attention

import "encoding/json"

// TurnKind is the kind of the card a session's finished turn raises, and the
// prefix of its ID.
const TurnKind = "turn_complete"

// TurnDetails is the Details of a TurnKind item.
type TurnDetails struct {
	// Seq is the event at which the turn ended.
	Seq int64 `json:"seq"`
	// PromptID started the turn whose reply the card shows: an earlier one
	// than Seq's when that turn said nothing. It is "" when no prompt did, and
	// on cards raised before it was recorded.
	PromptID string `json:"promptId,omitempty"`
	// ReadAt and RepliedAt are when the user first read or replied to the turn
	// while its card stayed.
	ReadAt    int64       `json:"readAt,omitempty"`
	RepliedAt int64       `json:"repliedAt,omitempty"`
	Triage    *TurnTriage `json:"triage,omitempty"`
	// Handled is the latest mark on the turn, including one the user undid.
	Handled *TurnHandled `json:"handled,omitempty"`
	// CoveredByRequest is the open request_attention item that already tells
	// the user about this turn. While it is set, clients hide the turn's card.
	CoveredByRequest string `json:"coveredByRequest,omitempty"`
	// Policy is what a script set on the card. A bin, score or folding the user
	// corrected outranks it.
	Policy *TurnPolicy `json:"policy,omitempty"`
}

// TurnTriage is a decision model's verdict on the turn, with any correction
// by the user (docs/turn-triage.md).
//
//ts:name TurnCardTriage
//ts:export
type TurnTriage struct {
	Bin    string  `json:"bin" ts:"TurnBin"`
	Score  float64 `json:"score"`
	Folded bool    `json:"folded,omitempty"`
	// NeedsUser is nil on cards judged before it was recorded.
	NeedsUser *bool `json:"needsUser,omitempty"`
	Corrected bool  `json:"corrected,omitempty"`
}

// turnCoveredBy returns the request that hides a finished turn's card, or "".
func turnCoveredBy(item Item) string {
	var details TurnDetails
	if item.Kind != TurnKind || len(item.Details) == 0 || json.Unmarshal(item.Details, &details) != nil {
		return ""
	}
	return details.CoveredByRequest
}

// turnPolicy returns what a script set on a finished turn's card, or nil.
func turnPolicy(item Item) *TurnPolicy {
	var details TurnDetails
	if item.Kind != TurnKind || len(item.Details) == 0 || json.Unmarshal(item.Details, &details) != nil {
		return nil
	}
	return details.Policy
}

// turnTriage returns the verdict on a finished turn's card, or nil.
func turnTriage(item Item) *TurnTriage {
	var details TurnDetails
	if item.Kind != TurnKind || len(item.Details) == 0 || json.Unmarshal(item.Details, &details) != nil {
		return nil
	}
	return details.Triage
}
