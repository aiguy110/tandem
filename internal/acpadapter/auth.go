package acpadapter

import (
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/aiguy110/tandem/internal/acp"
	"github.com/aiguy110/tandem/internal/agentadapter"
)

// authRequiredCode is ACP's `auth_required` JSON-RPC error code.
const authRequiredCode = -32000

// wireAuthMethod is one entry of initialize's `authMethods`. Only
// `type: "terminal"` methods are usable: Tandem advertises
// `clientCapabilities.auth.terminal` and runs them in the session's Terminal
// tab. Agent-handled methods would need `authenticate`, which the bridges
// Tandem ships do not implement for interactive sign-in.
type wireAuthMethod struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Type        string            `json:"type"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
}

// terminalAuthMethods resolves the terminal methods advertised at initialize
// against the command that launched this agent.
func (a *Adapter) terminalAuthMethods(raw []json.RawMessage) []agentadapter.TerminalAuthMethod {
	var out []agentadapter.TerminalAuthMethod
	for _, entry := range raw {
		var m wireAuthMethod
		if err := json.Unmarshal(entry, &m); err != nil {
			slog.Warn("acp ignoring malformed auth method", "session", a.cfg.SessionID, "error", err)
			continue
		}
		if m.Type != "terminal" || m.ID == "" {
			continue
		}
		if a.cfg.AuthLaunch != nil {
			argv, env, err := a.cfg.AuthLaunch(m.Args, m.Env)
			if err != nil {
				slog.Warn("acp sign-in method unavailable", "session", a.cfg.SessionID, "method", m.ID, "error", err)
				continue
			}
			out = append(out, agentadapter.TerminalAuthMethod{ID: m.ID, Name: m.Name, Description: m.Description, Argv: argv, Env: env})
			continue
		}
		argv := append([]string{a.cfg.Transport.Command}, a.cfg.Transport.Args...)
		argv = append(argv, m.Args...)
		env := a.cfg.Transport.Env
		if env == nil {
			env = []string{}
		}
		env = append([]string{}, env...)
		for k, v := range m.Env {
			// exec keeps the last value of a duplicated key.
			env = append(env, k+"="+v)
		}
		out = append(out, agentadapter.TerminalAuthMethod{ID: m.ID, Name: m.Name, Description: m.Description, Argv: argv, Env: env})
	}
	return out
}

// authRequired wraps err as an AuthRequiredError when the agent answered with
// ACP's auth_required code.
func (a *Adapter) authRequired(err error) error {
	var rpc *acp.RPCError
	if !errors.As(err, &rpc) || rpc.Code != authRequiredCode {
		return err
	}
	a.mu.RLock()
	methods := a.authMethods
	a.mu.RUnlock()
	slog.Warn("acp agent requires authentication", "session", a.cfg.SessionID, "terminal_methods", len(methods), "message", rpc.Message)
	return &agentadapter.AuthRequiredError{Err: err, Methods: methods}
}

// TerminalAuthMethods returns the terminal sign-in methods the agent
// advertised at initialize.
func (a *Adapter) TerminalAuthMethods() []agentadapter.TerminalAuthMethod {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.authMethods
}
