import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { canSortByNeed, coveredCards, handledItems, holdLayout, layoutAttention, turnHandled, turnPolicy, type AttentionSection, type NotificationsOrder } from '../attentionLayout';
import { AttentionMenu, AttentionMenuTrigger, type MenuTarget } from './AttentionMenu';
import { attentionSeverity, DEFAULT_BROWSER_ID, FOCUS_SESSION_PREFIX, isLocalHost, LOCAL_HOST_ID, notificationsSummary, NOTIFICATION_UI_PREFIX, useStore } from '../store';
import type { BrowserInstanceRequest, NotifSeverity, SecretRequest, Takeover } from '../store';
import type { Approval, AttentionItem, BrowserSnapshot, SystemNotification, TurnHandled } from '../wire';
import { openDashboard } from '../artifacts';
import { addressHost, addressHostLabel } from '../messaging';
import { ElicitationCard } from './ElicitationCard';
import { PermissionRequestDetails } from './PermissionRequest';
import { SecretInput } from './SecretInput';
import { usePresence } from '../transitions';

const SEVERITY_CLASS: Record<NotifSeverity, string> = {
  success: 'sev-success',
  attention: 'sev-attention',
  failure: 'sev-failure',
};
const SEVERITY_DOT: Record<NotifSeverity, string> = {
  success: 'idle',
  attention: 'blocked',
  failure: 'error',
};
const SEVERITY_LABEL: Record<NotifSeverity, string> = {
  success: 'Turn complete',
  attention: 'Needs your input',
  failure: 'Turn failed',
};
const MCP_AUTH_PREFIX = 'mcp-auth:';

// A card's session opens in the focus pane and is shown in the sessions rail,
// which opens if it was collapsed.
function openSession(sessionId: string, completedTurnSeq?: number) {
  const state = useStore.getState();
  state.focus(sessionId, completedTurnSeq);
  state.revealInRail(sessionId, true);
}

const ORDERS: { value: NotificationsOrder; label: string; title: string }[] = [
  { value: 'need', label: 'By need', title: 'Group finished turns by how much they need you' },
  { value: 'time', label: 'By time', title: 'Newest first' },
];
// The Handled list's key among the open folds.
const HANDLED_FOLD = 'handled';
const ORDER_STORAGE_KEY = 'tandem.notificationsOrder';
// How long the rail holds still after the user's last movement in it.
const HOLD_MS = 5000;

function savedOrder(): NotificationsOrder {
  try { return localStorage.getItem(ORDER_STORAGE_KEY) === 'time' ? 'time' : 'need'; } catch { return 'need'; }
}

// Keeps cards from moving while the user works in the rail. `touch` starts or
// extends the hold, `release` applies the live layout.
function useHeldLayout(live: AttentionSection[], pinned: boolean) {
  const [held, setHeld] = useState<AttentionSection[] | null>(null);
  const timer = useRef(0);
  const liveRef = useRef(live);
  liveRef.current = live;
  const release = useCallback(() => {
    window.clearTimeout(timer.current);
    setHeld(null);
  }, []);
  const touch = useCallback(() => {
    window.clearTimeout(timer.current);
    timer.current = window.setTimeout(release, HOLD_MS);
    setHeld((current) => current ?? liveRef.current);
  }, [release]);
  useEffect(() => {
    if (!pinned) return;
    // An open menu holds the layout for as long as it is open.
    touch();
    window.clearTimeout(timer.current);
    return touch;
  }, [pinned, touch]);
  useEffect(() => () => window.clearTimeout(timer.current), []);
  const layout = useMemo(() => (held ? holdLayout(held, live) : live), [held, live]);
  return { layout, touch, release };
}

export function ApprovalsRail({ onResizeStart }: { onResizeStart?: (clientX: number) => void }) {
  const [secretEntry, setSecretEntry] = useState<SecretEntry | null>(null);
  const items = useStore((s) => s.attentionItems);
  const collapsed = useStore((s) => s.approvalsRailCollapsed);
  const toggleCollapsed = useStore((s) => s.toggleApprovalsRail);
  const { mounted: expandedMounted, closing: railClosing } = usePresence(!collapsed, 225);
  const [order, setOrder] = useState(savedOrder);
  const [menu, setMenu] = useState<MenuTarget | null>(null);
  const [openFolds, setOpenFolds] = useState<Record<string, boolean>>({});
  const toggleFold = (key: string) => setOpenFolds((folds) => ({ ...folds, [key]: !folds[key] }));
  const { total, severity } = notificationsSummary({ attentionItems: items }, order);
  const badgeClass = severity ? SEVERITY_CLASS[severity] : '';
  const live = useMemo(() => layoutAttention(items, order), [items, order]);
  const byId = useMemo(() => new Map(items.map((item) => [item.id, item])), [items]);
  const hosts = useStore((s) => s.hosts);
  const covered = useMemo(() => coveredCards(items, hosts), [items, hosts]);
  const handled = useMemo(() => handledItems(items, covered), [items, covered]);
  const sortable = useMemo(() => canSortByNeed(items), [items]);
  const { layout, touch, release } = useHeldLayout(live, menu !== null);
  const closeMenu = useCallback(() => setMenu(null), []);
  const switchOrder = (next: NotificationsOrder) => {
    setOrder(next);
    release();
    try { localStorage.setItem(ORDER_STORAGE_KEY, next); } catch { /* storage unavailable */ }
  };
  const single = (item: AttentionItem) => (
    <AttentionMenuTrigger key={item.id} item={item} open={setMenu}>
      <AttentionCard item={item} severity={attentionSeverity(item, order)} openSecret={setSecretEntry} />
    </AttentionMenuTrigger>
  );
  const card = (id: string) => {
    const item = byId.get(id);
    if (!item) return undefined;
    const under = covered.get(id);
    const fold = `covered:${id}`;
    return (
      <Fragment key={id}>
        {single(item)}
        {under && (
          <div className="covered-cards" role="group" aria-label="Covered turns">
            <button type="button" className="attention-fold" aria-expanded={!!openFolds[fold]}
              title="Finished turns that the card above already tells you about" onClick={() => toggleFold(fold)}>
              {under.length} covered {under.length === 1 ? 'turn' : 'turns'}
            </button>
            {openFolds[fold] && under.map(single)}
          </div>
        )}
      </Fragment>
    );
  };

  return (
    <div className={`rail rail-r approvals${collapsed ? ' collapsed' : ''}`}>
      {collapsed && !expandedMounted && (
        <button className="rail-toggle" title="Show notifications" onClick={toggleCollapsed}>
          <span className="chevron">‹</span>
          <span className="label">Notifications</span>
          {total > 0 && <span className={`count ${badgeClass}`}>{total}</span>}
        </button>
      )}
      {expandedMounted && (
        <div className={`rail-expanded${railClosing ? ' closing' : ' entering'}`} aria-hidden={railClosing}
          onPointerMove={touch} onPointerDown={touch} onScroll={touch}
          onPointerLeave={(event) => { if (event.pointerType === 'mouse' && !menu) release(); }}>
          <div
            className="dock-resize-handle dock-resize-handle-left"
            role="separator"
            aria-label="Resize notifications panel"
            aria-orientation="vertical"
            onPointerDown={(event) => {
              event.preventDefault();
              onResizeStart?.(event.clientX);
            }}
          />
          <div className="rail-head">
            <span className="rail-head-label" onClick={toggleCollapsed}>
              Notifications <span className={`count${total ? ` ${badgeClass}` : ''}`}>{total}</span>
            </span>
            {sortable && (
              <div className="seg rail-order" role="group" aria-label="Sort notifications">
                {ORDERS.map(({ value, label, title }) => (
                  <button key={value} type="button" className={`seg-btn${order === value ? ' active' : ''}`}
                    aria-pressed={order === value} title={title} onClick={() => switchOrder(value)}>{label}</button>
                ))}
              </div>
            )}
            <button className="rail-toggle-btn" title="Collapse notifications" onClick={toggleCollapsed}>›</button>
          </div>
          {!layout.length && <div className="empty">No notifications. Completed session turns and requests for attention appear here.</div>}
          {layout.map(({ key, label, shown, folded }) => (
            <section key={key} aria-label={label}>
              <div className="rail-head" style={{ position: 'static' }} role="heading" aria-level={2}>{label}</div>
              {shown.map(card)}
              {folded.length > 0 && (
                <button type="button" className="attention-fold" aria-expanded={!!openFolds[key]}
                  onClick={() => toggleFold(key)}>
                  {openFolds[key] ? 'Show fewer' : `${folded.length}${shown.length ? ' more' : folded.length === 1 ? ' card' : ' cards'}`}
                </button>
              )}
              {openFolds[key] && folded.map(card)}
            </section>
          ))}
          {handled.length > 0 && (
            <section aria-label="Handled">
              <button type="button" className="attention-fold" aria-expanded={!!openFolds[HANDLED_FOLD]}
                title="Finished turns that a script or paddler dealt with" onClick={() => toggleFold(HANDLED_FOLD)}>
                Handled ({handled.length})
              </button>
              {openFolds[HANDLED_FOLD] && handled.map((item) => card(item.id))}
            </section>
          )}
        </div>
      )}
      {menu && <AttentionMenu key={`${menu.item.id}:${menu.x}:${menu.y}`} target={menu} onClose={closeMenu} onMoved={release} />}
      {secretEntry && <SecretEntryModal {...secretEntry} onClose={() => setSecretEntry(null)} />}
    </div>
  );
}

// host is set when the requesting session runs on another host.
type SecretEntry = { sessionId: string; request: SecretRequest; host?: string };

function AttentionCard({ item, severity, openSecret }: { item: AttentionItem; severity: NotifSeverity; openSecret: (entry: SecretEntry) => void }) {
  const [pendingAction, setPendingAction] = useState<string | null>(null);
  const [error, setError] = useState('');
  const [detailOpen, setDetailOpen] = useState(false);
  const { id, kind, subject: sessionId = '', sourceRef = '', title, message, hostId, hostName, details } = item;
  const agent = useStore((s) => s.sessions[sessionId]);
  const agentName = agent?.name ?? sessionId;
  const remote = !isLocalHost(hostId);
  const host = hostName || hostId;
  const hostBadge = remote ? <span className="notification-host-badge">{host}</span> : null;
  const errorMessage = error ? <div className="notification-message notification-error">{error}</div> : null;
  const runAction = (action: string, work: () => Promise<void>) => {
    setPendingAction(action);
    setError('');
    void work().catch((cause) => setError(cause instanceof Error ? cause.message : String(cause)))
      .finally(() => setPendingAction(null));
  };
  const sendAction = (ref: string, action: string) => {
    runAction(action, async () => {
      const result = await useStore.getState().actOnSystemNotification(ref, action);
      if (result.error) throw new Error(result.error);
    });
  };
  const focusBrowser = (browserId: string) => {
    const state = useStore.getState();
    state.focus(sessionId);
    state.setPane('browser');
    state.setBrowserView(sessionId, browserId);
  };
  const browserWho = (browserId: string) => (
    <div className="who">
      <span className="dot blocked" /> {agentName} · browser{browserId !== DEFAULT_BROWSER_ID ? ` · ${agent?.browserInstances.find((i) => i.id === browserId)?.name ?? browserId}` : ''}
      {hostBadge}
    </div>
  );

  if (kind === 'permission' && details) {
    const approval = details as Approval;
    // Grouped options (paths, not verbs) need the full card's picker.
    const plain = approval.options.filter((o) => !o.group);
    const allow = plain.find((o) => /allow|yes|approve/i.test(o.name)) ?? plain[0];
    const deny = plain.find((o) => /reject|deny|no/i.test(o.name)) ?? plain[plain.length - 1];
    return (
      <div className={`appr${agent?.status === 'error' ? ' err' : ''}`} onClick={() => openSession(sessionId)}>
        <div className="who"><span className={`dot ${agent?.status ?? 'blocked'}`} /> {agentName}{hostBadge}</div>
        <div className="permission-request-rail"><PermissionRequestDetails title={approval.title} source={approval.source} compact /></div>
        <div className="acts">
          {allow && <button className="btn-approve" onClick={(event) => {
            event.stopPropagation();
            useStore.getState().respond(sessionId, approval.reqId, allow.optionId);
          }}>✓ {allow.name}</button>}
          {deny && <button className="btn-deny" onClick={(event) => {
            event.stopPropagation();
            useStore.getState().respond(sessionId, approval.reqId, deny.optionId);
          }}>✗ {deny.name}</button>}
        </div>
      </div>
    );
  }
  if (kind === 'elicitation' && details) {
    const { reqId, elicitation } = details as Approval;
    return elicitation && (
      <div className="appr" onClick={() => openSession(sessionId)}>
        <div className="who"><span className={`dot ${agent?.status ?? 'blocked'}`} /> {agentName}{hostBadge}</div>
        <ElicitationCard sessionId={sessionId} reqId={reqId} request={elicitation} />
      </div>
    );
  }
  if (kind === 'browser_takeover' && details) {
    const takeover = details as Takeover;
    const browserId = takeover.browserId ?? DEFAULT_BROWSER_ID;
    return (
      <div className="appr takeover" onClick={() => focusBrowser(browserId)}>
        {browserWho(browserId)}
        <div className="what">needs you — {takeover.reason}</div>
        <div className="acts">
          <button className="btn-approve" disabled={pendingAction === 'ack-takeover'} onClick={(event) => {
            event.stopPropagation();
            focusBrowser(browserId);
            const state = useStore.getState();
            if (state.sessions[sessionId]?.browserStates[browserId]?.owner === 'user') {
              runAction('ack-takeover', async () => {
                const result = await state.actOnSystemNotification(id, 'ack-takeover');
                if (result.error) throw new Error(result.error);
                state.acknowledgeTakeover(sessionId, browserId);
              });
            } else {
              state.setBrowserControl(sessionId, browserId, 'grab');
            }
          }}>🖐 Take the wheel</button>
          <button className="btn-deny" title="Clear this request without taking the wheel (e.g. the browser is gone)" onClick={(event) => {
            event.stopPropagation();
            void useStore.getState().dismissTakeover(sessionId, takeover.reqId);
          }}>Dismiss</button>
        </div>
        {errorMessage}
      </div>
    );
  }
  if (kind === 'browser_blocked') {
    const browserId = sourceRef;
    return (
      <div className="appr takeover" onClick={() => focusBrowser(browserId)}>
        {browserWho(browserId)}
        <div className="what">is waiting — you're holding control of the browser</div>
        <div className="acts">
          <button className="btn-approve" onClick={(event) => {
            event.stopPropagation();
            useStore.getState().setBrowserControl(sessionId, browserId, 'release');
          }}>Release control</button>
          <button className="btn-deny" disabled={pendingAction === 'keep-control'} title="Keep holding the browser; the agent stays blocked until you release it" onClick={(event) => {
            event.stopPropagation();
            runAction('keep-control', async () => {
              const result = await useStore.getState().keepBrowserControl(sessionId, browserId, id);
              if (result.error) throw new Error(result.error);
            });
          }}>Keep control</button>
        </div>
        {errorMessage}
      </div>
    );
  }
  if (kind === 'secret_request' && details) {
    const request = details as SecretRequest;
    const open = () => openSecret({ sessionId, request, host: remote ? host : undefined });
    return (
      <div className="appr secret-request" onClick={open}>
        <div className="who"><span className="dot blocked" /> {agentName} · {request.usage?.startsWith('vault') ? 'Bitwarden' : 'secret'}{hostBadge}</div>
        <div className="what">{request.usage === 'vault_unlock' ? 'asks to unlock Bitwarden' : request.usage === 'vault' ? <>requests login {request.itemName}</> : request.usage === 'vault_create' ? <>asks to create login {request.itemName}</> : request.usage === 'vault_capture' ? <>asks to save a page secret to {request.itemName}</> : request.usage === 'vault_file' ? <>asks to write {request.field} from {request.itemName} to a file</> : <>requests {request.service}</>}</div>
        <div className="notification-message">For {request.usage === 'file' || request.usage === 'vault_file' ? request.path : request.origin}</div>
        <div className="acts"><button className="btn-approve" onClick={(event) => {
          event.stopPropagation();
          open();
        }}>{request.usage === 'vault_unlock' ? 'Unlock…' : request.usage?.startsWith('vault') ? 'Review…' : 'Enter securely…'}</button></div>
      </div>
    );
  }
  if (kind === 'browser_instance_request' && details) {
    return <BrowserRequestCard sessionId={sessionId} request={details as BrowserInstanceRequest} agentName={agentName} hostId={hostId} hostBadge={hostBadge} />;
  }
  if (kind === 'turn_complete') {
    const seq = (details as { seq: number } | undefined)?.seq;
    const handled = turnHandled(item);
    const { summary, detail } = turnPolicy(item) ?? {};
    return (
      <div className={`appr notification ${SEVERITY_CLASS[severity]}`} onClick={() => openSession(sessionId, seq)}>
        <div className="who"><span className={`dot ${SEVERITY_DOT[severity]}`} /> {agentName}{hostBadge}</div>
        {(!summary || item.severity !== 'success') && <div className="what">{SEVERITY_LABEL[item.severity]}</div>}
        {summary && <div className="turn-summary">{summary}</div>}
        {detail && detailOpen && <div className="turn-detail">{detail}</div>}
        {detail && (
          <button type="button" className="turn-detail-toggle" aria-expanded={detailOpen} onClick={(event) => {
            event.stopPropagation();
            setDetailOpen(!detailOpen);
          }}>{detailOpen ? 'Less' : 'Details'}</button>
        )}
        {handled && (
          <div className="handled-note" onClick={(event) => event.stopPropagation()}>
            <div><b>{handled.by.name}</b>{handled.by.host && <HostName id={handled.by.host} />}: {handled.reason}</div>
            <div className="acts">
              <button className="btn-focus" disabled={pendingAction === 'unhandle'} title="Put this card back in the notifications"
                onClick={() => runAction('unhandle', async () => {
                  const result = await useStore.getState().updateAttention(id, { action: 'unhandle' });
                  if (result.error) throw new Error(result.error);
                })}>Undo</button>
              {handled.coveredBy && <CoverButton cover={handled.coveredBy} hostId={hostId} onError={setError} />}
            </div>
            {errorMessage}
          </div>
        )}
      </div>
    );
  }
  if (kind === 'script_notification' && details) {
    const { script, version, link } = details as {
      script: string; version: string; link: { dashboard: string; params?: string } | { sessionId: string };
    };
    const dashboard = 'dashboard' in link;
    const open = () => runAction('open', async () => {
      const state = useStore.getState();
      if (dashboard) {
        openDashboard(link.dashboard, hostId, link.params);
      } else {
        const result = state.runNotificationUiAction(`${FOCUS_SESSION_PREFIX}${link.sessionId}`, hostId);
        if (result.error) throw new Error(result.error);
      }
      const result = await state.updateAttention(id, { action: 'open', attentionVersion: version });
      if (result.error) throw new Error(result.error);
    });
    return (
      <div className={`appr notification ${SEVERITY_CLASS[severity]}`}>
        <div className="who"><span className={`dot ${SEVERITY_DOT[severity]}`} /> {script}{hostBadge}</div>
        <div className="what">{title}</div>
        {message && <div className="notification-message" title={message}>{message}</div>}
        <div className="acts">
          <button className="btn-focus" disabled={pendingAction === 'open'} onClick={open}>
            {dashboard ? 'Open dashboard' : 'Open session'}
          </button>
        </div>
        {errorMessage}
      </div>
    );
  }
  if (kind === 'automation_job') {
    return (
      <div className={`appr notification automation-alert ${SEVERITY_CLASS[severity]}`}>
        <div className="who"><span className={`dot ${SEVERITY_DOT[severity]}`} /> {title}{hostBadge}</div>
        {message && <div className="notification-message" title={message}>{message}</div>}
        <div className="acts">
          <button className="btn-approve" onClick={() => useStore.getState().openOrchestration({ tab: 'schedules', hostId })}>Open schedules</button>
        </div>
      </div>
    );
  }
  if (kind === 'paddler_proposal' || kind === 'trigger_proposal') {
    const paddler = kind === 'paddler_proposal';
    return (
      <div className={`appr notification ${paddler ? 'paddler' : 'trigger'}-proposal ${SEVERITY_CLASS[severity]}`}>
        <div className="who"><span className={`dot ${SEVERITY_DOT[severity]}`} /> {title}{hostBadge}</div>
        {message && <div className="notification-message" title={message}>{message}</div>}
        <div className="acts">
          <button className="btn-approve" onClick={() => {
            const state = useStore.getState();
            if (paddler) state.openPaddlerModal('paddler-proposal', { hostId: hostId || LOCAL_HOST_ID, proposalId: sourceRef });
            else state.openTriggerProposal(sourceRef, hostId);
          }}>Review</button>
        </div>
      </div>
    );
  }

  // A stranger card carries no actions, and its sourceRef is the bot's ID, so
  // the daemon finds it by item ID.
  const stranger = kind === 'telegram_stranger';
  const actions = stranger
    ? [{ id: 'dismiss', label: 'Dismiss' }]
    : (details as Pick<SystemNotification, 'actions'> | undefined)?.actions;
  return (
    <div className={`appr notification system-notification ${kind === 'upgrade_review' ? 'upgrade-review ' : ''}${SEVERITY_CLASS[severity]}`}>
      <div className="who"><span className={`dot ${SEVERITY_DOT[severity]}`} /> Tandem{hostBadge}</div>
      <div className="what">{title}</div>
      {message && <div className="notification-message" title={message}>{message}</div>}
      {!!actions?.length && (
        <div className="acts">
          {actions.map((action) => {
            // A remote MCP OAuth callback belongs to the other host's daemon.
            const mcpAuthorize = action.id === 'authorize' && kind === 'mcp_sign_in';
            const remoteMcpAuthorize = mcpAuthorize && remote;
            const uiAction = action.id.startsWith(NOTIFICATION_UI_PREFIX);
            return (
              <button
                key={action.id}
                className={action.primary ? 'btn-approve' : uiAction ? 'btn-focus' : 'btn-deny'}
                disabled={pendingAction === action.id || remoteMcpAuthorize}
                title={remoteMcpAuthorize ? `Authorize from ${host}'s own Tandem UI` : undefined}
                onClick={() => {
                  if (uiAction) {
                    const result = useStore.getState().runNotificationUiAction(action.id, hostId);
                    setError(result.error ?? '');
                  } else if (mcpAuthorize) {
                    runAction(action.id, () => useStore.getState().authorizeMcpServer(sourceRef.slice(MCP_AUTH_PREFIX.length)));
                  } else {
                    sendAction(stranger ? id : sourceRef, action.id);
                  }
                }}
              >
                {pendingAction === action.id ? 'Working…' : action.label}
              </button>
            );
          })}
        </div>
      )}
      {errorMessage}
    </div>
  );
}

function HostName({ id }: { id: string }) {
  return <> on {useStore((s) => addressHost(s.hosts, { host: id })?.local ? 'this host' : addressHostLabel(s.hosts, { host: id }))}</>;
}

// Opens what covers a handled turn: on the host whose card this is, unless
// the mark names another one. A host unknown here can only be named.
function CoverButton({ cover, hostId: cardHostId, onError }: { cover: NonNullable<TurnHandled['coveredBy']>; hostId?: string; onError: (error: string) => void }) {
  const { dashboard, sessionId, name, host } = cover;
  const coverHostId = useStore((s) => host && addressHost(s.hosts, { host })?.id);
  if (host && !coverHostId) return <span>{name ?? dashboard ?? sessionId}<HostName id={host} /></span>;
  const hostId = coverHostId || cardHostId;
  if (dashboard) {
    return <button className="btn-focus" onClick={() => openDashboard(dashboard, hostId)}>{name ?? dashboard} dashboard</button>;
  }
  return (
    <button className="btn-focus" title="Open the session that covers this turn" onClick={() => {
      onError(useStore.getState().runNotificationUiAction(`${FOCUS_SESSION_PREFIX}${sessionId}`, hostId).error ?? '');
    }}>{name ?? sessionId}</button>
  );
}

// An agent's request for an additional browser instance. Nothing launches
// and no saved profile is exposed until the human approves here.
function BrowserRequestCard({ sessionId, request, agentName, hostId, hostBadge }: {
  sessionId: string; request: BrowserInstanceRequest; agentName: string; hostId?: string; hostBadge: ReactNode;
}) {
  const resolveBrowserInstance = useStore((s) => s.resolveBrowserInstance);
  const listSnapshots = useStore((s) => s.listSnapshots);
  const [profiles, setProfiles] = useState<BrowserSnapshot[] | null>(null);
  const [choice, setChoice] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const userChoice = request.source.kind === 'user_choice';
  useEffect(() => {
    if (!userChoice) return;
    void listSnapshots(hostId).then(setProfiles).catch(() => setProfiles([]));
  }, [userChoice, hostId, listSnapshots]);
  const decide = async (approve: boolean, always = false) => {
    setBusy(true);
    setError('');
    const result = await resolveBrowserInstance(sessionId, request.requestId, approve, approve && userChoice ? choice : undefined, always);
    if (result.error) {
      setError(result.error);
      setBusy(false);
    }
  };
  const what = request.source.kind === 'saved_profile'
    ? <>wants a new browser from saved profile <b>{request.source.profileName ?? request.source.profileId}</b></>
    : request.source.kind === 'fresh'
      ? <>wants a new browser with a fresh profile</>
      : <>wants a new browser — you choose its starting state</>;
  const chosenName = userChoice ? (choice ? profiles?.find((p) => p.id === choice)?.name ?? 'this profile' : 'a fresh profile') : '';
  // "Always" pre-approves this session's later requests that start from the
  // same profile, so agents that open and close browsers often stop asking.
  const alwaysTitle = request.source.kind === 'saved_profile'
    ? `Open this and pre-approve ${agentName}'s later browser requests from “${request.source.profileName ?? request.source.profileId}”`
    : request.source.kind === 'fresh'
      ? `Open this and pre-approve ${agentName}'s later fresh-profile browser requests`
      : `Open this and pre-approve ${agentName}'s later browser requests from ${chosenName}`;
  return (
    <div className="appr browser-request" onClick={(e) => e.stopPropagation()}>
      <div className="who"><span className="dot blocked" /> {agentName} · browser{hostBadge}</div>
      <div className="what">{what}{request.name ? <> (“{request.name}”)</> : null}{request.window === 'native' ? <> as a <b>native window on your desktop</b></> : null}</div>
      <div className="notification-message">Agent-provided reason (untrusted): {request.reason}</div>
      {userChoice && (
        <select className="browser-request-profile" value={choice} disabled={busy} onChange={(e) => setChoice(e.target.value)} aria-label="Starting state">
          <option value="">Fresh profile</option>
          {(profiles ?? []).map((profile) => <option key={profile.id} value={profile.id}>{profile.name}</option>)}
        </select>
      )}
      {(request.source.kind === 'saved_profile' || (userChoice && choice)) && (
        <div className="notification-message">Grants this agent the accounts and site data stored in that saved profile. Its existing browsers are unaffected.</div>
      )}
      {error && <div className="modal-err">{error}</div>}
      <div className="acts">
        <button className="btn-approve" disabled={busy} onClick={() => void decide(true)}>{busy ? 'Opening…' : 'Open browser'}</button>
        <button className="btn-approve" disabled={busy} title={alwaysTitle} onClick={() => void decide(true, true)}>Always allow</button>
        <button className="btn-deny" disabled={busy} onClick={() => void decide(false)}>Deny</button>
      </div>
    </div>
  );
}

function SecretEntryModal({ sessionId, request, host, onClose }: SecretEntry & { onClose: () => void }) {
  const [value, setValue] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const resolve = async (deny: boolean) => {
    setBusy(true); setError('');
    try {
      const result = await useStore.getState().resolveSecret(sessionId, request.requestId, !deny, value);
      if (result.error) throw new Error(result.error);
      setValue(''); onClose();
    } catch (cause) { setError(cause instanceof Error ? cause.message : String(cause)); setBusy(false); }
  };
  const hostNote = host && <p>For a session on <strong>{host}</strong>. Your answer goes to that host through this Tandem.</p>;
  const scrim = (body: ReactNode, foot: ReactNode) => <div className="modal-scrim" onMouseDown={(e) => { if (e.target === e.currentTarget && !busy) onClose(); }}>
    <div className="modal secret-modal" role="dialog" aria-modal="true" aria-labelledby="secret-title">
      <div className="secret-body">{body}{hostNote}</div>
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">{foot}</div>
    </div>
  </div>;
  if (request.usage === 'vault_unlock') {
    return scrim(<>
      <div className="adv-section" id="secret-title">Unlock Bitwarden</div>
      <p>An agent wants to look up logins for <code>{request.origin}</code>.</p>
      <p className="sub">{request.reason}</p>
      <p className="secret-assurance">Your master password goes only to Tandem’s daemon, which passes it to the Bitwarden CLI and keeps the session key in memory. Agents never see either. The vault locks again after a period of inactivity and when Tandem stops.</p>
      <label>Master password<SecretInput aria-label="Master password" autoFocus value={value} onChange={(e) => setValue(e.target.value)} onKeyDown={(e) => { if (e.key === 'Enter' && value && !busy) void resolve(false); }} /></label>
    </>, <><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy || !value} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Unlocking…' : 'Unlock'}</button></>);
  }
  if (request.usage === 'vault_capture') {
    return scrim(<>
      <div className="adv-section" id="secret-title">Save a page secret to Bitwarden</div>
      <p>Add hidden field <strong>{request.field}</strong> to <strong>{request.itemName}</strong>{request.username && <> · <code>{request.username}</code></>}</p>
      <p>From <code>{request.origin}</code>, {request.copy ? 'by clicking this element and taking what the page copies' : 'by reading this element'}: <code>{request.selector}</code></p>
      <p className="sub">Agent-provided reason (untrusted): {request.reason}</p>
      <p className="secret-assurance">Tandem takes the value and saves it without showing it to the agent, which learns only its length. Existing fields are not changed. The agent chose the element, and may already have seen the value if the page was showing it.</p>
    </>, <><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Submitting…' : 'Capture and save'}</button></>);
  }
  if (request.usage === 'vault_file') {
    return scrim(<>
      <div className="adv-section" id="secret-title">Write a Bitwarden value to a file</div>
      <p><strong>{request.field}</strong> from <strong>{request.itemName}</strong>{request.username && <> · <code>{request.username}</code></>}{request.hosts && request.hosts.length > 0 && <> (login saved for {request.hosts.join(', ')})</>}</p>
      <p>To workspace file <code>{request.path}</code></p>
      <p className="sub">Agent-provided reason (untrusted): {request.reason}</p>
      <p className="secret-assurance">The agent can write this value into this file for the session, through Tandem’s redacted file tools. The file holds it as plain text, so any program running as you can read it, and it stays there after Bitwarden locks.</p>
    </>, <><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Submitting…' : 'Allow for this file'}</button></>);
  }
  if (request.usage === 'vault_create') {
    const policy = request.passwordPolicy;
    const existing = request.existing ?? [];
    return scrim(<>
      <div className="adv-section" id="secret-title">Create a Bitwarden login</div>
      <p><strong>{request.itemName}</strong> · <code>{request.username}</code></p>
      <p>For signing up on <code>{request.origin}</code></p>
      <p className="sub">Agent-provided reason (untrusted): {request.reason}</p>
      {policy && <p>Generated password: {policy.length} characters, letters and digits{policy.symbols ? <>, and symbols from <code>{policy.symbols}</code></> : ' only'}</p>}
      {existing.length > 0 && <p>You already have {existing.length === 1 ? 'a login' : `${existing.length} logins`} for this site: {existing.map((login) => login.username ? `${login.name} (${login.username})` : login.name).join(', ')}</p>}
      <p className="secret-assurance">Tandem generates the password and saves this login in your vault before the agent can use it. The agent can then fill the username and password into focused inputs on this origin, and never reads the password.</p>
    </>, <><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Submitting…' : 'Create and allow for session'}</button></>);
  }
  if (request.usage === 'vault') {
    return scrim(<>
      <div className="adv-section" id="secret-title">Bitwarden login request</div>
      <p><strong>{request.itemName}</strong>{request.username && <> · <code>{request.username}</code></>}</p>
      <p>To be filled on <code>{request.origin}</code>{request.hosts && request.hosts.length > 0 && <> (login saved for {request.hosts.join(', ')})</>}</p>
      <p className="sub">Agent-provided reason (untrusted): {request.reason}</p>
      <p className="secret-assurance">The agent sees the login’s name and username. It can fill {(request.fields ?? []).join(', ') || 'its fields'} into focused inputs on this origin only, and never reads the password, 2FA code, or hidden fields. Notes, attachments, and password history are never used.</p>
      {(request.hasTotp || request.hasHidden) && <p className="sub">Warning: {request.hasTotp ? '2FA codes' : ''}{request.hasTotp && request.hasHidden ? ' and ' : ''}{request.hasHidden ? 'hidden fields' : ''} can be typed into visible text boxes, so they may appear in browser screenshots the agent takes.</p>}
    </>, <><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Submitting…' : 'Allow for session'}</button></>);
  }
  return <div className="modal-scrim" onMouseDown={(e) => { if (e.target === e.currentTarget && !busy) onClose(); }}>
    <div className="modal secret-modal" role="dialog" aria-modal="true" aria-labelledby="secret-title">
      <div className="secret-body">
        <div className="adv-section" id="secret-title">Secure secret request</div>
        <p><strong>{request.service}</strong> credential for <code>{request.usage === 'file' ? request.path : request.origin}</code></p>
        <p className="sub">Agent-provided reason (untrusted): {request.reason}</p>
        {hostNote}
        <p className="secret-assurance">The value is sent directly to Tandem’s in-memory broker. It is not added to the prompt, transcript, event log, or agent tool result.</p>
        <label>Secret value<SecretInput aria-label="Secret value" autoFocus value={value} onChange={(e) => setValue(e.target.value)} /></label>
        <div className="sub">{request.usage === 'file'
          ? <>Written only to the approved workspace file. A cooperative agent can edit it through redacted Tandem file tools without putting the value in its transcript.</>
          : <>Injected only as <code>{request.headerName}</code> when calling the approved origin.</>}</div>
      </div>
      {error && <div className="modal-err">{error}</div>}
      <div className="foot"><button className="btn-deny" disabled={busy} onClick={() => void resolve(true)}>Deny</button><span style={{ flex: 1 }} /><button disabled={busy || !value} className="btn-approve" onClick={() => void resolve(false)}>{busy ? 'Submitting…' : 'Grant for session'}</button></div>
    </div>
  </div>;
}
