import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX, useArtifactContent } from '../artifacts';
import { useStore } from '../store';
import type { ArtifactRevisionInfo, DashboardCollectionRead } from '../wire';
import { ArtifactPageSurface } from './ArtifactView';

const PROTOCOL = 'dashboard/v1';
const MAX_IN_FLIGHT = 8;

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

function DashboardFrame({ slug, revision, version, html }: { slug: string; revision: ArtifactRevisionInfo; version: number; html: string }) {
  const frame = useRef<HTMLIFrameElement>(null);
  const notify = useRef<(() => void) | null>(null);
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

  return <iframe ref={frame} title={revision.title} sandbox={ARTIFACT_SANDBOX} srcDoc={doc} />;
}
