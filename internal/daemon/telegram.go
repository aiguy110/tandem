package daemon

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aiguy110/tandem/internal/attention"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/dashboardhost"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/telegram"
	"github.com/aiguy110/tandem/internal/ui"
)

// startTelegram starts the paddlers' Telegram bots.
func (d *server) startTelegram(ctx context.Context) error {
	dashboardURL := d.cfg.DashboardURL
	if dashboardURL != "" && d.cfg.DashboardPort == 0 {
		slog.Warn("dashboardUrl is set without dashboardPort; Telegram gets no dashboard buttons")
		dashboardURL = ""
	}
	d.telegramManager = telegram.New(telegram.Options{
		DashboardURL: dashboardURL, PublicURL: d.cfg.PublicURL,
		Store: d.db, Messaging: d.messagingService, PaddlerOfSession: d.paddlerService.PaddlerOfSession,
		Card: d.attentionFeed.Get, OpenCards: func() []attention.Item { return d.attentionFeed.List("open", 0, nil) },
		Approve: func(shown attention.Item, optionID string) error {
			s := d.agents.Get(shown.Subject)
			if s == nil {
				return errors.New("the session is not open")
			}
			return s.RespondPermission(shown.SourceRef, optionID)
		},
		Answer: func(shown attention.Item, answer elicitation.Answer) error {
			s := d.agents.Get(shown.Subject)
			if s == nil {
				return errors.New("the session is not open")
			}
			return s.RespondElicitation(shown.SourceRef, answer, "telegram")
		},
		Replied: func(shown attention.Item) error {
			if shown.Kind == attention.TurnKind {
				d.attentionSources.turnAnswered(shown)
				return nil
			}
			return d.attentionService.Replied(shown)
		}, Replying: d.attentionService.Replying, Raise: d.attentionSources.raise, Token: d.token,
	})
	d.telegramRef.Store(d.telegramManager)
	d.onStop(d.attentionFeed.Subscribe(d.telegramManager.AttentionChanged))
	telegramCtx, stopTelegram := context.WithCancel(ctx)
	telegramDone := make(chan struct{})
	go func() {
		defer close(telegramDone)
		d.telegramManager.Run(telegramCtx)
	}()
	d.onStop(func() {
		stopTelegram()
		<-telegramDone
	})
	d.routes.exact(telegram.Path, d.telegramManager.ServeHTTP)
	d.onNotificationAction(matchID(telegram.IsStrangerNotice), func(_ context.Context, id, action string) (string, error) {
		return "", d.attentionSources.strangerAction(id, action)
	})
	d.clientOptions.Telegram = d.telegramManager
	return nil
}

// openDashboards starts the listener that serves dashboards to Telegram, if configured.
func (d *server) openDashboards(ctx context.Context) error {
	d.dashboards = serveDashboards(d.cfg, dashboardhost.Options{Store: d.db, Dashboards: d.orchService, Content: d.artifactService.Content})
	d.onStop(func() { d.dashboards.Close() })
	return nil
}

// dashboardListener is the running Telegram dashboard listener. A nil one is
// disabled.
type dashboardListener struct {
	*dashboardhost.Server
	http *http.Server
}

func (l *dashboardListener) Changed() {
	if l != nil {
		l.Server.Changed()
	}
}

func (l *dashboardListener) Close() {
	if l != nil {
		_ = l.http.Close()
	}
}

// serveDashboards starts the Telegram dashboard listener if it is configured.
// It binds only loopback: Telegram opens nothing but HTTPS, so a proxy such as
// `tailscale serve` always sits in front. Tandem runs without it if it fails.
func serveDashboards(cfg config.Config, opts dashboardhost.Options) *dashboardListener {
	if cfg.DashboardPort == 0 {
		return nil
	}
	const dir = "dashboard-host"
	var err error
	if cfg.UIDir != "" {
		opts.Files = os.DirFS(filepath.Join(cfg.UIDir, dir))
	} else if files, ok := ui.Filesystem(); ok {
		opts.Files, err = fs.Sub(files, dir)
	} else {
		err = errors.New("this build has no embedded UI")
	}
	var listener net.Listener
	if err == nil {
		listener, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.DashboardPort)))
	}
	if err != nil {
		slog.Error("dashboard listener unavailable", "port", cfg.DashboardPort, "error", err)
		return nil
	}
	server := dashboardhost.New(opts)
	l := &dashboardListener{Server: server, http: &http.Server{Handler: server, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}}
	slog.Info("dashboard listener started", "address", listener.Addr().String())
	go func() {
		if err := l.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("dashboard listener stopped", "error", err)
		}
	}()
	return l
}
