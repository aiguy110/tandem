package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/registry"
	"github.com/aiguy110/tandem/internal/store"
)

// startBrowserBroker starts the broker of the browsers that agents and the user share.
func (d *server) startBrowserBroker(ctx context.Context) error {
	var err error
	d.driver, err = browser.NewDriver(browser.DriverConfig{Driver: d.cfg.Browser.Driver, UserDataRoot: d.cfg.Browser.UserDataRoot, ChromiumExecutable: d.cfg.Browser.ChromiumExecutable, SteelBaseURL: d.cfg.Browser.SteelBaseURL, SteelAPIKey: d.cfg.Browser.SteelAPIKey, SteelSessionOptions: d.cfg.Browser.SteelSessionOptions, SessionStore: d.db})
	if err != nil {
		return err
	}
	d.broker = browser.NewBroker(d.driver, browser.BrokerConfig{
		OnGrab:  d.attentionSources.browserGrabbed,
		OnState: d.attentionSources.browserState,
		OnRelease: func(key string) {
			if d.takeovers != nil {
				d.takeovers.Release(key)
			}
		},
		// Additional browser instances launch only once approved; the
		// registry's instance list is the grant.
		Authorize: func(key string) error {
			if d.agents == nil {
				return errors.New("agents are not ready")
			}
			return d.agents.AuthorizeBrowserKey(key)
		},
		// A browser's window mode (mirrored or native desktop window) is
		// persisted with the session's instance list.
		WindowMode: func(key string) bool {
			return d.agents != nil && d.agents.BrowserWindowNative(key)
		},
		WatchDialogs: true,
	})
	if err = d.broker.Start(); err != nil {
		return err
	}
	slog.Info("browser broker started", "driver", d.broker.DriverKind())
	d.onStop(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.broker.Stop(stopCtx)
	})
	d.clientOptions.Browser = d.broker
	if os.Getenv("TANDEM_DEV_BROWSER") == "1" {
		d.routes.exact("/internal/browser/devnav", d.serveDevNavigate)
	}
	d.onNotificationAction(func(_, action string) bool { return action == "keep-control" || action == "ack-takeover" }, d.browserCardAction)
	return nil
}

// openTakeovers sets up agents' requests for the user to take over a browser.
func (d *server) openTakeovers(ctx context.Context) error {
	d.takeoverReconcile = newTakeoverReconciler()
	d.takeovers = browser.NewTakeovers(browser.TakeoverOptions{
		Token:       d.token,
		AgentExists: func(id string) bool { return d.agents != nil && d.agents.Get(id) != nil },
		OnRequest: func(id, browserID, reqID, reason string) {
			d.takeoverReconcile.track(id, reqID)
			pushAgentEvent(d.agents, id, takeoverRequestEvent{ReqID: reqID, Reason: reason, BrowserID: browserID})
			blockForRequest(d.agents.Get(id))
			d.attentionSources.request(attentionTakeover, id, reqID, "Browser takeover requested", reason,
				attentionTakeoverDetails{ReqID: reqID, BrowserID: browserID, Reason: reason})
		},
		OnResolved: func(id, reqID string) {
			d.attentionSources.resolve(sessionAttentionID(attentionTakeover, id, reqID), "answered")
			d.takeoverReconcile.forget(reqID)
			// Persist the resolution as well as broadcasting browser_state. A
			// transcript snapshot must be able to distinguish an old, completed
			// takeover from one that is still waiting for the human.
			pushAgentEvent(d.agents, id, takeoverResolvedEvent{ReqID: reqID})
			unblockAfterRequest(d.agents.Get(id), false)
		},
	})
	d.routes.exact("/internal/browser/takeover", d.takeovers.ServeHTTP)
	d.clientOptions.DismissTakeover = func(sessionID, reqID string) error {
		if d.agents.Get(sessionID) == nil {
			return errors.New("no such agent")
		}
		if !d.takeoverReconcile.claim(sessionID, reqID) {
			return errors.New("no pending takeover with that id")
		}
		slog.Info("browser takeover dismissed by user", "session", sessionID, "reqId", reqID, "was_live", d.takeovers.Dismiss(sessionID, reqID))
		d.attentionSources.resolve(sessionAttentionID(attentionTakeover, sessionID, reqID), "dismissed")
		d.takeoverReconcile.resolve(sessionID, reqID)
		return nil
	}
	return nil
}

// openBrowserRequests sets up agents' requests for further browsers and their handling of
// page dialogs.
func (d *server) openBrowserRequests(ctx context.Context) error {
	d.browserInstances = browser.NewInstanceRequests(browser.InstanceRequestOptions{
		Token: d.token, Service: d.agents,
		AgentExists: func(id string) bool { return d.agents.Get(id) != nil },
		AutoApprove: d.agents.AutoApproveBrowser,
		Grant: func(sessionID, profileID string) error {
			return d.agents.SetBrowserGrant(sessionID, profileID, true)
		},
		NativeAvailable: func() bool { return d.broker != nil && d.broker.NativeWindowAvailable() },
		OnRequest: func(req browser.InstanceRequest) {
			pushAgentEvent(d.agents, req.SessionID, browserInstanceRequestEvent{RequestID: req.RequestID, Source: req.Source, Reason: req.Reason, Name: req.Name, Window: req.Window})
			blockForRequest(d.agents.Get(req.SessionID))
			d.attentionSources.request(attentionInstance, req.SessionID, req.RequestID, "Additional browser requested", req.Reason, req)
		},
		OnResolved: func(sessionID, requestID string, granted bool, browserID string, auto bool) {
			d.attentionSources.resolve(sessionAttentionID(attentionInstance, sessionID, requestID), attentionDecision(granted))
			pushAgentEvent(d.agents, sessionID, browserInstanceResolvedEvent{RequestID: requestID, Granted: granted, BrowserID: &browserID, AutoApproved: &auto})
			unblockAfterRequest(d.agents.Get(sessionID), false)
		},
	})
	browserDialogs := browser.NewDialogControl(browser.DialogControlOptions{
		Token: d.token, Broker: d.broker,
		AgentExists: func(id string) bool { return d.agents.Get(id) != nil },
	})
	for _, path := range []string{"", "/request", "/status", "/close", "/saved-profiles"} {
		d.routes.exact(browser.InstanceRequestsPath+path, d.browserInstances.ServeHTTP)
	}
	d.routes.exact(browser.DialogsPath, browserDialogs.ServeHTTP)
	d.routes.exact(browser.DialogsPath+"/handle", browserDialogs.ServeHTTP)
	d.clientOptions.ResolveBrowserInstance = func(resolveCtx context.Context, sessionID, requestID string, granted bool, savedProfileID string, always bool) error {
		_, resolveErr := d.browserInstances.Resolve(resolveCtx, sessionID, requestID, granted, savedProfileID, always)
		return resolveErr
	}
	return nil
}

// adoptBrowserSessions hands saved browser sessions back to the driver.
func (d *server) adoptBrowserSessions(ctx context.Context) error {
	d.adoptedBrowsers = adoptBrowsers(d.db, d.driver, d.stdout)
	return nil
}

// reconcileTakeovers starts expiring takeover requests whose agent no longer waits.
func (d *server) reconcileTakeovers(ctx context.Context) error {
	d.takeoverReconcile.events = d.db.EventsOfKinds
	d.takeoverReconcile.live = func(id, reqID string) bool {
		// A takeover blocks its tool call, which blocks the turn. Once the turn
		// has ended (cancelled, crashed, or the harness gave up on the call) the
		// agent can no longer act on the human's answer, even if a stray
		// mcp-control process keeps polling.
		s := d.agents.Get(id)
		return s != nil && s.ActiveTurn() && d.takeovers.Live(reqID)
	}
	d.takeoverReconcile.abandon = d.takeovers.Abandon
	d.takeoverReconcile.resolve = func(id, reqID string) {
		d.attentionSources.resolve(sessionAttentionID(attentionTakeover, id, reqID), "expired")
		pushAgentEvent(d.agents, id, takeoverResolvedEvent{ReqID: reqID})
		unblockAfterRequest(d.agents.Get(id), d.takeovers.HasLive(id))
	}
	go d.takeoverReconcile.run(ctx, d.restored, func() []string {
		sessions := d.agents.List()
		ids := make([]string, 0, len(sessions))
		for _, s := range sessions {
			ids = append(ids, s.ID)
		}
		return ids
	})
	return nil
}

// reattachBrowserSessions connects the adopted browser sessions once their agents are
// restored.
func (d *server) reattachBrowserSessions(ctx context.Context) error {
	go func() {
		<-d.restored
		d.boot.phase("restore_agents")
		reattachBrowsers(ctx, d.db, d.broker, d.agents, d.adoptedBrowsers, d.stdout)
		d.boot.phase("reattach_browsers")
	}()
	return nil
}

// browserCardAction handles the buttons on cards about a shared browser.
func (d *server) browserCardAction(_ context.Context, id, action string) (string, error) {
	item, found := d.attentionFeed.Get(id)
	if !found || item.ResolvedAt != 0 {
		return "", errors.New("no pending browser attention item with that id")
	}
	switch {
	case action == "keep-control" && item.Kind == attentionWait:
		d.broker.KeepControl(browser.InstanceKey(item.Subject, item.SourceRef))
		return "", nil
	case action == "ack-takeover" && item.Kind == attentionTakeover:
		var req attentionTakeoverDetails
		if json.Unmarshal(item.Details, &req) == nil && d.broker.State(browser.InstanceKey(item.Subject, req.BrowserID)).ControlOwner == browser.ControlUser {
			return "", d.attentionFeed.Resolve(id, "answered")
		}
	}
	return "", errors.New("browser attention action is not applicable")
}

// serveDevNavigate loads a page in a session's browser, for development
// (TANDEM_DEV_BROWSER=1).
func (d *server) serveDevNavigate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Query().Get("token") != d.token && r.Header.Get("Authorization") != "Bearer "+d.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := r.URL.Query().Get("sessionId")
	if id == "" {
		id = r.URL.Query().Get("agentId")
	}
	if d.agents.Get(id) == nil {
		http.Error(w, "no such agent", http.StatusNotFound)
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}
	if body.URL == "" {
		body.URL = "about:blank"
	}
	if err := d.broker.DevNavigate(r.Context(), id, body.URL); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

// adoptBrowsers hands persisted Steel sessions of live agents back to the
// driver. It runs before the daemon serves clients so an early browser request
// reuses the agent's existing Steel session instead of provisioning a new one.
// It returns the adopted sessions for reattachBrowsers to connect.
func adoptBrowsers(db *store.Store, driver browser.Driver, stdout io.Writer) []store.BrowserSession {
	adopter, ok := driver.(*browser.SteelDriver)
	if !ok {
		return nil
	}
	sessions, err := db.ListBrowserSessions()
	if err != nil {
		fmt.Fprintf(stdout, "browser re-attach: list sessions: %v\n", err)
		return nil
	}
	adopted := sessions[:0]
	for _, ps := range sessions {
		if rec, lookupErr := db.Session(ps.SessionID); lookupErr != nil || rec == nil || rec.ClosedAt != nil {
			_ = db.DeleteBrowserSession(ps.SessionID)
			continue
		}
		adopter.Adopt(ps.SessionID, ps.DriverSessionID, ps.ProfileID, ps.CDPURL)
		adopted = append(adopted, ps)
	}
	return adopted
}

// reattachBrowsers connects adopted Steel sessions once agent restore is done,
// dropping those whose agent failed to come back.
func reattachBrowsers(ctx context.Context, db *store.Store, broker *browser.Broker, agents *registry.Registry, adopted []store.BrowserSession, stdout io.Writer) {
	if broker == nil {
		return
	}
	for _, ps := range adopted {
		if agents.Get(ps.SessionID) == nil {
			_ = db.DeleteBrowserSession(ps.SessionID)
			continue
		}
		attachStarted := time.Now()
		attachCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := broker.EnsureProvisioned(attachCtx, ps.SessionID)
		cancel()
		slog.Info("browser re-attach attempted", "session_id", ps.SessionID, "duration_ms", time.Since(attachStarted).Milliseconds(), "ok", err == nil)
		if err != nil {
			// EnsureProvisioned already tore the dead session down (which forgets
			// the persisted row); just note it.
			fmt.Fprintf(stdout, "browser re-attach failed for %s: %v\n", ps.SessionID, err)
		}
	}
}
