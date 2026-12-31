import { useEffect, useMemo, useState } from 'react';
import { useStore } from '../store';
import type { EmbeddingStatus, HostMetric } from '../wire';

// Sparklines are ~100 units wide; more history points only cost bandwidth.
const HISTORY_POINTS = 720;

const pct = (used: number, total: number) => total > 0 ? Math.max(0, Math.min(100, used / total * 100)) : 0;
const bytes = (value: number) => `${(value / 1024 / 1024 / 1024).toFixed(value >= 100 * 1024 ** 3 ? 0 : 1)} GiB`;

function Sparkline({ times, values, color }: { times: number[]; values: (number | null)[]; color: string }) {
  const start = times[0] ?? 0;
  const span = (times.at(-1) ?? 0) - start;
  const path = values.map((value, i) => value === null ? '' :
    `${i > 0 && values[i - 1] !== null ? 'L' : 'M'}${span > 0 ? (times[i] - start) / span * 100 : 0},${40 - value * .4}`).join(' ');
  return <svg className="metric-chart" viewBox="0 0 100 40" preserveAspectRatio="none" aria-hidden="true"><path d={path} fill="none" stroke={color} strokeWidth="1.4" vectorEffect="non-scaling-stroke" /></svg>;
}

function diskRows(latest: HostMetric, metrics: HostMetric[]) {
  if (latest.disks?.length) {
    return latest.disks.map(({ id, used, total }) => ({
      name: id === 'root' ? 'DISK /' : id === 'home' ? 'DISK HOME' : `DISK ${id}`,
      value: pct(used, total), detail: `${bytes(used)} / ${bytes(total)}`, color: '#fbbf24',
      series: metrics.map((m) => {
        const disk = m.disks?.find((d) => d.id === id);
        return disk ? pct(disk.used, disk.total) : null;
      }),
    }));
  }
  if (!latest.diskTotal) return [];
  return [{
    name: 'DISK', value: pct(latest.diskUsed, latest.diskTotal),
    detail: `${bytes(latest.diskUsed)} / ${bytes(latest.diskTotal)}`, color: '#fbbf24',
    series: metrics.map((m) => m.diskTotal ? pct(m.diskUsed, m.diskTotal) : null),
  }];
}

function duration(seconds: number): string {
  if (seconds < 60) return `${Math.max(1, Math.round(seconds))}s`;
  const minutes = Math.round(seconds / 60);
  return minutes < 60 ? `${minutes}m` : `${Math.floor(minutes / 60)}h ${minutes % 60}m`;
}

const EMBEDDING_STATE: Record<EmbeddingStatus['state'], string> = { disabled: 'off', idle: 'caught up', indexing: 'indexing', waiting: 'waiting to retry' };

// The semantic-search backfill, which may run on this host's CPU for a while.
function EmbeddingProgress({ status }: { status: EmbeddingStatus }) {
  const total = status.total ?? 0;
  const embedded = status.embedded ?? 0;
  const done = pct(embedded, total);
  const facts = [
    `${embedded.toLocaleString()} / ${total.toLocaleString()} entries`,
    status.state === 'indexing' && status.entriesPerSecond ? `${status.entriesPerSecond.toFixed(1)} entries/s` : '',
    status.state === 'indexing' && status.etaSeconds ? `about ${duration(status.etaSeconds)} left` : '',
    status.provider ? `on ${status.provider}` : '',
  ].filter(Boolean);
  return <section className="embedding-progress" aria-label="Semantic search index">
    <div className="metric-heading"><strong>Semantic search index</strong><span>{EMBEDDING_STATE[status.state]}{total > 0 ? ` · ${done.toFixed(done < 100 ? 1 : 0)}%` : ''}</span></div>
    <div className="embedding-bar" role="progressbar" aria-valuemin={0} aria-valuemax={total} aria-valuenow={embedded}><div style={{ width: `${done}%` }} /></div>
    <div className="metric-detail">{facts.join(' · ')}</div>
    {status.error && <div className="embedding-error">{status.error}{status.retryAt ? ` · retrying at ${new Date(status.retryAt).toLocaleTimeString()}` : ''}</div>}
  </section>;
}

const TICK_COUNT = 5;
function TimeAxis({ start, end }: { start: number; end: number }) {
  const fmt = (ts: number) => new Date(ts).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  return <div className="metric-axis" aria-hidden="true">{Array.from({ length: TICK_COUNT }, (_, i) => <span key={i}>{fmt(start + (end - start) * i / (TICK_COUNT - 1))}</span>)}</div>;
}

export function HostMetricsModal() {
  const hostId = useStore((s) => s.hostMetricsHostId) ?? 'local';
  const host = useStore((s) => s.hosts.find((item) => item.id === hostId));
  const fetchMetrics = useStore((s) => s.fetchHostMetrics);
  const fetchEmbeddingStatus = useStore((s) => s.fetchEmbeddingStatus);
  const setModal = useStore((s) => s.setModal);
  const [metrics, setMetrics] = useState<HostMetric[]>([]);
  const [error, setError] = useState('');
  const [embedding, setEmbedding] = useState<EmbeddingStatus | null>(null);
  useEffect(() => {
    // A host without the command (older version) answers with an error ack;
    // the section then stays hidden.
    let active = true;
    const load = () => void fetchEmbeddingStatus(hostId).then((status) => { if (active) setEmbedding(status); }, () => { if (active) setEmbedding(null); });
    load(); const timer = window.setInterval(load, 5000);
    return () => { active = false; window.clearInterval(timer); };
  }, [fetchEmbeddingStatus, hostId]);
  useEffect(() => {
    // Load a downsampled 24h history once, then poll only for newer samples:
    // re-fetching the full history every tick is megabytes per poll, which
    // saturates slow links (e.g. a tailnet) and stalls the whole socket.
    let active = true;
    let newest: number | null = null;
    let busy = false;
    const fail = (e: unknown) => { if (active) setError(e instanceof Error ? e.message : String(e)); };
    const load = () => {
      if (busy) return;
      busy = true;
      const initial = newest === null;
      void fetchMetrics(hostId, initial ? undefined : newest! + 1, initial ? HISTORY_POINTS : undefined).then((next) => {
        if (!active) return;
        setError('');
        if (next.length) newest = next[next.length - 1].ts;
        else if (initial) newest = Date.now();
        const cutoff = Date.now() - 24 * 60 * 60 * 1000;
        setMetrics((cur) => initial ? next : [...cur, ...next].filter((m) => m.ts >= cutoff));
      }).catch(fail).finally(() => { busy = false; });
    };
    load(); const timer = window.setInterval(load, 5000);
    return () => { active = false; window.clearInterval(timer); };
  }, [fetchMetrics, hostId]);
  const latest = metrics.at(-1);
  const times = useMemo(() => metrics.map((m) => m.ts), [metrics]);
  const rows = useMemo(() => latest ? [
    { name: 'CPU', value: latest.cpuPercent, detail: `${latest.cpuPercent.toFixed(1)}%`, series: metrics.map((m) => m.cpuPercent), color: '#60a5fa' },
    { name: 'RAM', value: pct(latest.memoryUsed, latest.memoryTotal), detail: `${bytes(latest.memoryUsed)} / ${bytes(latest.memoryTotal)}`, series: metrics.map((m) => pct(m.memoryUsed, m.memoryTotal)), color: '#34d399' },
    ...diskRows(latest, metrics),
    ...(latest.vramTotal ? [{ name: 'vRAM', value: pct(latest.vramUsed ?? 0, latest.vramTotal), detail: `${bytes(latest.vramUsed ?? 0)} / ${bytes(latest.vramTotal)}`, series: metrics.map((m) => pct(m.vramUsed ?? 0, m.vramTotal ?? 0)), color: '#c084fc' }] : []),
  ] : [], [latest, metrics]);
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal host-metrics-modal" role="dialog" aria-modal="true" aria-labelledby="host-metrics-title" onKeyDown={(event) => event.key === 'Escape' && setModal('none')}>
      <div className="fleet-header"><div><div className="primary" id="host-metrics-title">{host?.name ?? hostId} utilization</div><div className="sub">Live and historical host resources · last 24 hours</div></div><button type="button" className="fleet-close" onClick={() => setModal('none')} aria-label="Close host utilization">×</button></div>
      {error && <div className="modal-err">{error}</div>}
      <div className="host-metrics-grid">{rows.map((row) => <section key={row.name}><div className="metric-heading"><strong>{row.name}</strong><span>{row.value.toFixed(1)}%</span></div><div className="metric-detail">{row.detail}</div><Sparkline times={times} values={row.series} color={row.color} /><TimeAxis start={times[0]} end={times[times.length - 1]} /></section>)}</div>
      {!error && !latest && <div className="host-metrics-empty">Waiting for the first sample…</div>}
      {embedding && embedding.state !== 'disabled' && <EmbeddingProgress status={embedding} />}
      <div className="foot host-metrics-foot"><span>{metrics.length} samples{latest ? ` · updated ${new Date(latest.ts).toLocaleTimeString()}` : ''}</span><button type="button" onClick={() => setModal('none')}>Close</button></div>
    </div>
  </div>;
}
