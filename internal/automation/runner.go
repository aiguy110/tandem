package automation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/orchestration"
)

type Report struct {
	WakeAgent    bool            `json:"wakeAgent"`
	AgentProfile string          `json:"agentProfile,omitempty"`
	Context      json.RawMessage `json:"context,omitempty"`
	// Wakes splits a paddler wake into one per named thread, so a per-thread
	// paddler works each in its own session. Empty means a single wake on the
	// script's own thread.
	Wakes []ReportWake `json:"wakes,omitempty"`
}

// ReportWake is one named wake of a report.
type ReportWake struct {
	// Thread names the wake within the script: later reports naming it
	// continue in the same session.
	Thread string `json:"thread"`
	// Context replaces the report's context for this wake.
	Context json.RawMessage `json:"context,omitempty"`
}

// maxReportWakes bounds how many sessions one run can start.
const maxReportWakes = 8

var wakeThreadPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,63}$`)

// checkWakes validates the named wakes of a report that wakes profile.
func (r Report) checkWakes(profile string) error {
	if len(r.Wakes) == 0 {
		return nil
	}
	if !strings.HasPrefix(profile, paddlerWakePrefix) {
		return errors.New("wakes needs a paddler wake target (paddler:<slug>)")
	}
	if len(r.Wakes) > maxReportWakes {
		return fmt.Errorf("at most %d wakes per report, got %d", maxReportWakes, len(r.Wakes))
	}
	seen := make(map[string]bool, len(r.Wakes))
	for _, w := range r.Wakes {
		if !wakeThreadPattern.MatchString(w.Thread) {
			return fmt.Errorf("wake thread %q must be 1-64 letters, digits, and ._/- starting with a letter or digit", w.Thread)
		}
		if seen[w.Thread] {
			return fmt.Errorf("wake thread %q is listed twice", w.Thread)
		}
		seen[w.Thread] = true
	}
	return nil
}

// EffectiveAgentProfile applies report-call override semantics to the
// manifest's default wake profile. It returns an empty string for a quiet
// report or when no profile was configured.
func (r Report) EffectiveAgentProfile(manifest Manifest) string {
	if !r.WakeAgent {
		return ""
	}
	if r.AgentProfile != "" {
		return r.AgentProfile
	}
	if manifest.Wake != nil {
		return manifest.Wake.AgentProfile
	}
	return ""
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
	Report   *Report
}

// ToolHandler connects tandem:runtime's tools.call(name, arguments) to the
// daemon. Integrators should construct a handler containing only the MCP tools
// granted for this run; the runner deliberately makes no approval decisions.
type ToolHandler func(ctx context.Context, name string, arguments json.RawMessage) (any, error)

// Runner executes trusted TypeScript on Bun with ordinary host access.
// BunCommand and BunArgs are configurable for managed runtimes and tests. A nil
// Env inherits the daemon environment.
type Runner struct {
	BunCommand  string
	BunArgs     []string
	Env         []string
	ToolHandler ToolHandler
	// RunEnv holds variables added for one run (its inference credentials).
	RunEnv []string
	// Events are the bus events this run was started for, exported by
	// tandem:runtime as events.
	Events []orchestration.ScriptEvent
	// Source, when set, is executed by Run in place of the script file's
	// content.
	Source []byte
	// Prepare, when set, runs before each script so a managed runtime can be
	// provisioned on first use.
	Prepare func(context.Context) error
}

func (r Runner) Run(ctx context.Context, repoRoot, scriptPath string, args []string) (Result, error) {
	full, _, err := ResolveScriptPath(repoRoot, scriptPath)
	if err != nil {
		return Result{}, err
	}
	return r.runFile(ctx, repoRoot, full, args)
}

// Evaluate runs ephemeral TypeScript as though it were a top-level file in the
// repository, preserving normal package resolution and host access.
func (r Runner) Evaluate(ctx context.Context, repoRoot string, source []byte, args []string) (Result, error) {
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return Result{}, fmt.Errorf("resolve repository root: %w", err)
	}
	f, err := os.CreateTemp(realRoot, ".tandem-evaluate-*.ts")
	if err != nil {
		return Result{}, fmt.Errorf("create evaluation script: %w", err)
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(source); err != nil {
		f.Close()
		return Result{}, fmt.Errorf("write evaluation script: %w", err)
	}
	if err := f.Close(); err != nil {
		return Result{}, fmt.Errorf("close evaluation script: %w", err)
	}
	return r.runFile(ctx, realRoot, name, args)
}

func (r Runner) runFile(ctx context.Context, repoRoot, script string, scriptArgs []string) (Result, error) {
	if r.Prepare != nil {
		if err := r.Prepare(ctx); err != nil {
			return Result{}, fmt.Errorf("prepare automation runtime: %w", err)
		}
	}
	tempDir, err := os.MkdirTemp("", "tandem-automation-runtime-*")
	if err != nil {
		return Result{}, fmt.Errorf("create automation runtime: %w", err)
	}
	defer os.RemoveAll(tempDir)
	markerBytes := make([]byte, 16)
	if _, err := rand.Read(markerBytes); err != nil {
		return Result{}, fmt.Errorf("create report marker: %w", err)
	}
	marker := "__TANDEM_REPORT_" + hex.EncodeToString(markerBytes) + "__"
	toolURL, toolToken, closeTools, err := startToolBridge(ctx, r.ToolHandler)
	if err != nil {
		return Result{}, err
	}
	defer closeTools()
	runtimePath := filepath.Join(tempDir, "runtime.mjs")
	preloadPath := filepath.Join(tempDir, "preload.mjs")
	runtimeSource, err := runtimeModule(marker, toolURL, toolToken, r.Events)
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(runtimePath, []byte(runtimeSource), 0o600); err != nil {
		return Result{}, fmt.Errorf("write automation runtime: %w", err)
	}
	if err := os.WriteFile(preloadPath, []byte(preloadModule(runtimePath, script, r.Source)), 0o600); err != nil {
		return Result{}, fmt.Errorf("write automation preload: %w", err)
	}
	command := r.BunCommand
	if command == "" {
		command = "bun"
	}
	argv := append([]string{}, r.BunArgs...)
	argv = append(argv, "--preload", preloadPath, script)
	argv = append(argv, scriptArgs...)
	cmd := exec.CommandContext(ctx, command, argv...)
	cmd.Dir = repoRoot
	// A process the script left behind may keep its output open.
	cmd.WaitDelay = 5 * time.Second
	if r.Env != nil {
		cmd.Env = r.Env
	}
	if len(r.RunEnv) > 0 {
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(cmd.Env[:len(cmd.Env):len(cmd.Env)], r.RunEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	started := time.Now()
	err = cmd.Run()
	result := Result{Duration: time.Since(started), ExitCode: 0, Stderr: stderr.String()}
	result.Stdout, result.Report = parseReports(stdout.String(), marker)
	if err == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return result, nil // the script itself exited with 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return result, fmt.Errorf("start automation script: %w", err)
}

func parseReports(stdout, marker string) (string, *Report) {
	lines := strings.SplitAfter(stdout, "\n")
	kept := make([]string, 0, len(lines))
	var last *Report
	for _, line := range lines {
		payload := strings.TrimSuffix(strings.TrimPrefix(line, marker), "\n")
		payload = strings.TrimSuffix(payload, "\r")
		if strings.HasPrefix(line, marker) {
			var report Report
			if json.Unmarshal([]byte(payload), &report) == nil {
				last = &report
				continue
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, ""), last
}

func runtimeModule(marker, toolURL, toolToken string, events []orchestration.ScriptEvent) (string, error) {
	if events == nil {
		events = []orchestration.ScriptEvent{}
	}
	eventsJSON, err := json.Marshal(events)
	if err != nil {
		return "", fmt.Errorf("encode script events: %w", err)
	}
	markerJSON, _ := json.Marshal(marker)
	urlJSON, _ := json.Marshal(toolURL)
	tokenJSON, _ := json.Marshal(toolToken)
	return fmt.Sprintf(`const marker = %s;
const toolURL = %s;
const toolToken = %s;
export const events = %s;
export function report(value) {
  if (value === null || typeof value !== "object" || typeof value.wakeAgent !== "boolean") {
    throw new TypeError("report() requires an object with a boolean wakeAgent field");
  }
  if (value.agentProfile !== undefined && (typeof value.agentProfile !== "string" || value.agentProfile.trim() === "")) {
    throw new TypeError("report() agentProfile must be a non-empty string");
  }
  if (value.wakes !== undefined && (!Array.isArray(value.wakes) || value.wakes.some((w) => typeof w?.thread !== "string"))) {
    throw new TypeError("report() wakes must be an array of {thread, context?}");
  }
  process.stdout.write(marker + JSON.stringify(value) + "\n");
}
async function call(name, args = {}) {
  if (!toolURL) throw new Error("Tandem tools are not available for this run");
  if (typeof name !== "string" || name.trim() === "") throw new TypeError("tool name must be a non-empty string");
  const response = await fetch(toolURL, {
    method: "POST",
    headers: {"authorization": "Bearer " + toolToken, "content-type": "application/json"},
    body: JSON.stringify({name, arguments: args}),
  });
  const body = await response.json();
  if (!response.ok) throw new Error(body.error || "Tandem tool call failed");
  return body.result;
}
function toolNamespace(parts = []) {
  return new Proxy(function () {}, {
    get(_target, property) {
      if (parts.length === 0 && property === "call") return call;
      if (property === "then") return undefined;
      return toolNamespace([...parts, String(property)]);
    },
    apply(_target, _thisArg, values) {
      return call(parts.join("."), values[0] ?? {});
    },
  });
}
export const tools = toolNamespace();
`, markerJSON, urlJSON, tokenJSON, eventsJSON), nil
}

func startToolBridge(ctx context.Context, handler ToolHandler) (url, token string, close func(), err error) {
	if handler == nil {
		return "", "", func() {}, nil
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", "", nil, fmt.Errorf("create tool bridge token: %w", err)
	}
	token = hex.EncodeToString(tokenBytes)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, fmt.Errorf("listen for automation tool calls: %w", err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized Tandem tool call"})
			return
		}
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<20))
		if err := dec.Decode(&call); err != nil || strings.TrimSpace(call.Name) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid Tandem tool call"})
			return
		}
		result, err := handler(req.Context(), call.Name, call.Arguments)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	})}
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String(), token, func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}, nil
}

// preloadModule registers a Bun plugin that resolves the `tandem:runtime`
// import to the generated runtime module. Bun parses "tandem:" as a plugin
// namespace, so the plugin matches the path within it. A non-nil source
// replaces the content of the script file, which keeps its path.
func preloadModule(runtimePath, script string, source []byte) string {
	pathJSON, _ := json.Marshal(runtimePath)
	var override string
	if source != nil {
		filterJSON, _ := json.Marshal("^" + regexp.QuoteMeta(script) + "$")
		sourceJSON, _ := json.Marshal(string(source))
		override = fmt.Sprintf(`
    build.onLoad({ filter: new RegExp(%s) }, () => ({ contents: %s, loader: "ts" }));`, filterJSON, sourceJSON)
	}
	return fmt.Sprintf(`const runtimePath = %s;
Bun.plugin({
  name: "tandem-runtime",
  setup(build) {
    build.onResolve({ filter: /^runtime$/, namespace: "tandem" }, () => ({ path: runtimePath }));%s
  },
});
`, pathJSON, override)
}
