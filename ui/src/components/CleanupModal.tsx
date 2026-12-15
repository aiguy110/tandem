import { useEffect, useRef, useState } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../store';
import type { CleanupDiskUsage, CleanupItem, CleanupReport } from '../wire';

const IDLE_CHOICES: { hours: number; label: string }[] = [
  { hours: 1, label: 'idle 1 hour' },
  { hours: 24, label: 'idle 1 day' },
  { hours: 72, label: 'idle 3 days' },
  { hours: 168, label: 'idle 1 week' },
];
// Disk walks are slow on large worktrees and the daemon allows two at once.
const DISK_USAGE_CONCURRENCY = 2;

type Usage = CleanupDiskUsage | 'pending' | 'error';

// Host picker value listing every reachable host at once.
const ALL_HOSTS = '*';
// A listed item and the host it lives on; actions go to that host.
type Listed = CleanupItem & { host: string };
type Listing = { generatedAt: number; worktreesDir?: string; items: Listed[] };

const remoteOf = (host: string) => (isLocalHost(host) ? undefined : host);
// Item IDs and paths are unique per host only.
const keyOf = (host: string, id: string) => `${host}\n${id}`;

function age(ms: number | undefined, now: number): string {
  if (!ms) return 'no recorded activity';
  const seconds = Math.max(0, Math.floor((now - ms) / 1000));
  if (seconds < 3_600) return `active ${Math.max(1, Math.floor(seconds / 60))}m ago`;
  if (seconds < 86_400) return `active ${Math.floor(seconds / 3_600)}h ago`;
  return `active ${Math.floor(seconds / 86_400)}d ago`;
}

function size(bytes: number): string {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit++; }
  return `${unit === 0 ? value : value.toFixed(1)} ${units[unit]}`;
}

function title(item: CleanupItem): string {
  if (item.kind === 'session') return item.name || item.sessionId || item.id;
  return item.path?.split('/').filter(Boolean).pop() ?? item.id;
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

// refs/heads/master → master, refs/remotes/origin/main → origin/main.
function shortRef(ref: string | undefined): string {
  return ref?.replace(/^refs\/(heads|remotes)\//, '') || 'the target branch';
}

function gitSummary(item: CleanupItem): string[] {
  const git = item.git;
  if (!git) return [];
  const parts: string[] = [];
  if (git.branch) parts.push(git.branch);
  if (git.targetMissing) parts.push(`${shortRef(git.targetRef)} missing`);
  else if (git.merged) parts.push(`merged into ${shortRef(git.targetRef)}`);
  else if (git.ahead) parts.push(`${plural(git.ahead, 'commit')} ahead of ${shortRef(git.targetRef)}`);
  if (git.unpushedCount > 0) parts.push(`${git.unpushedCount} unpushed`);
  if (git.atRiskCount > 0) parts.push(`${git.atRiskCount} neither merged nor pushed`);
  if (git.uncommitted?.length) parts.push(`${plural(git.uncommitted.length, 'uncommitted file')}`);
  if (git.leftoverModules?.length) parts.push(`unpushed work in ${plural(git.leftoverModules.length, 'deinitialized submodule')}`);
  return parts;
}

// Clean: removing its worktree loses nothing. A managed worktree with no
// uncommitted files whose branch is merged into its target (or a registered
// worktree whose directory is already gone), not in use and not shared with
// another session.
export function isClean(item: CleanupItem): boolean {
  if (item.inUse || item.cohabitants?.length) return false;
  if (item.missing) return true;
  const git = item.git;
  return item.managed && !item.error && !!git && git.merged && !git.targetMissing
    && !git.lossDigest && git.atRiskCount === 0 && !git.uncommitted?.length;
}

type BulkSkip = { item: Listed; reason: string };
// archiveOnly: sessions are archived and keep their worktrees, losing nothing.
type BulkProgress = { done: number; total: number; current: string; skipped: BulkSkip[]; finished: boolean; stopped: boolean; archiveOnly: boolean };

// Lists idle sessions and stale worktrees on one host, or on every reachable
// host at once. Sessions are archived
// (closed; transcript kept, resumable), optionally removing their worktree
// (its branch is kept, so resuming recreates it). Worktrees no session uses are
// removed. Removing work that exists nowhere else requires a confirmation
// naming exactly what is lost (docs/orchestration.md, cleanup).
export function CleanupModal() {
  const setModal = useStore((s) => s.setModal);
  const hosts = useStore((s) => s.hosts);
  const list = useStore((s) => s.listCleanup);
  const diskUsage = useStore((s) => s.cleanupDiskUsage);
  const act = useStore((s) => s.cleanupAction);
  const [hostId, setHostId] = useState(LOCAL_HOST_ID);
  const [idleHours, setIdleHours] = useState(24);
  const [report, setReport] = useState<Listing | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  // Keyed by keyOf(host, path).
  const [usage, setUsage] = useState<Record<string, Usage>>({});
  const [confirm, setConfirm] = useState<Listed | null>(null);
  const [onlyClean, setOnlyClean] = useState(false);
  const [removeWorktrees, setRemoveWorktrees] = useState(true);
  const [bulkConfirm, setBulkConfirm] = useState<Listed[] | null>(null);
  const [bulk, setBulk] = useState<BulkProgress | null>(null);
  const stopBulk = useRef(false);
  // Responses to a superseded listing (host or threshold changed) are dropped.
  const generation = useRef(0);
  const reachable = hosts.filter((host) => host.local || host.status === 'connected');
  const allHosts = hostId === ALL_HOSTS;
  const hostName = (id: string) => {
    const host = hosts.find((h) => h.id === id);
    return host ? host.name || host.hostname || host.id : id;
  };
  // Across hosts, names alone are ambiguous.
  const name = (item: Listed) => (allHosts ? `${hostName(item.host)}: ${title(item)}` : title(item));

  const refresh = async () => {
    const gen = ++generation.current;
    setLoading(true); setError(null); setConfirm(null); setBulkConfirm(null);
    const targets = allHosts ? reachable.map((host) => host.id) : [hostId];
    const results = await Promise.allSettled(targets.map((host) => list(idleHours, remoteOf(host))));
    if (gen !== generation.current) return;
    const items: Listed[] = [];
    const failures: string[] = [];
    let first: CleanupReport | undefined;
    results.forEach((result, i) => {
      if (result.status === 'fulfilled') {
        first ??= result.value;
        for (const item of result.value.items) items.push({ ...item, host: targets[i] });
      } else {
        const message = result.reason instanceof Error ? result.reason.message : String(result.reason);
        failures.push(allHosts ? `${hostName(targets[i])}: ${message}` : message);
      }
    });
    // A failed single-host listing keeps showing the previous one.
    if (first) {
      const next = { generatedAt: first.generatedAt, worktreesDir: allHosts ? undefined : first.worktreesDir, items };
      setReport(next);
      measure(gen, next);
    }
    if (failures.length) setError(failures.join('\n'));
    setLoading(false);
  };

  const measure = (gen: number, next: Listing) => {
    const byHost = new Map<string, Set<string>>();
    for (const item of next.items) {
      if (!item.path || item.missing || !item.managed) continue;
      let paths = byHost.get(item.host);
      if (!paths) byHost.set(item.host, paths = new Set());
      paths.add(item.path);
    }
    setUsage((prev) => {
      const seeded: Record<string, Usage> = {};
      for (const [host, paths] of byHost) {
        for (const path of paths) {
          const key = keyOf(host, path);
          seeded[key] = prev[key] && prev[key] !== 'error' ? prev[key] : 'pending';
        }
      }
      return seeded;
    });
    // The concurrency limit is per daemon, so each host gets its own workers.
    for (const [host, paths] of byHost) {
      const queue = [...paths];
      const worker = async () => {
        for (let path = queue.shift(); path !== undefined; path = queue.shift()) {
          let result: Usage;
          try { result = await diskUsage(path, remoteOf(host)); } catch { result = 'error'; }
          if (gen !== generation.current) return;
          const measured = result;
          const key = keyOf(host, path);
          setUsage((prev) => ({ ...prev, [key]: measured }));
        }
      };
      for (let i = 0; i < DISK_USAGE_CONCURRENCY; i++) void worker();
    }
  };

  useEffect(() => { void refresh(); }, [hostId, idleHours]);
  useEffect(() => () => { generation.current++; }, []);

  const run = async (item: Listed, action: 'archive' | 'delete', acceptLoss?: string) => {
    setBusy(keyOf(item.host, item.id)); setError(null);
    try {
      const result = await act(action, item.kind === 'session' ? { sessionId: item.sessionId } : { path: item.path }, acceptLoss, remoteOf(item.host));
      if (result.error) {
        const stale = result.error.startsWith('loss_changed') || result.error.startsWith('work_at_risk');
        // The list no longer matches the worktree; show what is at risk now.
        if (stale) await refresh();
        setError(stale
          ? 'The work at risk changed since this list was built. Review it again before deleting.'
          : result.error);
        return;
      }
      setConfirm(null);
      await refresh();
    } finally {
      setBusy(null);
    }
  };

  // Whether acting on the item removes its worktree: always for a worktree no
  // session uses; for a session only when asked and Tandem provisioned it.
  const removes = (item: CleanupItem) => item.kind === 'worktree' || (removeWorktrees && (item.managed || !!item.missing));

  const cleanUp = (item: Listed) => {
    if (!removes(item)) { void run(item, 'archive'); return; }
    if (item.git?.lossDigest) { setError(null); setConfirm(item); return; }
    void run(item, 'delete');
  };

  // Cleans items one at a time without acceptLoss, so the daemon refuses any
  // whose worktree gained unsaved work since the listing; those are skipped
  // and reported, never removed.
  const runBulk = async (targets: Listed[]) => {
    stopBulk.current = false;
    setBulkConfirm(null); setError(null);
    const skipped: BulkSkip[] = [];
    const archiveOnly = !removeWorktrees;
    let done = 0;
    setBulk({ done, total: targets.length, current: '', skipped, finished: false, stopped: false, archiveOnly });
    for (const item of targets) {
      if (stopBulk.current) break;
      setBulk({ done, total: targets.length, current: name(item), skipped: [...skipped], finished: false, stopped: false, archiveOnly });
      try {
        const result = await act(removes(item) ? 'delete' : 'archive', item.kind === 'session' ? { sessionId: item.sessionId } : { path: item.path }, undefined, remoteOf(item.host));
        if (result.error) {
          const lossy = result.error.startsWith('work_at_risk') || result.error.startsWith('loss_changed');
          skipped.push({ item, reason: lossy ? 'now has unsaved work; not removed' : result.error });
        }
      } catch (err) {
        skipped.push({ item, reason: err instanceof Error ? err.message : String(err) });
      }
      done++;
    }
    setBulk({ done, total: targets.length, current: '', skipped, finished: true, stopped: stopBulk.current, archiveOnly });
    await refresh();
  };

  const allItems = report?.items ?? [];
  const cleanItems = allItems.filter(isClean);
  // Removing, only clean items qualify. Keeping worktrees, archiving loses
  // nothing, so every idle session qualifies and worktrees have nothing to do.
  const bulkTargets = removeWorktrees ? cleanItems : allItems.filter((item) => item.kind === 'session' && !item.inUse);
  const lossyCount = allItems.filter((item) => item.git?.lossDigest).length;
  const items = onlyClean ? cleanItems : allItems;
  const bulkRunning = !!bulk && !bulk.finished;
  const totalBytes = Object.values(usage).reduce((sum, u) => sum + (typeof u === 'object' ? u.bytes : 0), 0);
  const measuring = Object.values(usage).some((u) => u === 'pending');
  const now = report?.generatedAt ?? Date.now();

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && !bulkRunning && setModal('none')}>
    <div className="modal adapter-modal cleanup-modal" role="dialog" aria-modal="true" aria-labelledby="cleanup-title" onKeyDown={(e) => {
      if (e.key !== 'Escape') return;
      if (bulkRunning) { e.stopPropagation(); return; }
      if (confirm || bulkConfirm) { e.stopPropagation(); setConfirm(null); setBulkConfirm(null); } else setModal('none');
    }}>
      <div className="automation-header">
        <div><div className="primary" id="cleanup-title">Clean up sessions &amp; worktrees</div><div className="sub">Archiving closes a session; its transcript is kept and it can be resumed. Removing a worktree keeps its branch, and resuming recreates the worktree from it.</div></div>
        <button type="button" className="automation-close" disabled={bulkRunning} onClick={() => setModal('none')} aria-label="Close cleanup">×</button>
      </div>
      <div className="cleanup-filters">
        {reachable.length > 1 && <select aria-label="Host" value={hostId} onChange={(e) => setHostId(e.target.value)}>
          {reachable.map((host) => <option key={host.id} value={host.id}>{host.name || host.hostname || host.id}</option>)}
          <option value={ALL_HOSTS}>All hosts</option>
        </select>}
        <select aria-label="Idle threshold" value={idleHours} onChange={(e) => setIdleHours(Number(e.target.value))}>
          {IDLE_CHOICES.map((choice) => <option key={choice.hours} value={choice.hours}>{choice.label}</option>)}
        </select>
        <label className="cleanup-toggle" title="Delete each archived session's worktree directory. Its branch is kept; uncommitted files are lost (you are asked to confirm first).">
          <input type="checkbox" checked={removeWorktrees} onChange={(e) => setRemoveWorktrees(e.target.checked)} /> Remove worktrees
        </label>
        <label className="cleanup-toggle" title="Committed and merged: removing these loses nothing">
          <input type="checkbox" checked={onlyClean} onChange={(e) => setOnlyClean(e.target.checked)} /> Only clean ({cleanItems.length})
        </label>
        {report?.worktreesDir && <span className="cleanup-root" title="Managed worktree root">{report.worktreesDir}</span>}
      </div>
      {bulk && <BulkStatus bulk={bulk} name={name} onStop={() => { stopBulk.current = true; }} onDismiss={() => setBulk(null)} />}
      {bulkConfirm ? <BulkConfirmation
        targets={bulkConfirm}
        name={name}
        archiveOnly={!removeWorktrees}
        excludedLossy={lossyCount}
        onCancel={() => setBulkConfirm(null)}
        onConfirm={() => void runBulk(bulkConfirm)}
      /> : confirm ? <LossConfirmation
        item={confirm}
        working={busy === keyOf(confirm.host, confirm.id)}
        onCancel={() => setConfirm(null)}
        onConfirm={() => void run(confirm, 'delete', confirm.git?.lossDigest)}
      /> : <div className="rows adapter-rows">
        {loading && report === null && <div className="empty">Inspecting sessions and worktrees…</div>}
        {!loading && report && items.length === 0 && <div className="empty">{onlyClean && allItems.length > 0 ? 'No clean items: everything listed has unsaved, unmerged, or in-use work.' : allHosts ? 'Nothing is stale on any host.' : 'Nothing is stale on this host.'}</div>}
        {items.map((item) => {
          const key = keyOf(item.host, item.id);
          const working = busy === key;
          const removing = removes(item);
          // Without an inspection the loss of removing it is unknown.
          const uninspected = removing && !!item.error && !item.missing;
          const blocked = !!item.inUse || working || bulkRunning || uninspected;
          const u = item.path ? usage[keyOf(item.host, item.path)] : undefined;
          const details = [age(item.lastActivity, now), ...gitSummary(item)];
          if (u === 'pending') details.push('measuring…');
          else if (u && u !== 'error') details.push(size(u.bytes));
          return <div className={`adapter-row cleanup-row${item.git?.lossDigest ? ' has-loss' : ''}`} key={key}>
            <div className="adapter-main">
              <div className="adapter-heading">
                <span className="primary cleanup-name">{title(item)}</span>
                {allHosts && <span className="cleanup-badge">{hostName(item.host)}</span>}
                <span className="cleanup-badge">{item.kind === 'session' ? (item.agent || 'session') : 'worktree'}</span>
                {item.status && <span className="cleanup-badge">{item.status}</span>}
                {item.missing && <span className="cleanup-badge cleanup-warn">directory missing</span>}
                {item.git?.lossDigest && <span className="cleanup-badge cleanup-warn">unsaved work</span>}
                {item.inUse && <span className="cleanup-badge cleanup-busy" title={item.inUse}>in use</span>}
              </div>
              {item.path && <div className="automation-path">{item.path}</div>}
              <div className="adapter-installed">{details.join(' · ')}</div>
              {item.sessions?.length ? <div className="adapter-installed">Last used by {item.sessions.join(', ')}</div> : null}
              {item.cohabitants?.length ? <div className="adapter-installed">Shared with {item.cohabitants.join(', ')}</div> : null}
              {item.inUse && <div className="adapter-fork-reason">{item.inUse}</div>}
              {item.error && <div className="adapter-fork-reason cleanup-error">{item.error}</div>}
            </div>
            <div className="adapter-controls">
              <button type="button" className={removing ? 'cleanup-delete' : undefined} disabled={blocked}
                title={uninspected ? 'Its worktree could not be inspected; uncheck Remove worktrees to archive it' : removing && item.kind === 'session' ? 'Archive and remove its worktree' : undefined}
                onClick={() => cleanUp(item)}>
                {working ? 'Working…' : item.kind === 'session' ? 'Archive' : item.missing ? 'Prune' : 'Remove'}
              </button>
            </div>
          </div>;
        })}
      </div>}
      {error && <div className="modal-err">{error}</div>}
      <div className="foot automation-foot">
        <span>{plural(items.length, 'item')}{onlyClean && ` of ${allItems.length}`}{totalBytes > 0 && `, ${size(totalBytes)}${measuring ? '+' : ''} on disk`}</span>
        <span className="cleanup-foot-actions">
          <button type="button" className="cleanup-delete" disabled={loading || bulkRunning || bulkTargets.length === 0 || !!bulkConfirm} onClick={() => { setConfirm(null); setBulk(null); setBulkConfirm(bulkTargets); }}>
            {removeWorktrees ? `Clean up ${plural(bulkTargets.length, 'clean item')}…` : `Archive ${plural(bulkTargets.length, 'session')}…`}
          </button>
          <button type="button" disabled={loading || bulkRunning} onClick={() => void refresh()}>{loading ? 'Refreshing…' : 'Refresh'}</button>
        </span>
      </div>
    </div>
  </div>;
}

function BulkConfirmation({ targets, name, archiveOnly, excludedLossy, onCancel, onConfirm }: { targets: Listed[]; name: (item: Listed) => string; archiveOnly: boolean; excludedLossy: number; onCancel: () => void; onConfirm: () => void }) {
  if (archiveOnly) {
    return <div className="confirm-body cleanup-confirm" role="alertdialog" aria-label="Archive sessions">
      <p><strong>Archive {plural(targets.length, 'session')}?</strong> Each session is closed; its transcript is kept and it can be resumed. Worktrees are left in place, so nothing is lost.</p>
      <section><strong>Will archive</strong><pre>{targets.map(name).join('\n')}</pre></section>
      <div className="foot">
        <button type="button" className="btn" onClick={onCancel}>Cancel</button>
        <button type="button" className="btn" onClick={onConfirm}>Archive {plural(targets.length, 'session')}</button>
      </div>
    </div>;
  }
  return <div className="confirm-body cleanup-confirm" role="alertdialog" aria-label="Clean up clean items">
    <p><strong>Clean up {plural(targets.length, 'clean item')}?</strong> Each session is archived and each worktree directory is removed. Branches are kept.</p>
    <p>Every item has no uncommitted files and its commits are merged into its target branch, so no work should be lost. If any item has gained unsaved work since this list was built, the daemon refuses to remove it and it is reported below as skipped.</p>
    {excludedLossy > 0 && <div className="cleanup-loud" role="alert">
      {plural(excludedLossy, 'item')} with unsaved work {excludedLossy === 1 ? 'is' : 'are'} NOT included. Clean {excludedLossy === 1 ? 'it' : 'them'} up one at a time to review what would be lost.
    </div>}
    <section><strong>Will archive or remove</strong><pre>{targets.map((item) => `${name(item)}${item.path ? `  ${item.path}` : ''}`).join('\n')}</pre></section>
    <div className="foot">
      <button type="button" className="btn" onClick={onCancel}>Cancel</button>
      <button type="button" className="btn danger" onClick={onConfirm}>Clean up {plural(targets.length, 'item')}</button>
    </div>
  </div>;
}

function BulkStatus({ bulk, name, onStop, onDismiss }: { bulk: BulkProgress; name: (item: Listed) => string; onStop: () => void; onDismiss: () => void }) {
  const cleaned = bulk.done - bulk.skipped.length;
  const lossy = bulk.skipped.filter((skip) => skip.reason.includes('unsaved work'));
  return <div className="cleanup-bulk" aria-live="polite">
    <div className="cleanup-bulk-head">
      <span>{bulk.finished
        ? `${bulk.stopped ? 'Stopped' : 'Done'}: ${bulk.archiveOnly ? 'archived' : 'cleaned up'} ${cleaned} of ${bulk.total}${bulk.skipped.length ? `, ${bulk.skipped.length} skipped` : ''}.`
        : `${bulk.archiveOnly ? 'Archiving' : 'Cleaning up'} ${bulk.done + 1} of ${bulk.total}: ${bulk.current}`}</span>
      {bulk.finished
        ? <button type="button" className="btn" onClick={onDismiss}>Dismiss</button>
        : <button type="button" className="btn" onClick={onStop}>Stop</button>}
    </div>
    <progress max={bulk.total} value={bulk.done} aria-label="Cleanup progress" />
    {lossy.length > 0 && <div className="cleanup-loud" role="alert">
      {plural(lossy.length, 'item')} gained unsaved work and {lossy.length === 1 ? 'was' : 'were'} NOT removed: {lossy.map((skip) => name(skip.item)).join(', ')}. Review {lossy.length === 1 ? 'it' : 'them'} individually.
    </div>}
    {bulk.skipped.length > lossy.length && <pre className="cleanup-error">{bulk.skipped.filter((skip) => !lossy.includes(skip)).map((skip) => `${name(skip.item)}: ${skip.reason}`).join('\n')}</pre>}
  </div>;
}

function LossConfirmation({ item, working, onCancel, onConfirm }: { item: CleanupItem; working: boolean; onCancel: () => void; onConfirm: () => void }) {
  const git = item.git!;
  const shownAtRisk = git.atRisk ?? [];
  const lossySubmodules = (git.submodules ?? []).filter((sub) => sub.uncommitted || sub.untracked || sub.localCommits || sub.stashes);
  const leftovers = git.leftoverModules ?? [];
  return <div className="confirm-body cleanup-confirm" role="alertdialog" aria-label={`Remove worktree of ${title(item)}`}>
    <p>{item.kind === 'session' ? <>Archiving <strong>{title(item)}</strong> and removing its worktree</> : <>Removing <strong>{title(item)}</strong></>} deletes <code>{item.path}</code>. The branch {git.branch ? <code>{git.branch}</code> : 'it was on'} is kept{item.kind === 'session' ? ' and resuming recreates the worktree from it, but without' : '. Review'} the unsaved work below:</p>
    {git.uncommitted?.length ? <section><strong>Uncommitted files ({git.uncommitted.length})</strong><pre>{git.uncommitted.join('\n')}</pre></section> : null}
    {git.atRiskCount > 0 && <section>
      <strong>Commits not merged into {shortRef(git.targetRef)} and not on any remote ({git.atRiskCount})</strong>
      <pre>{shownAtRisk.join('\n')}{git.atRiskCount > shownAtRisk.length ? `\n… and ${git.atRiskCount - shownAtRisk.length} more` : ''}</pre>
      <div className="adapter-installed">They stay reachable from the kept branch until it is deleted.</div>
    </section>}
    {lossySubmodules.length > 0 && <section><strong>Submodule work</strong><pre>{lossySubmodules.map((sub) => [sub.path, sub.uncommitted, sub.untracked, sub.localCommits, sub.stashes].filter(Boolean).join('\n')).join('\n\n')}</pre></section>}
    {leftovers.length > 0 && <section>
      <strong>Deinitialized submodules: commits on no remote and stashes</strong>
      <pre>{leftovers.map((mod) => [mod.name, mod.localCommits, mod.stashes].filter(Boolean).join('\n')).join('\n\n')}</pre>
      <div className="adapter-installed">These submodules are no longer checked out, but their repositories inside the worktree still hold this work. Removing the worktree deletes them.</div>
    </section>}
    <div className="foot">
      <button type="button" className="btn" disabled={working} onClick={onCancel}>Cancel</button>
      <button type="button" className="btn danger" disabled={working} onClick={onConfirm}>{working ? 'Removing…' : 'Remove and lose this work'}</button>
    </div>
  </div>;
}
