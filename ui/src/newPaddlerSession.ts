// `@new-paddler-session:<host>/<slug>[/<name>]` prompt references: on send the
// daemon spawns a fresh session of the paddler, rewrites the reference to that
// session's `@session:` ref and links it to the prompting session.

export const NEW_PADDLER_SESSION_PREFIX = '@new-paddler-session:';

// The part of a reference typed so far, split at its separators. `slug` is
// undefined until a '/' follows the host, and `name` until a second '/' does.
export interface NewPaddlerSessionQuery {
  host: string;
  slug?: string;
  name?: string;
}

export function parseNewPaddlerSessionQuery(query: string): NewPaddlerSessionQuery {
  const slash = query.indexOf('/');
  if (slash < 0) return { host: query };
  const host = query.slice(0, slash);
  const rest = query.slice(slash + 1);
  const nameSlash = rest.indexOf('/');
  if (nameSlash < 0) return { host, slug: rest };
  return { host, slug: rest.slice(0, nameSlash), name: rest.slice(nameSlash + 1) };
}
