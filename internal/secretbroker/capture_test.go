package secretbroker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultCapture(t *testing.T) {
	const secret = "PRD-0123456789"
	fv := &fakeVault{unlocked: true}
	var requested []Request
	var takes, probes int
	var probeErr, takeErr error
	b := New(Options{Token: "token", AgentExists: func(id string) bool { return id == "a1" || id == "a2" }, Vault: fv,
		OnRequest: func(r Request) { requested = append(requested, r) },
		Capture: func(_ context.Context, sessionID, browserID, origin, selector string, copy, probe bool) ([]byte, error) {
			if sessionID != "a1" || browserID != "b1" || origin != "https://shop.example" || selector != "#copy" || !copy {
				t.Errorf("capture(%s, %s, %s, %s, %v)", sessionID, browserID, origin, selector, copy)
			}
			if probe {
				probes++
				return nil, probeErr
			}
			takes++
			if takeErr != nil {
				return nil, takeErr
			}
			return []byte(secret), nil
		}})
	valid := VaultCaptureRequest{SessionID: "a1", BrowserID: "b1", Origin: "https://shop.example/keys", ItemID: "i1", Field: "Cert ID", Selector: "#copy", Copy: true, Reason: "r"}
	for name, change := range map[string]func(*VaultCaptureRequest){
		"password field": func(r *VaultCaptureRequest) { r.Field = "Password" },
		"existing field": func(r *VaultCaptureRequest) { r.Field = "username" },
		"no selector":    func(r *VaultCaptureRequest) { r.Selector = "" },
		"other origin":   func(r *VaultCaptureRequest) { r.Origin = "https://evil.example" },
		"unknown item":   func(r *VaultCaptureRequest) { r.ItemID = "i9" },
	} {
		in := valid
		change(&in)
		if out := postJSON(t, b, "/internal/vault/capture", in); out["error"] == nil {
			t.Errorf("%s accepted: %v", name, out)
		}
	}
	probeErr = errors.New("no such element")
	if out := postJSON(t, b, "/internal/vault/capture", valid); out["error"] != "no such element" {
		t.Fatalf("missing element: %v", out)
	}
	if len(requested) != 0 {
		t.Fatalf("refused captures raised cards: %+v", requested)
	}
	probeErr = nil
	run := func(session, grant string) map[string]any {
		return postJSON(t, b, "/internal/vault/capture/run", map[string]string{"sessionId": session, "grantId": grant})
	}
	out := postJSON(t, b, "/internal/vault/capture", valid)
	id, _ := out["requestId"].(string)
	if card := requested[0]; id == "" || card.Usage != "vault_capture" || card.Field != "Cert ID" || card.Selector != "#copy" || !card.Copy || card.ItemName != "Shop" {
		t.Fatalf("request = %v, card = %+v", out, card)
	}
	if takes != 0 {
		t.Fatal("captured before approval")
	}
	if err := b.Resolve(id, nil, false); err != nil {
		t.Fatal(err)
	}
	_, _, grantID, _ := b.Status("a1", id)
	if out := run("a2", grantID); out["error"] == nil {
		t.Fatal("another session ran the capture")
	}
	if err := b.Fill(context.Background(), VaultFillRequest{SessionID: "a1", GrantID: grantID, Field: "password"}); err == nil {
		t.Fatal("a capture approval filled a password")
	}
	// A locked vault must not consume a value the page may show only once.
	fv.unlocked = false
	if out := run("a1", grantID); out["unlockRequestId"] == nil || takes != 0 {
		t.Fatalf("locked run = %v, takes %d", out, takes)
	}
	fv.unlocked = true
	takeErr = errors.New("nothing copied")
	if out := run("a1", grantID); out["error"] != "nothing copied" {
		t.Fatalf("run = %v", out)
	}
	takeErr, fv.addErr = nil, errors.New("offline")
	if out := run("a1", grantID); out["error"] == nil || strings.Contains(out["error"].(string), secret) {
		t.Fatalf("run = %v", out)
	}
	if texts, _ := b.Redact("a1", []string{"x " + secret}); strings.Contains(texts[0], secret) {
		t.Fatal("captured value not redacted")
	}
	fv.addErr = nil
	cards, taken := len(requested), takes
	other := valid
	other.Field = "Other"
	if out := postJSON(t, b, "/internal/vault/capture", other); out["grantId"] != nil {
		t.Fatal("approval reused for another field")
	}
	if out := postJSON(t, b, "/internal/vault/capture", valid); out["grantId"] != grantID || len(requested) != cards+1 {
		t.Fatalf("retry asked again: %v", out)
	}
	if out := run("a1", grantID); out["bytes"] != float64(len(secret)) {
		t.Fatalf("run = %v", out)
	}
	if takes != taken || len(fv.added) != 1 || fv.added[0] != "https://shop.example|i1|Cert ID|"+secret {
		t.Fatalf("takes = %d (was %d), added = %v", takes, taken, fv.added)
	}
	if out := run("a1", grantID); out["error"] == nil {
		t.Fatal("the approval survived its capture")
	}
}

func TestVaultFile(t *testing.T) {
	workspace := t.TempDir()
	fv := &fakeVault{unlocked: true}
	b := New(Options{Token: "token", AgentExists: func(id string) bool { return id == "a1" }, Vault: fv, Workspace: func(string) string { return workspace }})
	valid := VaultFileRequest{SessionID: "a1", Origin: "https://shop.example", ItemID: "i1", Field: "password", Path: ".env", Reason: "r"}
	for name, change := range map[string]func(*VaultFileRequest){
		"totp":          func(r *VaultFileRequest) { r.Field = "totp" },
		"missing field": func(r *VaultFileRequest) { r.Field = "nope" },
		"outside path":  func(r *VaultFileRequest) { r.Path = "../x" },
		"other origin":  func(r *VaultFileRequest) { r.Origin = "https://evil.example" },
	} {
		in := valid
		change(&in)
		if out := postJSON(t, b, "/internal/vault/file", in); out["error"] == nil {
			t.Errorf("%s accepted: %v", name, out)
		}
	}
	id, _ := postJSON(t, b, "/internal/vault/file", valid)["requestId"].(string)
	fv.unlocked = false
	if err := b.Resolve(id, nil, false); err == nil {
		t.Fatal("approved with a locked vault")
	}
	if done, _, _, _ := b.Status("a1", id); done {
		t.Fatal("failed approval finished the request")
	}
	fv.unlocked = true
	if err := b.Resolve(id, nil, false); err != nil {
		t.Fatal(err)
	}
	_, _, grantID, _ := b.Status("a1", id)
	marker := "{{TANDEM_SECRET:" + grantID + "}}"
	if err := b.FileWrite(FileWriteRequest{SessionID: "a1", Path: "other", Revision: "missing", Content: marker}); err == nil {
		t.Fatal("wrote the value to another file")
	}
	if err := b.FileWrite(FileWriteRequest{SessionID: "a1", Path: ".env", Revision: "missing", Content: "KEY=" + marker}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(workspace, ".env")); string(raw) != `KEY=p&ss "w/rd"` {
		t.Fatalf("file = %q", raw)
	}
	if read, err := b.FileRead(FileReadRequest{SessionID: "a1", Path: ".env"}); err != nil || read.Content != "KEY="+marker {
		t.Fatalf("read = %+v, %v", read, err)
	}
}
