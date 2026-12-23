// Rendered artifacts (docs/artifacts.md). An agent's artifact_publish commits
// a revision of the artifact and logs an `artifact` transcript event naming
// that revision; the transcript previews it and
// `#/artifact/<sessionId>/<artifactId>[/<revision>]` shows it full-page. The
// session only routes requests to the host that owns the artifact. A hash route (not a path) keeps the relative-base UI bundle
// loadable when that URL is reloaded, and puts the page on browser history so
// Back returns to the chat.

import { useEffect, useState, useSyncExternalStore } from 'react';
import { LOCAL_HOST_ID } from './store';
import { storedToken } from './ws/client';
import type { WireEvent } from './wire';

export type ArtifactEvent = Extract<WireEvent, { kind: 'artifact' }>;

export interface ArtifactRoute {
  sessionId: string;
  artifactId: string;
  // Absent for artifacts logged before revisions existed (and for links to
  // them), whose document is the session asset named by artifactId.
  revision?: string;
}

const ROUTE_PREFIX = '#/artifact/';
const DASHBOARD_PREFIX = '#/dashboard/';
const ROUTE_EVENT = 'tandem:artifact-route';

// A paddler's dashboard: `#/dashboard/<slug>` on this host,
// `#/dashboard/<hostId>/<slug>` on another one. hostId is undefined locally.
export interface DashboardRoute {
  hostId?: string;
  slug: string;
}

export function parseDashboardRoute(hash: string): DashboardRoute | null {
  if (!hash.startsWith(DASHBOARD_PREFIX)) return null;
  const parts = hash.slice(DASHBOARD_PREFIX.length).split('/');
  if (parts.length > 2 || parts.some((part) => !part)) return null;
  try {
    const [hostId, slug] = parts.length === 2 ? parts.map(decodeURIComponent) : [undefined, decodeURIComponent(parts[0])];
    if (slug.includes('/') || hostId?.includes('/') || hostId === LOCAL_HOST_ID) return null;
    return hostId ? { hostId, slug } : { slug };
  } catch {
    return null;
  }
}

export function sameDashboard(route: DashboardRoute | null | undefined, hostId: string | undefined, slug: string): boolean {
  return !!route && route.slug === slug && (route.hostId ?? LOCAL_HOST_ID) === (hostId ?? LOCAL_HOST_ID);
}

export function openDashboard(slug: string, hostId?: string): void {
  const host = hostId && hostId !== LOCAL_HOST_ID ? `${encodeURIComponent(hostId)}/` : '';
  openArtifactSurface(`${DASHBOARD_PREFIX}${host}${encodeURIComponent(slug)}`);
}

export function dashboardSessionOrigin(hash: string): (DashboardRoute & { sessionId: string }) | undefined {
  return hash === '' ? history.state?.tandemDashboardSession : undefined;
}

export function openDashboardSessionRoute(route: DashboardRoute, sessionId: string): void {
  history.pushState({ tandemDashboardSession: { ...route, sessionId } }, '', location.pathname + location.search);
  window.dispatchEvent(new Event(ROUTE_EVENT));
}

export function artifactHash(sessionId: string, artifactId: string, revision?: string): string {
  const base = `${ROUTE_PREFIX}${encodeURIComponent(sessionId)}/${encodeURIComponent(artifactId)}`;
  return revision ? `${base}/${encodeURIComponent(revision)}` : base;
}

export function parseArtifactRoute(hash: string): ArtifactRoute | null {
  if (!hash.startsWith(ROUTE_PREFIX)) return null;
  const [sid, aid, rev, ...rest] = hash.slice(ROUTE_PREFIX.length).split('/');
  if (!sid || !aid || rev === '' || rest.length) return null;
  try {
    const route: ArtifactRoute = { sessionId: decodeURIComponent(sid), artifactId: decodeURIComponent(aid) };
    if (rev) route.revision = decodeURIComponent(rev);
    return route;
  } catch {
    return null;
  }
}

// Metadata for artifacts opened from the gallery, whose session transcript may
// not be loaded: the full page falls back to it for the title and filename.
const known = new Map<string, { artifact: ArtifactEvent; sessionName?: string }>();
const MAX_KNOWN = 500;

export function rememberArtifact(sessionId: string, artifact: ArtifactEvent, sessionName?: string): void {
  known.set(`${sessionId}\u0000${artifact.artifactId}`, { artifact, sessionName });
  while (known.size > MAX_KNOWN) known.delete(known.keys().next().value as string);
}

export function knownArtifact(sessionId: string, artifactId: string): { artifact: ArtifactEvent; sessionName?: string } | undefined {
  return known.get(`${sessionId}\u0000${artifactId}`);
}

export function openArtifact(sessionId: string, artifactId: string, revision?: string): void {
  openArtifactSurface(artifactHash(sessionId, artifactId, revision));
}

function openArtifactSurface(hash: string): void {
  history.pushState({ tandemArtifact: true }, '', hash);
  window.dispatchEvent(new Event(ROUTE_EVENT));
}

// Switch the open artifact page to another revision without adding a history
// entry, so Back still returns to where the page was opened from.
export function showArtifactRevision(route: ArtifactRoute, revision: string): void {
  history.replaceState(history.state, '', artifactHash(route.sessionId, route.artifactId, revision));
  window.dispatchEvent(new Event(ROUTE_EVENT));
}

// Back to the chat: pop the entry openArtifact pushed, or, for a page opened
// directly from a link or reload, replace it so there is nothing to go back to.
export function closeArtifact(): void {
  if ((history.state as { tandemArtifact?: boolean } | null)?.tandemArtifact) {
    history.back();
    return;
  }
  history.replaceState(null, '', window.location.pathname + window.location.search);
  window.dispatchEvent(new Event(ROUTE_EVENT));
}

function subscribe(onChange: () => void): () => void {
  window.addEventListener('popstate', onChange);
  window.addEventListener('hashchange', onChange);
  window.addEventListener(ROUTE_EVENT, onChange);
  return () => {
    window.removeEventListener('popstate', onChange);
    window.removeEventListener('hashchange', onChange);
    window.removeEventListener(ROUTE_EVENT, onChange);
  };
}

/** The current hash, re-rendering on navigation. Parse it with parseArtifactRoute. */
export function useLocationHash(): string {
  return useSyncExternalStore(subscribe, () => window.location.hash);
}

export function artifactSurfaceOpen(): boolean {
  const hash = window.location.hash;
  return parseArtifactRoute(hash) !== null || parseDashboardRoute(hash) !== null;
}

function artifactUrl(sessionId: string, artifactId: string, revision?: string): string {
  const session = `/api/agents/${encodeURIComponent(sessionId)}`;
  return revision
    ? `${session}/artifacts/${encodeURIComponent(artifactId)}/${encodeURIComponent(revision)}`
    : `${session}/assets/${encodeURIComponent(artifactId)}`;
}

// Artifacts are content-addressed and immutable, so a fetched document is
// reused by every preview and the full page. Bounded so a long session full
// of large artifacts does not pin them all in memory.
const MAX_CACHED = 24;
const cache = new Map<string, Promise<string>>();

export function fetchArtifact(sessionId: string, artifactId: string, revision?: string): Promise<string> {
  const key = `${sessionId}\u0000${artifactId}\u0000${revision ?? ''}`;
  const hit = cache.get(key);
  if (hit) {
    cache.delete(key);
    cache.set(key, hit);
    return hit;
  }
  const token = storedToken();
  const pending = fetch(artifactUrl(sessionId, artifactId, revision), { headers: token ? { Authorization: `Bearer ${token}` } : {} })
    .then((response) => {
      if (!response.ok) throw new Error(response.status === 404 ? 'Artifact not found' : `Artifact fetch failed (${response.status})`);
      return response.text();
    });
  pending.catch(() => cache.delete(key));
  cache.set(key, pending);
  while (cache.size > MAX_CACHED) cache.delete(cache.keys().next().value as string);
  return pending;
}

export type ArtifactContent = { state: 'loading' } | { state: 'ready'; html: string } | { state: 'error'; message: string };

export function useArtifactContent(sessionId: string | undefined, artifactId: string, revision?: string, enabled = true): ArtifactContent {
  const [content, setContent] = useState<ArtifactContent>({ state: 'loading' });
  useEffect(() => {
    if (!sessionId || !enabled) return;
    let live = true;
    setContent({ state: 'loading' });
    fetchArtifact(sessionId, artifactId, revision)
      .then((html) => { if (live) setContent({ state: 'ready', html }); })
      .catch((error: unknown) => { if (live) setContent({ state: 'error', message: error instanceof Error ? error.message : String(error) }); });
    return () => { live = false; };
  }, [sessionId, artifactId, revision, enabled]);
  return content;
}

export function downloadArtifact(html: string, filename: string): void {
  const url = URL.createObjectURL(new Blob([html], { type: 'text/html' }));
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 0);
}

export function formatBytes(size: number): string {
  if (size < 1024) return `${size} B`;
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`;
  return `${(size / 1024 / 1024).toFixed(1)} MB`;
}

// The document an interactive artifact frame renders, with injected (markup for
// the frame's own use) ahead of the authored content. A srcdoc document inherits
// Tandem's base URL, so a plain `#section` link would navigate the frame to
// Tandem itself; an about:srcdoc base keeps it in the document. That base cannot
// resolve protocol-relative (`//cdn…`) URLs, so a document using them keeps the
// inherited one, as does a document that sets its own.
export function artifactDocument(html: string, injected = ''): string {
  // Keep an initial doctype first, including any leading whitespace/comments,
  // so injecting markup doesn't switch a standards-mode page to quirks.
  const offset = /^(?:[\t\n\f\r \uFEFF]|<!--[\s\S]*?-->)*<!doctype\b[^>]*>/i.exec(html)?.[0].length ?? 0;
  const keepsBase = /<base\s[^>]*\bhref\b/i.test(html) || /["'(=]\s*\/\/[a-z0-9]/i.test(html);
  return html.slice(0, offset) + injected + (keepsBase ? '' : '<base href="about:srcdoc">') + html.slice(offset);
}

// The sandbox for agent-authored HTML: scripts run, but without
// allow-same-origin the document has an opaque origin and cannot reach
// Tandem's storage (the bearer token), cookies, or DOM.
export const ARTIFACT_SANDBOX = 'allow-scripts allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox allow-downloads';
// The inline preview is a thumbnail: no dialogs, popups, or downloads.
export const ARTIFACT_PREVIEW_SANDBOX = 'allow-scripts';
