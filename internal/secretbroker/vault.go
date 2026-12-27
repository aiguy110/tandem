package secretbroker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/aiguy110/tandem/internal/vault"
)

// Vault is the Bitwarden backend (internal/vault.Vault).
type Vault interface {
	State(ctx context.Context) (vault.State, error)
	Unlock(ctx context.Context, password []byte) error
	Lock(reason string)
	List(ctx context.Context, origin string) ([]vault.Login, error)
	Lookup(ctx context.Context, origin, itemID string) (vault.Login, error)
	Value(ctx context.Context, origin, itemID, field string) (value []byte, fillOnly bool, err error)
	Create(ctx context.Context, in vault.NewLogin) (itemID string, err error)
	AddField(ctx context.Context, origin, itemID, name string, value []byte) error
	SetupCommands() []string
}

// FillFunc types value into the focused field of a session's browser. It
// must refuse unless that field's frame has exactly origin, and must require
// a password input when requirePassword is set.
type FillFunc func(ctx context.Context, sessionID, browserID, origin string, requirePassword bool, value []byte) error

const (
	redactedMarker = "[REDACTED SECRET]"
	// Shorter values would garble ordinary page text when redacted.
	minRedactBytes = 4
)

// normalizeVaultOrigin accepts any http(s) origin: unlike the HTTP proxy, a
// fill never makes the daemon dial the origin, so LAN admin pages are fine.
func normalizeVaultOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return "", errors.New("origin must be an http(s) origin such as https://example.com")
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

type vaultLocked struct {
	Status          string `json:"status"`
	UnlockRequestID string `json:"unlockRequestId"`
}

// vaultReady returns nil when the vault is unlocked. When it is locked it
// returns the pending unlock request the caller must wait on.
func (b *Broker) vaultReady(ctx context.Context, sessionID, origin string) (*vaultLocked, error) {
	state, err := b.opts.Vault.State(ctx)
	if err != nil {
		return nil, err
	}
	switch state.Status {
	case vault.StatusUnlocked:
		return nil, nil
	case vault.StatusUnauthenticated:
		return nil, errors.New("the Tandem Bitwarden CLI is not logged in. Ask the user to run, in a terminal on the Tandem host: " + strings.Join(b.opts.Vault.SetupCommands(), " ; "))
	}
	b.mu.Lock()
	for _, r := range b.requests {
		if r.SessionID == sessionID && r.Usage == "vault_unlock" && !r.done {
			id := r.RequestID
			b.mu.Unlock()
			return &vaultLocked{Status: vault.StatusLocked, UnlockRequestID: id}, nil
		}
	}
	b.mu.Unlock()
	reason := "Unlock Bitwarden so this session can look up logins for " + origin
	if state.UserEmail != "" {
		reason += " (account " + state.UserEmail + ")"
	}
	id, err := b.add(Request{SessionID: sessionID, Service: "Bitwarden", Usage: "vault_unlock", Origin: origin, Reason: reason})
	if err != nil {
		return nil, err
	}
	return &vaultLocked{Status: vault.StatusLocked, UnlockRequestID: id}, nil
}

// resolveUnlock unlocks the vault with the master password typed into the
// UI. A wrong password leaves every unlock request pending so the form can
// retry; success completes all of them.
func (b *Broker) resolveUnlock(password []byte) error {
	defer func() {
		for i := range password {
			password[i] = 0
		}
	}()
	if b.opts.Vault == nil {
		return errors.New("the Bitwarden vault is not configured")
	}
	if len(password) == 0 || len(password) > 4096 {
		return errors.New("enter the master password")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := b.opts.Vault.Unlock(ctx, password); err != nil {
		slog.Info("bitwarden unlock failed", "error", err)
		return err
	}
	type done struct{ sessionID, requestID string }
	var completed []done
	b.mu.Lock()
	for _, r := range b.requests {
		if r.Usage == "vault_unlock" && !r.done {
			r.done = true
			completed = append(completed, done{r.SessionID, r.RequestID})
		}
	}
	b.mu.Unlock()
	for _, c := range completed {
		slog.Info("secret request resolved", "session", c.sessionID, "request_id", c.requestID, "granted", true, "usage", "vault_unlock")
		if b.opts.OnResolved != nil {
			b.opts.OnResolved(c.sessionID, c.requestID, true)
		}
	}
	return nil
}

// RevokeVaultGrants drops every vault grant; the vault calls it on lock.
func (b *Broker) RevokeVaultGrants() {
	b.mu.Lock()
	revoked := 0
	for id, g := range b.grants {
		if g.usage == "vault" {
			delete(b.grants, id)
			revoked++
		}
	}
	b.mu.Unlock()
	if revoked > 0 {
		slog.Info("vault grants revoked", "count", revoked)
	}
}

type VaultListRequest struct {
	SessionID string `json:"sessionId"`
	Origin    string `json:"origin"`
}

type VaultLoginRequest struct {
	SessionID string `json:"sessionId"`
	Origin    string `json:"origin"`
	ItemID    string `json:"itemId"`
	Reason    string `json:"reason"`
}

type VaultCreateRequest struct {
	SessionID string `json:"sessionId"`
	Origin    string `json:"origin"`
	Name      string `json:"name"`
	Username  string `json:"username"`
	Reason    string `json:"reason"`
	// PasswordLength 0 and PasswordSymbols nil select the defaults; an empty
	// PasswordSymbols allows no symbols.
	PasswordLength  int     `json:"passwordLength"`
	PasswordSymbols *string `json:"passwordSymbols"`
}

func (in VaultCreateRequest) policy() (vault.PasswordPolicy, error) {
	p := vault.PasswordPolicy{Length: vault.DefaultPasswordLength, Symbols: vault.DefaultPasswordSymbols}
	if in.PasswordLength != 0 {
		p.Length = in.PasswordLength
	}
	if in.PasswordSymbols != nil {
		p.Symbols = *in.PasswordSymbols
	}
	return p, p.Validate()
}

func validLabel(s string, max int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= max && !strings.ContainsFunc(s, unicode.IsControl)
}

// createLogin saves an approved login and checks that the vault offers it for
// its origin. It returns the item ID whenever the item is known to exist,
// even with an error; req.ItemID is set when an earlier attempt saved it.
func (b *Broker) createLogin(req Request) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	locked, err := b.vaultReady(ctx, req.SessionID, req.Origin)
	if err != nil {
		return req.ItemID, err
	}
	if locked != nil {
		return req.ItemID, errors.New("Bitwarden locked while this request was waiting. Unlock it from its own card, then approve this again")
	}
	itemID := req.ItemID
	if itemID == "" {
		itemID, err = b.opts.Vault.Create(ctx, vault.NewLogin{Origin: req.Origin, Name: req.ItemName, Username: req.Username, Password: *req.PasswordPolicy})
		if err != nil {
			return "", err
		}
	}
	if _, err := b.opts.Vault.Lookup(ctx, req.Origin, itemID); err != nil {
		return itemID, fmt.Errorf("the login was saved, but Tandem could not read it back for %s: %w", req.Origin, err)
	}
	return itemID, nil
}

type VaultFillRequest struct {
	SessionID string `json:"sessionId"`
	BrowserID string `json:"browserId"`
	GrantID   string `json:"grantId"`
	Field     string `json:"field"`
}

// Fill types one field of a granted login into the session's browser.
func (b *Broker) Fill(ctx context.Context, in VaultFillRequest) error {
	if b.opts.Fill == nil {
		return errors.New("the shared browser is disabled")
	}
	b.mu.Lock()
	g := b.grants[in.GrantID]
	if g == nil || g.sessionID != in.SessionID || g.usage != "vault" || !b.opts.Now().Before(g.expires) {
		b.mu.Unlock()
		return errors.New("invalid or expired vault grant; Bitwarden may have locked, so call vault_request again")
	}
	origin, itemID := g.origin, g.itemID
	b.mu.Unlock()
	value, fillOnly, err := b.opts.Vault.Value(ctx, origin, itemID, in.Field)
	if err != nil {
		return err
	}
	defer func() {
		for i := range value {
			value[i] = 0
		}
	}()
	if fillOnly {
		b.redactLater(in.SessionID, value)
	}
	if err := b.opts.Fill(ctx, in.SessionID, in.BrowserID, origin, in.Field == vault.FieldPassword, value); err != nil {
		slog.Info("vault fill refused", "session", in.SessionID, "grant", in.GrantID, "field_kind", fieldKind(in.Field), "origin", origin, "error", err)
		return err
	}
	slog.Info("vault value filled", "session", in.SessionID, "grant", in.GrantID, "field_kind", fieldKind(in.Field), "origin", origin)
	return nil
}

// redactLater adds value to those hidden from the session's browser output.
func (b *Broker) redactLater(sessionID string, value []byte) {
	if len(value) < minRedactBytes {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.redact[sessionID] {
		if bytes.Equal(v, value) {
			return
		}
	}
	b.redact[sessionID] = append(b.redact[sessionID], bytes.Clone(value))
}

func fieldKind(field string) string {
	switch field {
	case vault.FieldUsername, vault.FieldPassword, vault.FieldTOTP:
		return field
	}
	return "custom"
}

// Redact replaces every encoding of the session's filled values in texts.
func (b *Broker) Redact(sessionID string, texts []string) ([]string, int) {
	b.mu.Lock()
	values := b.redact[sessionID]
	b.mu.Unlock()
	if len(values) == 0 {
		return texts, 0
	}
	var forms []string
	for _, v := range values {
		forms = append(forms, redactionForms(string(v))...)
	}
	count := 0
	for i, text := range texts {
		for _, form := range forms {
			if n := strings.Count(text, form); n > 0 {
				text = strings.ReplaceAll(text, form, redactedMarker)
				count += n
			}
		}
		texts[i] = text
	}
	return texts, count
}

func redactionForms(v string) []string {
	forms := []string{v, url.QueryEscape(v), url.PathEscape(v),
		base64.StdEncoding.EncodeToString([]byte(v)), base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v))}
	if quoted, err := json.Marshal(v); err == nil {
		forms = append(forms, string(quoted[1:len(quoted)-1]))
	}
	var plain strings.Builder
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		s := strings.TrimSpace(plain.String())
		forms = append(forms, s[1:len(s)-1])
	}
	// Longest first, so a form never leaves part of a longer one behind.
	seen := map[string]bool{}
	unique := forms[:0]
	for _, f := range forms {
		if f != "" && !seen[f] {
			seen[f] = true
			unique = append(unique, f)
		}
	}
	for i := 1; i < len(unique); i++ {
		for j := i; j > 0 && len(unique[j]) > len(unique[j-1]); j-- {
			unique[j], unique[j-1] = unique[j-1], unique[j]
		}
	}
	return unique
}

func (b *Broker) serveRedact(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		SessionID string   `json:"sessionId"`
		Texts     []string `json:"texts"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&body) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	texts, count := b.Redact(body.SessionID, body.Texts)
	if count == 0 {
		// Unchanged texts are not echoed back; most calls take this path.
		writeJSON(w, 200, map[string]any{"redactions": 0})
		return
	}
	slog.Info("redacted vault values from browser tool output", "session", body.SessionID, "redactions", count)
	writeJSON(w, 200, map[string]any{"texts": texts, "redactions": count})
}

func (b *Broker) serveVault(w http.ResponseWriter, r *http.Request) {
	if b.opts.Vault == nil {
		writeJSON(w, 503, map[string]string{"error": "the Bitwarden vault is not configured"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	fail := func(err error) { writeJSON(w, 400, map[string]string{"error": err.Error()}) }
	switch r.URL.Path {
	case "/internal/vault/state":
		state, err := b.opts.Vault.State(ctx)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"state": state, "setup": b.opts.Vault.SetupCommands()})
	case "/internal/vault/lock":
		b.opts.Vault.Lock("user")
		writeJSON(w, 200, map[string]bool{"ok": true})
	case "/internal/vault/list":
		var body VaultListRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
			fail(errors.New("invalid request"))
			return
		}
		origin, err := b.vaultPreflight(body.SessionID, body.Origin)
		if err != nil {
			fail(err)
			return
		}
		locked, err := b.vaultReady(ctx, body.SessionID, origin)
		if err != nil || locked != nil {
			if err != nil {
				fail(err)
			} else {
				writeJSON(w, 200, locked)
			}
			return
		}
		logins, err := b.opts.Vault.List(ctx, origin)
		if err != nil {
			fail(err)
			return
		}
		slog.Info("vault logins listed", "session", body.SessionID, "origin", origin, "count", len(logins))
		writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "origin": origin, "logins": logins})
	case "/internal/vault/request":
		var body VaultLoginRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
			fail(errors.New("invalid request"))
			return
		}
		origin, err := b.vaultPreflight(body.SessionID, body.Origin)
		if err != nil {
			fail(err)
			return
		}
		if body.ItemID == "" || len(body.ItemID) > 100 || len(body.Reason) > 500 {
			fail(errors.New("invalid itemId or reason"))
			return
		}
		locked, err := b.vaultReady(ctx, body.SessionID, origin)
		if err != nil || locked != nil {
			if err != nil {
				fail(err)
			} else {
				writeJSON(w, 200, locked)
			}
			return
		}
		login, err := b.opts.Vault.Lookup(ctx, origin, body.ItemID)
		if err != nil {
			fail(err)
			return
		}
		id, err := b.add(Request{SessionID: body.SessionID, Service: "Bitwarden: " + login.Name, Reason: body.Reason, Origin: origin, Usage: "vault",
			ItemID: login.ItemID, ItemName: login.Name, Username: login.Username, Hosts: login.Hosts, Fields: login.Fields, HasTOTP: login.HasTOTP, HasHidden: login.HasHidden})
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "requestId": id, "login": login})
	case "/internal/vault/create":
		var body VaultCreateRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
			fail(errors.New("invalid request"))
			return
		}
		origin, err := b.vaultPreflight(body.SessionID, body.Origin)
		if err != nil {
			fail(err)
			return
		}
		if !validLabel(body.Name, 100) || !validLabel(body.Username, 200) || len(body.Reason) > 500 {
			fail(errors.New("a new login needs a name (at most 100 bytes), a username (at most 200), and a reason (at most 500)"))
			return
		}
		policy, err := body.policy()
		if err != nil {
			fail(err)
			return
		}
		locked, err := b.vaultReady(ctx, body.SessionID, origin)
		if err != nil || locked != nil {
			if err != nil {
				fail(err)
			} else {
				writeJSON(w, 200, locked)
			}
			return
		}
		logins, err := b.opts.Vault.List(ctx, origin)
		if err != nil {
			fail(err)
			return
		}
		existing := make([]ExistingLogin, 0, len(logins))
		for _, l := range logins {
			existing = append(existing, ExistingLogin{Name: l.Name, Username: l.Username})
		}
		id, err := b.add(Request{SessionID: body.SessionID, Service: "Bitwarden: " + body.Name, Reason: body.Reason, Origin: origin, Usage: "vault_create",
			ItemName: body.Name, Username: body.Username, PasswordPolicy: &policy, Existing: existing})
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"status": vault.StatusUnlocked, "requestId": id,
			"login": vault.Login{Name: body.Name, Username: body.Username, Fields: []string{vault.FieldUsername, vault.FieldPassword}}})
	case "/internal/vault/capture":
		b.serveCapture(w, r)
	case "/internal/vault/capture/run":
		b.serveCaptureRun(w, r)
	case "/internal/vault/file":
		b.serveVaultFile(w, r)
	case "/internal/vault/fill":
		var body VaultFillRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body) != nil {
			fail(errors.New("invalid request"))
			return
		}
		fillCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if err := b.Fill(fillCtx, body); err != nil {
			fail(err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "field": body.Field})
	}
}

func (b *Broker) vaultPreflight(sessionID, rawOrigin string) (string, error) {
	if b.opts.AgentExists == nil || !b.opts.AgentExists(sessionID) {
		return "", errors.New("no such agent")
	}
	return normalizeVaultOrigin(rawOrigin)
}
