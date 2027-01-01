package wsserver

import (
	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/mcpauth"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/semantic"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/workspace"
)

// A reply that reports an error lacks the data fields.

// Sessions and hosts.

type agentsMessage struct {
	reply
	// Local sessions are registry.Summary; those of other hosts are theirs,
	// as received, with namespaced IDs and the host's ID and name.
	Agents []any `json:"agents" ts:"SessionSummary[]"`
}

func (agentsMessage) MessageType() string { return "agents" }

type hostsMessage struct {
	reply
	Hosts []federation.Host `json:"hosts" ts:"nonnull"`
}

func (hostsMessage) MessageType() string { return "hosts" }

type hostMetricsMessage struct {
	reply
	Metrics []store.HostMetric `json:"metrics" ts:"nonnull"`
}

func (hostMetricsMessage) MessageType() string { return "host_metrics" }

// noticeMessage is something this browser's user should know now; not kept.
type noticeMessage struct {
	message
	Text string `json:"text"`
}

func (noticeMessage) MessageType() string { return "notice" }

type attentionFeedMessage struct {
	reply
	Items []attention.Item `json:"items" ts:"nonnull"`
}

func (attentionFeedMessage) MessageType() string { return "attention_feed" }

// systemNotificationsMessage is for a parent host and for clients older than
// attention_feed.
type systemNotificationsMessage struct {
	reply
	Notifications []notifications.Notification `json:"notifications" ts:"nonnull"`
}

func (systemNotificationsMessage) MessageType() string { return "system_notifications" }

type agentDistributionsMessage struct {
	reply
	Adapters []runtimeinstall.AdapterStatus `json:"adapters,omitzero"`
	// Agent profile (ID or name) spawned to rebase a tracked fork; absent on
	// older daemons.
	RebaseProfile *string `json:"rebaseProfile,omitempty"`
	Error         string  `json:"error,omitempty"`
}

func (agentDistributionsMessage) MessageType() string { return "agent_distributions" }

type mcpServersMessage struct {
	reply
	Servers []mcpauth.Status `json:"servers,omitzero"`
	Error   string           `json:"error,omitempty"`
}

func (mcpServersMessage) MessageType() string { return "mcp_servers" }

type mcpAuthURLMessage struct {
	reply
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`
}

func (mcpAuthURLMessage) MessageType() string { return "mcp_auth_url" }

type inferenceSettingsMessage struct {
	reply
	Settings any `json:"settings" ts:"InferenceSettings"`
}

func (inferenceSettingsMessage) MessageType() string { return "inference_settings" }

type inferenceUsageMessage struct {
	reply
	Usage store.InferenceUsage `json:"usage"`
}

func (inferenceUsageMessage) MessageType() string { return "inference_usage" }

// Starting and resuming sessions.

type spawnProgressMessage struct {
	reply
	Phase string `json:"phase"`
}

func (spawnProgressMessage) MessageType() string { return "spawn_progress" }

type spawnOptionsMessage struct {
	reply
	Options *registry.SpawnOptions `json:"options,omitempty"`
	Error   string                 `json:"error,omitempty"`
}

func (spawnOptionsMessage) MessageType() string { return "spawn_options" }

type agentCatalogMessage struct {
	reply
	Catalog registry.Catalog `json:"catalog"`
}

func (agentCatalogMessage) MessageType() string { return "agent_catalog" }

type dirsMessage struct {
	reply
	Dirs []workspace.RepoInfo `json:"dirs" ts:"nonnull"`
	// A newer list follows as a broadcast.
	Refreshing bool `json:"refreshing,omitempty"`
}

func (dirsMessage) MessageType() string { return "dirs" }

type gitRefsMessage struct {
	reply
	Refs  []workspace.GitRefInfo `json:"refs,omitzero"`
	Error string                 `json:"error,omitempty"`
}

func (gitRefsMessage) MessageType() string { return "git_refs" }

type workspaceEntriesMessage struct {
	reply
	Entries []registry.WorkspaceEntry `json:"entries,omitzero"`
	Error   string                    `json:"error,omitempty"`
}

func (workspaceEntriesMessage) MessageType() string { return "workspace_entries" }

// profilesMessage has recentByProject if it covers all projects, as the
// broadcast after a change does, or else project and recent.
type profilesMessage struct {
	reply
	Profiles        []store.Profile     `json:"profiles,omitzero"`
	Recent          []string            `json:"recent,omitzero"`
	Project         *string             `json:"project,omitempty"`
	RecentByProject map[string][]string `json:"recentByProject,omitzero"`
	Error           string              `json:"error,omitempty"`
}

func (profilesMessage) MessageType() string { return "profiles" }

type newRepoSessionTargetsMessage struct {
	reply
	*newRepoSessionTargets
	Error string `json:"error,omitempty"`
}

func (newRepoSessionTargetsMessage) MessageType() string { return "new_repo_session_targets" }

type browserSnapshotsMessage struct {
	reply
	Snapshots []store.BrowserSnapshot `json:"snapshots,omitzero"`
	Captured  *store.BrowserSnapshot  `json:"captured,omitempty"`
	Error     string                  `json:"error,omitempty"`
}

func (browserSnapshotsMessage) MessageType() string { return "snapshots" }

type sessionsMessage struct {
	reply
	Catalog registry.ResumeCatalog `json:"catalog"`
}

func (sessionsMessage) MessageType() string { return "sessions" }

type sessionSearchMessage struct {
	reply
	Query   *string                        `json:"query,omitempty"`
	Results []registry.SessionSearchResult `json:"results,omitzero"`
	// A textOnly search left out a semantic one.
	SemanticPending bool   `json:"semanticPending,omitempty"`
	Error           string `json:"error,omitempty"`
}

func (sessionSearchMessage) MessageType() string { return "session_search" }

// historyUpdatedMessage: a host's history index changed (sessions imported or
// purged); an open Resume palette re-lists.
type historyUpdatedMessage struct {
	message
	Agent string `json:"agent"`
}

func (historyUpdatedMessage) MessageType() string { return "history_updated" }

type historyRefreshMessage struct {
	reply
	Agent     string `json:"agent"`
	Reindex   bool   `json:"reindex"`
	Scheduled bool   `json:"scheduled"`
}

func (historyRefreshMessage) MessageType() string { return "history_refresh" }

type historyStatusMessage struct {
	reply
	Agents []historyimport.AgentStatus `json:"agents,omitzero"`
	Error  string                      `json:"error,omitempty"`
}

func (historyStatusMessage) MessageType() string { return "history_status" }

type embeddingStatusMessage struct {
	reply
	Status embeddingStatus `json:"status"`
}

func (embeddingStatusMessage) MessageType() string { return "embedding_status" }

// embeddingStatus is the progress of a host's semantic-search embedding
// backfill.
type embeddingStatus struct {
	// 'disabled' when the host has semantic search off.
	State string `json:"state" ts:"'disabled' | 'idle' | 'indexing' | 'waiting'"`
	*semantic.Status
}

type sessionLineageMessage struct {
	reply
	sessionRef
	Lineage store.SessionLineage `json:"lineage"`
}

func (sessionLineageMessage) MessageType() string { return "session_lineage" }

type sessionsStartedMessage struct {
	reply
	Started []store.StartedSession `json:"started" ts:"nonnull"`
}

func (sessionsStartedMessage) MessageType() string { return "sessions_started" }

// Closing and cleaning up.

type closePreviewMessage struct {
	reply
	Preview *workspace.ClosePreview `json:"preview,omitempty"`
	Error   string                  `json:"error,omitempty"`
}

func (closePreviewMessage) MessageType() string { return "close_preview" }

type diffMessage struct {
	reply
	Diff  *workspace.Diff `json:"diff,omitempty"`
	Error string          `json:"error,omitempty"`
}

func (diffMessage) MessageType() string { return "diff" }

type cleanupListMessage struct {
	reply
	Report *registry.CleanupReport `json:"report,omitempty"`
	Error  string                  `json:"error,omitempty"`
}

func (cleanupListMessage) MessageType() string { return "cleanup_list" }

type cleanupDiskUsageMessage struct {
	reply
	Path  string              `json:"path" ts:"optional"`
	Usage *registry.DiskUsage `json:"usage,omitempty"`
	Error string              `json:"error,omitempty"`
}

func (cleanupDiskUsageMessage) MessageType() string { return "cleanup_disk_usage" }

// Artifacts.

type artifactsMessage struct {
	reply
	ArtifactID string            `json:"artifactId,omitempty"`
	Artifacts  []galleryArtifact `json:"artifacts,omitzero"`
	Error      string            `json:"error,omitempty"`
}

func (artifactsMessage) MessageType() string { return "artifacts" }

// galleryArtifact is an artifact's latest event and the session that published
// it. sessionId is local to the host that answered list_artifacts.
type galleryArtifact struct {
	SessionID   string        `json:"sessionId"`
	SessionName string        `json:"sessionName"`
	Artifact    artifactEvent `json:"artifact" ts:"Extract<SessionEvent, { kind: 'artifact' }>"`
}

type artifactEvent struct {
	Kind string `json:"kind"`
	artifacts.Revision
}

type artifactRevisionsMessage struct {
	reply
	ArtifactID string `json:"artifactId,omitempty"`
	// Newest first. sessionId is local to the host that owns the artifact. Only
	// old transcript events lack the fields that ArtifactRevision has optional.
	Revisions []artifacts.Revision `json:"revisions,omitzero" ts:"(ArtifactRevision & Required<Pick<ArtifactRevision, 'revision' | 'revisionNumber' | 'contentSha256' | 'sessionId'>>)[]"`
	Error     string               `json:"error,omitempty"`
}

func (artifactRevisionsMessage) MessageType() string { return "artifact_revisions" }

// Automation and orchestration.

type automationMessage struct {
	reply
	Jobs  []automationJobView `json:"jobs,omitzero"`
	Runs  []automationRunView `json:"runs,omitzero"`
	Error string              `json:"error,omitempty"`
}

func (automationMessage) MessageType() string { return "automation" }

// orchestrationMessage is the reply to list_orchestration, or the daemon's
// broadcast after a change.
type orchestrationMessage struct {
	reply
	Triggers  []orchestration.TriggerView  `json:"triggers" ts:"nonnull"`
	Timers    []orchestration.TimerView    `json:"timers" ts:"nonnull"`
	Intents   []orchestration.IntentView   `json:"intents" ts:"nonnull"`
	Schedules []orchestration.ScheduleView `json:"schedules" ts:"optional,nonnull"`
}

func (orchestrationMessage) MessageType() string { return "orchestration" }

func newOrchestrationMessage(s orchestration.Snapshot) orchestrationMessage {
	return orchestrationMessage{Triggers: s.Triggers, Timers: s.Timers, Intents: s.Intents, Schedules: s.Schedules}
}

type collectionsMessage struct {
	reply
	orchestration.CollectionsPage
}

func (collectionsMessage) MessageType() string { return "collections" }

// Paddlers.

// paddlersMessage is the reply to list_paddlers, or a host's broadcast after a
// change.
type paddlersMessage struct {
	reply
	Paddlers  []paddler.View      `json:"paddlers" ts:"nonnull"`
	Available []paddler.Available `json:"available" ts:"nonnull"`
	Proposals []paddler.Proposal  `json:"proposals" ts:"nonnull"`
}

func (paddlersMessage) MessageType() string { return "paddlers" }

func newPaddlersMessage(r paddler.Roster) paddlersMessage {
	return paddlersMessage{Paddlers: r.Paddlers, Available: r.Available, Proposals: r.Proposals}
}

type paddlerFilesMessage struct {
	reply
	paddler.Files
}

func (paddlerFilesMessage) MessageType() string { return "paddler_files" }

type paddlerHistoryMessage struct {
	reply
	Slug    string           `json:"slug"`
	Commits []paddler.Commit `json:"commits" ts:"nonnull"`
}

func (paddlerHistoryMessage) MessageType() string { return "paddler_history" }

type paddlerDetailsMessage struct {
	reply
	paddler.Details
}

func (paddlerDetailsMessage) MessageType() string { return "paddler_details" }

type telegramAdminMessage struct {
	reply
	*telegram.AdminResult
	Error string `json:"error,omitempty"`
}

func (telegramAdminMessage) MessageType() string { return "telegram_admin" }

type peopleAdminMessage struct {
	reply
	People []messaging.PersonInfo `json:"people" ts:"optional,nonnull"`
}

func (peopleAdminMessage) MessageType() string { return "people_admin" }

// Dashboards.

type dashboardReadResultMessage struct {
	reply
	// The shape depends on the read's op; null if it failed.
	Result *any   `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (dashboardReadResultMessage) MessageType() string { return "dashboard_read_result" }

type dashboardWriteResultMessage struct {
	reply
	// The shape depends on the write's op; null if it failed.
	Result *any   `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (dashboardWriteResultMessage) MessageType() string { return "dashboard_write_result" }

type dashboardAccessMessage struct {
	reply
	Access orchestration.DashboardAccess `json:"access"`
}

func (dashboardAccessMessage) MessageType() string { return "dashboard_access" }

// dashboardChangedMessage tells dashboard views to refresh.
type dashboardChangedMessage struct{ message }

func (dashboardChangedMessage) MessageType() string { return "dashboard_changed" }

type dashboardSpawnProgressMessage struct {
	reply
	Phase     string `json:"phase" ts:"'creating_session' | 'submitting_prompt' | 'prompt_queued'"`
	ElapsedMs int64  `json:"elapsedMs"`
	// Whether the dashboard has started a session since the daemon started.
	Launch string `json:"launch" ts:"'cold' | 'warm'"`
}

func (dashboardSpawnProgressMessage) MessageType() string { return "dashboard_spawn_progress" }

// Agent messaging.

// agentLinksMessage has the agents that may message a session.
type agentLinksMessage struct {
	reply
	sessionRef
	// The address the agent sends as: its paddler's when it speaks for one,
	// else its own.
	Endpoint messaging.Address `json:"endpoint" ts:"optional"`
	Links    []messaging.Link  `json:"links" ts:"nonnull"`
	Listed   bool              `json:"listed"`
	Card     string            `json:"card" ts:"optional"`
}

func (agentLinksMessage) MessageType() string { return "agent_links" }

func newAgentLinksMessage(v messaging.LinksView) agentLinksMessage {
	return agentLinksMessage{sessionRef: sessionRef{v.SessionID}, Endpoint: v.Endpoint, Links: v.Links, Listed: v.Listed, Card: v.Card}
}

// messagingStateMessage says whether the host's agent messaging is paused.
// Browsers key host state by their own route ID, which a relaying parent stamps
// on the way through; a message without hostId is this daemon's own.
type messagingStateMessage struct {
	reply
	Paused bool `json:"paused"`
}

func (messagingStateMessage) MessageType() string { return "messaging_state" }

// Quick send and held messages.

// quickSendPrefsMessage has the user's quick-send targets on the daemon they
// browse. One with a hostId is a federated host's, which a browser ignores.
type quickSendPrefsMessage struct {
	reply
	store.QuickSendPrefs
}

func (quickSendPrefsMessage) MessageType() string { return "quick_send_prefs" }

// quickSendStatusMessage reports what became of a quick-send item.
type quickSendStatusMessage struct {
	message
	ID   string `json:"id"`
	Slug string `json:"slug"`
	// done | failed | retry | paused | discarded.
	Outcome string `json:"outcome"`
}

func (quickSendStatusMessage) MessageType() string { return "quick_send_status" }

type quickSendStatesMessage struct {
	reply
	// Inbox state per known ID; IDs the host has no item for are absent.
	States map[string]string `json:"states" ts:"optional,nonnull"`
}

func (quickSendStatesMessage) MessageType() string { return "quick_send_states" }

//wire:tags hold_message held_resume
type heldMessage struct {
	T string `json:"-"`
	reply
	OK   bool      `json:"ok" ts:"true"`
	Held held.Info `json:"held"`
}

func (m heldMessage) MessageType() string { return m.T }

type heldListMessage struct {
	reply
	OK       bool        `json:"ok" ts:"true"`
	Messages []held.Info `json:"messages" ts:"optional,nonnull"`
}

func (heldListMessage) MessageType() string { return "held_messages" }

type heldRemoveMessage struct {
	reply
	OK bool `json:"ok" ts:"true"`
}

func (heldRemoveMessage) MessageType() string { return "held_remove" }

// Invites and host links.

// invitesChangedMessage: a host's invites, links, their connections or the
// messages waiting for them changed; an open view re-lists.
type invitesChangedMessage struct{ message }

func (invitesChangedMessage) MessageType() string { return "invites_changed" }

// inviteCreateMessage has a phrase if the command asked for one, else a
// ticket. Either is a credential, shown once.
type inviteCreateMessage struct {
	reply
	Ticket string       `json:"ticket,omitempty"`
	Phrase string       `json:"phrase,omitempty"`
	Invite invites.Info `json:"invite"`
}

func (inviteCreateMessage) MessageType() string { return "invite_create" }

type inviteCheckMessage struct {
	reply
	Preview invites.Preview `json:"preview"`
}

func (inviteCheckMessage) MessageType() string { return "invite_check" }

//wire:tags invite_redeem invite_revoke
type inviteMessage struct {
	T string `json:"-"`
	reply
	Invite invites.Info `json:"invite"`
}

func (m inviteMessage) MessageType() string { return m.T }

type inviteListMessage struct {
	reply
	Invites []invites.Info `json:"invites" ts:"optional,nonnull"`
}

func (inviteListMessage) MessageType() string { return "invite_list" }

type relaySettingsMessage struct {
	reply
	Relays invites.Relays `json:"relays"`
}

func (relaySettingsMessage) MessageType() string { return "relay_settings" }

// hostPairCreateMessage is inviteCreateMessage for a host link.
type hostPairCreateMessage struct {
	reply
	Ticket string               `json:"ticket,omitempty"`
	Phrase string               `json:"phrase,omitempty"`
	Link   invites.HostLinkInfo `json:"link"`
}

func (hostPairCreateMessage) MessageType() string { return "host_pair_create" }

type hostPairCheckMessage struct {
	reply
	Preview invites.HostPreview `json:"preview"`
}

func (hostPairCheckMessage) MessageType() string { return "host_pair_check" }

//wire:tags host_pair_redeem host_pair_confirm host_link_access host_link_unpair host_move
type hostLinkMessage struct {
	T string `json:"-"`
	reply
	Link invites.HostLinkInfo `json:"link"`
}

func (m hostLinkMessage) MessageType() string { return m.T }

type hostLinksMessage struct {
	reply
	Links     []invites.HostLinkInfo `json:"links" ts:"optional,nonnull"`
	TreeLinks []federation.TreeLink  `json:"treeLinks" ts:"optional,nonnull"`
}

func (hostLinksMessage) MessageType() string { return "host_links" }

type hostRemoveMessage struct {
	reply
	PeerHost string `json:"peerHost"`
}

func (hostRemoveMessage) MessageType() string { return "host_remove" }
