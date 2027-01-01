package agentadapter

// TerminalAuthMethod is an ACP `terminal` auth method resolved to the exact
// command that performs it: the agent's own launch command with the method's
// args appended and its env merged (ACP auth methods RFD).
type TerminalAuthMethod struct {
	ID, Name, Description string
	Argv                  []string
	// Env is the complete process environment for the sign-in command.
	Env []string
}

// AuthMethod is the client-visible part of a sign-in method; the command and
// environment stay in the daemon.
type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description" ts:"optional"`
}

// AuthRequiredError reports that the agent refused a request until the user
// signs in (ACP `-32000` auth_required). Methods are the sign-in commands the
// agent advertised that Tandem can run interactively; it may be empty.
type AuthRequiredError struct {
	Err     error
	Methods []TerminalAuthMethod
}

func (e *AuthRequiredError) Error() string { return e.Err.Error() }
func (e *AuthRequiredError) Unwrap() error { return e.Err }

// TerminalAuthenticator is implemented by adapters whose agent advertised
// terminal sign-in methods.
type TerminalAuthenticator interface {
	TerminalAuthMethods() []TerminalAuthMethod
}
