package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// Level is how much a remote host may do to this one. Levels are ordered:
// each includes everything below it.
//
//ts:name HostLinkLevel
//ts:type 'none' | 'view' | 'message' | 'operate' | 'admin'
type Level int

const (
	LevelNone Level = iota
	// LevelDirectory lets agents on the other host discover listed agents
	// here, request links and use the links a human here granted. It shows no
	// sessions or transcripts. It is the default for direct children and
	// cannot be named in a policy: older peers cannot decode a rule with it.
	LevelDirectory
	// LevelView reads state: agent lists, transcripts and screencasts
	// (subscriptions), history search, diffs and listings.
	LevelView
	// LevelMessage lets agents on the other host message agents here
	// (agent messaging, docs/agent-messaging.md): discover listed agents,
	// deliver envelopes and request links. It includes view. Delivery is still
	// default-deny per agent until a human grants a link.
	LevelMessage
	// LevelOperate drives agents that already exist: prompts, interrupts,
	// approvals, terminal/shell and browser input, renames.
	LevelOperate
	// LevelAdmin changes what exists on the host: spawn, resume, close,
	// settings, installs, notification actions (including federation
	// approvals), and every command not explicitly classified.
	LevelAdmin
)

func (l Level) String() string {
	switch l {
	case LevelDirectory:
		return "directory"
	case LevelView:
		return "view"
	case LevelMessage:
		return "message"
	case LevelOperate:
		return "operate"
	case LevelAdmin:
		return "admin"
	}
	return "none"
}

// ParseLevel accepts the names Level.String produces.
func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none":
		return LevelNone, nil
	case "directory":
		return LevelDirectory, nil
	case "view":
		return LevelView, nil
	case "message":
		return LevelMessage, nil
	case "operate":
		return LevelOperate, nil
	case "admin":
		return LevelAdmin, nil
	}
	return LevelNone, fmt.Errorf("unknown federation access level %q (want none, view, message, operate or admin)", raw)
}

func (l Level) MarshalJSON() ([]byte, error) { return json.Marshal(l.String()) }
func (l *Level) UnmarshalJSON(b []byte) error {
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	parsed, err := ParseLevel(raw)
	if err != nil {
		return err
	}
	*l = parsed
	return nil
}

// AncestorsSubject matches any host above this one in the federation tree:
// its parent, its parent's parent, and so on.
const AncestorsSubject = "ancestors"

// AccessRule grants Level to the hosts matched by From: a host-ID glob
// (path.Match syntax, e.g. "laptop-*"), "*", or AncestorsSubject.
type AccessRule struct {
	From  string `json:"from"`
	Level Level  `json:"level"`
}

// Policy is the host-to-host access policy a daemon applies to commands it
// executes for remote hosts. The first matching rule wins; after the
// configured rules come the implicit defaults: ancestors: admin, direct
// children: directory, and *: none. An accepted parent controls its subtree,
// while control from anywhere else is opt-in.
type Policy []AccessRule

// Validate rejects rules that could never match or would be misread.
func (p Policy) Validate() error {
	for i, rule := range p {
		if strings.TrimSpace(rule.From) == "" {
			return fmt.Errorf("federation access rule %d: from is required", i+1)
		}
		if rule.Level == LevelDirectory {
			return fmt.Errorf("federation access rule %d: directory is the built-in default for this host's children and cannot be set; remove the rule, or use none to turn it off", i+1)
		}
		if rule.From == AncestorsSubject || rule.From == "*" {
			continue
		}
		if _, err := path.Match(rule.From, ""); err != nil {
			return fmt.Errorf("federation access rule %d: invalid pattern %q: %w", i+1, rule.From, err)
		}
	}
	return nil
}

// LevelFor evaluates the policy for a command or view requested by origin.
// ancestor reports whether origin is above this host in the tree; an
// unattributed request from the upstream link (an older parent) counts as one.
func (p Policy) LevelFor(origin string, ancestor bool) Level {
	if ancestor {
		return p.levelOr(origin, true, LevelAdmin)
	}
	return p.levelOr(origin, false, LevelNone)
}

// LevelForChild evaluates the policy for one of this host's direct children.
func (p Policy) LevelForChild(childID string) Level {
	return p.levelOr(childID, false, LevelDirectory)
}

func (p Policy) levelOr(origin string, ancestor bool, fallback Level) Level {
	for _, rule := range p {
		if rule.matches(origin, ancestor) {
			return rule.Level
		}
	}
	return fallback
}

func (r AccessRule) matches(origin string, ancestor bool) bool {
	switch r.From {
	case AncestorsSubject:
		return ancestor
	case "*":
		return true
	}
	if origin == "" {
		return false
	}
	ok, err := path.Match(r.From, origin)
	return err == nil && ok
}

// commandLevels classifies browser-protocol commands. The tunnel carries them
// opaquely, so this table is the one place federation understands them. A
// type missing here requires LevelAdmin: a new command stays denied to
// restricted hosts until someone decides what it is.
var commandLevels = map[string]Level{
	"list_hosts":                LevelView,
	"subscribe":                 LevelView,
	"unsubscribe":               LevelView,
	"list_agents":               LevelView,
	"list_dirs":                 LevelView,
	"list_workspace_entries":    LevelView,
	"list_automation":           LevelView,
	"list_git_refs":             LevelView,
	"list_agent_catalog":        LevelView,
	"list_sessions":             LevelView,
	"search_sessions":           LevelView,
	"cancel_search":             LevelView,
	"history_status":            LevelView,
	"embedding_status":          LevelView,
	"inference_settings":        LevelView,
	"inference_usage":           LevelView,
	"list_system_notifications": LevelView,
	"list_attention":            LevelView,
	"list_agent_distributions":  LevelView,
	"get_spawn_options":         LevelView,
	"list_snapshots":            LevelView,
	"list_profiles":             LevelView,
	"new_repo_session_targets":  LevelView,
	"render_message_audio":      LevelView,
	"get_asset":                 LevelView,
	"list_artifacts":            LevelView,
	"list_artifact_revisions":   LevelView,
	"get_artifact_revision":     LevelView,
	"has_upload_directory":      LevelView,
	"get_close_preview":         LevelView,
	"get_diff":                  LevelView,
	"get_messaging_state":       LevelView,
	"list_agent_links":          LevelView,
	"find_message_session":      LevelView,
	"session_lineage":           LevelView,
	"sessions_started_by":       LevelView,
	// Scripts on the other host follow sessions here: the log of what sessions,
	// cards and scripts did, a turn, and the open cards (docs/federation.md).
	// They show no more than the transcripts and lists above.
	"read_events":        LevelView,
	"read_turn":          LevelView,
	"read_attention":     LevelView,
	"list_paddlers":      LevelView,
	"list_orchestration": LevelView,
	"paddler_files":      LevelView,
	"paddler_history":    LevelView,
	"paddler_details":    LevelView,
	"quick_send_states":  LevelView,
	// A pinned dashboard reads as its paddler, own private collections
	// included: no more than its transcripts and memory already show.
	"dashboard_read": LevelView,

	"agent_directory":       LevelMessage,
	"agent_message_deliver": LevelMessage,
	"agent_link_request":    LevelMessage,
	// Pull fallback: a host that cannot push responses to a requester holds
	// them until the requester fetches (and acknowledges) them.
	"agent_message_pull":     LevelMessage,
	"agent_message_pull_ack": LevelMessage,

	"set_agent_link":       LevelOperate,
	"delete_agent_link":    LevelOperate,
	"delete_session_link":  LevelOperate,
	"set_agent_listed":     LevelOperate,
	"set_messaging_paused": LevelOperate,
	// An introduction is set_agent_link for two hosts without a link of their
	// own. Every other command about invites is left at the admin default.
	"introduction_create": LevelOperate,
	"introduction_accept": LevelOperate,
	// A direct parent or child asks to move its link here to Iroh. Without
	// admin access it only raises a question for this host's user.
	"host_move_offer":  LevelMessage,
	"host_move_cancel": LevelMessage,

	// Pausing, resuming, or re-registering a scheduled script from its own
	// frontmatter changes when existing code runs, not what it may do.
	// Unregistering it is left at the admin default.
	"set_automation_enabled": LevelOperate,
	"sync_automation_job":    LevelOperate,
	"run_automation_job":     LevelOperate,
	// Cancelling a paddler's timer or standing intent only takes a wake away.
	// Approving, resuming or deleting triggers (trigger_resolve,
	// trigger_action) is left at the admin default.
	"timer_cancel":  LevelOperate,
	"intent_cancel": LevelOperate,

	"refresh_history":           LevelOperate,
	"enter_terminal":            LevelOperate,
	"leave_terminal":            LevelOperate,
	"shell_open":                LevelOperate,
	"auth_terminal":             LevelOperate,
	"shell_input":               LevelOperate,
	"shell_resize":              LevelOperate,
	"shell_close":               LevelOperate,
	"prompt":                    LevelOperate,
	"steer":                     LevelOperate,
	"aside":                     LevelOperate,
	"remove_queued_prompt":      LevelOperate,
	"clear_prompt_queue":        LevelOperate,
	"interrupt_and_clear_queue": LevelOperate,
	"input":                     LevelOperate,
	"resize":                    LevelOperate,
	"permission_response":       LevelOperate,
	"elicitation_response":      LevelOperate,
	"attention_update":          LevelOperate,
	// A script or paddler there takes a finished turn's card out of the rail
	// here, with an undo.
	"mark_turn_handled":       LevelOperate,
	"resolve_secret":          LevelOperate,
	"interrupt":               LevelOperate,
	"subagent_send_to_parent": LevelOperate,
	"set_mode":                LevelOperate,
	"set_config_option":       LevelOperate,
	"capture_snapshot":        LevelOperate,
	"reorder_session":         LevelOperate,
	"rename_agent":            LevelOperate,
	"resolve_name_suggestion": LevelOperate,
	"generate_agent_name":     LevelOperate,
	"mark_session_read":       LevelView,
	"set_audio_enabled":       LevelOperate,
	"set_audio_focus":         LevelOperate,
	"set_audio_position":      LevelOperate,
	"save_upload":             LevelOperate,
	"put_asset":               LevelOperate,
	"browser_control":         LevelOperate,
	"grab":                    LevelOperate,
	"release":                 LevelOperate,
	"restart_browser":         LevelOperate,
	"set_browser_window":      LevelOperate,
	"restart_harness":         LevelOperate,
	"browser_input":           LevelOperate,
	"browser_dialog":          LevelOperate,
	"browser_pages":           LevelView,
	"browser_select_page":     LevelView,
	"browser_new_page":        LevelOperate,
	"browser_close_page":      LevelOperate,
	"add_annotation":          LevelOperate,
	"update_annotation":       LevelOperate,
	"delete_annotation":       LevelOperate,
	"clear_annotations":       LevelOperate,
	// A user message to a paddler: like a prompt, it drives what exists.
	"quick_send": LevelOperate,
	// With settings of its own it starts a session, permission mode included.
	"quick_send_launch": LevelAdmin,
	// A chunk of a file attached to such a quick send.
	"quick_send_upload": LevelOperate,
	// A scheduled script on another host waking a paddler here: like a quick
	// send, it drives an existing paddler.
	"paddler_script_report": LevelOperate,
	// Dismissing failed inbox items only changes what the badge counts.
	"paddler_inbox_dismiss": LevelOperate,
	// Revoking a file grant only narrows what the paddler may touch.
	"paddler_file_grant_revoke": LevelOperate,
	// A pinned dashboard changing its own paddler's collection documents.
	"dashboard_write": LevelOperate,
	// Starting a new session, like spawn_new_paddler_session.
	"dashboard_spawn": LevelAdmin,

	// Inference (docs/inference.md) needs no level: each shared model's own
	// shareWith list decides who may use it, so lending a GPU does not also
	// grant reading transcripts.
	"list_inference_models": LevelNone,
	"inference_embed":       LevelNone,
	"inference_chat":        LevelNone,
	"inference_decide":      LevelNone,

	"paddler_create":   LevelAdmin,
	"paddler_register": LevelAdmin,
	"paddler_action":   LevelAdmin,
	"paddler_rename":   LevelAdmin,
	// Like reorder_session: only the order the rail lists paddlers in.
	"paddler_reorder":          LevelOperate,
	"paddler_update":           LevelAdmin,
	"paddler_settings":         LevelAdmin,
	"paddler_revert":           LevelAdmin,
	"paddler_promote":          LevelAdmin,
	"paddler_proposal_resolve": LevelAdmin,
	"telegram_admin":           LevelAdmin,
	"people_admin":             LevelAdmin,
	"invite_create":            LevelAdmin,
	"invite_check":             LevelAdmin,
	"invite_redeem":            LevelAdmin,
	"invite_list":              LevelAdmin,
	"invite_revoke":            LevelAdmin,
	"hold_message":             LevelAdmin,
	"held_messages":            LevelAdmin,
	"held_remove":              LevelAdmin,
	"held_resume":              LevelAdmin,
	"host_pair_create":         LevelAdmin,
	"host_pair_check":          LevelAdmin,
	"host_pair_redeem":         LevelAdmin,
	"host_pair_confirm":        LevelAdmin,
	"host_links":               LevelAdmin,
	"host_link_access":         LevelAdmin,
	"host_link_unpair":         LevelAdmin,
	"host_move":                LevelAdmin,
	"host_remove":              LevelAdmin,
	"relay_settings":           LevelAdmin,
	"dashboard_access":         LevelAdmin,
}

// accessDeniedMarker is part of the error text authorize produces. The
// denial crosses the tunnel as a plain string, so a caller recognizes it by
// this marker (see IsAccessDenied).
const accessDeniedMarker = "may not "

// IsAccessDenied reports whether err is a remote host's access-policy denial,
// as opposed to a transport failure. A denial will not clear up by retrying.
func IsAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "federation: ") && strings.Contains(msg, accessDeniedMarker) && strings.Contains(msg, "(needs ")
}

// CanMessage reports whether a host holding l may use the agent-messaging
// commands. View does not include them; directory grants only them.
func (l Level) CanMessage() bool { return l == LevelDirectory || l >= LevelMessage }

// Allows reports whether a host holding l may run a command type.
func (l Level) Allows(commandType string) bool {
	need := CommandLevel(commandType)
	if need == LevelMessage {
		return l.CanMessage()
	}
	return l >= need
}

// CommandLevel is the level a browser-protocol command type requires.
func CommandLevel(commandType string) Level {
	if level, ok := commandLevels[commandType]; ok {
		return level
	}
	return LevelAdmin
}

type originKey struct{}

// WithOrigin attributes a routed command to the host that originated it. A
// relaying daemon sets this so the next hop, and ultimately the target, can
// apply its policy to the real requester rather than to the relay.
func WithOrigin(ctx context.Context, origin string) context.Context {
	if origin == "" {
		return ctx
	}
	return context.WithValue(ctx, originKey{}, origin)
}

// OriginFrom returns the origin set by WithOrigin, or "".
func OriginFrom(ctx context.Context) string {
	origin, _ := ctx.Value(originKey{}).(string)
	return origin
}

// OriginField is the private browser-envelope field a daemon uses to carry a
// relayed command's origin through its own loopback socket into wsserver.
// Only a holder of the daemon's browser token can set it, and that holder
// already has every right the daemon has.
const OriginField = "federationOrigin"

// envelopeType extracts a command's "t" and the next-hop "hostId".
func envelopeRoute(payload json.RawMessage) (commandType, hostID string) {
	var envelope struct {
		T      string `json:"t"`
		HostID string `json:"hostId"`
	}
	_ = json.Unmarshal(payload, &envelope)
	return envelope.T, envelope.HostID
}

// withEnvelopeField returns payload with one top-level field set (or removed
// when value is nil).
func withEnvelopeField(payload json.RawMessage, key string, value any) (json.RawMessage, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, err
	}
	if value == nil {
		delete(envelope, key)
	} else {
		b, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		envelope[key] = b
	}
	return json.Marshal(envelope)
}
