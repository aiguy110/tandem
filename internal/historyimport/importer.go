// Package historyimport runs configured transcript importers behind a small,
// versioned NDJSON protocol. Importers are trusted extension code that normalize
// vendor data; Tandem alone owns validation, persistence, FTS, and resume policy.
package historyimport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/store"
)

const (
	ProtocolVersion      = 1
	defaultTimeout       = 2 * time.Minute
	maxLineBytes         = 2 << 20
	maxOutputBytes       = 256 << 20
	maxStderrBytes       = 64 << 10
	maxEntriesPerSession = 100_000
	maxCallsPerSource    = 100_000
)

type Options struct {
	Store       *store.Store
	Bun         string
	RuntimeRoot string
	Timeout     time.Duration
	BaseEnv     []string
}

type Runner struct {
	store   *store.Store
	bun     string
	runner  string
	timeout time.Duration
	baseEnv []string
}

type Result struct {
	Sessions        int
	Entries         int
	Calls           store.AgentCallCounts
	ImporterID      string
	ImporterVersion int
	SourceKeys      []string
	Complete        bool
}

func New(options Options) (*Runner, error) {
	if options.Store == nil || options.Bun == "" || options.RuntimeRoot == "" {
		return nil, errors.New("history importer requires store, bun, and runtime root")
	}
	if options.Timeout <= 0 {
		options.Timeout = defaultTimeout
	}
	return &Runner{
		store: options.Store, bun: options.Bun, timeout: options.Timeout,
		runner:  filepath.Join(options.RuntimeRoot, "history", "runner.ts"),
		baseEnv: options.BaseEnv,
	}, nil
}

type requestCheckpoint struct {
	ImporterID      string          `json:"importerId"`
	ImporterVersion int             `json:"importerVersion"`
	SourceKey       string          `json:"sourceKey"`
	Checkpoint      json.RawMessage `json:"checkpoint"`
}

type request struct {
	ProtocolVersion int                 `json:"protocolVersion"`
	Agent           string              `json:"agent"`
	Checkpoints     []requestCheckpoint `json:"checkpoints"`
}

type helloRecord struct {
	Type            string `json:"type"`
	ProtocolVersion int    `json:"protocolVersion"`
	Importer        struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	} `json:"importer"`
}

type protocolSession struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd,omitempty"`
	Title     string `json:"title,omitempty"`
	CreatedAt *int64 `json:"createdAt,omitempty"`
	UpdatedAt *int64 `json:"updatedAt,omitempty"`
	Resumable *bool  `json:"resumable,omitempty"`
	// ParentID links a subagent transcript to the session that spawned it.
	ParentID   string          `json:"parentId,omitempty"`
	SourceMeta json.RawMessage `json:"sourceMeta,omitempty"`
}

type beginRecord struct {
	Type      string          `json:"type"`
	Mode      string          `json:"mode"`
	SourceKey string          `json:"sourceKey"`
	Session   protocolSession `json:"session"`
	// CallerID names who made the session's calls when that isn't Session.ID.
	CallerID string `json:"callerId,omitempty"`
}

type beginCallsRecord struct {
	Type      string `json:"type"`
	SourceKey string `json:"sourceKey"`
	CallerID  string `json:"callerId"`
}

type callRecord struct {
	Type string `json:"type"`
	Call struct {
		Key              string   `json:"key"`
		StartedAt        int64    `json:"startedAt"`
		Provider         string   `json:"provider"`
		Model            string   `json:"model"`
		Billing          string   `json:"billing,omitempty"`
		Outcome          string   `json:"outcome,omitempty"`
		DurationMs       int64    `json:"durationMs,omitempty"`
		ResponseID       string   `json:"responseId,omitempty"`
		InputTokens      *int64   `json:"inputTokens,omitempty"`
		CacheReadTokens  *int64   `json:"cacheReadTokens,omitempty"`
		CacheWriteTokens *int64   `json:"cacheWriteTokens,omitempty"`
		OutputTokens     *int64   `json:"outputTokens,omitempty"`
		ReasoningTokens  *int64   `json:"reasoningTokens,omitempty"`
		CostUSD          *float64 `json:"costUsd,omitempty"`
		CostSource       string   `json:"costSource,omitempty"`
	} `json:"call"`
}

// inferenceCall validates the record and returns it as a call by the agent's
// session callerID.
func (r callRecord) inferenceCall(agent, callerID string) (store.InferenceCall, error) {
	c := r.Call
	if c.Key == "" || c.StartedAt <= 0 || c.Provider == "" || c.Model == "" || c.DurationMs < 0 {
		return store.InferenceCall{}, errors.New("call needs a key, start time, provider and model")
	}
	switch c.Billing {
	case "", "local", "subscription", "extraUsage", "payPerUse":
	default:
		return store.InferenceCall{}, fmt.Errorf("call has unknown billing %q", c.Billing)
	}
	switch c.Outcome {
	case "":
		c.Outcome = store.InferenceOK
	case store.InferenceOK, "error", "canceled":
	default:
		return store.InferenceCall{}, fmt.Errorf("call has unknown outcome %q", c.Outcome)
	}
	for _, count := range []*int64{c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens, c.ReasoningTokens} {
		if count != nil && *count < 0 {
			return store.InferenceCall{}, errors.New("call has a negative token count")
		}
	}
	if (c.CostUSD != nil) != (c.CostSource == "reported" || c.CostSource == "estimated") || (c.CostUSD != nil && *c.CostUSD < 0) {
		return store.InferenceCall{}, errors.New("call needs both a cost and its source, or neither")
	}
	if c.Billing == "local" {
		c.CostUSD, c.CostSource = nil, ""
	}
	return store.InferenceCall{
		StartedAt: c.StartedAt, RequestID: c.Key, CallerKind: agent, CallerID: callerID, Kind: "chat",
		RequestedModel: c.Model, Provider: c.Provider, Billing: c.Billing, DurationMs: c.DurationMs, Outcome: c.Outcome,
		ResponseID: c.ResponseID, InputTokens: c.InputTokens, CacheReadTokens: c.CacheReadTokens,
		CacheWriteTokens: c.CacheWriteTokens, OutputTokens: c.OutputTokens, ReasoningTokens: c.ReasoningTokens,
		CostUSD: c.CostUSD, CostSource: c.CostSource,
	}, nil
}

type entryRecord struct {
	Type  string `json:"type"`
	Entry struct {
		ID        string `json:"id"`
		Ordinal   int64  `json:"ordinal"`
		Role      string `json:"role,omitempty"`
		Kind      string `json:"kind,omitempty"`
		Class     string `json:"class,omitempty"`
		Timestamp *int64 `json:"timestamp,omitempty"`
		Text      string `json:"text"`
		Truncated bool   `json:"truncated,omitempty"`
	} `json:"entry"`
}

type endRecord struct {
	Type       string          `json:"type"`
	SourceKey  string          `json:"sourceKey"`
	Checkpoint json.RawMessage `json:"checkpoint"`
}

func (r *Runner) Import(ctx context.Context, agent string, history config.History) (result Result, retErr error) {
	return r.importWithOptions(ctx, agent, history, false)
}

// Reindex runs an importer without checkpoints. Existing indexed sessions are
// retained unless the complete fresh scan succeeds and lifecycle reconciliation
// later identifies them as missing.
func (r *Runner) Reindex(ctx context.Context, agent string, history config.History) (result Result, retErr error) {
	return r.importWithOptions(ctx, agent, history, true)
}

func (r *Runner) importWithOptions(ctx context.Context, agent string, history config.History, fresh bool) (result Result, retErr error) {
	if !history.Enabled {
		return Result{}, nil
	}
	runID, err := r.store.StartHistoryImportRun(agent)
	if err != nil {
		return Result{}, err
	}
	var importerID string
	defer func() {
		if finishErr := r.store.FinishHistoryImportRun(runID, result.Sessions, result.Entries, retErr); retErr == nil && finishErr != nil {
			retErr = finishErr
		}
		if retErr != nil {
			_ = r.store.MarkHistoryImportError(agent, importerID, retErr)
		}
	}()

	checkpoints, err := r.store.HistoryImportCheckpoints(agent)
	if err != nil {
		return result, err
	}
	req := request{ProtocolVersion: ProtocolVersion, Agent: agent, Checkpoints: []requestCheckpoint{}}
	for _, checkpoint := range checkpoints {
		if fresh {
			break
		}
		req.Checkpoints = append(req.Checkpoints, requestCheckpoint{
			ImporterID: checkpoint.ImporterID, ImporterVersion: checkpoint.ImporterVersion,
			SourceKey: checkpoint.SourceKey, Checkpoint: checkpoint.Checkpoint,
		})
	}
	requestJSON, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	requestJSON = append(requestJSON, '\n')

	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// Bun executes the TypeScript runner and importer modules directly.
	args := []string{r.runner, history.Parser}
	args = append(args, history.Args...)
	cmd := exec.CommandContext(runCtx, r.bun, args...)
	cmd.Env = importerEnv(r.baseEnv, history.Env)
	cmd.Dir = filepath.Dir(filepath.Dir(r.runner))
	configureCommand(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return result, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return result, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return result, err
	}
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("start history importer: %w", err)
	}
	var stderrBuf limitedBuffer
	stderrBuf.limit = maxStderrBytes
	var stderrWG sync.WaitGroup
	stderrWG.Add(1)
	go func() {
		defer stderrWG.Done()
		_, _ = io.Copy(&stderrBuf, stderr)
	}()
	if _, err := stdin.Write(requestJSON); err == nil {
		err = stdin.Close()
	}
	if err != nil {
		_ = cmd.Cancel()
		stderrWG.Wait()
		_ = cmd.Wait()
		return result, fmt.Errorf("send history import request: %w", err)
	}

	readErr := r.consume(stdout, agent, &importerID, &result)
	if readErr != nil {
		_ = cmd.Cancel()
	}
	// Drain stderr before Wait. Wait closes the pipes it owns, so calling it
	// first can race the stderr reader and lose a diagnostic emitted at exit.
	stderrWG.Wait()
	waitErr := cmd.Wait()
	diagnostic := strings.TrimSpace(stderrBuf.String())
	if runCtx.Err() != nil {
		return result, withDiagnostic(fmt.Errorf("history importer: %w", runCtx.Err()), diagnostic)
	}
	if readErr != nil {
		return result, withDiagnostic(readErr, diagnostic)
	}
	if waitErr != nil {
		return result, withDiagnostic(fmt.Errorf("history importer exited: %w", waitErr), diagnostic)
	}
	result.ImporterID = importerID
	return result, nil
}

func (r *Runner) consume(reader io.Reader, agent string, importerID *string, result *Result) error {
	br := bufio.NewReaderSize(reader, 64<<10)
	var total int64
	lineNumber := 0
	helloSeen := false
	var active *beginRecord
	var entries []store.HistoryEntry
	// activeCalls is a source with calls but no session to index.
	var activeCalls *beginCallsRecord
	var calls []store.InferenceCall
	// entryIDs and duplicates track repeated entry IDs within the active
	// session; the store requires them to be unique, so repeats are dropped.
	var entryIDs map[string]struct{}
	duplicates := 0
	importerVersion := 0
	completeSeen := false
	for {
		line, err := readLimitedLine(br, maxLineBytes)
		if len(line) > 0 {
			lineNumber++
			total += int64(len(line))
			if total > maxOutputBytes {
				return errors.New("history importer output exceeds limit")
			}
			if len(bytes.TrimSpace(line)) == 0 {
				return fmt.Errorf("history importer line %d is blank", lineNumber)
			}
			var envelope struct {
				Type string `json:"type"`
			}
			// The envelope intentionally permits other fields; strict decoding
			// is applied below to the selected concrete record.
			if err := json.Unmarshal(line, &envelope); err != nil {
				return fmt.Errorf("history importer line %d is invalid JSON", lineNumber)
			}
			if completeSeen {
				return fmt.Errorf("history importer line %d follows complete", lineNumber)
			}
			switch envelope.Type {
			case "hello":
				if helloSeen || active != nil {
					return fmt.Errorf("history importer line %d has misplaced hello", lineNumber)
				}
				var record helloRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.ProtocolVersion != ProtocolVersion || record.Importer.ID == "" || record.Importer.Version < 1 {
					return fmt.Errorf("history importer line %d has unsupported handshake", lineNumber)
				}
				helloSeen = true
				*importerID = record.Importer.ID
				importerVersion = record.Importer.Version
				result.ImporterVersion = importerVersion
			case "begin_session":
				if !helloSeen || active != nil || activeCalls != nil {
					return fmt.Errorf("history importer line %d has misplaced begin_session", lineNumber)
				}
				var record beginRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.Mode != "replace" || record.SourceKey == "" || record.Session.ID == "" || record.Session.ParentID == record.Session.ID {
					return fmt.Errorf("history importer line %d has invalid begin_session", lineNumber)
				}
				active, entries, calls = &record, nil, nil
				entryIDs, duplicates = map[string]struct{}{}, 0
			case "entry":
				if active == nil {
					return fmt.Errorf("history importer line %d has entry outside a session", lineNumber)
				}
				var record entryRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.Entry.ID == "" || strings.TrimSpace(record.Entry.Text) == "" {
					return fmt.Errorf("history importer line %d has invalid entry", lineNumber)
				}
				if !store.ValidHistoryEntryClass(record.Entry.Class) {
					return fmt.Errorf("history importer line %d has unknown entry class %q", lineNumber, record.Entry.Class)
				}
				if _, seen := entryIDs[record.Entry.ID]; seen {
					duplicates++
					continue
				}
				entryIDs[record.Entry.ID] = struct{}{}
				if len(entries) >= maxEntriesPerSession {
					return errors.New("history importer session exceeds entry limit")
				}
				entries = append(entries, store.HistoryEntry{
					ExternalID: record.Entry.ID, Ordinal: record.Entry.Ordinal,
					Role: record.Entry.Role, Kind: record.Entry.Kind, Class: record.Entry.Class, Timestamp: record.Entry.Timestamp,
					Text: record.Entry.Text, Truncated: record.Entry.Truncated,
				})
			case "begin_calls":
				if !helloSeen || active != nil || activeCalls != nil {
					return fmt.Errorf("history importer line %d has misplaced begin_calls", lineNumber)
				}
				var record beginCallsRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.SourceKey == "" || record.CallerID == "" {
					return fmt.Errorf("history importer line %d has invalid begin_calls", lineNumber)
				}
				activeCalls, calls = &record, nil
			case "call":
				var callerID string
				switch {
				case activeCalls != nil:
					callerID = activeCalls.CallerID
				case active != nil && active.CallerID != "":
					callerID = active.CallerID
				case active != nil:
					callerID = active.Session.ID
				default:
					return fmt.Errorf("history importer line %d has call outside a source", lineNumber)
				}
				var record callRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				call, err := record.inferenceCall(agent, callerID)
				if err != nil {
					return lineError(lineNumber, err)
				}
				if len(calls) >= maxCallsPerSource {
					return errors.New("history importer source exceeds call limit")
				}
				calls = append(calls, call)
			case "end_calls":
				if activeCalls == nil {
					return fmt.Errorf("history importer line %d has misplaced end_calls", lineNumber)
				}
				var record endRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.SourceKey != activeCalls.SourceKey || len(record.Checkpoint) == 0 {
					return fmt.Errorf("history importer line %d has invalid end_calls", lineNumber)
				}
				if err := r.saveCalls(calls, result); err != nil {
					return fmt.Errorf("store calls of %q: %w", activeCalls.CallerID, err)
				}
				if err := r.store.SaveHistoryCheckpoint(agent, *importerID, importerVersion, record.SourceKey, record.Checkpoint); err != nil {
					return fmt.Errorf("store checkpoint of %q: %w", activeCalls.CallerID, err)
				}
				activeCalls, calls = nil, nil
			case "end_session":
				if active == nil {
					return fmt.Errorf("history importer line %d has end_session outside a session", lineNumber)
				}
				var record endRecord
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				if record.SourceKey != active.SourceKey || len(record.Checkpoint) == 0 || !json.Valid(record.Checkpoint) {
					return fmt.Errorf("history importer line %d has invalid end_session", lineNumber)
				}
				resumable := true
				if active.Session.Resumable != nil {
					resumable = *active.Session.Resumable
				}
				meta := active.Session.SourceMeta
				if len(meta) == 0 {
					meta = json.RawMessage(`{}`)
				}
				session := store.HistorySession{
					Source: "history", Agent: agent, ExternalID: active.Session.ID,
					ParentExternalID: active.Session.ParentID,
					CWD:              active.Session.CWD, Title: active.Session.Title,
					CreatedAt: active.Session.CreatedAt, UpdatedAt: active.Session.UpdatedAt,
					Resumable: resumable, SourceKey: active.SourceKey, SourceMeta: meta,
				}
				if duplicates > 0 {
					slog.Warn("history importer repeated entry IDs; kept the first of each",
						"agent", agent, "importer", *importerID, "session", active.Session.ID, "duplicates", duplicates)
				}
				// Saving calls twice counts them once, so an import that stops
				// between the two is simply repeated.
				if err := r.saveCalls(calls, result); err != nil {
					return fmt.Errorf("store calls of session %q: %w", active.Session.ID, err)
				}
				if err := r.store.ImportHistorySession(session, entries, *importerID, importerVersion, record.Checkpoint); err != nil {
					return fmt.Errorf("store imported session %q: %w", active.Session.ID, err)
				}
				result.Sessions++
				result.Entries += len(entries)
				active, entries, calls = nil, nil, nil
			case "complete":
				if !helloSeen || active != nil || activeCalls != nil || completeSeen {
					return fmt.Errorf("history importer line %d has misplaced complete", lineNumber)
				}
				var record struct {
					Type       string   `json:"type"`
					SourceKeys []string `json:"sourceKeys"`
				}
				if err := decodeStrict(line, &record); err != nil {
					return lineError(lineNumber, err)
				}
				seen := map[string]bool{}
				for _, key := range record.SourceKeys {
					if key == "" || seen[key] {
						return fmt.Errorf("history importer line %d has invalid source inventory", lineNumber)
					}
					seen[key] = true
				}
				result.SourceKeys = append([]string(nil), record.SourceKeys...)
				result.Complete, completeSeen = true, true
			default:
				return fmt.Errorf("history importer line %d has unknown record type %q", lineNumber, envelope.Type)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return err
			}
			break
		}
	}
	if !helloSeen {
		return errors.New("history importer did not send a handshake")
	}
	if active != nil || activeCalls != nil {
		return errors.New("history importer ended during a session")
	}
	return nil
}

func (r *Runner) saveCalls(calls []store.InferenceCall, result *Result) error {
	counts, err := r.store.SaveAgentCalls(calls)
	if err != nil {
		return err
	}
	result.Calls.Recorded += counts.Recorded
	result.Calls.Known += counts.Known
	result.Calls.Routed += counts.Routed
	result.Calls.Expired += counts.Expired
	return nil
}

func decodeStrict(line []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func lineError(line int, err error) error {
	return fmt.Errorf("history importer line %d: %w", line, err)
}

func readLimitedLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		part, prefix, err := reader.ReadLine()
		if len(out)+len(part)+1 > limit {
			return nil, errors.New("history importer output line exceeds limit")
		}
		out = append(out, part...)
		if !prefix {
			if err == nil {
				out = append(out, '\n')
			}
			return out, err
		}
	}
}

// accountVariables change which account an agent's calls are billed to. An
// importer learns that Tandem's environment, which agents inherit, has them, but
// not their values.
var accountVariables = map[string]bool{
	"ANTHROPIC_API_KEY": true, "ANTHROPIC_AUTH_TOKEN": true, "ANTHROPIC_BASE_URL": true,
	"CLAUDE_CODE_USE_BEDROCK": true, "CLAUDE_CODE_USE_VERTEX": true, "CLAUDE_CODE_USE_FOUNDRY": true,
}

func importerEnv(base []string, overlay map[string]string) []string {
	if base == nil {
		base = os.Environ()
	}
	allowed := map[string]bool{
		"HOME": true, "USERPROFILE": true, "PATH": true, "PATHEXT": true,
		"SystemRoot": true, "WINDIR": true, "TMPDIR": true, "TMP": true, "TEMP": true,
		"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_STATE_HOME": true,
	}
	values := map[string]string{}
	var present []string
	for _, item := range base {
		key, value, ok := strings.Cut(item, "=")
		if ok && allowed[key] {
			values[key] = value
		}
		if ok && value != "" && accountVariables[key] {
			present = append(present, key)
		}
	}
	if len(present) > 0 {
		sort.Strings(present)
		values["TANDEM_ENV_NAMES"] = strings.Join(present, ",")
	}
	for key, value := range overlay {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+values[key])
	}
	return out
}

func withDiagnostic(err error, stderr string) error {
	if stderr == "" {
		return err
	}
	return fmt.Errorf("%w (stderr: %s)", err, stderr)
}

type limitedBuffer struct {
	bytes.Buffer
	limit int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	remaining := b.limit - int64(b.Len())
	if remaining > 0 {
		if int64(len(p)) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	return original, nil
}

// ImportAll runs enabled agent importers independently. An error is reported
// per agent and never prevents later agents from being attempted.
func (r *Runner) ImportAll(ctx context.Context, agents map[string]config.Agent) map[string]error {
	ids := make([]string, 0, len(agents))
	for id := range agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	failures := map[string]error{}
	for _, id := range ids {
		history := agents[id].History
		if history == nil || !history.Enabled {
			continue
		}
		if _, err := r.Import(ctx, id, *history); err != nil {
			failures[id] = err
		}
	}
	return failures
}
