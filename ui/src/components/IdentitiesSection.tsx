import { useEffect, useState } from 'react';
import { allIdentityProposals, isLocalHost, useStore } from '../store';
import type { AvailableIdentity, IdentityAction, IdentityView } from '../wire';
import { readableHosts } from '../messaging';
import { formatBytes, hostLabel, railSession, relativeTime } from '../identities';

const COLLAPSED_KEY = 'tandem.identitiesCollapsed';

// Actions that change or discard state ask first.
const CONFIRM: Partial<Record<IdentityAction, { label: string; text: (identity: IdentityView) => string }>> = {
  reset_memory: {
    label: 'Reset memory',
    text: (identity) => `Reset ${identity.name}'s MEMORY.md to empty? The current contents stay in the home repo's git history.`,
  },
  archive: {
    label: 'Archive',
    text: (identity) => `Archive ${identity.name}? Its live sessions close (worktrees are kept), its unfinished inbox messages are discarded, and its links on this host are revoked. Its files stay on disk so it can be registered again.`,
  },
  delete: {
    label: 'Delete',
    text: (identity) => `Delete ${identity.name}? Its sessions close, its unfinished inbox messages are discarded, its links on this host are revoked, and its home directory ${identity.home} is removed in a commit (recoverable from git history).`,
  },
};

function readCollapsed(): boolean {
  try { return localStorage.getItem(COLLAPSED_KEY) === '1'; } catch { return false; }
}

// Standing identities on every reachable host, at the top of the sessions rail.
export function IdentitiesSection() {
  const byHost = useStore((s) => s.identitiesByHost);
  const hosts = useStore((s) => s.hosts);
  const conn = useStore((s) => s.conn);
  const refresh = useStore((s) => s.refreshIdentities);
  const setModal = useStore((s) => s.setModal);
  const openIdentityModal = useStore((s) => s.openIdentityModal);
  const proposals = useStore(allIdentityProposals);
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
  const identities = hostIds.flatMap((hostId) => byHost[hostId].identities.filter((identity) => identity.status !== 'archived').map((identity) => ({ hostId, identity })));
  const available = hostIds.flatMap((hostId) => byHost[hostId].available.map((entry) => ({ hostId, entry })));
  const errors = hostIds.flatMap((hostId) => (byHost[hostId].error ? [{ hostId, error: byHost[hostId].error! }] : []));

  return <section className="identities-section" aria-label="Identities">
    <div className="identities-head">
      <button type="button" className={`identities-toggle${collapsed ? ' collapsed' : ''}`} aria-expanded={!collapsed} onClick={toggle}>
        <span className="session-host-chevron">▾</span>
        Identities <span className="session-host-count">{identities.length}</span>
      </button>
      {proposals.length > 0 && <button
        type="button"
        className="identities-proposals"
        title="Review identity proposals"
        onClick={() => openIdentityModal('identity-proposal', { hostId: proposals[0].hostId, proposalId: proposals[0].proposal.id })}
      >
        {proposals.length} {proposals.length === 1 ? 'proposal' : 'proposals'}
      </button>}
      <button type="button" className="identities-icon" title="Refresh identities" aria-label="Refresh identities" onClick={refreshAll}>↻</button>
      <button type="button" className="identities-icon" title="New identity…" aria-label="New identity" onClick={() => setModal('identity-new')}>+</button>
    </div>
    {!collapsed && <div className="identities-body">
      {identities.length === 0 && available.length === 0 && <div className="identities-empty">No standing identities.</div>}
      {identities.map(({ hostId, identity }) => <IdentityRow key={`${hostId}/${identity.slug}`} hostId={hostId} identity={identity} showHost={multiHost} />)}
      {available.length > 0 && <div className="identities-available">
        <div className="identities-subhead">Available</div>
        {available.map(({ hostId, entry }) => <AvailableRow key={`${hostId}/${entry.home}`} hostId={hostId} entry={entry} showHost={multiHost} />)}
      </div>}
      {errors.map(({ hostId, error }) => <div key={hostId} className="identities-error">{multiHost ? `${hostLabel(hosts, hostId)}: ` : ''}{error}</div>)}
    </div>}
  </section>;
}

function IdentityRow({ hostId, identity, showHost }: { hostId: string; identity: IdentityView; showHost: boolean }) {
  const hosts = useStore((s) => s.hosts);
  const primary = useStore((s) => railSession(s.sessions, hostId, identity.primarySessionId));
  const focus = useStore((s) => s.focus);
  const act = useStore((s) => s.actOnIdentity);
  const openIdentityModal = useStore((s) => s.openIdentityModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);
  const [confirm, setConfirm] = useState<IdentityAction | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const remote = isLocalHost(hostId) ? undefined : hostId;
  const overLimit = identity.memoryLimit > 0 && identity.memoryBytes > identity.memoryLimit;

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

  const run = async (action: IdentityAction) => {
    setMenu(null);
    setBusy(true);
    setError('');
    try {
      const result = await act(identity.slug, action, remote);
      if (result.error) setError(result.error);
      else setConfirm(null);
    } finally {
      setBusy(false);
    }
  };
  const choose = (action: IdentityAction) => {
    setMenu(null);
    if (CONFIRM[action]) { setError(''); setConfirm(action); } else void run(action);
  };
  const openModal = (modal: 'identity-files' | 'identity-history', file?: 'identity' | 'memory') => {
    setMenu(null);
    openIdentityModal(modal, { hostId, slug: identity.slug, ...(file ? { file } : {}) });
  };

  return <div className={`identity-row status-${identity.status}`}>
    <div className="identity-line">
      <span className="identity-name" title={identity.card || identity.ref}>{identity.name}</span>
      <span className={`identity-status identity-status-${identity.status}`}>{identity.status}</span>
      {showHost && <span className="session-host-badge">{hostLabel(hosts, hostId)}</span>}
      <button
        type="button"
        className="identity-menu-btn"
        aria-label={`Actions for ${identity.name}`}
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
    {identity.card && <div className="identity-card">{identity.card}</div>}
    <div className="identity-meta">
      {primary
        ? <button type="button" className="identity-primary" title="Focus the primary session" onClick={() => focus(primary.id)}>{primary.name}</button>
        : <span className="identity-no-primary">{identity.primarySessionId ? identity.primarySessionId : 'no live session'}</span>}
      <span>{relativeTime(identity.lastActivity)}</span>
      <span title="Messaging links">{identity.linkCount} {identity.linkCount === 1 ? 'link' : 'links'}</span>
      {!!identity.inboxPending && <span title="Inbox messages not yet processed">{identity.inboxPending} queued</span>}
      {!!identity.inboxFailed && <span className="identity-over" title="Inbox messages that could not be processed">{identity.inboxFailed} failed</span>}
      <span className={overLimit ? 'identity-over' : undefined} title={`MEMORY.md: ${identity.memoryBytes} of ${identity.memoryLimit} bytes`}>{formatBytes(identity.memoryBytes)}/{formatBytes(identity.memoryLimit)}</span>
    </div>
    {identity.error && <div className="identities-error">{identity.error}</div>}
    {busy && <div className="identity-busy">Working…</div>}
    {confirm && CONFIRM[confirm] && <div className="identity-confirm" role="alertdialog" aria-label={`${CONFIRM[confirm]!.label} ${identity.name}`}>
      <p>{CONFIRM[confirm]!.text(identity)}</p>
      <div className="identity-confirm-acts">
        <button type="button" className="btn" disabled={busy} onClick={() => setConfirm(null)}>Cancel</button>
        <button type="button" className="btn danger" disabled={busy} onClick={() => void run(confirm)}>{CONFIRM[confirm]!.label}</button>
      </div>
    </div>}
    {error && <div className="identities-error">{error}</div>}
    {menu && <div
      className="session-context-menu"
      style={{ left: menu.x, top: menu.y }}
      role="menu"
      aria-label={`Actions for ${identity.name}`}
      onPointerDown={(event) => event.stopPropagation()}
    >
      {identity.status === 'paused'
        ? <button type="button" role="menuitem" onClick={() => void run('resume')}>Resume</button>
        : <button type="button" role="menuitem" onClick={() => void run('pause')}>Pause</button>}
      <button type="button" role="menuitem" onClick={() => void run('new_session')}>New session</button>
      <button type="button" role="menuitem" onClick={() => openModal('identity-files', 'identity')}>Edit charter</button>
      <button type="button" role="menuitem" onClick={() => openModal('identity-files', 'memory')}>Edit memory</button>
      <button type="button" role="menuitem" onClick={() => openModal('identity-history')}>Memory history</button>
      {!remote && <button type="button" role="menuitem" onClick={() => { setMenu(null); openOrchestration({ tab: 'schedules', identity: identity.slug }); }}>Schedules, timers & intents…</button>}
      <button type="button" role="menuitem" className="danger" onClick={() => choose('reset_memory')}>Reset memory…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('archive')}>Archive…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('delete')}>Delete…</button>
    </div>}
  </div>;
}

function AvailableRow({ hostId, entry, showHost }: { hostId: string; entry: AvailableIdentity; showHost: boolean }) {
  const hosts = useStore((s) => s.hosts);
  const register = useStore((s) => s.registerIdentity);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  return <div className="identity-row identity-available">
    <div className="identity-line">
      <span className="identity-name" title={entry.home}>{entry.name || entry.slug}</span>
      {showHost && <span className="session-host-badge">{hostLabel(hosts, hostId)}</span>}
      <button
        type="button"
        className="identity-register"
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
    {entry.card && <div className="identity-card">{entry.card}</div>}
    <div className="identity-meta"><span className="identity-home">{entry.home}</span></div>
    {entry.error && <div className="identities-error">{entry.error}</div>}
    {error && <div className="identities-error">{error}</div>}
  </div>;
}
