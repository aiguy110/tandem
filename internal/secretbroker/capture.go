package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/vault"
)

// CaptureFunc takes a value from the one element matching selector on origin
// in a session's browser, by reading it or, with copy, by clicking it and
// taking what the page copies. With probe it only checks the element.
type CaptureFunc func(ctx context.Context, sessionID, browserID, origin, selector string, copy, probe bool) ([]byte, error)

type VaultCaptureRequest struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	Origin    string `json:"origin"`
	ItemID    string `json:"itemId"`
	Field     string `json:"field"`
	Selector  string `json:"selector"`
	Copy      bool   `json:"copy"`
	Reason    string `json:"reason"`
}

type VaultFileRequest struct {
	SessionID string `json:"sessionId"`
	Origin    string `json:"origin"`
	ItemID    string `json:"itemId"`
	Field     string `json:"field"`
	Path      string `json:"path"`
	Reason    string `json:"reason"`
}

// captureTarget is everything an approved capture is bound to.
type captureTarget struct {
	browserID, origin, itemID, field, selector string
	copy                                       bool
}

func (r Request) captureTarget() captureTarget {
	return captureTarget{browserID: r.BrowserID, origin: r.Origin, itemID: r.ItemID, field: r.Field, selector: r.Selector, copy: r.Copy}
}

// readVaultBody decodes a vault request; on failure it has written the reply.
func readVaultBody(w http.ResponseWriter, r *http.Request, body any) bool {
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(body) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return false
	}
	return true
}

// openLogin checks the session and origin, and looks up the login. On an
// error or a locked vault it has written the reply.
func (b *Broker) openLogin(w http.ResponseWriter, r *http.Request, sessionID, rawOrigin, itemID string) (string, vault.Login, bool) {
	origin, err := b.vaultPreflight(sessionID, rawOrigin)
	var locked *vaultLocked
	if err == nil {
		locked, err = b.vaultReady(r.Context(), sessionID, origin)
	}
	if err == nil && locked != nil {
		writeJSON(w, 200, locked)
		return "", vault.Login{}, false
	}
	var login vault.Login
	if err == nil {
		login, err = b.opts.Vault.Lookup(r.Context(), origin, itemID)
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return "", vault.Login{}, false
	}
	return origin, login, true
}

func (b *Broker) serveCapture(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) { writeJSON(w, 400, map[string]string{"error": err.Error()}) }
	var body VaultCaptureRequest
	if !readVaultBody(w, r, &body) {
		return
	}
	if b.opts.Capture == nil {
		fail(errors.New("the shared browser is disabled"))
		return
	}
	switch strings.ToLower(body.Field) {
	case vault.FieldUsername, vault.FieldPassword, vault.FieldTOTP:
		fail(errors.New("choose a new custom field name; username, password, and totp cannot be captured into"))
		return
	}
	if !validLabel(body.Field, 100) || !validLabel(body.Selector, 500) || len(body.Reason) > 500 {
		fail(errors.New("a capture needs a field name (at most 100 bytes), a selector (at most 500), and a reason (at most 500)"))
		return
	}
	origin, login, ok := b.openLogin(w, r, body.SessionID, body.Origin, body.ItemID)
	if !ok {
		return
	}
	req := Request{SessionID: body.SessionID, Service: "Bitwarden: " + login.Name, Reason: body.Reason, Origin: origin, Usage: "vault_capture",
		ItemID: login.ItemID, ItemName: login.Name, Username: login.Username, Hosts: login.Hosts, Field: body.Field, Selector: body.Selector, Copy: body.Copy, BrowserID: body.BrowserID}
	// An approval lasts until its capture is saved, so retrying the same
	// capture after a failure does not ask again.
	if id := b.captureGrant(body.SessionID, req.captureTarget()); id != "" {
		writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "grantId": id, "login": login})
		return
	}
	if slices.Contains(login.Fields, body.Field) {
		fail(vault.ErrFieldExists)
		return
	}
	if _, err := b.opts.Capture(r.Context(), body.SessionID, body.BrowserID, origin, body.Selector, body.Copy, true); err != nil {
		fail(err)
		return
	}
	id, err := b.add(req)
	if err != nil {
		fail(err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "requestId": id, "login": login})
}

func (b *Broker) captureGrant(sessionID string, target captureTarget) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, g := range b.grants {
		if g.usage == "vault_capture" && g.sessionID == sessionID && g.capture == target && b.opts.Now().Before(g.expires) {
			return id
		}
	}
	return ""
}

func (b *Broker) serveCaptureRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"sessionId"`
		GrantID   string `json:"grantId"`
	}
	if !readVaultBody(w, r, &body) {
		return
	}
	// Once started, finish even if the agent's call is cancelled: some pages
	// show a secret only once.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	size, locked, err := b.runCapture(ctx, body.SessionID, body.GrantID)
	switch {
	case err != nil:
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case locked != nil:
		writeJSON(w, 200, locked)
	default:
		writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "bytes": size})
	}
}

// runCapture takes the approved value and saves it. A captured value that
// could not be saved stays with the grant, and a retry saves it without
// going back to the page.
func (b *Broker) runCapture(ctx context.Context, sessionID, grantID string) (int, *vaultLocked, error) {
	b.mu.Lock()
	g := b.grants[grantID]
	if g == nil || g.sessionID != sessionID || g.usage != "vault_capture" || !b.opts.Now().Before(g.expires) {
		b.mu.Unlock()
		return 0, nil, errors.New("invalid or expired capture approval")
	}
	if g.busy {
		b.mu.Unlock()
		return 0, nil, errors.New("this capture is already running")
	}
	g.busy = true
	target, value := g.capture, g.secret
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		g.busy = false
		b.mu.Unlock()
	}()
	// Before touching the page, make sure the value can be saved.
	locked, err := b.vaultReady(ctx, sessionID, target.origin)
	if err != nil || locked != nil {
		return 0, locked, err
	}
	if value == nil {
		value, err = b.opts.Capture(ctx, sessionID, target.browserID, target.origin, target.selector, target.copy, false)
		if err != nil {
			slog.Info("vault capture refused", "session", sessionID, "grant", grantID, "origin", target.origin, "copy", target.copy, "error", err)
			return 0, nil, err
		}
		b.redactLater(sessionID, value)
		if len(value) > vault.MaxFieldBytes {
			return 0, nil, fmt.Errorf("the value is %d bytes; a Bitwarden field holds at most %d", len(value), vault.MaxFieldBytes)
		}
		b.mu.Lock()
		g.secret = value
		b.mu.Unlock()
	}
	if err := b.opts.Vault.AddField(ctx, target.origin, target.itemID, target.field, value); err != nil {
		slog.Warn("vault capture not saved", "session", sessionID, "grant", grantID, "origin", target.origin, "item_id", target.itemID, "error", err)
		return 0, nil, fmt.Errorf("Tandem captured the value but could not save it: %w. Tandem still holds it in memory; call again with the same arguments to retry the save", err)
	}
	size := len(value)
	b.mu.Lock()
	delete(b.grants, grantID)
	b.mu.Unlock()
	clear(value)
	slog.Info("vault capture saved", "session", sessionID, "grant", grantID, "origin", target.origin, "item_id", target.itemID, "bytes", size)
	return size, nil, nil
}

func (b *Broker) serveVaultFile(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) { writeJSON(w, 400, map[string]string{"error": err.Error()}) }
	var body VaultFileRequest
	if !readVaultBody(w, r, &body) {
		return
	}
	path, err := normalizeFilePath(body.Path)
	if err != nil {
		fail(err)
		return
	}
	if len(body.Reason) > 500 {
		fail(errors.New("reason must be at most 500 bytes"))
		return
	}
	if body.Field == vault.FieldTOTP {
		fail(errors.New("2FA codes cannot be written to a file"))
		return
	}
	origin, login, ok := b.openLogin(w, r, body.SessionID, body.Origin, body.ItemID)
	if !ok {
		return
	}
	if !slices.Contains(login.Fields, body.Field) {
		fail(fmt.Errorf("%w; it has: %s", vault.ErrNoSuchField, strings.Join(login.Fields, ", ")))
		return
	}
	if b.opts.Workspace == nil || b.opts.Workspace(body.SessionID) == "" {
		fail(errors.New("agent workspace is unavailable"))
		return
	}
	id, err := b.add(Request{SessionID: body.SessionID, Service: "Bitwarden: " + login.Name, Reason: body.Reason, Origin: origin, Usage: "vault_file",
		ItemID: login.ItemID, ItemName: login.Name, Username: login.Username, Hosts: login.Hosts, Field: body.Field, Path: path})
	if err != nil {
		fail(err)
		return
	}
	writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "requestId": id, "login": login})
}

// fileValue reads the field an approved vault_file request asked for.
func (b *Broker) fileValue(req Request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	locked, err := b.vaultReady(ctx, req.SessionID, req.Origin)
	if err != nil {
		return nil, err
	}
	if locked != nil {
		return nil, errors.New("Bitwarden locked while this request was waiting. Unlock it from its own card, then approve this again")
	}
	value, _, err := b.opts.Vault.Value(ctx, req.Origin, req.ItemID, req.Field)
	return value, err
}
