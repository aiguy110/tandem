package attention

import "encoding/json"

// TurnKind is the kind of the card a session's finished turn raises, and the
// prefix of its ID.
const TurnKind = "turn_complete"

// TurnDetails is the Details of a TurnKind item.
type TurnDetails struct {
	// Seq is the event at which the turn ended.
	Seq    int64       `json:"seq"`
	Triage *TurnTriage `json:"triage,omitempty"`
	// Handled is the latest mark on the turn, including one the user undid.
	Handled *TurnHandled `json:"handled,omitempty"`
}

// TurnTriage is a decision model's verdict on the turn, with any correction
// by the user (docs/turn-triage.md).
type TurnTriage struct {
	Bin    string  `json:"bin"`
	Score  float64 `json:"score"`
	Folded bool    `json:"folded,omitempty"`
	// NeedsUser is nil on cards judged before it was recorded.
	NeedsUser *bool `json:"needsUser,omitempty"`
	Corrected bool  `json:"corrected,omitempty"`
}

// turnTriage returns the verdict on a finished turn's card, or nil.
func turnTriage(item Item) *TurnTriage {
	var details TurnDetails
	if item.Kind != TurnKind || len(item.Details) == 0 || json.Unmarshal(item.Details, &details) != nil {
		return nil
	}
	return details.Triage
}
