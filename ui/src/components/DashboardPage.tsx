import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX } from '../artifactDocument';
import { openDashboardSessionRoute, parseDashboardRoute, sameDashboard, useArtifactContent, type DashboardRoute } from '../artifacts';
import { isHidden } from '../attentionLayout';
import { attachDashboardBridge, CONFIRMING, dashboardDocument, MAX_SESSION_NAME, MAX_SPAWN_PROMPT_BYTES, type DashboardAsk, type DashboardBridge, type DashboardReply, type DashboardSpawnInput, type DashboardSpawnReply } from '../dashboardBridge';
import { splitSessionId } from '../messaging';
import { hostLabel } from '../paddlers';
import { sessionHash } from '../sessionLinks';
import { hostSession, isLocalHost, LOCAL_HOST_ID, useStore, type AckResult } from '../store';
import type { Approval, ArtifactRevisionInfo, AttentionItem, DashboardSpawnPhase, ElicitationAction, ElicitationContent } from '../wire';
import { ArtifactPageSurface } from './ArtifactView';
import { ElicitationCard, elicitationAsker } from './ElicitationCard';
import { PermissionActions, PermissionRequestDetails } from './PermissionRequest';

// A dashboard's request to start a session, awaiting the user's confirmation.
interface SpawnRequest extends DashboardSpawnInput {
  reply: DashboardSpawnReply;
  signal: AbortSignal;
  revision: ArtifactRevisionInfo;
}

// A dashboard's request to answer a tool permission or a form.
interface AskReview {
  item: AttentionItem;
  reply: DashboardReply<object>;
}

type Confirmation = { spawn: SpawnRequest } | { ask: AskReview };
type Offer = (request: Confirmation) => boolean;

// How long the dialog for a permission or form ignores its buttons after it opens, so a
// click meant for the page can't answer it.
const ASK_ARM_MS = 500;

const ANSWERED = 'This request was already answered';

// The requests a dashboard may show: request_attention cards, permissions and
// forms of its own host's sessions that the notifications rail shows too.
function dashboardAskItems(items: AttentionItem[], hostId: string | undefined): AttentionItem[] {
  return items.filter((item) => (item.kind === 'request_attention' || item.kind === 'permission' || item.kind === 'elicitation') && item.subject && item.details
    && !isHidden(item) && onHost(item, hostId));
}

const onHost = (item: AttentionItem, hostId: string | undefined): boolean => (hostId ? item.hostId === hostId : isLocalHost(item.hostId));

// The sessions whose finished turn still has a card, even one kept out of the rail.
function dashboardOpenTurns(items: AttentionItem[], hostId: string | undefined): string[] {
  return items.filter((item) => item.kind === 'turn_complete' && item.subject && !item.resolvedAt && onHost(item, hostId))
    .map((item) => splitSessionId(item.subject!).sessionId);
}

function focusDashboardSession(route: DashboardRoute, sessionId: string) {
  const store = useStore.getState();
  store.focus(sessionId);
  store.setPane('chat');
  store.revealInRail(sessionId);
  openDashboardSessionRoute(route, sessionId);
}

export function DashboardPage({ hostId: requestedHost, slug, params = '', active = true }: { hostId?: string; slug: string; params?: string; active?: boolean }) {
  // Undefined for this host, so local requests carry no routing field.
  const hostId = isLocalHost(requestedHost) ? undefined : requestedHost;
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.dashboardVersions[hostId ?? LOCAL_HOST_ID] ?? 0);
  const getDashboard = useStore((s) => s.getPaddlerDashboard);
  const [view, setView] = useState<{ revision: ArtifactRevisionInfo; version: number } | { error: string } | null>(null);
  const [confirm, setConfirm] = useState<Confirmation | null>(null);
  const pending = useRef<Confirmation | null>(null);
  const offer = useCallback<Offer>((request) => {
    if (pending.current) return false;
    pending.current = request;
    setConfirm(request);
    return true;
  }, []);
  const dismiss = () => {
    pending.current = null;
    setConfirm(null);
  };
  const openSession = (sessionId: string) => {
    dismiss();
    focusDashboardSession({ ...(hostId ? { hostId } : {}), slug, ...(params ? { params } : {}) }, sessionId);
  };

  useEffect(() => {
    if (conn !== 'connected') {
      setView(null);
      return;
    }
    if (!active) return;
    const controller = new AbortController();
    // Keep the current document mounted through a collection invalidation.
    // Only a new pin/revision (or a failed authorization) replaces it.
    const isCurrent = () => !controller.signal.aborted && (useStore.getState().dashboardVersions[hostId ?? LOCAL_HOST_ID] ?? 0) === version;
    void getDashboard(slug, hostId, controller.signal).then(
      (revision) => { if (isCurrent()) setView({ revision, version }); },
      (error: Error) => { if (isCurrent()) setView({ error: error.message }); },
    );
    return () => controller.abort();
  }, [hostId, slug, active, conn, version, getDashboard]);

  // Keep the iframe alive while opening chat so the transferred port can
  // deliver its terminal reply. A hidden dashboard cannot issue bridge calls.
  return <div hidden={!active}>
    {conn === 'connected' && view && 'revision' in view
      ? <DashboardRevision key={view.revision.artifactId + '/' + view.revision.revision}
          hostId={hostId} slug={slug} params={params} revision={view.revision} version={view.version} offer={offer} active={active} />
      : <ArtifactPageSurface active={active} title="Dashboard" meta={slug}
          content={conn === 'connected' && view && 'error' in view ? { state: 'error', message: view.error } : { state: 'loading' }} />}
    {active && confirm && ('spawn' in confirm
      ? <DashboardSpawnDialog hostId={hostId} slug={slug} request={confirm.spawn} onDismiss={dismiss} onOpen={openSession} />
      : <DashboardAskDialog {...confirm.ask} onDismiss={dismiss} />)}
  </div>;
}

function DashboardRevision({ hostId, slug, params, revision, version, offer, active }: {
  hostId: string | undefined; slug: string; params: string; revision: ArtifactRevisionInfo; version: number; offer: Offer; active: boolean;
}) {
  // The publishing session is named by its own host; fetch through the
  // namespaced ID so the daemon routes the document there.
  const content = useArtifactContent(hostId ? `fed~${hostId}~${revision.sessionId}` : revision.sessionId, revision.artifactId, revision.revision);
  const host = useStore((s) => (hostId ? hostLabel(s.hosts, hostId) : undefined));
  return <ArtifactPageSurface
    active={active}
    title={revision.title}
    filename={revision.filename}
    meta={host ? `Dashboard · ${slug} · ${host}` : `Dashboard · ${slug}`}
    content={content}
    frame={content.state === 'ready' && content.html !== undefined && <DashboardFrame hostId={hostId} slug={slug} params={params} revision={revision} version={version} html={content.html} offer={offer} active={active} />}
  />;
}

function DashboardFrame({ hostId, slug, params, revision, version, html, offer, active }: {
  hostId: string | undefined; slug: string; params: string; revision: ArtifactRevisionInfo; version: number; html: string; offer: Offer; active: boolean;
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const attached = useRef<DashboardBridge | null>(null);
  const [token] = useState(() => crypto.randomUUID());
  // Later parameters go over the bridge: a new document would lose page state.
  const [initialParams] = useState(params);
  const doc = useMemo(() => dashboardDocument(html, token, initialParams, true), [html, token, initialParams]);
  // This frame is keyed by artifact/revision; the snapshot does not change
  // on collection invalidations.
  const { current: pinned } = useRef(revision);
  const { artifactId, revision: revisionId } = pinned;

  const items = useStore((s) => s.attentionItems);
  const askContent = useMemo(() => JSON.stringify([dashboardAskItems(items, hostId), dashboardOpenTurns(items, hostId)]), [items, hostId]);
  const askVersions = useRef(new Map<string, { content: string; version: number }>());

  useLayoutEffect(() => {
    const askItems = () => dashboardAskItems(useStore.getState().attentionItems, hostId);
    const askVersion = (item: AttentionItem) => {
      const content = JSON.stringify(item);
      const known = askVersions.current.get(item.id);
      if (known?.content === content) return known.version;
      const version = (known?.version ?? 0) + 1;
      askVersions.current.set(item.id, { content, version });
      return version;
    };
    const target = { slug, ...(hostId ? { hostId } : {}), artifactId, revision: revisionId };
    const bridge = attachDashboardBridge(frame.current!, token, {
      current: () => sameDashboard(parseDashboardRoute(location.hash), hostId, slug),
      version: () => useStore.getState().dashboardVersions[hostId ?? LOCAL_HOST_ID] ?? 0,
      read: (request, signal) => useStore.getState().readDashboardCollections({ ...request, ...target }, signal),
      write: (request, signal) => useStore.getState().writeDashboardCollection({ ...request, ...target }, signal),
      openSession: (sessionId) => {
        const route = parseDashboardRoute(location.hash);
        const session = hostSession(useStore.getState().sessions, hostId, sessionId);
        if (!route || sessionId.includes('/')) return false;
        if (session) focusDashboardSession(route, session.id);
        else location.hash = sessionHash(hostId ? `fed~${hostId}~${sessionId}` : sessionId);
        return true;
      },
      spawn: (request, reply, signal) => offer({ spawn: { ...request, reply, signal, revision: pinned } }),
      asks: {
        list: () => askItems().map((item): DashboardAsk => {
          const subject = item.subject!;
          const approval = item.kind === 'request_attention' ? undefined : item.details as Approval;
          const form = approval?.elicitation;
          const message = form ? form.message : approval ? '' : (item.details as { body?: string }).body || item.message;
          return {
            id: item.id, kind: form ? 'form' : approval ? 'permission' : 'attention', version: askVersion(item),
            sessionId: splitSessionId(subject).sessionId, sessionName: useStore.getState().sessions[subject]?.name ?? '',
            title: form ? `${elicitationAsker(form)} asks for your input` : approval?.title ?? item.title, raisedAt: item.raisedAt,
            ...(message ? { message } : {}),
          };
        }),
        openTurns: () => dashboardOpenTurns(useStore.getState().attentionItems, hostId),
        confirm: (id, kind, reply) => {
          const item = askItems().find((ask) => ask.id === id && ask.kind === (kind === 'form' ? 'elicitation' : 'permission'));
          if (!item) return ANSWERED;
          return offer({ ask: { item, reply } }) ? undefined : CONFIRMING;
        },
      },
    }, initialParams);
    attached.current = bridge;
    return () => {
      attached.current = null;
      bridge.dispose();
    };
  }, [hostId, slug, pinned, artifactId, revisionId, token, offer, initialParams]);

  // A hidden dashboard gets no notifications, so it catches up once shown.
  useLayoutEffect(() => { if (active) attached.current?.changed(); }, [version, active]);
  useLayoutEffect(() => { if (active) attached.current?.asksChanged(); }, [askContent, active]);
  useLayoutEffect(() => { attached.current?.setParams(params); }, [params]);

  return <iframe ref={frame} title={revision.title} sandbox={ARTIFACT_SANDBOX} srcDoc={doc} />;
}

// Tandem's own dialog for a permission or form, outside the dashboard's HTML:
// the page chooses which request to show, never what it says or the answer.
function DashboardAskDialog({ item, reply, onDismiss }: AskReview & { onDismiss: () => void }) {
  const sessionId = item.subject!;
  const approval = item.details as Approval;
  const form = approval.elicitation;
  const sessionName = useStore((s) => s.sessions[sessionId]?.name ?? splitSessionId(sessionId).sessionId);
  const open = useStore((s) => s.attentionItems.some((current) => current.id === item.id));
  const respond = useStore((s) => s.respond);
  const respondElicitation = useStore((s) => s.respondElicitation);
  const dialog = useRef<HTMLDialogElement>(null);
  const [armed, setArmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  useLayoutEffect(() => {
    const element = dialog.current!;
    if (!element.open) element.showModal();
    const timer = window.setTimeout(() => setArmed(true), ASK_ARM_MS);
    return () => window.clearTimeout(timer);
  }, []);
  const gone = !open && !busy;
  const close = () => {
    if (busy) return;
    reply({ error: gone ? ANSWERED : error || 'cancelled' });
    onDismiss();
  };
  const send = async (request: () => Promise<AckResult>): Promise<AckResult> => {
    if (!armed || busy) return {};
    setBusy(true);
    setError('');
    const result = await request();
    setBusy(false);
    if (!result.error) {
      reply({ result: {} });
      onDismiss();
    }
    return result;
  };
  const answer = async (optionId: string) => {
    const result = await send(() => respond(sessionId, approval.reqId, optionId));
    if (result.error) setError(result.error);
  };
  const submit = (action: ElicitationAction, content?: ElicitationContent) =>
    send(() => respondElicitation(sessionId, approval.reqId, action, content));

  return <dialog ref={dialog} className="modal adapter-modal paddler-modal dashboard-dialog" aria-labelledby="dashboard-ask-title"
    onCancel={(e) => { e.preventDefault(); close(); }}
    onKeyDown={(e) => { e.stopPropagation(); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="dashboard-ask-title">{form ? 'Question from' : 'Permission for'} {sessionName}{item.hostName ? ` on ${item.hostName}` : ''}</div>
          <div className="sub">Opened from the dashboard. The request below comes from the session.</div>
        </div>
        {/* First in the dialog, so it takes the initial focus and Enter can't allow. */}
        <button type="button" className="automation-close" aria-label="Close" disabled={busy} onClick={close}>×</button>
      </div>
      <div className="paddler-form">
        {!form && <PermissionRequestDetails title={approval.title} source={approval.source} />}
        {error && <div className="paddlers-error" role="alert">{error}</div>}
        {gone
          ? <div role="status">This request was already answered.</div>
          : <fieldset className="dashboard-ask-actions" disabled={!armed || busy}>
              {form
                ? <ElicitationCard sessionId={sessionId} reqId={approval.reqId} request={form} onAnswer={submit} />
                : <PermissionActions options={approval.options} onRespond={(optionId) => void answer(optionId)} />}
            </fieldset>}
      </div>
  </dialog>;
}

const phaseLabel: Record<DashboardSpawnPhase, string> = {
  creating_session: 'Creating session',
  submitting_prompt: 'Submitting prompt',
  prompt_queued: 'Prompt queued',
};

function DashboardSpawnDialog({ hostId, slug, request, onDismiss, onOpen }: {
  hostId: string | undefined;
  slug: string;
  request: SpawnRequest;
  onDismiss: () => void;
  onOpen: (sessionId: string) => void;
}) {
  const { revision, signal, reply } = request;
  const paddlerName = useStore((s) => s.paddlersByHost[hostId ?? LOCAL_HOST_ID]?.paddlers.find((p) => p.slug === slug)?.name);
  const start = useStore((s) => s.startDashboardSession);
  const dialog = useRef<HTMLDialogElement>(null);
  const [revoked, setRevoked] = useState(signal.aborted);
  useLayoutEffect(() => {
    const element = dialog.current!;
    if (!element.open) element.showModal();
    const revoke = () => setRevoked(true);
    if (signal.aborted) revoke();
    else signal.addEventListener('abort', revoke, { once: true });
    return () => signal.removeEventListener('abort', revoke);
  }, [signal]);
  const [prompt, setPrompt] = useState(request.prompt);
  const [name, setName] = useState(request.name);
  const [phase, setPhase] = useState<DashboardSpawnPhase | 'sending' | null>(null);
  const [failure, setFailure] = useState<{ message: string; uncertain: boolean } | null>(null);
  const [sessionId, setSessionId] = useState<string | null>(null);
  const busy = phase !== null;
  const locked = busy || revoked || !!failure?.uncertain || !!sessionId;
  const tooLong = new TextEncoder().encode(prompt).length > MAX_SPAWN_PROMPT_BYTES;
  const nameTooLong = Array.from(name.trim()).length > MAX_SESSION_NAME;
  const canStart = !locked && !!prompt.trim() && !tooLong && !nameTooLong;
  const cancel = () => {
    if (busy) return;
    reply({ error: failure?.message ?? 'cancelled' });
    onDismiss();
  };
  const submit = async () => {
    if (!canStart || signal.aborted) return;
    setFailure(null);
    setPhase('sending');
    const result = await start({ slug, ...(hostId ? { hostId } : {}), artifactId: revision.artifactId, revision: revision.revision, text: prompt, ...(name.trim() ? { name: name.trim() } : {}) }, setPhase);
    setPhase(null);
    if (result.error || !result.sessionId || !result.ref) {
      const message = result.error || 'Tandem did not confirm the session start. Check the session list before starting another.';
      const uncertain = !result.error || result.state === 'connection_lost' || result.state === 'dashboard_spawn_uncertain';
      setFailure({ message, uncertain });
      if (uncertain) reply({ error: message });
      return;
    }
    reply({ result: { sessionId: result.sessionId, ref: result.ref } });
    setSessionId(result.sessionId);
    if (request.autoOpen && !signal.aborted && sameDashboard(parseDashboardRoute(location.hash), hostId, slug)) onOpen(result.sessionId);
  };

  return <dialog ref={dialog} className="modal adapter-modal paddler-modal dashboard-dialog" aria-labelledby="dashboard-spawn-title"
    onCancel={(e) => { e.preventDefault(); cancel(); }}
    onKeyDown={(e) => { e.stopPropagation(); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="dashboard-spawn-title">Start a session of {paddlerName || slug}?</div>
          <div className="sub">Requested by the dashboard <q>{revision.title}</q>. The new session runs as <code>@paddler:{slug}</code> with its charter, memory, and collections.</div>
          {request.autoOpen && <div className="sub">Tandem will open the new session once the prompt is queued.</div>}
        </div>
        <button type="button" className="automation-close" aria-label="Close" disabled={busy} onClick={cancel}>×</button>
      </div>
      <div className="paddler-form">
        <label>Session name (optional)
          <input value={name} maxLength={MAX_SESSION_NAME * 2} onChange={(e) => setName(e.target.value)} readOnly={locked} spellCheck={false} aria-invalid={nameTooLong} />
        </label>
        <label>Prompt
          <textarea value={prompt} rows={12} maxLength={MAX_SPAWN_PROMPT_BYTES} onChange={(e) => setPrompt(e.target.value)} readOnly={locked} aria-invalid={tooLong} />
        </label>
        {tooLong && <div className="paddlers-error">The prompt is limited to 32 KiB.</div>}
        {nameTooLong && <div className="paddlers-error">The session name is limited to 80 characters.</div>}
        <div role="status">{sessionId ? 'Prompt queued' : phase === 'sending' ? 'Sending request…' : phase ? phaseLabel[phase] : ''}</div>
        {failure && <div className="paddlers-error" role="alert">{failure.message}</div>}
        {revoked && !failure?.uncertain && !busy && !sessionId && (
          <div className="paddlers-error" role="alert">This dashboard is no longer current. Open it again to start a session.</div>
        )}
        <div className="paddler-confirm-acts">
          <button type="button" className="btn" disabled={busy} onClick={cancel}>{sessionId || revoked || failure?.uncertain ? 'Done' : 'Cancel'}</button>
          {sessionId
            ? <button type="button" className="btn primary" onClick={() => onOpen(sessionId)}>Open session</button>
            : !revoked && !failure?.uncertain && <button type="button" className="btn primary" disabled={!canStart} onClick={() => void submit()}>Start</button>}
        </div>
      </div>
  </dialog>;
}
