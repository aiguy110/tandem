// `@new-repo-session:<host>/<repo>[:<profile>][/<name>]` prompt references
// (docs/agent-messaging.md, "Spawning agents from a prompt"). The daemon
// computes repository and profile slugs; the UI only completes them.

import type { Profile } from './wire';

export const NEW_REPO_SESSION_PREFIX = '@new-repo-session:';

// The part of a reference typed so far, split at its separators. `profile`
// is undefined until a ':' follows the repository, and `name` until a
// second '/' does.
export interface NewRepoSessionQuery {
  host: string;
  repo?: string;
  profile?: string;
  name?: string;
}

export function parseNewRepoSessionQuery(query: string): NewRepoSessionQuery {
  const slash = query.indexOf('/');
  if (slash < 0) return { host: query };
  const host = query.slice(0, slash);
  let rest = query.slice(slash + 1);
  let name: string | undefined;
  const nameSlash = rest.indexOf('/');
  if (nameSlash >= 0) {
    name = rest.slice(nameSlash + 1);
    rest = rest.slice(0, nameSlash);
  }
  const colon = rest.indexOf(':');
  if (colon < 0) return { host, repo: rest, name };
  return { host, repo: rest.slice(0, colon), profile: rest.slice(colon + 1), name };
}

// A profile's launch settings in one line, matching the daemon's candidate
// list: `claude/acp, opus, high effort, bypass, browser profile`.
export function profileSettings(profile: Profile): string {
  const launcher = profile.harness && profile.harness !== profile.agent
    ? [profile.agent, profile.harness].filter(Boolean).join('/')
    : profile.agent;
  return [
    launcher,
    profile.model,
    profile.effort && `${profile.effort} effort`,
    profile.permission,
    profile.snapshotId && 'browser profile',
  ].filter(Boolean).join(', ');
}
