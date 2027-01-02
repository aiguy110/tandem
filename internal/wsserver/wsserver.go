// Package wsserver implements Tandem's authenticated, multiplexed browser
// WebSocket protocol.
package wsserver

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/notifications"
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
	// AllowCommand can limit this daemon to a subset of the browser protocol.
	AllowCommand   func(string) bool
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

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Federation and peer inference have their own WebSocket protocols and
	// authentication. Route them before the browser-socket upgrader.
	if h.opts.Fallback != nil && (strings.HasPrefix(r.URL.Path, "/internal/federation/") ||
		strings.HasPrefix(r.URL.Path, "/peer-inference/")) {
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

// clientMessage decodes every command. Its own fields are those of several
// features; a field of one feature belongs in the struct that feature embeds.
type clientMessage struct {
	T               string                     `json:"t"`
	SessionID       string                     `json:"sessionId"`
	TargetSessionID string                     `json:"targetSessionId,omitempty"`
	After           bool                       `json:"after,omitempty"`
	SinceSeq        int64                      `json:"sinceSeq"`
	CorrID          json.RawMessage            `json:"corrId"`
	Text            string                     `json:"text"`
	Blocks          []agentadapter.PromptBlock `json:"blocks"`
	BytesB64        string                     `json:"bytesB64"`
	ReqID           string                     `json:"reqId"`
	RequestID       string                     `json:"requestId,omitempty"`
	Spec            agentadapter.Spec          `json:"spec"`
	Agent           string                     `json:"agent"`
	CWD             string                     `json:"cwd"`
	Repo            string                     `json:"repo"`
	Query           string                     `json:"query"`
	Limit           int                        `json:"limit"`
	Action          string                     `json:"action"`
	Event           browser.BrowserInputEvent  `json:"event"`
	Name            string                     `json:"name"`
	ID              string                     `json:"id"`
	Enabled         bool                       `json:"enabled"`
	Seq             int64                      `json:"seq"`
	Path            string                     `json:"path"`
	NotificationID  string                     `json:"notificationId"`
	HostID          string                     `json:"hostId"`
	// FederationOrigin is set only by this daemon's own federation bridge on
	// a command it relays; see federation.OriginField.
	FederationOrigin string `json:"federationOrigin,omitempty"`
	// InferenceRequest is the body of an inference or host request.
	InferenceRequest json.RawMessage `json:"request,omitempty"`
	ArtifactID       string          `json:"artifactId"`
	Revision         string          `json:"revision"`
	Profile          string          `json:"profile,omitempty"`
	// Origin is the UI origin an MCP OAuth callback should return to.
	Origin   string             `json:"origin"`
	From     *messaging.Address `json:"from,omitempty"`
	To       *messaging.Address `json:"to,omitempty"`
	IDs      []string           `json:"ids,omitempty"`
	InviteID string             `json:"inviteId,omitempty"`
	// Slug, Name and the rest of a paddler's settings.
	paddler.CreateRequest
	Person string `json:"person,omitempty"`
	// Settings are paddler_settings' changed session defaults, or the
	// settings of the one session quick_send_launch starts.
	Settings *paddler.Settings `json:"settings,omitempty"`
	Approve  *bool             `json:"approve,omitempty"`
	// list_collections: a paddler's collection and page cursor.
	Collection string `json:"collection,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Paddler    string `json:"paddler,omitempty"`
	// Attachments are quick_send's attached files, uploaded beforehand.
	Attachments []quickSendAttachment `json:"attachments,omitempty"`
	// ClientTS is the browser's send time (ms since epoch) on corrId-bearing
	// commands.
	ClientTS int64 `json:"clientTs,omitempty"`

	subscriptionFields
	sessionFields
	promptFields
	terminalFields
	browserFields
	annotationFields
	audioFields
	inferenceFields
	artifactFields
	automationFields
	historyFields
	profileFields
	hostFields
	attentionFields
	cleanupFields
	dashboardFields
	heldFields
	inviteFields
	messagingFields
	orchestrationFields
	paddlerFields
	quickSendFields
	telegramFields
	diagnosticFields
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
	if string(m.CorrID) == "null" {
		m.CorrID = nil // as if absent: a relayed command always has the key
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

// randHex returns n random bytes hex-encoded, for daemon-assigned annotation
// ids (mirrors internal/registry's id-generation pattern).
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))[:n*2]
	}
	return hex.EncodeToString(b)
}
