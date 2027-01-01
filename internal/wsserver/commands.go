package wsserver

import (
	"encoding/json"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
)

// The commands the browser sends, each with the fields it may carry. The UI's
// ClientMsg type is generated from them (see internal/wire), and the generator
// checks every field against clientMessage, which still decodes them all.
// Commands that only other hosts send are not listed.

// What a subscription can select.
//
//ts:name Channel
const (
	channelTranscript = "transcript"
	channelPTY        = "pty"
	channelTerminals  = "terminals"
	channelBrowser    = "browser"
	channelStatus     = "status"
)

// anyCommand is part of every command. A reply repeats corrId.
type anyCommand struct {
	CorrID string `json:"corrId,omitempty"`
}

// Runs on the host hostId names; without it, on this one. hostId means the
// same in every command below that has one.
//
//wire:command list_agent_distributions list_snapshots new_repo_session_targets list_paddlers held_messages host_links list_orchestration list_dirs list_agent_catalog list_sessions embedding_status inference_settings get_messaging_state
type hostCommand struct {
	HostID string `json:"hostId,omitempty"`
	anyCommand
}

//wire:command list_attention list_mcp_servers get_quick_send list_agents list_hosts
type plainCommand struct {
	anyCommand
}

// The session may belong to another host, which the daemon works out.
//
//wire:command clear_prompt_queue clear_annotations interrupt_and_clear_queue interrupt generate_agent_name get_close_preview get_diff merge_back restart_harness leave_terminal shell_close
type sessionCommand struct {
	SessionID string `json:"sessionId"`
	anyCommand
}

//wire:command paddler_promote session_lineage list_agent_links
type hostSessionCommand struct {
	SessionID string `json:"sessionId"`
	hostCommand
}

//wire:command paddler_files paddler_history paddler_details
type paddlerCommand struct {
	Slug string `json:"slug"`
	hostCommand
}

//wire:command held_remove timer_cancel intent_cancel
type hostItemCommand struct {
	ID string `json:"id"`
	hostCommand
}

//wire:command begin_mcp_auth
type beginMCPAuthCommand struct {
	ID string `json:"id"`
	// Origin is where the sign-in returns to.
	Origin string `json:"origin"`
	anyCommand
}

//wire:command sign_out_mcp_server recheck_mcp_server delete_snapshot
type itemCommand struct {
	ID string `json:"id"`
	anyCommand
}

//wire:command ping
type pingCommand struct {
	CorrID string `json:"corrId"`
}

//wire:command client_diag
type clientDiagCommand struct {
	Diag clientDiag `json:"diag"`
}

// Session streams.

//wire:command subscribe
type subscribeCommand struct {
	SessionID   string   `json:"sessionId"`
	Channels    []string `json:"channels,omitempty" ts:"Channel[]"`
	SinceSeq    int64    `json:"sinceSeq,omitempty"`
	PagedReplay bool     `json:"pagedReplay,omitempty"`
	BrowserID   string   `json:"browserId,omitempty"`
	Surface     string   `json:"surface,omitempty" ts:"'display'"`
	// TranscriptTail asks for a light snapshot with this many recent events.
	TranscriptTail int `json:"transcriptTail,omitempty"`
	// StateSnapshot asks for a snapshot of the state only.
	StateSnapshot bool `json:"stateSnapshot,omitempty"`
	anyCommand
}

//wire:command unsubscribe
type unsubscribeCommand struct {
	SessionID string   `json:"sessionId"`
	Channels  []string `json:"channels,omitempty" ts:"Channel[]"`
	anyCommand
}

// Prompts.

//wire:command prompt
type promptCommand struct {
	SessionID string                     `json:"sessionId"`
	RequestID string                     `json:"requestId,omitempty"`
	Text      string                     `json:"text,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	anyCommand
}

//wire:command steer
type steerCommand struct {
	SessionID string                     `json:"sessionId"`
	RequestID string                     `json:"requestId,omitempty"`
	Text      string                     `json:"text,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	// IncludeQueue appends the session's queued prompts.
	IncludeQueue bool `json:"includeQueue,omitempty"`
	anyCommand
}

//wire:command aside
type asideCommand struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId,omitempty"`
	Text      string `json:"text"`
	anyCommand
}

//wire:command remove_queued_prompt
type removeQueuedPromptCommand struct {
	SessionID string `json:"sessionId"`
	PromptID  string `json:"promptId"`
	anyCommand
}

// Delivers text (or, without it, the child's latest reply) from a subagent
// child session to its parent and wakes the parent.
//
//wire:command subagent_send_to_parent
type subagentSendToParentCommand struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text,omitempty"`
	anyCommand
}

//wire:command set_rate_limit_auto_continue
type setRateLimitAutoContinueCommand struct {
	SessionID string `json:"sessionId"`
	Enabled   bool   `json:"enabled"`
	Message   string `json:"message,omitempty"`
	anyCommand
}

//wire:command add_annotation
type addAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	Role      string `json:"role"`
	Quote     string `json:"quote"`
	Comment   string `json:"comment"`
	anyCommand
}

//wire:command update_annotation
type updateAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	Comment   string `json:"comment"`
	anyCommand
}

//wire:command delete_annotation
type deleteAnnotationCommand struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	anyCommand
}

//wire:command permission_response
type permissionResponseCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	OptionID  string `json:"optionId"`
	anyCommand
}

//wire:command elicitation_response
type elicitationResponseCommand struct {
	SessionID string         `json:"sessionId"`
	ReqID     string         `json:"reqId"`
	Action    string         `json:"action" ts:"'accept' | 'decline' | 'cancel'"`
	Content   map[string]any `json:"content,omitempty" ts:"Record<string, string | number | boolean | string[]>"`
	anyCommand
}

// Session settings.

//wire:command set_mode
type setModeCommand struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
	anyCommand
}

//wire:command set_config_option
type setConfigOptionCommand struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     any    `json:"value" ts:"string | boolean"`
	anyCommand
}

//wire:command set_audio_enabled
type setAudioEnabledCommand struct {
	SessionID string `json:"sessionId"`
	Enabled   bool   `json:"enabled"`
	anyCommand
}

//wire:command set_audio_focus
type setAudioFocusCommand struct {
	SessionID string `json:"sessionId"`
	Focused   bool   `json:"focused"`
	anyCommand
}

//wire:command set_audio_position
type setAudioPositionCommand struct {
	SessionID  string `json:"sessionId"`
	Seq        int64  `json:"seq"`
	PositionMs int64  `json:"positionMs"`
	anyCommand
}

//wire:command rename_agent
type renameAgentCommand struct {
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	anyCommand
}

// Accepts (renames to) or dismisses an agent's pending auto-title suggestion.
//
//wire:command resolve_name_suggestion
type resolveNameSuggestionCommand struct {
	SessionID string `json:"sessionId"`
	Accept    bool   `json:"accept"`
	anyCommand
}

// Acknowledges completed turns through seq on every UI (and federation parent).
//
//wire:command mark_session_read
type markSessionReadCommand struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
	anyCommand
}

//wire:command reorder_session
type reorderSessionCommand struct {
	SessionID       string `json:"sessionId"`
	TargetSessionID string `json:"targetSessionId"`
	After           bool   `json:"after"`
	anyCommand
}

// Starting and closing sessions.

//wire:command spawn_agent
type spawnAgentCommand struct {
	Spec agentadapter.Spec `json:"spec"`
	anyCommand
}

//wire:command get_spawn_options
type getSpawnOptionsCommand struct {
	Agent   string   `json:"agent"`
	Harness string   `json:"harness,omitempty"`
	ACPArgs []string `json:"acpArgs,omitempty"`
	CWD     string   `json:"cwd"`
	hostCommand
}

// Starts a new agent on a conversation-only fork of sessionId (the workspace is
// shared, not rolled back). seq anchors it to a user message; edit replaces
// that message with blocks instead of keeping its turn.
//
//wire:command fork_session
type forkSessionCommand struct {
	SessionID string                     `json:"sessionId"`
	Seq       int64                      `json:"seq,omitempty"`
	Edit      bool                       `json:"edit,omitempty"`
	Blocks    []agentadapter.PromptBlock `json:"blocks,omitempty"`
	anyCommand
}

//wire:command resume_session
type resumeSessionCommand struct {
	ExternalSessionID string `json:"externalSessionId"`
	Source            string `json:"source" ts:"'tandem' | 'acp' | 'history'"`
	Agent             string `json:"agent"`
	CWD               string `json:"cwd,omitempty"`
	hostCommand
}

//wire:command close_agent
type closeAgentCommand struct {
	SessionID        string `json:"sessionId"`
	Force            bool   `json:"force,omitempty"`
	DeleteWorktree   *bool  `json:"deleteWorktree,omitempty"`
	DeinitSubmodules bool   `json:"deinitSubmodules,omitempty"`
	anyCommand
}

//wire:command list_cleanup
type listCleanupCommand struct {
	// IdleHours is how long an open session must be idle to be listed.
	IdleHours float64 `json:"idleHours,omitempty"`
	hostCommand
}

//wire:command cleanup_disk_usage
type cleanupDiskUsageCommand struct {
	Path string `json:"path"`
	hostCommand
}

//wire:command cleanup_action
type cleanupActionCommand struct {
	Action    string `json:"action" ts:"'archive' | 'delete'"`
	SessionID string `json:"sessionId,omitempty"`
	Path      string `json:"path,omitempty"`
	// AcceptLoss is the loss digest the user confirmed.
	AcceptLoss string `json:"acceptLoss,omitempty"`
	hostCommand
}

// Notifications.

//wire:command system_notification_action
type systemNotificationActionCommand struct {
	NotificationID string `json:"notificationId"`
	Action         string `json:"action"`
	anyCommand
}

// A command from a rail card's menu.
//
//wire:command attention_update
type attentionUpdateCommand struct {
	NotificationID string `json:"notificationId"`
	Action         string `json:"action" ts:"'dismiss' | 'remind' | 'correct' | 'unhandle' | 'open'"`
	// Until is for remind, in ms since the epoch.
	Until int64 `json:"until,omitempty"`
	// Bin or Rank is for correct.
	Bin  string `json:"bin,omitempty" ts:"TurnBin"`
	Rank string `json:"rank,omitempty" ts:"'higher' | 'lower'"`
	// AttentionVersion is for open.
	AttentionVersion string `json:"attentionVersion,omitempty"`
	anyCommand
}

// Host settings.

//wire:command install_agent_distribution
type installAgentDistributionCommand struct {
	Agent   string `json:"agent"`
	Version string `json:"version"`
	hostCommand
}

// Agent profile (ID or name; "" clears it) spawned to rebase a tracked ACP fork.
//
//wire:command set_acp_fork_rebase_profile
type setACPForkRebaseProfileCommand struct {
	Profile string `json:"profile"`
	hostCommand
}

// Sets this daemon's display name for a host; "" restores the reported name.
//
//wire:command rename_host
type renameHostCommand struct {
	HostID string `json:"hostId"`
	Name   string `json:"name"`
	anyCommand
}

//wire:command list_host_metrics
type listHostMetricsCommand struct {
	SinceSeq  int64 `json:"sinceSeq,omitempty"`
	Limit     int   `json:"limit,omitempty"`
	MaxPoints int   `json:"maxPoints,omitempty"`
	hostCommand
}

//wire:command list_profiles
type listProfilesCommand struct {
	Project string `json:"project,omitempty"`
	All     bool   `json:"all,omitempty"`
	hostCommand
}

//wire:command rename_profile
type renameProfileCommand struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	anyCommand
}

//wire:command delete_profile
type deleteProfileCommand struct {
	ID      string `json:"id"`
	Project string `json:"project,omitempty"`
	anyCommand
}

//wire:command forget_profile
type forgetProfileCommand struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	hostCommand
}

// Without relays, only reads them.
//
//wire:command relay_settings
type relaySettingsCommand struct {
	Relays *config.RelayConfig `json:"relays,omitempty"`
	hostCommand
}

//wire:command inference_usage
type inferenceUsageCommand struct {
	Days    int    `json:"days" ts:"7 | 30 | 90 | 365"`
	GroupBy string `json:"groupBy" ts:"'feature' | 'session'"`
	hostCommand
}

// Files, history and search.

// Entries in a session's workspace, or (quick send) under the repository a
// paddler's sessions start in.
//
//wire:command list_workspace_entries
type listWorkspaceEntriesCommand struct {
	SessionID string `json:"sessionId,omitempty"`
	Paddler   string `json:"paddler,omitempty"`
	Path      string `json:"path"`
	hostCommand
}

//wire:command list_git_refs
type listGitRefsCommand struct {
	Repo string `json:"repo"`
	hostCommand
}

//wire:command list_artifacts
type listArtifactsCommand struct {
	Limit int `json:"limit,omitempty"`
	hostCommand
}

//wire:command list_artifact_revisions
type listArtifactRevisionsCommand struct {
	ArtifactID string `json:"artifactId"`
	hostCommand
}

//wire:command search_sessions
type searchSessionsCommand struct {
	Query   string `json:"query"`
	Limit   int    `json:"limit,omitempty"`
	MaxHits int    `json:"maxHitsPerSession,omitempty"`
	// TextOnly skips the slower semantic search.
	TextOnly bool `json:"textOnly,omitempty"`
	// SearchID names the search for cancel_search.
	SearchID string `json:"searchId,omitempty"`
	hostCommand
}

//wire:command cancel_search
type cancelSearchCommand struct {
	SearchID string `json:"searchId"`
	hostCommand
}

//wire:command refresh_history
type refreshHistoryCommand struct {
	Agent   string `json:"agent"`
	Reindex bool   `json:"reindex,omitempty"`
	anyCommand
}

//wire:command history_status
type historyStatusCommand struct {
	Agent string `json:"agent,omitempty"`
	anyCommand
}

// Script automation.

//wire:command list_automation
type listAutomationCommand struct {
	RepositoryID string `json:"repositoryId,omitempty"`
	hostCommand
}

//wire:command set_automation_enabled
type setAutomationEnabledCommand struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	hostCommand
}

//wire:command delete_automation_job sync_automation_job run_automation_job
type automationJobCommand struct {
	ID string `json:"id"`
	// ReviewToken is sync_automation_job's health.review.token.
	ReviewToken string `json:"reviewToken,omitempty"`
	hostCommand
}

// Terminals.

//wire:command input shell_input
type terminalInputCommand struct {
	SessionID string `json:"sessionId"`
	BytesB64  string `json:"bytesB64"`
	anyCommand
}

//wire:command resize shell_open shell_resize
type terminalSizeCommand struct {
	SessionID string `json:"sessionId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	anyCommand
}

//wire:command enter_terminal
type enterTerminalCommand struct {
	SessionID      string `json:"sessionId"`
	InterruptFirst bool   `json:"interrupt,omitempty"`
	anyCommand
}

// Runs the agent's terminal sign-in method in the Terminal tab (ACP auth).
//
//wire:command auth_terminal
type authTerminalCommand struct {
	SessionID string `json:"sessionId"`
	MethodID  string `json:"methodId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	anyCommand
}

// The shared browser.

//wire:command browser_control
type browserControlCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId,omitempty"`
	Action    string `json:"action" ts:"'grab' | 'release'"`
	anyCommand
}

//wire:command restart_browser
type restartBrowserCommand struct {
	SessionID  string `json:"sessionId"`
	BrowserID  string `json:"browserId,omitempty"`
	SnapshotID string `json:"snapshotId,omitempty"`
	anyCommand
}

// Which browser instance this client watches; independent of the agent's target.
//
//wire:command browser_view
type browserViewCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	Surface   string `json:"surface,omitempty" ts:"'display'"`
	anyCommand
}

//wire:command close_browser_instance
type closeBrowserInstanceCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	anyCommand
}

//wire:command browser_input
type browserInputCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Event     browser.BrowserInputEvent `json:"event"`
	anyCommand
}

//wire:command browser_pages browser_select_page browser_new_page browser_close_page
type browserPagesCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Event     browser.BrowserInputEvent `json:"event,omitzero" ts:"{ targetId: string }"`
	anyCommand
}

// Answers a JavaScript dialog; event.text is the prompt reply.
//
//wire:command browser_dialog
type browserDialogCommand struct {
	SessionID string                    `json:"sessionId"`
	BrowserID string                    `json:"browserId,omitempty"`
	Action    string                    `json:"action" ts:"'accept' | 'dismiss'"`
	Event     browser.BrowserInputEvent `json:"event" ts:"{ targetId: string; text?: string }"`
	anyCommand
}

// Moves a browser between Tandem's mirrored view and a native desktop window.
//
//wire:command set_browser_window
type setBrowserWindowCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	Window    string `json:"window" ts:"'mirrored' | 'native'"`
	anyCommand
}

// Adds (enabled) or removes a standing approval; snapshotId "" means fresh.
//
//wire:command set_browser_grant
type setBrowserGrantCommand struct {
	SessionID  string `json:"sessionId"`
	SnapshotID string `json:"snapshotId"`
	Enabled    bool   `json:"enabled"`
	anyCommand
}

//wire:command resolve_browser_instance
type resolveBrowserInstanceCommand struct {
	SessionID  string `json:"sessionId"`
	ID         string `json:"id"`
	Action     string `json:"action" ts:"'approve' | 'deny'"`
	SnapshotID string `json:"snapshotId,omitempty"`
	// Always, on approve, also pre-approves later requests from the same profile.
	Always bool `json:"always,omitempty"`
	anyCommand
}

//wire:command capture_snapshot
type captureSnapshotCommand struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId,omitempty"`
	Name      string `json:"name"`
	anyCommand
}

//wire:command dismiss_takeover
type dismissTakeoverCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	anyCommand
}

// Answers a secret_request.
//
//wire:command resolve_secret
type resolveSecretCommand struct {
	SessionID string `json:"sessionId"`
	ReqID     string `json:"reqId"`
	Action    string `json:"action" ts:"'approve' | 'deny'"`
	// Secret is the typed value, when the usage needs one.
	Secret string `json:"secret,omitempty"`
	anyCommand
}

// Paddlers.

//wire:command paddler_create
type paddlerCreateCommand struct {
	paddler.CreateRequest
	hostCommand
}

//wire:command paddler_register
type paddlerRegisterCommand struct {
	Home string `json:"home"`
	hostCommand
}

//wire:command paddler_action
type paddlerActionCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'pause' | 'resume' | 'reset_memory' | 'archive' | 'delete'"`
	hostCommand
}

//wire:command paddler_rename
type paddlerRenameCommand struct {
	Slug    string `json:"slug"`
	NewSlug string `json:"newSlug"`
	hostCommand
}

//wire:command paddler_reorder
type paddlerReorderCommand struct {
	Slug       string `json:"slug"`
	TargetSlug string `json:"targetSlug"`
	After      bool   `json:"after"`
	hostCommand
}

//wire:command paddler_update
type paddlerUpdateCommand struct {
	Slug      string  `json:"slug"`
	PaddlerMd *string `json:"paddlerMd,omitempty"`
	MemoryMd  *string `json:"memoryMd,omitempty"`
	hostCommand
}

//wire:command paddler_settings
type paddlerSettingsCommand struct {
	Slug     string           `json:"slug"`
	Settings paddler.Settings `json:"settings"`
	hostCommand
}

//wire:command paddler_revert
type paddlerRevertCommand struct {
	Slug string `json:"slug"`
	SHA  string `json:"sha"`
	hostCommand
}

//wire:command paddler_proposal_resolve
type paddlerProposalResolveCommand struct {
	ID        string  `json:"id"`
	Approve   bool    `json:"approve"`
	PaddlerMd *string `json:"paddlerMd,omitempty"`
	MemoryMd  *string `json:"memoryMd,omitempty"`
	hostCommand
}

// Without id, dismisses every failed inbox item of the paddler.
//
//wire:command paddler_inbox_dismiss
type paddlerInboxDismissCommand struct {
	Slug      string `json:"slug"`
	InboxKind string `json:"inboxKind,omitempty"`
	ID        string `json:"id,omitempty"`
	hostCommand
}

//wire:command paddler_file_grant_revoke
type paddlerFileGrantRevokeCommand struct {
	Slug string `json:"slug"`
	Path string `json:"path"`
	hostCommand
}

//wire:command telegram_admin
type telegramAdminCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'status' | 'disconnect' | 'invite_group' | 'unlink_group' | 'default_group' | 'approvals' | 'connect' | 'invite' | 'unlink'"`
	// ChatID is for unlink_group and default_group.
	ChatID       int64 `json:"chatId,omitempty"`
	GroupDefault bool  `json:"groupDefault,omitempty"`
	Approvals    bool  `json:"approvals,omitempty"`
	// BotToken is for connect.
	BotToken string `json:"botToken,omitempty"`
	// Person is for invite and unlink.
	Person string `json:"person,omitempty"`
	hostCommand
}

//wire:command people_admin
type peopleAdminCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'list' | 'add' | 'grant' | 'revoke' | 'remove'"`
	// Person is for every action but list.
	Person string `json:"person,omitempty"`
	// Name is for add.
	Name string `json:"name,omitempty"`
	hostCommand
}

//wire:command dashboard_access
type dashboardAccessCommand struct {
	Slug   string `json:"slug"`
	Action string `json:"action" ts:"'status' | 'set_level' | 'set_collection'"`
	// Person and DashboardLevel are for set_level.
	Person         string `json:"person,omitempty"`
	DashboardLevel string `json:"dashboardLevel,omitempty" ts:"'none' | 'view' | 'edit'"`
	// Paddler, Collection and Allowed are for set_collection.
	Paddler    string `json:"paddler,omitempty"`
	Collection string `json:"collection,omitempty"`
	Allowed    bool   `json:"allowed,omitempty"`
	hostCommand
}

// Dashboards. hostId routes a request to the paddler's host, which checks the
// pin and applies its federation access policy.

// dashboardRevision names the pinned artifact a request comes from.
type dashboardRevision struct {
	ArtifactID string `json:"artifactId"`
	Revision   string `json:"revision"`
}

// A dashboard reads as its pinned paddler (slug). paddler selects a collection
// owner, and does not change the authenticated reader.
//
//wire:command dashboard_read
type dashboardReadCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	Op     string `json:"op" ts:"'view' | 'list' | 'get' | 'query'"`
	// Everything but view needs the revision that asks.
	ArtifactID string          `json:"artifactId,omitempty"`
	Revision   string          `json:"revision,omitempty"`
	Paddler    string          `json:"paddler,omitempty"`
	Collection string          `json:"collection,omitempty"`
	ID         string          `json:"id,omitempty"`
	Where      json.RawMessage `json:"where,omitempty" ts:"Record<string, unknown>"`
	OrderBy    string          `json:"orderBy,omitempty"`
	Limit      int             `json:"limit,omitempty"`
	Cursor     string          `json:"cursor,omitempty"`
}

// A pinned dashboard's change to one of its own paddler's collection
// documents, mirroring collection_put / collection_patch / collection_delete.
//
//wire:command dashboard_write
type dashboardWriteCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	dashboardRevision
	Op         string `json:"op" ts:"'put' | 'patch' | 'delete'"`
	Collection string `json:"collection"`
	// ID is optional for put only.
	ID string `json:"id,omitempty"`
	// Data is for put, Merge for patch.
	Data       json.RawMessage `json:"data,omitempty" ts:"Record<string, unknown>"`
	Merge      json.RawMessage `json:"merge,omitempty" ts:"Record<string, unknown>"`
	IfRevision *int64          `json:"ifRevision,omitempty"`
}

// A user-confirmed request from a pinned dashboard to start a session of its
// paddler. text is the prompt; name optionally names the session.
//
//wire:command dashboard_spawn
type dashboardSpawnCommand struct {
	CorrID string `json:"corrId"`
	HostID string `json:"hostId,omitempty"`
	Slug   string `json:"slug"`
	dashboardRevision
	Text string `json:"text"`
	Name string `json:"name,omitempty"`
}

// Invites and messages held for them. An invite's agent is a session or a
// paddler.

type inviteAgent struct {
	SessionID string `json:"sessionId,omitempty"`
	Slug      string `json:"slug,omitempty"`
}

// inviteTerms are an invite's limits; omitted ones take their defaults.
type inviteTerms struct {
	BudgetIn    *int  `json:"budgetIn,omitempty"`
	BudgetOut   *int  `json:"budgetOut,omitempty"`
	LifetimeSec int64 `json:"lifetimeSec,omitempty"`
}

//wire:command invite_create
type inviteCreateCommand struct {
	inviteAgent
	inviteTerms
	// Phrase asks for a phrase instead of a ticket.
	Phrase bool `json:"phrase,omitempty"`
	hostCommand
}

// ticket may be a phrase.
//
//wire:command invite_check host_pair_check
type ticketCommand struct {
	Ticket string `json:"ticket"`
	hostCommand
}

//wire:command invite_redeem
type inviteRedeemCommand struct {
	// Ticket may be a phrase.
	Ticket string `json:"ticket"`
	Alias  string `json:"alias,omitempty"`
	inviteAgent
	inviteTerms
	hostCommand
}

// Without an agent, every invite of the host.
//
//wire:command invite_list
type inviteListCommand struct {
	inviteAgent
	hostCommand
}

//wire:command invite_revoke
type inviteRevokeCommand struct {
	InviteID string `json:"inviteId"`
	hostCommand
}

// id makes a repeat harmless. attachments and settings are for quick sends.
//
//wire:command hold_message
type holdMessageCommand struct {
	ID string `json:"id"`
	inviteAgent
	Text        string                     `json:"text,omitempty"`
	Blocks      []agentadapter.PromptBlock `json:"blocks,omitempty"`
	Attachments []quickSendAttachment      `json:"attachments,omitempty"`
	Settings    *paddler.Settings          `json:"settings,omitempty"`
	hostCommand
}

// Ties the mention heldToken to another invite, or retries a failed message.
//
//wire:command held_resume
type heldResumeCommand struct {
	ID        string `json:"id"`
	HeldToken string `json:"heldToken,omitempty"`
	InviteID  string `json:"inviteId,omitempty"`
	hostCommand
}

// Paired hosts.

type hostLinkTerms struct {
	// Access is what this host may do on the other one.
	Access string `json:"access" ts:"HostLinkLevel"`
	// Grants is what the other one may do here.
	Grants string `json:"grants" ts:"HostLinkLevel"`
}

//wire:command host_pair_create
type hostPairCreateCommand struct {
	hostLinkTerms
	Phrase bool `json:"phrase,omitempty"`
	hostCommand
}

//wire:command host_pair_redeem
type hostPairRedeemCommand struct {
	Ticket string `json:"ticket"`
	hostLinkTerms
	hostCommand
}

//wire:command host_pair_confirm host_link_unpair
type hostLinkCommand struct {
	HostLinkID string `json:"hostLinkId"`
	hostCommand
}

//wire:command host_link_access
type hostLinkAccessCommand struct {
	HostLinkID string `json:"hostLinkId"`
	Grants     string `json:"grants" ts:"HostLinkLevel"`
	hostCommand
}

//wire:command host_move
type hostMoveCommand struct {
	PeerHost string `json:"peerHost"`
	hostLinkTerms
	hostCommand
}

// Forgets a direct child.
//
//wire:command host_remove
type hostRemoveCommand struct {
	PeerHost string `json:"peerHost"`
	hostCommand
}

// Quick send.

//wire:command quick_send
type quickSendCommand struct {
	ID          string                `json:"id"`
	Slug        string                `json:"slug"`
	Text        string                `json:"text"`
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	hostCommand
}

// A quick_send that starts a session of its own with these settings.
//
//wire:command quick_send_launch
type quickSendLaunchCommand struct {
	ID          string                `json:"id"`
	Slug        string                `json:"slug"`
	Text        string                `json:"text"`
	Settings    paddler.Settings      `json:"settings"`
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	hostCommand
}

//wire:command quick_send_states
type quickSendStatesCommand struct {
	IDs []string `json:"ids" ts:"nonnull"`
	hostCommand
}

//wire:command set_quick_send_default quick_send_used
type quickSendTargetCommand struct {
	Target string `json:"target"`
	anyCommand
}

// Triggers and collections (docs/orchestration.md).

//wire:command trigger_resolve
type triggerResolveCommand struct {
	ID      string `json:"id"`
	Approve bool   `json:"approve"`
	// Spec replaces the proposed spec when approving (the user's edit).
	Spec *orchestration.TriggerSpec `json:"spec,omitempty" ts:"unchecked"`
	hostCommand
}

//wire:command trigger_action
type triggerActionCommand struct {
	ID     string `json:"id"`
	Action string `json:"action" ts:"'pause' | 'resume' | 'delete'"`
	hostCommand
}

//wire:command list_collections
type listCollectionsCommand struct {
	Slug       string `json:"slug"`
	Collection string `json:"collection,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	anyCommand
}

// Agent messaging (docs/agent-messaging.md). sessionId is the host-local
// recipient session; hostId routes to the host that owns it.

// The sessions on a host that session `from` (possibly on another) started.
//
//wire:command sessions_started_by
type sessionsStartedByCommand struct {
	From messaging.Address `json:"from"`
	hostCommand
}

//wire:command set_agent_link
type setAgentLinkCommand struct {
	SessionID string              `json:"sessionId"`
	Link      messaging.LinkInput `json:"link"`
	hostCommand
}

//wire:command delete_agent_link delete_session_link
type deleteAgentLinkCommand struct {
	SessionID string            `json:"sessionId"`
	From      messaging.Address `json:"from"`
	hostCommand
}

//wire:command set_agent_listed
type setAgentListedCommand struct {
	SessionID string `json:"sessionId"`
	Listed    bool   `json:"listed"`
	hostCommand
}

// Which session sent ("out") or was given ("in") a message; acks its sessionId.
//
//wire:command find_message_session
type findMessageSessionCommand struct {
	ID        string `json:"id"`
	Direction string `json:"direction" ts:"'in' | 'out'"`
	hostCommand
}

//wire:command set_messaging_paused
type setMessagingPausedCommand struct {
	Paused bool `json:"paused"`
	hostCommand
}
