import { NEW_REPO_SESSION_PREFIX } from '../../newRepoSession';
import { NEW_PADDLER_SESSION_PREFIX } from '../../newPaddlerSession';

type CompletionToken = { start: number; end: number; query: string };

function isMentionBoundary(text: string, index: number): boolean {
  return index === 0 || /\s/.test(text[index - 1]);
}

// Finds a slash command only at the beginning of a message or after
// whitespace. This prevents ordinary paths such as src/foo from opening the
// command picker while still allowing slash commands on later lines. Names may
// be namespaced with ':' (omp advertises skills as `/skill:<name>`).
export function findSlashToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9_:-]/.test(text[i - 1])) i--;
  if (i === 0 || text[i - 1] !== '/' || !isMentionBoundary(text, i - 1)) return null;
  const query = text.slice(i, caret);
  if (!query) return null;
  return { start: i - 1, end: caret, query };
}

// File mentions are relative to the workspace, with ../ for its immediate
// parent and ~/ for the user's home directory. A token may be empty so typing
// "@" opens the root picker, and a trailing slash lists that directory.
export function findFileToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  // A completed path that needs quoting is written as @"path with spaces".
  // Keep it as one token so the completion UI does not get confused while the
  // user is editing the path.
  if (text[caret - 1] === '"') {
    const quote = text.lastIndexOf('"', caret - 2);
    if (quote > 0 && text[quote - 1] === '@' && isMentionBoundary(text, quote - 1)) {
      return { start: quote - 1, end: caret, query: text.slice(quote + 1, caret - 1) };
    }
  }
  let i = caret;
  while (i > 0 && /[A-Za-z0-9_./~ -]/.test(text[i - 1])) i--;
  if (i === 0 || text[i - 1] !== '@' || !isMentionBoundary(text, i - 1)) return null;
  return { start: i - 1, end: caret, query: text.slice(i, caret) };
}

// A `<prefix><host>/<segment>…` reference whose prefix ends in ':'; the token
// is whatever has been typed after the prefix so far. Its characters exclude
// ':' so it never overlaps a file token.
function findPrefixedToken(text: string, caret: number, prefix: string): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9._/-]/.test(text[i - 1])) i--;
  const start = i - prefix.length;
  if (start < 0 || text.slice(start, i) !== prefix || !isMentionBoundary(text, start)) return null;
  return { start, end: caret, query: text.slice(i, caret) };
}

// An agent mention is `@session:<host>/<agent>`.
export function findSessionToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, SESSION_MENTION_PREFIX);
}

// A standing paddler's mention is `@paddler:<host>/<slug>`.
export function findPaddlerToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, PADDLER_MENTION_PREFIX);
}

// A new paddler session reference is `@new-paddler-session:<host>/<slug>[/<name>]`.
export function findNewPaddlerSessionToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, NEW_PADDLER_SESSION_PREFIX);
}

export const SESSION_MENTION_PREFIX = '@session:';
export const PADDLER_MENTION_PREFIX = '@paddler:';

// A new-repo-session reference is `@new-repo-session:<host>/<repo>[:<profile>][/<name>]`;
// the token is whatever has been typed after the prefix so far.
export function findNewRepoSessionToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9._/:-]/.test(text[i - 1])) i--;
  // The scan crosses the prefix's own ':'; find the prefix inside it.
  const run = text.slice(i, caret);
  const prefix = NEW_REPO_SESSION_PREFIX.slice(1);
  if (!run.startsWith(prefix) || i === 0 || text[i - 1] !== '@' || !isMentionBoundary(text, i - 1)) return null;
  return { start: i - 1, end: caret, query: run.slice(prefix.length) };
}

export function fileCompletionRequest(query: string): { dir: string; filter: string } | null {
  if (query.startsWith('/') || (query.startsWith('~') && query !== '~' && !query.startsWith('~/')) || (!query.startsWith('~/') && query !== '~' && (query.startsWith('../../') || query === '../..' || query.split('/').slice(1).some((segment) => segment === '..')))) return null;
  const slash = query.lastIndexOf('/');
  return slash < 0
    ? { dir: '', filter: query }
    : { dir: query.slice(0, slash) || '.', filter: query.slice(slash + 1) };
}

// A highlighted token and the class that styles its kind.
type MentionSegment = string | { token: string; className: string };

// Splits text into plain runs and the kinds of composer tokens: known slash
// commands, agent and paddler references and workspace file mentions.
export function mentionSegments(text: string, names: Set<string>, asideSupport: boolean | null = false): MentionSegment[] {
  const parts: MentionSegment[] = [];
  const pattern = /\/[A-Za-z0-9_-]+(?::[A-Za-z0-9_-]+)*|@(?:new-repo-session:(?:[A-Za-z0-9._/:-]*[A-Za-z0-9_/-])?|(?:new-paddler-session|session|paddler):(?:[A-Za-z0-9._/-]*[A-Za-z0-9_/-])?|"[^"\n]*"|[A-Za-z0-9_./~-]+)/g;
  let previous = 0;
  for (let match = pattern.exec(text); match; match = pattern.exec(text)) {
    const start = match.index;
    const token = match[0];
    const isCommand = token[0] === '/';
    const isKnownCommand = isCommand && names.has(token.slice(1));
    // `/btw` is a transport-level aside, rather than an session-provided slash
    // command. It is only special at the start of a prompt (apart from leading
    // whitespace), matching the send path below exactly.
    const isAside = asideSupport === true
      && text.slice(0, start).trim() === ''
      && /^\/btw$/i.test(token)
      && (start + token.length === text.length || /\s/.test(text[start + token.length]));
    const isFileMention = token[0] === '@';
    if (!isMentionBoundary(text, start) || (!isKnownCommand && !isAside && !isFileMention)) continue;
    if (start > previous) parts.push(text.slice(previous, start));
    const className = isAside ? 'aside-mention'
      : token.startsWith(NEW_REPO_SESSION_PREFIX) ? 'mention-new-repo-session'
        : token.startsWith(NEW_PADDLER_SESSION_PREFIX) ? 'mention-new-paddler-session'
          : token.startsWith(SESSION_MENTION_PREFIX) ? 'mention-agent'
            : token.startsWith(PADDLER_MENTION_PREFIX) ? 'mention-paddler'
              : 'skill-mention';
    parts.push({ token, className });
    previous = start + token.length;
  }
  if (previous < text.length) parts.push(text.slice(previous));
  return parts;
}
