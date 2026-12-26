import { useEffect, useMemo, useState, type CSSProperties, type DragEvent } from 'react';
import { hostSession, isLocalHost, paddlerColors, paddlerKey, useStore } from '../store';
import type { AvailablePaddler, PaddlerAction, PaddlerView } from '../wire';
import { readableHosts } from '../messaging';
import { openDashboard } from '../artifacts';
import { quickSendKey, quickSendTargets } from '../quickSend';

const COLLAPSED_KEY = 'tandem.paddlersCollapsed';
// Drag data type for reordering paddler rows; other drop targets ignore it.
const DRAG_TYPE = 'application/x-tandem-paddler';

type PaddlerDrop = { slug: string; after: boolean };

function dropSide(event: DragEvent<HTMLElement>): boolean {
  const bounds = event.currentTarget.getBoundingClientRect();
  return event.clientY > bounds.top + bounds.height / 2;
}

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

// Sent, after the user can edit it, to a paddler with no pinned dashboard.
export const DASHBOARD_REQUEST = `Propose a dashboard for yourself. You don't have one pinned yet.

1. Look at your collections and your charter, and decide what I would most want to see at a glance about your work.
2. Read the tandem-artifacts artifact_docs on dashboards and build a self-contained page that reads your collections live through the dashboard/v1 bridge. Don't bake collection values into the HTML.
3. Publish it, and pin it with tandem-paddlers dashboard_set.
4. Reply with what it shows, why you chose that, and anything you'd add to your collections to make it more useful.`;

function collapsedKey(hostId: string): string {
  return isLocalHost(hostId) ? COLLAPSED_KEY : `${COLLAPSED_KEY}:${hostId}`;
}

function readCollapsed(hostId: string): boolean {
  try { return localStorage.getItem(collapsedKey(hostId)) === '1'; } catch { return false; }
}

// One host's standing paddlers, under that host's header in the sessions rail.
// A remote host's list appears once it has anything to show.
export function PaddlersSection({ hostId }: { hostId: string }) {
  const list = useStore((s) => s.paddlersByHost[hostId]);
  const readable = useStore((s) => isLocalHost(hostId) || readableHosts(s.hosts).some((host) => host.id === hostId));
  const conn = useStore((s) => s.conn);
  const refresh = useStore((s) => s.refreshPaddlers);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const reorderPaddler = useStore((s) => s.reorderPaddler);
  const showToast = useStore((s) => s.showToast);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const colors = useMemo(() => paddlerColors(paddlersByHost), [paddlersByHost]);
  const [collapsed, setCollapsed] = useState(() => readCollapsed(hostId));
  const [dragged, setDragged] = useState<string | null>(null);
  const [drop, setDrop] = useState<PaddlerDrop | null>(null);
  const remote = isLocalHost(hostId) ? undefined : hostId;

  // The local list arrives on connect and with each local broadcast; remote
  // hosts only answer when asked.
  useEffect(() => {
    if (conn === 'connected' && remote && readable) refresh(remote);
  }, [conn, remote, readable, refresh]);

  const paddlers = list?.paddlers.filter((paddler) => paddler.status !== 'archived') ?? [];
  const available = list?.available ?? [];
  const proposals = list?.proposals ?? [];
  if (remote && !paddlers.length && !available.length && !proposals.length && !list?.error) return null;

  // A drop beside the dragged row, or onto the side of a neighbor that
  // already touches it, leaves the order as it is.
  const effectiveDrop = (target: PaddlerDrop): PaddlerDrop | null => {
    if (!dragged || target.slug === dragged) return null;
    const from = paddlers.findIndex((paddler) => paddler.slug === dragged);
    const to = paddlers.findIndex((paddler) => paddler.slug === target.slug);
    if (from < 0 || to < 0 || (target.after ? to + 1 : to - 1) === from) return null;
    return target;
  };
  const endDrag = () => { setDragged(null); setDrop(null); };
  const dropOn = (target: PaddlerDrop) => {
    const move = effectiveDrop(target);
    const slug = dragged;
    endDrag();
    if (!move || !slug) return;
    void reorderPaddler(slug, move.slug, move.after, hostId).then((result) => {
      if (result.error) showToast(`Couldn't move paddler: ${result.error}`);
    });
  };

  const toggle = () => setCollapsed((prev) => {
    const next = !prev;
    try { localStorage.setItem(collapsedKey(hostId), next ? '1' : '0'); } catch { /* storage unavailable */ }
    return next;
  });

  return <section className="paddlers-section" aria-label="Paddlers">
    <div className="rail-subhead">
      <button type="button" className={`rail-subhead-toggle${collapsed ? ' collapsed' : ''}`} aria-expanded={!collapsed} onClick={toggle}>
        <span className="session-host-chevron">▾</span>
        Paddlers <span className="session-host-count">{paddlers.length}</span>
      </button>
      {proposals.length > 0 && <button
        type="button"
        className="paddlers-proposals"
        title="Review paddler proposals"
        onClick={() => openPaddlerModal('paddler-proposal', { hostId, proposalId: proposals[0].id })}
      >
        {proposals.length} {proposals.length === 1 ? 'proposal' : 'proposals'}
      </button>}
      <button type="button" className="paddlers-icon" title="Refresh paddlers" aria-label="Refresh paddlers" onClick={() => refresh(remote)}>↻</button>
      <button type="button" className="paddlers-icon" title="New paddler…" aria-label="New paddler" onClick={() => openPaddlerModal('paddler-new', { hostId })}>+</button>
    </div>
    {!collapsed && <div className="paddlers-body">
      {paddlers.length === 0 && available.length === 0 && <div className="paddlers-empty">No standing paddlers.</div>}
      {paddlers.map((paddler) => <PaddlerRow
        key={paddler.slug}
        hostId={hostId}
        paddler={paddler}
        color={colors.get(paddlerKey(hostId, paddler.slug))}
        dragging={dragged === paddler.slug}
        dropSide={drop?.slug === paddler.slug ? (drop.after ? 'after' : 'before') : undefined}
        onDragStart={() => setDragged(paddler.slug)}
        onDragOver={(after) => {
          const next = effectiveDrop({ slug: paddler.slug, after });
          if (next?.slug !== drop?.slug || next?.after !== drop?.after) setDrop(next);
        }}
        onDrop={(after) => dropOn({ slug: paddler.slug, after })}
        onDragEnd={endDrag}
      />)}
      {available.length > 0 && <div className="paddlers-available">
        <div className="paddlers-subhead">Available</div>
        {available.map((entry) => <AvailableRow key={entry.home} hostId={hostId} entry={entry} />)}
      </div>}
      {list?.error && <div className="paddlers-error">{list.error}</div>}
    </div>}
  </section>;
}

interface PaddlerRowProps {
  hostId: string;
  paddler: PaddlerView;
  color?: string;
  dragging: boolean;
  dropSide?: 'before' | 'after';
  onDragStart: () => void;
  onDragOver: (after: boolean) => void;
  onDrop: (after: boolean) => void;
  onDragEnd: () => void;
}

function PaddlerRow({ hostId, paddler, color, dragging, dropSide: side, onDragStart, onDragOver, onDrop, onDragEnd }: PaddlerRowProps) {
  const act = useStore((s) => s.actOnPaddler);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const openSpawnForPaddler = useStore((s) => s.openSpawnForPaddler);
  const quickSend = useStore((s) => s.quickSend);
  const showToast = useStore((s) => s.showToast);
  // Pulses like a working session while any of its sessions is working.
  const working = useStore((s) => paddler.sessionIds.some((id) => hostSession(s.sessions, hostId, id)?.status === 'working'));
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);
  const [confirm, setConfirm] = useState<PaddlerAction | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  // The editable prompt asking the paddler to propose a dashboard, while offered.
  const [dashboardRequest, setDashboardRequest] = useState<string | null>(null);
  const remote = isLocalHost(hostId) ? undefined : hostId;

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
  const requestDashboard = async (text: string) => {
    const { hosts, paddlersByHost } = useStore.getState();
    const targetKey = quickSendKey(hostId, paddler.slug);
    const target = quickSendTargets(hosts, paddlersByHost).find((candidate) => candidate.key === targetKey);
    if (!target) {
      setError(`${paddler.name} can't receive messages right now.`);
      return;
    }
    setBusy(true);
    setError('');
    try {
      const result = await quickSend(target, text);
      if (result.error) {
        setError(result.error);
        return;
      }
      setDashboardRequest(null);
      showToast(`Asked ${paddler.name} to propose a dashboard`);
    } finally {
      setBusy(false);
    }
  };
  const openModal = (modal: 'paddler-rename' | 'paddler-files' | 'paddler-history' | 'paddler-collections', file?: 'paddler' | 'memory') => {
    setMenu(null);
    openPaddlerModal(modal, { hostId, slug: paddler.slug, ...(file ? { file } : {}) });
  };

  return <div
    className={`paddler-row status-${paddler.status}${dragging ? ' dragging' : ''}${side ? ` drop-${side}` : ''}`}
    draggable={!menu && !confirm && dashboardRequest === null}
    onDragStart={(event) => {
      event.dataTransfer.effectAllowed = 'move';
      event.dataTransfer.setData(DRAG_TYPE, paddler.slug);
      onDragStart();
    }}
    onDragOver={(event) => {
      if (!event.dataTransfer.types.includes(DRAG_TYPE)) return;
      event.preventDefault();
      event.dataTransfer.dropEffect = 'move';
      onDragOver(dropSide(event));
    }}
    onDrop={(event) => {
      if (!event.dataTransfer.types.includes(DRAG_TYPE)) return;
      event.preventDefault();
      onDrop(dropSide(event));
    }}
    onDragEnd={onDragEnd}
  >
    <div className="paddler-line">
      <button
        type="button"
        className="paddler-open"
        title={paddler.card || paddler.ref}
        onClick={() => openPaddlerModal('paddler-details', { hostId, slug: paddler.slug })}
      >
        <span
          className={`paddler-dot paddler-dot-${paddler.status}${working ? ' working' : ''}`}
          style={color ? ({ '--paddler-color': color } as CSSProperties) : undefined}
          role="img"
          aria-label={working ? `${paddler.status}, working` : paddler.status}
        />
        <span className="paddler-name">{paddler.name}</span>
        {!!paddler.inboxPending && <span className="paddler-badge" title="Inbox messages not yet processed">{paddler.inboxPending} queued</span>}
        {!!paddler.inboxFailed && <span className="paddler-badge paddler-over" title="Inbox messages that could not be processed">{paddler.inboxFailed} failed</span>}
      </button>
      {paddler.dashboardArtifactId && <button
        type="button"
        className="paddlers-icon paddler-dashboard-btn"
        title={`Open ${paddler.name}'s dashboard`}
        aria-label={`Open ${paddler.name}'s dashboard`}
        onClick={() => openDashboard(paddler.slug, remote)}
      >
        <svg viewBox="0 0 16 16" aria-hidden="true">
          <path d="M2 2h5v7H2zM9 2h5v4H9zM9 8h5v6H9zM2 11h5v3H2z" />
        </svg>
      </button>}
      <button
        type="button"
        className="paddler-menu-btn"
        aria-label={`Actions for ${paddler.name}`}
        aria-haspopup="menu"
        disabled={busy}
        onClick={(event) => {
          const rect = event.currentTarget.getBoundingClientRect();
          const width = 190;
          const height = 330;
          setMenu(menu ? null : {
            x: Math.max(8, Math.min(rect.right - width, window.innerWidth - width - 8)),
            y: Math.max(8, Math.min(rect.bottom + 2, window.innerHeight - height - 8)),
          });
        }}
        onPointerDown={(event) => event.stopPropagation()}
      >⋯</button>
    </div>
    {paddler.error && <div className="paddlers-error">{paddler.error}</div>}
    {busy && <div className="paddler-busy">Working…</div>}
    {confirm && CONFIRM[confirm] && <div className="paddler-confirm" role="alertdialog" aria-label={`${CONFIRM[confirm]!.label} ${paddler.name}`}>
      <p>{CONFIRM[confirm]!.text(paddler)}</p>
      <div className="paddler-confirm-acts">
        <button type="button" className="btn" disabled={busy} onClick={() => setConfirm(null)}>Cancel</button>
        <button type="button" className="btn danger" disabled={busy} onClick={() => void run(confirm)}>{CONFIRM[confirm]!.label}</button>
      </div>
    </div>}
    {dashboardRequest !== null && <div className="paddler-confirm paddler-dashboard-request" role="dialog" aria-label={`Ask ${paddler.name} for a dashboard`}>
      <p>
        {paddler.name} has no dashboard. Send it this message to propose one?
        {paddler.status === 'paused' && ' It is paused, so the message waits until you resume it.'}
      </p>
      <textarea
        aria-label="Dashboard request"
        rows={7}
        value={dashboardRequest}
        disabled={busy}
        onChange={(event) => setDashboardRequest(event.target.value)}
      />
      <div className="paddler-confirm-acts">
        <button type="button" className="btn" disabled={busy} onClick={() => { setDashboardRequest(null); setError(''); }}>Cancel</button>
        <button type="button" className="btn primary" disabled={busy || !dashboardRequest.trim()} onClick={() => void requestDashboard(dashboardRequest.trim())}>Send</button>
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
      <button type="button" role="menuitem" onClick={() => { setMenu(null); openSpawnForPaddler(hostId, paddler.slug); }}>New session…</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-rename')}>Rename…</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-files', 'paddler')}>Edit charter</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-files', 'memory')}>Edit memory</button>
      <button type="button" role="menuitem" onClick={() => openModal('paddler-history')}>Memory history</button>
      {!remote && <button type="button" role="menuitem" onClick={() => openModal('paddler-collections')}>Collections…</button>}
      {paddler.dashboardArtifactId
        ? <button type="button" role="menuitem" onClick={() => { setMenu(null); openDashboard(paddler.slug, remote); }}>Dashboard</button>
        : <button
          type="button"
          role="menuitem"
          className="paddler-menu-muted"
          title={`${paddler.name} has not pinned a dashboard. Ask it to propose one.`}
          onClick={() => { setMenu(null); setError(''); setDashboardRequest(DASHBOARD_REQUEST); }}
        >Dashboard (none pinned)…</button>}
      {!remote && <button type="button" role="menuitem" onClick={() => { setMenu(null); openOrchestration({ tab: 'schedules', paddler: paddler.slug }); }}>Schedules, timers & intents…</button>}
      <button type="button" role="menuitem" className="danger" onClick={() => choose('reset_memory')}>Reset memory…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('archive')}>Archive…</button>
      <button type="button" role="menuitem" className="danger" onClick={() => choose('delete')}>Delete…</button>
    </div>}
  </div>;
}

function AvailableRow({ hostId, entry }: { hostId: string; entry: AvailablePaddler }) {
  const register = useStore((s) => s.registerPaddler);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  return <div className="paddler-row paddler-available">
    <div className="paddler-line">
      <span className="paddler-name" title={entry.card ? `${entry.card}\n${entry.home}` : entry.home}>{entry.name || entry.slug}</span>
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
    {entry.error && <div className="paddlers-error">{entry.error}</div>}
    {error && <div className="paddlers-error">{error}</div>}
  </div>;
}
