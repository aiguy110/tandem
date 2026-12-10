package acpadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
)

func TestTerminalAuthMethodsRunTheLaunchCommandWithMethodArgsAndEnv(t *testing.T) {
	a := &Adapter{cfg: AdapterConfig{SessionID: "s1", Transport: acp.Config{
		Command: "/usr/bin/node",
		Args:    []string{"bridge.js"},
		Env:     []string{"PATH=/bin", "NO_BROWSER=0"},
	}}}
	raw := []json.RawMessage{
		json.RawMessage(`{"id":"agent-only","name":"Agent","type":"agent"}`),
		json.RawMessage(`{"id":"claude-login","name":"Log in","description":"Run /login","type":"terminal","args":["--cli"],"env":{"NO_BROWSER":"1"}}`),
		json.RawMessage(`{"id":"","name":"No id","type":"terminal"}`),
		json.RawMessage(`not json`),
	}
	got := a.terminalAuthMethods(raw)
	want := []agentadapter.TerminalAuthMethod{{
		ID:          "claude-login",
		Name:        "Log in",
		Description: "Run /login",
		Argv:        []string{"/usr/bin/node", "bridge.js", "--cli"},
		Env:         []string{"PATH=/bin", "NO_BROWSER=0", "NO_BROWSER=1"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("methods = %#v, want %#v", got, want)
	}
	// The launch config must not be aliased by a method's argv or env.
	got[0].Argv[0], got[0].Env[0] = "x", "x"
	if a.cfg.Transport.Command != "/usr/bin/node" || a.cfg.Transport.Env[0] != "PATH=/bin" {
		t.Fatal("auth method shares storage with the launch config")
	}
}

func TestAuthRequiredWrapsOnlyTheAuthRequiredCode(t *testing.T) {
	methods := []agentadapter.TerminalAuthMethod{{ID: "login", Argv: []string{"agent", "login"}}}
	a := &Adapter{authMethods: methods}

	err := a.authRequired(fmt.Errorf("session/prompt: %w", &acp.RPCError{Code: -32000, Message: "Authentication required"}))
	var auth *agentadapter.AuthRequiredError
	if !errors.As(err, &auth) || !reflect.DeepEqual(auth.Methods, methods) {
		t.Fatalf("err = %v, want AuthRequiredError with the advertised methods", err)
	}

	other := &acp.RPCError{Code: -32603, Message: "internal"}
	if err := a.authRequired(other); errors.As(err, &auth) || err != other {
		t.Fatalf("non-auth RPC error rewrapped: %v", err)
	}
}
