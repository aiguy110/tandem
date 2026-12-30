import { useEffect, useState } from 'react';
import { addressHost, addressOf, readableHosts, sessionRoute } from '../messaging';
import { hostLabel, relativeTime } from '../paddlers';
import { sessionHash } from '../sessionLinks';
import { isLocalHost, LOCAL_HOST_ID, useStore } from '../store';
import type { SessionRef } from '../messaging';
import type { SessionView } from '../store';
import type { FederationHost, LineageSource, SessionLineage, StartedSession } from '../wire';

const PADDLER = 'paddler:';
const USER = 'user:';

/** A session's ID in this Tandem's rail, from its host's route ID. */
export function railId(hostId: string, sessionId: string): string {
  return isLocalHost(hostId) ? sessionId : `fed~${hostId}~${sessionId}`;
}

/** The route ID of the host a source is on, undefined for a host not known
 * here. A source names no host when it is on the one that recorded it. */
export function sourceHost(hosts: FederationHost[], source: LineageSource, recordedOn: string): string | undefined {
  return source.host ? addressHost(hosts, { host: source.host, agent: '' })?.id : recordedOn;
}

const WITHOUT_ASKER: Record<string, string> = {
  user: 'You',
  quick_send: 'You, with quick send',
  tandem: 'Tandem',
  timer: 'Timer',
  intent: 'Standing intent',
  trigger: 'Trigger',
  script: 'Script',
};

function sourceLabel(source: LineageSource, sessionName: string | undefined): string {
  if (source.agent?.startsWith(USER)) {
    const handle = source.agent.slice(USER.length);
    return handle === 'owner' ? 'You, by message' : source.name || handle;
  }
  if (source.agent?.startsWith(PADDLER)) {
    const paddler = source.name || source.agent.slice(PADDLER.length);
    if (source.kind === 'dashboard') return `Dashboard of ${paddler}`;
    return sessionName && sessionName !== paddler ? `${paddler} (${sessionName})` : paddler;
  }
  if (source.session) return sessionName || source.name || source.session;
  const what = WITHOUT_ASKER[source.kind] ?? source.kind;
  return source.name ? `${what} ${source.name}` : what;
}

/** What the user did with the named session to start this one. */
const STARTED_HOW: Record<string, string> = { fork: 'forked from', handoff: 'handed off from', mention: 'in a prompt to' };

export function SessionLink({ id, label, current, onClick }: { id?: string; label: string; current?: boolean; onClick?: () => void }) {
  return id ? <a href={sessionHash(id)} aria-current={current || undefined} onClick={onClick}>{label}</a> : <span>{label}</span>;
}

/** The sessions a session started on hosts other than its own, `home`. They
 * are recorded there. A host that is unreachable or too old to answer has
 * nothing to add. */
export async function startedElsewhere(session: SessionRef, home: string, signal: AbortSignal): Promise<{ hostId: string; started: StartedSession[] }[]> {
  const { hosts, requestStartedSessions } = useStore.getState();
  const from = addressOf(session, hosts);
  const found = await Promise.all(readableHosts(hosts).filter((host) => host.id !== home)
    .map((host) => requestStartedSessions(from, host.id, signal)
      .then((started) => ({ hostId: host.id, started }), () => ({ hostId: host.id, started: [] }))));
  return found.filter((entry) => entry.started.length > 0);
}

export function Asker({ source, sessionName, recordedOn }: { source: LineageSource; sessionName?: string; recordedOn: string }) {
  const hosts = useStore((s) => s.hosts);
  const hostId = sourceHost(hosts, source, recordedOn);
  const id = source.session && hostId ? railId(hostId, source.session) : undefined;
  const railName = useStore((s) => (id ? s.sessions[id]?.name : undefined));
  return (
    <>
      <SessionLink id={id} label={sourceLabel(source, railName ?? sessionName)} />
      {source.host && <small> · {hostId ? hostLabel(hosts, hostId) : source.host}</small>}
    </>
  );
}

export const exactTime = (at: number) => new Date(at).toLocaleString();
export const ago = (at: number) => relativeTime(new Date(at).toISOString());

interface AskerRow { key: string; latest: SessionLineage['requests'][number]; count: number }

/** Requests by asker, the one with the latest request first. */
function byAsker(requests: SessionLineage['requests']): AskerRow[] {
  const rows = new Map<string, AskerRow>();
  for (const request of requests) {
    const key = JSON.stringify([request.host, request.agent, request.session, request.agent ? '' : [request.kind, request.name]]);
    const row = rows.get(key);
    if (row) row.count++;
    else rows.set(key, { key, latest: request, count: 1 });
  }
  return [...rows.values()];
}

// Inspector > Lineage: who started the session, which sessions it started, and
// who has asked it for work since (docs/session-overview.md, "Lineage").
export function InspectorLineage({ agent }: { agent: SessionView }) {
  const conn = useStore((s) => s.conn);
  const requestLineage = useStore((s) => s.requestSessionLineage);
  const setModal = useStore((s) => s.setModal);
  const home = agent.hostId ?? sessionRoute(agent).hostId ?? LOCAL_HOST_ID;
  const parentName = useStore((s) => (agent.parentId ? s.sessions[agent.parentId]?.name : undefined));
  const [lineage, setLineage] = useState<SessionLineage>();
  const [elsewhere, setElsewhere] = useState<{ hostId: string; started: StartedSession[] }[]>([]);
  const [error, setError] = useState('');

  useEffect(() => {
    setLineage(undefined);
    setElsewhere([]);
    setError('');
  }, [agent.id]);

  // Requests arrive with turns, so a status change is when there is news.
  useEffect(() => {
    if (conn !== 'connected') return;
    const abort = new AbortController();
    const current = <T,>(apply: (value: T) => void) => (value: T) => { if (!abort.signal.aborted) apply(value); };
    requestLineage(agent.id, abort.signal).then(
      current((found) => { setLineage(found); setError(''); }),
      current((failure: Error) => setError(failure.message)),
    );
    void startedElsewhere(agent, home, abort.signal).then(current(setElsewhere));
    return () => abort.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent.id, agent.status, conn, home, requestLineage]);

  const hosts = useStore((s) => s.hosts);
  const origin = lineage?.origin;
  const started = [{ hostId: home, started: lineage?.started ?? [] }, ...elsewhere]
    .flatMap((entry) => entry.started.map((session) => ({ ...session, hostId: entry.hostId })))
    .sort((a, b) => b.at - a.at);

  return (
    <div className="insp-lineage">
      <div className="insp-lineage-row">
        <span className="insp-links-title">Started by</span>
        {origin ? (
          <span title={exactTime(origin.at)}>
            {STARTED_HOW[origin.kind] && `You, ${STARTED_HOW[origin.kind]} `}
            <Asker source={origin} sessionName={origin.sessionName} recordedOn={home} />
            <small> · {ago(origin.at)}</small>
          </span>
        ) : agent.parentId ? (
          <span><SessionLink id={agent.parentId} label={parentName ?? 'its parent session'} /><small> · as a subagent</small></span>
        ) : (
          <span className="insp-hint">{error || (lineage ? 'Not recorded' : 'Loading…')}</span>
        )}
        <button type="button" className="btn ghost insp-lineage-tree" onClick={() => setModal('lineage')}>Show tree</button>
      </div>
      {started.length > 0 && (
        <div className="insp-lineage-row">
          <span className="insp-links-title">Started</span>
          <ul>
            {started.map((session) => (
              <li key={`${session.hostId}~${session.sessionId}`} title={exactTime(session.at)}>
                <SessionLink id={railId(session.hostId, session.sessionId)} label={session.name} />
                <small>{session.hostId !== home && ` · ${hostLabel(hosts, session.hostId)}`}{session.closed && ' · closed'} · {ago(session.at)}</small>
              </li>
            ))}
          </ul>
        </div>
      )}
      {lineage && lineage.requests.length > 0 && (
        <div className="insp-lineage-row">
          <span className="insp-links-title">Requests from</span>
          <ul>
            {byAsker(lineage.requests).map(({ key, latest, count }) => (
              <li key={key} title={`Latest: ${exactTime(latest.at)}`}>
                <Asker source={latest} sessionName={latest.sessionName} recordedOn={home} />
                <small>{count > 1 && ` · ${count} requests`} · {ago(latest.at)}</small>
              </li>
            ))}
            {lineage.requestCount > lineage.requests.length && <li className="insp-hint">Latest {lineage.requests.length} of {lineage.requestCount} requests</li>}
          </ul>
        </div>
      )}
    </div>
  );
}
