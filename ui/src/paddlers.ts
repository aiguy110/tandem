// Standing-paddler helpers shared by the rail section and its modals
// (docs/orchestration.md, "Sessions and paddlers").

import { LOCAL_HOST_ID, isLocalHost } from './store';
import type { SessionView } from './store';
import type { FederationHost, PaddlerView } from './wire';
import { sessionRoute } from './messaging';

export const PADDLER_SLUG = /^[a-z0-9][a-z0-9-]{0,47}$/;
// MEMORY.md cap (docs/orchestration.md); hosts report their own in memoryLimit.
export const DEFAULT_MEMORY_LIMIT = 12288;

// The rail session for a host-local session ID on a host (route ID, 'local' for this daemon).
export function railSession(sessions: Record<string, SessionView>, hostId: string, sessionId: string | undefined): SessionView | undefined {
  if (!sessionId) return undefined;
  if (isLocalHost(hostId)) return sessions[sessionId];
  const namespaced = sessions[`fed~${hostId}~${sessionId}`];
  if (namespaced) return namespaced;
  // Older daemons used a base64-encoded rail ID.
  for (const id in sessions) {
    const session = sessions[id];
    const route = sessionRoute(session);
    if (route.sessionId === sessionId && route.hostId === hostId) return session;
  }
}

// The repository a paddler's sessions start in by default, as the daemon picks
// it (workspaceFor in internal/paddler/threads.go).
export function paddlerRepo(paddler: PaddlerView): string {
  return paddler.defaultRepo || paddler.workspaces[0] || paddler.homeRepo;
}

export function hostLabel(hosts: FederationHost[], hostId: string): string {
  if (isLocalHost(hostId)) {
    const local = hosts.find((candidate) => candidate.local || candidate.id === LOCAL_HOST_ID);
    // The local host is named "This host" unless the operator renamed it; the
    // machine's hostname says more than that default.
    return local?.name && local.name !== 'This host' ? local.name : local?.hostname || 'This host';
  }
  const host = hosts.find((candidate) => candidate.id === hostId);
  return host?.name || host?.hostname || hostId;
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  return `${(bytes / 1024).toFixed(bytes < 10 * 1024 ? 1 : 0)} KB`;
}

// "3m ago" style, from an RFC3339 timestamp.
export function relativeTime(at: string | undefined, now = Date.now()): string {
  const ms = at ? Date.parse(at) : NaN;
  if (!Number.isFinite(ms)) return 'no activity';
  const seconds = Math.max(0, Math.floor((now - ms) / 1000));
  if (seconds < 60) return 'just now';
  if (seconds < 3_600) return `${Math.floor(seconds / 60)}m ago`;
  if (seconds < 86_400) return `${Math.floor(seconds / 3_600)}h ago`;
  return `${Math.floor(seconds / 86_400)}d ago`;
}

// The `name` field of paddler.md's frontmatter, when present.
export function frontmatterName(paddlerMd: string): string | undefined {
  const match = /^---[ \t]*\r?\n([\s\S]*?)^---[ \t]*\r?$/m.exec(paddlerMd);
  if (match?.index !== 0) return undefined;
  // Display preview, not validation: the daemon parses the edited YAML.
  const name = /^name:[ \t]*(.*)$/m.exec(match[1])?.[1].trim();
  if (!name || name.startsWith('#')) return undefined;
  return /^(['"])(.*?)\1(?:[ \t]+#.*)?$/.exec(name)?.[2] ?? name.replace(/[ \t]+#.*$/, '');
}
