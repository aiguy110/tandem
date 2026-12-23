import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX, artifactDocument, openDashboardSessionRoute, parseDashboardRoute, sameDashboard, useArtifactContent } from '../artifacts';
import { hostLabel } from '../paddlers';
import { isLocalHost, LOCAL_HOST_ID, useStore } from '../store';
import type { ArtifactRevisionInfo, DashboardCollectionRead, DashboardCollectionWrite, DashboardSpawnPhase } from '../wire';
import { ArtifactPageSurface } from './ArtifactView';

const PROTOCOL = 'dashboard/v1';
const MAX_IN_FLIGHT = 8;
// Mirrors the daemon's 64 KB document limit (internal/orchestration); the
// daemon enforces it on the stored document.
const MAX_WRITE_JSON = 64 << 10;
// Mirrors the daemon's dashboard_spawn limits (internal/wsserver/dashboard.go).
const MAX_SPAWN_PROMPT_BYTES = 32 << 10;
const MAX_SPAWN_TITLE = 200;
const MAX_SESSION_NAME = 80;

// A dashboard's request to start a session, awaiting the user's confirmation.
interface SpawnRequest {
  reply: (message: { result: { sessionId: string; ref: string } } | { error: string }) => void;
  prompt: string;
  name: string;
  autoOpen: boolean;
  signal: AbortSignal;
  revision: ArtifactRevisionInfo;
}

export function DashboardPage({ hostId: requestedHost, slug, active = true }: { hostId?: string; slug: string; active?: boolean }) {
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
    const store = useStore.getState();
    store.focus(sessionId);
    store.setPane('chat');
    store.revealInRail(sessionId);
    openDashboardSessionRoute(hostId ? { hostId, slug } : { slug }, sessionId);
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
          hostId={hostId} slug={slug} revision={view.revision} version={view.version} offer={offer} active={active} />
      : <ArtifactPageSurface active={active} title="Dashboard" meta={slug}
          content={conn === 'connected' && view && 'error' in view ? { state: 'error', message: view.error } : { state: 'loading' }} />}
    {active && confirm && <DashboardSpawnDialog hostId={hostId} slug={slug} request={confirm} onDismiss={dismiss} onOpen={openSession} />}
  </div>;
}

function DashboardRevision({ hostId, slug, revision, version, offer, active }: {
  hostId: string | undefined; slug: string; revision: ArtifactRevisionInfo; version: number; offer: (request: SpawnRequest) => boolean; active: boolean;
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
    frame={content.state === 'ready' && <DashboardFrame hostId={hostId} slug={slug} revision={revision} version={version} html={content.html} offer={offer} />}
  />;
}

function dashboardDocument(html: string, token: string): string {
  const bootstrap = `<script>{const token=${JSON.stringify(token)};Object.defineProperty(window,'tandemDashboardToken',{value:token});addEventListener('pagehide',()=>parent.postMessage({tandem:'${PROTOCOL}',token,type:'unloaded'},'*'),{once:true});}</script>`;
  return artifactDocument(html, bootstrap);
}

function validString(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 8_192;
}

function collectionRead(message: Record<string, unknown>): DashboardCollectionRead | undefined {
  const { op, paddler, collection, id, where, orderBy, limit, cursor } = message;
  if (paddler !== undefined && !validString(paddler)) return;
  if (op === 'list') return { op, paddler };
  if (!validString(collection) || !collection) return;
  if (op === 'get' && validString(id) && id) return { op, paddler, collection, id };
  if (op !== 'query' || (orderBy !== undefined && !validString(orderBy)) || (cursor !== undefined && !validString(cursor))) return;
  if (limit !== undefined && (typeof limit !== 'number' || !Number.isSafeInteger(limit))) return;
  let filters: Record<string, unknown> | undefined;
  if (where !== undefined) {
    if (where === null || typeof where !== 'object' || Array.isArray(where)) return;
    try {
      if (JSON.stringify(where).length > 32_768) return;
      filters = where as Record<string, unknown>;
    } catch {
      // A window message can carry cyclic values and BigInts; the WS can't.
      return;
    }
  }
  return { op, paddler, collection, where: filters, orderBy, limit, cursor };
}

function jsonObject(value: unknown): Record<string, unknown> | undefined {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return;
  try {
    if (JSON.stringify(value).length > MAX_WRITE_JSON) return;
  } catch {
    return;
  }
  return value as Record<string, unknown>;
}

// Writes only ever target the dashboard paddler's own collections, so a
// frame-supplied paddler is refused rather than ignored.
function collectionWrite(message: Record<string, unknown>): DashboardCollectionWrite | undefined {
  const { op, paddler, collection, id, data, merge, ifRevision } = message;
  if (paddler !== undefined || !validString(collection) || !collection) return;
  if (ifRevision !== undefined && (typeof ifRevision !== 'number' || !Number.isSafeInteger(ifRevision) || ifRevision < 0)) return;
  const guard = ifRevision === undefined ? {} : { ifRevision };
  if (op === 'put') {
    const doc = jsonObject(data);
    if (!doc || (id !== undefined && (!validString(id) || !id))) return;
    return { op, collection, ...(id === undefined ? {} : { id }), data: doc, ...guard };
  }
  if (!validString(id) || !id) return;
  if (op === 'delete') return { op, collection, id, ...guard };
  const fields = op === 'patch' ? jsonObject(merge) : undefined;
  return fields && { op: 'patch', collection, id, merge: fields, ...guard };
}

function spawnRequest(message: Record<string, unknown>): Pick<SpawnRequest, 'prompt' | 'name' | 'autoOpen'> | undefined {
  const { prompt, title, autoOpen } = message;
  if (typeof prompt !== 'string' || prompt.length > MAX_SPAWN_PROMPT_BYTES || !prompt.trim() || new TextEncoder().encode(prompt).length > MAX_SPAWN_PROMPT_BYTES) return;
  if (title !== undefined && (typeof title !== 'string' || title.length > MAX_SPAWN_TITLE * 2 || Array.from(title).length > MAX_SPAWN_TITLE)) return;
  if (autoOpen !== undefined && typeof autoOpen !== 'boolean') return;
  const name = (title ?? '').normalize('NFKD').replace(/\p{M}/gu, '').toLowerCase()
    .replace(/[^a-z0-9]+/g, '-').replace(/^-+/, '').slice(0, MAX_SESSION_NAME).replace(/-+$/, '');
  return { prompt, name, autoOpen: autoOpen === true };
}

function DashboardFrame({ hostId, slug, revision, version, html, offer }: {
  hostId: string | undefined; slug: string; revision: ArtifactRevisionInfo; version: number; html: string; offer: (request: SpawnRequest) => boolean;
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const notify = useRef<(() => void) | null>(null);
  const [token] = useState(() => crypto.randomUUID());
  const doc = useMemo(() => dashboardDocument(html, token), [html, token]);
  // This frame is keyed by artifact/revision; the snapshot does not change
  // on collection invalidations.
  const { current: pinned } = useRef(revision);
  const { artifactId, revision: revisionId } = pinned;

  useLayoutEffect(() => {
    const iframe = frame.current!;
    const route = hostId ? { hostId } : {};
    const current = () => sameDashboard(parseDashboardRoute(location.hash), hostId, slug);
    const hostVersion = () => useStore.getState().dashboardVersions[hostId ?? LOCAL_HOST_ID] ?? 0;
    const controller = new AbortController();
    const { signal } = controller;
    const ports = new Set<MessagePort>();
    let watch: MessagePort | undefined;
    let spawnPort: MessagePort | undefined;
    const dispose = () => {
      controller.abort();
      watch?.close();
      watch = undefined;
      spawnPort?.close();
      spawnPort = undefined;
      for (const port of ports) port.close();
      ports.clear();
    };
    const onMessage = (event: MessageEvent<unknown>) => {
      if (signal.aborted || !iframe.contentWindow || event.source !== iframe.contentWindow || event.origin !== 'null') return;
      if (event.data === null || typeof event.data !== 'object') return;
      const message = event.data as Record<string, unknown>;
      if (message.tandem !== PROTOCOL || message.token !== token) return;
      if (message.type === 'unloaded') {
        dispose();
        return;
      }
      if (event.ports.length !== 1 || !current()) return;
      const [port] = event.ports;
      if (message.op === 'watch') {
        watch?.close();
        watch = port;
        return;
      }
      if (message.op === 'spawn') {
        // Nothing starts without the user confirming in Tandem's own dialog.
        const request = spawnRequest(message);
        const reply: SpawnRequest['reply'] = (message) => {
          if (spawnPort !== port) return;
          spawnPort = undefined;
          port.postMessage({ tandem: PROTOCOL, ...message });
          port.close();
        };
        if (request && offer({ reply, signal, revision: pinned, ...request })) {
          spawnPort = port;
          return;
        }
        port.postMessage({ tandem: PROTOCOL, error: request ? 'Another session request is awaiting confirmation' : 'Invalid dashboard session request' });
        port.close();
        return;
      }
      const write = message.op === 'put' || message.op === 'patch' || message.op === 'delete';
      const busy = ports.size >= MAX_IN_FLIGHT;
      const request = busy ? undefined : write ? collectionWrite(message) : collectionRead(message);
      if (!request) {
        const error = busy ? 'Too many dashboard requests in progress' : write ? 'Invalid dashboard write' : 'Invalid dashboard read';
        port.postMessage({ tandem: PROTOCOL, error });
        port.close();
        return;
      }
      const { readDashboardCollections, writeDashboardCollection } = useStore.getState();
      const dashboardVersion = hostVersion();
      ports.add(port);
      if (write) {
        // The write's own change notification bumps dashboardVersion, so its
        // result is final rather than subject to the stale-read check.
        void writeDashboardCollection({ ...(request as DashboardCollectionWrite), slug, ...route, artifactId, revision: revisionId }, signal).then(
          (result) => { if (!signal.aborted) port.postMessage({ tandem: PROTOCOL, result }); },
          (error: Error) => { if (!signal.aborted) port.postMessage({ tandem: PROTOCOL, error: error.message }); },
        ).finally(() => { if (ports.delete(port)) port.close(); });
        return;
      }
      const read = request as DashboardCollectionRead;
      // Reply on the transferred channel, never to the WindowProxy: a new
      // opaque document may occupy the same iframe by the time this resolves.
      void readDashboardCollections({ ...read, slug, ...route, artifactId, revision: revisionId }, signal).then(
        (result) => {
          if (signal.aborted || !current()) return;
          if (dashboardVersion !== hostVersion()) {
            port.postMessage({ tandem: PROTOCOL, error: 'Dashboard data changed; retry the read' });
          } else {
            port.postMessage({ tandem: PROTOCOL, result });
          }
        },
        (error: Error) => {
          if (!signal.aborted && current()) port.postMessage({ tandem: PROTOCOL, error: error.message });
        },
      ).finally(() => { if (ports.delete(port)) port.close(); });
    };
    notify.current = () => {
      if (current()) watch?.postMessage({ tandem: PROTOCOL, type: 'changed' });
    };
    window.addEventListener('message', onMessage);
    return () => {
      window.removeEventListener('message', onMessage);
      notify.current = null;
      dispose();
    };
  }, [hostId, slug, pinned, artifactId, revisionId, token, offer]);

  useLayoutEffect(() => { notify.current?.(); }, [version]);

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
