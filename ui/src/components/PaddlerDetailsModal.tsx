import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import { isLocalHost, LOCAL_HOST_ID, paddlerKey, useStore } from '../store';
import type { PaddlerAction, PaddlerDetails, TelegramAdminAction, TelegramBotStatus, TelegramInvite } from '../wire';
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
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const getDetails = useStore((s) => s.getPaddlerDetails);
  const automationByHost = useStore((s) => s.automationByHost);
  const refreshAutomation = useStore((s) => s.refreshAutomation);
  const [details, setDetails] = useState<PaddlerDetails | null>(null);
  const [loadError, setLoadError] = useState('');
  const [busy, setBusy] = useState(false);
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
  }, [slug, remote, rosterKey, getDetails]);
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
  const paddlerHost = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId;
  const paddlerNode = paddlerRefNode(paddler.ref);
  const scriptGroups = scriptsByHost(automationByHost, (job, jobHost) => jobWakesPaddler(job, jobHost, paddler.slug, paddlerHost, paddlerNode))
    .filter((group) => group.jobs.length > 0);
  const scriptCount = scriptGroups.reduce((sum, group) => sum + group.jobs.length, 0);
  const hostAccess = remote ? hosts.find((host) => host.id === remote)?.access : undefined;

  return <Shell
    title={<>{paddler.name} <span className={`paddler-status paddler-status-${paddler.status}`}>{paddler.status}</span></>}
    sub={<><code>{paddler.ref}</code> · {hostLabel(hosts, hostId)}</>}
    onClose={close}
  >
    <div className="paddler-details">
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

      <section aria-label="Sessions">
        <h3>Sessions <span className="count">{paddler.sessionIds.length}</span></h3>
        {paddler.sessionIds.length === 0 && <div className="paddlers-empty">No live session.</div>}
        <ul className="paddler-details-list">
          {paddler.sessionIds.map((id) => {
            const session = railSession(sessions, hostId, id);
            return <li key={id}>
              {session
                ? <button type="button" className="orch-link" onClick={() => focusSession(session.id)}>{session.name}</button>
                : <code>{id}</code>}
              {id === paddler.primarySessionId && <span className="paddler-tag">primary</span>}
            </li>;
          })}
        </ul>
      </section>

      {threads.length > 0 && <section aria-label="Threads">
        <h3>Threads <span className="count">{threads.length}</span></h3>
        <ul className="paddler-details-list">
          {threads.map((thread) => {
            const session = thread.live ? railSession(sessions, hostId, thread.sessionId) : undefined;
            return <li key={thread.thread}>
              <code title={thread.thread}>{thread.thread}</code>
              {session
                ? <button type="button" className="orch-link" onClick={() => focusSession(session.id)}>{session.name}</button>
                : <span className="paddler-faint">{thread.live ? thread.sessionId : 'closed'}</span>}
              <span className="paddler-faint">{relativeTime(thread.lastActiveAt)}</span>
            </li>;
          })}
        </ul>
      </section>}

      <section aria-label="Inbox">
        <h3>Inbox
          {!!paddler.inboxPending && <span className="count">{paddler.inboxPending} queued</span>}
          {!!paddler.inboxFailed && <span className="count paddler-over">{paddler.inboxFailed} failed</span>}
        </h3>
        {loadError && <div className="paddlers-error">{loadError}</div>}
        {!details && !loadError && <div className="paddlers-empty">Loading…</div>}
        {details && inbox.length === 0 && <div className="paddlers-empty">Nothing received recently.</div>}
        <ul className="paddler-details-list paddler-inbox">
          {inbox.map((item) => <li key={item.id}>
            <span className={`paddler-inbox-state paddler-inbox-${item.state}`}>{item.claimed ? 'delivering' : item.state}</span>
            <span className="paddler-inbox-summary" title={`${item.kind} · ${item.lane}`}>{item.summary}</span>
            <span className="paddler-faint">
              {relativeTime(item.createdAt)}
              {(item.attempts ?? 0) > 1 && ` · ${item.attempts} attempts`}
              {item.retryAt && ` · retry ${relativeTime(item.retryAt)}`}
            </span>
          </li>)}
        </ul>
      </section>

      <section aria-label="Scheduled scripts">
        <h3>Scheduled scripts <span className="count">{scriptCount}</span></h3>
        {scriptCount === 0 && <div className="paddlers-empty">No registered script wakes this paddler.</div>}
        {scriptGroups.map((group) => <div key={group.hostId} className="rows automation-rows">
          {group.hostId !== paddlerHost && <div className="orch-group">On {hostLabel(hosts, group.hostId)}</div>}
          <ScriptJobRows hostId={group.hostId} jobs={group.jobs} />
        </div>)}
      </section>

      {(!hostAccess || hostAccess === 'admin') && <TelegramSection key={paddlerKey(hostId, slug)} slug={slug} hostId={remote} />}

      <section aria-label="Links">
        <h3>Links <span className="count">{paddler.linkCount}</span></h3>
        {!paddler.links?.length && <div className="paddlers-empty">{paddler.linkCount ? 'Link peers are not listed by this host.' : 'No messaging links.'}</div>}
        {!!paddler.links?.length && <ul className="paddler-details-list" aria-label={`Messaging links for ${paddler.name}`}>
          {paddler.links.map(({ peer, outgoing, paused }) => <li key={`${peer.host}/${peer.agent}/${!!outgoing}`}>
            {outgoing ? 'Can message' : 'Can receive from'} {addressLabel(peer)} ({addressHostLabel(hosts, peer)}){paused && ' · paused'}
          </li>)}
        </ul>}
      </section>
    </div>
  </Shell>;
}

function TelegramSection({ slug, hostId }: { slug: string; hostId?: string }) {
  const request = useStore((s) => s.requestTelegramAdmin);
  const [bot, setBot] = useState<TelegramBotStatus | null | undefined>();
  const [pending, setPending] = useState<TelegramAdminAction['action'] | null>('status');
  const [error, setError] = useState('');
  const [invite, setInvite] = useState<TelegramInvite>();
  const [copiedLink, setCopiedLink] = useState<string>();

  const run = useCallback(async (action: TelegramAdminAction, signal?: AbortSignal) => {
    setPending(action.action);
    setError('');
    if (action.action === 'invite') {
      setInvite(undefined);
      setCopiedLink(undefined);
    }
    try {
      const result = await request(slug, action, hostId, signal);
      if (signal?.aborted) return;
      const next = result.bots.find((item) => item.paddler === slug);
      setBot(next ?? null);
      if (!next || action.action === 'invite') {
        setInvite(result.invite);
        setCopiedLink(undefined);
      }
    } catch (err) {
      if (!signal?.aborted) setError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!signal?.aborted) setPending(null);
    }
  }, [request, slug, hostId]);

  useEffect(() => {
    const controller = new AbortController();
    void run({ action: 'status' }, controller.signal);
    return () => controller.abort();
  }, [run]);

  const connect = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = event.currentTarget;
    const botToken = String(new FormData(form).get('botToken') ?? '').trim();
    form.reset();
    if (botToken) void run({ action: 'connect', botToken });
    else setError('Enter your BotFather token.');
  };
  const createInvite = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const person = String(new FormData(event.currentTarget).get('person') ?? '').trim() || 'owner';
    void run({ action: 'invite', person });
  };
  const copy = async (link: string) => {
    try {
      await navigator.clipboard.writeText(link);
      setCopiedLink(link);
    } catch {
      setError('Could not copy the invite. Select the link and copy it manually.');
    }
  };

  const busy = pending !== null;
  return <section aria-label="Telegram" aria-busy={busy}>
    <h3>Telegram</h3>
    {error && <div className="paddlers-error" role="alert">{error}</div>}
    {pending === 'status' && <div className="paddlers-empty" role="status">Loading Telegram status…</div>}
    {pending && pending !== 'status' && <div className="paddlers-empty" role="status">Updating Telegram…</div>}
    {bot === null && <>
      <div className="paddlers-empty">No Telegram bot connected.</div>
      <form className="paddler-form" onSubmit={connect}>
        <label>BotFather token<input type="password" name="botToken" autoComplete="new-password" spellCheck={false} required disabled={busy} /></label>
        <div className="paddler-details-acts"><button type="submit" className="btn" disabled={busy}>Connect bot</button></div>
      </form>
    </>}
    {bot && <>
      <p className="paddler-details-card">Connected as <strong>@{bot.username}</strong> · {bot.topics ? 'Topics enabled' : 'Topics disabled'}</p>
      <form className="paddler-form" onSubmit={createInvite}>
        <label>Person handle<input name="person" autoComplete="off" spellCheck={false} placeholder="owner" disabled={busy} /></label>
        <p className="paddler-details-card">Leave blank for the owner, or enter the handle of someone already granted access to this paddler.</p>
        <div className="paddler-details-acts"><button type="submit" className="btn" disabled={busy}>Create invite</button></div>
        {invite && <>
          <label>Telegram invite link<input readOnly value={invite.link} onFocus={(event) => event.currentTarget.select()} /></label>
          <p className="paddler-details-card">One-time link · Expires {new Date(invite.expiresAt).toLocaleString()}</p>
          <div className="paddler-details-acts">
            <button type="button" className="btn" disabled={busy} onClick={() => void copy(invite.link)}>Copy invite link</button>
            {copiedLink === invite.link && <span role="status">Copied</span>}
          </div>
        </>}
      </form>
      {bot.links.length === 0
        ? <div className="paddlers-empty">No Telegram accounts linked.</div>
        : <ul className="paddler-details-list" aria-label="Linked Telegram accounts">
          {bot.links.map(({ person, telegramName }) => <li key={person}>
            <span>{person}{telegramName && ` · ${telegramName}`}</span>
            <button type="button" className="btn" aria-label={`Unlink ${person}`} disabled={busy} onClick={() => void run({ action: 'unlink', person })}>Unlink</button>
          </li>)}
        </ul>}
    </>}
    <div className="paddler-details-acts">
      <button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'status' })}>Refresh status</button>
      {bot && <button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'disconnect' })}>Disconnect bot</button>}
    </div>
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
