// Links to a session: `#/session/<id>` opens Tandem with that session focused.
// The ID is as this Tandem knows it, so another host's session has its
// `fed~<host>~<id>` form. The daemon builds the same links (internal/telegram).
// This module imports nothing, because the store reads the route while loading.

const SESSION_PREFIX = '#/session/';

export function parseSessionRoute(hash: string): string | null {
  if (!hash.startsWith(SESSION_PREFIX)) return null;
  try {
    const id = decodeURIComponent(hash.slice(SESSION_PREFIX.length));
    return id && !id.includes('/') ? id : null;
  } catch {
    return null;
  }
}

export function sessionHash(id: string): string {
  return `${SESSION_PREFIX}${encodeURIComponent(id)}`;
}

export function sessionUrl(id: string): string {
  return `${location.origin}${location.pathname}${sessionHash(id)}`;
}
