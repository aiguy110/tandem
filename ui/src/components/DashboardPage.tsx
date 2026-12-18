import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX, useArtifactContent } from '../artifacts';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { ArtifactRevisionInfo, DashboardCollectionRead } from '../wire';
import { ArtifactPageSurface } from './ArtifactView';

const PROTOCOL = 'dashboard/v1';
const MAX_IN_FLIGHT = 8;
// Mirrors the daemon's dashboard_spawn limits (internal/wsserver/dashboard.go).
const MAX_SPAWN_PROMPT_BYTES = 32 << 10;
const MAX_SPAWN_TITLE = 200;
const MAX_SESSION_NAME = 80;

// A dashboard's request to start a session, awaiting the user's confirmation.
interface SpawnRequest {
  port: MessagePort;
  prompt: string;
  name: string;
}

export function DashboardPage({ slug }: { slug: string }) {
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.dashboardVersion);
  const getDashboard = useStore((s) => s.getPaddlerDashboard);
  const [view, setView] = useState<{ revision: ArtifactRevisionInfo; version: number } | { error: string } | null>(null);

  useEffect(() => {
    if (conn !== 'connected') {
      setView(null);
      return;
    }
    const controller = new AbortController();
    // Keep the current document mounted through a collection invalidation.
    // Only a new pin/revision (or a failed authorization) replaces it.
    const isCurrent = () => !controller.signal.aborted && useStore.getState().dashboardVersion === version;
    void getDashboard(slug, controller.signal).then(
      (revision) => { if (isCurrent()) setView({ revision, version }); },
      (error: Error) => { if (isCurrent()) setView({ error: error.message }); },
    );
    return () => controller.abort();
  }, [slug, conn, version, getDashboard]);

  if (conn !== 'connected' || !view || 'error' in view) {
    return <ArtifactPageSurface
      title="Dashboard"
      meta={slug}
      content={conn === 'connected' && view && 'error' in view ? { state: 'error', message: view.error } : { state: 'loading' }}
    />;
  }

  const { revision } = view;
  return <DashboardRevision key={revision.artifactId + '/' + revision.revision} slug={slug} revision={revision} version={view.version} />;
}

function DashboardRevision({ slug, revision, version }: { slug: string; revision: ArtifactRevisionInfo; version: number }) {
  const content = useArtifactContent(revision.sessionId, revision.artifactId, revision.revision);
  return <ArtifactPageSurface
    title={revision.title}
    filename={revision.filename}
    meta={`Dashboard · ${slug}`}
    content={content}
    frame={content.state === 'ready' && <DashboardFrame slug={slug} revision={revision} version={version} html={content.html} />}
  />;
}

function dashboardDocument(html: string, token: string): string {
  // Keep an initial doctype first, including any leading whitespace/comments,
  // so injecting the bootstrap doesn't switch a standards-mode page to quirks.
  const offset = /^(?:[\t\n\f\r \uFEFF]|<!--[\s\S]*?-->)*<!doctype\b[^>]*>/i.exec(html)?.[0].length ?? 0;
  const bootstrap = `<script>{const token=${JSON.stringify(token)};Object.defineProperty(window,'tandemDashboardToken',{value:token});addEventListener('pagehide',()=>parent.postMessage({tandem:'${PROTOCOL}',token,type:'unloaded'},'*'),{once:true});}</script>`;
  return html.slice(0, offset) + bootstrap + html.slice(offset);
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

function spawnRequest(message: Record<string, unknown>): Omit<SpawnRequest, 'port'> | undefined {
  const { prompt, title } = message;
  if (typeof prompt !== 'string' || prompt.length > MAX_SPAWN_PROMPT_BYTES || !prompt.trim() || new TextEncoder().encode(prompt).length > MAX_SPAWN_PROMPT_BYTES) return;
  if (title !== undefined && (typeof title !== 'string' || title.length > MAX_SPAWN_TITLE * 2 || Array.from(title).length > MAX_SPAWN_TITLE)) return;
  // The title is only a hint for the session name, which is shorter.
  return { prompt, name: Array.from(title?.trim() ?? '').slice(0, MAX_SESSION_NAME).join('') };
}

function DashboardFrame({ slug, revision, version, html }: { slug: string; revision: ArtifactRevisionInfo; version: number; html: string }) {
  const frame = useRef<HTMLIFrameElement>(null);
  const notify = useRef<(() => void) | null>(null);
  const spawn = useRef<MessagePort | null>(null);
  const [confirm, setConfirm] = useState<SpawnRequest | null>(null);
  const [token] = useState(() => crypto.randomUUID());
  const doc = useMemo(() => dashboardDocument(html, token), [html, token]);
  const { artifactId, revision: revisionId } = revision;

  useLayoutEffect(() => {
    const iframe = frame.current!;
    const controller = new AbortController();
    const { signal } = controller;
    const ports = new Set<MessagePort>();
    let watch: MessagePort | undefined;
    const dispose = () => {
      controller.abort();
      watch?.close();
      watch = undefined;
      spawn.current?.close();
      spawn.current = null;
      setConfirm(null);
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
      if (event.ports.length !== 1) return;
      const [port] = event.ports;
      if (message.op === 'watch') {
        watch?.close();
        watch = port;
        return;
      }
      if (message.op === 'spawn') {
        // Nothing starts without the user confirming in Tandem's own dialog.
        const request = spawn.current ? undefined : spawnRequest(message);
        if (!request) {
          port.postMessage({ tandem: PROTOCOL, error: spawn.current ? 'Another session request is awaiting confirmation' : 'Invalid dashboard session request' });
          port.close();
          return;
        }
        spawn.current = port;
        setConfirm({ port, ...request });
        return;
      }
      const read = ports.size < MAX_IN_FLIGHT ? collectionRead(message) : undefined;
      if (!read) {
        const error = ports.size >= MAX_IN_FLIGHT ? 'Too many dashboard reads in progress' : 'Invalid dashboard read';
        port.postMessage({ tandem: PROTOCOL, error });
        port.close();
        return;
      }
      const { dashboardVersion, readDashboardCollections } = useStore.getState();
      ports.add(port);
      // Reply on the transferred channel, never to the WindowProxy: a new
      // opaque document may occupy the same iframe by the time this resolves.
      void readDashboardCollections({ ...read, slug, artifactId, revision: revisionId }, signal).then(
        (result) => {
          if (signal.aborted) return;
          if (dashboardVersion !== useStore.getState().dashboardVersion) {
            port.postMessage({ tandem: PROTOCOL, error: 'Dashboard data changed; retry the read' });
          } else {
            port.postMessage({ tandem: PROTOCOL, result });
          }
        },
        (error: Error) => { if (!signal.aborted) port.postMessage({ tandem: PROTOCOL, error: error.message }); },
      ).finally(() => { if (ports.delete(port)) port.close(); });
    };
    notify.current = () => watch?.postMessage({ tandem: PROTOCOL, type: 'changed' });
    window.addEventListener('message', onMessage);
    return () => {
      window.removeEventListener('message', onMessage);
      notify.current = null;
      dispose();
    };
  }, [slug, artifactId, revisionId, token]);

  useLayoutEffect(() => { notify.current?.(); }, [version]);

  const settle = (reply: { result: { sessionId: string; ref: string } } | { error: string }) => {
    if (!confirm || spawn.current !== confirm.port) return;
    confirm.port.postMessage({ tandem: PROTOCOL, ...reply });
    confirm.port.close();
    spawn.current = null;
    setConfirm(null);
  };

  return <>
    <iframe ref={frame} title={revision.title} sandbox={ARTIFACT_SANDBOX} srcDoc={doc} />
    {confirm && <DashboardSpawnDialog slug={slug} revision={revision} request={confirm} onSettle={settle} />}
  </>;
}

function DashboardSpawnDialog({ slug, revision, request, onSettle }: {
  slug: string;
  revision: ArtifactRevisionInfo;
  request: SpawnRequest;
  onSettle: (reply: { result: { sessionId: string; ref: string } } | { error: string }) => void;
}) {
  const paddlerName = useStore((s) => s.paddlersByHost[LOCAL_HOST_ID]?.paddlers.find((p) => p.slug === slug)?.name);
  const start = useStore((s) => s.startDashboardSession);
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => { dialog.current!.showModal(); }, []);
  const [prompt, setPrompt] = useState(request.prompt);
  const [name, setName] = useState(request.name);
  const [busy, setBusy] = useState(false);
  const tooLong = new TextEncoder().encode(prompt).length > MAX_SPAWN_PROMPT_BYTES;
  const nameTooLong = Array.from(name.trim()).length > MAX_SESSION_NAME;
  const canStart = !busy && !!prompt.trim() && !tooLong && !nameTooLong;
  const cancel = () => { if (!busy) onSettle({ error: 'cancelled' }); };
  const submit = async () => {
    if (!canStart) return;
    setBusy(true);
    const result = await start({ slug, artifactId: revision.artifactId, revision: revision.revision, text: prompt, ...(name.trim() ? { name: name.trim() } : {}) });
    setBusy(false);
    if (result.error || !result.sessionId || !result.ref) {
      onSettle({ error: result.error || 'Tandem did not confirm the session start' });
      return;
    }
    onSettle({ result: { sessionId: result.sessionId, ref: result.ref } });
  };

  return <dialog ref={dialog} className="modal adapter-modal paddler-modal dashboard-spawn-dialog" aria-labelledby="dashboard-spawn-title"
    onCancel={(e) => { e.preventDefault(); cancel(); }}
    onKeyDown={(e) => { e.stopPropagation(); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="dashboard-spawn-title">Start a session of {paddlerName || slug}?</div>
          <div className="sub">Requested by the dashboard <q>{revision.title}</q>. The new session runs as <code>@paddler:{slug}</code> with its charter, memory, and collections.</div>
        </div>
        <button type="button" className="automation-close" aria-label="Close and cancel" disabled={busy} onClick={cancel}>×</button>
      </div>
      <div className="paddler-form">
        <label>Session name (optional)
          <input value={name} maxLength={MAX_SESSION_NAME * 2} onChange={(e) => setName(e.target.value)} disabled={busy} spellCheck={false} aria-invalid={nameTooLong} />
        </label>
        <label>Prompt
          <textarea value={prompt} rows={12} maxLength={MAX_SPAWN_PROMPT_BYTES} onChange={(e) => setPrompt(e.target.value)} disabled={busy} aria-invalid={tooLong} />
        </label>
        {tooLong && <div className="paddlers-error">The prompt is limited to 32 KiB.</div>}
        {nameTooLong && <div className="paddlers-error">The session name is limited to 80 characters.</div>}
        <div className="paddler-confirm-acts">
          <button type="button" className="btn" disabled={busy} onClick={cancel}>Cancel</button>
          <button type="button" className="btn primary" disabled={!canStart} onClick={() => void submit()}>{busy ? 'Starting…' : 'Start'}</button>
        </div>
      </div>
  </dialog>;
}
