package secretbroker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aiguy110/tandem/internal/vault"
)

type fakeVault struct {
	unlocked bool
}

func (f *fakeVault) State(context.Context) (vault.State, error) {
	if f.unlocked {
		return vault.State{Status: vault.StatusUnlocked}, nil
	}
	return vault.State{Status: vault.StatusLocked}, nil
}
func (f *fakeVault) Unlock(_ context.Context, pw []byte) error {
	if string(pw) != "master" {
		return errors.New("invalid master password")
	}
	f.unlocked = true
	return nil
}
func (f *fakeVault) Lock(string) { f.unlocked = false }
func (f *fakeVault) login() vault.Login {
	return vault.Login{ItemID: "i1", Name: "Shop", Username: "me", Hosts: []string{"shop.example"}, Fields: []string{"username", "password"}}
}
func (f *fakeVault) List(_ context.Context, origin string) ([]vault.Login, error) {
	if origin != "https://shop.example" {
		return []vault.Login{}, nil
	}
	return []vault.Login{f.login()}, nil
}
func (f *fakeVault) Lookup(_ context.Context, origin, id string) (vault.Login, error) {
	if origin != "https://shop.example" || id != "i1" {
		return vault.Login{}, vault.ErrNoSuchItem
	}
	return f.login(), nil
}
func (f *fakeVault) Value(_ context.Context, _, _, field string) ([]byte, bool, error) {
	if !f.unlocked {
		return nil, false, vault.ErrLocked
	}
	if field == "password" {
		return []byte(`p&ss "w/rd"`), true, nil
	}
	return []byte("me"), false, nil
}
func (f *fakeVault) SetupCommands() []string { return []string{"bw login"} }

func postJSON(t *testing.T, b *Broker, path string, body any) map[string]any {
	t.Helper()
	encoded, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func TestVaultUnlockRequestFillAndRedact(t *testing.T) {
	type fill struct {
		origin          string
		requirePassword bool
		value           string
	}
	var fills []fill
	fv := &fakeVault{}
	var requested []Request
	b := New(Options{Token: "token", AgentExists: func(id string) bool { return id == "a1" }, Vault: fv,
		OnRequest: func(r Request) { requested = append(requested, r) },
		Fill: func(_ context.Context, sessionID, browserID, origin string, requirePassword bool, value []byte) error {
			if sessionID != "a1" || browserID != "default" {
				t.Fatalf("fill for %s/%s", sessionID, browserID)
			}
			fills = append(fills, fill{origin, requirePassword, string(value)})
			return nil
		}})

	// Agents cannot forge vault requests through the generic endpoint.
	if _, err := b.Register(Request{SessionID: "a1", Service: "x", Usage: "vault", ItemID: "i1", Origin: "https://shop.example"}); err == nil {
		t.Fatal("generic register accepted usage vault")
	}

	out := postJSON(t, b, "/internal/vault/list", VaultListRequest{SessionID: "a1", Origin: "https://Shop.example/login?x=1"})
	unlockID, _ := out["unlockRequestId"].(string)
	if unlockID == "" {
		t.Fatalf("locked list = %v", out)
	}
	if again := postJSON(t, b, "/internal/vault/request", VaultLoginRequest{SessionID: "a1", Origin: "https://shop.example", ItemID: "i1"}); again["unlockRequestId"] != unlockID {
		t.Fatalf("second locked call made another unlock request: %v", again)
	}
	if err := b.Resolve(unlockID, []byte("wrong"), false); err == nil {
		t.Fatal("wrong master password accepted")
	}
	if done, _, _, _ := b.Status("a1", unlockID); done {
		t.Fatal("wrong password completed the unlock request")
	}
	if err := b.Resolve(unlockID, []byte("master"), false); err != nil {
		t.Fatal(err)
	}
	if done, denied, _, _ := b.Status("a1", unlockID); !done || denied {
		t.Fatal("unlock request not completed")
	}

	out = postJSON(t, b, "/internal/vault/list", VaultListRequest{SessionID: "a1", Origin: "https://shop.example"})
	if logins, _ := out["logins"].([]any); len(logins) != 1 {
		t.Fatalf("list = %v", out)
	}
	if out := postJSON(t, b, "/internal/vault/request", VaultLoginRequest{SessionID: "a1", Origin: "https://evil.example", ItemID: "i1"}); out["error"] == nil {
		t.Fatalf("login requested for a non-matching origin: %v", out)
	}
	out = postJSON(t, b, "/internal/vault/request", VaultLoginRequest{SessionID: "a1", Origin: "https://shop.example", ItemID: "i1", Reason: "checkout"})
	requestID, _ := out["requestId"].(string)
	last := requested[len(requested)-1]
	if requestID == "" || last.Usage != "vault" || last.ItemName != "Shop" || last.Username != "me" {
		t.Fatalf("request = %v, event %+v", out, last)
	}
	if err := b.Resolve(requestID, nil, false); err != nil {
		t.Fatal(err)
	}
	_, _, grantID, _ := b.Status("a1", requestID)

	if err := b.Fill(context.Background(), VaultFillRequest{SessionID: "other", BrowserID: "default", GrantID: grantID, Field: "password"}); err == nil {
		t.Fatal("another session used the grant")
	}
	for _, field := range []string{"username", "password"} {
		if err := b.Fill(context.Background(), VaultFillRequest{SessionID: "a1", BrowserID: "default", GrantID: grantID, Field: field}); err != nil {
			t.Fatal(err)
		}
	}
	if len(fills) != 2 || fills[0] != (fill{"https://shop.example", false, "me"}) || fills[1] != (fill{"https://shop.example", true, `p&ss "w/rd"`}) {
		t.Fatalf("fills = %+v", fills)
	}

	secret := `p&ss "w/rd"`
	jsonEscaped, _ := json.Marshal(secret)
	texts := []string{
		"value: " + secret,
		"body=" + url.QueryEscape(secret),
		`{"v":` + string(jsonEscaped) + `}`,
		"b64 " + base64.StdEncoding.EncodeToString([]byte(secret)),
		"username me stays visible",
	}
	redacted, count := b.Redact("a1", texts)
	if count != 4 || strings.Contains(strings.Join(redacted, "\n"), "w/rd") || redacted[4] != "username me stays visible" {
		t.Fatalf("redacted %d: %q", count, redacted)
	}
	if _, count := b.Redact("other", []string{secret}); count != 0 {
		t.Fatal("redacted another session's output")
	}

	b.RevokeVaultGrants()
	if err := b.Fill(context.Background(), VaultFillRequest{SessionID: "a1", BrowserID: "default", GrantID: grantID, Field: "password"}); err == nil {
		t.Fatal("revoked grant still fills")
	}
	if _, count := b.Redact("a1", []string{secret}); count != 1 {
		t.Fatal("redaction must outlive the grant")
	}
}
