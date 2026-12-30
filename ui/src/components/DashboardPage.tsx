import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX } from '../artifactDocument';
import { openDashboardSessionRoute, parseDashboardRoute, sameDashboard, useArtifactContent, type DashboardRoute } from '../artifacts';
import { attachDashboardBridge, dashboardDocument, MAX_SESSION_NAME, MAX_SPAWN_PROMPT_BYTES, type DashboardBridge, type DashboardSpawnInput, type DashboardSpawnReply } from '../dashboardBridge';
import { hostLabel } from '../paddlers';
import { sessionHash } from '../sessionLinks';
import { hostSession, isLocalHost, LOCAL_HOST_ID, useStore } from '../store';
import type { ArtifactRevisionInfo, DashboardSpawnPhase } from '../wire';
import { ArtifactPageSurface } from './ArtifactView';

// A dashboard's request to start a session, awaiting the user's confirmation.
interface SpawnRequest extends DashboardSpawnInput {
  reply: DashboardSpawnReply;
  signal: AbortSignal;
  revision: ArtifactRevisionInfo;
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
  const [confirm, setConfirm] = useState<SpawnRequest | null>(null);
  const pending = useRef<SpawnRequest | null>(null);
  const offer = useCallback((request: SpawnRequest) => {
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
    {active && confirm && <DashboardSpawnDialog hostId={hostId} slug={slug} request={confirm} onDismiss={dismiss} onOpen={openSession} />}
  </div>;
}

function DashboardRevision({ hostId, slug, params, revision, version, offer, active }: {
  hostId: string | undefined; slug: string; params: string; revision: ArtifactRevisionInfo; version: number; offer: (request: SpawnRequest) => boolean; active: boolean;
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
    frame={content.state === 'ready' && <DashboardFrame hostId={hostId} slug={slug} params={params} revision={revision} version={version} html={content.html} offer={offer} />}
  />;
}

function DashboardFrame({ hostId, slug, params, revision, version, html, offer }: {
  hostId: string | undefined; slug: string; params: string; revision: ArtifactRevisionInfo; version: number; html: string; offer: (request: SpawnRequest) => boolean;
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

  useLayoutEffect(() => {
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
      spawn: (request, reply, signal) => offer({ ...request, reply, signal, revision: pinned }),
    }, initialParams);
    attached.current = bridge;
    return () => {
      attached.current = null;
      bridge.dispose();
    };
  }, [hostId, slug, pinned, artifactId, revisionId, token, offer, initialParams]);

  useLayoutEffect(() => { attached.current?.changed(); }, [version]);
  useLayoutEffect(() => { attached.current?.setParams(params); }, [params]);

  return <iframe ref={frame} title={revision.title} sandbox={ARTIFACT_SANDBOX} srcDoc={doc} />;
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

  return <dialog ref={dialog} className="modal adapter-modal paddler-modal dashboard-spawn-dialog" aria-labelledby="dashboard-spawn-title"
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
