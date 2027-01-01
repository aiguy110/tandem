package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/aiguy110/tandem/internal/agentupdates"
	"github.com/aiguy110/tandem/internal/artifacts"
	"github.com/aiguy110/tandem/internal/assets"
	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/automation"
	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/federation"
	"github.com/aiguy110/tandem/internal/held"
	"github.com/aiguy110/tandem/internal/httpserver"
	"github.com/aiguy110/tandem/internal/inbox"
	"github.com/aiguy110/tandem/internal/inference"
	"github.com/aiguy110/tandem/internal/invites"
	"github.com/aiguy110/tandem/internal/mcpauth"
	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/modelcall"
	"github.com/aiguy110/tandem/internal/notifications"
	"github.com/aiguy110/tandem/internal/orchestration"
	"github.com/aiguy110/tandem/internal/paddler"
	"github.com/aiguy110/tandem/internal/promptfiles"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/secretbroker"
	"github.com/aiguy110/tandem/internal/store"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/updater"
	"github.com/aiguy110/tandem/internal/vault"
	"github.com/aiguy110/tandem/internal/voice"
	"github.com/aiguy110/tandem/internal/wsserver"
)

// server is the daemon while it runs: what it was started with, and the
// services that more than one feature uses. A field is set by the startup step
// that opens the service, so code that runs during startup may only use what
// earlier steps opened.
type server struct {
	cfg     config.Config
	runOpts RunOptions
	stdout  io.Writer
	boot    *bootTimer
	// stops undo the startup steps, last one first (onStop).
	stops []func()

	// Features register here what they answer (http.go, clients.go).
	routes        routes
	httpOptions   httpserver.Options
	clientOptions wsserver.Options
	cardActions   []cardAction

	// The address and the files everything else uses.
	token        string
	listener     net.Listener
	port         int
	displayHost  string
	origin       string
	bootstrapURL string
	exe          string
	db           *store.Store
	freshInstall bool
	assetStore   *assets.Store
	modelCalls   *modelcall.Recorder

	// Services that are opened late but called by ones opened before them;
	// empty until then.
	orchRef     atomic.Pointer[orchestration.Service]
	msgRef      atomic.Pointer[messaging.Service]
	telegramRef atomic.Pointer[telegram.Manager]
	heldRef     atomic.Pointer[held.Service]
	// wsHandler is handler for callers that may run before it exists.
	wsHandler atomic.Pointer[wsserver.Handler]
	handler   *wsserver.Handler

	// Changes that broadcastChanges passes on.
	paddlersChanged, orchestrationChanged, dashboardChanged change

	// Attention events raised before orchestration is open wait here.
	attentionEventMu    sync.Mutex
	bootAttentionEvents []attention.Item
	attentionFeed       *attention.Feed
	attentionSources    *attentionProducers
	attentionService    *attention.Service
	notificationCenter  *notifications.Center

	driver            browser.Driver
	broker            *browser.Broker
	takeovers         *browser.Takeovers
	takeoverReconcile *takeoverReconciler
	browserInstances  *browser.InstanceRequests
	adoptedBrowsers   []store.BrowserSession
	secrets           *secretbroker.Broker
	bitwarden         *vault.Vault
	wiring            browser.MCPWiring
	mcpAuth           *mcpauth.Service

	inferenceKeys   *inference.Keys
	inferenceURL    string
	inferenceRouter *inference.Router
	inferenceHTTP   *inference.HTTP
	voiceRenderer   voice.Renderer

	sandboxes *sandbox.Manager
	agents    *registry.Registry
	// restored closes once the saved sessions are back.
	restored            <-chan struct{}
	automationService   *automation.Service
	automationScheduler *automation.Scheduler
	stopPreapprovals    func()

	federationName    string
	parentURL         string
	childLinks        []federation.ChildLink
	federationService *federation.Service
	hosts             hostClient
	promptFiles       *promptfiles.Materializer
	messagingService  *messaging.Service
	inviteService     *invites.Service
	invitesChanged    func()
	invitesRestored   context.CancelFunc
	heldMessages      *held.Service

	paddlerInbox    *inbox.Service
	paddlerService  *paddler.Service
	artifactService *artifacts.Service
	orchService     *orchestration.Service
	telegramManager *telegram.Manager
	dashboards      *dashboardListener

	deferred           *deferredShutdown
	updateService      *updater.Service
	agentUpdateService *agentupdates.Service
	httpServer         *http.Server
	serveErr           chan error
}
