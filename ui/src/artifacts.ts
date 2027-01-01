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
import type { SessionEvent } from './wire';

export type ArtifactEvent = Extract<SessionEvent, { kind: 'artifact' }>;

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
// Either may end in `?<params>`, a query string that only the dashboard reads.
export interface DashboardRoute {
  hostId?: string;
  slug: string;
  params?: string;
}

export function parseDashboardRoute(hash: string): DashboardRoute | null {
  if (!hash.startsWith(DASHBOARD_PREFIX)) return null;
  const query = hash.indexOf('?');
  const params = query < 0 ? '' : hash.slice(query + 1);
  const parts = hash.slice(DASHBOARD_PREFIX.length, query < 0 ? undefined : query).split('/');
  if (parts.length > 2 || parts.some((part) => !part)) return null;
  try {
    const [hostId, slug] = parts.length === 2 ? parts.map(decodeURIComponent) : [undefined, decodeURIComponent(parts[0])];
    if (slug.includes('/') || hostId?.includes('/') || hostId === LOCAL_HOST_ID) return null;
    return { ...(hostId ? { hostId } : {}), slug, ...(params ? { params } : {}) };
  } catch {
    return null;
  }
}

export function sameDashboard(route: DashboardRoute | null | undefined, hostId: string | undefined, slug: string): boolean {
  return !!route && route.slug === slug && (route.hostId ?? LOCAL_HOST_ID) === (hostId ?? LOCAL_HOST_ID);
}

export function openDashboard(slug: string, hostId?: string, params?: string): void {
  const host = hostId && hostId !== LOCAL_HOST_ID ? `${encodeURIComponent(hostId)}/` : '';
  openArtifactSurface(`${DASHBOARD_PREFIX}${host}${encodeURIComponent(slug)}${params ? `?${params}` : ''}`);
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
  clearRoute();
}

// Drops the hash route without adding or popping a history entry.
export function clearRoute(): void {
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
const cache = new Map<string, Promise<ArtifactBody>>();

/** An artifact's document: HTML to run in a sandboxed frame, or a PDF. */
export type ArtifactBody = { html: string; pdf?: undefined } | { pdf: Blob; html?: undefined };

export function fetchArtifact(sessionId: string, artifactId: string, revision?: string): Promise<ArtifactBody> {
  const key = `${sessionId}\u0000${artifactId}\u0000${revision ?? ''}`;
  const hit = cache.get(key);
  if (hit) {
    cache.delete(key);
    cache.set(key, hit);
    return hit;
  }
  const token = storedToken();
  const pending = fetch(artifactUrl(sessionId, artifactId, revision), { headers: token ? { Authorization: `Bearer ${token}` } : {} })
    .then(async (response): Promise<ArtifactBody> => {
      if (!response.ok) throw new Error(response.status === 404 ? 'Artifact not found' : `Artifact fetch failed (${response.status})`);
      // The daemon decides the type from the content, so it also holds for
      // links whose metadata is not loaded.
      return response.headers.get('Content-Type')?.startsWith('application/pdf')
        ? { pdf: await response.blob() }
        : { html: await response.text() };
    });
  pending.catch(() => cache.delete(key));
  cache.set(key, pending);
  while (cache.size > MAX_CACHED) cache.delete(cache.keys().next().value as string);
  return pending;
}

export type ArtifactContent = { state: 'loading' } | ({ state: 'ready' } & ArtifactBody) | { state: 'error'; message: string };

export function useArtifactContent(sessionId: string | undefined, artifactId: string, revision?: string, enabled = true): ArtifactContent {
  const key = sessionId && `${sessionId}\u0000${artifactId}\u0000${revision ?? ''}`;
  const [loaded, setLoaded] = useState<{ key: string; content: ArtifactContent }>();
  useEffect(() => {
    if (!sessionId || !enabled || !key) return;
    let live = true;
    fetchArtifact(sessionId, artifactId, revision)
      .then((body) => { if (live) setLoaded({ key, content: { state: 'ready', ...body } }); })
      .catch((error: unknown) => { if (live) setLoaded({ key, content: { state: 'error', message: error instanceof Error ? error.message : String(error) } }); });
    return () => { live = false; };
  }, [sessionId, artifactId, revision, enabled, key]);
  return loaded && loaded.key === key ? loaded.content : { state: 'loading' };
}

export function downloadArtifact(body: ArtifactBody, filename: string): void {
  const url = URL.createObjectURL(body.pdf ?? new Blob([body.html], { type: 'text/html' }));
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

// The inline preview is a thumbnail: no dialogs, popups, or downloads.
export const ARTIFACT_PREVIEW_SANDBOX = 'allow-scripts';
