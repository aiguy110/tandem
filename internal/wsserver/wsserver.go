// Package wsserver implements Tandem's authenticated, multiplexed browser
// WebSocket protocol.
package wsserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aiguy110/tandem/internal/progress"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/cron"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/eventlog"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/historyimport"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/lineage"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/session"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/voice"
	"github.com/aiguy110/tandem/internal/workspace"
	"github.com/gorilla/websocket"
)

type Backend interface {
	Get(string) *session.Session
	Spawn(context.Context, agentadapter.Spec) (*session.Session, error)
	SpawnOptions(context.Context, string, string, []string, string) (registry.SpawnOptions, error)
	Close(context.Context, string, bool, bool, bool) (bool, error)
	// SubagentIDs lists the subagent sessions below a session; they close
	// with it (docs/subagents.md).
	SubagentIDs(string) []string
	// SubagentSendToParent hands a subagent session's latest reply (or the
	// given text) to its parent agent and returns the agent's delivery.
	SubagentSendToParent(ctx context.Context, sessionID, text string) (string, error)
	Summaries(context.Context) []registry.Summary
	ListDirs(context.Context) ([]workspace.RepoInfo, error)
	ListWorkspaceEntries(context.Context, string, string) ([]registry.WorkspaceEntry, error)
	ListGitRefs(context.Context, string) ([]workspace.GitRefInfo, error)
	ClosePreview(context.Context, string) (*workspace.ClosePreview, error)
	Diff(context.Context, string) (*workspace.Diff, error)
	AgentCatalog() registry.Catalog
	SetMode(context.Context, string, string) error
	SetConfigOption(context.Context, string, string, any) error
	CaptureSnapshot(context.Context, string, string, string) (store.BrowserSnapshot, error)
	ListSnapshots() ([]store.BrowserSnapshot, error)
	DeleteSnapshot(string) error
	RestartBrowser(context.Context, string, string, string) error
	SetBrowserWindow(ctx context.Context, sessionID, browserID, window string) error
	SetBrowserGrant(sessionID, profileID string, allow bool) error
	HasBrowserInstance(string, string) bool
	CloseInstance(context.Context, string, string) error
	RestartHarness(context.Context, string) error
	ListProfiles(string) ([]store.Profile, []string, error)
	RenameProfile(string, string) error
	DeleteProfile(string) error
	ForgetProfile(string, string) error
	Rename(string, string) error
	ResolveNameSuggestion(sessionID string, accept bool) error
	GenerateName(ctx context.Context, sessionID string) (string, error)
	MarkRead(string, int64) (bool, error)
	Reorder(string, string, bool) error
	ListAnnotations(string) ([]store.Annotation, error)
	UpsertAnnotation(store.Annotation) error
	DeleteAnnotation(string) error
	ClearAnnotations(string) (int, error)
	SetAudioEnabled(string, bool) error
	SetAudioFocus(string, string, bool) error
	SetAudioPosition(string, int64, int64) (int64, error)
	AudioPosition(string) (*store.AudioPosition, error)
	// Stale session and worktree cleanup (docs/orchestration.md).
	CleanupList(context.Context, time.Duration) (*registry.CleanupReport, error)
	CleanupDiskUsage(context.Context, string) (registry.DiskUsage, error)
	CleanupApply(context.Context, registry.CleanupAction) error
}

type Options struct {
	PromptRequests *store.Store
	Token          string
	Registry       Backend
	Fallback       http.Handler
	WriteQueue     int
	Browser        *browser.Broker
	// ResolveBrowserInstance records the human's decision on an agent's
	// request for an additional browser instance.
	ResolveBrowserInstance func(ctx context.Context, sessionID, requestID string, granted bool, savedProfileID string, always bool) error
	// DismissTakeover clears an agent's browser takeover request without the
	// human taking the wheel, e.g. when the browser it referred to is gone.
	DismissTakeover func(sessionID, reqID string) error
	// ResolveSecret grants or denies an agent's pending secret or vault request.
	ResolveSecret func(sessionID, requestID string, secret []byte, deny bool) error
	History       HistoryLifecycle
	// Semantic is nil when semantic history search is disabled.
	Semantic                 SemanticIndex
	HostMetrics              HostMetrics
	Automation               AutomationStore
	Notifications            *notifications.Center
	Attention                *attention.Feed
	OnSessionRead            func(sessionID string, seq int64)
	NotificationAction       func(context.Context, string, string) (string, error)
	UpdateAttention          func(context.Context, AttentionUpdate) error
	AgentDistributions       func(context.Context) ([]runtimeinstall.AdapterStatus, error)
	InstallAgentDistribution func(context.Context, string, string) error
	// ACPForkRebaseProfile reports the agent profile spawned to rebase a
	// tracked ACP fork; SetACPForkRebaseProfile validates and persists a new
	// one (by ID or name; "" clears it), returning what was stored.
	ACPForkRebaseProfile    func() string
	SetACPForkRebaseProfile func(string) (string, error)
	Federation              Federation
	// Messaging serves the agent-messaging commands; nil answers them with an
	// error.
	Messaging Messaging
	Paddlers  Paddlers
	// Invites serves the invite_* commands; nil answers them with an error.
	Invites Invites
	// Held serves the held-message commands; nil answers them with an error.
	Held     Held
	Telegram interface {
		Admin(context.Context, telegram.AdminRequest) (telegram.AdminResult, error)
	}
	// Orchestration serves triggers, timers and intents; nil answers those
	// commands with an error.
	Orchestration Orchestration
	// QuickSend serves the quick-send commands; nil answers them with an
	// error.
	QuickSend QuickSend
	// MCPAuth serves the MCP server sign-in commands; nil answers them with
	// an error.
	MCPAuth MCPAuth
	// AudioReadySeqs returns durable rendered-audio metadata for snapshot
	// hydration. Audio bytes are still fetched from the authenticated API.
	AudioReadySeqs func(string) []int64
	// AudioReady is AudioReadySeqs plus each clip's known duration (0 means
	// unknown), for spacing timeline tick marks without downloading audio.
	AudioReady func(string) []store.MessageAudioClip
	// RenderMessageAudio renders (or returns the cached) clip for one
	// transcript message. It backs the render_message_audio command, which
	// exists so a parent can fetch a federated agent's audio over the tunnel;
	// browsers fetch local clips from the authenticated HTTP audio route.
	RenderMessageAudio func(context.Context, string, int64) (voice.Audio, error)
	// Inference serves this host's own model endpoints to other federated
	// hosts (list_inference_models, inference_embed, inference_chat,
	// inference_decide; docs/inference.md).
	Inference Inference
	// InferenceSettings describes, without secrets, the models this host's
	// features use (inference_settings).
	InferenceSettings func(context.Context) any
	// HostRequest answers a request that a script on the federated host
	// origin made of this one (hostRequests); request is its body.
	HostRequest func(command, origin string, request json.RawMessage) (any, error)
	// Asset returns one stored prompt/tool image. It backs the get_asset
	// command, which exists so a parent can fetch a federated agent's image
	// over the tunnel; browsers fetch local assets from the HTTP asset route.
	Asset func(sessionID, assetID string) (assets.Stored, error)
	// SaveUpload and HasUploadDirectory back the federation-only upload
	// commands. Browser HTTP uploads for a remote session are forwarded to the
	// owning daemon, which must write into its own workspace.
	SaveUpload         func(sessionID, name string, data []byte) (string, error)
	HasUploadDirectory func(sessionID string) (bool, error)
	PutAsset           func(sessionID string, data []byte, declaredMIME string) (assets.Stored, error)
	// Artifacts serves the artifacts gallery, revision lists, and (for a
	// parent reaching a federated host) revision content; nil answers them
	// with an error.
	Artifacts  Artifacts
	Dashboards DashboardReader
	// OnUserPrompt runs after a prompt, steer, or aside the user sent from a
	// browser (directly or through a federation parent) reaches a session.
	// Agent messages and orchestration prompts do not come through here.
	OnUserPrompt func(sessionID string)
}

// Artifacts is this host's artifact revision store (internal/artifacts).
type Artifacts interface {
	Gallery(ctx context.Context, query string, limit int) ([]artifacts.Revision, error)
	Revisions(ctx context.Context, artifactID string) ([]artifacts.Revision, error)
	Content(ctx context.Context, artifactID, revision string) ([]byte, artifacts.Revision, error)
}

// Federation is the parent-side transport used for host-qualified browser
// protocol requests. The payload is intentionally an opaque browser envelope
// so new commands (including history/resume and browser controls) do not need
// a parallel federation RPC definition.
type Federation interface {
	Hosts() []federation.Host
	Call(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

// Inference is the part of inference.Router that answers remote requests.
type Inference interface {
	SharedModels(origin string) []inference.Model
	ServeEmbed(ctx context.Context, origin, model string, texts []string) ([][]float32, string, error)
	ServeChat(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error)
	ServeDecide(ctx context.Context, origin string, request []byte) (json.RawMessage, string, error)
}

type FederationEvents interface {
	Subscribe(func(string, json.RawMessage)) func()
}
type federationLocalHost interface {
	LocalHost() federation.Host
}
type federationHostNames interface {
	HostNames() map[string]string
	SetHostName(hostID, name string) error
}

type AutomationStore interface {
	AutomationJobs(string) ([]store.AutomationJob, error)
	AutomationRuns(string, int) ([]store.AutomationRun, error)
	SetAutomationJobEnabled(string, bool) error
	UnregisterJob(string) error
	SyncJob(id, reviewToken string) (store.AutomationJob, error)
	JobHealth(store.AutomationJob) automation.JobHealth
	WakeHold(store.AutomationJob) *automation.WakeHold
	EventCounts(jobID string) (pending, failed int, err error)
	AutomationWakeup(string) (*store.AutomationWakeup, error)
	RunJobNow(string) error
}

type HistoryLifecycle interface {
	TriggerStale(string)
	Refresh(string, bool) (bool, error)
	Status(string) ([]historyimport.AgentStatus, error)
}

// HistoryEvents is implemented by a HistoryLifecycle that reports committed
// index changes, so open Resume palettes can refresh without polling.
type HistoryEvents interface {
	Subscribe(func(agent string)) func()
}

type HostMetrics interface {
	History(int64, int) ([]store.HostMetric, error)
}

type Handler struct {
	opts        Options
	upgrader    websocket.Upgrader
	mu          sync.Mutex
	connections map[*connection]struct{}
	// closed is set by Close so a connection upgraded concurrently with
	// shutdown is refused instead of registering after the sweep and outliving it.
	closed                bool
	unsubscribe           func()
	unsubscribeFederation func()
	unsubscribeHistory    func()
	unsubscribeAttention  func()
	attentionMu           sync.Mutex
	remoteAttention       map[string]*remoteAttentionSnapshot
	// remoteNotifications holds each connected host's own notification
	// snapshot, keyed by host ID. A parent merges these into the list its
	// browsers see so a host's update prompt is visible — and actionable —
	// from mission control.
	remoteNotifications map[string][]notifications.Notification
	dirs                dirsCache
	// agentsMu orders session-list snapshots: each is computed and queued
	// under it, so a list computed earlier can never reach a browser after a
	// newer one (which briefly dropped just-created sessions from the rail).
	agentsMu sync.Mutex
	// agentsRefreshPending coalesces the session-list refreshes that live
	// status events request (scheduleAgentsBroadcast).
	agentsRefreshPending atomic.Bool
	dashboardSpawns      sync.Map // paddler slug → first successful dashboard creation observed
	searches             sync.Map // client-chosen search ID → *context.CancelFunc of the running search
}

func (h *Handler) federationHosts() []federation.Host {
	if h.opts.Federation == nil {
		return []federation.Host{}
	}
	hosts := h.opts.Federation.Hosts()
	if local, ok := h.opts.Federation.(federationLocalHost); ok {
		hosts = append([]federation.Host{local.LocalHost()}, hosts...)
	}
	if named, ok := h.opts.Federation.(federationHostNames); ok {
		names := named.HostNames()
		for i := range hosts {
			if name := names[hosts[i].ID]; name != "" {
				hosts[i].Name = name
			}
		}
	}
	return withoutDirectoryOnlyHosts(hosts)
}

// withoutDirectoryOnlyHosts drops hosts that only share their agent directory
// with this one, and paired hosts that give this one no access: agents here can
// message agents there, but a browser can show nothing of them. One that other
// listed hosts hang below is kept.
func withoutDirectoryOnlyHosts(hosts []federation.Host) []federation.Host {
	parents := map[string]bool{}
	for _, host := range hosts {
		if !host.Local {
			parents[host.ParentID] = true
		}
	}
	dropped := map[string]bool{}
	hosts = slices.DeleteFunc(hosts, func(host federation.Host) bool {
		drop := (host.Access == federation.LevelDirectory.String() || host.Link != "" && host.Access == federation.LevelNone.String()) && !parents[host.ID]
		dropped[host.ID] = drop
		return drop
	})
	for i := range hosts {
		if dropped[hosts[i].ParentID] {
			hosts[i].ParentID = ""
		}
	}
	return hosts
}

// broadcastHistoryUpdated tells every browser an agent's history index
// changed. A parent relays it with the host ID like other host-wide events.
func (h *Handler) broadcastHistoryUpdated(agent string) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	slog.Debug("broadcasting history update", "agent", agent, "connections", len(connections))
	for _, c := range connections {
		c.send(map[string]any{"t": "history_updated", "agent": agent})
	}
}

// broadcastHosts sends every browser this daemon's current host list.
func (h *Handler) broadcastHosts() {
	h.broadcastVisible(func(see func(string) bool) map[string]any {
		return map[string]any{"t": "hosts", "hosts": h.visibleHosts(see)}
	})
}

func New(opts Options) *Handler {
	if opts.WriteQueue <= 0 {
		opts.WriteQueue = 8192
	}
	// permessage-deflate: transcripts and session lists are JSON that
	// compresses several-fold, which matters on slow links (a tailnet relay).
	h := &Handler{opts: opts, upgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, EnableCompression: true}, connections: map[*connection]struct{}{}, remoteNotifications: map[string][]notifications.Notification{}}
	if opts.Notifications != nil {
		h.unsubscribe = opts.Notifications.Subscribe(h.broadcastSystemNotifications)
	}
	if opts.Attention != nil {
		h.remoteAttention = make(map[string]*remoteAttentionSnapshot)
		h.unsubscribeAttention = opts.Attention.Subscribe(h.broadcastAttention)
	}
	if source, ok := opts.Federation.(FederationEvents); ok {
		h.unsubscribeFederation = source.Subscribe(h.broadcastFederationEvent)
	}
	if source, ok := opts.History.(HistoryEvents); ok {
		h.unsubscribeHistory = source.Subscribe(h.broadcastHistoryUpdated)
	}
	return h
}

// Close terminates upgraded sockets, which net/http intentionally no longer
// owns after hijacking them during the WebSocket handshake.
func (h *Handler) Close() {
	if h.unsubscribeAttention != nil {
		h.unsubscribeAttention()
		h.unsubscribeAttention = nil
	}
	if h.unsubscribe != nil {
		h.unsubscribe()
		h.unsubscribe = nil
	}
	if h.unsubscribeFederation != nil {
		h.unsubscribeFederation()
		h.unsubscribeFederation = nil
	}
	if h.unsubscribeHistory != nil {
		h.unsubscribeHistory()
		h.unsubscribeHistory = nil
	}
	h.mu.Lock()
	h.closed = true
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.close()
	}
}

func (h *Handler) broadcastFederationEvent(hostID string, payload json.RawMessage) {
	var envelope map[string]any
	if json.Unmarshal(payload, &envelope) != nil {
		return
	}
	normalizeSessionEnvelope(envelope)
	if envelope["t"] == "attention_feed" {
		h.receiveRemoteAttention(hostID, payload)
		return
	}
	if envelope["t"] == "system_notifications" {
		var relayed struct {
			Notifications []notifications.Notification `json:"notifications"`
		}
		if json.Unmarshal(payload, &relayed) != nil {
			return
		}
		h.setRemoteNotifications(hostID, relayed.Notifications)
		// A host folds its own descendants' notifications into the list it
		// pushes, so a change there is the only signal that one of theirs
		// changed. Those hosts are tracked under their own route IDs; re-read
		// them so an entry withdrawn two hops away does not linger here.
		h.refreshDescendantNotifications(hostID)
		return
	}
	// A relayed "hosts" list is the remote daemon's own view of its fleet (it
	// follows e.g. a forwarded notification action). Forwarding it would make
	// browsers replace this daemon's host list with the remote's, dropping the
	// remote itself and rendering it offline. Treat it as a change signal.
	if envelope["t"] == "federation_hosts_changed" || envelope["t"] == "hosts" {
		if envelope["t"] == "hosts" {
			slog.Debug("replacing relayed remote hosts list with local view", "host_id", hostID)
		}
		h.syncHostNotifications()
		h.syncRemoteAttention("")
		h.broadcastHosts()
		// Sessions on hosts reached through a relay arrive only inside its
		// topology, so a topology change can be the sole signal that one of
		// their sessions opened or closed.
		h.broadcastAgents()
		return
	}
	if envelope["t"] == "agents" {
		h.broadcastAgents()
		return
	}
	// Only daemons act on it, so it goes on to the hosts beyond this one.
	if envelope["t"] == EventsLogged {
		h.sendEventsLogged(hostID)
		return
	}
	// A reconnected host lost every subscription its previous tunnel carried.
	// A relayed "resubscribe" is an intermediate reporting the same for one
	// of its descendants, which this daemon reaches as hostID.
	if envelope["t"] == "federation_host_connected" || envelope["t"] == "resubscribe" {
		h.requestRemoteResubscribe(hostID)
		return
	}
	remoteID := ""
	if sessionID, ok := envelope["sessionId"].(string); ok && sessionID != "" {
		remoteID = remoteSessionID(hostID, sessionID)
		envelope["sessionId"] = remoteID
		envelope["agentId"] = remoteID
	}
	envelope["hostId"] = hostID
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		if !h.sees(c.scope)(hostID) {
			continue
		}
		if remoteID != "" {
			c.mu.Lock()
			_, subscribed := c.remoteSubs[remoteID]
			if envelope["t"] == "agent_closed" {
				delete(c.remoteSubs, remoteID)
			}
			c.mu.Unlock()
			if !subscribed {
				continue
			}
		}
		if envelope["t"] == "browser_frame" && remoteID != "" {
			c.sendFrame(remoteID, envelope)
			continue
		}
		c.send(envelope)
	}
}

// requestRemoteResubscribe asks every connection subscribed to a session on
// hostID to subscribe again. Only the client knows its channels and last
// seen seq, so it re-sends the subscribe and replays whatever it missed.
func (h *Handler) requestRemoteResubscribe(hostID string) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	notified := 0
	for _, c := range connections {
		var sessionIDs []string
		c.mu.Lock()
		for remoteID := range c.remoteSubs {
			if owner, _, ok := SplitRemoteSessionID(remoteID); ok && owner == hostID {
				sessionIDs = append(sessionIDs, remoteID)
			}
		}
		c.mu.Unlock()
		if len(sessionIDs) == 0 {
			continue
		}
		sort.Strings(sessionIDs)
		c.send(map[string]any{"t": "resubscribe", "hostId": hostID, "sessionIds": sessionIDs})
		notified++
	}
	slog.Info("requested resubscribe after remote host reconnect", "host_id", hostID, "connections", notified)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Federation has its own WebSocket authentication and must reach the
	// daemon's fallback router before the browser-socket upgrader below.
	if strings.HasPrefix(r.URL.Path, "/internal/federation/") && h.opts.Fallback != nil {
		h.opts.Fallback.ServeHTTP(w, r)
		return
	}
	if !websocket.IsWebSocketUpgrade(r) {
		if h.opts.Fallback != nil {
			h.opts.Fallback.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
		return
	}
	ws, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if !tokenMatches(r.URL.Query().Get("token"), h.opts.Token) {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, "unauthorized"), time.Now().Add(time.Second))
		_ = ws.Close()
		return
	}
	c := newConnection(h, ws)
	c.peer = newPeerInfo(r)
	c.scope = r.URL.Query().Get("scope")
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		slog.Info("refusing websocket connection during shutdown", "remote", r.RemoteAddr)
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, "shutting down"), time.Now().Add(time.Second))
		c.close()
		return
	}
	h.connections[c] = struct{}{}
	h.mu.Unlock()
	c.run()
	h.mu.Lock()
	delete(h.connections, c)
	h.mu.Unlock()
}

func tokenMatches(got, want string) bool {
	return want != "" && len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

type clientMessage struct {
	T               string                     `json:"t"`
	SessionID       string                     `json:"sessionId"`
	Accept          bool                       `json:"accept,omitempty"`
	TargetSessionID string                     `json:"targetSessionId,omitempty"`
	After           bool                       `json:"after,omitempty"`
	Channels        []string                   `json:"channels"`
	SinceSeq        int64                      `json:"sinceSeq"`
	PagedReplay     bool                       `json:"pagedReplay,omitempty"`
	TranscriptTail  int                        `json:"transcriptTail,omitempty"` // > 0: light snapshot (lightTranscript)
	StateSnapshot   bool                       `json:"stateSnapshot,omitempty"`  // state-only snapshot (stateTranscript); overrides transcriptTail
	CorrID          json.RawMessage            `json:"corrId"`
	Text            string                     `json:"text"`
	Blocks          []agentadapter.PromptBlock `json:"blocks"`
	BytesB64        string                     `json:"bytesB64"`
	Cols            int                        `json:"cols"`
	Rows            int                        `json:"rows"`
	ReqID           string                     `json:"reqId"`
	RequestID       string                     `json:"requestId,omitempty"`
	// Secret is the value a human entered for resolve_secret. Never log it.
	Secret   string `json:"secret,omitempty"`
	PromptID string `json:"promptId"`
	// IncludeQueue on steer appends the session's queued prompts.
	IncludeQueue bool `json:"includeQueue,omitempty"`
	// IdleHours (list_cleanup) is how long an open session must be idle to be
	// listed; AcceptLoss (cleanup_action) is the loss digest the user confirmed.
	IdleHours  float64 `json:"idleHours,omitempty"`
	AcceptLoss string  `json:"acceptLoss,omitempty"`
	OptionID   string  `json:"optionId"`
	// Content holds the answers of an accepted form (elicitation_response).
	Content map[string]any `json:"content,omitempty"`
	// MethodID names an ACP terminal sign-in method (auth_terminal).
	MethodID          string                    `json:"methodId,omitempty"`
	ModeID            string                    `json:"modeId"`
	ConfigID          string                    `json:"configId"`
	Value             any                       `json:"value"`
	Spec              agentadapter.Spec         `json:"spec"`
	Agent             string                    `json:"agent"`
	Harness           string                    `json:"harness"`
	ACPArgs           []string                  `json:"acpArgs"`
	CWD               string                    `json:"cwd"`
	Repo              string                    `json:"repo"`
	Force             bool                      `json:"force"`
	DeleteWorktree    *bool                     `json:"deleteWorktree"`
	DeinitSubmodules  bool                      `json:"deinitSubmodules"`
	ExternalSessionID string                    `json:"externalSessionId"`
	Source            string                    `json:"source"`
	Query             string                    `json:"query"`
	Limit             int                       `json:"limit"`
	Days              int                       `json:"days,omitempty"`
	GroupBy           string                    `json:"groupBy,omitempty"`
	MaxPoints         int                       `json:"maxPoints,omitempty"`
	MaxHits           int                       `json:"maxHitsPerSession"`
	TextOnly          bool                      `json:"textOnly"`
	SearchID          string                    `json:"searchId"`
	Reindex           bool                      `json:"reindex"`
	InterruptFirst    bool                      `json:"interrupt"`
	Edit              bool                      `json:"edit"`
	Action            string                    `json:"action"`
	Event             browser.BrowserInputEvent `json:"event"`
	Name              string                    `json:"name"`
	ID                string                    `json:"id"`
	// ReviewToken is sync_automation_job's health.review.token.
	ReviewToken string `json:"reviewToken,omitempty"`
	// Direction is the transcript side find_message_session looks for: "in" or "out".
	Direction  string `json:"direction,omitempty"`
	SnapshotID string `json:"snapshotId"`
	// InboxKind is the kind of the inbox item paddler_inbox_dismiss names by id.
	InboxKind string `json:"inboxKind,omitempty"`
	// Always, on resolve_browser_instance approval, records a standing grant.
	Always bool `json:"always,omitempty"`
	// Window is a browser window mode: "mirrored" or "native".
	Window    string `json:"window,omitempty"`
	BrowserID string `json:"browserId"`
	// Surface selects what browser_view/subscribe stream for the browser:
	// "" for the page screencast, browser.DisplaySurface for the whole display.
	Surface        string `json:"surface,omitempty"`
	Project        string `json:"project"`
	RepositoryID   string `json:"repositoryId"`
	Enabled        bool   `json:"enabled"`
	Focused        bool   `json:"focused"`
	Seq            int64  `json:"seq"`
	Role           string `json:"role"`
	Quote          string `json:"quote"`
	Comment        string `json:"comment"`
	Message        string `json:"message"`
	Path           string `json:"path"`
	PositionMs     int64  `json:"positionMs"`
	NotificationID string `json:"notificationId"`
	// attention_update: a command from a rail card's menu.
	Until            int64  `json:"until,omitempty"`
	Bin              string `json:"bin,omitempty"`
	Rank             string `json:"rank,omitempty"`
	AttentionVersion string `json:"attentionVersion,omitempty"`
	HostID           string `json:"hostId"`
	// FederationOrigin is set only by this daemon's own federation bridge on
	// a command it relays; see federation.OriginField.
	FederationOrigin string `json:"federationOrigin,omitempty"`
	// paddler_script_report: a scheduled script on another host woke one of
	// this host's paddlers.
	ScriptReport *orchestration.ScriptReport `json:"scriptReport,omitempty"`
	All          bool                        `json:"all"`
	// inference_embed: the model and the texts to embed. inference_chat and
	// inference_decide: the model, the request body, and how long the
	// requester waits for the reply. The hostRequests also have their body in
	// request.
	Model            string          `json:"model,omitempty"`
	Texts            []string        `json:"texts,omitempty"`
	InferenceRequest json.RawMessage `json:"request,omitempty"`
	TimeoutMS        int64           `json:"timeoutMs,omitempty"`
	// Feature is what the requester wants the model for, and RequestID ties
	// this host's calls to its request.
	Feature    string `json:"feature,omitempty"`
	AssetID    string `json:"assetId"`
	ArtifactID string `json:"artifactId"`
	Revision   string `json:"revision"`
	MIMEType   string `json:"mimeType"`
	Version    string `json:"version"`
	Profile    string `json:"profile,omitempty"`
	// Origin is the UI origin an MCP OAuth callback should return to.
	Origin string `json:"origin"`

	// Agent messaging (docs/agent-messaging.md).
	Envelope  *messaging.Envelope  `json:"envelope,omitempty"`
	Link      *messaging.LinkInput `json:"link,omitempty"`
	From      *messaging.Address   `json:"from,omitempty"`
	To        *messaging.Address   `json:"to,omitempty"`
	Requester *messaging.Address   `json:"requester,omitempty"`
	Reason    string               `json:"reason,omitempty"`
	IDs       []string             `json:"ids,omitempty"`
	Results   []messaging.PullAck  `json:"results,omitempty"`
	// invite_*: links with agents outside the fleet. Ticket is a credential; it
	// may be a phrase. Phrase asks invite_create for one.
	Ticket   string `json:"ticket,omitempty"`
	Phrase   bool   `json:"phrase,omitempty"`
	InviteID string `json:"inviteId,omitempty"`
	// HeldToken says which mention of a held message InviteID replaces.
	HeldToken   string `json:"heldToken,omitempty"`
	Alias       string `json:"alias,omitempty"`
	BudgetIn    *int   `json:"budgetIn,omitempty"`
	BudgetOut   *int   `json:"budgetOut,omitempty"`
	LifetimeSec int64  `json:"lifetimeSec,omitempty"`
	// Relays of relay_settings; nil only reads them.
	Relays *config.RelayConfig `json:"relays,omitempty"`
	// host_*: hosts paired with this one. Access is what this host may do on
	// the other, Grants what the other may do here; both are access levels.
	HostLinkID string `json:"hostLinkId,omitempty"`
	PeerHost   string `json:"peerHost,omitempty"` // host_move: whose link to move
	Access     string `json:"access,omitempty"`
	Grants     string `json:"grants,omitempty"`
	Listed     *bool  `json:"listed,omitempty"`
	Paused     *bool  `json:"paused,omitempty"`

	// Paddler lifecycle and home files.
	paddler.CreateRequest
	NewSlug  string `json:"newSlug,omitempty"`
	BotToken string `json:"botToken,omitempty"`
	Person   string `json:"person,omitempty"`
	// ChatID and GroupDefault are telegram_admin's group and default choice.
	ChatID       int64 `json:"chatId,omitempty"`
	GroupDefault bool  `json:"groupDefault,omitempty"`
	// Approvals is telegram_admin's choice to send approvals to Telegram.
	Approvals bool `json:"approvals,omitempty"`
	// paddler_reorder: the paddler the moved one lands next to (After says
	// which side).
	TargetSlug string  `json:"targetSlug,omitempty"`
	PaddlerMd  *string `json:"paddlerMd,omitempty"`
	// Settings are paddler_settings' changed session defaults, or the
	// settings of the one session quick_send_launch starts.
	Settings *paddler.Settings `json:"settings,omitempty"`
	MemoryMd *string           `json:"memoryMd,omitempty"`
	SHA      string            `json:"sha,omitempty"`
	Approve  *bool             `json:"approve,omitempty"`
	// list_collections: a paddler's collection and page cursor.
	Collection string `json:"collection,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	// dashboard_read uses the collection query DSL.
	Op      string `json:"op,omitempty"`
	Paddler string `json:"paddler,omitempty"`
	// dashboard_access: a person's level, or whether a collection is allowed.
	DashboardLevel string          `json:"dashboardLevel,omitempty"`
	Allowed        bool            `json:"allowed,omitempty"`
	Where          json.RawMessage `json:"where,omitempty"`
	OrderBy        string          `json:"orderBy,omitempty"`
	// dashboard_write: the document (put) or fields to set (patch), and the
	// optional optimistic-concurrency revision.
	Data       json.RawMessage `json:"data,omitempty"`
	Merge      json.RawMessage `json:"merge,omitempty"`
	IfRevision *int64          `json:"ifRevision,omitempty"`
	// Target is a quick-send target key, "<hostId>/<slug>".
	Target string `json:"target,omitempty"`
	// Attachments are quick_send's attached files, uploaded beforehand.
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	// quick_send_upload: a chunk (BytesB64) of upload UploadID at Offset.
	UploadID string `json:"uploadId,omitempty"`
	Offset   int64  `json:"offset,omitempty"`
	// TriggerSpec is trigger_resolve's "spec" (the user's edit), which
	// shares its key with spawn_agent's Spec; see UnmarshalJSON.
	TriggerSpec json.RawMessage `json:"-"`

	// ClientTS is the browser's send time (ms since epoch) on corrId-bearing
	// commands; Diag carries a client_diag report.
	ClientTS int64       `json:"clientTs,omitempty"`
	Diag     *clientDiag `json:"diag,omitempty"`
}

// UnmarshalJSON accepts the previous agentId envelope during the rolling
// upgrade. sessionId used to mean the upstream session for resume_session, so
// preserve that interpretation for that one command while all other commands
// use sessionId as Tandem's own session identifier.
func (m *clientMessage) UnmarshalJSON(data []byte) error {
	type plain clientMessage
	var decoded struct {
		*plain
		LegacySessionID string `json:"agentId"`
	}
	decoded.plain = (*plain)(m)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if m.T == "resume_session" && m.ExternalSessionID == "" {
		m.ExternalSessionID, m.SessionID = m.SessionID, ""
	}
	if m.SessionID == "" {
		m.SessionID = decoded.LegacySessionID
	}
	if m.T == "trigger_resolve" {
		var raw struct {
			Spec json.RawMessage `json:"spec"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		m.TriggerSpec = raw.Spec
	}
	return nil
}

type connection struct {
	id                      string
	openedAt                time.Time
	queuedBytes             atomic.Int64
	replayBytes             atomic.Int64
	writtenBytes            atomic.Int64
	writtenMessages         atomic.Int64
	frameBytes              atomic.Int64
	frameMessages           atomic.Int64
	framesReplaced          atomic.Int64
	ctx                     context.Context
	cancel                  context.CancelFunc
	browserMu               sync.Mutex
	browserQueue            []clientMessage
	browserReady            chan struct{}
	subscriptionQueue       chan clientMessage
	commandQueue            chan clientMessage
	outDrained              chan struct{}
	priority                chan []byte
	replaySequence          atomic.Uint64
	server                  *Handler
	ws                      *websocket.Conn
	out                     chan []byte
	replayMu                sync.Mutex
	replayQueue             []replayItem
	replayReady             chan struct{}
	frameReady              chan string
	frameMu                 sync.Mutex
	latestFrames            map[string][]byte
	done                    chan struct{}
	closeOnce               sync.Once
	mu                      sync.Mutex
	subs                    map[string]*subscription
	remoteSubs              map[string]struct{}
	audioFocusID            string
	remoteSubscriptionTails map[string]chan struct{}
	peer                    peerInfo
	scope                   string // see Handler.sees; set before run
}

// MaxClientMessageBytes caps one browser→daemon frame. Prompts carry pasted
// text inline (images go over HTTP upload), so this must fit large logs and
// HAR dumps; the UI refuses anything bigger before sending (ui/src/wire.ts).
const MaxClientMessageBytes = 32 << 20

func newConnection(h *Handler, ws *websocket.Conn) *connection {
	ctx, cancel := context.WithCancel(context.Background())
	c := &connection{
		ctx: ctx, cancel: cancel, openedAt: time.Now(), browserReady: make(chan struct{}, 1), subscriptionQueue: make(chan clientMessage, 256), commandQueue: make(chan clientMessage, 256), outDrained: make(chan struct{}, 1), priority: make(chan []byte, 16),
		server: h, ws: ws, replayReady: make(chan struct{}, 1),
		out:        make(chan []byte, h.opts.WriteQueue),
		frameReady: make(chan string, 16), latestFrames: make(map[string][]byte),
		done: make(chan struct{}), subs: map[string]*subscription{}, remoteSubs: map[string]struct{}{},
	}
	c.id = randHex(8)
	return c
}

func (c *connection) run() {
	slog.Info("websocket connected", "connection_id", c.id, "remote_addr", c.peer.remoteAddr, "network", c.peer.network, "forwarded_for", c.peer.forwardedFor, "via_tailscale_serve", c.peer.viaTailscaleServe, "host", c.peer.host, "user_agent", c.peer.userAgent)
	go c.writeLoop()
	go c.browserLoop()
	go c.subscriptionLoop()
	go c.commandLoop()
	c.ws.SetReadLimit(MaxClientMessageBytes)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.closeWithReason("read_failed", err)
			break
		}
		var m clientMessage
		if json.Unmarshal(data, &m) != nil {
			c.send(map[string]any{"t": "ack", "error": "invalid message"})
			continue
		}
		c.logCommandReceived(m)
		switch m.T {
		case "subscribe", "unsubscribe", "browser_view":
			select {
			case c.subscriptionQueue <- m:
			case <-c.done:
				return
			default:
				c.commandError(m, errors.New("subscription queue full"))
			}
		case "browser_input", "browser_control", "restart_browser", "browser_pages", "browser_select_page", "browser_new_page", "browser_close_page":
			c.enqueueBrowser(m)
		case "browser_dialog":
			// Not queued behind input: while a dialog is open, every queued
			// click or key waits out its CDP timeout first.
			go c.handle(m)
		case "ping", "client_diag":
			// Answered by the reader itself so the link probe measures the link,
			// not whatever command happens to be running on this connection.
			c.handle(m)
		case "system_notification_action", "restart_harness", "get_close_preview", "get_diff", "set_browser_window", "subagent_send_to_parent", "paddler_action", "generate_agent_name", "auth_terminal", "resolve_secret":
			// Each may take seconds to minutes (download a release, relaunch a
			// harness, walk a worktree, wait for a parent agent to take a
			// subagent's result, start the local title model, unlock the vault) and nothing later
			// on this connection depends on its completion, so it must not hold
			// up the command queue.
			go c.handle(m)
		case "spawn_agent":
			// Replacing a paddler's session first waits out its current turn.
			if m.Spec.Paddler != nil {
				go c.handle(m)
			} else {
				c.enqueueCommand(m)
			}
		default:
			c.enqueueCommand(m)
		}
	}
	c.close()
}

// enqueueCommand hands m to commandLoop. The reader never runs ordinary
// commands itself: one slow command there stops every later frame, pings
// included, and the browser then reports a slow or dead link.
func (c *connection) enqueueCommand(m clientMessage) {
	select {
	case c.commandQueue <- m:
	case <-c.done:
	default:
		slog.Warn("websocket command queue full", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "queued", len(c.commandQueue))
		c.commandError(m, errors.New("command queue full; wait for pending commands to finish"))
	}
}

// commandLoop runs this connection's ordinary commands one at a time, in the
// order they were received.
func (c *connection) commandLoop() {
	for {
		select {
		case <-c.done:
			return
		case m := <-c.commandQueue:
			if c.ctx.Err() != nil {
				return
			}
			c.handle(m)
		}
	}
}

func (c *connection) subscriptionLoop() {
	for {
		select {
		case <-c.done:
			return
		case m := <-c.subscriptionQueue:
			if c.ctx.Err() != nil {
				return
			}
			c.handle(m)
		}
	}
}

// Browser commands share an ordered worker, so release cannot overtake input,
// while a stalled Chromium operation cannot stop this socket's command reader.
func (c *connection) enqueueBrowser(m clientMessage) {
	c.browserMu.Lock()
	n := len(c.browserQueue)
	if n > 0 && m.T == "browser_input" && m.Event.Kind == "mousemove" && len(m.CorrID) == 0 {
		previous := c.browserQueue[n-1]
		if previous.T == m.T && previous.SessionID == m.SessionID && previous.BrowserID == m.BrowserID && previous.Event.Kind == m.Event.Kind && len(previous.CorrID) == 0 {
			c.browserQueue[n-1] = m
			c.browserMu.Unlock()
			return
		}
	}
	if n >= 128 {
		c.browserMu.Unlock()
		slog.Warn("browser command queue full", "connection_id", c.id, "session_id", m.SessionID, "type", m.T, "queued", n)
		c.commandError(m, errors.New("browser input queue full; wait for pending input to finish"))
		return
	}
	c.browserQueue = append(c.browserQueue, m)
	c.browserMu.Unlock()
	select {
	case c.browserReady <- struct{}{}:
	default:
	}
}

func (c *connection) browserLoop() {
	for {
		select {
		case <-c.done:
			return
		case <-c.browserReady:
		}
		for {
			if c.ctx.Err() != nil {
				return
			}
			c.browserMu.Lock()
			if len(c.browserQueue) == 0 {
				c.browserMu.Unlock()
				break
			}
			m := c.browserQueue[0]
			c.browserQueue[0] = clientMessage{}
			c.browserQueue = c.browserQueue[1:]
			c.browserMu.Unlock()
			c.handle(m)
		}
	}
}

func (c *connection) writeLoop() {
	nextFrame := time.Time{}
	for {
		select {
		case data := <-c.priority:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
			continue
		default:
		}
		// Control/state messages take priority over lossy screencast frames.
		select {
		case data := <-c.out:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
			continue
		default:
		}
		select {
		case data := <-c.priority:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
		case data := <-c.out:
			c.dequeued(data)
			if !c.write(data) {
				return
			}
		case <-c.replayReady:
			if !c.writeReplay() {
				return
			}
		case sessionID := <-c.frameReady:
			// Pace frames according to the previous write's cost. Continue serving
			// control traffic during the cooldown, retaining the latest frame.
			if delay := time.Until(nextFrame); delay > 0 {
				timer := time.NewTimer(delay)
			waitFrame:
				for {
					select {
					case data := <-c.priority:
						c.dequeued(data)
						if !c.write(data) {
							timer.Stop()
							return
						}
					case data := <-c.out:
						c.dequeued(data)
						if !c.write(data) {
							timer.Stop()
							return
						}
					case <-c.replayReady:
						if !c.writeReplay() {
							timer.Stop()
							return
						}
					case <-timer.C:
						break waitFrame
					case <-c.done:
						timer.Stop()
						return
					}
				}
			}
			c.frameMu.Lock()
			data := c.latestFrames[sessionID]
			delete(c.latestFrames, sessionID)
			c.frameMu.Unlock()
			if len(data) > 0 {
				started := time.Now()
				if !c.writeMessage(data, "browser_frame") {
					return
				}
				nextFrame = time.Now().Add(min(time.Second, max(time.Second/15, 2*time.Since(started))))
			}
		case <-c.done:
			return
		}
	}
}

func (c *connection) dequeued(data []byte) {
	c.queuedBytes.Add(-int64(len(data)))
	select {
	case c.outDrained <- struct{}{}:
	default:
	}
}

// replayItem is one message on the replay lane. sub, when set, counts the
// item as outstanding so that subscription's live events cannot overtake it.
type replayItem struct {
	data []byte
	sub  *subscription
}

// writeReplay writes the next replay-lane message. Replay is the
// lowest-priority control lane: bulk subscription snapshots must not delay
// command acks and live events on a slow link (e.g. a phone on a tailnet).
// One message per wake-up lets the writer re-check the higher lanes between.
func (c *connection) writeReplay() bool {
	c.replayMu.Lock()
	if len(c.replayQueue) == 0 {
		c.replayMu.Unlock()
		return true
	}
	item := c.replayQueue[0]
	c.replayQueue[0] = replayItem{}
	c.replayQueue = c.replayQueue[1:]
	more := len(c.replayQueue) > 0
	c.replayMu.Unlock()
	if more {
		c.signalReplay()
	}
	c.replayBytes.Add(-int64(len(item.data)))
	c.dequeued(item.data)
	ok := c.writeMessage(item.data, "replay")
	if item.sub != nil {
		item.sub.replayPending.Add(-1)
	}
	return ok
}

func (c *connection) signalReplay() {
	select {
	case c.replayReady <- struct{}{}:
	default:
	}
}

func (c *connection) pushReplay(sub *subscription, data []byte) {
	c.replayBytes.Add(int64(len(data)))
	c.queuedBytes.Add(int64(len(data)))
	if sub != nil {
		sub.replayPending.Add(1)
	}
	c.replayMu.Lock()
	c.replayQueue = append(c.replayQueue, replayItem{data: data, sub: sub})
	c.replayMu.Unlock()
	c.signalReplay()
}

// Replay waits for byte budget instead of disconnecting a healthy client when
// recovery produces messages faster than its connection can consume them.
func (c *connection) sendReplay(sub *subscription, value any) bool {
	normalizeSessionEnvelope(value)
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	for c.replayBytes.Load() > 4<<20 {
		select {
		case <-c.outDrained:
		case <-c.done:
			return false
		}
	}
	select {
	case <-c.done:
		return false
	default:
	}
	c.pushReplay(sub, data)
	return true
}

// maxLiveReplayBytes bounds the replay lane when live events pile up behind
// a replay the client is not draining; past it the client is treated as dead.
const maxLiveReplayBytes = 64 << 20

// sendLiveReplay queues a live event behind its subscription's unwritten
// replay without waiting for byte budget (live callbacks must not block).
func (c *connection) sendLiveReplay(sub *subscription, value any) bool {
	normalizeSessionEnvelope(value)
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	if c.replayBytes.Load()+int64(len(data)) > maxLiveReplayBytes {
		slog.Warn("websocket replay queue full", "connection_id", c.id, "session_id", sub.s.ID, "message_bytes", len(data), "replay_bytes", c.replayBytes.Load(), "queue_bytes", c.queuedBytes.Load())
		c.closeWithReason("queue_full", nil)
		return false
	}
	c.pushReplay(sub, data)
	return true
}

func (c *connection) sendSnapshot(sub *subscription, sessionID string, value map[string]any, paged bool) bool {
	if !paged {
		return c.sendReplay(sub, value)
	}
	normalizeSessionEnvelope(value)
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	replayID := fmt.Sprintf("%s-%d", c.id, c.replaySequence.Add(1))
	if !c.sendReplay(sub, map[string]any{"t": "snapshot_start", "sessionId": sessionID, "replayId": replayID}) {
		return false
	}
	// ASCII JSON escaping in each chunk preserves UTF-8 across byte boundaries.
	// Split only at rune boundaries because chunks themselves are JSON strings.
	for len(data) > 0 {
		n := min(len(data), 128<<10)
		for n < len(data) && data[n]&0xc0 == 0x80 {
			n--
		}
		if !c.sendReplay(sub, map[string]any{"t": "snapshot_chunk", "sessionId": sessionID, "replayId": replayID, "data": string(data[:n])}) {
			return false
		}
		data = data[n:]
	}
	return c.sendReplay(sub, map[string]any{"t": "snapshot_end", "sessionId": sessionID, "replayId": replayID})
}

func (c *connection) write(data []byte) bool {
	return c.writeMessage(data, "control")
}

func (c *connection) writeMessage(data []byte, lane string) bool {
	started := time.Now()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeDeadline(len(data))))
	if err := c.ws.WriteMessage(websocket.TextMessage, data); err != nil {
		slog.Warn("websocket write failed", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load(), "error", err)
		c.closeWithReason("write_failed", err)
		return false
	}
	c.writtenBytes.Add(int64(len(data)))
	c.writtenMessages.Add(1)
	if lane == "browser_frame" {
		c.frameBytes.Add(int64(len(data)))
		c.frameMessages.Add(1)
	}
	slog.Debug("websocket message written", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_bytes", c.queuedBytes.Load())
	if time.Since(started) >= 250*time.Millisecond {
		slog.Warn("websocket slow write", "connection_id", c.id, "lane", lane, "bytes", len(data), "elapsed_ms", time.Since(started).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load())
	}
	return true
}

// writeDeadline allows 5s plus 1s per 128 KiB, so a large message on a slow
// link (e.g. a tailnet) is not mistaken for a dead peer.
func writeDeadline(bytes int) time.Duration {
	return 5*time.Second + time.Duration(bytes/(128<<10))*time.Second
}

// downsampleHostMetrics keeps at most maxPoints evenly strided samples,
// always including the newest. maxPoints <= 0 returns metrics unchanged.
func downsampleHostMetrics(metrics []store.HostMetric, maxPoints int) []store.HostMetric {
	if maxPoints <= 0 || len(metrics) <= maxPoints {
		return metrics
	}
	last := len(metrics) - 1
	if maxPoints == 1 {
		return metrics[last:]
	}
	out := make([]store.HostMetric, 0, maxPoints)
	for i := 0; i < maxPoints; i++ {
		out = append(out, metrics[i*last/(maxPoints-1)])
	}
	return out
}

func (c *connection) close() {
	c.closeWithReason("closed", nil)
}

func (c *connection) closeWithReason(reason string, cause error) {
	c.closeOnce.Do(func() {
		close(c.done)
		if c.cancel != nil {
			c.cancel()
		}
		// Closing the transport must not wait for Chromium cleanup.
		if c.ws != nil {
			_ = c.ws.Close()
		}
		slog.Info("websocket closed", "connection_id", c.id, "reason", reason, "error", cause, "duration_ms", time.Since(c.openedAt).Milliseconds(), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load(), "written_messages", c.writtenMessages.Load(), "written_bytes", c.writtenBytes.Load(), "frame_messages", c.frameMessages.Load(), "frame_bytes", c.frameBytes.Load(), "frames_replaced", c.framesReplaced.Load())
		c.mu.Lock()
		focused := c.audioFocusID
		c.audioFocusID = ""
		subs := c.subs
		c.subs = map[string]*subscription{}
		c.mu.Unlock()
		go func() {
			for _, s := range subs {
				s.stop()
			}
			if focused != "" {
				_ = c.server.opts.Registry.SetAudioFocus(focused, fmt.Sprintf("%p", c), false)
			}
		}()
	})
}

// renderMessageAudio answers with one message's clip inline. Only a parent
// reaching a federated agent uses this path — the tunnel carries protocol JSON
// only, so the bytes ride along base64-encoded like raw_pty and browser_frame.
func (c *connection) renderMessageAudio(m clientMessage) {
	reply := func(extra map[string]any) {
		envelope := map[string]any{"t": "message_audio", "sessionId": m.SessionID, "seq": m.Seq}
		for k, v := range extra {
			envelope[k] = v
		}
		c.send(withCorr(envelope, m.CorrID))
	}
	if m.SessionID == "" || m.Seq < 1 {
		reply(map[string]any{"error": "sessionId and seq are required"})
		return
	}
	if c.server.opts.RenderMessageAudio == nil {
		reply(map[string]any{"error": "voice rendering is not configured; run tandem setup"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	audio, err := c.server.opts.RenderMessageAudio(ctx, m.SessionID, m.Seq)
	if err != nil {
		reply(map[string]any{"error": err.Error()})
		return
	}
	reply(map[string]any{"mimeType": audio.MIMEType, "data": base64.StdEncoding.EncodeToString(audio.Data)})
}

// inferenceSettings describes which models this host's features use.
func (c *connection) inferenceSettings(m clientMessage) {
	if c.server.opts.InferenceSettings == nil {
		c.commandError(m, errors.New("inference settings are unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.send(withCorr(map[string]any{"t": "inference_settings", "settings": c.server.opts.InferenceSettings(ctx)}, m.CorrID))
}

func (c *connection) inferenceUsage(m clientMessage) {
	db := c.server.opts.PromptRequests
	if db == nil {
		c.commandError(m, errors.New("inference usage is unavailable on this host"))
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	usage, err := db.InferenceUsage(ctx, m.Days, m.GroupBy)
	if err != nil {
		slog.Warn("inference usage could not be read", "connection_id", c.id, "days", m.Days, "error", err)
		c.commandError(m, err)
		return
	}
	c.send(withCorr(map[string]any{"t": "inference_usage", "usage": usage}, m.CorrID))
}

// handleInference answers another host's (or the local user's) inference
// request from this host's own model endpoints.
func (c *connection) handleInference(m clientMessage) {
	replyType := map[string]string{"list_inference_models": "inference_models", "inference_embed": "inference_embeddings", "inference_chat": "inference_chat_completion", "inference_decide": "inference_decision"}[m.T]
	reply := func(extra map[string]any) {
		envelope := map[string]any{"t": replyType}
		for k, v := range extra {
			envelope[k] = v
		}
		c.send(withCorr(envelope, m.CorrID))
	}
	svc := c.server.opts.Inference
	if svc == nil {
		reply(map[string]any{"error": "inference is unavailable on this host"})
		return
	}
	if m.T == "list_inference_models" {
		reply(map[string]any{"models": svc.SharedModels(m.FederationOrigin)})
		return
	}
	if m.T == "inference_chat" || m.T == "inference_decide" {
		timeout := inference.ChatRemoteTimeout
		if m.TimeoutMS > 0 && m.TimeoutMS < timeout.Milliseconds() {
			timeout = time.Duration(m.TimeoutMS) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		ctx = modelcall.ForHost(ctx, m.FederationOrigin, m.Feature, m.RequestID)
		serve := svc.ServeChat
		if m.T == "inference_decide" {
			serve = svc.ServeDecide
		}
		response, provider, err := serve(ctx, m.FederationOrigin, m.InferenceRequest)
		var endpointErr *inference.EndpointError
		switch {
		case errors.As(err, &endpointErr):
			// The endpoint's own answer is relayed so the caller sees the
			// status and message it would have seen calling it directly.
			reply(map[string]any{"model": m.Model, "error": err.Error(), "status": endpointErr.Status, "errorBody": string(endpointErr.Body)})
		case err != nil:
			reply(map[string]any{"model": m.Model, "error": err.Error()})
		default:
			reply(map[string]any{"model": m.Model, "response": response, "provider": provider})
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx = modelcall.ForHost(ctx, m.FederationOrigin, m.Feature, m.RequestID)
	vectors, provider, err := svc.ServeEmbed(ctx, m.FederationOrigin, m.Model, m.Texts)
	if err != nil {
		reply(map[string]any{"model": m.Model, "error": err.Error()})
		return
	}
	encoded := make([]string, len(vectors))
	for i, v := range vectors {
		encoded[i] = inference.EncodeVector(v)
	}
	reply(map[string]any{"model": m.Model, "vectors": encoded, "provider": provider})
}

// handleArtifacts serves the artifacts gallery (the latest revision of every
// artifact), one artifact's revisions, and one revision's content. Browsers
// fetch local content from the HTTP artifact route; get_artifact_revision
// exists so a parent can fetch a federated host's revision over the tunnel.
func (c *connection) handleArtifacts(m clientMessage) {
	reply := func(t string, extra map[string]any) {
		envelope := map[string]any{"t": t}
		if m.ArtifactID != "" {
			envelope["artifactId"] = m.ArtifactID
		}
		for k, v := range extra {
			envelope[k] = v
		}
		c.send(withCorr(envelope, m.CorrID))
	}
	replyType := map[string]string{"list_artifacts": "artifacts", "list_artifact_revisions": "artifact_revisions", "get_artifact_revision": "artifact_revision"}[m.T]
	if c.server.opts.Artifacts == nil {
		reply(replyType, map[string]any{"error": "artifacts are unavailable"})
		return
	}
	ctx := context.Background()
	log := slog.With("type", m.T, "connection_id", c.id, "artifact_id", m.ArtifactID, "revision", m.Revision)
	switch m.T {
	case "list_artifacts":
		list, err := c.server.opts.Artifacts.Gallery(ctx, m.Query, m.Limit)
		if err != nil {
			log.Warn("list artifacts failed", "error", err)
			reply(replyType, map[string]any{"error": err.Error()})
			return
		}
		items := make([]map[string]any, len(list))
		for i, rev := range list {
			rev.Kind = artifacts.EventKind
			items[i] = map[string]any{"sessionId": rev.SessionID, "sessionName": rev.SessionName, "artifact": rev}
		}
		log.Debug("served artifacts gallery", "artifacts", len(items))
		reply(replyType, map[string]any{"artifacts": items})
	case "list_artifact_revisions":
		list, err := c.server.opts.Artifacts.Revisions(ctx, m.ArtifactID)
		if err != nil {
			log.Info("list artifact revisions failed", "error", err)
			reply(replyType, map[string]any{"error": err.Error()})
			return
		}
		reply(replyType, map[string]any{"revisions": list})
	case "get_artifact_revision":
		data, rev, err := c.server.opts.Artifacts.Content(ctx, m.ArtifactID, m.Revision)
		if err != nil {
			log.Info("artifact revision lookup failed", "error", err)
			reply(replyType, map[string]any{"error": "artifact revision not found"})
			return
		}
		reply(replyType, map[string]any{"revision": rev.Revision, "mimeType": rev.MIMEType, "data": base64.StdEncoding.EncodeToString(data)})
	}
}

// getAsset answers with one stored image inline. Like renderMessageAudio, only
// a parent reaching a federated agent uses this path.
func (c *connection) getAsset(m clientMessage) {
	reply := func(extra map[string]any) {
		envelope := map[string]any{"t": "asset", "sessionId": m.SessionID, "assetId": m.AssetID}
		for k, v := range extra {
			envelope[k] = v
		}
		c.send(withCorr(envelope, m.CorrID))
	}
	if m.SessionID == "" || m.AssetID == "" {
		reply(map[string]any{"error": "sessionId and assetId are required"})
		return
	}
	if c.server.opts.Asset == nil {
		reply(map[string]any{"error": "asset storage is not configured"})
		return
	}
	stored, err := c.server.opts.Asset(m.SessionID, m.AssetID)
	if err != nil {
		slog.Info("asset lookup failed", "session_id", m.SessionID, "asset_id", m.AssetID, "error", err)
		reply(map[string]any{"error": "asset not found"})
		return
	}
	reply(map[string]any{"mimeType": stored.MIMEType, "data": base64.StdEncoding.EncodeToString(stored.Data)})
}

func (c *connection) handleUploadStorage(m clientMessage) {
	reply := func(extra map[string]any) {
		envelope := map[string]any{"t": m.T, "sessionId": m.SessionID}
		for k, v := range extra {
			envelope[k] = v
		}
		c.send(withCorr(envelope, m.CorrID))
	}
	if m.SessionID == "" {
		reply(map[string]any{"error": "sessionId is required"})
		return
	}
	switch m.T {
	case "has_upload_directory":
		if c.server.opts.HasUploadDirectory == nil {
			reply(map[string]any{"error": "workspace uploads are not configured"})
			return
		}
		configured, err := c.server.opts.HasUploadDirectory(m.SessionID)
		if err != nil {
			reply(map[string]any{"error": err.Error()})
			return
		}
		reply(map[string]any{"configured": configured})
	case "save_upload", "put_asset":
		data, err := base64.StdEncoding.DecodeString(m.BytesB64)
		if err != nil {
			reply(map[string]any{"error": "invalid upload data"})
			return
		}
		if m.T == "save_upload" {
			if c.server.opts.SaveUpload == nil {
				reply(map[string]any{"error": "workspace uploads are not configured"})
				return
			}
			path, err := c.server.opts.SaveUpload(m.SessionID, m.Name, data)
			if err != nil {
				reply(map[string]any{"error": err.Error()})
				return
			}
			reply(map[string]any{"path": path})
			return
		}
		if c.server.opts.PutAsset == nil {
			reply(map[string]any{"error": "asset storage is not configured"})
			return
		}
		stored, err := c.server.opts.PutAsset(m.SessionID, data, m.MIMEType)
		if err != nil {
			reply(map[string]any{"error": err.Error()})
			return
		}
		reply(map[string]any{"assetId": stored.AssetID, "mimeType": stored.MIMEType, "size": stored.Size})
	}
}

func (c *connection) setAudioFocus(m clientMessage) {
	clientID := fmt.Sprintf("%p", c)
	c.mu.Lock()
	previous := c.audioFocusID
	if m.Focused {
		c.audioFocusID = m.SessionID
	} else if previous == m.SessionID {
		c.audioFocusID = ""
	}
	c.mu.Unlock()
	if previous != "" && previous != m.SessionID {
		_ = c.server.opts.Registry.SetAudioFocus(previous, clientID, false)
	}
	if err := c.server.opts.Registry.SetAudioFocus(m.SessionID, clientID, m.Focused); err != nil {
		c.commandError(m, err)
		return
	}
	c.commandAck(m, m.SessionID)
}

func (c *connection) send(value any) bool {
	normalizeSessionEnvelope(value)
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	c.queuedBytes.Add(int64(len(data)))
	select {
	case c.out <- data:
		return true
	case <-c.done:
		c.queuedBytes.Add(-int64(len(data)))
		return false
	default:
		c.queuedBytes.Add(-int64(len(data)))
		slog.Warn("websocket outbound queue full", "connection_id", c.id, "message_bytes", len(data), "queue_messages", len(c.out), "queue_bytes", c.queuedBytes.Load())
		c.closeWithReason("queue_full", nil)
		return false
	}
}

// normalizeSessionEnvelope keeps browser and federation peers interoperable
// across the agentId -> sessionId protocol migration. sessionId is canonical;
// agentId is deliberately retained as a one-release compatibility alias.
func normalizeSessionEnvelope(value any) {
	envelope, ok := value.(map[string]any)
	if !ok {
		return
	}
	sessionID, _ := envelope["sessionId"].(string)
	legacyID, _ := envelope["agentId"].(string)
	if sessionID == "" && legacyID != "" {
		envelope["sessionId"] = legacyID
		sessionID = legacyID
	}
	if sessionID != "" && legacyID == "" {
		envelope["agentId"] = sessionID
	}
}

// sendFrame retains at most one unsent frame per agent. Screencast frames are
// snapshots, so delivering stale intermediate frames only increases latency.
func (c *connection) sendFrame(sessionID string, value any) bool {
	normalizeSessionEnvelope(value)
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	c.frameMu.Lock()
	_, alreadyPending := c.latestFrames[sessionID]
	c.latestFrames[sessionID] = data
	c.frameMu.Unlock()
	if alreadyPending {
		c.framesReplaced.Add(1)
		return true
	}
	select {
	case c.frameReady <- sessionID:
		return true
	case <-c.done:
		return false
	default:
		// Only subscribed browser panes enqueue frames, but avoid ever blocking
		// the CDP reader if that invariant changes.
		c.frameMu.Lock()
		delete(c.latestFrames, sessionID)
		c.frameMu.Unlock()
		return false
	}
}

func withCorr(base map[string]any, raw json.RawMessage) map[string]any {
	if len(raw) > 0 && string(raw) != "null" {
		base["corrId"] = raw
	}
	return base
}

// automationJobView is a registered job plus when the scheduler next runs it.
type automationJobView struct {
	store.AutomationJob
	// NextAt (unix ms) is the next cron occurrence; 0 while paused, without a
	// schedule, or when the expression no longer parses.
	NextAt int64 `json:"nextAt,omitempty"`
	// PendingEvents and FailedEvents count the subscribed events waiting for
	// a run and those the scheduler gave up on.
	PendingEvents int `json:"pendingEvents,omitempty"`
	FailedEvents  int `json:"failedEvents,omitempty"`
	// Health says whether the job can run as registered.
	Health automation.JobHealth `json:"health"`
	// WakeHold is the open wake session holding back scheduled runs.
	WakeHold *automation.WakeHold `json:"wakeHold,omitempty"`
}

// automationRunView is a run plus the agent or paddler it woke.
type automationRunView struct {
	store.AutomationRun
	Wakeup *automationRunWakeup `json:"wakeup,omitempty"`
}

type automationRunWakeup struct {
	AgentProfile string `json:"agentProfile"`
	SessionID    string `json:"sessionId,omitempty"`
	Status       string `json:"status"`
}

// automationRunsPerJob is how many recent runs list_automation returns per job.
const automationRunsPerJob = 10

func (c *connection) sendAutomation(repositoryID string, corrID json.RawMessage) {
	if c.server.opts.Automation == nil {
		c.send(withCorr(map[string]any{"t": "automation", "error": "automation unavailable"}, corrID))
		return
	}
	jobs, err := c.server.opts.Automation.AutomationJobs(repositoryID)
	if err != nil {
		c.send(withCorr(map[string]any{"t": "automation", "error": err.Error()}, corrID))
		return
	}
	// Recent runs per job: a job that runs (or skips) every minute must not
	// push every other job's history out of a shared window.
	runs := []automationRunView{}
	for _, job := range jobs {
		jobRuns, err := c.server.opts.Automation.AutomationRuns(job.ID, automationRunsPerJob)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "automation", "error": err.Error()}, corrID))
			return
		}
		for _, run := range jobRuns {
			view := automationRunView{AutomationRun: run}
			if run.Outcome == "succeeded_wake_requested" || run.Outcome == "failed" {
				wakeup, err := c.server.opts.Automation.AutomationWakeup(run.ID)
				if err != nil {
					slog.Warn("automation run wakeup lookup failed", "run_id", run.ID, "error", err)
				} else if wakeup != nil {
					view.Wakeup = &automationRunWakeup{AgentProfile: wakeup.AgentProfile, Status: wakeup.Status}
					if wakeup.SessionID != nil {
						view.Wakeup.SessionID = *wakeup.SessionID
					}
				}
			}
			runs = append(runs, view)
		}
	}
	now := time.Now()
	views := make([]automationJobView, 0, len(jobs))
	for _, job := range jobs {
		view := automationJobView{AutomationJob: job, Health: c.server.opts.Automation.JobHealth(job)}
		if job.Enabled {
			view.WakeHold = c.server.opts.Automation.WakeHold(job)
		}
		if job.Enabled && job.Cron != "" {
			next, err := cron.Next(job.Cron, job.Timezone, now)
			if err != nil {
				slog.Warn("automation job schedule does not parse", "job_id", job.ID, "cron", job.Cron, "timezone", job.Timezone, "error", err)
			} else {
				view.NextAt = next.UnixMilli()
			}
		}
		if len(job.Events) > 0 {
			var err error
			if view.PendingEvents, view.FailedEvents, err = c.server.opts.Automation.EventCounts(job.ID); err != nil {
				slog.Warn("automation event counts unavailable", "job_id", job.ID, "error", err)
			}
		}
		views = append(views, view)
	}
	c.send(withCorr(map[string]any{"t": "automation", "jobs": views, "runs": runs}, corrID))
}

// spawnOptions answers get_spawn_options. It runs off the read loop, so its
// duration is logged here rather than by handle's slow-command check.
func (c *connection) spawnOptions(m clientMessage) {
	started := time.Now()
	options, err := c.server.opts.Registry.SpawnOptions(context.Background(), m.Agent, m.Harness, m.ACPArgs, m.CWD)
	elapsed := time.Since(started)
	if err != nil {
		slog.Warn("websocket spawn options failed", "connection_id", c.id, "agent", m.Agent, "harness", m.Harness, "elapsed_ms", elapsed.Milliseconds(), "error", err)
		c.send(withCorr(map[string]any{"t": "spawn_options", "error": err.Error()}, m.CorrID))
		return
	}
	if elapsed >= 3*time.Second {
		slog.Warn("websocket slow spawn options", "connection_id", c.id, "agent", m.Agent, "harness", m.Harness, "elapsed_ms", elapsed.Milliseconds())
	}
	c.send(withCorr(map[string]any{"t": "spawn_options", "options": options}, m.CorrID))
}

func (c *connection) handle(m clientMessage) {
	started := time.Now()
	defer func() {
		elapsed := time.Since(started)
		if elapsed >= 250*time.Millisecond {
			slog.Warn("websocket slow command", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "elapsed_ms", elapsed.Milliseconds())
		} else {
			slog.Debug("websocket command completed", "connection_id", c.id, "type", m.T, "session_id", m.SessionID, "elapsed_ms", elapsed.Milliseconds())
		}
	}()
	if m.T == "ping" {
		data, _ := json.Marshal(withCorr(map[string]any{"t": "pong"}, m.CorrID))
		c.queuedBytes.Add(int64(len(data)))
		select {
		case c.priority <- data:
		case <-c.done:
			c.queuedBytes.Add(-int64(len(data)))
		default:
			c.queuedBytes.Add(-int64(len(data)))
			c.closeWithReason("priority_queue_full", nil)
		}
		return
	}
	if m.T == "client_diag" {
		c.logClientDiag(m)
		return
	}
	if m.T == "list_hosts" {
		if c.server.opts.Federation == nil {
			c.send(withCorr(map[string]any{"t": "hosts", "hosts": []any{}}, m.CorrID))
			return
		}
		c.send(withCorr(map[string]any{"t": "hosts", "hosts": c.server.hostsFor(c.scope)}, m.CorrID))
		return
	}
	// A display name belongs to this daemon's view, so it is never relayed
	// to the named host even though the message carries its hostId.
	if m.T == "rename_host" {
		named, ok := c.server.opts.Federation.(federationHostNames)
		if !ok {
			c.commandError(m, errors.New("host renaming is unavailable"))
			return
		}
		if err := named.SetHostName(m.HostID, m.Name); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.syncRemoteAttention("")
		c.server.broadcastHosts()
		c.commandAck(m, m.HostID)
		return
	}
	if m.HostID == "" {
		m.HostID = m.Spec.HostID
	}
	if m.HostID == "" && m.SessionID != "" {
		if hostID, sessionID, ok := SplitRemoteSessionID(m.SessionID); ok {
			m.HostID, m.SessionID = hostID, sessionID
		}
	}
	if m.T == "dashboard_spawn" {
		// A launch takes a while; keep it off the read loop. The owning host
		// checks its own pin, so a remote dashboard's prompt goes to its host.
		if m.HostID != "" {
			go c.forwardFederation(m)
		} else {
			go c.handleDashboardSpawn(m)
		}
		return
	}
	if m.TargetSessionID != "" {
		// A reorder target must live on the same daemon as the moved session:
		// each host owns the order of its own sessions.
		targetHost, targetID, remote := SplitRemoteSessionID(m.TargetSessionID)
		if !remote {
			targetID = m.TargetSessionID
		}
		if targetHost != m.HostID {
			c.commandError(m, fmt.Errorf("reorder target %s is not on the same host as %s", m.TargetSessionID, m.SessionID))
			return
		}
		m.TargetSessionID = targetID
	}
	if m.HostID != "" {
		if m.T == "subscribe" || m.T == "unsubscribe" || m.T == "browser_view" {
			// Fleet reconnects must not hold local commands behind an offline
			// host's timeout. Chain each remote session's subscription changes
			// so subscribe/unsubscribe still execute in browser order.
			key := remoteSessionID(m.HostID, m.SessionID)
			c.mu.Lock()
			if c.remoteSubscriptionTails == nil {
				c.remoteSubscriptionTails = make(map[string]chan struct{})
			}
			previous := c.remoteSubscriptionTails[key]
			completed := make(chan struct{})
			c.remoteSubscriptionTails[key] = completed
			c.mu.Unlock()
			slog.Debug("remote subscription queued without blocking browser commands", "type", m.T, "host_id", m.HostID, "session_id", m.SessionID, "waiting_for_previous", previous != nil)
			go func() {
				defer close(completed)
				if previous != nil {
					select {
					case <-previous:
					case <-c.done:
						return
					}
				}
				select {
				case <-c.done:
					return
				default:
				}
				c.forwardFederation(m)
				c.mu.Lock()
				if c.remoteSubscriptionTails[key] == completed {
					delete(c.remoteSubscriptionTails, key)
				}
				c.mu.Unlock()
			}()
			return
		}
		if asyncForwards[m.T] {
			// Read-only listings may take a child a while (a repository scan);
			// they must not stall this browser's other commands meanwhile.
			go c.forwardFederation(m)
			return
		}
		c.forwardFederation(m)
		return
	}
	switch m.T {
	case "list_host_metrics":
		if c.server.opts.HostMetrics == nil {
			c.commandError(m, errors.New("host metrics are unavailable"))
			return
		}
		metrics, err := c.server.opts.HostMetrics.History(m.SinceSeq, m.Limit)
		if err != nil {
			c.commandError(m, err)
			return
		}
		total := len(metrics)
		metrics = downsampleHostMetrics(metrics, m.MaxPoints)
		slog.Debug("served local host metrics history", "samples", len(metrics), "stored_samples", total, "max_points", m.MaxPoints, "since", m.SinceSeq)
		c.send(withCorr(map[string]any{"t": "host_metrics", "metrics": metrics}, m.CorrID))
	case "subscribe":
		c.subscribe(m)
	case "unsubscribe":
		c.unsubscribe(m)
	case "browser_view":
		c.browserView(m)
	case "list_agents":
		go func() {
			started := time.Now()
			c.server.agentsMu.Lock()
			sessions := c.server.sessionSummaries(c.server.sees(c.scope))
			c.send(withCorr(map[string]any{"t": "agents", "agents": sessions}, m.CorrID))
			c.server.agentsMu.Unlock()
			slog.Info("websocket session listing completed", "connection_id", c.id, "sessions", len(sessions), "elapsed_ms", time.Since(started).Milliseconds())
		}()
	case "list_dirs":
		// Scanning every project root can take seconds; answer off the read
		// loop so this connection's other commands are not queued behind it.
		go c.listDirs(m)
	case "new_repo_session_targets":
		// Answering may scan the project roots; keep it off the read loop.
		go c.sendNewRepoSessionTargets(m)
	case "spawn_new_repo_session":
		c.handleSpawnNewRepoSession(m)
	case "spawn_new_paddler_session":
		c.handleSpawnNewPaddlerSession(m)
	case "list_workspace_entries":
		if m.SessionID == "" && m.Paddler != "" {
			// Resolving a paddler's workspace reads its home through Git;
			// keep that off the read loop.
			go c.sendWorkspaceEntries(m)
			return
		}
		c.sendWorkspaceEntries(m)
	case "list_automation":
		c.sendAutomation(m.RepositoryID, m.CorrID)
	case "set_automation_enabled", "delete_automation_job", "sync_automation_job", "run_automation_job":
		if c.server.opts.Automation == nil {
			c.send(withCorr(map[string]any{"t": "automation", "error": "automation unavailable"}, m.CorrID))
			return
		}
		if m.ID == "" {
			c.send(withCorr(map[string]any{"t": "automation", "error": "id is required"}, m.CorrID))
			return
		}
		var err error
		switch m.T {
		case "set_automation_enabled":
			err = c.server.opts.Automation.SetAutomationJobEnabled(m.ID, m.Enabled)
		case "delete_automation_job":
			err = c.server.opts.Automation.UnregisterJob(m.ID)
		case "run_automation_job":
			err = c.server.opts.Automation.RunJobNow(m.ID)
		default:
			_, err = c.server.opts.Automation.SyncJob(m.ID, m.ReviewToken)
		}
		if err != nil {
			slog.Warn("automation job command failed", "command", m.T, "job_id", m.ID, "err", err)
			c.send(withCorr(map[string]any{"t": "automation", "error": err.Error()}, m.CorrID))
			return
		}
		c.sendAutomation(m.RepositoryID, m.CorrID)
	case "list_git_refs":
		refs, err := c.server.opts.Registry.ListGitRefs(context.Background(), m.Repo)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "git_refs", "error": err.Error()}, m.CorrID))
			return
		}
		if refs == nil {
			refs = []workspace.GitRefInfo{}
		}
		c.send(withCorr(map[string]any{"t": "git_refs", "refs": refs}, m.CorrID))
	case "list_agent_catalog":
		c.send(withCorr(map[string]any{"t": "agent_catalog", "catalog": c.server.opts.Registry.AgentCatalog()}, m.CorrID))
	case "list_sessions":
		if c.server.opts.History != nil {
			c.server.opts.History.TriggerStale("")
		}
		backend, ok := c.server.opts.Registry.(interface {
			ResumeCatalog(context.Context) (registry.ResumeCatalog, error)
		})
		if !ok {
			c.commandError(m, errors.New("session resume is unsupported"))
			return
		}
		if c.server.opts.Semantic != nil {
			// The Resume palette lists sessions as it opens; a search follows.
			c.server.opts.Semantic.Warm()
		}
		// Listing launches every agent to ask for its sessions, which must not
		// hold up the searches typed meanwhile.
		go func() {
			catalog, err := backend.ResumeCatalog(context.Background())
			if err != nil {
				c.commandError(m, err)
				return
			}
			c.send(withCorr(map[string]any{"t": "sessions", "catalog": catalog}, m.CorrID))
		}()
	case "list_artifacts", "list_artifact_revisions", "get_artifact_revision":
		c.handleArtifacts(m)
	case "dashboard_read":
		c.handleDashboardRead(m)
	case "dashboard_write":
		c.handleDashboardWrite(m)
	case "search_sessions":
		if c.server.opts.History != nil {
			c.server.opts.History.TriggerStale("")
		}
		c.startSearch(m)
	case "cancel_search":
		if cancel, ok := c.server.searches.Load(m.SearchID); ok {
			(*cancel.(*context.CancelFunc))()
		}
		c.send(withCorr(map[string]any{"t": "ack"}, m.CorrID))
	case "refresh_history":
		if c.server.opts.History == nil {
			c.commandError(m, errors.New("session history import is unsupported"))
			return
		}
		scheduled, err := c.server.opts.History.Refresh(m.Agent, m.Reindex)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.send(withCorr(map[string]any{"t": "history_refresh", "agent": m.Agent, "reindex": m.Reindex, "scheduled": scheduled}, m.CorrID))
	case "embedding_status":
		if c.server.opts.Semantic == nil {
			c.send(withCorr(embeddingStatusEnvelope(nil), m.CorrID))
			return
		}
		status := c.server.opts.Semantic.Status()
		c.send(withCorr(embeddingStatusEnvelope(&status), m.CorrID))
	case "history_status":
		if c.server.opts.History == nil {
			c.send(withCorr(map[string]any{"t": "history_status", "agents": []any{}}, m.CorrID))
			return
		}
		status, err := c.server.opts.History.Status(m.Agent)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "history_status", "error": err.Error()}, m.CorrID))
			return
		}
		c.send(withCorr(map[string]any{"t": "history_status", "agents": status}, m.CorrID))
	case "resume_session":
		backend, ok := c.server.opts.Registry.(interface {
			Resume(context.Context, string, string, string, string) (*session.Session, error)
		})
		if !ok {
			c.commandError(m, errors.New("session resume is unsupported"))
			return
		}
		sess, err := backend.Resume(lineage.With(context.Background(), lineage.Source{Kind: lineage.User}), m.ExternalSessionID, m.Agent, m.CWD, m.Source)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, sess.ID)
	case "fork_session":
		backend, ok := c.server.opts.Registry.(interface {
			Fork(context.Context, registry.ForkRequest) (*session.Session, error)
		})
		if !ok {
			c.commandError(m, errors.New("session fork is unsupported"))
			return
		}
		slog.Info("fork requested", "session_id", m.SessionID, "seq", m.Seq, "edit", m.Edit)
		sess, err := backend.Fork(context.Background(), registry.ForkRequest{SourceID: m.SessionID, AtSeq: m.Seq, Edit: m.Edit, Blocks: m.Blocks})
		if sess != nil {
			c.server.broadcastAgents()
		}
		if err != nil {
			if sess != nil {
				c.send(withCorr(map[string]any{"t": "ack", "sessionId": sess.ID, "error": err.Error()}, m.CorrID))
				return
			}
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "enter_terminal":
		backend, ok := c.server.opts.Registry.(interface {
			EnterTerminal(context.Context, string, bool) error
		})
		if !ok {
			c.commandError(m, errors.New("terminal handoff is unsupported"))
			return
		}
		if err := backend.EnterTerminal(context.Background(), m.SessionID, m.InterruptFirst); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "leave_terminal":
		backend, ok := c.server.opts.Registry.(interface {
			LeaveTerminal(context.Context, string) error
		})
		if !ok {
			c.commandError(m, errors.New("terminal handoff is unsupported"))
			return
		}
		if err := backend.LeaveTerminal(context.Background(), m.SessionID); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "shell_open":
		backend, ok := c.server.opts.Registry.(interface {
			OpenUserShell(string, uint16, uint16) error
		})
		if !ok {
			c.commandError(m, errors.New("user shell is unsupported"))
			return
		}
		if m.Cols < 0 || m.Cols > 65535 || m.Rows < 0 || m.Rows > 65535 {
			c.commandError(m, errors.New("invalid terminal size"))
			return
		}
		if err := backend.OpenUserShell(m.SessionID, uint16(m.Cols), uint16(m.Rows)); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "auth_terminal":
		backend, ok := c.server.opts.Registry.(interface {
			OpenAuthTerminal(context.Context, string, string, uint16, uint16) error
		})
		if !ok {
			c.commandError(m, errors.New("agent sign-in is unsupported"))
			return
		}
		if m.MethodID == "" || m.Cols < 0 || m.Cols > 65535 || m.Rows < 0 || m.Rows > 65535 {
			c.commandError(m, errors.New("auth_terminal needs methodId and a valid terminal size"))
			return
		}
		// May wake a hibernated agent to learn its sign-in methods.
		if err := backend.OpenAuthTerminal(context.Background(), m.SessionID, m.MethodID, uint16(m.Cols), uint16(m.Rows)); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "shell_input":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		data, err := base64.StdEncoding.DecodeString(m.BytesB64)
		if err != nil {
			c.commandError(m, errors.New("invalid base64 input"))
			return
		}
		if err := sess.UserShellInput(data); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "shell_resize":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if m.Cols < 1 || m.Cols > 65535 || m.Rows < 1 || m.Rows > 65535 {
			c.commandError(m, errors.New("invalid terminal size"))
			return
		}
		if err := sess.UserShellResize(uint16(m.Cols), uint16(m.Rows)); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "shell_close":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		sess.CloseUserShell()
		c.commandAck(m, sess.ID)
	case "prompt", "steer", "aside":
		c.handlePromptRequest(m)
	case "remove_queued_prompt":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if m.PromptID == "" || !sess.RemoveQueuedPrompt(m.PromptID) {
			c.commandError(m, errors.New("queued prompt not found"))
			return
		}
		c.commandAck(m, sess.ID)
	case "clear_prompt_queue":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		count := sess.ClearPromptQueue()
		c.send(withCorr(map[string]any{"t": "ack", "sessionId": sess.ID, "cleared": count}, m.CorrID))
	case "set_rate_limit_auto_continue":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if err := sess.SetRateLimitAutoContinue(m.Enabled, m.Message); err != nil {
			slog.Warn("browser wake-up request rejected", "session_id", sess.ID, "enabled", m.Enabled, "error", err)
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
		slog.Debug("browser wake-up request acknowledged", "session_id", sess.ID, "enabled", m.Enabled, "has_queued_message", m.Message != "")
	case "interrupt_and_clear_queue":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		count := sess.ClearPromptQueue()
		if err := sess.Interrupt(); err != nil {
			c.commandError(m, err)
			return
		}
		c.send(withCorr(map[string]any{"t": "ack", "sessionId": sess.ID, "cleared": count}, m.CorrID))
	case "input":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		data, err := base64.StdEncoding.DecodeString(m.BytesB64)
		if err != nil {
			c.commandError(m, errors.New("invalid base64 input"))
			return
		}
		if err := sess.SendInput(data); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "resize":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if m.Cols < 1 || m.Cols > 65535 || m.Rows < 1 || m.Rows > 65535 {
			c.commandError(m, errors.New("invalid terminal size"))
			return
		}
		if err := sess.Resize(uint16(m.Cols), uint16(m.Rows)); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "permission_response":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if err := sess.RespondPermission(m.ReqID, m.OptionID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "elicitation_response":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if err := sess.RespondElicitation(m.ReqID, elicitation.Answer{Action: m.Action, Content: m.Content}, m.FederationOrigin); err != nil {
			slog.Warn("elicitation answer refused", "session_id", sess.ID, "req_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin, "error", err)
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "interrupt":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if err := sess.Interrupt(); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "subagent_send_to_parent":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		delivery, err := c.server.opts.Registry.SubagentSendToParent(context.Background(), m.SessionID, m.Text)
		if err != nil {
			c.commandError(m, err)
			return
		}
		c.send(withCorr(map[string]any{"t": "ack", "sessionId": m.SessionID, "ok": true, "delivery": delivery}, m.CorrID))
	case "set_mode":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if m.ModeID == "" {
			c.commandError(m, errors.New("modeId is required"))
			return
		}
		if err := c.server.opts.Registry.SetMode(context.Background(), sess.ID, m.ModeID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "set_config_option":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if m.ConfigID == "" || m.Value == nil {
			c.commandError(m, errors.New("configId and value are required"))
			return
		}
		if err := c.server.opts.Registry.SetConfigOption(context.Background(), sess.ID, m.ConfigID, m.Value); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, sess.ID)
	case "spawn_agent":
		// The adapter may retain a context derived from spawnCtx, so stop
		// forwarding reports once the spawn has been acknowledged.
		var spawnDone atomic.Bool
		spawnCtx := progress.With(context.Background(), func(phase string) {
			if spawnDone.Load() {
				return
			}
			slog.Info("spawn progress", "corr_id", strings.Trim(string(m.CorrID), `"`), "agent", m.Spec.Agent, "phase", phase)
			c.send(withCorr(map[string]any{"t": "spawn_progress", "phase": phase}, m.CorrID))
		})
		sess, err := c.server.launch(spawnCtx, m.Spec)
		spawnDone.Store(true)
		if err != nil {
			c.commandError(m, err)
			return
		}
		if c.server.opts.Federation != nil {
			c.server.broadcastAgents()
		}
		c.commandAck(m, sess.ID)
		// The spawn recorded a profile use; refresh every cached palette.
		c.server.broadcastProfiles("spawn_agent")
	case "list_attention":
		c.sendAttention(m.CorrID)
	case "list_system_notifications":
		// Pick up any host that connected before this parent cached its
		// notifications; the reply below carries whatever is already known.
		go c.server.syncHostNotifications()
		c.sendSystemNotifications(m.CorrID)
	case "list_mcp_servers", "begin_mcp_auth", "sign_out_mcp_server", "recheck_mcp_server":
		c.handleMCPAuth(m)
	case "list_agent_distributions":
		if c.server.opts.AgentDistributions == nil {
			c.send(withCorr(map[string]any{"t": "agent_distributions", "error": "managed ACP adapters are unavailable"}, m.CorrID))
			return
		}
		items, err := c.server.opts.AgentDistributions(context.Background())
		if err != nil {
			c.send(withCorr(map[string]any{"t": "agent_distributions", "error": err.Error()}, m.CorrID))
			return
		}
		reply := map[string]any{"t": "agent_distributions", "adapters": items}
		if c.server.opts.ACPForkRebaseProfile != nil {
			reply["rebaseProfile"] = c.server.opts.ACPForkRebaseProfile()
		}
		c.send(withCorr(reply, m.CorrID))
	case "set_acp_fork_rebase_profile":
		if c.server.opts.SetACPForkRebaseProfile == nil {
			c.commandError(m, errors.New("the ACP fork rebase profile cannot be changed on this host"))
			return
		}
		if _, err := c.server.opts.SetACPForkRebaseProfile(m.Profile); err != nil {
			slog.Warn("set ACP fork rebase profile failed", "profile", m.Profile, "error", err)
			c.commandError(m, err)
			return
		}
		c.commandAck(m, "")
	case "install_agent_distribution":
		if c.server.opts.InstallAgentDistribution == nil {
			c.commandError(m, errors.New("managed ACP adapters are unavailable"))
			return
		}
		if m.Agent == "" || m.Version == "" {
			c.commandError(m, errors.New("agent and version are required"))
			return
		}
		if err := c.server.opts.InstallAgentDistribution(context.Background(), m.Agent, m.Version); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, "")
	case "attention_update":
		if hostID, localID, ok := SplitRemoteSessionID(m.NotificationID); ok {
			m.HostID, m.NotificationID = hostID, localID
			c.forwardFederation(m)
			return
		}
		if c.server.opts.UpdateAttention == nil {
			c.commandError(m, errors.New("notification menus are unavailable"))
			return
		}
		if err := c.server.opts.UpdateAttention(context.Background(), AttentionUpdate{ID: m.NotificationID,
			Action: m.Action, Until: m.Until, Bin: m.Bin, Rank: m.Rank, Version: m.AttentionVersion}); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, "")
	case "system_notification_action":
		// A host-namespaced ID belongs to the daemon that raised it, whose
		// own update service owns the install/restart sequence.
		if hostID, localID, ok := SplitRemoteSessionID(m.NotificationID); ok {
			m.HostID, m.NotificationID = hostID, localID
			c.forwardFederation(m)
			return
		}
		if c.server.opts.NotificationAction == nil {
			c.commandError(m, errors.New("notification actions are unavailable"))
			return
		}
		sessionID, err := c.server.opts.NotificationAction(context.Background(), m.NotificationID, m.Action)
		if err != nil {
			c.commandError(m, err)
			return
		}
		if sessionID != "" {
			// The action spawned a session (the updater's setup agent) outside
			// the spawn commands. Other browsers, and a federation parent whose
			// view of this host is the snapshot carried by this broadcast, learn
			// of it only here. Broadcast before the ack so the snapshot leaves
			// ahead of the reply a parent will focus the returned ID from.
			slog.Info("notification action spawned session", "notification_id", m.NotificationID, "action", m.Action, "session_id", sessionID)
			c.server.broadcastAgents()
		}
		c.commandAck(m, sessionID)
		if c.server.opts.Federation != nil {
			c.send(map[string]any{"t": "hosts", "hosts": c.server.hostsFor(c.scope)})
		}
	case "get_spawn_options":
		// The probe launches an ACP process and may first wait to provision the
		// agent's distribution. Inline, that wait stops this socket's reader, so
		// even pings go unanswered and the browser reports the daemon as hung.
		go c.spawnOptions(m)
	case "capture_snapshot":
		snap, err := c.server.opts.Registry.CaptureSnapshot(context.Background(), m.SessionID, browserIDOf(m), m.Name)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "snapshots", "error": err.Error()}, m.CorrID))
			return
		}
		snaps, _ := c.server.opts.Registry.ListSnapshots()
		c.send(withCorr(map[string]any{"t": "snapshots", "captured": snap, "snapshots": snaps}, m.CorrID))
	case "list_snapshots":
		snaps, err := c.server.opts.Registry.ListSnapshots()
		if err != nil {
			c.send(withCorr(map[string]any{"t": "snapshots", "error": err.Error()}, m.CorrID))
			return
		}
		c.send(withCorr(map[string]any{"t": "snapshots", "snapshots": snaps}, m.CorrID))
	case "delete_snapshot":
		if err := c.server.opts.Registry.DeleteSnapshot(m.ID); err != nil {
			c.send(withCorr(map[string]any{"t": "snapshots", "error": err.Error()}, m.CorrID))
			return
		}
		snaps, _ := c.server.opts.Registry.ListSnapshots()
		c.send(withCorr(map[string]any{"t": "snapshots", "snapshots": snaps}, m.CorrID))
	case "list_profiles":
		if m.All {
			// Older daemons ignore "all" and answer the per-project form
			// below; clients detect that by the missing recentByProject.
			if msg, err := c.server.allProfilesMessage(); err == nil {
				c.send(withCorr(msg, m.CorrID))
				return
			} else {
				slog.Warn("batch profile listing failed; answering per-project", "error", err)
			}
		}
		profiles, recent, err := c.server.opts.Registry.ListProfiles(m.Project)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "profiles", "error": err.Error()}, m.CorrID))
			return
		}
		c.send(withCorr(map[string]any{"t": "profiles", "profiles": profiles, "recent": recent, "project": m.Project}, m.CorrID))
	case "rename_profile":
		if err := c.server.opts.Registry.RenameProfile(m.ID, m.Name); err != nil {
			c.send(withCorr(map[string]any{"t": "profiles", "error": err.Error()}, m.CorrID))
			return
		}
		profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
		c.send(withCorr(map[string]any{"t": "profiles", "profiles": profiles, "recent": recent, "project": m.Project}, m.CorrID))
		c.server.broadcastProfiles("rename_profile")
	case "reorder_session":
		if err := c.server.opts.Registry.Reorder(m.SessionID, m.TargetSessionID, m.After); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "rename_agent":
		if err := c.server.opts.Registry.Rename(m.SessionID, m.Name); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "resolve_name_suggestion":
		if err := c.server.opts.Registry.ResolveNameSuggestion(m.SessionID, m.Accept); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "generate_agent_name":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if _, err := c.server.opts.Registry.GenerateName(c.ctx, m.SessionID); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "mark_session_read":
		changed, err := c.server.opts.Registry.MarkRead(m.SessionID, m.Seq)
		if err != nil {
			c.commandError(m, err)
			return
		}
		if c.server.opts.OnSessionRead != nil {
			c.server.opts.OnSessionRead(m.SessionID, m.Seq)
		}
		// The marker rides in agent summaries, which a federation host also
		// relays to its parent, so acknowledging a turn on any UI clears it on
		// every other one.
		if changed {
			c.server.broadcastAgents()
		}
		c.commandAck(m, m.SessionID)
	case "set_audio_enabled":
		if err := c.server.opts.Registry.SetAudioEnabled(m.SessionID, m.Enabled); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "set_audio_focus":
		c.setAudioFocus(m)
	case "list_agent_links", "set_agent_link", "delete_agent_link", "delete_session_link", "set_agent_listed", "get_messaging_state", "set_messaging_paused", "find_message_session":
		c.handleMessaging(m)
	case "session_lineage", "sessions_started_by":
		c.handleLineage(m)
	case "agent_directory", "agent_message_deliver", "agent_link_request", "agent_message_pull", "agent_message_pull_ack":
		// Delivery steers or queues into an agent and a link request raises an
		// approval; neither should hold up this connection's other commands.
		go c.handleMessaging(m)
	case "render_message_audio":
		// Rendering waits on a language model and a TTS provider. A federated
		// parent multiplexes every command for this host over one loopback
		// connection, so rendering inline stalls its snapshots and playback
		// commands until they time out.
		go c.renderMessageAudio(m)
	case "inference_settings":
		// Listing fallback hosts may wait for one that does not answer.
		go c.inferenceSettings(m)
	case "inference_usage":
		go c.inferenceUsage(m)
	case "list_inference_models", "inference_embed", "inference_chat", "inference_decide":
		// Inference waits on a model endpoint; keep it off the read loop for
		// the same reason as audio rendering.
		go c.handleInference(m)
	case "get_asset":
		c.getAsset(m)
	case "has_upload_directory", "save_upload", "put_asset":
		c.handleUploadStorage(m)
	case "set_audio_position":
		updatedAt, err := c.server.opts.Registry.SetAudioPosition(m.SessionID, m.Seq, m.PositionMs)
		if err != nil {
			c.commandError(m, err)
			return
		}
		// The sending client already knows its own position (it's the one
		// driving playback); broadcasting back to it would just fight its
		// local clock with a slightly-stale echo. Other connections watching
		// the same agent (a second device, or a background rail view) do
		// need this to keep a resumed player in sync, so they get it.
		c.server.broadcastAudioPosition(m.SessionID, m.Seq, m.PositionMs, updatedAt, c)
		c.commandAck(m, m.SessionID)
	case "forget_profile":
		if err := c.server.opts.Registry.ForgetProfile(m.ID, m.Project); err != nil {
			c.send(withCorr(map[string]any{"t": "profiles", "error": err.Error()}, m.CorrID))
			return
		}
		profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
		c.send(withCorr(map[string]any{"t": "profiles", "profiles": profiles, "recent": recent, "project": m.Project}, m.CorrID))
		c.server.broadcastProfiles("forget_profile")
	case "delete_profile":
		if err := c.server.opts.Registry.DeleteProfile(m.ID); err != nil {
			c.send(withCorr(map[string]any{"t": "profiles", "error": err.Error()}, m.CorrID))
			return
		}
		profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
		c.send(withCorr(map[string]any{"t": "profiles", "profiles": profiles, "recent": recent, "project": m.Project}, m.CorrID))
		c.server.broadcastProfiles("delete_profile")
	case "list_paddlers", "paddler_files", "paddler_history", "paddler_details":
		go c.handlePaddlers(m)
	case "paddler_create", "paddler_register", "paddler_action", "paddler_rename", "paddler_reorder", "paddler_update", "paddler_settings", "paddler_revert", "paddler_promote", "paddler_proposal_resolve", "paddler_inbox_dismiss", "paddler_file_grant_revoke":
		c.handlePaddlers(m)
	case "telegram_admin":
		go c.handleTelegramAdmin(m)
	case "people_admin":
		c.handlePeopleAdmin(m)
	case "invite_create", "invite_check", "invite_redeem", "invite_list", "invite_revoke", "relay_settings":
		go c.handleInvite(m)
	case "hold_message", "held_messages", "held_remove", "held_resume":
		go c.handleHeld(m)
	case "host_pair_create", "host_pair_check", "host_pair_redeem", "host_pair_confirm", "host_links", "host_link_access", "host_link_unpair",
		"host_move", "host_move_offer", "host_move_cancel", "host_remove":
		go c.handleHostLink(m)
	case "introduction_create", "introduction_accept":
		go c.handleIntroduction(m)
	case "dashboard_access":
		c.handleDashboardAccess(m)
	case "read_events", "read_turn", "read_attention", "mark_turn_handled":
		go c.handleHostRequest(m)
	case "paddler_script_report":
		go c.handleRemoteScriptReport(m)
	case "list_orchestration", "trigger_resolve", "trigger_action", "timer_cancel", "intent_cancel", "list_collections":
		c.handleOrchestration(m)
	case "quick_send", "quick_send_launch", "quick_send_states", "quick_send_upload", "get_quick_send", "set_quick_send_default", "quick_send_used":
		c.handleQuickSend(m)
	case "list_cleanup":
		// Inspecting every worktree runs git many times; keep it off the read loop.
		go c.listCleanup(m)
	case "cleanup_disk_usage":
		go c.cleanupDiskUsage(m)
	case "cleanup_action":
		c.cleanupAction(m)
	case "get_close_preview":
		preview, err := c.server.opts.Registry.ClosePreview(context.Background(), m.SessionID)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "close_preview", "error": err.Error()}, m.CorrID))
			return
		}
		if preview == nil {
			// Already closed (e.g. a stale list on another client or relay):
			// nothing is at risk, so let the close go through as a no-op.
			slog.Info("close preview for session that is already gone", "session_id", m.SessionID)
			preview = &workspace.ClosePreview{}
		}
		c.send(withCorr(map[string]any{"t": "close_preview", "preview": preview}, m.CorrID))
	case "get_diff":
		diff, err := c.server.opts.Registry.Diff(context.Background(), m.SessionID)
		if err != nil {
			c.send(withCorr(map[string]any{"t": "diff", "error": err.Error()}, m.CorrID))
			return
		}
		c.send(withCorr(map[string]any{"t": "diff", "diff": diff}, m.CorrID))
	case "close_agent":
		deleteWorktree := true
		if m.DeleteWorktree != nil {
			deleteWorktree = *m.DeleteWorktree
		}
		slog.Info("closing agent", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "deinit_submodules", m.DeinitSubmodules)
		children := c.server.opts.Registry.SubagentIDs(m.SessionID)
		closed, err := c.server.opts.Registry.Close(context.Background(), m.SessionID, m.Force, deleteWorktree, m.DeinitSubmodules)
		if err != nil {
			slog.Warn("close agent failed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "deinit_submodules", m.DeinitSubmodules, "error", err)
			c.commandError(m, err)
			return
		}
		if !closed {
			// Deleting a session that is already gone is the outcome the user
			// asked for. Re-announce the close so any stale view drops it.
			slog.Info("close agent found no open session; treating as already closed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree)
		}
		slog.Info("agent closed", "session_id", m.SessionID, "force", m.Force, "delete_worktree", deleteWorktree, "subagents", len(children))
		c.server.broadcastClosed(m.SessionID)
		for _, child := range children {
			c.server.broadcastClosed(child)
		}
		if c.server.opts.Federation != nil || len(children) > 0 {
			c.server.broadcastAgents()
		}
		c.commandAck(m, m.SessionID)
	case "browser_control":
		if c.server.opts.Browser == nil {
			c.commandError(m, errors.New("browser subsystem disabled"))
			return
		}
		if _, ok := c.requireSession(m); !ok {
			return
		}
		key, ok := c.browserKey(m)
		if !ok {
			return
		}
		switch m.Action {
		case "grab":
			c.server.opts.Browser.Grab(key)
		case "release":
			ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
			err := c.server.opts.Browser.ReleaseContext(ctx, key)
			cancel()
			if err != nil {
				c.commandError(m, err)
				return
			}
		default:
			c.commandError(m, errors.New("invalid browser control action"))
			return
		}
		c.commandAck(m, m.SessionID)
	case "browser_dialog":
		// A JavaScript dialog blocks the agent and the human alike, so either
		// may answer it without holding control.
		if c.server.opts.Browser == nil {
			c.commandError(m, errors.New("browser subsystem disabled"))
			return
		}
		if _, ok := c.requireSession(m); !ok {
			return
		}
		key, ok := c.browserKey(m)
		if !ok {
			return
		}
		if m.Action != "accept" && m.Action != "dismiss" {
			c.commandError(m, errors.New("action must be accept or dismiss"))
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		defer cancel()
		dialog, err := c.server.opts.Browser.HandleDialog(ctx, key, m.Event.TargetID, m.Action == "accept", m.Event.Text)
		if err != nil {
			slog.Warn("browser dialog answer from viewer failed", "session_id", m.SessionID, "browser_id", browserIDOf(m), "target_id", m.Event.TargetID, "error", err)
			c.commandError(m, err)
			return
		}
		slog.Info("browser dialog answered from viewer", "session_id", m.SessionID, "browser_id", browserIDOf(m), "target_id", dialog.TargetID, "type", dialog.Type, "action", m.Action)
		c.commandAck(m, m.SessionID)
	case "restart_browser":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
		defer cancel()
		if err := c.server.opts.Registry.RestartBrowser(ctx, m.SessionID, browserIDOf(m), m.SnapshotID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "set_browser_window":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		// A running browser relaunches on its profile and reopens its pages.
		ctx, cancel := context.WithTimeout(c.ctx, 45*time.Second)
		defer cancel()
		if err := c.server.opts.Registry.SetBrowserWindow(ctx, m.SessionID, browserIDOf(m), m.Window); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "set_browser_grant":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if err := c.server.opts.Registry.SetBrowserGrant(m.SessionID, m.SnapshotID, m.Enabled); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "close_browser_instance":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
		defer cancel()
		if err := c.server.opts.Registry.CloseInstance(ctx, m.SessionID, m.BrowserID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "dismiss_takeover":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if c.server.opts.DismissTakeover == nil {
			c.commandError(m, errors.New("browser subsystem disabled"))
			return
		}
		if err := c.server.opts.DismissTakeover(m.SessionID, m.ReqID); err != nil {
			slog.Warn("dismiss takeover failed", "session_id", m.SessionID, "reqId", m.ReqID, "err", err)
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "resolve_secret":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if c.server.opts.ResolveSecret == nil {
			c.commandError(m, errors.New("secret requests are unavailable"))
			return
		}
		if m.Action != "approve" && m.Action != "deny" {
			c.commandError(m, errors.New("action must be approve or deny"))
			return
		}
		if err := c.server.opts.ResolveSecret(m.SessionID, m.ReqID, []byte(m.Secret), m.Action == "deny"); err != nil {
			slog.Warn("resolve secret request failed", "session_id", m.SessionID, "request_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin, "err", err)
			c.commandError(m, err)
			return
		}
		slog.Info("secret request resolved by user", "session_id", m.SessionID, "request_id", m.ReqID, "action", m.Action, "origin_host", m.FederationOrigin)
		c.commandAck(m, m.SessionID)
	case "resolve_browser_instance":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if c.server.opts.ResolveBrowserInstance == nil {
			c.commandError(m, errors.New("browser subsystem disabled"))
			return
		}
		if m.Action != "approve" && m.Action != "deny" {
			c.commandError(m, errors.New("action must be approve or deny"))
			return
		}
		// Approval launches Chromium before acknowledging, which can take a
		// while on a cold profile copy.
		ctx, cancel := context.WithTimeout(c.ctx, 45*time.Second)
		defer cancel()
		if err := c.server.opts.ResolveBrowserInstance(ctx, m.SessionID, m.ID, m.Action == "approve", m.SnapshotID, m.Always); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAck(m, m.SessionID)
	case "restart_harness":
		if _, ok := c.requireSession(m); !ok {
			return
		}
		if err := c.server.opts.Registry.RestartHarness(context.Background(), m.SessionID); err != nil {
			c.commandError(m, err)
			return
		}
		c.server.broadcastAgents()
		c.commandAck(m, m.SessionID)
	case "browser_pages", "browser_select_page", "browser_new_page", "browser_close_page":
		if c.server.opts.Browser == nil {
			c.send(withCorr(map[string]any{"t": "browser_pages", "sessionId": m.SessionID, "error": "browser subsystem disabled"}, m.CorrID))
			return
		}
		if _, ok := c.requireSession(m); !ok {
			return
		}
		key, ok := c.browserKey(m)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
		defer cancel()
		var pages browser.BrowserPages
		var shared *browser.SharedBrowser
		var err error
		switch m.T {
		case "browser_new_page":
			err = c.server.opts.Browser.OpenUserPage(ctx, key)
		case "browser_close_page":
			err = c.server.opts.Browser.CloseUserPage(ctx, key, m.Event.TargetID)
		}
		if err == nil {
			shared, err = c.server.opts.Browser.SharedBrowser(ctx, key)
		}
		if err == nil && m.T == "browser_select_page" {
			err = shared.SelectPage(ctx, m.Event.TargetID)
		}
		if err == nil {
			pages, err = shared.Pages(ctx)
		}
		reply := map[string]any{"t": "browser_pages", "sessionId": m.SessionID, "browserId": browserIDOf(m), "data": pages}
		if err != nil {
			slog.Warn("browser viewer command failed", "session_id", m.SessionID, "browser_id", browserIDOf(m), "command", m.T, "error", err)
			reply["error"] = err.Error()
		}
		c.send(withCorr(reply, m.CorrID))
	case "browser_input":
		if c.server.opts.Browser == nil {
			c.commandError(m, errors.New("browser subsystem disabled"))
			return
		}
		if _, ok := c.requireSession(m); !ok {
			return
		}
		// Preserve input order. In particular, a release must never overtake a
		// press or race a synthetic click on separate goroutines.
		timeout := 2 * time.Second
		if m.Event.Kind == "navigate" || m.Event.Kind == "back" || m.Event.Kind == "forward" || m.Event.Kind == "reload" {
			timeout = 15 * time.Second
		}
		key, ok := c.browserKey(m)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(c.ctx, timeout)
		err := c.server.opts.Browser.DispatchUserInput(ctx, key, m.Event)
		cancel()
		if err != nil {
			c.commandError(m, err)
			return
		}
		if len(m.CorrID) > 0 && string(m.CorrID) != "null" {
			c.commandAck(m, m.SessionID)
		}
	case "add_annotation":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		now := time.Now().UnixMilli()
		ann := store.Annotation{
			ID:        "ann-" + randHex(8),
			SessionID: sess.ID,
			Seq:       m.Seq,
			Role:      m.Role,
			Quote:     m.Quote,
			Comment:   m.Comment,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := c.server.opts.Registry.UpsertAnnotation(ann); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAnnotationAck(m, sess.ID)
	case "update_annotation":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		annotations, err := c.server.opts.Registry.ListAnnotations(sess.ID)
		if err != nil {
			c.commandError(m, err)
			return
		}
		var found *store.Annotation
		for i := range annotations {
			if annotations[i].ID == m.ID {
				found = &annotations[i]
				break
			}
		}
		if found == nil {
			c.commandError(m, errors.New("no such annotation: "+m.ID))
			return
		}
		found.Comment = m.Comment
		found.UpdatedAt = time.Now().UnixMilli()
		if err := c.server.opts.Registry.UpsertAnnotation(*found); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAnnotationAck(m, sess.ID)
	case "delete_annotation":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if err := c.server.opts.Registry.DeleteAnnotation(m.ID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAnnotationAck(m, sess.ID)
	case "clear_annotations":
		sess, ok := c.requireSession(m)
		if !ok {
			return
		}
		if _, err := c.server.opts.Registry.ClearAnnotations(sess.ID); err != nil {
			c.commandError(m, err)
			return
		}
		c.commandAnnotationAck(m, sess.ID)
	case "merge_back":
		c.send(withCorr(map[string]any{"t": "ack", "sessionId": m.SessionID, "error": "merge_back not implemented yet"}, m.CorrID))
	default:
		c.send(withCorr(map[string]any{"t": "ack", "error": m.T + " not implemented yet"}, m.CorrID))
	}
}

// startSearch answers search_sessions off the command queue, so neither other
// commands nor the next keystroke's search wait for it. cancel_search with the
// same searchId stops it; the ID is looked up daemon-wide because a federated
// search and its cancellation may arrive on different connections.
func (c *connection) startSearch(m clientMessage) {
	backend, ok := c.server.opts.Registry.(interface {
		SearchSessions(context.Context, registry.SessionSearchQuery) (registry.SessionSearchResponse, error)
	})
	if !ok {
		c.send(withCorr(map[string]any{"t": "session_search", "error": "session history search is unsupported"}, m.CorrID))
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	if m.SearchID != "" {
		c.server.searches.Store(m.SearchID, &cancel)
	}
	go func() {
		defer cancel()
		if m.SearchID != "" {
			defer c.server.searches.CompareAndDelete(m.SearchID, &cancel)
		}
		found, err := backend.SearchSessions(ctx, registry.SessionSearchQuery{
			Query: m.Query, Limit: m.Limit, MaxHitsPerSession: m.MaxHits, TextOnly: m.TextOnly,
		})
		if err != nil {
			c.send(withCorr(map[string]any{"t": "session_search", "error": err.Error()}, m.CorrID))
			return
		}
		reply := map[string]any{"t": "session_search", "query": m.Query, "results": found.Results}
		if found.SemanticPending {
			reply["semanticPending"] = true
		}
		c.send(withCorr(reply, m.CorrID))
	}()
}

// forwardFederation carries a host-qualified browser request over the
// persistent child tunnel. The child's loopback bridge returns the ordinary
// browser response unchanged, which preserves commands added after this code.
// asyncForwards are commands routed to a remote host concurrently with the
// connection's other commands: read-only listings, and invite commands, which
// may wait long for another host. Their replies are correlated or idempotent
// snapshots, so reordering them is harmless.
var asyncForwards = map[string]bool{
	"invite_create": true, "invite_check": true, "invite_redeem": true, "invite_list": true, "invite_revoke": true, "relay_settings": true,
	"hold_message": true, "held_messages": true, "held_remove": true, "held_resume": true,
	"host_pair_create": true, "host_pair_check": true, "host_pair_redeem": true, "host_links": true, "host_move": true, "host_remove": true,
	"introduction_create": true, "introduction_accept": true,
	"list_dirs": true, "list_profiles": true, "list_agent_catalog": true,
	"list_sessions": true, "search_sessions": true, "cancel_search": true, "history_status": true, "embedding_status": true,
	"inference_settings": true, "inference_usage": true,
	"get_messaging_state": true, "find_message_session": true, "list_agent_links": true, "new_repo_session_targets": true,
	"session_lineage": true, "sessions_started_by": true,
	"read_events": true, "read_turn": true, "read_attention": true, "mark_turn_handled": true,
	"list_system_notifications": true,
	"list_attention":            true,
	"list_host_metrics":         true,
	"list_artifacts":            true,
	"list_cleanup":              true,
	"cleanup_disk_usage":        true,
	"list_paddlers":             true,
	"list_automation":           true,
	"list_orchestration":        true,
	"paddler_files":             true,
	"paddler_history":           true,
	"paddler_details":           true,
	"quick_send_states":         true,
	"list_artifact_revisions":   true,
	"get_artifact_revision":     true,
	"dashboard_read":            true,
}

func (c *connection) forwardFederation(m clientMessage) {
	if !c.server.sees(c.scope)(m.HostID) {
		slog.Warn("refused a command for a host outside the connection's scope", "connection_id", c.id, "scope", c.scope, "type", m.T, "host_id", m.HostID, "origin", m.FederationOrigin)
		c.commandError(m, fmt.Errorf("unknown host %q", m.HostID))
		return
	}
	// Reserve at the parent as well: older children may ignore requestId.
	// A lost federation result remains uncertain rather than forwarding twice.
	requestKey := ""
	if m.RequestID != "" && (m.T == "prompt" || m.T == "steer" || m.T == "aside") {
		db := c.server.opts.PromptRequests
		if db == nil || len(m.RequestID) > 128 {
			c.commandError(m, errors.New("prompt deduplication unavailable"))
			return
		}
		requestKey = remoteSessionID(m.HostID, m.SessionID)
		payload, _ := json.Marshal([]any{m.T, m.Text, m.Blocks, m.IncludeQueue})
		hash := sha256.Sum256(payload)
		claimed, result, err := db.ClaimPromptRequest(requestKey, m.RequestID, hex.EncodeToString(hash[:]))
		if err != nil {
			c.commandError(m, err)
			return
		}
		if !claimed {
			var reply map[string]any
			if err := json.Unmarshal([]byte(result), &reply); err != nil {
				c.commandError(m, err)
				return
			}
			slog.Info("duplicate remote prompt reconciled", "session_id", requestKey, "request_id", m.RequestID)
			c.send(withCorr(reply, m.CorrID))
			return
		}
	}

	if c.server.opts.Federation == nil {
		c.commandError(m, errors.New("remote hosts are unavailable"))
		return
	}
	hostID := m.HostID
	routeLogArgs := []any{"type", m.T, "host_id", hostID, "session_id", m.SessionID}
	routedDeleteWorktree := true
	if m.DeleteWorktree != nil {
		routedDeleteWorktree = *m.DeleteWorktree
	}
	if m.T == "close_agent" {
		routeLogArgs = append(routeLogArgs, "force", m.Force, "delete_worktree", routedDeleteWorktree, "deinit_submodules", m.DeinitSubmodules)
	}
	slog.Info("routing browser command to remote host", routeLogArgs...)
	if m.T == "spawn_agent" && m.Spec.HandoffFrom != "" {
		if sourceHostID, sourceSessionID, ok := SplitRemoteSessionID(m.Spec.HandoffFrom); ok {
			if sourceHostID != hostID {
				c.commandError(m, fmt.Errorf("hand-off source is on host %s, not target host %s", sourceHostID, hostID))
				return
			}
			// The destination daemon knows its session by the host-local id.
			m.Spec.HandoffFrom = sourceSessionID
		}
	}
	remoteID := ""
	if m.SessionID != "" {
		remoteID = remoteSessionID(hostID, m.SessionID)
	}
	if m.T == "subscribe" && remoteID != "" {
		// The child sends the replay snapshot before its correlated subscribe
		// acknowledgement, so install the filter before making the call.
		c.mu.Lock()
		c.remoteSubs[remoteID] = struct{}{}
		c.mu.Unlock()
	}
	// The child must execute locally; prevent its own wsserver from treating
	// this already-routed request as another federation hop.
	m.HostID, m.Spec.HostID = "", ""
	// A relayed command keeps its original requester, so the host that
	// executes it applies its access policy to that host, not to this relay.
	origin := m.FederationOrigin
	m.FederationOrigin = ""
	if origin == "" {
		for _, notice := range c.server.linkRelayedMentions(hostID, &m) {
			c.send(map[string]any{"t": "notice", "text": notice})
		}
	}
	payload, err := json.Marshal(m)
	if err != nil {
		c.commandError(m, err)
		return
	}
	callTimeout := 30 * time.Second
	switch m.T {
	case "spawn_agent", "spawn_new_repo_session", "spawn_new_paddler_session", "dashboard_spawn", "fork_session", "system_notification_action":
		// A remote spawn may install the agent runtime before acknowledging.
		// Notification actions can spawn too (the updater's setup agent) or
		// download and verify a release, so they get the same budget rather
		// than reporting a timeout for work the child goes on to finish.
		callTimeout = 10 * time.Minute
		if m.Spec.Paddler != nil {
			callTimeout = paddlerLaunchTimeout + time.Minute
		}
	case "get_spawn_options":
		// The options probe starts the agent's harness, so on a host whose
		// managed distribution changed it first builds the fork from source
		// and installs it, which takes minutes. The child finishes that work
		// regardless; a short deadline only fails the spawn that waited on it.
		callTimeout = 10 * time.Minute
	case "restart_harness", "generate_agent_name", "auth_terminal":
		// A restart onto a changed managed distribution may build a fork from
		// source and install it before the replacement process starts, which
		// routinely takes minutes; a generated name may first start the local
		// title model. A short deadline reports failure for work the child
		// goes on to complete.
		callTimeout = 10 * time.Minute
	case "paddler_action":
		if m.Action == "new_session" {
			callTimeout = paddlerLaunchTimeout + time.Minute
		}
	case "subscribe":
		// The child serves every forwarded subscription on one loopback
		// socket, one at a time. A resubscribe burst after it restarts queues
		// behind replays slowed by agent restore, well past 30s in practice.
		callTimeout = 3 * time.Minute
	case "list_cleanup", "cleanup_disk_usage", "cleanup_action":
		// Inspecting every worktree, walking a large one for its size, or
		// removing it can each outlast the default; the child bounds them itself.
		callTimeout = 3 * time.Minute
	case "invite_create", "invite_check", "invite_redeem", "host_pair_create", "host_pair_check", "host_pair_redeem", "host_move", "introduction_create", "introduction_accept":
		// The host may wait for a relay and for a slow peer.
		callTimeout = inviteTimeout + 10*time.Second
	case "inference_embed", "resolve_secret":
		// Approving a vault request runs the Bitwarden CLI, which may sync.
		callTimeout = 2 * time.Minute
	case "inference_chat", "inference_decide":
		// The whole reply is generated before it crosses back.
		callTimeout = inference.ChatRemoteTimeout
	}
	callCtx, cancel := context.WithTimeout(federation.WithOrigin(context.Background(), origin), callTimeout)
	defer cancel()
	var request map[string]any
	if err := json.Unmarshal(payload, &request); err != nil {
		c.commandError(m, err)
		return
	}
	if m.SessionID != "" {
		request["agentId"] = m.SessionID
	}
	if m.T == "resume_session" && m.ExternalSessionID != "" {
		request["sessionId"] = m.ExternalSessionID
	}
	if m.T == "trigger_resolve" {
		// "spec" is the user's trigger edit here, not the spawn spec the
		// marshalled message carries under the same key.
		delete(request, "spec")
		if len(m.TriggerSpec) > 0 {
			request["spec"] = m.TriggerSpec
		}
	}
	payload, err = json.Marshal(request)
	if err != nil {
		c.commandError(m, err)
		return
	}
	response, err := c.server.opts.Federation.Call(callCtx, hostID, payload)
	if m.T == "system_notification_action" {
		// Whatever the action did (or failed to do because the entry was
		// already gone), the host's list may have changed. Re-read it rather
		// than trusting a push to arrive under this host's ID: hosts reached
		// through another daemon only push as part of that daemon's list.
		defer func() { go c.server.fetchHostNotifications(hostID) }()
	}
	if err != nil {
		if m.T == "subscribe" && remoteID != "" && errors.Is(err, context.DeadlineExceeded) {
			// The command reached a connected tunnel and is still queued on
			// the child, which will finish it and stream the replay and live
			// events as ordinary events. Dropping the filter here would discard
			// them, leaving this view frozen while commands keep working.
			slog.Warn("remote subscribe timed out; keeping live filter for the child's late replay", "host_id", hostID, "session_id", m.SessionID, "timeout", callTimeout)
			return
		}
		if m.T == "subscribe" && remoteID != "" && errors.Is(err, federation.ErrConnectionLost) {
			// The kept remoteSubs entry gets the client a resubscribe request
			// when the host reconnects, so there is nothing to report. Returning
			// now is what lets that resubscribe run: it queues behind this one.
			slog.Info("remote subscribe lost with its connection; resubscribing on reconnect", "host_id", hostID, "session_id", m.SessionID)
			return
		}
		// A failed subscribe keeps its remoteSubs entry: the client still wants
		// the session, and the entry is what gets it a resubscribe request once
		// the host is reachable again.
		slog.Warn("remote browser command failed", "type", m.T, "host_id", hostID, "session_id", m.SessionID, "error", err)
		c.commandError(m, err)
		return
	}
	slog.Info("remote browser command completed", "type", m.T, "host_id", hostID, "session_id", m.SessionID)
	var envelope map[string]any
	if err := json.Unmarshal(response, &envelope); err != nil {
		c.commandError(m, fmt.Errorf("remote host returned invalid protocol response: %w", err))
		return
	}
	if remoteErr, _ := envelope["error"].(string); remoteErr != "" {
		slog.Warn("remote browser command returned error", append(routeLogArgs, "error", remoteErr)...)
	}
	normalizeSessionEnvelope(envelope)
	// Parent corrIds are authoritative. A stale or malicious child response
	// must not satisfy a different browser request.
	if m.CorrID != nil {
		envelope["corrId"] = json.RawMessage(append([]byte(nil), m.CorrID...))
	}
	if sessionID, ok := envelope["sessionId"].(string); ok && sessionID != "" {
		envelope["sessionId"] = remoteSessionID(hostID, sessionID)
		envelope["agentId"] = envelope["sessionId"]
	}
	envelope["hostId"] = hostID
	// Annotation mutations return the authoritative list as part of their
	// correlated reply. Live broadcasts normally carry the same state, but a
	// federation event and command result travel on independent paths and the
	// result may overtake (or outlive) the event. Project the returned state as
	// an ordinary annotations message so the requesting parent UI cannot remain
	// stale while the child UI has already updated.
	if strings.HasSuffix(m.T, "_annotation") || m.T == "clear_annotations" {
		if annotations, ok := envelope["annotations"]; ok {
			c.send(map[string]any{
				"t":           "annotations",
				"sessionId":   envelope["sessionId"],
				"agentId":     envelope["agentId"],
				"hostId":      hostID,
				"annotations": annotations,
			})
			slog.Debug("projected remote annotation mutation result", "type", m.T, "host_id", hostID, "session_id", m.SessionID)
		}
	}
	if m.T == "unsubscribe" && remoteID != "" {
		c.mu.Lock()
		delete(c.remoteSubs, remoteID)
		c.mu.Unlock()
	}
	if requestKey != "" {
		encoded, _ := json.Marshal(envelope)
		if err := c.server.opts.PromptRequests.CompletePromptRequest(requestKey, m.RequestID, string(encoded)); err != nil {
			slog.Error("remote prompt receipt persistence failed", "session_id", requestKey, "request_id", m.RequestID, "error", err)
			c.commandError(m, errors.New("remote prompt receipt could not be saved; check the chat and queue before retrying"))
			return
		}
	}
	c.send(envelope)
}

// remoteSessionID namespaces a host-local identifier. Session IDs are the main
// use; system-notification IDs share the encoding so SplitRemoteSessionID can
// route an action back to the host that raised it. The parts stay readable
// on purpose — these IDs surface in the UI, and a host ID never contains the
// "~" separator (federation.ValidHostID enforces that), so the session ID is
// simply the remainder and may contain anything.
func remoteSessionID(hostID, sessionID string) string {
	// An intermediate already namespaces a descendant for its own browser.
	// Each higher layer must replace that namespace rather than wrapping it,
	// otherwise a three-hop fleet produces fed~A~fed~B~session and cannot
	// route a selected session back to the leaf cleanly.
	for {
		_, inner, ok := SplitRemoteSessionID(sessionID)
		if !ok {
			break
		}
		sessionID = inner
	}
	return remoteIDPrefix + hostID + "~" + sessionID
}

const remoteIDPrefix = "fed~"

// legacyRemoteIDPrefix is the original base64 encoding of the same pair. It is
// still decoded so IDs held by an already-open browser tab (or an in-flight
// notification action) keep routing after an upgrade.
const legacyRemoteIDPrefix = "federation~"

// SplitRemoteSessionID decodes a namespaced federated session ID back into the
// owning host and that host's local session ID.
func SplitRemoteSessionID(id string) (hostID, sessionID string, ok bool) {
	if rest, found := strings.CutPrefix(id, remoteIDPrefix); found {
		host, agent, split := strings.Cut(rest, "~")
		if !split || host == "" || agent == "" {
			return "", "", false
		}
		return host, agent, true
	}
	rest, found := strings.CutPrefix(id, legacyRemoteIDPrefix)
	if !found {
		return "", "", false
	}
	encodedHost, encodedAgent, split := strings.Cut(rest, "~")
	if !split {
		return "", "", false
	}
	host, err := base64.RawURLEncoding.DecodeString(encodedHost)
	if err != nil || len(host) == 0 {
		return "", "", false
	}
	agent, err := base64.RawURLEncoding.DecodeString(encodedAgent)
	if err != nil || len(agent) == 0 {
		return "", "", false
	}
	return string(host), string(agent), true
}

// sessionSummaries combines local sessions with the current snapshots received
// from child tunnels. Remote IDs are namespaced, avoiding collisions between
// otherwise ordinary local agent names on different hosts. Only hosts see
// allows are included.
func (h *Handler) sessionSummaries(see func(string) bool) []any {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	local := h.opts.Registry.Summaries(ctx)
	out := make([]any, 0, len(local))
	for _, summary := range local {
		out = append(out, summary)
	}
	if h.opts.Federation == nil {
		return out
	}
	for _, host := range h.opts.Federation.Hosts() {
		if len(host.Snapshot) == 0 || !see(host.ID) {
			continue
		}
		var snapshot struct {
			Agents []map[string]any `json:"agents"`
		}
		if json.Unmarshal(host.Snapshot, &snapshot) != nil {
			continue
		}
		for _, agent := range snapshot.Agents {
			id, _ := agent["id"].(string)
			if id == "" {
				continue
			}
			agent["id"] = remoteSessionID(host.ID, id)
			// A subagent's parent lives on the same host; namespace the
			// link exactly like the id so the UI can nest it.
			if parentID, _ := agent["parentId"].(string); parentID != "" {
				agent["parentId"] = remoteSessionID(host.ID, parentID)
			}
			agent["hostId"] = host.ID
			agent["hostName"] = host.Name
			out = append(out, agent)
		}
	}
	return out
}

func (c *connection) sendSystemNotifications(corrID json.RawMessage) {
	c.send(withCorr(map[string]any{"t": "system_notifications", "notifications": c.server.systemNotifications(c.server.sees(c.scope))}, corrID))
}

// systemNotifications merges this daemon's own notifications with those
// relayed from connected agent hosts. A remote item keeps the host's title and
// message but carries a host-namespaced ID, so acting on it routes back over
// the tunnel to the daemon that raised it rather than hitting the parent's own
// update service.
func (h *Handler) systemNotifications(see func(string) bool) []notifications.Notification {
	items := []notifications.Notification{}
	if h.opts.Notifications != nil {
		items = h.opts.Notifications.List()
	}
	names := map[string]string{}
	if h.opts.Federation != nil {
		for _, host := range h.opts.Federation.Hosts() {
			names[host.ID] = host.Name
		}
	}
	h.mu.Lock()
	hostIDs := make([]string, 0, len(h.remoteNotifications))
	for hostID := range h.remoteNotifications {
		if see(hostID) {
			hostIDs = append(hostIDs, hostID)
		}
	}
	sort.Strings(hostIDs)
	for _, hostID := range hostIDs {
		for _, item := range h.remoteNotifications[hostID] {
			item.ID = remoteSessionID(hostID, item.ID)
			item.HostID, item.HostName = hostID, names[hostID]
			items = append(items, item)
		}
	}
	h.mu.Unlock()
	return items
}

// setRemoteNotifications records a host's own notifications, and broadcasts a
// change. Two hosts that are paired in both directions receive each other's
// broadcasts, so answering a list that changed nothing would never end.
//
// Entries the host relays for its descendants are dropped: this daemon reaches
// each descendant under its route ID and tracks its list there, so keeping the
// relayed copy would show the same notification twice, once with a stale
// snapshot.
func (h *Handler) setRemoteNotifications(hostID string, items []notifications.Notification) {
	own := make([]notifications.Notification, 0, len(items))
	for _, item := range items {
		if _, _, nested := SplitRemoteSessionID(item.ID); nested {
			continue
		}
		own = append(own, item)
	}
	h.mu.Lock()
	changed := !slices.EqualFunc(h.remoteNotifications[hostID], own, func(a, b notifications.Notification) bool { return reflect.DeepEqual(a, b) })
	h.remoteNotifications[hostID] = own
	h.mu.Unlock()
	h.updateLegacyAttention(hostID, own)
	if changed {
		h.broadcastSystemNotifications(nil)
	}
}

// refreshDescendantNotifications re-reads the notifications of every connected
// host reached through the direct child hostID.
func (h *Handler) refreshDescendantNotifications(hostID string) {
	if h.opts.Federation == nil {
		return
	}
	for _, host := range h.opts.Federation.Hosts() {
		if host.Upstream || host.Status != "connected" || len(host.Route) < 2 || host.Route[0] != hostID {
			continue
		}
		go h.fetchHostNotifications(host.ID)
	}
}

// syncHostNotifications reconciles the relayed snapshots with the hosts that
// are actually connected: a disconnected host's notifications are dropped, and
// a newly connected one is asked for its current list. The initial fetch
// matters because a host only pushes its notifications when they change, so an
// update it noticed before this parent's tunnel existed would be invisible.
func (h *Handler) syncHostNotifications() {
	if h.opts.Federation == nil {
		return
	}
	connected := map[string]bool{}
	for _, host := range h.opts.Federation.Hosts() {
		// Hosts reached through this daemon's parent keep their
		// notifications (and the actions on them) to their own operators.
		if host.Status == "connected" && !host.Upstream {
			connected[host.ID] = true
		}
	}
	h.mu.Lock()
	dropped := false
	for hostID := range h.remoteNotifications {
		if !connected[hostID] {
			delete(h.remoteNotifications, hostID)
			dropped = true
		}
	}
	missing := make([]string, 0, len(connected))
	for hostID := range connected {
		if _, known := h.remoteNotifications[hostID]; !known {
			missing = append(missing, hostID)
		}
	}
	h.mu.Unlock()
	if dropped {
		h.broadcastSystemNotifications(nil)
	}
	for _, hostID := range missing {
		go h.fetchHostNotifications(hostID)
	}
}

func (h *Handler) fetchHostNotifications(hostID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := h.opts.Federation.Call(ctx, hostID, json.RawMessage(`{"t":"list_system_notifications"}`))
	if err != nil {
		slog.Warn("remote notification list fetch failed", "host_id", hostID, "error", err)
		return
	}
	var envelope struct {
		T             string                       `json:"t"`
		Notifications []notifications.Notification `json:"notifications"`
	}
	if json.Unmarshal(response, &envelope) != nil || envelope.T != "system_notifications" {
		slog.Warn("remote notification list fetch returned an unexpected reply", "host_id", hostID)
		return
	}
	slog.Debug("remote notification list refreshed", "host_id", hostID, "count", len(envelope.Notifications))
	h.setRemoteNotifications(hostID, envelope.Notifications)
}

// broadcastSystemNotifications matches the notifications.Center subscriber
// signature; the snapshot is recomputed here because it also folds in remote
// hosts, which the Center itself knows nothing about.
func (h *Handler) broadcastSystemNotifications([]notifications.Notification) {
	h.broadcastVisible(func(see func(string) bool) map[string]any {
		return map[string]any{"t": "system_notifications", "notifications": h.systemNotifications(see)}
	})
}

func (c *connection) commandAck(m clientMessage, sessionID string) {
	c.send(withCorr(map[string]any{"t": "ack", "sessionId": sessionID}, m.CorrID))
}

// commandAnnotationAck broadcasts a mutation to every local subscriber and
// also returns the resulting snapshot in the correlated reply. The latter is
// required across federation, where live events and command results use
// independent delivery paths.
func (c *connection) commandAnnotationAck(m clientMessage, sessionID string) {
	annotations, err := c.server.annotationSnapshot(sessionID)
	if err != nil {
		slog.Error("annotation mutation persisted but snapshot could not be loaded", "type", m.T, "session_id", sessionID, "error", err)
		c.commandError(m, err)
		return
	}
	c.server.broadcastAnnotationSnapshot(sessionID, annotations)
	c.send(withCorr(map[string]any{"t": "ack", "sessionId": sessionID, "annotations": annotations}, m.CorrID))
}
func (c *connection) commandError(m clientMessage, err error) {
	value := map[string]any{"t": "ack", "error": err.Error()}
	if m.T == "list_paddlers" || strings.HasPrefix(m.T, "paddler_") {
		value["ok"] = false
	}
	if m.SessionID != "" {
		value["sessionId"] = m.SessionID
	}
	c.send(withCorr(value, m.CorrID))
}

// browserIDOf returns the browser instance a command targets, defaulting to
// the session's original browser for clients that predate instances.
func browserIDOf(m clientMessage) string {
	if m.BrowserID == "" {
		return browser.DefaultBrowserID
	}
	return m.BrowserID
}

// browserKey resolves a command's broker key, rejecting instances that do not
// belong to the session.
func (c *connection) browserKey(m clientMessage) (string, bool) {
	browserID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(m.SessionID, browserID) {
		c.commandError(m, fmt.Errorf("no such browser instance: %s", browserID))
		return "", false
	}
	return browser.InstanceKey(m.SessionID, browserID), true
}

// browserSurfaceOf normalizes a requested view surface.
func browserSurfaceOf(m clientMessage) string {
	if m.Surface == browser.DisplaySurface {
		return browser.DisplaySurface
	}
	return ""
}

// addFrameListener streams one browser instance's page screencast, or its
// whole private display for browser.DisplaySurface, to this client.
func (c *connection) addFrameListener(sessionID, browserID, surface string) func() {
	key := browser.InstanceKey(sessionID, browserID)
	if surface == browser.DisplaySurface {
		return c.server.opts.Browser.AddDisplayListener(key, func(frame browser.ScreencastFrame) {
			c.sendFrame(sessionID, map[string]any{"t": "browser_frame", "sessionId": sessionID, "browserId": browserID, "surface": surface, "dataB64": frame.DataB64, "meta": frame.Meta})
		})
	}
	return c.server.opts.Browser.AddFrameListener(key, func(frame browser.ScreencastFrame) {
		c.sendFrame(sessionID, map[string]any{"t": "browser_frame", "sessionId": sessionID, "browserId": browserID, "dataB64": frame.DataB64, "meta": frame.Meta})
	})
}

// browserView switches which of a session's browsers this client watches.
// Viewing is independent of which browser the agent targets.
func (c *connection) browserView(m clientMessage) {
	if c.server.opts.Browser == nil {
		c.commandError(m, errors.New("browser subsystem disabled"))
		return
	}
	browserID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(m.SessionID, browserID) {
		c.commandError(m, fmt.Errorf("no such browser instance: %s", browserID))
		return
	}
	c.mu.Lock()
	sub := c.subs[m.SessionID]
	c.mu.Unlock()
	if sub == nil {
		c.commandError(m, errors.New("not subscribed to "+m.SessionID))
		return
	}
	surface := browserSurfaceOf(m)
	sub.mu.Lock()
	previous, previousSurface := sub.browserID, sub.browserSurface
	sub.browserID, sub.browserSurface = browserID, surface
	streaming := sub.channels["browser"] && sub.active.Load()
	changed := previous != browserID || previousSurface != surface
	oldFrames := sub.browserFrameOff
	if streaming && changed {
		sub.browserFrameOff = nil
	}
	sub.mu.Unlock()
	if streaming && changed {
		if oldFrames != nil {
			oldFrames()
		}
		frames := c.addFrameListener(m.SessionID, browserID, surface)
		sub.mu.Lock()
		if sub.active.Load() && sub.browserFrameOff == nil {
			sub.browserFrameOff = frames
			frames = nil
		}
		sub.mu.Unlock()
		if frames != nil {
			frames()
		}
	}
	slog.Debug("browser view changed", "connection_id", c.id, "session_id", m.SessionID, "browser_id", browserID, "surface", surface, "previous", previous, "previous_surface", previousSurface)
	c.commandAck(m, m.SessionID)
}

func (c *connection) requireSession(m clientMessage) (*session.Session, bool) {
	sess := c.server.opts.Registry.Get(m.SessionID)
	if sess == nil {
		c.commandError(m, errors.New("no such agent: "+m.SessionID))
		return nil, false
	}
	return sess, true
}

func (h *Handler) broadcastClosed(sessionID string) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.mu.Lock()
		sub := c.subs[sessionID]
		if sub != nil {
			sub.stop()
			delete(c.subs, sessionID)
		}
		c.mu.Unlock()
		if sub != nil {
			c.send(map[string]any{"t": "agent_closed", "sessionId": sessionID})
		}
	}
}

// randHex returns n random bytes hex-encoded, for daemon-assigned annotation
// ids (mirrors internal/registry's id-generation pattern).
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))[:n*2]
	}
	return hex.EncodeToString(b)
}

func (h *Handler) annotationSnapshot(sessionID string) ([]store.Annotation, error) {
	annotations, err := h.opts.Registry.ListAnnotations(sessionID)
	if err != nil {
		return nil, err
	}
	if annotations == nil {
		annotations = []store.Annotation{}
	}
	return annotations, nil
}

func (h *Handler) broadcastAnnotationSnapshot(sessionID string, annotations []store.Annotation) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		c.mu.Lock()
		_, subscribed := c.subs[sessionID]
		c.mu.Unlock()
		if subscribed {
			c.send(map[string]any{"t": "annotations", "sessionId": sessionID, "annotations": annotations})
		}
	}
}

// broadcastAudioPosition tells every other connection subscribed to sessionID
// (never the sender — see the set_audio_position handler) where playback
// currently stands, so a second device's player can resume from the same
// spot. It never touches the store itself: the caller already wrote the
// position and hands over the exact values written, so this stays a cheap
// in-memory fan-out even though the client throttles these to roughly one
// every 5 seconds during playback.
func (h *Handler) broadcastAudioPosition(sessionID string, seq, positionMs, updatedAt int64, sender *connection) {
	h.mu.Lock()
	connections := make([]*connection, 0, len(h.connections))
	for c := range h.connections {
		connections = append(connections, c)
	}
	h.mu.Unlock()
	for _, c := range connections {
		if c == sender {
			continue
		}
		c.mu.Lock()
		_, subscribed := c.subs[sessionID]
		c.mu.Unlock()
		if subscribed {
			c.send(map[string]any{"t": "audio_position", "sessionId": sessionID, "seq": seq, "positionMs": positionMs, "updatedAt": updatedAt})
		}
	}
}

// BroadcastAgents pushes the current agent list to every connected client.
func (h *Handler) BroadcastAgents() { h.broadcastAgents() }

func (h *Handler) broadcastAgents() {
	h.agentsMu.Lock()
	defer h.agentsMu.Unlock()
	h.broadcastVisible(func(see func(string) bool) map[string]any {
		return map[string]any{"t": "agents", "agents": h.sessionSummaries(see)}
	})
}

// agentsRefreshDelay batches status-driven session-list refreshes. Every
// connection subscribed to a session sees each status event, and a turn
// emits several in quick succession; each refresh sends the whole list to
// every browser.
const agentsRefreshDelay = 250 * time.Millisecond

// scheduleAgentsBroadcast sends one session-list refresh after
// agentsRefreshDelay, however many requests arrive meanwhile.
func (h *Handler) scheduleAgentsBroadcast() {
	if !h.agentsRefreshPending.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(agentsRefreshDelay, func() {
		h.agentsRefreshPending.Store(false)
		h.broadcastAgents()
	})
}

var allChannels = []string{"transcript", "pty", "terminals", "browser", "status"}

func makeChannels(in []string) map[string]bool {
	if len(in) == 0 {
		in = allChannels
	}
	out := map[string]bool{}
	for _, v := range in {
		for _, known := range allChannels {
			if v == known {
				out[v] = true
			}
		}
	}
	return out
}
func channelOf(kind string) string {
	switch kind {
	case "raw_pty", "shell_pty", "shell_exit":
		return "pty"
	case "terminal_output":
		return "terminals"
	case "status":
		return "status"
	default:
		return "transcript"
	}
}

type subscription struct {
	c            *connection
	s            *session.Session
	channels     map[string]bool
	mu           sync.Mutex
	initializing bool
	pending      []eventlog.LoggedEvent
	active       atomic.Bool
	unlisten     func()
	// browserStateOff is registered for every subscription (even base, no
	// screencast) so the Browser tab enables the moment the agent provisions a
	// browser, without waiting for the pane to be opened. browserFrameOff is the
	// screencast, gated on the 'browser' channel (the focus/bandwidth rule).
	browserStateOff func()
	browserFrameOff func()
	// browserID is the instance whose screencast this subscription streams.
	browserID string
	// browserSurface is "" for the page screencast or browser.DisplaySurface.
	browserSurface string
	// replayPending counts this subscription's messages still queued on the
	// connection's replay lane.
	replayPending atomic.Int64
}

func (s *subscription) wants(ev eventlog.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channels[channelOf(ev.Kind)]
}
func (s *subscription) stop() {
	if s.active.Swap(false) {
		if s.unlisten != nil {
			s.unlisten()
		}
		s.mu.Lock()
		stateOff, frameOff := s.browserStateOff, s.browserFrameOff
		s.browserStateOff, s.browserFrameOff = nil, nil
		s.mu.Unlock()
		if frameOff != nil {
			frameOff()
		}
		if stateOff != nil {
			stateOff()
		}
	}
}

// sendWorkspaceEntries answers list_workspace_entries for a session's
// workspace or, from quick send, the repository a paddler's sessions start in.
func (c *connection) sendWorkspaceEntries(m clientMessage) {
	var entries []registry.WorkspaceEntry
	var err error
	switch {
	case m.SessionID != "":
		entries, err = c.server.opts.Registry.ListWorkspaceEntries(context.Background(), m.SessionID, m.Path)
	case m.Paddler != "" && c.server.opts.Paddlers != nil:
		var root string
		if root, err = c.server.opts.Paddlers.Workspace(context.Background(), m.Paddler); err == nil {
			entries, err = registry.ListDirEntries(context.Background(), root, m.Path)
		}
	default:
		err = errors.New("sessionId or paddler is required")
	}
	if err != nil {
		slog.Debug("workspace entries unavailable", "session_id", m.SessionID, "paddler", m.Paddler, "path", m.Path, "err", err)
		c.send(withCorr(map[string]any{"t": "workspace_entries", "error": err.Error()}, m.CorrID))
		return
	}
	if entries == nil {
		entries = []registry.WorkspaceEntry{}
	}
	c.send(withCorr(map[string]any{"t": "workspace_entries", "entries": entries}, m.CorrID))
}

func (c *connection) subscribe(m clientMessage) {
	started := time.Now()
	sess := c.server.opts.Registry.Get(m.SessionID)
	if sess == nil {
		c.send(withCorr(map[string]any{"t": "ack", "error": "no such agent: " + m.SessionID}, m.CorrID))
		return
	}
	viewID := browserIDOf(m)
	if !c.server.opts.Registry.HasBrowserInstance(sess.ID, viewID) {
		viewID = browser.DefaultBrowserID
	}
	sub := &subscription{c: c, s: sess, channels: makeChannels(m.Channels), initializing: true, browserID: viewID, browserSurface: browserSurfaceOf(m)}
	sub.active.Store(true)
	sub.unlisten = sess.OnEvent(func(le eventlog.LoggedEvent) {
		if !sub.active.Load() {
			return
		}
		sub.mu.Lock()
		if !sub.channels[channelOf(le.Event.Kind)] {
			sub.mu.Unlock()
			return
		}
		if sub.initializing {
			sub.pending = append(sub.pending, le)
			sub.mu.Unlock()
			return
		}
		// Until this subscription's replay is on the wire, live events stay
		// on the replay lane behind it so a client never sees seq N+1 before
		// the snapshot ending at N.
		if sub.replayPending.Load() > 0 {
			c.sendLiveReplay(sub, eventMessage(sess.ID, le))
			sub.mu.Unlock()
		} else {
			sub.mu.Unlock()
			c.send(eventMessage(sess.ID, le))
		}
		// Status transitions (turn start/end, blocked/unblocked) are the
		// moments the workspace's git state is likely to have changed, so
		// refresh every client's agent list rather than waiting for the next
		// spawn/resume/terminal action to happen to recompute it.
		if le.Event.Kind == "status" {
			c.server.scheduleAgentsBroadcast()
		}
	})
	c.mu.Lock()
	old := c.subs[sess.ID]
	c.subs[sess.ID] = sub
	c.mu.Unlock()
	if old != nil {
		old.stop()
	}
	replay, err := sess.Log.ReplaySince(m.SinceSeq)
	if err != nil {
		sub.stop()
		c.send(withCorr(map[string]any{"t": "ack", "sessionId": m.SessionID, "error": err.Error()}, m.CorrID))
		return
	}
	boundary := int64(0)
	if replay.Source != eventlog.ReplaySnapshot {
		boundary = m.SinceSeq
	}
	if len(replay.Events) > 0 {
		boundary = replay.Events[len(replay.Events)-1].Seq
	}
	replayBytes := 0
	for _, le := range replay.Events {
		replayBytes += len(le.Event.Payload)
	}
	slog.Info("websocket replay started", "connection_id", c.id, "session_id", sess.ID, "source", replay.Source, "since_seq", m.SinceSeq, "boundary_seq", boundary, "events", len(replay.Events), "payload_bytes", replayBytes, "paged", m.PagedReplay)
	if replay.Source == eventlog.ReplaySnapshot {
		wanted := make([]eventlog.LoggedEvent, 0, len(replay.Events))
		for _, le := range replay.Events {
			if sub.wants(le.Event) {
				wanted = append(wanted, le)
			}
		}
		partial := false
		if m.StateSnapshot {
			before := len(wanted)
			wanted, partial = stateTranscript(wanted)
			slog.Debug("websocket state snapshot", "connection_id", c.id, "session_id", sess.ID, "events", before, "kept", len(wanted), "partial", partial)
		} else if m.TranscriptTail > 0 {
			before := len(wanted)
			wanted, partial = lightTranscript(wanted, m.TranscriptTail)
			slog.Debug("websocket light snapshot", "connection_id", c.id, "session_id", sess.ID, "tail", m.TranscriptTail, "events", before, "kept", len(wanted), "partial", partial)
		}
		transcript := make([]map[string]any, 0, len(wanted))
		for _, le := range wanted {
			transcript = append(transcript, map[string]any{"seq": le.Seq, "ts": le.TS, "event": wireEvent(le.Event)})
		}
		annotations, err := c.server.opts.Registry.ListAnnotations(sess.ID)
		if err != nil || annotations == nil {
			annotations = []store.Annotation{}
		}
		readySeqs := []int64{}
		if c.server.opts.AudioReadySeqs != nil {
			readySeqs = c.server.opts.AudioReadySeqs(sess.ID)
		}
		audioReady := []map[string]any{}
		if c.server.opts.AudioReady != nil {
			for _, clip := range c.server.opts.AudioReady(sess.ID) {
				audioReady = append(audioReady, map[string]any{"seq": clip.Seq, "durationMs": clip.DurationMs})
			}
		}
		snapshot := map[string]any{"t": "snapshot", "sessionId": sess.ID, "seq": boundary, "transcript": transcript, "status": sess.Status(), "controlMode": sess.ControlMode(), "pendingApprovals": sess.PendingApprovals(), "queuedPrompts": sess.QueuedPrompts(), "annotations": annotations, "audioReadySeqs": readySeqs, "audioReady": audioReady}
		if partial {
			snapshot["partial"] = true
		}
		if pos, err := c.server.opts.Registry.AudioPosition(sess.ID); err == nil && pos != nil {
			snapshot["audioPosition"] = map[string]any{"seq": pos.Seq, "positionMs": pos.PositionMs, "updatedAt": pos.UpdatedAt}
		}
		if !c.sendSnapshot(sub, sess.ID, snapshot, m.PagedReplay) {
			sub.stop()
			return
		}
	} else {
		for _, le := range replay.Events {
			if sub.wants(le.Event) {
				if !c.sendReplay(sub, eventMessage(sess.ID, le)) {
					sub.stop()
					return
				}
			}
		}
	}
	// Queue events are durable for live replay, but waiting goroutines are not
	// resumable across a daemon restart. When queue history is in this replay,
	// end it with the daemon's authoritative current queue before releasing
	// buffered events.
	queuedPrompts := sess.QueuedPrompts()
	queueRelevant := len(queuedPrompts) > 0
	for _, le := range replay.Events {
		if le.Event.Kind == "prompt_queued" || le.Event.Kind == "prompt_started" || le.Event.Kind == "prompt_removed" {
			queueRelevant = true
			break
		}
	}
	if queueRelevant {
		if !c.sendReplay(sub, map[string]any{"t": "prompt_queue", "sessionId": sess.ID, "queuedPrompts": queuedPrompts}) {
			sub.stop()
			return
		}
	}
	for {
		sub.mu.Lock()
		pending := sub.pending
		sub.pending = nil
		if len(pending) == 0 {
			sub.initializing = false
			sub.mu.Unlock()
			break
		}
		sub.mu.Unlock()
		for _, le := range pending {
			if le.Seq > boundary {
				if !c.sendReplay(sub, eventMessage(sess.ID, le)) {
					sub.stop()
					return
				}
			}
		}
	}
	if c.server.opts.Browser != nil {
		// Browser active/owner state flows to every subscription so the Browser
		// tab enables (and survives a page refresh) as soon as the agent has a
		// browser, independent of whether this client is viewing the pane.
		offState := c.server.opts.Browser.OnSessionState(sess.ID, func(browserID string, state browser.BrowserState) {
			dialogs := state.Dialogs
			if dialogs == nil {
				dialogs = []browser.PendingDialog{}
			}
			c.send(map[string]any{"t": "browser_state", "sessionId": sess.ID, "browserId": browserID, "active": state.Active, "controlOwner": state.ControlOwner, "dialogs": dialogs, "agentWaiting": state.AgentWaiting, "window": state.Window, "nativeAvailable": state.NativeAvailable, "displayAvailable": state.DisplayAvailable})
		})
		sub.mu.Lock()
		active := sub.active.Load()
		if active {
			sub.browserStateOff = offState
		}
		sub.mu.Unlock()
		if !active {
			offState()
			return
		}
		// The screencast itself stays gated on the 'browser' channel (only the
		// focused, browser-viewing client streams frames).
		if sub.channels["browser"] {
			offFrames := c.addFrameListener(sess.ID, viewID, sub.browserSurface)
			sub.mu.Lock()
			active := sub.active.Load()
			if active {
				sub.browserFrameOff = offFrames
			}
			sub.mu.Unlock()
			if !active {
				offFrames()
				return
			}
		}
	}
	c.sendReplay(sub, withCorr(map[string]any{"t": "ack", "sessionId": m.SessionID}, m.CorrID))
	slog.Info("websocket replay completed", "connection_id", c.id, "session_id", sess.ID, "elapsed_ms", time.Since(started).Milliseconds(), "queue_bytes", c.queuedBytes.Load())
}

// lightRequestKinds pair up into open/resolved requests that the client folds
// from the whole transcript, so a light snapshot keeps every one of them.
var lightRequestKinds = map[string]bool{
	"permission_request": true, "elicitation_request": true, "elicitation_resolved": true, "takeover_request": true, "takeover_resolved": true,
	"secret_request": true, "secret_resolved": true,
	"browser_instance_request": true, "browser_instance_resolved": true,
}

// lightTranscript trims a snapshot for a session the client is not viewing:
// every request event, the latest event of each other kind (status, usage,
// capabilities, audio, ...), and the newest tail events. A client loads the
// full transcript when the session is opened. partial reports whether
// anything was dropped.
func lightTranscript(events []eventlog.LoggedEvent, tail int) ([]eventlog.LoggedEvent, bool) {
	if len(events) <= tail {
		return events, false
	}
	keep := make([]bool, len(events))
	seen := make(map[string]bool)
	for i := len(events) - 1; i >= 0; i-- {
		kind := events[i].Event.Kind
		if i >= len(events)-tail || lightRequestKinds[kind] || !seen[kind] {
			keep[i] = true
		}
		seen[kind] = true
	}
	out := make([]eventlog.LoggedEvent, 0, tail+len(seen))
	for i, le := range events {
		if keep[i] {
			out = append(out, le)
		}
	}
	return out, len(out) < len(events)
}

// stateKinds are the events a client folds into a session's rail and
// notification state (as opposed to transcript content).
// session_config and available_commands are deliberately absent: they run to
// tens of KB per session and only the open session's composer uses them.
var stateKinds = map[string]bool{
	"status": true, "usage": true, "control_state": true,
	"prompt_capabilities": true, "aside_capabilities": true, "steering_capabilities": true,
	"audio_preference": true, "audio_state": true,
	"browser_instances": true, "browser_instance_grants": true,
}

// stateTranscript trims a snapshot for a session the client is not viewing to
// what its rail and notifications need: every request event and the latest
// event of each state kind. A client loads the full transcript when the
// session is opened. partial reports whether anything was dropped.
func stateTranscript(events []eventlog.LoggedEvent) ([]eventlog.LoggedEvent, bool) {
	keep := make([]bool, len(events))
	seen := make(map[string]bool)
	kept := 0
	for i := len(events) - 1; i >= 0; i-- {
		kind := events[i].Event.Kind
		if lightRequestKinds[kind] || (stateKinds[kind] && !seen[kind]) {
			keep[i] = true
			kept++
		}
		seen[kind] = true
	}
	out := make([]eventlog.LoggedEvent, 0, kept)
	for i, le := range events {
		if keep[i] {
			out = append(out, le)
		}
	}
	return out, len(out) < len(events)
}

func (c *connection) unsubscribe(m clientMessage) {
	c.mu.Lock()
	sub := c.subs[m.SessionID]
	c.mu.Unlock()
	var frameOff func()
	stop := false
	if sub != nil && len(m.Channels) > 0 {
		sub.mu.Lock()
		removeBrowser := false
		for _, ch := range m.Channels {
			delete(sub.channels, ch)
			if ch == "browser" {
				removeBrowser = true
			}
		}
		empty := len(sub.channels) == 0
		// Dropping the 'browser' channel stops only the screencast; the tab's
		// active-state feed stays live on the remaining base subscription.
		frameOff = sub.browserFrameOff
		if removeBrowser {
			sub.browserFrameOff = nil
		}
		sub.mu.Unlock()
		if !removeBrowser {
			frameOff = nil
		}
		if empty {
			stop = true
		}
	} else if sub != nil {
		stop = true
	}
	if stop {
		c.mu.Lock()
		if c.subs[m.SessionID] == sub {
			delete(c.subs, m.SessionID)
		}
		c.mu.Unlock()
		sub.stop()
	}
	if frameOff != nil {
		frameOff()
	}
	c.send(withCorr(map[string]any{"t": "ack", "sessionId": m.SessionID}, m.CorrID))
}

func eventMessage(id string, le eventlog.LoggedEvent) map[string]any {
	return map[string]any{"t": "event", "sessionId": id, "seq": le.Seq, "ts": le.TS, "event": wireEvent(le.Event)}
}
func wireEvent(ev eventlog.Event) json.RawMessage { b, _ := ev.NormalizedJSON(); return b }
