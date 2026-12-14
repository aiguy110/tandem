import { useEffect, useState } from 'react';
import { allPaddlerProposals, isLocalHost, useStore } from '../store';
import type { AvailablePaddler, PaddlerAction, PaddlerView } from '../wire';
import { addressHostLabel, addressLabel, readableHosts } from '../messaging';
import { formatBytes, hostLabel, railSession, relativeTime } from '../paddlers';
import { openDashboard } from '../artifacts';

const COLLAPSED_KEY = 'tandem.paddlersCollapsed';

// Actions that change or discard state ask first.
const CONFIRM: Partial<Record<PaddlerAction, { label: string; text: (paddler: PaddlerView) => string }>> = {
  reset_memory: {
    label: 'Reset memory',
    text: (paddler) => `Reset ${paddler.name}'s MEMORY.md to empty? The current contents stay in the home repo's git history.`,
  },
  archive: {
    label: 'Archive',
    text: (paddler) => `Archive ${paddler.name}? Its live sessions close (worktrees are kept), its unfinished inbox messages are discarded, and its links on this host are revoked. Its files stay on disk so it can be registered again.`,
  },
  delete: {
    label: 'Delete',
    text: (paddler) => `Delete ${paddler.name}? Its sessions close, its unfinished inbox messages are discarded, its links on this host are revoked, and its home directory ${paddler.home} is removed in a commit (recoverable from git history).`,
  },
};

function readCollapsed(): boolean {
  try { return localStorage.getItem(COLLAPSED_KEY) === '1'; } catch { return false; }
}

// Standing paddlers on every reachable host, at the top of the sessions rail.
export function PaddlersSection() {
  const byHost = useStore((s) => s.paddlersByHost);
  const hosts = useStore((s) => s.hosts);
  const conn = useStore((s) => s.conn);
  const refresh = useStore((s) => s.refreshPaddlers);
  const setModal = useStore((s) => s.setModal);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const proposals = useStore(allPaddlerProposals);
  const [collapsed, setCollapsed] = useState(readCollapsed);
  const remoteHostIds = readableHosts(hosts).filter((host) => !isLocalHost(host.id)).map((host) => host.id);
  const remoteKey = remoteHostIds.join('\n');

  // The local list arrives on connect and with each local broadcast; remote
  // hosts only answer when asked.
  useEffect(() => {
    if (conn !== 'connected' || !remoteKey) return;
    for (const hostId of remoteKey.split('\n')) refresh(hostId);
  }, [conn, remoteKey, refresh]);

  const toggle = () => setCollapsed((prev) => {
    const next = !prev;
    try { localStorage.setItem(COLLAPSED_KEY, next ? '1' : '0'); } catch { /* storage unavailable */ }
    return next;
  });
  const refreshAll = () => {
    refresh();
    for (const hostId of remoteHostIds) refresh(hostId);
  };

  const hostIds = Object.keys(byHost).sort((a, b) => (isLocalHost(a) ? -1 : isLocalHost(b) ? 1 : a.localeCompare(b)));
  const multiHost = hostIds.some((hostId) => !isLocalHost(hostId));
  const paddlers = hostIds.flatMap((hostId) => byHost[hostId].paddlers.filter((paddler) => paddler.status !== 'archived').map((paddler) => ({ hostId, paddler })));
  const available = hostIds.flatMap((hostId) => byHost[hostId].available.map((entry) => ({ hostId, entry })));
  const errors = hostIds.flatMap((hostId) => (byHost[hostId].error ? [{ hostId, error: byHost[hostId].error! }] : []));

  return <section className="paddlers-section" aria-label="Paddlers">
    <div className="paddlers-head">
      <button type="button" className={`paddlers-toggle${collapsed ? ' collapsed' : ''}`} aria-expanded={!collapsed} onClick={toggle}>
        <span className="session-host-chevron">▾</span>
        Paddlers <span className="session-host-count">{paddlers.length}</span>
      </button>
      {proposals.length > 0 && <button
        type="button"
        className="paddlers-proposals"
        title="Review paddler proposals"
        onClick={() => openPaddlerModal('paddler-proposal', { hostId: proposals[0].hostId, proposalId: proposals[0].proposal.id })}
      >
        {proposals.length} {proposals.length === 1 ? 'proposal' : 'proposals'}
      </button>}
      <button type="button" className="paddlers-icon" title="Refresh paddlers" aria-label="Refresh paddlers" onClick={refreshAll}>↻</button>
      <button type="button" className="paddlers-icon" title="New paddler…" aria-label="New paddler" onClick={() => setModal('paddler-new')}>+</button>
    </div>
    {!collapsed && <div className="paddlers-body">
      {paddlers.length === 0 && available.length === 0 && <div className="paddlers-empty">No standing paddlers.</div>}
      {paddlers.map(({ hostId, paddler }) => <PaddlerRow key={`${hostId}/${paddler.slug}`} hostId={hostId} paddler={paddler} showHost={multiHost} />)}
      {available.length > 0 && <div className="paddlers-available">
        <div className="paddlers-subhead">Available</div>
        {available.map(({ hostId, entry }) => <AvailableRow key={`${hostId}/${entry.home}`} hostId={hostId} entry={entry} showHost={multiHost} />)}
      </div>}
      {errors.map(({ hostId, error }) => <div key={hostId} className="paddlers-error">{multiHost ? `${hostLabel(hosts, hostId)}: ` : ''}{error}</div>)}
    </div>}
  </section>;
}

function PaddlerRow({ hostId, paddler, showHost }: { hostId: string; paddler: PaddlerView; showHost: boolean }) {
  const hosts = useStore((s) => s.hosts);
  const primary = useStore((s) => railSession(s.sessions, hostId, paddler.primarySessionId));
  const focus = useStore((s) => s.focus);
  const act = useStore((s) => s.actOnPaddler);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);
  const [confirm, setConfirm] = useState<PaddlerAction | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const remote = isLocalHost(hostId) ? undefined : hostId;
  const overLimit = paddler.memoryLimit > 0 && paddler.memoryBytes > paddler.memoryLimit;

  useEffect(() => {
    if (!menu) return;
    const dismiss = () => setMenu(null);
    const onKeyDown = (event: KeyboardEvent) => { if (event.key === 'Escape') dismiss(); };
    window.addEventListener('pointerdown', dismiss);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', dismiss);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [menu]);

  const run = async (action: PaddlerAction) => {
    setMenu(null);
    setBusy(true);
    setError('');
    try {
      const result = await act(paddler.slug, action, remote);
      if (result.error) setError(result.error);
      else setConfirm(null);
    } finally {
      setBusy(false);
    }
  };
  const choose = (action: PaddlerAction) => {
    setMenu(null);
    if (CONFIRM[action]) { setError(''); setConfirm(action); } else void run(action);
  };
  const openModal = (modal: 'paddler-files' | 'paddler-history' | 'paddler-collections', file?: 'paddler' | 'memory') => {
    setMenu(null);
    openPaddlerModal(modal, { hostId, slug: paddler.slug, ...(file ? { file } : {}) });
  };

  return <div className={`paddler-row status-${paddler.status}`}>
    <div className="paddler-line">
      <span className="paddler-name" title={paddler.card || paddler.ref}>{paddler.name}</span>
      <span className={`paddler-status paddler-status-${paddler.status}`}>{paddler.status}</span>
      {showHost && <span className="session-host-badge">{hostLabel(hosts, hostId)}</span>}
      <button
        type="button"
        className="paddler-menu-btn"
        aria-label={`Actions for ${paddler.name}`}
        aria-haspopup="menu"
        disabled={busy}
        onClick={(event) => {
          const rect = event.currentTarget.getBoundingClientRect();
          const width = 190;
          const height = 300;
          setMenu(menu ? null : {
            x: Math.max(8, Math.min(rect.right - width, window.innerWidth - width - 8)),
            y: Math.max(8, Math.min(rect.bottom + 2, window.innerHeight - height - 8)),
          });
        }}
        onPointerDown={(event) => event.stopPropagation()}
      >⋯</button>
    </div>
    {paddler.card && <div className="paddler-card">{paddler.card}</div>}
    <div className="paddler-meta">
      {primary
        ? <button type="button" className="paddler-primary" title="Focus the primary session" onClick={() => focus(primary.id)}>{primary.name}</button>
        : <span className="paddler-no-primary">{paddler.primarySessionId ? paddler.primarySessionId : 'no live session'}</span>}
      <span>{relativeTime(paddler.lastActivity)}</span>
      {!paddler.links?.length && <span title="Paddler messaging links">{paddler.linkCount} {paddler.linkCount === 1 ? 'link' : 'links'}</span>}
      {!!paddler.inboxPending && <span title="Inbox messages not yet processed">{paddler.inboxPending} queued</span>}
      {!!paddler.inboxFailed && <span className="paddler-over" title="Inbox messages that could not be processed">{paddler.inboxFailed} failed</span>}
      <span className={overLimit ? 'paddler-over' : undefined} title={`MEMORY.md: ${paddler.memoryBytes} of ${paddler.memoryLimit} bytes`}>{formatBytes(paddler.memoryBytes)}/{formatBytes(paddler.memoryLimit)}</span>
    </div>
    {!!paddler.links?.length && <details className="paddler-links">
      <summary>{paddler.linkCount} {paddler.linkCount === 1 ? 'link' : 'links'}</summary>
      <ul aria-label={`Messaging links for ${paddler.name}`}>
        {paddler.links.map(({ peer, outgoing, paused }) => <li key={`${peer.host}/${peer.agent}/${!!outgoing}`}>
          {outgoing ? 'Can message' : 'Can receive from'} {addressLabel(peer)} ({addressHostLabel(hosts, peer)}){paused && ' · paused'}
        </li>)}
      </ul>
    </details>}
    {paddler.error && <div className="paddlers-error">{paddler.error}</div>}
    {busy && <div className="paddler-busy">Working…</div>}
    {confirm && CONFIRM[confirm] && <div className="paddler-confirm" role="alertdialog" aria-label={`${CONFIRM[confirm]!.label} ${paddler.name}`}>
      <p>{CONFIRM[confirm]!.text(paddler)}</p>
      <div className="paddler-confirm-acts">
        <button type="button" className="btn" disabled={busy} onClick={() => setConfirm(null)}>Cancel</button>
        <button type="button" className="btn danger" disabled={busy} onClick={() => void run(confirm)}>{CONFIRM[confirm]!.label}</button>
      </div>
    </div>}
    {error && <div className="paddlers-error">{error}</div>}
    {menu && <div
      className="session-context-menu"
      style={{ left: menu.x, top: menu.y }}
      role="menu"
      aria-label={`Actions for ${paddler.name}`}
      onPointerDown={(event) => event.stopPropagation()}
    >
      {paddler.status === 'paused'
        ? <button type="button" role="menuitem" onClick={() => void run('resume')}>Resume</button>
        : <button type="button" role="menuitem" onClick={() => void run('pause')}>Pause</button>}
      <button type="button" role="menuitem" onClick={() => void run('new_session')}>New session</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-files', 'paddler')}>Edit charter</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-files', 'memory')}>Edit memory</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-history')}>Memory history</button>
      {!remote && <button type="button" role="menuitem" onClick={() => openModal('paddler-collections')}>Collections…</button>}
      {!remote && paddler.dashboardArtifactId && <button type="button" role="menuitem" onClick={() => { setMenu(null); openDashboard(paddler.slug); }}>Dashboard</button>}
      {!remote && <button type="button" role="menuitem" onClick={() => { setMenu(null); openOrchestration({ tab: 'schedules', paddler: paddler.slug }); }}>Schedules, timers & intents…</button>}
      <button type="button" role="menuitem" className="danger" onClick={() => choose('reset_memory')}>Reset memory…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('archive')}>Archive…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('delete')}>Delete…</button>
    </div>}
  </div>;
}

function AvailableRow({ hostId, entry, showHost }: { hostId: string; entry: AvailablePaddler; showHost: boolean }) {
  const hosts = useStore((s) => s.hosts);
  const register = useStore((s) => s.registerPaddler);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  return <div className="paddler-row paddler-available">
    <div className="paddler-line">
      <span className="paddler-name" title={entry.home}>{entry.name || entry.slug}</span>
      {showHost && <span className="session-host-badge">{hostLabel(hosts, hostId)}</span>}
      <button
        type="button"
        className="paddler-register"
        disabled={busy || !!entry.error}
        onClick={() => {
          setBusy(true);
          setError('');
          void register(entry.home, isLocalHost(hostId) ? undefined : hostId)
            .then((result) => { if (result.error) setError(result.error); })
            .finally(() => setBusy(false));
        }}
      >{busy ? 'Registering…' : 'Register'}</button>
    </div>
    {entry.card && <div className="paddler-card">{entry.card}</div>}
    <div className="paddler-meta"><span className="paddler-home">{entry.home}</span></div>
    {entry.error && <div className="paddlers-error">{entry.error}</div>}
    {error && <div className="paddlers-error">{error}</div>}
  </div>;
}
