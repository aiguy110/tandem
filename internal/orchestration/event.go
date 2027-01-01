// Package orchestration is Tandem's event bus (docs/orchestration.md, "Step 3
// design"): producers publish session, message, script and timer events;
// triggers (agent-proposed, human-approved) and paddler standing intents
// match them without any model call; paddler timers fire into the bus; and
// non-message paddler inbox items are presented to the paddler's primary.
package orchestration

import (
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// Event kinds.
//
//ts:name OrchEventKind
const (
	KindSessionIdle           = "session_idle"
	KindSessionRequiresAction = "session_requires_action"
	KindTurnEnded             = "turn_ended"
	KindMessageReceived       = "message_received"
	KindScriptReported        = "script_reported"
	KindTimerFired            = "timer_fired"
	KindCollectionChanged     = "collection_changed"
	KindProposalDecided       = "proposal_decided"
	KindRateLimited           = "rate_limited"
	KindAttentionRaised       = "attention_raised"
	KindAttentionResolved     = "attention_resolved"
	KindTurnCardChanged       = "turn_card_changed"
	// Script job alerts: the job was paused because its script kept failing
	// to load, its frontmatter drifted from the registered one, a wake agent
	// kept suppressing its runs, a run could not reach the agent it wakes, the
	// script kept failing on an event it subscribes to, or an update of a
	// script that comes with Tandem waits for the user.
	KindAutomationJobBroken       = "automation_job_broken"
	KindAutomationJobDrifted      = "automation_job_drifted"
	KindAutomationJobSuppressed   = "automation_job_suppressed"
	KindAutomationJobWakeFailed   = "automation_job_wake_failed"
	KindAutomationJobEventsFailed = "automation_job_events_failed"
	KindAutomationJobUpdate       = "automation_job_update"
	// The user chose to update Tandem, but its source checkout has local
	// commits the upstream branch lacks, so it needs a merge.
	KindSourceUpdateDiverged = "source_update_diverged"
)

// Inbox item kinds produced here (message_received items belong to
// messaging).
const (
	InboxTriggerFired = "trigger_fired"
	InboxIntentFired  = "intent_fired"
)

// fieldNeedsUser says whether a finished turn needs the user. The verdict comes
// after the turn_ended event, which is then published again with it.
const fieldNeedsUser = "needsUser"

// kindFields lists the predicate fields each event kind carries.
var kindFields = map[string][]string{
	KindSessionIdle:               {"sessionId", "sessionName", "repo", "paddler"},
	KindSessionRequiresAction:     {"sessionId", "sessionName", "repo", "paddler", "title"},
	KindTurnEnded:                 {"sessionId", "sessionName", "repo", "paddler", "promptId", "stopReason", fieldNeedsUser},
	KindMessageReceived:           {"to", "from", "messageKind", "threadId"},
	KindScriptReported:            {"repo", "script", "outcome", "wake", "thread"},
	KindTimerFired:                {"paddler", "timerId"},
	KindCollectionChanged:         {"paddler", "collection", "docId", "op"},
	KindProposalDecided:           {"proposal", "proposalId", "name", "outcome", "proposerSession", "proposerPaddler", "replaces"},
	KindRateLimited:               {"sessionId", "sessionName", "repo", "paddler", "harness", "resetAt", "autoContinue"},
	KindAttentionRaised:           {"kind", "subject", "itemId", "sourceRef", "blocking"},
	KindAttentionResolved:         {"kind", "subject", "itemId", "sourceRef", "blocking", "resolution"},
	KindTurnCardChanged:           {"sessionId", "sessionName", "repo", "paddler", "promptId", "change", "cleared"},
	KindAutomationJobBroken:       {"repo", "script", "jobId"},
	KindAutomationJobDrifted:      {"repo", "script", "jobId"},
	KindAutomationJobSuppressed:   {"repo", "script", "jobId"},
	KindAutomationJobWakeFailed:   {"repo", "script", "jobId"},
	KindAutomationJobEventsFailed: {"repo", "script", "jobId"},
	KindAutomationJobUpdate:       {"repo", "script", "jobId"},
	KindSourceUpdateDiverged:      {"repo", "release"},
}

// Event is one bus event. Fields are matched exactly by predicates, Text by
// keywords. IDs are deterministic, so publishing an event twice is a no-op.
type Event struct {
	Kind   string            `json:"kind"`
	ID     string            `json:"id"`
	At     time.Time         `json:"at"`
	Fields map[string]string `json:"fields,omitempty"`
	Text   string            `json:"text,omitempty"`
	// PrivateText means Text is a message body, which counts as keyword text
	// only for owners that received it, or for the user.
	PrivateText bool  `json:"privateText,omitempty"`
	Scope       Scope `json:"scope"`
	// Added names the field an event published again now has. Only a match
	// on that field selects it: the others had their chance the first time.
	Added string `json:"added,omitempty"`
	// Chain lists the triggers, intents and subscribed script jobs that led
	// to this event (the causation guard).
	Chain []string `json:"chain,omitempty"`
	// Detail is context for a prompt about the event; it is never matched.
	Detail string `json:"detail,omitempty"`
}

// Scope says what an event is about, for scope predicates.
type Scope struct {
	SessionID string `json:"sessionId,omitempty"`
	Paddler   string `json:"paddler,omitempty"`
	Repo      string `json:"repo,omitempty"`
}

// keywordText is the text owner's keywords may match.
func (e Event) keywordText(owner string) string {
	if e.PrivateText && owner != OwnerUser && owner != e.Scope.Paddler {
		return ""
	}
	return e.Text
}

// summary is a one-line description of the event for owner. A message body
// appears only where the owner may read it.
func (e Event) summary(owner string) string {
	f := e.Fields
	var out string
	switch e.Kind {
	case KindSessionIdle:
		out = "session " + quote(f["sessionName"]) + " went idle"
	case KindSessionRequiresAction:
		out = "session " + quote(f["sessionName"]) + " needs action: " + f["title"]
	case KindTurnEnded:
		out = "session " + quote(f["sessionName"]) + " ended a turn (" + f["stopReason"] + ")"
		switch f[fieldNeedsUser] {
		case "true":
			out += " that needs the user"
		case "false":
			out += " that does not need the user"
		}
	case KindMessageReceived:
		out = f["messageKind"] + " from " + f["from"] + " to " + f["to"]
		if body := e.keywordText(owner); body != "" {
			out += ": " + clip(oneLine(body), 120)
		}
	case KindScriptReported:
		out = "script " + f["script"]
		if repo := f["repo"]; repo != "" {
			out += " in " + filepath.Base(repo)
		}
		out += " reported " + f["outcome"]
		if thread := f["thread"]; thread != "" {
			out += " for " + quote(thread)
		}
	case KindTimerFired:
		out = "timer: " + oneLine(e.Text)
	case KindCollectionChanged:
		out = "collection " + f["collection"] + ": document " + quote(f["docId"]) + " " + f["op"]
	case KindProposalDecided:
		out = f["proposal"] + " proposal " + quote(f["name"]) + " (" + f["proposalId"] + ") " + f["outcome"]
	case KindRateLimited:
		out = "session " + quote(f["sessionName"]) + " hit a " + f["harness"] + " rate limit"
		if at := f["resetAt"]; at != "" {
			out += ", resets " + at
		}
	case KindAutomationJobBroken, KindAutomationJobDrifted, KindAutomationJobSuppressed, KindAutomationJobWakeFailed, KindAutomationJobEventsFailed, KindAutomationJobUpdate:
		out = "scheduled script " + f["script"]
		if repo := f["repo"]; repo != "" {
			out += " in " + filepath.Base(repo)
		}
		out += ": " + strings.TrimPrefix(e.Kind, "automation_job_") + ": " + oneLine(e.Text)
	case KindSourceUpdateDiverged:
		out = "Tandem " + f["release"] + " needs a merge in " + f["repo"] + ": " + oneLine(e.Text)
	case KindAttentionRaised, KindAttentionResolved:
		out = e.Kind + ": " + f["kind"] + " for " + f["subject"]
		if f["resolution"] != "" {
			out += " (" + f["resolution"] + ")"
		}
	case KindTurnCardChanged:
		out = "the card of a turn in session " + quote(f["sessionName"]) + " was " + f["change"]
		if f["change"] == "replied" {
			out += " to"
		}
		if f["cleared"] != "true" {
			out += " and stays"
		}
	default:
		out = e.Kind
	}
	return clip(out, 200)
}

func quote(s string) string { return "\"" + s + "\"" }

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip shortens s to at most n runes, ending in "…" when cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return strings.TrimRight(string(runes[:n-1]), " ") + "…"
}

// cardText bounds notification card text: at most two sentences and n runes.
func cardText(s string, n int) string {
	s = oneLine(s)
	sentences := 0
	for i, r := range s {
		if r == '.' || r == '!' || r == '?' {
			if i+1 == len(s) || s[i+1] == ' ' {
				sentences++
				if sentences == 2 {
					s = s[:i+1]
					break
				}
			}
		}
	}
	return clip(s, n)
}
