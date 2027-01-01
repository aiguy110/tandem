package attention

import (
	"encoding/json"
	"strings"

	"github.com/aiguy110/tandem/internal/notifications"
)

// FromNotification adapts Center producers and notifications relayed by older
// hosts. A producer that recreates its working state on boot must re-raise its
// card; an orchestration card has no such producer and can be restored as-is.
func FromNotification(n notifications.Notification) Item {
	item := Item{ID: "system:" + n.ID, Kind: "system", Subject: "host:local", SourceRef: n.ID,
		Title: n.Title, Message: n.Message, Severity: n.Severity, HostID: n.HostID, HostName: n.HostName,
		Transient: true, Chain: n.Chain}
	switch {
	case strings.HasPrefix(n.ID, Prefix):
		item.ID, item.Kind = n.ID, "request_attention"
		item.Blocking, item.Transient = true, false
	case strings.HasPrefix(n.ID, "mcp-auth:"):
		item.Kind, item.Blocking = "mcp_sign_in", n.Severity == "attention"
	case strings.HasPrefix(n.ID, "agent-update:"):
		item.Kind = "agent_update"
	case n.ID == "tandem-update":
		item.Kind = "tandem_update"
	case n.ID == "tandem-upgrade-review":
		item.Kind = "upgrade_review"
	case strings.HasPrefix(n.ID, "federation-"):
		item.Kind = "federation"
	case strings.HasPrefix(n.ID, "orch-notify:"):
		item.Kind, item.Transient = "orchestration", false
	case strings.HasPrefix(n.ID, "orch-escalated:"):
		item.Kind, item.Blocking, item.Transient = "orchestration", true, false
	case strings.HasPrefix(n.ID, "linkreq:"):
		item.Kind, item.Blocking = "link_request", true
	case strings.HasPrefix(n.ID, "usermsg:"):
		item.Kind, item.Subject = "message_to_owner", "agent:"+strings.TrimPrefix(n.ID, "usermsg:")
		item.Blocking = n.Severity == "attention"
	}
	for _, a := range n.Actions {
		if id, ok := strings.CutPrefix(a.ID, "ui:focus-session:"); ok && item.Kind == "request_attention" {
			item.Subject = id
		}
	}
	if len(n.Actions) != 0 {
		item.Details, _ = json.Marshal(struct {
			Actions []notifications.Action `json:"actions"`
		}{n.Actions})
	}
	return item
}

// SessionKind reports whether an item's subject is a session ID rather than
// a host, paddler or agent reference.
func SessionKind(kind string) bool {
	switch kind {
	case "permission", "elicitation", "browser_takeover", "browser_blocked", "secret_request", "browser_instance_request", TurnKind, "request_attention":
		return true
	default:
		return false
	}
}
