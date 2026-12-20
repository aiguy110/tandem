import { useEffect, useId, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { isLocalHost, LOCAL_HOST_ID, useStore } from '../store';
import type { PaddlerAction, PaddlerDetails } from '../wire';
import { addressHostLabel, addressLabel } from '../messaging';
import { formatBytes, hostLabel, railSession, relativeTime } from '../paddlers';
import { openDashboard } from '../artifacts';
import { jobWakesPaddler, paddlerRefNode, ScriptJobRows, scriptsByHost } from './ScriptJobs';

// Everything the compact rail row leaves out: facts, sessions and threads,
// recent inbox items, messaging links, and the non-destructive actions.
// Archive, delete and memory reset stay in the row's ⋯ menu.
export function PaddlerDetailsModal() {
  const target = useStore((s) => s.paddlerTarget);
  const hostId = target?.hostId ?? '';
  const slug = target?.slug;
  const paddler = useStore((s) => (slug ? s.paddlersByHost[hostId]?.paddlers.find((entry) => entry.slug === slug) : undefined));
  const sessions = useStore((s) => s.sessions);
  const hosts = useStore((s) => s.hosts);
  const setModal = useStore((s) => s.setModal);
  const focus = useStore((s) => s.focus);
  const act = useStore((s) => s.actOnPaddler);
  const dismissInbox = useStore((s) => s.dismissPaddlerInbox);
  const revokeFileGrant = useStore((s) => s.revokePaddlerFileGrant);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const getDetails = useStore((s) => s.getPaddlerDetails);
  const automationByHost = useStore((s) => s.automationByHost);
  const refreshAutomation = useStore((s) => s.refreshAutomation);
  const [details, setDetails] = useState<PaddlerDetails | null>(null);
  const [loadError, setLoadError] = useState('');
  const [busy, setBusy] = useState(false);
  // Bumped after a change the roster does not reflect (a revoked file grant).
  const [reloads, setReloads] = useState(0);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const remote = isLocalHost(hostId) ? undefined : hostId;

  // Reload whenever the roster says the inbox or sessions moved.
  const rosterKey = paddler ? [paddler.status, paddler.inboxPending ?? 0, paddler.inboxFailed ?? 0, paddler.lastActivity ?? '', paddler.sessionIds.join(',')].join('|') : '';
  useEffect(() => {
    if (!slug) return;
    const gen = ++generation.current;
    getDetails(slug, remote)
      .then((next) => { if (gen === generation.current) { setDetails(next); setLoadError(''); } })
      .catch((err: unknown) => { if (gen === generation.current) setLoadError(err instanceof Error ? err.message : String(err)); });
  }, [slug, remote, rosterKey, reloads, getDetails]);
  useEffect(() => () => { generation.current++; }, []);
  // A script on any host may wake this paddler, so list every reachable host.
  useEffect(() => { void refreshAutomation().catch(() => undefined); }, [refreshAutomation]);

  if (!slug) return null;
  const close = () => setModal('none');
  const focusSession = (id: string) => { focus(id); close(); };
  const run = async (action: PaddlerAction) => {
    setBusy(true);
    setError('');
    try {
      const result = await act(slug, action, remote);
      if (result.error) setError(result.error);
    } finally {
      setBusy(false);
    }
  };
  const dismiss = async (item?: { kind: string; id: string }) => {
    setBusy(true);
    setError('');
    try {
      const result = await dismissInbox(slug, item, remote);
      if (result.error) setError(result.error);
    } finally {
      setBusy(false);
    }
  };
  const revoke = async (path: string) => {
    setBusy(true);
    setError('');
    try {
      const result = await revokeFileGrant(slug, path, remote);
      if (result.error) setError(result.error);
      setReloads((n) => n + 1);
    } finally {
      setBusy(false);
    }
  };
  const open = (modal: 'paddler-files' | 'paddler-history' | 'paddler-collections', file?: 'paddler' | 'memory') =>
    openPaddlerModal(modal, { hostId, slug, ...(file ? { file } : {}) });

  if (!paddler) {
    return <Shell title={slug} sub={hostLabel(hosts, hostId)} onClose={close}>
      <div className="empty">This paddler is no longer listed on {hostLabel(hosts, hostId)}.</div>
    </Shell>;
  }

  const overLimit = paddler.memoryLimit > 0 && paddler.memoryBytes > paddler.memoryLimit;
  const facts: [string, ReactNode][] = [
    ['Sessions', paddler.sessionPolicy],
    ...(paddler.profile ? [['Profile', paddler.profile] as [string, ReactNode]] : []),
    ...(paddler.permissionMode ? [['Permissions', paddler.permissionMode] as [string, ReactNode]] : []),
    ...(paddler.browser ? [['Browser', paddler.browser] as [string, ReactNode]] : []),
    ['Home', <code key="home">{paddler.home}</code>],
    ...(paddler.defaultRepo ? [['Default repo', <code key="repo">{paddler.defaultRepo}</code>] as [string, ReactNode]] : []),
    ...(paddler.workspaces.length ? [['Workspaces', paddler.workspaces.map((dir) => <code key={dir}>{dir}</code>)] as [string, ReactNode]] : []),
    ['Memory', <span key="memory" className={overLimit ? 'paddler-over' : undefined} title={`MEMORY.md: ${paddler.memoryBytes} of ${paddler.memoryLimit} bytes`}>{formatBytes(paddler.memoryBytes)} of {formatBytes(paddler.memoryLimit)}</span>],
    ['Created', relativeTime(paddler.createdAt)],
    ['Last activity', relativeTime(paddler.lastActivity)],
  ];
  const inbox = details?.inbox ?? [];
  const threads = details?.threads ?? [];
  const fileGrants = details?.fileGrants ?? [];
  const paddlerHost = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId;
  const paddlerNode = paddlerRefNode(paddler.ref);
  const scriptGroups = scriptsByHost(automationByHost, (job, jobHost) => jobWakesPaddler(job, jobHost, paddler.slug, paddlerHost, paddlerNode))
    .filter((group) => group.jobs.length > 0);
  const scriptCount = scriptGroups.reduce((sum, group) => sum + group.jobs.length, 0);
  const links = paddler.links ?? [];

  return <Shell
    title={<>{paddler.name} <span className={`paddler-status paddler-status-${paddler.status}`}>{paddler.status}</span></>}
    sub={<><code>{paddler.ref}</code> · {hostLabel(hosts, hostId)}</>}
    onClose={close}
  >
    <div key={`${hostId}/${slug}`} className="paddler-details">
      {paddler.card && <p className="paddler-details-card">{paddler.card}</p>}
      {paddler.error && <div className="paddlers-error">{paddler.error}</div>}
      <div className="paddler-details-acts">
        {paddler.status === 'paused'
          ? <button type="button" className="btn" disabled={busy} onClick={() => void run('resume')}>Resume</button>
          : <button type="button" className="btn" disabled={busy} onClick={() => void run('pause')}>Pause</button>}
        <button type="button" className="btn" disabled={busy} onClick={() => void run('new_session')}>New session</button>
        {paddler.status !== 'archived' && <button type="button" className="btn" disabled={busy} onClick={() => openPaddlerModal('paddler-rename', { hostId, slug })}>Rename…</button>}
        <button type="button" className="btn" onClick={() => open('paddler-files', 'paddler')}>Edit charter</button>
        <button type="button" className="btn" onClick={() => open('paddler-files', 'memory')}>Edit memory</button>
        <button type="button" className="btn" onClick={() => open('paddler-history')}>Memory history</button>
        {!remote && <button type="button" className="btn" onClick={() => open('paddler-collections')}>Collections</button>}
        {!remote && paddler.dashboardArtifactId && <button type="button" className="btn" onClick={() => { close(); openDashboard(paddler.slug); }}>Dashboard</button>}
        {!remote && <button type="button" className="btn" onClick={() => openOrchestration({ tab: 'schedules', paddler: paddler.slug })}>Schedules, timers & intents</button>}
      </div>
      {error && <div className="paddlers-error">{error}</div>}

      <dl className="paddler-facts">
        {facts.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}
      </dl>

      <DetailSection title="Sessions" count={paddler.sessionIds.length}>
        {(limit) => paddler.sessionIds.length === 0 ? <div className="paddlers-empty">No live session.</div> : <ul className="paddler-details-list">
          {firstItems(paddler.sessionIds, limit).map((id) => {
            const session = railSession(sessions, hostId, id);
            return <li key={id}>
              {session
                ? <button type="button" className="orch-link" onClick={() => focusSession(session.id)}>{session.name}</button>
                : <code>{id}</code>}
              {id === paddler.primarySessionId && <span className="paddler-tag">primary</span>}
            </li>;
          })}
        </ul>}
      </DetailSection>

      {threads.length > 0 && <DetailSection title="Threads" count={threads.length}>
        {(limit) => <ul className="paddler-details-list">
          {firstItems(threads, limit).map((thread) => {
            const session = thread.live ? railSession(sessions, hostId, thread.sessionId) : undefined;
            return <li key={thread.thread}>
              <code title={thread.thread}>{thread.thread}</code>
              {session
                ? <button type="button" className="orch-link" onClick={() => focusSession(session.id)}>{session.name}</button>
                : <span className="paddler-faint">{thread.live ? thread.sessionId : 'closed'}</span>}
              <span className="paddler-faint">{relativeTime(thread.lastActiveAt)}</span>
            </li>;
          })}
        </ul>}
      </DetailSection>}

      <DetailSection title="Inbox" count={inbox.length} badges={<>
        {!!paddler.inboxPending && <span className="count">{paddler.inboxPending} queued</span>}
        {!!paddler.inboxFailed && <span className="count paddler-over">{paddler.inboxFailed} failed</span>}
        {!!paddler.inboxFailed && <button type="button" className="orch-link" disabled={busy} title="Stop counting these failures; the items stay listed" onClick={() => void dismiss()}>Clear failures</button>}
      </>}>
        {(limit) => <>
          {loadError && <div className="paddlers-error">{loadError}</div>}
          {!details && !loadError && <div className="paddlers-empty">Loading…</div>}
          {details && inbox.length === 0 && <div className="paddlers-empty">Nothing received recently.</div>}
          {inbox.length > 0 && <ul className="paddler-details-list paddler-inbox">
            {firstItems(inbox, limit).map((item) => <li key={item.id}>
              <span className={`paddler-inbox-state paddler-inbox-${item.acknowledged ? 'dismissed' : item.state}`}>{item.claimed ? 'delivering' : item.acknowledged ? 'dismissed' : item.state}</span>
              <span className="paddler-inbox-summary" title={`${item.kind} · ${item.lane}`}>{item.summary}</span>
              <span className="paddler-faint">
                {relativeTime(item.createdAt)}
                {(item.attempts ?? 0) > 1 && ` · ${item.attempts} attempts`}
                {item.retryAt && ` · retry ${relativeTime(item.retryAt)}`}
              </span>
              {item.state === 'failed' && !item.acknowledged && <button type="button" className="orch-link" disabled={busy} onClick={() => void dismiss({ kind: item.kind, id: item.id })}>Dismiss</button>}
            </li>)}
          </ul>}
        </>}
      </DetailSection>

      <DetailSection title="Scheduled scripts" count={scriptCount}>
        {(limit) => {
          if (scriptCount === 0) return <div className="paddlers-empty">No registered script wakes this paddler.</div>;
          const groups = [];
          let remaining = limit;
          for (const { hostId: jobHost, jobs } of scriptGroups) {
            if (remaining <= 0) break;
            groups.push(<div key={jobHost} className="rows automation-rows">
              {jobHost !== paddlerHost && <div className="orch-group">On {hostLabel(hosts, jobHost)}</div>}
              <ScriptJobRows hostId={jobHost} jobs={firstItems(jobs, remaining)} />
            </div>);
            remaining -= jobs.length;
          }
          return groups;
        }}
      </DetailSection>

      <DetailSection title="File access" count={fileGrants.length}>
        {(limit) => fileGrants.length === 0
          ? <div className="paddlers-empty">No standing access outside its workspaces. Grant it from a file-access approval card.</div>
          : <ul className="paddler-details-list" aria-label={`File access for ${paddler.name}`}>
            {firstItems(fileGrants, limit).map((grant) => <li key={grant.path}>
              <code title="Every session may read and write below this directory">{grant.path}</code>
              <span className="paddler-faint">{relativeTime(grant.createdAt)}</span>
              <button type="button" className="orch-link" disabled={busy} onClick={() => void revoke(grant.path)}>Revoke</button>
            </li>)}
          </ul>}
      </DetailSection>

      <DetailSection title="Links" count={links.length} badges={<span className="count">{paddler.linkCount}</span>}>
        {(limit) => links.length === 0 ? <div className="paddlers-empty">{paddler.linkCount ? 'Link peers are not listed by this host.' : 'No messaging links.'}</div>
          : <ul className="paddler-details-list" aria-label={`Messaging links for ${paddler.name}`}>
            {firstItems(links, limit).map(({ peer, outgoing, paused }) => <li key={`${peer.host}/${peer.agent}/${!!outgoing}`}>
              {outgoing ? 'Can message' : 'Can receive from'} {addressLabel(peer)} ({addressHostLabel(hosts, peer)}){paused && ' · paused'}
            </li>)}
          </ul>}
      </DetailSection>
    </div>
  </Shell>;
}

const PREVIEW_SIZE = 5;

function firstItems<T>(items: T[], limit: number): T[] {
  return items.length > limit ? items.slice(0, limit) : items;
}

function DetailSection({ title, count, badges = <span className="count">{count}</span>, children }: {
  title: string;
  count: number;
  badges?: ReactNode;
  children: (limit: number) => ReactNode;
}) {
  const [expanded, setExpanded] = useState(false);
  const id = useId();
  return <section aria-label={title}>
    <div className="paddler-details-heading">
      <h3>{title} {badges}</h3>
      {count > PREVIEW_SIZE && <button type="button" className="orch-link"
        aria-controls={id} aria-expanded={expanded} onClick={() => setExpanded((all) => !all)}>
        {expanded ? 'Show less' : `Show ${count - PREVIEW_SIZE} more`}
      </button>}
    </div>
    <div id={id}>{children(expanded ? count : PREVIEW_SIZE)}</div>
  </section>;
}

function Shell({ title, sub, onClose, children }: { title: ReactNode; sub: ReactNode; onClose: () => void; children: ReactNode }) {
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-details-title" onKeyDown={(e) => { if (e.key === 'Escape') onClose(); }}>
      <div className="automation-header">
        <div><div className="primary" id="paddler-details-title">{title}</div><div className="sub">{sub}</div></div>
        <button type="button" className="automation-close" onClick={onClose} aria-label="Close paddler details" autoFocus>×</button>
      </div>
      {children}
    </div>
  </div>;
}
