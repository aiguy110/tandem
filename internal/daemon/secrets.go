package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/secretbroker"
	"github.com/aiguy110/tandem/internal/vault"
	"github.com/aiguy110/tandem/internal/wire"
)

// openVault opens the Bitwarden vault, which stays locked until the user unlocks it.
func (d *server) openVault(ctx context.Context) error {
	vaultIdleLock := vault.DefaultIdleLock
	if raw := strings.TrimSpace(os.Getenv("TANDEM_VAULT_IDLE_LOCK")); raw == "off" {
		vaultIdleLock = 0
	} else if raw != "" {
		if parsed, parseErr := time.ParseDuration(raw); parseErr == nil {
			vaultIdleLock = parsed
		} else {
			slog.Warn("ignoring invalid TANDEM_VAULT_IDLE_LOCK", "value", raw, "error", parseErr)
		}
	}
	d.bitwarden = vault.New(vault.Options{
		AppDataDir: filepath.Join(d.cfg.Home, "bitwarden"),
		IdleLock:   vaultIdleLock,
		OnLock: func() {
			if d.secrets != nil {
				d.secrets.RevokeVaultGrants()
			}
		},
	})
	d.onStop(func() { d.bitwarden.Lock("daemon_stop") })
	return nil
}

// openSecrets sets up agents' requests for secrets and vault items.
func (d *server) openSecrets(ctx context.Context) error {
	d.secrets = secretbroker.New(secretbroker.Options{
		Token: d.token,
		Vault: d.bitwarden,
		Fill: func(ctx context.Context, sessionID, browserID, origin string, requirePassword bool, value []byte) error {
			if browserID == "" {
				browserID = browser.DefaultBrowserID
			}
			if !browser.ValidBrowserID(browserID) {
				return errors.New("invalid browserId")
			}
			return d.broker.FillFocused(ctx, browser.InstanceKey(sessionID, browserID), origin, requirePassword, value)
		},
		Capture: func(ctx context.Context, sessionID, browserID, origin, selector string, copy, probe bool) ([]byte, error) {
			if browserID == "" {
				browserID = browser.DefaultBrowserID
			}
			if !browser.ValidBrowserID(browserID) {
				return nil, errors.New("invalid browserId")
			}
			return d.broker.Capture(ctx, browser.InstanceKey(sessionID, browserID), browser.CaptureRequest{Origin: origin, Selector: selector, Copy: copy, Probe: probe})
		},
		AgentExists: func(id string) bool { return d.agents != nil && d.agents.Get(id) != nil },
		Workspace: func(id string) string {
			if d.agents == nil {
				return ""
			}
			return d.agents.CWD(id)
		},
		OnRequest: func(req secretbroker.Request) {
			event := newSecretRequestEvent(req)
			pushAgentEvent(d.agents, req.SessionID, event)
			blockForRequest(d.agents.Get(req.SessionID))
			details, err := wire.Encode(event, "kind", event.EventKind())
			if err != nil {
				slog.Error("secret request card not raised", "session_id", req.SessionID, "request_id", req.RequestID, "error", err)
				return
			}
			d.attentionSources.request(attentionSecret, req.SessionID, req.RequestID, secretAttentionTitle(req.Usage), "", json.RawMessage(details))
		},
		OnResolved: func(sessionID, requestID string, granted bool) {
			d.attentionSources.resolve(sessionAttentionID(attentionSecret, sessionID, requestID), attentionDecision(granted))
			pushAgentEvent(d.agents, sessionID, secretResolvedEvent{RequestID: requestID, Granted: granted})
			unblockAfterRequest(d.agents.Get(sessionID), false)
		},
	})
	for _, path := range []string{
		"/internal/secrets/request", "/internal/secrets/status", "/internal/secrets/proxy", "/internal/secrets/file/read", "/internal/secrets/file/write", "/internal/secrets/redact",
		"/internal/vault/state", "/internal/vault/list", "/internal/vault/request", "/internal/vault/create", "/internal/vault/capture", "/internal/vault/capture/run", "/internal/vault/file", "/internal/vault/fill", "/internal/vault/lock",
	} {
		d.routes.exact(path, d.secrets.ServeHTTP)
	}
	d.clientOptions.ResolveSecret = d.secrets.ResolveForSession
	return nil
}
