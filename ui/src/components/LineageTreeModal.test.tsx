import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { SessionView } from '../store';
import type { SessionLineage, StartedSession } from '../wire';
import { LineageTreeModal } from './LineageTreeModal';

const initialState = useStore.getState();

afterEach(() => {
  cleanup();
  useStore.setState(initialState, true);
});

function view(id: string, overrides: Partial<SessionView> = {}): SessionView {
  return {
    id, name: id, status: 'idle', events: [], lastSeq: 0, pendingApprovals: [], turnNotifications: [],
    workspace: { kind: 'existing', repo: 'repo', repoPath: '/repo', branch: 'main', cwd: '/repo' },
    ...overrides,
  } as SessionView;
}

const hosts = [
  { id: LOCAL_HOST_ID, name: 'This host', status: 'connected' as const, local: true, nodeId: 'node-local' },
  { id: 'route-b', name: 'Builder', status: 'connected' as const, nodeId: 'node-b' },
];

function setup(focusedId: string, sessions: SessionView[], lineage: Record<string, Partial<SessionLineage> | Error>, elsewhere: Record<string, StartedSession[]> = {}) {
  useStore.setState({
    ...initialState, conn: 'connected', hosts, focusedId, modal: 'lineage',
    sessions: Object.fromEntries(sessions.map((session) => [session.id, session])),
    requestSessionLineage: vi.fn(async (id: string) => {
      const found = lineage[id];
      if (found instanceof Error) throw found;
      return { started: [], requests: [], requestCount: 0, ...found };
    }),
    // Keyed by who is asked about and which host is asked.
    requestStartedSessions: vi.fn(async (from, hostId) => elsewhere[`${from.host}~${from.agent}@${hostId}`] ?? []),
  }, true);
  render(<LineageTreeModal />);
}

/** The tree as nested [name, children] pairs. */
type Tree = [string, Tree[]];
function tree(list: Element): Tree[] {
  return [...list.children].map((item) => {
    const nested = item.querySelector('ul');
    return [item.querySelector('a')!.textContent!, nested ? tree(nested) : []];
  });
}
const shown = () => tree(within(screen.getByRole('dialog')).getAllByRole('list')[0]);

describe('LineageTreeModal', () => {
  it('climbs to the first session and shows everything it led to, across hosts', async () => {
    setup('fed~route-b~worker', [view('planner'), view('fed~route-b~worker', { name: 'worker', hostId: 'route-b' })], {
      planner: { origin: { kind: 'script', name: 'nightly.ts', at: 1 }, started: [{ sessionId: 'sibling', name: 'sibling', kind: 'fork', at: 5, closed: true }] },
      'fed~route-b~worker': {
        origin: { kind: 'message', host: 'node-local', agent: 'planner', session: 'planner', name: 'planner', at: 2 },
        started: [{ sessionId: 'helper', name: 'helper', kind: 'message', at: 3 }],
      },
    }, {
      'node-local~planner@route-b': [{ sessionId: 'worker', name: 'worker', kind: 'message', at: 2 }],
      'node-b~helper@local': [{ sessionId: 'back', name: 'back here', kind: 'message', at: 4 }],
    });
    await waitFor(() => expect(shown()).toEqual([['planner', [['worker', [['helper', [['back here', []]]]]], ['sibling', []]]]]));
    expect(screen.getByText('Script nightly.ts')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'worker' }).getAttribute('aria-current')).toBe('true');
    expect(screen.getByRole('link', { name: 'back here' }).getAttribute('href')).toBe('#/session/back');
    expect(screen.getByText(/forked · closed/)).toBeTruthy();
  });

  it('keeps the path to the session when its parent\'s host does not answer', async () => {
    setup('worker', [view('worker')], {
      worker: { origin: { kind: 'message', host: 'node-b', agent: 'boss', session: 'boss', name: 'boss', at: 2 } },
      'fed~route-b~boss': new Error('host is offline'),
    });
    await waitFor(() => expect(shown()).toEqual([['boss', [['worker', []]]]]));
    expect(screen.getByText(/couldn’t be read: host is offline/)).toBeTruthy();
  });

  it('stops at a host this Tandem does not know', async () => {
    setup('worker', [view('worker')], { worker: { origin: { kind: 'message', host: 'node-gone', agent: 'x', session: 'x', name: 'lost', at: 2 } } });
    await waitFor(() => expect(shown()).toEqual([['worker', []]]));
    expect(screen.getByText('lost')).toBeTruthy();
  });

  it('includes subagents, and closes when a link is followed', async () => {
    setup('sub', [view('main'), view('sub', { parentId: 'main' })], {});
    await waitFor(() => expect(shown()).toEqual([['main', [['sub', []]]]]));
    fireEvent.click(screen.getByRole('link', { name: 'main' }));
    expect(useStore.getState().modal).toBe('none');
  });
});
