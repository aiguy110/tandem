package browser

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MCPServer is an ACP-independent stdio MCP declaration. The ACP agent owns
// the lifecycle of each declared subprocess; Tandem only supplies its launch
// configuration at session/new.
type MCPServer struct {
	Name    string
	Type    string
	Command string
	Args    []string
	Env     []MCPEnvVariable
	URL     string
	Headers []MCPEnvVariable
	// AuthRequired marks an HTTP server that requires an OAuth sign-in Tandem
	// does not yet hold (internal/mcpauth). It is withheld from agents, which
	// are told why instead, and AuthKey identifies it for the UI's Authorize
	// action.
	AuthRequired bool
	AuthKey      string
}

type MCPEnvVariable struct{ Name, Value string }

// PlaywrightMCPName is deliberately Tandem-namespaced. Claude Code applies
// disabledMcpServers from a user's configuration even to MCP servers supplied
// on its command line. A generic "playwright" name is commonly disabled there,
// which would silently hide Tandem's browser tools.
const PlaywrightMCPName = "tandem-playwright"

// BrowserMCPName is the agent-facing browser server (tandem mcp-browser). It
// re-exports Playwright's tools with a browserId argument and adds the
// browser-instance tools, routing each call to the targeted instance.
const BrowserMCPName = "tandem-browser"

// ArtifactsMCPName publishes rendered artifacts (tandem mcp-artifacts).
const ArtifactsMCPName = "tandem-artifacts"

type MCPWiring struct {
	Broker           *Broker
	JSRuntime        string
	PlaywrightCLI    string
	TandemExecutable string
	ControlURL       string
	Token            string
	BrowserEnabled   bool
	// ScriptRun wires the servers for an automation run, whose ID stands in
	// for the session ID. It gets a plain single-browser Playwright MCP
	// instead of the multi-instance router, and the tools only scripts have.
	ScriptRun bool
}

// BuildMCPServers returns the external Playwright MCP and Tandem's internal
// control, scripts, messages, artifacts and paddlers declarations for one
// agent. A missing Playwright installation is tolerated.
func BuildMCPServers(w MCPWiring, sessionID, workspaceCWD string) []MCPServer {
	servers := make([]MCPServer, 0, 6)
	if w.BrowserEnabled && w.Broker != nil && w.JSRuntime != "" && regularFile(w.PlaywrightCLI) && !w.ScriptRun && w.TandemExecutable != "" {
		servers = append(servers, MCPServer{
			Name: BrowserMCPName, Command: w.TandemExecutable, Args: []string{"mcp-browser"},
			Env: []MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
				{Name: "TANDEM_TOKEN", Value: w.Token},
				{Name: "TANDEM_AGENT_ID", Value: sessionID},
				{Name: "TANDEM_JS_RUNTIME", Value: w.JSRuntime},
				{Name: "TANDEM_PLAYWRIGHT_MCP_CLI", Value: w.PlaywrightCLI},
				{Name: "TANDEM_BROWSER_CDP_BASE", Value: w.Broker.CDPBase()},
				{Name: "TANDEM_BROWSER_OUTPUT_DIR", Value: filepath.Join(os.TempDir(), sanitizeAgentSlug(sessionID))},
			},
		})
	} else if w.BrowserEnabled && w.Broker != nil && w.JSRuntime != "" && regularFile(w.PlaywrightCLI) {
		outputDir := filepath.Join(os.TempDir(), sanitizeAgentSlug(sessionID))
		_ = os.MkdirAll(outputDir, 0o755)
		servers = append(servers, MCPServer{
			Name: PlaywrightMCPName, Command: w.JSRuntime,
			Args: []string{w.PlaywrightCLI, "--cdp-endpoint", w.Broker.EndpointFor(sessionID), "--output-dir", outputDir},
			Env:  []MCPEnvVariable{},
		})
	}
	if w.TandemExecutable != "" {
		env := []MCPEnvVariable{
			{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
			{Name: "TANDEM_TOKEN", Value: w.Token},
			{Name: "TANDEM_AGENT_ID", Value: sessionID},
			{Name: "TANDEM_BROWSER_ENABLED", Value: fmt.Sprintf("%t", w.BrowserEnabled)},
		}
		if w.ScriptRun {
			env = append(env, MCPEnvVariable{Name: "TANDEM_SCRIPT_RUN", Value: "true"})
		}
		servers = append(servers, MCPServer{Name: "tandem-control", Command: w.TandemExecutable, Args: []string{"mcp-control"}, Env: env})
	}
	if w.TandemExecutable != "" {
		servers = append(servers, MCPServer{
			Name: "tandem-scripts", Command: w.TandemExecutable, Args: []string{"mcp-scripts"},
			Env: []MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
				{Name: "TANDEM_TOKEN", Value: w.Token},
				{Name: "TANDEM_AGENT_ID", Value: sessionID},
				{Name: "TANDEM_WORKSPACE_CWD", Value: workspaceCWD},
			},
		})
	}
	if w.TandemExecutable != "" {
		servers = append(servers, MCPServer{
			Name: "tandem-messages", Command: w.TandemExecutable, Args: []string{"mcp-messages"},
			Env: []MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
				{Name: "TANDEM_TOKEN", Value: w.Token},
				{Name: "TANDEM_AGENT_ID", Value: sessionID},
				{Name: "TANDEM_WORKSPACE_CWD", Value: workspaceCWD},
			},
		})
		servers = append(servers, MCPServer{
			Name: ArtifactsMCPName, Command: w.TandemExecutable, Args: []string{"mcp-artifacts"},
			Env: []MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
				{Name: "TANDEM_TOKEN", Value: w.Token},
				{Name: "TANDEM_AGENT_ID", Value: sessionID},
				{Name: "TANDEM_WORKSPACE_CWD", Value: workspaceCWD},
			},
		})
		servers = append(servers, MCPServer{
			Name: "tandem-paddlers", Command: w.TandemExecutable, Args: []string{"mcp-paddlers"},
			Env: []MCPEnvVariable{
				{Name: "TANDEM_CONTROL_URL", Value: w.ControlURL},
				{Name: "TANDEM_TOKEN", Value: w.Token},
				{Name: "TANDEM_AGENT_ID", Value: sessionID},
			},
		})
	}
	return servers
}

// sanitizeAgentSlug makes an agent ID safe to use as a single path component,
// since agent IDs may contain "/" (e.g. catalog-derived spawn-option IDs).
func sanitizeAgentSlug(sessionID string) string {
	return strings.ReplaceAll(sessionID, "/", "-")
}

func regularFile(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
