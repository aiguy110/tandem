package store

import (
	"fmt"
	"time"
)

// Every model call Tandem makes (docs/inference.md), and hourly totals that
// outlive the calls themselves. Neither ever holds request or response content.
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
	CallerKind string // "session", "run", "key", "daemon", "host", or empty for Tandem itself
	CallerID   string

	Kind           string
	RequestedModel string
	ServedModel    string // as the provider names it; empty when it doesn't
	Provider       string
	// ServedOn is the host that made the call for this one and counts it. Such
	// a row is only a link: it has no tokens or cost and is in no total.
	ServedOn string
	Billing  string // empty is unclassified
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
	CostSource       string // "reported", or empty when the cost is unknown
}

// SaveInferenceCalls stores calls and adds them to their hour's totals.
func (s *Store) SaveInferenceCalls(calls []InferenceCall) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insert, err := tx.Prepare(`INSERT INTO inference_calls (startedAt, requestId, attempt, feature, callerHost, callerKind, callerId,
		kind, requestedModel, servedModel, provider, servedOn, billing, stream, durationMs, outcome, httpStatus, responseId,
		inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, characters, costUsd, costSource)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	total, err := tx.Prepare(`INSERT INTO inference_hours (hour, feature, callerHost, callerKind, callerId, kind, requestedModel,
		servedModel, provider, billing, costSource, calls, failures, withoutUsage, durationMs,
		inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens, reasoningTokens, characters, costUsd)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0), IFNULL(?, 0))
		ON CONFLICT DO UPDATE SET calls = calls + 1, failures = failures + excluded.failures,
			withoutUsage = withoutUsage + excluded.withoutUsage, durationMs = durationMs + excluded.durationMs,
			inputTokens = inputTokens + excluded.inputTokens, cacheReadTokens = cacheReadTokens + excluded.cacheReadTokens,
			cacheWriteTokens = cacheWriteTokens + excluded.cacheWriteTokens, outputTokens = outputTokens + excluded.outputTokens,
			reasoningTokens = reasoningTokens + excluded.reasoningTokens, characters = characters + excluded.characters,
			costUsd = costUsd + excluded.costUsd`)
	if err != nil {
		return err
	}
	defer total.Close()
	for _, c := range calls {
		if _, err := insert.Exec(c.StartedAt, c.RequestID, c.Attempt, c.Feature, c.CallerHost, c.CallerKind, c.CallerID,
			c.Kind, c.RequestedModel, c.ServedModel, c.Provider, c.ServedOn, c.Billing, c.Stream, c.DurationMs, c.Outcome, c.HTTPStatus, c.ResponseID,
			c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens, c.ReasoningTokens, c.Characters, c.CostUSD, c.CostSource); err != nil {
			return fmt.Errorf("save inference call: %w", err)
		}
		if c.ServedOn != "" {
			continue
		}
		failed := c.Outcome != InferenceOK
		withoutUsage := c.InputTokens == nil && c.OutputTokens == nil && c.Characters == nil
		if _, err := total.Exec(c.StartedAt-c.StartedAt%time.Hour.Milliseconds(), c.Feature, c.CallerHost, c.CallerKind, c.CallerID,
			c.Kind, c.RequestedModel, c.ServedModel, c.Provider, c.Billing, c.CostSource, failed, withoutUsage, c.DurationMs,
			c.InputTokens, c.CacheReadTokens, c.CacheWriteTokens, c.OutputTokens, c.ReasoningTokens, c.Characters, c.CostUSD); err != nil {
			return fmt.Errorf("total inference call: %w", err)
		}
	}
	return tx.Commit()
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
	hours, err = res.RowsAffected()
	return calls, hours, err
}
