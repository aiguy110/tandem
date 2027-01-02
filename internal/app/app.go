// Package app implements the top-level Tandem command dispatch.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiguy110/tandem/internal/artifactsmcp"
	"github.com/aiguy110/tandem/internal/automationmcp"
	"github.com/aiguy110/tandem/internal/browsermcp"
	"github.com/aiguy110/tandem/internal/buildinfo"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/controlmcp"
	"github.com/aiguy110/tandem/internal/daemon"
	"github.com/aiguy110/tandem/internal/messagesmcp"
	"github.com/aiguy110/tandem/internal/paddlermcp"
	"github.com/aiguy110/tandem/internal/sandbox"
	"github.com/aiguy110/tandem/internal/setup"
	"github.com/aiguy110/tandem/internal/shellenv"
	"github.com/aiguy110/tandem/internal/updater"
	"github.com/mattn/go-isatty"
)

const usage = "usage: tandem [--parent URL|setup [--agent|--complete]|mcp add [--project] [--transport stdio|http] [--header 'Name: Value']... NAME COMMAND-or-URL [ARGS...]|acp status|acp fork AGENT [flags]|acp upstream AGENT|sandbox list|sandbox shell NAME [COMMAND...]|channel list|channel add NAME [--user HANDLE] [--to AGENT]...|channel revoke NAME|inference key list|inference key create NAME|inference key revoke NAME|minion COMMAND|telegram COMMAND|update|release-notes [VERSION|--since VERSION]|version|debug config]"

var stdinIsTerminal = func() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())
}

// Run executes the requested Tandem subcommand and returns its process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	// mcp-scripts is an internal stdio MCP subprocess declared for ACP agents.
	if len(args) == 1 && args[0] == "mcp-scripts" {
		err := automationmcp.Run(context.Background(), os.Stdin, stdout, automationmcp.Config{
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"), WorkspaceCWD: os.Getenv("TANDEM_WORKSPACE_CWD"),
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-scripts: %v\n", err)
			return 1
		}
		return 0
	}
	// mcp-messages is the internal stdio MCP subprocess behind agent messaging.
	if len(args) == 1 && args[0] == "mcp-messages" {
		err := messagesmcp.Run(context.Background(), os.Stdin, stdout, messagesmcp.Config{
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"), WorkspaceCWD: os.Getenv("TANDEM_WORKSPACE_CWD"),
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-messages: %v\n", err)
			return 1
		}
		return 0
	}
	// mcp-paddlers is the internal stdio bridge for paddler proposals and memory.
	if len(args) == 1 && args[0] == "mcp-paddlers" {
		err := paddlermcp.Run(context.Background(), os.Stdin, stdout, paddlermcp.Config{
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"),
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-paddlers: %v\n", err)
			return 1
		}
		return 0
	}
	// mcp-artifacts is the internal stdio MCP subprocess behind artifact_publish.
	if len(args) == 1 && args[0] == "mcp-artifacts" {
		err := artifactsmcp.Run(context.Background(), os.Stdin, stdout, artifactsmcp.Config{
			Sandboxed:  os.Getenv("TANDEM_SANDBOX") != "",
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"), WorkspaceCWD: os.Getenv("TANDEM_WORKSPACE_CWD"),
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-artifacts: %v\n", err)
			return 1
		}
		return 0
	}
	// mcp-browser is the internal agent-facing browser MCP (see browsermcp).
	if len(args) == 1 && args[0] == "mcp-browser" {
		err := browsermcp.Run(context.Background(), os.Stdin, stdout, browsermcp.Config{
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"),
			JSRuntime: firstEnv("TANDEM_JS_RUNTIME", "TANDEM_NODE_RUNTIME"), PlaywrightCLI: os.Getenv("TANDEM_PLAYWRIGHT_MCP_CLI"),
			CDPBase: os.Getenv("TANDEM_BROWSER_CDP_BASE"), OutputDir: os.Getenv("TANDEM_BROWSER_OUTPUT_DIR"), Stderr: stderr,
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-browser: %v\n", err)
			return 1
		}
		return 0
	}
	// mcp-control is deliberately omitted from usage: ACP agents spawn this
	// internal stdio MCP subprocess from Tandem's session/new declaration.
	if len(args) == 1 && args[0] == "mcp-control" {
		err := controlmcp.Run(context.Background(), os.Stdin, stdout, controlmcp.Config{
			ControlURL: os.Getenv("TANDEM_CONTROL_URL"), Token: os.Getenv("TANDEM_TOKEN"), SessionID: os.Getenv("TANDEM_AGENT_ID"), BrowserEnabled: os.Getenv("TANDEM_BROWSER_ENABLED") == "true", ScriptRun: os.Getenv("TANDEM_SCRIPT_RUN") == "true",
		})
		if err != nil {
			fmt.Fprintf(stderr, "run mcp-control: %v\n", err)
			return 1
		}
		return 0
	}
	// Internal: run inside sandbox containers (docs/sandboxes.md).
	if len(args) >= 2 && args[0] == "sandbox-exec" && args[1] == "--" {
		return sandbox.Exec(args[2:], stderr)
	}
	if len(args) == 2 && args[0] == "sandbox-connect" {
		if err := sandbox.Connect(args[1], os.Stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "sandbox: %v\n", err)
			return 1
		}
		return 0
	}
	// Internal: the daemon's login shell runs this to report its environment.
	if len(args) == 1 && args[0] == shellenv.DumpArg {
		if err := shellenv.Dump(os.Stdout); err != nil {
			fmt.Fprintf(stderr, "dump shell environment: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) == 2 && args[0] == "debug" && args[1] == "config" {
		resolved, err := config.Load()
		if err != nil {
			fmt.Fprintf(stderr, "load config: %v\n", err)
			return 1
		}
		data, err := config.DebugJSON(resolved)
		if err != nil {
			fmt.Fprintf(stderr, "encode config: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
		return addMCP(args[2:], stdout, stderr)
	}
	// ACP server fork tracking. Reached before the single-argument dispatch below
	// because every acp form takes a subcommand.
	if len(args) >= 1 && args[0] == "acp" {
		return runACP(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "sandbox" {
		return runSandbox(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "channel" {
		return runChannel(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "person" {
		return runPerson(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "telegram" {
		return runTelegram(args[1:], os.Stdin, stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "inference" {
		return runInference(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "minion" {
		return runMinion(args[1:], stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "release-notes" {
		return runReleaseNotes(args[1:], stdout, stderr)
	}
	if len(args) == 0 {
		return runDaemon(stdout, stderr, "")
	}
	// --master is the pre-0.19 spelling of --parent.
	if len(args) == 2 && (args[0] == "--parent" || args[0] == "--master") {
		if strings.TrimSpace(args[1]) == "" {
			fmt.Fprintf(stderr, "tandem: %s requires a URL\n", args[0])
			return 2
		}
		return runDaemon(stdout, stderr, args[1])
	}
	if len(args) == 2 && args[0] == "setup" && args[1] == "--complete" {
		if err := setup.Complete(stdout); err != nil {
			fmt.Fprintf(stderr, "setup: %v\n", err)
			return 1
		}
		return 0
	}
	// --needs-review is an internal status probe used immediately after a
	// self-update. It must be run by the replacement binary because only it
	// knows its configuration compatibility version.
	if len(args) == 2 && args[0] == "setup" && args[1] == "--needs-review" {
		home, err := setupHome()
		if err != nil {
			fmt.Fprintf(stderr, "setup: resolve TANDEM_HOME: %v\n", err)
			return 1
		}
		needsReview, err := setup.ConfigNeedsReview(home)
		if err != nil {
			fmt.Fprintf(stderr, "setup: check configuration compatibility: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, needsReview)
		return 0
	}
	// --upgrade-review is the same kind of probe for everything the upgrade
	// review covers, as JSON.
	if len(args) == 2 && args[0] == "setup" && args[1] == "--upgrade-review" {
		home, err := setupHome()
		if err != nil {
			fmt.Fprintf(stderr, "setup: resolve TANDEM_HOME: %v\n", err)
			return 1
		}
		found, err := daemon.UpgradeFindings(context.Background(), home)
		if err == nil {
			err = json.NewEncoder(stdout).Encode(found)
		}
		if err != nil {
			fmt.Fprintf(stderr, "setup: check upgrade: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) == 2 && args[0] == "setup" && args[1] == "--agent" {
		if !stdinIsTerminal() {
			fmt.Fprintln(stderr, "tandem setup --agent requires an interactive terminal")
			return 2
		}
		if err := setup.RunClaudeGuide(context.Background(), stdout); err != nil {
			fmt.Fprintf(stderr, "setup: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	switch args[0] {
	case "setup":
		if !stdinIsTerminal() {
			fmt.Fprintln(stderr, "tandem setup requires an interactive terminal")
			return 2
		}
		if err := setup.Run(context.Background(), os.Stdin, stdout); err != nil {
			fmt.Fprintf(stderr, "setup: %v\n", err)
			return 1
		}
		return 0
	case "version":
		fmt.Fprintln(stdout, buildinfo.String())
		return 0
	case "update":
		updated, err := updater.UpdateWithResult(context.Background(), updater.Options{CurrentVersion: buildinfo.Version, Log: stdout})
		if err != nil {
			fmt.Fprintf(stderr, "update tandem: %v\n", err)
			return 1
		}
		if !updated {
			return 0
		}
		needsReview, err := updater.UpdatedBinaryNeedsReview("")
		if err != nil {
			fmt.Fprintf(stderr, "tandem: updated successfully, but could not check whether setup is needed: %v\n", err)
			return 0
		}
		if needsReview {
			fmt.Fprintln(stdout, "tandem: run 'tandem setup' to review configuration changes after an update.")
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n%s\n", args[0], usage)
		return 2
	}
}

const mcpAddUsage = "usage: tandem mcp add [--project] [--transport stdio|http] [--header 'Name: Value']... NAME COMMAND-or-URL [ARGS...]"

func addMCP(args []string, stdout, stderr io.Writer) int {
	project := false
	transport := "stdio"
	var headers map[string]string
	// parseFlag consumes one flag at the front of args, reporting whether it
	// was one and the exit code when it was malformed.
	parseFlag := func() (bool, int) {
		switch args[0] {
		case "--project":
			project = true
			args = args[1:]
		case "--transport":
			if len(args) < 2 || (args[1] != "stdio" && args[1] != "http") {
				fmt.Fprintln(stderr, mcpAddUsage)
				return true, 2
			}
			transport, args = args[1], args[2:]
		case "--header", "-H":
			if len(args) < 2 {
				fmt.Fprintln(stderr, mcpAddUsage)
				return true, 2
			}
			name, value, ok := strings.Cut(args[1], ":")
			name = strings.TrimSpace(name)
			if !ok || name == "" {
				fmt.Fprintf(stderr, "mcp: header %q must have the form 'Name: Value'\n", args[1])
				return true, 2
			}
			if headers == nil {
				headers = map[string]string{}
			}
			headers[name] = strings.TrimSpace(value)
			args = args[2:]
		default:
			return false, 0
		}
		return true, 0
	}
	for len(args) > 0 {
		isFlag, code := parseFlag()
		if code != 0 {
			return code
		}
		if !isFlag {
			break
		}
	}
	if len(args) < 2 {
		fmt.Fprintln(stderr, mcpAddUsage)
		return 2
	}
	server := config.MCPServer{Command: args[1], Args: args[2:]}
	if transport == "http" {
		// An HTTP server takes no trailing arguments, so flags may also
		// follow NAME URL, as in Claude Code's `mcp add`.
		name, url := args[0], args[1]
		args = args[2:]
		for len(args) > 0 {
			isFlag, code := parseFlag()
			if code != 0 {
				return code
			}
			if !isFlag {
				fmt.Fprintln(stderr, "mcp: HTTP transport accepts exactly NAME and URL")
				return 2
			}
		}
		args = []string{name}
		server = config.MCPServer{Type: "http", URL: url, Headers: headers}
	} else if headers != nil {
		fmt.Fprintln(stderr, "mcp: --header requires --transport http")
		return 2
	}
	home, err := setupHome()
	if err != nil {
		fmt.Fprintf(stderr, "mcp: resolve TANDEM_HOME: %v\n", err)
		return 1
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "mcp: working directory: %v\n", err)
		return 1
	}
	if project {
		cwd = projectRoot(cwd)
	}
	path, err := config.AddMCPServer(home, cwd, args[0], server, project)
	if err != nil {
		fmt.Fprintf(stderr, "mcp: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "added MCP server %q to %s; new Tandem agent sessions will use it immediately\n", args[0], path)
	if server.Type == "http" && !project && !hasAuthorizationHeader(server.Headers) {
		fmt.Fprintln(stdout, "if it requires sign-in, the Tandem UI will show an Authorize notification within a few seconds")
	}
	return 0
}

func hasAuthorizationHeader(headers map[string]string) bool {
	for name := range headers {
		if strings.EqualFold(name, "Authorization") {
			return true
		}
	}
	return false
}

// projectRoot finds the nearest Git worktree/repository root. A .git entry may
// be either a directory or a git-worktree pointer file.
func projectRoot(cwd string) string {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return cwd
		}
	}
}

func setupHome() (string, error) {
	if home := os.Getenv("TANDEM_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".tandem"), nil
}

func runDaemon(stdout, stderr io.Writer, parentURL string) int {
	// Before config.Load, so launcher and PATH resolution see the operator's
	// login-shell environment rather than the supervisor's bare one.
	shellenv.Apply(context.Background(), stdinIsTerminal())
	if err := daemon.RunWithOptions(stdout, daemon.RunOptions{ParentURL: parentURL}); err != nil {
		fmt.Fprintf(stderr, "run daemon: %v\n", err)
		return 1
	}
	return 0
}

// firstEnv returns the first non-empty variable among keys. Later keys are
// legacy names still set by agent processes launched before a rename.
func firstEnv(keys ...string) string {
	for _, key := range keys {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}
