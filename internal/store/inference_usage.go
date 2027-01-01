package store

import (
	"context"
	"errors"
	"time"
)

const inferenceUsageRowLimit = 500

// InferenceUsage is this host's usage for a UTC calendar window. The series
// includes all calls, even when the breakdown is truncated to its busiest rows.
//
//ts:name InferenceUsageReport
type InferenceUsage struct {
	Series    []InferenceUsagePoint `json:"series" ts:"nonnull"`
	Rows      []InferenceUsageRow   `json:"rows" ts:"nonnull"`
	Truncated bool                  `json:"truncated"`
}

// InferenceUsageTotals are the measures shared by the trend and breakdown.
//
//ts:name InferenceUsageCounts
//ts:export
type InferenceUsageTotals struct {
	Billing      string  `json:"billing" ts:"'local' | 'subscription' | 'payPerUse' | 'extraUsage' | ''"`
	Calls        int64   `json:"calls"`
	Failures     int64   `json:"failures"`
	WithoutUsage int64   `json:"withoutUsage"`
	DurationMs   int64   `json:"durationMs"`
	Tokens       int64   `json:"tokens"`
	Characters   int64   `json:"characters"`
	ReportedUSD  float64 `json:"reportedUsd"`
	EstimatedUSD float64 `json:"estimatedUsd"`
	UnknownCost  int64   `json:"unknownCost"`
}

// InferenceUsagePoint is a billing category's totals for one UTC day.
type InferenceUsagePoint struct {
	Day string `json:"day"`
	InferenceUsageTotals
}

// InferenceUsageRow groups usage by feature, model, provider and billing.
// Session grouping additionally keeps the recorded session's kind and ID.
type InferenceUsageRow struct {
	Feature      string `json:"feature"`
	CallerKind   string `json:"callerKind"`
	CallerID     string `json:"callerId"`
	SessionLabel string `json:"sessionLabel,omitempty"`
	Model        string `json:"model"`
	Provider     string `json:"provider"`
	InferenceUsageTotals
}

func (t *InferenceUsageTotals) scanColumns() []any {
	return []any{&t.Billing, &t.Calls, &t.Failures, &t.WithoutUsage, &t.DurationMs, &t.Tokens,
		&t.Characters, &t.ReportedUSD, &t.EstimatedUSD, &t.UnknownCost}
}

// Output includes reasoning already. Money totals exclude local and
// unclassified calls; subscription only includes list-price estimates.
const inferenceUsageColumns = `billing,
	SUM(calls) AS callsTotal, SUM(failures), SUM(withoutUsage), SUM(durationMs),
	SUM(inputTokens + cacheReadTokens + cacheWriteTokens + outputTokens), SUM(characters),
	SUM(CASE WHEN billing IN ('payPerUse', 'extraUsage') AND costSource = 'reported' THEN costUsd ELSE 0 END),
	SUM(CASE WHEN billing IN ('subscription', 'payPerUse', 'extraUsage') AND costSource = 'estimated' THEN costUsd ELSE 0 END),
	SUM(CASE WHEN (billing = 'subscription' AND costSource != 'estimated')
		OR (billing IN ('payPerUse', 'extraUsage') AND costSource NOT IN ('reported', 'estimated')) THEN calls ELSE 0 END)`

const inferenceUsageWindow = ` FROM inference_hours WHERE hour >= ? AND hour < ?`

// InferenceUsage reads the hourly ledger for the requested number of UTC
// calendar days, including today. Link-only calls never enter this ledger.
func (s *Store) InferenceUsage(ctx context.Context, days int, groupBy string) (InferenceUsage, error) {
	switch days {
	case 7, 30, 90, 365:
	default:
		return InferenceUsage{}, errors.New("inference usage days must be 7, 30, 90, or 365")
	}
	var callers, groupCallers string
	switch groupBy {
	case "feature":
		callers = `'', ''`
	case "session":
		// Beyond the reserved non-session kinds, callers identify Tandem
		// sessions or a harness's sessions. /v1 calls credited from history
		// keep their API feature but take the harness's caller kind and ID.
		const sessionCaller = `callerId != '' AND (feature = 'agent' OR callerKind NOT IN ('', 'key', 'run', 'daemon', 'host'))`
		callers = `CASE WHEN ` + sessionCaller + ` THEN callerKind ELSE '' END AS usageCallerKind,
			CASE WHEN ` + sessionCaller + ` THEN callerId ELSE '' END AS usageCallerId`
		groupCallers = `, usageCallerKind, usageCallerId`
	default:
		return InferenceUsage{}, errors.New("inference usage groupBy must be feature or session")
	}

	tomorrow := s.now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	start, end := tomorrow.AddDate(0, 0, -days).UnixMilli(), tomorrow.UnixMilli()
	// Both queries see the same ledger, even while new calls are recorded.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InferenceUsage{}, err
	}
	defer tx.Rollback()

	usage := InferenceUsage{Series: []InferenceUsagePoint{}, Rows: []InferenceUsageRow{}}
	points, err := tx.QueryContext(ctx, `SELECT date(hour / 1000, 'unixepoch') AS day, `+
		inferenceUsageColumns+inferenceUsageWindow+` GROUP BY day, billing ORDER BY day, billing`, start, end)
	if err != nil {
		return InferenceUsage{}, err
	}
	defer points.Close()
	var point InferenceUsagePoint
	pointColumns := append([]any{&point.Day}, point.scanColumns()...)
	for points.Next() {
		if err := points.Scan(pointColumns...); err != nil {
			return InferenceUsage{}, err
		}
		usage.Series = append(usage.Series, point)
	}
	if err := points.Err(); err != nil {
		return InferenceUsage{}, err
	}

	orderBy := ` ORDER BY callsTotal DESC, feature, model, provider, billing` + groupCallers
	breakdown := `SELECT feature, ` + callers + `,
		COALESCE(NULLIF(servedModel, ''), requestedModel) AS model, provider, ` +
		inferenceUsageColumns + inferenceUsageWindow + `
		GROUP BY feature, model, provider, billing` + groupCallers + orderBy + ` LIMIT ?`
	label := `''`
	if groupBy == "session" {
		// Look up labels only after limiting the breakdown.
		label = `COALESCE(CASE
			WHEN usageCallerKind = 'peer' THEN (
				SELECT COALESCE(NULLIF(p.alias, ''), NULLIF(p.name, ''), h.peerHost)
				FROM host_links h LEFT JOIN iroh_peers p ON p.endpointId = h.endpointId
				WHERE h.id = usageCallerId)
			WHEN usageCallerKind = 'session' AND feature != 'agent' THEN (SELECT name FROM sessions WHERE id = usageCallerId)
			WHEN usageCallerKind != '' THEN (SELECT title FROM history_sessions
				WHERE source = 'history' AND agent = usageCallerKind AND externalId = usageCallerId)
		END, '')`
	}
	rows, err := tx.QueryContext(ctx, `SELECT breakdown.*, `+label+` FROM (`+breakdown+`) AS breakdown`+orderBy,
		start, end, inferenceUsageRowLimit+1)
	if err != nil {
		return InferenceUsage{}, err
	}
	defer rows.Close()
	var row InferenceUsageRow
	rowColumns := append(append([]any{&row.Feature, &row.CallerKind, &row.CallerID, &row.Model, &row.Provider}, row.scanColumns()...), &row.SessionLabel)
	for rows.Next() {
		if len(usage.Rows) == inferenceUsageRowLimit {
			usage.Truncated = true
			break
		}
		if err := rows.Scan(rowColumns...); err != nil {
			return InferenceUsage{}, err
		}
		usage.Rows = append(usage.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return InferenceUsage{}, err
	}
	return usage, nil
}
