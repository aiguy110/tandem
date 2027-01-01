import { useCallback, useEffect, useId, useRef, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import { isLocalHost, LOCAL_HOST_ID, paddlerKey, useStore } from '../store';
import type { DashboardAccess, DashboardAccessAction, DashboardLevel, PaddlerAction, PaddlerDetails, PeopleAdminAction, PersonInfo, SessionStatus, TelegramAdminAction, TelegramBotStatus, TelegramInvite } from '../wire';
import { addressHostLabel, addressLabel } from '../messaging';
import { formatBytes, hostLabel, paddlerRepo, railSession, relativeTime } from '../paddlers';
import { openDashboard } from '../artifacts';
import { findProfile } from './launchSettings';
import { InviteSection } from './Invites';
import { PaddlerSettingsForm } from './PaddlerSettings';
import { SecretInput } from './SecretInput';
import { jobWakesPaddler, paddlerRefNode, ScriptJobRows, scriptsByHost } from './ScriptJobs';

// A blocked session is mid-turn, waiting for an approval or answer.
const TURN_LABELS: Record<SessionStatus, string> = { working: 'Running', blocked: 'Waiting for you', idle: 'Not running', error: 'Error' };

type DetailsTab = 'overview' | 'settings' | 'inbox' | 'automation' | 'access' | 'people';

// Everything the compact rail row leaves out, one tab per concern. Archive,
// delete and memory reset stay in the row's ⋯ menu.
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
  const openSpawnForPaddler = useStore((s) => s.openSpawnForPaddler);
  const profiles = useStore((s) => s.profilesByHost[hostId]?.profiles);
  const refreshProfiles = useStore((s) => s.refreshProfiles);
  const [tab, setTab] = useState<DetailsTab>('overview');
  // A tab's panel mounts on its first visit, then stays, so switching tabs
  // keeps unsaved settings and one-time invite links.
  const [visited, setVisited] = useState<DetailsTab[]>(['overview']);
  const [details, setDetails] = useState<PaddlerDetails | null>(null);
  const [loadError, setLoadError] = useState('');
  const [busy, setBusy] = useState(false);
  // Bumped after a change the roster does not reflect (a revoked file grant).
  const [reloads, setReloads] = useState(0);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const remote = isLocalHost(hostId) ? undefined : hostId;

  // Reload whenever the roster says the inbox or sessions moved, or one of
  // the sessions starts or ends a turn (an inbox item reached it).
  const rosterKey = paddler ? [paddler.status, paddler.inboxPending ?? 0, paddler.inboxFailed ?? 0, paddler.lastActivity ?? '',
    paddler.sessionIds.map((id) => `${id}:${railSession(sessions, hostId, id)?.status ?? ''}`).join(',')].join('|') : '';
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

  // Names the launch profile, which paddler.md may hold by id.
  useEffect(() => { refreshProfiles(hostId); }, [hostId, refreshProfiles]);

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
    ['Session policy', paddler.sessionPolicy],
    ['Starts with', findProfile(profiles ?? [], paddler.profile)?.name ?? paddler.profile ?? 'Last profile used in the repo'],
    ['Default repo', <code key="repo">{paddlerRepo(paddler)}</code>],
    ...(paddler.workspaces.length ? [['Workspaces', paddler.workspaces.map((dir) => <code key={dir}>{dir}</code>)] as [string, ReactNode]] : []),
    ['Memory', <span key="memory" className={overLimit ? 'paddler-over' : undefined} title={`MEMORY.md: ${paddler.memoryBytes} of ${paddler.memoryLimit} bytes`}>{formatBytes(paddler.memoryBytes)} of {formatBytes(paddler.memoryLimit)}</span>],
    ['Created', relativeTime(paddler.createdAt)],
    ['Last activity', relativeTime(paddler.lastActivity)],
  ];
  const inbox = details?.inbox ?? [];
  const threads = details?.threads ?? [];
  const fileGrants = details?.fileGrants ?? [];
  const lastMessages = details?.lastMessages;
  // Newest conversation first, so the preview shows the ones in use.
  const messageTime = (id: string) => Date.parse(lastMessages?.[id] ?? '') || 0;
  const sessionIds = [...paddler.sessionIds].sort((a, b) => messageTime(b) - messageTime(a));
  const paddlerHost = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId;
  const paddlerNode = paddlerRefNode(paddler.ref);
  const scriptGroups = scriptsByHost(automationByHost, (job, jobHost) => jobWakesPaddler(job, jobHost, paddler.slug, paddlerHost, paddlerNode))
    .filter((group) => group.jobs.length > 0);
  const scriptCount = scriptGroups.reduce((sum, group) => sum + group.jobs.length, 0);
  const links = paddler.links ?? [];
  const hostAccess = remote ? hosts.find((host) => host.id === remote)?.access : undefined;

  const tabs: { id: DetailsTab; label: string; badge?: ReactNode; panel: ReactNode }[] = [
    { id: 'overview', label: 'Overview', panel: <>
      {paddler.card && <p className="paddler-details-card">{paddler.card}</p>}
      <div className="paddler-details-acts">
        <button type="button" className="btn primary" onClick={() => openSpawnForPaddler(hostId, slug)}>New session…</button>
        {paddler.status === 'paused'
          ? <button type="button" className="btn" disabled={busy} onClick={() => void run('resume')}>Resume</button>
          : <button type="button" className="btn" disabled={busy} onClick={() => void run('pause')}>Pause</button>}
        {paddler.dashboardArtifactId && <button type="button" className="btn" onClick={() => { close(); openDashboard(paddler.slug, remote); }}>Dashboard</button>}
      </div>
      <dl className="paddler-facts">
        {facts.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}
      </dl>
      <DetailSection title="Sessions" count={paddler.sessionIds.length}>
        {(limit) => paddler.sessionIds.length === 0 ? <div className="paddlers-empty">No live session.</div> : <table className="paddler-sessions">
          <thead><tr><th scope="col">Session</th><th scope="col">Last message</th><th scope="col">Turn</th></tr></thead>
          <tbody>
            {firstItems(sessionIds, limit).map((id) => {
              const session = railSession(sessions, hostId, id);
              const at = lastMessages?.[id];
              return <tr key={id}>
                <td>
                  {session
                    ? <button type="button" className="orch-link" onClick={() => focusSession(session.id)}>{session.name}</button>
                    : <code>{id}</code>}
                  {id === paddler.primarySessionId && <> <span className="paddler-tag">primary</span></>}
                </td>
                <td className="paddler-faint" title={at && new Date(at).toLocaleString()}>{at ? relativeTime(at) : lastMessages ? 'none' : '—'}</td>
                <td>{session ? <span className={`status-chip ${session.status}`}>{TURN_LABELS[session.status]}</span> : <span className="paddler-faint">—</span>}</td>
              </tr>;
            })}
          </tbody>
        </table>}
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
    </> },
    { id: 'settings', label: 'Settings', panel: <>
      <section aria-label="New sessions">
        <h3>New sessions</h3>
        <PaddlerSettingsForm hostId={hostId} paddler={paddler} />
      </section>
      <section aria-label="Charter and memory">
        <h3>Charter and memory</h3>
        <p className="paddler-details-card">Kept in <code>{paddler.home}</code></p>
        <div className="paddler-details-acts">
          <button type="button" className="btn" onClick={() => open('paddler-files', 'paddler')}>Edit charter</button>
          <button type="button" className="btn" onClick={() => open('paddler-files', 'memory')}>Edit memory</button>
          <button type="button" className="btn" onClick={() => open('paddler-history')}>Memory history</button>
          {!remote && <button type="button" className="btn" onClick={() => open('paddler-collections')}>Collections</button>}
          {paddler.status !== 'archived' && <button type="button" className="btn" disabled={busy} onClick={() => openPaddlerModal('paddler-rename', { hostId, slug })}>Rename…</button>}
        </div>
      </section>
    </> },
    { id: 'inbox', label: 'Inbox',
      badge: paddler.inboxFailed ? <span className="paddler-over">{paddler.inboxFailed} failed</span> : paddler.inboxPending || undefined,
      panel: <>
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
            {firstItems(inbox, limit).map((item) => {
              const session = railSession(sessions, hostId, item.sessionId);
              return <li key={item.id}>
                <span
                  className={`paddler-inbox-state paddler-inbox-${item.acknowledged ? 'dismissed' : item.state}`}
                  title={item.state === 'discarded' ? 'Removed from the queue before the agent read it' : undefined}
                >{item.claimed ? 'delivering' : item.acknowledged ? 'dismissed' : item.state === 'discarded' ? 'removed' : item.state}</span>
                <span className="paddler-inbox-summary">
                  <span title={`${item.kind} · ${item.lane}`}>{item.summary}</span>
                  {item.sessionId && <span className="paddler-inbox-session">
                    {session
                      ? <button type="button" className="orch-link" title="Go to the session that got this item" onClick={() => focusSession(session.id)}>{session.name}</button>
                      : <span className="paddler-faint" title={item.sessionId}>session closed</span>}
                  </span>}
                </span>
                <span className="paddler-faint">
                  {relativeTime(item.createdAt)}
                  {(item.attempts ?? 0) > 1 && ` · ${item.attempts} attempts`}
                  {item.retryAt && ` · retry ${relativeTime(item.retryAt)}`}
                </span>
                {item.state === 'failed' && !item.acknowledged && <button type="button" className="orch-link" disabled={busy} onClick={() => void dismiss({ kind: item.kind, id: item.id })}>Dismiss</button>}
              </li>;
            })}
          </ul>}
        </>}
      </DetailSection>
    </> },
    { id: 'automation', label: 'Automation', badge: scriptCount || undefined, panel: <>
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
      <div className="paddler-details-acts">
        <button type="button" className="btn" onClick={() => openOrchestration({ tab: 'schedules', hostId, paddler: paddler.slug })}>Schedules, timers & intents</button>
      </div>
    </> },
    { id: 'access', label: 'Access', panel: <>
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
      {(!hostAccess || hostAccess === 'admin') && <InviteSection target={{ hostId: remote, agent: { slug: paddler.slug }, name: paddler.slug }} />}
    </> },
    ...(!hostAccess || hostAccess === 'admin' ? [{ id: 'people' as const, label: 'People',
      panel: <AccessSections key={paddlerKey(hostId, slug)} slug={slug} paddlerName={paddler.name} hostId={remote} dashboard={!!paddler.dashboardArtifactId} /> }] : []),
  ];

  return <Shell
    title={<>{paddler.name} <span className={`paddler-status paddler-status-${paddler.status}`}>{paddler.status}</span></>}
    sub={<><code>{paddler.ref}</code> · {hostLabel(hosts, hostId)}</>}
    onClose={close}
  >
    <div className="paddler-tabs" role="tablist" aria-label="Paddler details">
      {tabs.map(({ id, label, badge }) => <button key={id} type="button" role="tab" aria-selected={tab === id} className={tab === id ? 'sel' : undefined}
        onClick={() => { setTab(id); setVisited((prev) => (prev.includes(id) ? prev : [...prev, id])); }}>
        {label}{badge !== undefined && <> <span className="orch-count">{badge}</span></>}
      </button>)}
    </div>
    {(paddler.error || error) && <div className="paddler-details-errors">
      {paddler.error && <div className="paddlers-error">{paddler.error}</div>}
      {error && <div className="paddlers-error">{error}</div>}
    </div>}
    {tabs.map(({ id, label, panel }) => visited.includes(id) && <div key={`${hostId}/${slug}/${id}`} className="paddler-details" role="tabpanel" aria-label={label} hidden={tab !== id}>
      {panel}
    </div>)}
  </Shell>;
}

const OWNER = 'owner';

const personLabel = (person: PersonInfo) => (person.name ? `${person.name} (${person.handle})` : person.handle);

// Who besides the owner may message this paddler, and the Telegram bot they
// can do it through. Together because an invite needs a person with access, and
// revoking access unlinks their Telegram account.
function AccessSections({ slug, paddlerName, hostId, dashboard }: { slug: string; paddlerName: string; hostId?: string; dashboard: boolean }) {
  const request = useStore((s) => s.requestPeopleAdmin);
  const [people, setPeople] = useState<PersonInfo[]>();
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState('');
  const [removing, setRemoving] = useState<string>();
  // Who the next Telegram invite is for; '' until the user chooses.
  const [invitee, setInvitee] = useState('');
  // Bumped when a change here may have unlinked a Telegram account.
  const [unlinks, setUnlinks] = useState(0);

  const run = useCallback(async (action: PeopleAdminAction, signal?: AbortSignal) => {
    setBusy(true);
    setError('');
    try {
      const next = await request(slug, action, hostId, signal);
      if (signal?.aborted) return false;
      setPeople(next);
      setRemoving(undefined);
      if (action.action === 'revoke' || action.action === 'remove') setUnlinks((n) => n + 1);
      return true;
    } catch (err) {
      if (!signal?.aborted) setError(err instanceof Error ? err.message : String(err));
      return false;
    } finally {
      if (!signal?.aborted) setBusy(false);
    }
  }, [request, slug, hostId]);

  useEffect(() => {
    const controller = new AbortController();
    void run({ action: 'list' }, controller.signal);
    return () => controller.abort();
  }, [run]);

  const add = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    const person = String(data.get('handle') ?? '').trim();
    const name = String(data.get('name') ?? '').trim();
    if (!person) return;
    if (await run({ action: 'add', person, ...(name ? { name } : {}) })) {
      form.reset();
      setInvitee(person);
    }
  };

  const granted = (people ?? []).filter((person) => person.paddlers.includes(slug));
  const others = (people ?? []).filter((person) => !person.paddlers.includes(slug));
  return <>
    <section aria-label="People" aria-busy={busy}>
      <h3>People <span className="count">{granted.length} with access</span></h3>
      <p className="paddler-details-card">People other than you who may message {paddlerName} through a channel such as Telegram.</p>
      {error && <div className="paddlers-error" role="alert">{error}</div>}
      {!people && busy && <div className="paddlers-empty" role="status">Loading people…</div>}
      {people?.length === 0 && <div className="paddlers-empty">Nobody added on this host yet.</div>}
      {people && people.length > 0 && <ul className="paddler-details-list" aria-label="People on this host">
        {[...granted, ...others].map((person) => {
          const access = person.paddlers.includes(slug);
          const label = personLabel(person);
          return <li key={person.handle} className={removing === person.handle ? 'paddler-person-remove' : undefined}>
            {removing === person.handle ? <>
              <span>Remove {label} from this host? They lose access to every paddler, and their channels and Telegram accounts are unlinked.</span>
              <button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'remove', person: person.handle })}>Remove person</button>
              <button type="button" className="orch-link" disabled={busy} onClick={() => setRemoving(undefined)}>Cancel</button>
            </> : <>
              <span className="paddler-inbox-summary">
                {label} <span className="paddler-faint">{person.paddlers.length ? `may message ${person.paddlers.join(', ')}` : 'no access'}</span>
              </span>
              <button type="button" className="orch-link" disabled={busy}
                aria-label={access ? `Revoke access for ${label}` : `Give access to ${label}`}
                onClick={() => void run({ action: access ? 'revoke' : 'grant', person: person.handle })}>
                {access ? 'Revoke access' : 'Give access'}
              </button>
              <button type="button" className="orch-link" disabled={busy} aria-label={`Remove ${label}`} onClick={() => setRemoving(person.handle)}>Remove…</button>
            </>}
          </li>;
        })}
      </ul>}
      {people ? <form className="paddler-form" onSubmit={(event) => void add(event)}>
        <div className="paddler-form-pair">
          <label>Handle<input name="handle" autoComplete="off" autoCapitalize="none" spellCheck={false} required placeholder="john"
            pattern="[A-Za-z0-9][A-Za-z0-9._\-]*" title="Letters, digits, '.', '_' and '-', starting with a letter or digit" disabled={busy} /></label>
          <label>Name (optional)<input name="name" autoComplete="off" placeholder="John Doe" disabled={busy} /></label>
        </div>
        <div className="paddler-details-acts"><button type="submit" className="btn" disabled={busy}>Add person with access</button></div>
      </form> : !busy && <button type="button" className="btn" onClick={() => void run({ action: 'list' })}>Retry</button>}
    </section>
    {dashboard && people && people.length > 0 && <DashboardAccessSection slug={slug} hostId={hostId} people={people} />}
    <TelegramSection slug={slug} hostId={hostId} granted={granted} invitee={invitee} onInvitee={setInvitee} unlinks={unlinks} />
  </>;
}

// What people other than the owner may do with the pinned dashboard.
function DashboardAccessSection({ slug, hostId, people }: { slug: string; hostId?: string; people: PersonInfo[] }) {
  const request = useStore((s) => s.requestDashboardAccess);
  const [access, setAccess] = useState<DashboardAccess>();
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState('');

  const run = useCallback(async (action: DashboardAccessAction, signal?: AbortSignal) => {
    setBusy(true);
    setError('');
    try {
      const next = await request(slug, action, hostId, signal);
      if (!signal?.aborted) setAccess(next);
    } catch (err) {
      if (!signal?.aborted) setError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!signal?.aborted) setBusy(false);
    }
  }, [request, slug, hostId]);

  // Removing a person drops their level, so reload when the people change.
  const handles = people.map((person) => person.handle).join(' ');
  useEffect(() => {
    const controller = new AbortController();
    void run({ action: 'status' }, controller.signal);
    return () => controller.abort();
  }, [run, handles]);

  const collections = (own: boolean) => (access?.collections ?? []).filter((c) => (c.paddler === slug) === own);
  const rows = (own: boolean) => <ul className="paddler-details-list">
    {collections(own).map((c) => {
      const name = own ? c.name : `${c.paddler} / ${c.name}`;
      return <li key={`${c.paddler}/${c.name}`}>
        <label><input type="checkbox" checked={c.allowed} disabled={busy}
          onChange={(event) => void run({ action: 'set_collection', paddler: c.paddler, collection: c.name, allowed: event.target.checked })} /> {name}</label>
      </li>;
    })}
  </ul>;
  const othersAllowed = collections(false).filter((c) => c.allowed).length;
  return <section aria-label="Dashboard access" aria-busy={busy}>
    <h3>Dashboard access</h3>
    <p className="paddler-details-card">What other people may do with this paddler's dashboard, separately from messaging it. They open it with the Dashboard button in their Telegram chat with its bot, which appears once this host has a <code>dashboardUrl</code> in config.yml.</p>
    {error && <div className="paddlers-error" role="alert">{error}</div>}
    {!access && busy && <div className="paddlers-empty" role="status">Loading dashboard access…</div>}
    {!access && !busy && <button type="button" className="btn" onClick={() => void run({ action: 'status' })}>Retry</button>}
    {access && <>
      <ul className="paddler-details-list" aria-label="Dashboard levels">
        {people.map((person) => <li key={person.handle}>
          <label>{personLabel(person)} <select value={access.levels[person.handle] ?? 'none'} disabled={busy}
            onChange={(event) => void run({ action: 'set_level', person: person.handle, dashboardLevel: event.target.value as DashboardLevel })}>
            <option value="none">No access</option>
            <option value="view">Can view</option>
            <option value="edit">Can edit</option>
          </select></label>
        </li>)}
      </ul>
      <p className="paddler-details-card">Collections the dashboard may use for them. Anyone with access can read everything in a checked collection.</p>
      {collections(true).length === 0 ? <div className="paddlers-empty">This paddler has no collections.</div> : rows(true)}
      {collections(false).length > 0 && <details>
        <summary>Other paddlers' shared collections ({othersAllowed} allowed, read only)</summary>
        {rows(false)}
      </details>}
    </>}
  </section>;
}

function TelegramSection({ slug, hostId, granted, invitee, onInvitee, unlinks }: {
  slug: string;
  hostId?: string;
  granted: PersonInfo[];
  invitee: string;
  onInvitee: (person: string) => void;
  unlinks: number;
}) {
  const request = useStore((s) => s.requestTelegramAdmin);
  const [bot, setBot] = useState<TelegramBotStatus | null | undefined>();
  const [pending, setPending] = useState<TelegramAdminAction['action'] | null>('status');
  const [error, setError] = useState('');
  const [invite, setInvite] = useState<TelegramInvite & { person?: string }>();
  const [groupInvite, setGroupInvite] = useState<TelegramInvite>();
  const [copiedLink, setCopiedLink] = useState<string>();

  const run = useCallback(async (action: TelegramAdminAction, signal?: AbortSignal) => {
    setPending(action.action);
    setError('');
    if (action.action === 'invite') {
      setInvite(undefined);
      setCopiedLink(undefined);
    } else if (action.action === 'invite_group') setGroupInvite(undefined);
    try {
      const result = await request(slug, action, hostId, signal);
      if (signal?.aborted) return;
      const next = result.bots.find((item) => item.paddler === slug);
      setBot(next ?? null);
      if (!next) {
        setInvite(undefined);
        setGroupInvite(undefined);
      } else if (action.action === 'invite' && result.invite) setInvite({ ...result.invite, person: action.person });
      else if (action.action === 'invite_group') setGroupInvite(result.invite);
    } catch (err) {
      if (!signal?.aborted) setError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!signal?.aborted) setPending(null);
    }
  }, [request, slug, hostId]);

  useEffect(() => {
    const controller = new AbortController();
    setInvite(undefined);
    setGroupInvite(undefined);
    void run({ action: 'status' }, controller.signal);
    return () => controller.abort();
  }, [run, unlinks]);

  const connect = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const form = event.currentTarget;
    const botToken = String(new FormData(form).get('botToken') ?? '').trim();
    form.reset();
    if (botToken) void run({ action: 'connect', botToken });
    else setError('Enter your BotFather token.');
  };
  // Someone whose access was revoked is no longer a choice.
  const person = invitee === OWNER || granted.some((entry) => entry.handle === invitee) ? invitee : '';
  const createInvite = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (person) void run({ action: 'invite', person });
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
        <label>BotFather token<SecretInput aria-label="BotFather token" name="botToken" autoComplete="new-password" required disabled={busy} /></label>
        <div className="paddler-details-acts"><button type="submit" className="btn" disabled={busy}>Connect bot</button></div>
      </form>
    </>}
    {bot && <>
      <p className="paddler-details-card">Connected as <strong>@{bot.username}</strong> · {bot.topics ? 'Topics enabled' : 'Topics disabled'}</p>
      {bot.approvals !== undefined && <label className="paddler-details-card"><input type="checkbox" checked={bot.approvals} disabled={busy}
        onChange={(event) => void run({ action: 'approvals', approvals: event.target.checked })} /> Answer permission requests and forms in Telegram</label>}
      <form className="paddler-form" onSubmit={createInvite}>
        <label>Invite<select value={person} onChange={(event) => onInvitee(event.target.value)} required disabled={busy}>
          <option value="" disabled>Choose who the link is for…</option>
          {granted.map((entry) => <option key={entry.handle} value={entry.handle}>{personLabel(entry)}</option>)}
          <option value={OWNER}>Yourself (owner)</option>
        </select></label>
        {person === OWNER
          ? <div className="paddlers-error" role="note">Whoever opens this link first is treated as you, the owner. Only open it with your own Telegram account; for anyone else, add them under People.</div>
          : <p className="paddler-details-card">To invite someone else, give them access under People first.</p>}
        <div className="paddler-details-acts"><button type="submit" className="btn" disabled={busy || !person}>Create invite</button></div>
        {invite?.person === person && <>
          <label>Telegram invite link for {invite.person === OWNER ? 'yourself (owner)' : invite.person}<input readOnly value={invite.link} onFocus={(event) => event.currentTarget.select()} /></label>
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
            <span>{person === OWNER ? 'owner (treated as you)' : person}{telegramName && ` · ${telegramName}`}</span>
            <button type="button" className="btn" aria-label={`Unlink ${person}`} disabled={busy} onClick={() => void run({ action: 'unlink', person })}>Unlink</button>
          </li>)}
        </ul>}
      {bot.groups && <>
        {bot.groups.length === 0
          ? <div className="paddlers-empty">Not in any group.</div>
          : <ul className="paddler-details-list" aria-label="Telegram groups">
            {bot.groups.map((group) => {
              const name = group.title || `Group ${group.chatId}`;
              return <li key={group.chatId}>
                <span>{name}</span>
                <label><input type="checkbox" checked={group.default} disabled={busy} aria-label={`Default paddler in ${name}`}
                  onChange={(event) => void run({ action: 'default_group', chatId: group.chatId, groupDefault: event.target.checked })} /> Default</label>
                <button type="button" className="btn" aria-label={`Unlink group ${name}`} disabled={busy} onClick={() => void run({ action: 'unlink_group', chatId: group.chatId })}>Unlink</button>
              </li>;
            })}
          </ul>}
        <p className="paddler-details-card">In a group, linked people start a conversation by mentioning @{bot.username}. A default paddler also gets main-chat messages that mention no bot. Everyone in the group sees the replies.</p>
        {bot.groupDashboard && <TelegramGroupDashboard username={bot.username} dashboard={bot.groupDashboard} />}
        <div className="paddler-details-acts"><button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'invite_group' })}>Create group invite</button></div>
        {groupInvite && <div className="paddler-form">
          <label>Telegram group invite link<input readOnly value={groupInvite.link} onFocus={(event) => event.currentTarget.select()} /></label>
          <p className="paddler-details-card">Open it with a linked Telegram account and choose the group. One-time link · Expires {new Date(groupInvite.expiresAt).toLocaleString()}</p>
          <div className="paddler-details-acts">
            <button type="button" className="btn" disabled={busy} onClick={() => void copy(groupInvite.link)}>Copy group invite link</button>
            {copiedLink === groupInvite.link && <span role="status">Copied</span>}
          </div>
          {groupInvite.command && <>
            <label>Or send this in the group<input readOnly value={groupInvite.command} onFocus={(event) => event.currentTarget.select()} /></label>
            <p className="paddler-details-card">Use this if the bot is already in the group, or doesn't confirm there after you open the link.</p>
            <div className="paddler-details-acts">
              <button type="button" className="btn" disabled={busy} onClick={() => void copy(groupInvite.command!)}>Copy group command</button>
              {copiedLink === groupInvite.command && <span role="status">Copied</span>}
            </div>
          </>}
        </div>}
      </>}
    </>}
    <div className="paddler-details-acts">
      <button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'status' })}>Refresh status</button>
      {bot && <button type="button" className="btn" disabled={busy} onClick={() => void run({ action: 'disconnect' })}>Disconnect bot</button>}
    </div>
  </section>;
}

// Telegram has no Dashboard button in groups, only a link that works after a
// one-time setup in BotFather.
function TelegramGroupDashboard({ username, dashboard }: { username: string; dashboard: NonNullable<TelegramBotStatus['groupDashboard']> }) {
  if (dashboard.state === 'unknown') return <p className="paddler-details-card">Could not ask Telegram whether the dashboard opens from groups. Refresh the status to try again.</p>;
  if (dashboard.state === 'ready') {
    return <p className="paddler-details-card">Send <code>/dashboard@{username}</code> in a group for a link to the dashboard: <code>{dashboard.link}</code>. It opens only for people with dashboard access.</p>;
  }
  return <div className="paddler-form" role="group" aria-label="Dashboard in groups">
    <p className="paddler-details-card">To open the dashboard from groups, set it up once in <a href="https://t.me/BotFather" target="_blank" rel="noreferrer">BotFather</a>: send <code>/mybots</code>, choose @{username}, then Bot Settings → Configure Mini App → Enable Mini App, and send this address. Then refresh the status here.</p>
    <label>Mini App address<input readOnly value={dashboard.appUrl} onFocus={(event) => event.currentTarget.select()} /></label>
  </div>;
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
