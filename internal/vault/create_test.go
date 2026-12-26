package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPasswordPolicy(t *testing.T) {
	for _, p := range []PasswordPolicy{{Length: 7}, {Length: 129}, {Length: 20, Symbols: "! "}, {Length: 20, Symbols: "a"}, {Length: 20, Symbols: "é"}, {Length: 20, Symbols: "!!"}} {
		if _, err := p.generate(); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	for _, p := range []PasswordPolicy{{Length: 8, Symbols: "-"}, {Length: 8}, {Length: 128, Symbols: DefaultPasswordSymbols}} {
		seen := map[string]bool{}
		for range 200 {
			raw, err := p.generate()
			if err != nil {
				t.Fatal(err)
			}
			pw := string(raw)
			if len(pw) != p.Length || seen[pw] || !strings.ContainsAny(pw, lowercase) || !strings.ContainsAny(pw, uppercase) || !strings.ContainsAny(pw, digits) ||
				(p.Symbols != "" && !strings.ContainsAny(pw, p.Symbols)) || strings.Trim(pw, lowercase+uppercase+digits+p.Symbols) != "" {
				t.Fatalf("policy %+v generated %q", p, pw)
			}
			seen[pw] = true
		}
	}
}

func TestVaultCreate(t *testing.T) {
	v, _ := fakeVault(t, nil)
	ctx := context.Background()
	in := NewLogin{Origin: "https://new.example", Name: "New", Username: "me@example.com", Password: PasswordPolicy{Length: 24, Symbols: "!"}}
	if _, err := v.Create(ctx, in); !errors.Is(err, ErrLocked) {
		t.Fatalf("create while locked: %v", err)
	}
	if err := v.Unlock(ctx, []byte("correct")); err != nil {
		t.Fatal(err)
	}
	var sent string
	reply := createReply
	defer func() { createReply = reply }()
	createReply = func(stdin []byte) ([]byte, error) {
		out, err := reply(stdin)
		sent = string(out)
		return out, err
	}
	id, err := v.Create(ctx, in)
	if err != nil || id != "new1" {
		t.Fatalf("create = %q, %v", id, err)
	}
	for _, want := range []string{`"name":"New"`, `"username":"me@example.com"`, `"uri":"https://new.example"`, `"type":1`} {
		if !strings.Contains(sent, want) {
			t.Errorf("item %s lacks %s", sent, want)
		}
	}
	createReply = func([]byte) ([]byte, error) {
		return []byte(`{"id":"new2","login":{"password":"other"}}`), nil
	}
	if _, err := v.Create(ctx, in); err == nil {
		t.Fatal("accepted a saved login with another password")
	}
}

// A failing bw must not put the piped item into the error, which is logged
// and shown in the UI.
func TestExecRunnerInput(t *testing.T) {
	script := filepath.Join(t.TempDir(), "bw")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat\n[ \"$1\" = ok ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := execRunner(context.Background(), script, os.Environ(), []byte("topsecret"), "ok")
	if err != nil || string(out) != "topsecret" {
		t.Fatalf("out = %q, %v", out, err)
	}
	if _, err := execRunner(context.Background(), script, os.Environ(), []byte("topsecret"), "fail"); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("error = %v", err)
	}
}
