package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// How long calls and their hourly totals are kept.
const (
	InferenceCallRetention = 30 * 24 * time.Hour
	InferenceHourRetention = 365 * 24 * time.Hour
)

// Every model call Tandem and its agent sessions make (docs/inference.md), and
// hourly totals that outlive the calls themselves. Neither ever holds request or
// response content. inference_agent_calls has the key of every agent call
// counted, for as long as the totals, so no transcript is counted twice.
const inferenceCallSchema = `
CREATE TABLE IF NOT EXISTS inference_calls (
        id               INTEGER PRIMARY KEY AUTOINCREMENT,
        startedAt        INTEGER NOT NULL,
        requestId        TEXT NOT NULL,
        attempt          INTEGER NOT NULL,
        feature          TEXT NOT NULL DEFAULT '',
        callerHost       TEXT NOT NULL DEFAULT '',
        callerKind       TEXT NOT NULL DEFAULT '',
        callerId         TEXT NOT NULL DEFAULT '',
        kind             TEXT NOT NULL,
        requestedModel   TEXT NOT NULL,
        servedModel      TEXT NOT NULL DEFAULT '',
        provider         TEXT NOT NULL,
        servedOn         TEXT NOT NULL DEFAULT '',
        billing          TEXT NOT NULL DEFAULT '',
        stream           INTEGER NOT NULL DEFAULT 0,
        durationMs       INTEGER NOT NULL,
        outcome          TEXT NOT NULL,
        httpStatus       INTEGER NOT NULL DEFAULT 0,
        responseId       TEXT NOT NULL DEFAULT '',
        inputTokens      INTEGER,
        cacheReadTokens  INTEGER,
        cacheWriteTokens INTEGER,
        outputTokens     INTEGER,
        reasoningTokens  INTEGER,
        characters       INTEGER,
        costUsd          REAL,
        costSource       TEXT NOT NULL DEFAULT ''
      );
CREATE INDEX IF NOT EXISTS inference_calls_started ON inference_calls(startedAt);
CREATE INDEX IF NOT EXISTS inference_calls_routed ON inference_calls(responseId) WHERE responseId != '' AND feature != 'agent';
CREATE TABLE IF NOT EXISTS inference_agent_calls (
        callerKind TEXT NOT NULL,
        key        TEXT NOT NULL,
        startedAt  INTEGER NOT NULL,
        PRIMARY KEY (callerKind, key)
      ) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS inference_hours (
        hour             INTEGER NOT NULL,
        feature          TEXT NOT NULL,
        callerHost       TEXT NOT NULL,
        callerKind       TEXT NOT NULL,
        callerId         TEXT NOT NULL,
        kind             TEXT NOT NULL,
        requestedModel   TEXT NOT NULL,
        servedModel      TEXT NOT NULL,
        provider         TEXT NOT NULL,
        billing          TEXT NOT NULL,
        costSource       TEXT NOT NULL,
        calls            INTEGER NOT NULL,
        failures         INTEGER NOT NULL,
        withoutUsage     INTEGER NOT NULL,
        durationMs       INTEGER NOT NULL,
        inputTokens      INTEGER NOT NULL,
        cacheReadTokens  INTEGER NOT NULL,
        cacheWriteTokens INTEGER NOT NULL,
        outputTokens     INTEGER NOT NULL,
        reasoningTokens  INTEGER NOT NULL,
        characters       INTEGER NOT NULL,
        costUsd          REAL NOT NULL,
        PRIMARY KEY (hour, feature, callerHost, callerKind, callerId, kind, requestedModel, servedModel, provider, billing, costSource)
      ) WITHOUT ROWID;`

// InferenceOK is the outcome of a call its provider answered.
const InferenceOK = "ok"

// AgentFeature is the feature of a call an agent session made. Its CallerKind is
// the agent's catalog ID and its CallerID the session's external ID, for a
// subagent `<root session>/<agent>`.
const AgentFeature = "agent"

// InferenceCall is one model call. Token counts and the cost are nil when the
// provider didn't report them, which is not the same as zero.
type InferenceCall struct {
	StartedAt int64 // unix milliseconds
	// RequestID is shared by every attempt at one request, on every host.
	// Attempt counts this host's attempts from 1.
	RequestID string
	Attempt   int
	Feature   string
	// CallerHost is the stable ID of the host that asked; empty is this host.
	CallerHost string
	CallerKind string // "session", "run", "key", "daemon", "host", an agent's ID (AgentFeature), or empty for Tandem itself
	CallerID   string

	Kind           string
	RequestedModel string
	ServedModel    string // as the provider names it; empty when it doesn't
	Provider       string
	// ServedOn is the host that made the call for this one and counts it. Such
	// a row is only a link: it has no tokens or cost and is in no total.
	ServedOn string
	Billing  string // "local", "subscription", "extraUsage", "payPerUse", or empty when unclassified
	Stream   bool

	DurationMs int64
	Outcome    string // InferenceOK, "error", "timeout" or "canceled"
	HTTPStatus int
	ResponseID string

	// InputTokens leaves out cached tokens; OutputTokens includes reasoning.
	InputTokens      *int64
	CacheReadTokens  *int64
	CacheWriteTokens *int64
	OutputTokens     *int64
	ReasoningTokens  *int64
	Characters       *int64 // of text turned into speech
	CostUSD          *float64
	CostSource       string // "reported", "estimated" from a list price, or empty when the cost is unknown
}

// inferenceWriter saves calls and their totals within one transaction.
type inferenceWriter struct {
	insert, total *sql.Stmt
}

func newInferenceWriter(tx *sql.Tx) (*inferenceWriter, error) {
	insert, err := tx.Prepare(`INSERT INTO inference_calls (startedAt, requestId, attempt, feature, callerHost, callerKind, callerId,
		kind, requestedModel, servedModel, provider, servedOn, billing, stream, durationMs, outcome, httpStatus, responseId,
		inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, characters, costUsd, costSource)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	total, err := tx.Prepare(`INSERT INTO inference_hours (hour, feature, callerHost, callerKind, callerId, kind, requestedModel,
		servedModel, provider, billing, costSource, calls, failures, withoutUsage, durationMs,
		inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, characters, costUsd)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0))
		ON CONFLICT DO UPDATE SET calls = calls + excluded.calls, failures = failures + excluded.failures,
			withoutUsage = withoutUsage + excluded.withoutUsage, durationMs = durationMs + excluded.durationMs,
			inputTokens = inputTokens + excluded.inputTokens, cacheReadTokens = cacheReadTokens + excluded.cacheReadTokens,
			cacheWriteTokens = cacheWriteTokens + excluded.cacheWriteTokens, outputTokens = outputTokens + excluded.outputTokens,
			reasoningTokens = reasoningTokens + excluded.reasoningTokens, characters = characters + excluded.characters,
			costUsd = costUsd + excluded.costUsd`)
	if err != nil {
		insert.Close()
		return nil, err
	}
	return &inferenceWriter{insert: insert, total: total}, nil
}

func (w *inferenceWriter) close() {
	w.insert.Close()
	w.total.Close()
}

func (w *inferenceWriter) call(c InferenceCall) error {
	if _, err := w.insert.Exec(c.StartedAt, c.RequestID, c.Attempt, c.Feature, c.CallerHost, c.CallerKind, c.CallerID,
		c.Kind, c.RequestedModel, c.ServedModel, c.Provider, c.ServedOn, c.Billing, c.Stream, c.DurationMs, c.Outcome, c.HTTPStatus, c.ResponseID,
		c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens, c.ReasoningTokens, c.Characters, c.CostUSD, c.CostSource); err != nil {
		return fmt.Errorf("save inference call: %w", err)
	}
	return nil
}

func (w *inferenceWriter) addToHour(c InferenceCall) error {
	return w.addUsage(c, 1, c.Outcome != InferenceOK, c.InputTokens == nil && c.OutputTokens == nil && c.Characters == nil)
}

func (w *inferenceWriter) addUsage(c InferenceCall, count int64, failed, withoutUsage bool) error {
	if _, err := w.total.Exec(inferenceHour(c.StartedAt), c.Feature, c.CallerHost, c.CallerKind, c.CallerID,
		c.Kind, c.RequestedModel, c.ServedModel, c.Provider, c.Billing, c.CostSource, count, failed, withoutUsage, c.DurationMs,
		c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens, c.ReasoningTokens, c.Characters, c.CostUSD); err != nil {
		return fmt.Errorf("total inference call: %w", err)
	}
	return nil
}

func inferenceHour(at int64) int64 { return at - at%time.Hour.Milliseconds() }

// SaveInferenceCalls stores calls and adds them to their hour's totals.
func (s *Store) SaveInferenceCalls(calls []InferenceCall) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w, err := newInferenceWriter(tx)
	if err != nil {
		return err
	}
	defer w.close()
	for _, c := range calls {
		if err := w.call(c); err != nil {
			return err
		}
		if c.ServedOn != "" {
			continue
		}
		if err := w.addToHour(c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ObservedInferenceUsage is a batch from a gateway that reports usage but does
// not provide individual call identifiers or outcomes.
type ObservedInferenceUsage struct {
	InferenceCall
	Requests int64
}

// SaveObservedInferenceUsage updates the hourly totals without inventing per-call rows.
func (s *Store) SaveObservedInferenceUsage(batch []ObservedInferenceUsage) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w, err := newInferenceWriter(tx)
	if err != nil {
		return err
	}
	defer w.close()
	for _, entry := range batch {
		if err := w.addUsage(entry.InferenceCall, entry.Requests, false, false); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AgentCallCounts says what SaveAgentCalls did with the calls it was given.
type AgentCallCounts struct {
	Recorded int
	Known    int // imported before, from this transcript or a copy
	Routed   int // already recorded by this host's /v1
	Expired  int // older than anything kept
}

// SaveAgentCalls stores the model calls an agent session made, read from its
// transcript. RequestID is the call's key: transcripts are imported again
// whenever they grow, and forks copy them, so a key counts only once, with the
// billing it first had. A call older than InferenceCallRetention goes only into
// the hourly totals. A call that went through this host's /v1 is there already;
// it is credited to the session instead of being stored twice.
func (s *Store) SaveAgentCalls(calls []InferenceCall) (AgentCallCounts, error) {
	var counts AgentCallCounts
	if len(calls) == 0 {
		return counts, nil
	}
	now := s.now()
	callsAfter := now.Add(-InferenceCallRetention).UnixMilli()
	hoursAfter := now.Add(-InferenceHourRetention).UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return counts, err
	}
	defer tx.Rollback()
	w, err := newInferenceWriter(tx)
	if err != nil {
		return counts, err
	}
	defer w.close()
	seen, err := tx.Prepare("INSERT OR IGNORE INTO inference_agent_calls (callerKind, key, startedAt) VALUES (?, ?, ?)")
	if err != nil {
		return counts, err
	}
	defer seen.Close()
	for _, c := range calls {
		if inferenceHour(c.StartedAt) < hoursAfter {
			counts.Expired++
			continue
		}
		res, err := seen.Exec(c.CallerKind, c.RequestID, c.StartedAt)
		if err != nil {
			return counts, fmt.Errorf("mark agent call: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return counts, err
		} else if n == 0 {
			counts.Known++
			continue
		}
		c.Feature, c.Attempt = AgentFeature, 1
		if c.ResponseID != "" {
			routed, err := w.creditRouted(tx, c)
			if err != nil {
				return counts, err
			}
			if routed {
				counts.Routed++
				continue
			}
		}
		if c.StartedAt >= callsAfter {
			if err := w.call(c); err != nil {
				return counts, err
			}
		}
		if err := w.addToHour(c); err != nil {
			return counts, err
		}
		counts.Recorded++
	}
	return counts, tx.Commit()
}

// creditRouted finds the record this host's /v1 made of an agent's call and, if
// the request came with a key that didn't name the session, moves it to the
// session. It reports whether there was one.
func (w *inferenceWriter) creditRouted(tx *sql.Tx, agent InferenceCall) (bool, error) {
	var id int64
	c := InferenceCall{ResponseID: agent.ResponseID}
	err := tx.QueryRow(`SELECT id, startedAt, feature, callerHost, callerKind, callerId, kind, requestedModel, servedModel, provider,
		billing, durationMs, outcome, inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, characters, costUsd, costSource
		FROM inference_calls WHERE responseId = ? AND responseId != '' AND feature != 'agent' AND servedOn = '' LIMIT 1`, agent.ResponseID).Scan(
		&id, &c.StartedAt, &c.Feature, &c.CallerHost, &c.CallerKind, &c.CallerID, &c.Kind, &c.RequestedModel, &c.ServedModel, &c.Provider,
		&c.Billing, &c.DurationMs, &c.Outcome, &c.InputTokens, &c.CacheReadTokens, &c.CacheWriteTokens, &c.OutputTokens, &c.ReasoningTokens, &c.Characters, &c.CostUSD, &c.CostSource)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find routed agent call: %w", err)
	}
	if c.CallerKind != "key" && c.CallerKind != "daemon" {
		return true, nil
	}
	if _, err := tx.Exec("UPDATE inference_calls SET callerKind = ?, callerId = ? WHERE id = ?", agent.CallerKind, agent.CallerID, id); err != nil {
		return false, fmt.Errorf("credit routed agent call: %w", err)
	}
	failed := c.Outcome != InferenceOK
	withoutUsage := c.InputTokens == nil && c.OutputTokens == nil && c.Characters == nil
	where := []any{inferenceHour(c.StartedAt), c.Feature, c.CallerHost, c.CallerKind, c.CallerID, c.Kind, c.RequestedModel, c.ServedModel, c.Provider, c.Billing, c.CostSource}
	const hour = " WHERE hour = ? AND feature = ? AND callerHost = ? AND callerKind = ? AND callerId = ? AND kind = ? AND requestedModel = ? AND servedModel = ? AND provider = ? AND billing = ? AND costSource = ?"
	if _, err := tx.Exec(`UPDATE inference_hours SET calls = calls - 1, failures = failures - ?, withoutUsage = withoutUsage - ?,
		durationMs = durationMs - ?, inputTokens = inputTokens - IFNULL(?, 0), cacheReadTokens = cacheReadTokens - IFNULL(?, 0),
		cacheWriteTokens = cacheWriteTokens - IFNULL(?, 0), outputTokens = outputTokens - IFNULL(?, 0),
		reasoningTokens = reasoningTokens - IFNULL(?, 0), characters = characters - IFNULL(?, 0), costUsd = costUsd - IFNULL(?, 0)`+hour,
		append([]any{failed, withoutUsage, c.DurationMs, c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens,
			c.ReasoningTokens, c.Characters, c.CostUSD}, where...)...); err != nil {
		return false, fmt.Errorf("move routed agent call: %w", err)
	}
	if _, err := tx.Exec("DELETE FROM inference_hours"+hour+" AND calls = 0", where...); err != nil {
		return false, fmt.Errorf("move routed agent call: %w", err)
	}
	c.CallerKind, c.CallerID = agent.CallerKind, agent.CallerID
	return true, w.addToHour(c)
}

// PruneInferenceCalls deletes calls and hourly totals from before their
// cutoffs (unix ms). It returns how many of each it deleted.
func (s *Store) PruneInferenceCalls(callsBefore, hoursBefore int64) (calls, hours int64, err error) {
	res, err := s.db.Exec("DELETE FROM inference_calls WHERE startedAt < ?", callsBefore)
	if err != nil {
		return 0, 0, err
	}
	if calls, err = res.RowsAffected(); err != nil {
		return 0, 0, err
	}
	if res, err = s.db.Exec("DELETE FROM inference_hours WHERE hour < ?", hoursBefore); err != nil {
		return calls, 0, err
	}
	if hours, err = res.RowsAffected(); err != nil {
		return calls, 0, err
	}
	_, err = s.db.Exec("DELETE FROM inference_agent_calls WHERE startedAt < ?", hoursBefore)
	return calls, hours, err
}
