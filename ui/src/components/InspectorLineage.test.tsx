import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { SessionView } from '../store';
import type { SessionLineage } from '../wire';
import { InspectorLineage } from './InspectorLineage';

const initialState = useStore.getState();

afterEach(() => {
  cleanup();
  useStore.setState(initialState, true);
});

function view(overrides: Partial<SessionView>): SessionView {
  return {
    name: 'agent', status: 'idle', events: [], lastSeq: 0, pendingApprovals: [], turnNotifications: [],
    workspace: { kind: 'existing', repo: 'repo', repoPath: '/repo', branch: 'main', cwd: '/repo' },
    ...overrides,
  } as SessionView;
}

const hosts = [
  { id: LOCAL_HOST_ID, name: 'This host', status: 'connected' as const, local: true, nodeId: 'node-local' },
  { id: 'route-b', name: 'Builder', status: 'connected' as const, nodeId: 'node-b' },
];
const local = view({ id: 'planner', name: 'planner' });
const remote = view({ id: 'fed~route-b~worker', name: 'worker', hostId: 'route-b', hostName: 'Builder' });

function setup(agent: SessionView, lineage: Partial<SessionLineage>, startedElsewhere: SessionLineage['started'] = []) {
  const requestSessionLineage = vi.fn(async () => ({ started: [], requests: [], requestCount: 0, ...lineage }));
  const requestStartedSessions = vi.fn(async () => startedElsewhere);
  useStore.setState({
    ...initialState, conn: 'connected', hosts, sessions: { [local.id]: local, [remote.id]: remote }, order: [local.id, remote.id],
    requestSessionLineage, requestStartedSessions,
  }, true);
  render(<InspectorLineage agent={agent} />);
  return { requestSessionLineage, requestStartedSessions };
}

const href = (name: string) => screen.getByRole('link', { name }).getAttribute('href');

describe('InspectorLineage', () => {
  it('links the asker and the started sessions on whichever host they are', async () => {
    const { requestStartedSessions } = setup(local, {
      origin: { kind: 'message', host: 'node-b', agent: 'worker', session: 'worker', name: 'old name', at: 1 },
      started: [{ sessionId: 'child', name: 'child', kind: 'message', at: 2 }],
    }, [{ sessionId: 'far', name: 'far child', kind: 'mention', at: 3, closed: true }]);
    await waitFor(() => expect(href('worker')).toBe('#/session/fed~route-b~worker'));
    expect(href('child')).toBe('#/session/child');
    await waitFor(() => expect(href('far child')).toBe('#/session/fed~route-b~far'));
    expect(requestStartedSessions).toHaveBeenCalledWith(expect.objectContaining({ host: 'node-local', agent: 'planner' }), 'route-b', expect.anything());
  });

  it('resolves another host\'s records from that host\'s point of view', async () => {
    setup(remote, {
      origin: { kind: 'fork', session: 'source', sessionName: 'Source', at: 1 },
      requests: [{ kind: 'message', host: 'node-local', agent: 'paddler:ops', session: 'planner', name: 'Ops', seq: 4, promptId: 'p', at: 2 }],
      requestCount: 1,
    });
    await waitFor(() => expect(href('Source')).toBe('#/session/fed~route-b~source'));
    expect(screen.getByText(/You, forked from/)).toBeTruthy();
    expect(href('Ops (planner)')).toBe('#/session/planner');
  });

  it('groups requests by asker and names askers that are no session', async () => {
    const script = { kind: 'script' as const, name: 'nightly.ts', promptId: 'p' };
    setup(local, {
      origin: { kind: 'user', at: 1 },
      requests: [
        { ...script, seq: 9, at: 9 },
        { kind: 'message', agent: 'user:owner', name: 'owner', seq: 8, promptId: 'p', at: 8 },
        { ...script, seq: 7, at: 7 },
        { kind: 'message', host: 'node-gone', agent: 'x', session: 'x', name: 'lost', seq: 6, promptId: 'p', at: 6 },
      ],
      requestCount: 250,
    });
    await screen.findByText('Script nightly.ts');
    expect(screen.getByText('You')).toBeTruthy();
    expect(screen.getByText(/2 requests/)).toBeTruthy();
    expect(screen.getByText('You, by message')).toBeTruthy();
    // A host this Tandem does not know cannot be linked to.
    expect(screen.getByText('lost')).toBeTruthy();
    expect(screen.queryByRole('link')).toBeNull();
    expect(screen.getByText('Latest 4 of 250 requests')).toBeTruthy();
  });

  it('names a subagent\'s parent, and says when nothing was recorded', async () => {
    setup(view({ id: 'sub', parentId: local.id }), {});
    expect(href('planner')).toBe('#/session/planner');
    cleanup();
    setup(local, {});
    expect(await screen.findByText('Not recorded')).toBeTruthy();
  });
});
