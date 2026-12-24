import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { SessionSearchProgress, SessionView } from '../store';
import type { ResumableSession, SessionSearchResult } from '../wire';
import { ResumePalette } from './ResumePalette';

const PLACEHOLDER = 'Resume a session — name, repo, or transcript…';

function session(overrides: Partial<ResumableSession> = {}): ResumableSession {
  return {
    externalSessionId: 'session-1',
    source: 'history',
    agent: 'pi',
    cwd: '/repo',
    repo: 'repo',
    repoPath: '/repo',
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
    workspace: { kind: 'worktree', repo: 'repo', repoPath: '/repo', branch: 'feature', cwd: '/wt/feature' },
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

function found(results: SessionSearchResult[]): SessionSearchProgress {
  return { results, pendingHosts: [], failures: [] };
}

function setup(state: Partial<ReturnType<typeof useStore.getState>>) {
  useStore.setState({
    resumeCatalog: { sessions: [], adapters: [] },
    resumeLoading: false,
    sessions: {},
    order: [],
    searchSessions: vi.fn().mockResolvedValue(found([])),
    reloadSessions: vi.fn(),
    historyUpdate: { revision: 0, hostId: 'local' },
    resumeSession: vi.fn().mockResolvedValue({}),
    focus: vi.fn(),
    setPane: vi.fn(),
    setModal: vi.fn(),
    ...state,
  });
}

// jsdom does not implement scrollIntoView, which the palette calls to keep the
// keyboard selection visible across long grouped lists.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe('ResumePalette', () => {
  it('groups rows under a repository heading', () => {
    setup({
      resumeCatalog: {
        sessions: [
          session(),
          session({ externalSessionId: 'other', repo: 'outpost', repoPath: '/outpost', updatedAt: '2020-01-01T00:00:00Z' }),
        ],
        adapters: [],
      },
    });
    const view = render(<ResumePalette />);
    const headings = [...view.container.querySelectorAll('.resume-repo')].map((node) => node.textContent);
    expect(headings).toEqual(['repo', 'outpost']);
  });

  it('badges an active session and focuses it instead of resuming', () => {
    const focus = vi.fn();
    const resumeSession = vi.fn();
    const setPane = vi.fn();
    const setModal = vi.fn();
    setup({
      resumeCatalog: { sessions: [session({ externalSessionId: 'owned', sessionId: 'session-1', source: 'tandem' })], adapters: [] },
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focus,
      resumeSession,
      setPane,
      setModal,
    });
    const view = render(<ResumePalette />);
    expect(view.container.querySelector('.resume-badge')?.textContent).toBe('active');
    fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'Enter' });
    expect(focus).toHaveBeenCalledWith('session-1');
    expect(setPane).toHaveBeenCalledWith('chat');
    expect(setModal).toHaveBeenCalledWith('none');
    expect(resumeSession).not.toHaveBeenCalled();
  });

  it('resumes a closed session', async () => {
    const target = session();
    const resumeSession = vi.fn().mockResolvedValue({});
    setup({ resumeCatalog: { sessions: [target], adapters: [] }, resumeSession });
    const view = render(<ResumePalette />);
    expect(view.container.querySelector('.resume-badge')).toBeNull();
    await act(async () => {
      fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'Enter' });
    });
    expect(resumeSession).toHaveBeenCalledWith(target);
  });

  it('rejects stale out-of-order search responses', async () => {
    vi.useFakeTimers();
    const resolvers = new Map<string, (value: SessionSearchProgress) => void>();
    setup({
      searchSessions: vi.fn((query: string) => new Promise<SessionSearchProgress>((resolve) => resolvers.set(query, resolve))),
    });
    const view = render(<ResumePalette />);
    const input = screen.getByPlaceholderText(PLACEHOLDER);

    fireEvent.change(input, { target: { value: 'old' } });
    await act(async () => vi.advanceTimersByTime(125));
    fireEvent.change(input, { target: { value: 'new' } });
    await act(async () => vi.advanceTimersByTime(125));

    await act(async () => resolvers.get('new')!(found([result(session({ externalSessionId: 'new', title: 'zzz' }), 'new context')])));
    expect(view.container.textContent).toContain('new context');
    await act(async () => resolvers.get('old')!(found([result(session({ externalSessionId: 'old', title: 'zzz' }), 'old context')])));
    expect(view.container.textContent).toContain('new context');
    expect(view.container.textContent).not.toContain('old context');
  });

  it('shows results as hosts answer, keeps the chosen row, and cancels on a new query', async () => {
    vi.useFakeTimers();
    let options: Parameters<ReturnType<typeof useStore.getState>['searchSessions']>[2];
    setup({ searchSessions: vi.fn((_query, _host, given) => { options = given; return new Promise<SessionSearchProgress>(() => {}); }) });
    const view = render(<ResumePalette />);
    const input = screen.getByPlaceholderText(PLACEHOLDER);
    fireEvent.change(input, { target: { value: 'needle' } });
    await act(async () => vi.advanceTimersByTime(125));

    const local = [result(session({ externalSessionId: 'a', title: 'aaa' }), 'needle'), result(session({ externalSessionId: 'b', title: 'bbb' }), 'needle')];
    act(() => options!.onUpdate!({ results: local, pendingHosts: ['laptop'], failures: [] }));
    expect(view.container.textContent).toContain('Still searching laptop');
    fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'ArrowDown' });
    expect(view.container.querySelector('.resume-row.sel')?.textContent).toContain('bbb');

    const exact = result(session({ externalSessionId: 'c', title: 'ccc', hostId: 'laptop' }), 'needle');
    exact.hits[0].phrase = 'exact';
    act(() => options!.onUpdate!({ results: [...local, exact], pendingHosts: [], failures: [{ host: 'desktop', error: 'offline' }] }));
    expect(view.container.querySelector('.resume-row')?.textContent).toContain('exact match');
    expect(view.container.querySelector('.resume-row.sel')?.textContent).toContain('bbb');
    expect(view.container.textContent).toContain('desktop (offline)');

    const { signal } = options!;
    fireEvent.change(input, { target: { value: 'needle two' } });
    expect(signal!.aborted).toBe(true);
  });

  it('does not resume a history-only row', () => {
    const resumeSession = vi.fn();
    setup({
      resumeCatalog: {
        sessions: [session({ resumable: false, historyOnly: true, resumeError: 'No resume adapter is configured.' })],
        adapters: [],
      },
      resumeSession,
    });
    const view = render(<ResumePalette />);
    fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'Enter' });
    expect(resumeSession).not.toHaveBeenCalled();
    expect(view.container.textContent).toContain('No resume adapter is configured.');
  });

  it('Enter opens the grouped session rather than an individual hit', async () => {
    vi.useFakeTimers();
    const target = session({ title: 'zzz' });
    const resumeSession = vi.fn().mockResolvedValue({});
    setup({ searchSessions: vi.fn().mockResolvedValue(found([result(target, 'needle', 2)])), resumeSession });
    const view = render(<ResumePalette />);
    fireEvent.change(screen.getByPlaceholderText(PLACEHOLDER), { target: { value: 'needle' } });
    await act(async () => {
      vi.advanceTimersByTime(125);
      await Promise.resolve();
    });
    fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'Enter' });
    expect(resumeSession).toHaveBeenCalledTimes(1);
    expect(resumeSession).toHaveBeenCalledWith(target);
  });

  it('shows the session name and only the match-centered transcript excerpt', async () => {
    vi.useFakeTimers();
    const target = session({ title: 'Named from the Agents rail' });
    const searchResult = result(target, 'needle');
    searchResult.hits[0].before = { text: '<recommended_plugins>unrelated transcript beginning', highlights: [] };
    searchResult.hits[0].after = { text: 'unrelated following message', highlights: [] };
    setup({ searchSessions: vi.fn().mockResolvedValue(found([searchResult])) });
    const view = render(<ResumePalette />);
    fireEvent.change(screen.getByPlaceholderText(PLACEHOLDER), { target: { value: 'needle' } });
    await act(async () => {
      vi.advanceTimersByTime(125);
      await Promise.resolve();
    });
    expect(view.container.querySelector('.resume-title')?.textContent).toContain('Named from the Agents rail');
    expect(view.container.querySelector('.history-hit')?.textContent).toContain('needle');
    expect(view.container.textContent).not.toContain('recommended_plugins');
    expect(view.container.textContent).not.toContain('unrelated following message');
  });

  it('labels a hit found in a subagent transcript of the listed session', async () => {
    vi.useFakeTimers();
    const searchResult = result(session(), 'needle', 2);
    searchResult.hits[1].subagent = 'Explore';
    setup({ searchSessions: vi.fn().mockResolvedValue(found([searchResult])) });
    const view = render(<ResumePalette />);
    fireEvent.change(screen.getByPlaceholderText(PLACEHOLDER), { target: { value: 'needle' } });
    await act(async () => {
      vi.advanceTimersByTime(125);
      await Promise.resolve();
    });
    const hits = view.container.querySelectorAll('.history-hit');
    expect(hits[0].textContent).not.toContain('in subagent');
    expect(hits[1].textContent).toContain('in subagent Explore');
  });

  it('arrow keys walk rows across repository groups', () => {
    setup({
      resumeCatalog: {
        sessions: [session({ externalSessionId: 'a' }), session({ externalSessionId: 'b', repo: 'outpost', repoPath: '/outpost' })],
        adapters: [],
      },
    });
    const view = render(<ResumePalette />);
    const modal = view.container.querySelector('.modal')!;
    expect(view.container.querySelectorAll('.resume-row')[0].className).toContain('sel');
    fireEvent.keyDown(modal, { key: 'ArrowDown' });
    expect(view.container.querySelectorAll('.resume-row')[1].className).toContain('sel');
  });

  it('re-lists in place on a history update and keeps the selected row', async () => {
    vi.useFakeTimers();
    const reloadSessions = vi.fn();
    const first = session({ externalSessionId: 'first', title: 'First', updatedAt: '2026-02-01T00:00:00Z' });
    const second = session({ externalSessionId: 'second', title: 'Second' });
    setup({ resumeCatalog: { sessions: [first, second], adapters: [] }, reloadSessions });
    const view = render(<ResumePalette />);
    fireEvent.keyDown(view.container.querySelector('.modal')!, { key: 'ArrowDown' });
    expect(view.container.querySelector('.resume-row.sel')?.textContent).toContain('Second');

    // Two agents finishing scans together coalesce into one re-list.
    act(() => useStore.setState({ historyUpdate: { revision: 1, hostId: 'local' } }));
    act(() => useStore.setState({ historyUpdate: { revision: 2, hostId: 'local' } }));
    expect(reloadSessions).not.toHaveBeenCalled();
    await act(async () => vi.advanceTimersByTime(400));
    expect(reloadSessions).toHaveBeenCalledTimes(1);
    expect(reloadSessions).toHaveBeenCalledWith('local');

    // The refreshed catalog gains a newer session above the selection.
    const fresh = session({ externalSessionId: 'fresh', title: 'Fresh', updatedAt: '2026-03-01T00:00:00Z' });
    act(() => useStore.setState({ resumeCatalog: { sessions: [fresh, first, second], adapters: [] } }));
    expect(view.container.textContent).toContain('Fresh');
    expect(view.container.querySelector('.resume-row.sel')?.textContent).toContain('Second');
  });

  it('re-runs the active search on a history update', async () => {
    vi.useFakeTimers();
    const searchSessions = vi.fn().mockResolvedValue(found([]));
    setup({ searchSessions, historyUpdate: { revision: 7, hostId: 'local' } });
    const view = render(<ResumePalette />);
    fireEvent.change(screen.getByPlaceholderText(PLACEHOLDER), { target: { value: 'needle' } });
    await act(async () => vi.advanceTimersByTime(125));
    expect(searchSessions).toHaveBeenCalledTimes(1);
    // An update that predates the palette is not replayed on later renders.
    await act(async () => vi.advanceTimersByTime(400));
    expect(searchSessions).toHaveBeenCalledTimes(1);

    const updated = session({ externalSessionId: 'new', title: 'zzz' });
    searchSessions.mockResolvedValue(found([result(updated, 'needle fresh')]));
    act(() => useStore.setState({ historyUpdate: { revision: 8, hostId: 'local' } }));
    await act(async () => vi.advanceTimersByTime(400));
    expect(searchSessions).toHaveBeenCalledTimes(2);
    expect(searchSessions).toHaveBeenLastCalledWith('needle', undefined, expect.anything());
    expect(view.container.textContent).toContain('needle fresh');
  });
});
