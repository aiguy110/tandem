import { useEffect, useMemo, useState } from 'react';
import { hostLabel } from '../paddlers';
import { LOCAL_HOST_ID, useStore } from '../store';
import type {
  FederationHost, InferenceBilling, InferenceUsageCounts, InferenceUsageDays,
  InferenceUsageGrouping, InferenceUsageReport, InferenceUsageRow,
} from '../wire';

const BILLING = [
  { id: 'local', label: 'Local', detail: 'Calls without provider charges', tone: 'local' },
  { id: 'subscription', label: 'Subscription', detail: 'List-price equivalent, not a charge', tone: 'subscription' },
  { id: 'payPerUse', label: 'Pay-per-use', detail: 'Reported charges and estimates, including extra usage', tone: 'pay' },
  { id: 'extraUsage', label: 'Extra usage', detail: 'Usage outside a subscription’s included allowance', tone: 'extra' },
  { id: '', label: 'Unclassified', detail: 'Billing type not recorded', tone: 'unclassified' },
] as const;
const BILLING_BY_ID = Object.fromEntries(BILLING.map((billing) => [billing.id, billing])) as Record<InferenceBilling, (typeof BILLING)[number]>;
const MAIN_BILLING = ['local', 'subscription', 'payPerUse'] as const;
const COUNTS = {
  calls: 0, failures: 0, withoutUsage: 0, durationMs: 0, tokens: 0, characters: 0,
  reportedUsd: 0, estimatedUsd: 0, unknownCost: 0,
} satisfies InferenceUsageCounts;
const COUNT_KEYS = Object.keys(COUNTS) as (keyof InferenceUsageCounts)[];
const WINDOWS: InferenceUsageDays[] = [7, 30, 90, 365];
const METRICS = { calls: 'Calls', tokens: 'Tokens', characters: 'Characters' };
type Metric = keyof typeof METRICS;
const DAY_MS = 86_400_000;
const PAGE_SIZE = 15;
const number = new Intl.NumberFormat();
const money = new Intl.NumberFormat(undefined, { style: 'currency', currency: 'USD', maximumFractionDigits: 4 });
const shortDate = new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' });

type HostReply = { report: InferenceUsageReport } | { error: string };
type TrendDay = { day: string; counts: Map<InferenceBilling, InferenceUsageCounts> };
type BreakdownRow = InferenceUsageRow & { hostId: string };
type UsageTarget = { id: string; unavailable?: string };

function accumulate(buckets: Map<InferenceBilling, InferenceUsageCounts>, billing: InferenceBilling, counts: InferenceUsageCounts) {
  let bucket = buckets.get(billing);
  if (!bucket) {
    bucket = { ...COUNTS };
    buckets.set(billing, bucket);
  }
  addCounts(bucket, counts);
}

function addCounts(target: InferenceUsageCounts, counts: InferenceUsageCounts) {
  for (const key of COUNT_KEYS) target[key] += counts[key];
}

function payPerUseTotal(buckets: Map<InferenceBilling, InferenceUsageCounts>) {
  const pay = buckets.get('payPerUse') ?? COUNTS;
  const extra = buckets.get('extraUsage');
  if (!extra) return pay;
  const total = { ...pay };
  addCounts(total, extra);
  return total;
}

function summarize(replies: Map<string, HostReply>, end: string, days: InferenceUsageDays) {
  const totals = new Map<InferenceBilling, InferenceUsageCounts>();
  const byDay = new Map<string, Map<InferenceBilling, InferenceUsageCounts>>();
  const rows: BreakdownRow[] = [];
  for (const [hostId, reply] of replies) {
    if (!('report' in reply)) continue;
    for (const point of reply.report.series) {
      accumulate(totals, point.billing, point);
      let counts = byDay.get(point.day);
      if (!counts) {
        counts = new Map();
        byDay.set(point.day, counts);
      }
      accumulate(counts, point.billing, point);
    }
    for (const row of reply.report.rows) rows.push({ ...row, hostId });
  }
  const lastDay = Date.parse(end);
  const emptyDay = new Map<InferenceBilling, InferenceUsageCounts>();
  const trend: TrendDay[] = Array.from({ length: days }, (_, index) => {
    const day = new Date(lastDay - (days - 1 - index) * DAY_MS).toISOString().slice(0, 10);
    return { day, counts: byDay.get(day) ?? emptyDay };
  });
  return { totals, trend, rows };
}

function usd(value: number) {
  return value > 0 && value < 0.0001 ? '< $0.0001' : money.format(value);
}

function UnknownCost({ calls }: { calls: number }) {
  if (!calls) return null;
  return <small className="usage-warning">{number.format(calls)} {calls === 1 ? 'call' : 'calls'} with unknown cost</small>;
}

function Price({ billing, counts }: { billing: Exclude<InferenceBilling, ''>; counts: InferenceUsageCounts }) {
  if (billing === 'local') return <span>No provider charge</span>;
  if (!counts.calls) return <span>—</span>;
  const { reportedUsd, estimatedUsd, unknownCost, calls } = counts;
  const known = unknownCost < calls;
  return <>
    {billing === 'subscription'
      ? known && <strong>{usd(estimatedUsd)} <small>list-price equivalent</small></strong>
      : <>
        {reportedUsd !== 0 && <strong>{usd(reportedUsd)} <small>reported</small></strong>}
        {estimatedUsd !== 0 && <strong>{usd(estimatedUsd)} <small>estimated</small></strong>}
        {known && reportedUsd === 0 && estimatedUsd === 0 && <strong>{usd(0)} <small>known cost</small></strong>}
      </>}
    <UnknownCost calls={unknownCost} />
  </>;
}

function UsageVolume({ counts }: { counts: InferenceUsageCounts }) {
  return <>
    {counts.tokens > 0 && <span>{number.format(counts.tokens)} tokens</span>}
    {counts.characters > 0 && <span>{number.format(counts.characters)} characters</span>}
    {counts.tokens === 0 && counts.characters === 0 && counts.calls > counts.withoutUsage && <span>No tokens or characters recorded</span>}
    {counts.withoutUsage > 0 && <small className="usage-warning">{number.format(counts.withoutUsage)} {counts.withoutUsage === 1 ? 'call' : 'calls'} without usage data</small>}
  </>;
}

function Overview({ totals }: { totals: Map<InferenceBilling, InferenceUsageCounts> }) {
  const extra = totals.get('extraUsage');
  const unclassified = totals.get('');
  return <section className="usage-section" aria-label="Billing overview">
    <div className="usage-section-heading"><h3>Billing overview</h3><span>USD · categories shown separately</span></div>
    <div className="usage-overview">
      {MAIN_BILLING.map((id) => {
        const { label, detail, tone } = BILLING_BY_ID[id];
        const counts = id === 'payPerUse' ? payPerUseTotal(totals) : totals.get(id) ?? COUNTS;
        return <section key={id} className="usage-card" aria-label={label}>
          <h4><span className="usage-dot" data-tone={tone} />{label}</h4>
          <p>{detail}</p>
          <div className="usage-price">
            {id === 'payPerUse' && counts.reportedUsd !== 0 && counts.estimatedUsd !== 0
              && <strong>{usd(counts.reportedUsd + counts.estimatedUsd)} <small>known cost including estimates</small></strong>}
            <Price billing={id} counts={counts} />
          </div>
          <div className="usage-card-counts">
            <span><strong>{number.format(counts.calls)}</strong> {counts.calls === 1 ? 'call' : 'calls'}{counts.failures > 0 && <> · <span className="usage-warning">{number.format(counts.failures)} failed</span></>}</span>
            <UsageVolume counts={counts} />
            {counts.durationMs > 0 && <small>{number.format(counts.durationMs / 1000)} s total call time</small>}
          </div>
          {id === 'payPerUse' && !!extra?.calls && <section className="usage-card-extra" aria-label="Extra usage">
            <strong><span className="usage-dot" data-tone="extra" /> Of which: extra usage</strong>
            <small>{number.format(extra.calls)} {extra.calls === 1 ? 'call' : 'calls'}</small>
            <Price billing="extraUsage" counts={extra} />
          </section>}
        </section>;
      })}
    </div>
    {!!unclassified?.calls && <section className="usage-unclassified" aria-label="Unclassified">
      <strong><span className="usage-dot" data-tone="unclassified" /> Unclassified</strong>
      <span>{number.format(unclassified.calls)} {unclassified.calls === 1 ? 'call' : 'calls'} · excluded from cost totals</span>
    </section>}
  </section>;
}

function DailyTrend({ trend, totals }: { trend: TrendDay[]; totals: Map<InferenceBilling, InferenceUsageCounts> }) {
  const [metric, setMetric] = useState<Metric>('calls');
  const [index, setIndex] = useState(trend.length - 1);
  const groups = BILLING.filter(({ id }) => totals.has(id));
  const heights = trend.map(({ counts }) => groups.reduce((sum, { id }) => sum + (counts.get(id)?.[metric] ?? 0), 0));
  const max = Math.max(...heights);
  const width = 1000 / trend.length;
  const selected = trend[index];
  const total = heights[index];
  const subscription = selected.counts.get('subscription');
  const pay = payPerUseTotal(selected.counts);
  const extra = selected.counts.get('extraUsage');
  return <section className="usage-section usage-panel" aria-label="Daily trend">
    <div className="usage-section-heading">
      <div><h3>Daily trend</h3><span>Recorded usage by calendar day · UTC</span></div>
      <label className="usage-control">Metric
        <select value={metric} onChange={(event) => setMetric(event.target.value as Metric)}>
          {Object.entries(METRICS).map(([id, label]) => <option key={id} value={id}>{label}</option>)}
        </select>
      </label>
    </div>
    <div className="usage-chart">
      <div className="usage-chart-scale" aria-hidden="true"><span>{number.format(max)}</span><span>0</span></div>
      <svg role="img" aria-label={`${METRICS[metric]} per day, grouped by billing type`} viewBox="0 0 1000 100" preserveAspectRatio="none">
        <rect className="usage-chart-guide" x={index * width} y="0" width={width} height="100" />
        {[0, 50, 100].map((y) => <line key={y} x1="0" x2="1000" y1={y} y2={y} />)}
        {max > 0 && trend.map(({ day, counts }, i) => {
          let y = 100;
          return <g key={day}>{groups.map(({ id, tone }) => {
            const count = counts.get(id)?.[metric] ?? 0;
            if (!count) return null;
            const height = count / max * 100;
            y -= height;
            return <rect key={id} className="usage-bar" data-tone={tone} x={i * width + width * 0.07} y={y} width={width * 0.86} height={height} />;
          })}</g>;
        })}
      </svg>
    </div>
    <div className="usage-chart-axis" aria-hidden="true">
      <span>{shortDate.format(Date.parse(trend[0].day))}</span><span>{shortDate.format(Date.parse(trend[trend.length - 1].day))}</span>
    </div>
    <label className="usage-day-picker">Inspect day
      <input type="range" min={0} max={trend.length - 1} value={index} aria-valuetext={`${selected.day} UTC: ${number.format(total)} ${METRICS[metric].toLowerCase()}`} onChange={(event) => setIndex(event.target.valueAsNumber)} />
    </label>
    <div className="usage-chart-legend">
      <strong><time dateTime={selected.day}>{selected.day}</time> · {number.format(total)} {METRICS[metric].toLowerCase()}</strong>
      {groups.map(({ id, label, tone }) => <span key={id}><span className="usage-dot" data-tone={tone} />{label} <b>{number.format(selected.counts.get(id)?.[metric] ?? 0)}</b></span>)}
    </div>
    {(!!subscription?.calls || pay.calls > 0) && <section className="usage-day-costs" aria-label="Daily cost">
      {!!subscription?.calls && <div className="usage-cell"><strong>Subscription</strong><Price billing="subscription" counts={subscription} /></div>}
      {pay.calls > 0 && <div className="usage-cell"><strong>Pay-per-use</strong><Price billing="payPerUse" counts={pay} /></div>}
      {!!extra?.calls && <div className="usage-cell"><strong>Of which: extra usage</strong><Price billing="extraUsage" counts={extra} /></div>}
    </section>}
  </section>;
}

function Breakdown({ rows, labels, groupBy, truncated }: {
  rows: BreakdownRow[]; labels: Map<string, string>; groupBy: InferenceUsageGrouping; truncated: string[];
}) {
  const [filter, setFilter] = useState('');
  const [sort, setSort] = useState<Metric>('calls');
  const [page, setPage] = useState(0);
  const matching = useMemo(() => {
    const terms = filter.trim().toLowerCase().split(/\s+/).filter(Boolean);
    const selected = rows.filter((row) => {
      if (!terms.length) return true;
      const fields = [labels.get(row.hostId), row.hostId, row.feature, row.sessionLabel, row.callerKind, row.callerId, row.model, row.provider, BILLING_BY_ID[row.billing].label].join(' ').toLowerCase();
      return terms.every((term) => fields.includes(term));
    });
    return selected.sort((a, b) => b[sort] - a[sort]);
  }, [filter, sort, labels, rows]);
  const currentPage = Math.min(page, Math.max(0, Math.ceil(matching.length / PAGE_SIZE) - 1));
  const firstRow = currentPage * PAGE_SIZE;
  const pageRows = matching.slice(firstRow, firstRow + PAGE_SIZE);
  return <section className="usage-section usage-panel" aria-label="Usage breakdown">
    <div className="usage-section-heading"><h3>Usage breakdown</h3><span>Rows are kept separate by host</span></div>
    {truncated.length > 0 && <p className="usage-warning">Only the most-called rows are shown for {truncated.join(', ')}. The overview and trend still include all calls from those hosts.</p>}
    {rows.length > 0 && <div className="usage-toolbar">
      <label className="usage-control usage-search">Filter rows
        <input type="search" value={filter} placeholder="Host, feature, session, model…" onChange={(event) => { setFilter(event.target.value); setPage(0); }} />
      </label>
      <label className="usage-control">Sort by
        <select value={sort} onChange={(event) => { setSort(event.target.value as Metric); setPage(0); }}>
          {Object.entries(METRICS).map(([id, label]) => <option key={id} value={id}>Most {label.toLowerCase()}</option>)}
        </select>
      </label>
    </div>}
    <p className="usage-row-count" role="status">{matching.length > 0
      ? `Showing ${number.format(firstRow + 1)}–${number.format(firstRow + pageRows.length)} of ${number.format(matching.length)} rows`
      : rows.length ? 'No matching rows.' : 'No breakdown rows for this period.'}</p>
    {pageRows.length > 0 && <div className="usage-table-wrap" role="region" aria-label="Breakdown table" tabIndex={0}>
      <table className="usage-table">
        <thead><tr><th scope="col">{groupBy === 'feature' ? 'Feature' : 'Caller'}</th><th scope="col">Model / provider</th><th scope="col">Calls</th><th scope="col">Usage</th><th scope="col">Billing / cost</th></tr></thead>
        <tbody>{pageRows.map((row) => <tr key={JSON.stringify([row.hostId, row.feature, row.callerKind, row.callerId, row.model, row.provider, row.billing])}>
          <th scope="row">
            {groupBy === 'feature' ? <strong>{row.feature || 'Unknown feature'}</strong> : <>
              <strong>{row.sessionLabel || row.callerId || row.callerKind || 'No session recorded'}</strong>
              {row.sessionLabel && row.callerId && <small>{row.callerId}</small>}
              {row.callerId && row.callerKind && <small>{row.callerKind}</small>}
              {row.feature && <small>{row.feature}</small>}
            </>}
            <small>{labels.get(row.hostId) ?? row.hostId}</small>
          </th>
          <td><strong>{row.model || 'Unknown model'}</strong>{row.provider && <small>{row.provider}</small>}</td>
          <td><strong>{number.format(row.calls)}</strong>{row.failures > 0 && <small className="usage-warning">{number.format(row.failures)} failed</small>}</td>
          <td><div className="usage-cell"><UsageVolume counts={row} /></div></td>
          <td>
            <strong>{BILLING_BY_ID[row.billing].label}</strong>
            <div className="usage-cell">{row.billing
              ? <Price billing={row.billing} counts={row} />
              : <><small>Excluded from cost totals</small><UnknownCost calls={row.unknownCost} /></>}
            </div>
          </td>
        </tr>)}</tbody>
      </table>
    </div>}
    {matching.length > PAGE_SIZE && <div className="usage-pagination">
      <button type="button" disabled={currentPage === 0} onClick={() => setPage(currentPage - 1)}>Previous</button>
      <button type="button" disabled={firstRow + PAGE_SIZE >= matching.length} onClick={() => setPage(currentPage + 1)}>Next</button>
    </div>}
  </section>;
}

function UsageResults({ initialTargets, labels, days, groupBy }: {
  initialTargets: UsageTarget[]; labels: Map<string, string>; days: InferenceUsageDays; groupBy: InferenceUsageGrouping;
}) {
  const fetchUsage = useStore((state) => state.fetchInferenceUsage);
  const [targets] = useState(initialTargets);
  const [end] = useState(() => new Date().toISOString().slice(0, 10));
  const [replies, setReplies] = useState(new Map<string, HostReply>());
  useEffect(() => {
    const controller = new AbortController();
    for (const { id, unavailable } of targets) {
      if (unavailable) continue;
      const save = (reply: HostReply) => {
        if (controller.signal.aborted) return;
        setReplies((previous) => new Map(previous).set(id, reply));
      };
      fetchUsage(id, days, groupBy, controller.signal).then(
        (report) => save({ report }),
        (reason: unknown) => save({ error: reason instanceof Error ? reason.message : String(reason) }),
      );
    }
    return () => controller.abort();
  }, [days, fetchUsage, groupBy, targets]);
  const { totals, trend, rows } = useMemo(() => summarize(replies, end, days), [days, end, replies]);
  const pending = targets.filter(({ id, unavailable }) => !unavailable && !replies.has(id));
  const errors = targets.flatMap(({ id, unavailable }) => {
    if (unavailable) return [{ id, error: unavailable }];
    const reply = replies.get(id);
    return reply && 'error' in reply ? [{ id, error: reply.error }] : [];
  });
  const truncated = targets.flatMap(({ id }) => {
    const reply = replies.get(id);
    return reply && 'report' in reply && reply.report.truncated ? [labels.get(id) ?? id] : [];
  });
  const hasReports = targets.length > pending.length + errors.length;
  return <>
    {pending.length > 0 && <p className="usage-note" role="status">{hasReports && !errors.length ? 'Partial data. ' : ''}Loading usage from {pending.map(({ id }) => labels.get(id) ?? id).join(', ')}…</p>}
    {errors.length > 0 && <div className="usage-query-warning" role="alert">
      <strong>{hasReports ? 'Partial data: some hosts did not return usage.' : 'Usage unavailable from the following hosts.'}</strong>
      <ul>{errors.map(({ id, error }) => <li key={id}>{labels.get(id) ?? id}: {error}</li>)}</ul>
      <span>A host may be offline or run an older Tandem.</span>
    </div>}
    {hasReports && <>
      {totals.size === 0 && <p className="usage-note" role="status">No recorded calls for this period{pending.length || errors.length ? ' on the hosts that responded' : ''}.</p>}
      <Overview totals={totals} />
      <DailyTrend trend={trend} totals={totals} />
      <Breakdown rows={rows} labels={labels} groupBy={groupBy} truncated={truncated} />
    </>}
  </>;
}

export function InferenceUsage({ hostId, hosts }: { hostId: string; hosts: FederationHost[] }) {
  const [scope, setScope] = useState('settings');
  const [days, setDays] = useState<InferenceUsageDays>(30);
  const [groupBy, setGroupBy] = useState<InferenceUsageGrouping>('feature');
  const [revision, setRevision] = useState(0);
  const { visible, labels } = useMemo(() => {
    const visible = new Map<string, UsageTarget>([[LOCAL_HOST_ID, { id: LOCAL_HOST_ID }]]);
    for (const host of hosts) {
      if (host.local || host.id === LOCAL_HOST_ID || host.access === 'none' || host.access === 'directory') continue;
      const { id, status } = host;
      const unavailable = status && status !== 'connected' && status !== 'accepted' ? `Host is ${status}.` : undefined;
      visible.set(id, { id, unavailable });
    }
    const labels = new Map([...visible.keys(), hostId].map((id) => [id, hostLabel(hosts, id)]));
    const occurrences = new Map<string, number>();
    for (const label of labels.values()) occurrences.set(label, (occurrences.get(label) ?? 0) + 1);
    for (const [id, label] of labels) {
      if ((occurrences.get(label) ?? 0) > 1) labels.set(id, `${label} (${id})`);
    }
    return { visible, labels };
  }, [hostId, hosts]);
  const selectedScope = scope.startsWith('host:') && !visible.has(scope.slice(5)) ? 'settings' : scope;
  const id = selectedScope === 'settings' ? hostId : selectedScope.slice(5);
  const targets = selectedScope === 'all' ? [...visible.values()] : [visible.get(id) ?? { id, unavailable: 'Host is no longer visible.' }];
  return <div className="inference-body inference-usage" aria-label="Inference usage">
    <div className="usage-toolbar usage-query">
      <label className="usage-control">Usage hosts
        <select value={selectedScope} onChange={(event) => setScope(event.target.value)}>
          <option value="settings">{labels.get(hostId)} (settings host)</option>
          <option value="all">All visible hosts</option>
          {[...visible.values()].map(({ id, unavailable }) => <option key={id} value={`host:${id}`}>{labels.get(id)}{id === LOCAL_HOST_ID ? ' (local)' : unavailable ? ' (unavailable)' : ''}</option>)}
        </select>
      </label>
      <label className="usage-control">Date range
        <select value={days} onChange={(event) => setDays(Number(event.target.value) as InferenceUsageDays)}>
          {WINDOWS.map((window) => <option key={window} value={window}>Last {window} days</option>)}
        </select>
      </label>
      <label className="usage-control">Group by
        <select value={groupBy} onChange={(event) => setGroupBy(event.target.value as InferenceUsageGrouping)}>
          <option value="feature">Feature</option><option value="session">Session / caller</option>
        </select>
      </label>
      <button type="button" onClick={() => setRevision((previous) => previous + 1)}>Refresh</button>
    </div>
    <UsageResults key={JSON.stringify([targets, days, groupBy, revision])} initialTargets={targets} labels={labels} days={days} groupBy={groupBy} />
    <p className="usage-note">Includes today in UTC. Calls count individual attempts, including failures. Tokens include cache reads and writes; characters are tracked separately.</p>
  </div>;
}
