import { describe, expect, it } from 'vitest';
import { buildResumeGroups, FIELD, flattenGroups, QUALITY, sessionKey } from './resume';
import type { SessionView } from './store';
import type { ResumableSession, SessionSearchResult } from './wire';

function session(overrides: Partial<ResumableSession> = {}): ResumableSession {
  return {
    externalSessionId: 'session-1',
    source: 'history',
    agent: 'pi',
    cwd: '/src/tandem',
    repo: 'tandem',
    repoPath: '/src/tandem',
    title: 'Deployment session',
    updatedAt: '2026-01-01T00:00:00Z',
    resumable: true,
    ...overrides,
  };
}

function agent(overrides: Partial<SessionView> = {}): SessionView {
  return {
    id: 'session-1',
    name: 'Live agent',
    agent: 'claude',
    status: 'working',
    workspace: { kind: 'worktree', repo: 'tandem', repoPath: '/src/tandem', branch: 'feature', cwd: '/wt/feature' },
    ...overrides,
  } as SessionView;
}

function result(value: ResumableSession, text: string, hitCount = 1): SessionSearchResult {
  return {
    session: value,
    score: -1,
    hits: Array.from({ length: hitCount }, (_, index) => ({
      entryId: `${value.externalSessionId}-entry-${index}`,
      role: index ? 'assistant' : 'user',
      match: { text: `${text} ${index}`, highlights: [{ start: 0, end: Array.from(text).length }] },
    })),
  };
}

describe('buildResumeGroups grouping', () => {
  it('keeps same session identifiers on different hosts distinct', () => {
    const local = session({ externalSessionId: 'same' });
    const remote = session({ externalSessionId: 'same', hostId: 'worker-1', hostName: 'Build host' });
    expect(sessionKey(local)).not.toBe(sessionKey(remote));
    expect(flattenGroups(buildResumeGroups('', [local, remote], [], []))).toHaveLength(2);
  });

  it('groups sessions by repository', () => {
    const groups = buildResumeGroups(
      '',
      [
        session({ externalSessionId: 'a' }),
        session({ externalSessionId: 'b', repo: 'outpost', repoPath: '/src/outpost', cwd: '/src/outpost' }),
        session({ externalSessionId: 'c' }),
      ],
      [],
      [],
    );
    expect(groups.map((group) => [group.repo, group.entries.length])).toEqual([
      ['tandem', 2],
      ['outpost', 1],
    ]);
  });

  it('groups worktree sessions under their source repo, not their checkout dir', () => {
    const groups = buildResumeGroups(
      '',
      [session({ externalSessionId: 'wt', cwd: '/home/me/.tandem/worktrees/tandem/meitner-336' })],
      [],
      [],
    );
    expect(groups).toHaveLength(1);
    expect(groups[0].repo).toBe('tandem');
  });

  it('falls back to the working directory when no repo was attributed', () => {
    const groups = buildResumeGroups('', [session({ repo: undefined, repoPath: undefined, cwd: '/tmp/scratch' })], [], []);
    expect(groups[0].repo).toBe('scratch');
    expect(groups[0].repoKey).toBe('/tmp/scratch');
  });
});

describe('buildResumeGroups ranking', () => {
  it('ranks a session-name match above a repo match above a transcript match', () => {
    const named = session({ externalSessionId: 'named', title: 'refactor the parser', repo: 'alpha', repoPath: '/alpha' });
    const repoMatch = session({ externalSessionId: 'repo', title: 'unrelated', repo: 'refactor-tools', repoPath: '/refactor-tools' });
    const transcript = session({ externalSessionId: 'transcript', title: 'unrelated', repo: 'beta', repoPath: '/beta' });
    const entries = flattenGroups(
      buildResumeGroups('refactor', [named, repoMatch, transcript], [], [result(transcript, 'refactor')]),
    );
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['named', 'repo', 'transcript']);
    expect(entries.map((entry) => entry.field)).toEqual([FIELD.NAME, FIELD.REPO, FIELD.TRANSCRIPT]);
  });

  it('keeps a name match at the top tier even when it also has transcript hits', () => {
    const both = session({ externalSessionId: 'both', title: 'deployment notes' });
    const [entry] = flattenGroups(buildResumeGroups('deployment', [both], [], [result(both, 'deployment', 2)]));
    expect(entry.field).toBe(FIELD.NAME);
    expect(entry.hits).toHaveLength(2);
  });

  it('preserves the daemon relevance order within the transcript tier', () => {
    const first = session({ externalSessionId: 'first', title: 'aaa' });
    const second = session({ externalSessionId: 'second', title: 'bbb' });
    const entries = flattenGroups(
      buildResumeGroups('needle', [], [], [result(first, 'needle'), result(second, 'needle')]),
    );
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['first', 'second']);
  });

  it('ranks by kind of match across hosts before any host order', () => {
    const hit = (id: string, hostId: string | undefined, extra: Partial<SessionSearchResult['hits'][number]>): SessionSearchResult => {
      const value = result(session({ externalSessionId: id, title: 'zzz', hostId }), 'text');
      value.hits[0] = { ...value.hits[0], ...extra };
      return value;
    };
    // This host's whole list precedes the remote host's, as in the store.
    const results = [
      hit('local-words', undefined, {}),
      hit('local-meaning-1', undefined, { semantic: true }),
      hit('local-meaning-2', undefined, { semantic: true }),
      hit('remote-exact', 'laptop', { phrase: 'exact' }),
      hit('remote-meaning', 'laptop', { semantic: true }),
      hit('remote-passage', 'laptop', { phrase: 'passage' }),
    ];
    const partialTitle = session({ externalSessionId: 'partial-title', title: 'unneedled' });
    const wordTitle = session({ externalSessionId: 'word-title', title: 'a needle' });
    const entries = flattenGroups(buildResumeGroups('needle', [partialTitle, wordTitle], [], results));
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual([
      'word-title', 'remote-exact', 'remote-passage', 'partial-title', 'local-words', 'remote-meaning', 'local-meaning-1', 'local-meaning-2',
    ]);
  });

  it('matches a quoted query against titles without its quotes, and never loosely', () => {
    const titled = session({ externalSessionId: 'titled', title: 'the deploy script' });
    const loose = session({ externalSessionId: 'loose', title: 'd e p l o y s c r i p t', repo: 'x', repoPath: '/x', cwd: '/x' });
    const ids = (query: string) => flattenGroups(buildResumeGroups(query, [titled, loose], [], [])).map((entry) => entry.session.externalSessionId);
    expect(ids('"deploy script"')).toEqual(['titled']);
    expect(ids('“deploy script”')).toEqual(['titled']);
  });

  it('drops sessions that match nothing', () => {
    const entries = flattenGroups(buildResumeGroups('zzzz', [session()], [], []));
    expect(entries).toHaveLength(0);
  });

  it('still finds a session by branch or agent', () => {
    const byBranch = session({ externalSessionId: 'branch', title: 'unrelated', branch: 'meitner' });
    const [entry] = flattenGroups(buildResumeGroups('meitner', [byBranch], [], []));
    expect(entry.session.externalSessionId).toBe('branch');
    expect(entry.field).toBe(FIELD.CONTEXT);
  });

  it('ranks an incidental subsequence in a title below a transcript hit', () => {
    // "Trim And Deduplicate Empty Metadata" contains t-a-n-d-e-m as a
    // subsequence; a real transcript hit is the better answer.
    const accidental = session({ externalSessionId: 'accidental', title: 'Trim And Deduplicate Empty Metadata', repo: 'alpha', repoPath: '/alpha', cwd: '/alpha' });
    const transcript = session({ externalSessionId: 'transcript', title: 'unrelated', repo: 'beta', repoPath: '/beta', cwd: '/beta' });
    const entries = flattenGroups(
      buildResumeGroups('tandem', [accidental, transcript], [], [result(transcript, 'tandem')]),
    );
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['transcript', 'accidental']);
    expect(entries[1].quality).toBe(QUALITY.FUZZY);
  });

  it('brings an exact repo match to the top over a junk subsequence in a title', () => {
    // The reported bug: strict field tiering let any title that merely contained
    // the query as a subsequence outrank the repo the user actually named.
    const accidental = session({
      externalSessionId: 'accidental',
      title: 'Trim And Deduplicate Empty Metadata',
      repo: 'alpha',
      repoPath: '/alpha',
      cwd: '/alpha',
    });
    const exactRepo = session({ externalSessionId: 'exact', title: 'unrelated', repo: 'tandem', repoPath: '/src/tandem' });
    const groups = buildResumeGroups('tandem', [accidental, exactRepo], [], []);
    expect(groups[0].repo).toBe('tandem');
    expect(groups[0].entries[0].quality).toBe(QUALITY.EXACT);
    expect(flattenGroups(groups).map((entry) => entry.session.externalSessionId)).toEqual(['exact', 'accidental']);
  });

  it('prefers an exact session name over an exact repo name', () => {
    const named = session({ externalSessionId: 'named', title: 'tandem', repo: 'alpha', repoPath: '/alpha' });
    const repoMatch = session({ externalSessionId: 'repo', title: 'unrelated', repo: 'tandem', repoPath: '/tandem' });
    const entries = flattenGroups(buildResumeGroups('tandem', [named, repoMatch], [], []));
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['named', 'repo']);
  });

  it('sorts a repo group by its best individual match', () => {
    // The "outpost" group leads because one of its sessions matches exactly,
    // even though the other repo holds more (weaker) matches.
    const weakA = session({ externalSessionId: 'weak-a', title: 'deploy pipeline', repo: 'alpha', repoPath: '/alpha' });
    const weakB = session({ externalSessionId: 'weak-b', title: 'deploy runner', repo: 'alpha', repoPath: '/alpha' });
    const strong = session({ externalSessionId: 'strong', title: 'deploy', repo: 'outpost', repoPath: '/outpost' });
    const groups = buildResumeGroups('deploy', [weakA, weakB, strong], [], []);
    expect(groups.map((group) => group.repo)).toEqual(['outpost', 'alpha']);
    expect(groups[1].entries).toHaveLength(2);
  });

  it('lists a repo\'s loose matches below another repo\'s real ones', () => {
    const inRepo = (id: string, repo: string, extra: Partial<SessionSearchResult['hits'][number]>): SessionSearchResult => {
      const value = result(session({ externalSessionId: id, title: 'zzz', repo, repoPath: `/${repo}` }), 'text');
      Object.assign(value.hits[0], extra);
      return value;
    };
    const groups = buildResumeGroups('some pasted words', [], [], [
      inRepo('alpha-exact', 'alpha', { phrase: 'exact' }),
      inRepo('alpha-meaning', 'alpha', { semantic: true }),
      inRepo('beta-exact', 'beta', { phrase: 'exact' }),
    ]);
    expect(groups.map((group) => [group.repo, ...group.entries.map((entry) => entry.session.externalSessionId)])).toEqual([
      ['alpha', 'alpha-exact'], ['beta', 'beta-exact'], ['alpha', 'alpha-meaning'],
    ]);
  });

  it('prefers a prefix match over a mid-word one', () => {
    const prefix = session({ externalSessionId: 'prefix', title: 'deploy the daemon', repo: 'alpha', repoPath: '/alpha' });
    const midWord = session({ externalSessionId: 'mid', title: 'redeploy the daemon', repo: 'beta', repoPath: '/beta' });
    const entries = flattenGroups(buildResumeGroups('deploy', [prefix, midWord], [], []));
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['prefix', 'mid']);
  });

  it('orders by recency, active first, with no query', () => {
    const old = session({ externalSessionId: 'old', updatedAt: '2020-01-01T00:00:00Z' });
    const recent = session({ externalSessionId: 'recent', updatedAt: '2026-06-01T00:00:00Z' });
    const entries = flattenGroups(buildResumeGroups('', [old, recent], [agent()], []));
    expect(entries.map((entry) => entry.session.externalSessionId || entry.liveAgentId)).toEqual(['session-1', 'recent', 'old']);
  });

  it('ranks tracked sessions and repo groups first with no query, keeping untracked ones', () => {
    const scratch = session({ externalSessionId: 'scratch', repo: 'tmp', repoPath: '/tmp/scratch', updatedAt: '2026-06-01T00:00:00Z' });
    const tracked = session({ externalSessionId: 'tracked', tracked: true, updatedAt: '2020-01-01T00:00:00Z' });
    const groups = buildResumeGroups('', [scratch, tracked], [], []);
    expect(groups.map((group) => group.repo)).toEqual(['tandem', 'tmp']);
    expect(flattenGroups(groups).map((entry) => entry.session.externalSessionId)).toEqual(['tracked', 'scratch']);
  });

  it('ranks tracked above untracked only within equal match quality', () => {
    const untrackedExact = session({ externalSessionId: 'untracked-exact', title: 'deploy', repo: 'tmp', repoPath: '/tmp/a' });
    const untrackedPrefix = session({ externalSessionId: 'untracked-prefix', title: 'deploy runner', repo: 'tmp', repoPath: '/tmp/b' });
    const trackedPrefix = session({ externalSessionId: 'tracked-prefix', title: 'deploy pipeline', tracked: true });
    const entries = flattenGroups(buildResumeGroups('deploy', [untrackedPrefix, trackedPrefix, untrackedExact], [], []));
    expect(entries.map((entry) => entry.session.externalSessionId)).toEqual(['untracked-exact', 'tracked-prefix', 'untracked-prefix']);
  });
});

describe('buildResumeGroups active sessions', () => {
  it('marks a catalog session live when a running agent owns it', () => {
    const owned = session({ externalSessionId: 'owned', sessionId: 'session-1', live: true, source: 'tandem' });
    const entries = flattenGroups(buildResumeGroups('', [owned], [agent()], []));
    expect(entries).toHaveLength(1);
    expect(entries[0].liveAgentId).toBe('session-1');
    expect(entries[0].session.status).toBe('working');
  });

  it('synthesizes a row for a running agent the catalog does not list', () => {
    const entries = flattenGroups(buildResumeGroups('', [], [agent({ id: 'fresh', name: 'Fresh agent' })], []));
    expect(entries).toHaveLength(1);
    expect(entries[0].liveAgentId).toBe('fresh');
    expect(entries[0].session.title).toBe('Fresh agent');
  });

  it('does not duplicate an agent that already has a catalog row', () => {
    const owned = session({ externalSessionId: 'owned', sessionId: 'session-1' });
    const groups = buildResumeGroups('', [owned], [agent()], []);
    expect(flattenGroups(groups)).toHaveLength(1);
  });

  it('puts the session with exactly the searched ID first', () => {
    const wanted = session({ externalSessionId: 'x', sessionId: 'dev-9', title: 'Old work' });
    const longer = session({ externalSessionId: 'y', sessionId: 'dev-93', title: 'dev-9 follow-up', updatedAt: '2026-02-01T00:00:00Z' });
    const entries = flattenGroups(buildResumeGroups('dev-9', [longer, wanted], [], []));
    expect(entries.map((entry) => entry.session.sessionId)).toEqual(['dev-9', 'dev-93']);
  });

  it('finds an active session by name like any other', () => {
    const entries = flattenGroups(buildResumeGroups('fresh', [], [agent({ id: 'fresh', name: 'Fresh agent' })], []));
    expect(entries.map((entry) => entry.liveAgentId)).toEqual(['fresh']);
  });
});
