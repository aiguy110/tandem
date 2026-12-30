import { useEffect, useMemo, useState } from 'react';
import { readableHosts, sessionRoute } from '../messaging';
import { hostLabel } from '../paddlers';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { SessionOrigin } from '../wire';
import { ago, Asker, exactTime, railId, SessionLink, sourceHost, startedElsewhere } from './InspectorLineage';

interface TreeSession {
  /** ID in this Tandem's rail. */
  id: string;
  name: string;
  /** How it was started, "subagent" for a subagent. */
  kind?: string;
  at?: number;
  closed?: boolean;
}

interface Ancestry {
  /** From the root down to the session the tree was opened for. */
  path: TreeSession[];
  /** Who started the root, when that was recorded. */
  origin?: SessionOrigin;
  error?: string;
}

const HOW: Record<string, string> = { fork: 'forked', handoff: 'handed off', mention: 'from a prompt', message: 'by message' };

const homeOf = (id: string) => sessionRoute({ id, hostId: useStore.getState().sessions[id]?.hostId }).hostId ?? LOCAL_HOST_ID;

/** Follows who started each session up to one that no known session started. */
async function findAncestry(id: string, signal: AbortSignal): Promise<Ancestry> {
  const path: TreeSession[] = [{ id, name: useStore.getState().sessions[id]?.name ?? sessionRoute({ id }).sessionId }];
  const seen = new Set([id]);
  for (;;) {
    const at = path[0];
    const { sessions, hosts, requestSessionLineage } = useStore.getState();
    let origin: SessionOrigin | undefined;
    try {
      origin = (await requestSessionLineage(at.id, signal)).origin;
    } catch (failure) {
      return { path, error: (failure as Error).message };
    }
    const hostId = origin?.session ? sourceHost(hosts, origin, homeOf(at.id)) : undefined;
    const parentId = origin ? hostId && railId(hostId, origin.session!) : sessions[at.id]?.parentId;
    if (!parentId || seen.has(parentId)) return { path, origin };
    seen.add(parentId);
    path[0] = { ...at, kind: origin?.kind ?? 'subagent', at: origin?.at };
    path.unshift({ id: parentId, name: sessions[parentId]?.name ?? origin?.sessionName ?? origin?.name ?? sessionRoute({ id: parentId }).sessionId });
  }
}

async function findStarted(session: TreeSession, signal: AbortSignal): Promise<TreeSession[]> {
  const home = homeOf(session.id);
  const [own, elsewhere] = await Promise.all([
    useStore.getState().requestSessionLineage(session.id, signal),
    startedElsewhere(session, home, signal),
  ]);
  return [{ hostId: home, started: own.started }, ...elsewhere]
    .flatMap(({ hostId, started }) => started.map(({ sessionId, ...rest }) => ({ ...rest, id: railId(hostId, sessionId) })));
}

/** A session and, below it, those it started. `path` continues to the session
 * the tree was opened for, which shows even if its parent's host can't be read. */
function TreeNode({ session, path, current, onFollow }: { session: TreeSession; path: TreeSession[]; current: string; onFollow: () => void }) {
  const conn = useStore((s) => s.conn);
  const hosts = useStore((s) => s.hosts);
  const sessions = useStore((s) => s.sessions);
  const live = sessions[session.id];
  const [started, setStarted] = useState<TreeSession[]>();
  const [error, setError] = useState('');

  useEffect(() => {
    if (conn !== 'connected') return;
    const abort = new AbortController();
    findStarted(session, abort.signal).then(
      (found) => { if (!abort.signal.aborted) { setStarted(found); setError(''); } },
      (failure: Error) => { if (!abort.signal.aborted) setError(failure.message); },
    );
    return () => abort.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [session.id, conn]);

  const children = useMemo(() => {
    const byId = new Map<string, TreeSession>();
    if (path[0]) byId.set(path[0].id, path[0]);
    for (const child of Object.values(sessions)) {
      if (child.parentId === session.id) byId.set(child.id, { id: child.id, name: child.name, kind: 'subagent' });
    }
    for (const child of started ?? []) byId.set(child.id, child);
    // Oldest first; subagents have no recorded time and go last.
    return [...byId.values()].sort((a, b) => (a.at ?? Infinity) === (b.at ?? Infinity) ? 0 : (a.at ?? Infinity) - (b.at ?? Infinity));
  }, [sessions, started, path, session.id]);

  const home = homeOf(session.id);
  const facts = [
    session.kind && (HOW[session.kind] ?? session.kind),
    home !== LOCAL_HOST_ID && hostLabel(hosts, home),
    session.closed && 'closed',
    session.at && ago(session.at),
  ].filter(Boolean);
  const isCurrent = session.id === current;
  const row = (
    <span className={`lineage-tree-row${isCurrent ? ' current' : ''}`} title={session.at ? exactTime(session.at) : undefined}>
      <span className={`dot ${live && !session.closed ? live.status : 'closed'}`} />
      <SessionLink id={session.id} label={live?.name ?? session.name} current={isCurrent} onClick={onFollow} />
      {facts.length > 0 && <small>{facts.join(' · ')}</small>}
      {error ? <small className="lineage-tree-error">{error}</small> : !started && <small>Loading…</small>}
    </span>
  );
  if (children.length === 0) return <li>{row}</li>;
  return (
    <li>
      <details open>
        <summary>{row}</summary>
        <ul>
          {children.map((child) => (
            <TreeNode key={child.id} session={child} path={child.id === path[0]?.id ? path.slice(1) : NO_PATH} current={current} onFollow={onFollow} />
          ))}
        </ul>
      </details>
    </li>
  );
}

const NO_PATH: TreeSession[] = [];

// The focused session's lineage as a tree: up to the first session in the
// chain, and down to everything that one led to (docs/session-overview.md).
export function LineageTreeModal() {
  const setModal = useStore((s) => s.setModal);
  const conn = useStore((s) => s.conn);
  const hosts = useStore((s) => s.hosts);
  // Following a link moves the focus while this is still closing.
  const [current] = useState(() => useStore.getState().focusedId);
  const [ancestry, setAncestry] = useState<Ancestry>();
  const close = () => setModal('none');

  useEffect(() => {
    if (!current || conn !== 'connected') return;
    const abort = new AbortController();
    void findAncestry(current, abort.signal).then((found) => { if (!abort.signal.aborted) setAncestry(found); });
    return () => abort.abort();
  }, [current, conn]);

  const below = useMemo(() => ancestry?.path.slice(1) ?? NO_PATH, [ancestry]);
  const readable = readableHosts(hosts);
  const unread = hosts.filter((host) => !readable.includes(host));
  return (
    <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && close()}>
      <div className="modal lineage-tree-modal" role="dialog" aria-modal="true" aria-labelledby="lineage-tree-title" onKeyDown={(e) => e.key === 'Escape' && close()}>
        <div className="fleet-header">
          <div>
            <div className="primary" id="lineage-tree-title">Lineage</div>
            <div className="sub">Which session started which</div>
          </div>
          <button type="button" className="fleet-close" autoFocus onClick={close} aria-label="Close lineage">×</button>
        </div>
        <div className="lineage-tree">
          {!current ? <span className="insp-hint">No session focused.</span> : !ancestry ? <span className="insp-hint">Loading…</span> : (
            <>
              {ancestry.origin && <div className="lineage-tree-origin">Started by <Asker source={ancestry.origin} sessionName={ancestry.origin.sessionName} recordedOn={homeOf(ancestry.path[0].id)} /><small> · {ago(ancestry.origin.at)}</small></div>}
              {ancestry.error && <div className="lineage-tree-error">Who started this one couldn’t be read: {ancestry.error}</div>}
              <ul><TreeNode key={ancestry.path[0].id} session={ancestry.path[0]} path={below} current={current} onFollow={close} /></ul>
            </>
          )}
        </div>
        {unread.length > 0 && <div className="foot">Sessions on {unread.map((host) => host.name).join(', ')} may be missing: {unread.length === 1 ? 'it' : 'they'} can’t be read now.</div>}
      </div>
    </div>
  );
}
