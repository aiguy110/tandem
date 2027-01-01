package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"

	"github.com/aiguy110/tandem/internal/agentadapter"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/elicitation"
	"github.com/aiguy110/tandem/internal/runtimeinstall"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/uploads"
)

// openSandboxes sets up the containers of sandboxed sessions and removes those left behind.
func (d *server) openSandboxes(ctx context.Context) error {
	sandboxCards := &sandbox.Cards{Center: d.notificationCenter, SessionName: func(id string) string {
		if s := d.agents.Get(id); s != nil {
			return s.DisplayName()
		}
		return id
	}}
	d.sandboxes = sandbox.New(SandboxOptions(d.cfg, d.exe, d.token, sandbox.Options{
		InferenceKey: d.inferenceKeys.SessionKey, Ask: sandboxCards.Ask, SignIn: sandboxCards.SignIn,
		Elicit: func(ctx context.Context, id, reqID string, request elicitation.Request) (elicitation.Answer, error) {
			s := d.agents.Get(id)
			if s == nil {
				return elicitation.Answer{}, errors.New("the session is not open")
			}
			return s.RequestElicitation(ctx, reqID, request)
		},
		Decided: func(id, message string) {
			s := d.agents.Get(id)
			if s == nil {
				return
			}
			if _, err := s.Prompt(context.Background(), []agentadapter.PromptBlock{{Type: "text", Text: message}}); err != nil {
				slog.Warn("sandbox access decision not delivered", "session_id", id, "error", err)
			}
		},
	}))
	d.sandboxes.Sweep()
	d.onStop(func() { d.sandboxes.Shutdown() })
	d.onNotificationAction(matchID(sandbox.IsNotification), sandboxCards.HandleAction)
	return nil
}

// SandboxOptions fills in the options every sandbox manager shares.
func SandboxOptions(cfg config.Config, exe, token string, o sandbox.Options) sandbox.Options {
	o.Home, o.Executable, o.Token = cfg.Home, exe, token
	o.ReadOnly = []string{cfg.RuntimeRoot}
	if cfg.Bun.Managed {
		o.ReadOnly = append(o.ReadOnly, cfg.Bun.Root)
	} else if bun, err := exec.LookPath(cfg.Bun.Command); err == nil {
		o.ReadOnly = append(o.ReadOnly, bun)
	}
	o.Uploads = func(id string) string { return uploads.SessionDir(cfg.UploadsDir, id) }
	o.CLIs = func() map[string][]string { return runtimeinstall.CLIs(cfg) }
	return o
}
