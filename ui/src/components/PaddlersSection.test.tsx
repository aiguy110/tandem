import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { ClientMsg, PaddlerView } from '../wire';
import { WsClient } from '../ws/client';
import { PaddlersSection } from './PaddlersSection';

const initialState = useStore.getState();
const owner = 'builder';
const paddler: PaddlerView = {
  slug: 'release-captain', name: 'Release Captain', status: 'active',
  home: '/repo/.tandem/paddlers/release-captain', homeRepo: '/repo', ref: '@paddler:builder/release-captain',
  primarySessionId: 'primary', sessionIds: ['primary'], workspaces: [], sessionPolicy: 'persistent',
  createdAt: '2026-12-02T00:00:00Z', linkCount: 2, memoryBytes: 512, memoryLimit: 12288,
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('opens a dashboard only for a local paddler with a pin', () => {
  const pinned = { ...paddler, dashboardArtifactId: 'artifact-1' };
  __testApplyServerMsg({
    t: 'paddlers',
    paddlers: [pinned, { ...paddler, slug: 'no-pin', name: 'No Pin' }],
    available: [], proposals: [],
  });
  __testApplyServerMsg({
    t: 'paddlers', hostId: owner,
    paddlers: [{ ...pinned, name: 'Remote Release' }], available: [], proposals: [],
  });
  history.replaceState(null, '', '/');
  render(<PaddlersSection />);

  fireEvent.click(screen.getByRole('button', { name: 'Actions for Remote Release' }));
  expect(screen.queryByRole('menuitem', { name: 'Dashboard' })).toBeNull();
  fireEvent.keyDown(window, { key: 'Escape' });
  fireEvent.click(screen.getByRole('button', { name: 'Actions for No Pin' }));
  expect(screen.queryByRole('menuitem', { name: 'Dashboard' })).toBeNull();
  fireEvent.keyDown(window, { key: 'Escape' });

  fireEvent.click(screen.getByRole('button', { name: 'Actions for Release Captain' }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Dashboard' }));
  expect(window.location.hash).toBe('#/dashboard/release-captain');
  expect(screen.queryByRole('menuitem', { name: 'Dashboard' })).toBeNull();
  history.replaceState(null, '', '/');
});

it('lists paddlers and available homes, routes actions to their owner, and shows ack errors', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const focus = vi.fn();
  const primaryId = 'fed~builder~primary';
  useStore.setState({
    conn: 'connected',
    hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: owner, name: 'Builder', status: 'connected' }],
    focus,
  });
  __testApplyServerMsg({ t: 'agents', sessions: [{
    id: primaryId, name: 'Release work', hostId: owner, status: 'idle',
    pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: false,
    workspace: { kind: 'worktree', repo: '', repoPath: '', cwd: '', branch: '' },
  }] });
  const available = { slug: 'triage', name: 'Issue Triage', home: '/home-base/paddlers/triage', homeRepo: '/home-base' };
  __testApplyServerMsg({
    t: 'paddlers',
    paddlers: [{ ...paddler, name: 'Local Release' }],
    available: [available],
    proposals: [{ id: 'proposal-1', proposerName: 'Planner', proposerSessionId: 'plan', promote: false, slug: 'plan', home: '', paddlerMd: '', memoryMd: '', createdAt: paddler.createdAt }],
  });
  render(<PaddlersSection />);
  const list = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'list_paddlers');
  expect(list).toEqual({ t: 'list_paddlers', hostId: owner, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'paddlers', corrId: list?.corrId, paddlers: [{
    ...paddler, inboxPending: 3, inboxFailed: 1,
    links: [
      { peer: { host: owner, agent: 'paddler:triage', name: 'Triage' }, paused: true },
      { peer: { host: owner, agent: 'shipping', name: 'Shipping' }, outgoing: true },
    ],
  }], available: [], proposals: [] }));
  const section = within(screen.getByRole('region', { name: 'Paddlers' }));
  expect(section.getByText('Local Release')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();
  expect(section.getAllByText('active')).toHaveLength(2);
  expect(section.getAllByText('2 links')).toHaveLength(2);
  const links = section.getByLabelText('Messaging links for Release Captain');
  expect(links.closest('details')?.querySelector('summary')?.textContent).toBe('2 links');
  expect(within(links).getByText('Can receive from @Triage (Builder) · paused')).toBeTruthy();
  expect(within(links).getByText('Can message @Shipping (Builder)')).toBeTruthy();
  expect(section.getAllByText('512 B/12 KB')).toHaveLength(2);
  expect(section.getByText('3 queued')).toBeTruthy();
  expect(section.getByText('1 failed')).toBeTruthy();
  expect(section.getByText('1 proposal')).toBeTruthy();
  expect(section.getByText('Available')).toBeTruthy();
  expect(section.getByText('Issue Triage')).toBeTruthy();
  fireEvent.click(section.getByRole('button', { name: 'Release work' }));
  expect(focus).toHaveBeenCalledWith(primaryId);

  fireEvent.click(section.getByRole('button', { name: 'Actions for Release Captain' }));
  fireEvent.click(section.getByRole('menuitem', { name: 'Pause' }));
  const pause = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_action' }>;
  expect(pause).toEqual({ t: 'paddler_action', slug: paddler.slug, action: 'pause', hostId: owner, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'ack', corrId: pause.corrId, ok: false, error: 'Paddler is busy' }));
  expect(await section.findByText('Paddler is busy')).toBeTruthy();

  fireEvent.click(section.getByRole('button', { name: 'Register' }));
  const register = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_register' }>;
  expect(register).toEqual({ t: 'paddler_register', home: available.home, corrId: expect.any(String) });
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: register.corrId, ok: true });
    __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, name: 'Local Release' }, { ...paddler, ...available }], available: [], proposals: [] });
  });
  expect(section.queryByRole('button', { name: 'Register' })).toBeNull();
  expect(section.getByText('Issue Triage')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();

  sent.mockClear();
  fireEvent.click(section.getByRole('button', { name: 'Refresh paddlers' }));
  expect(sent.mock.calls.map(([message]) => message)).toEqual([
    { t: 'list_paddlers', corrId: expect.any(String) },
    { t: 'list_paddlers', hostId: owner, corrId: expect.any(String) },
  ]);
  act(() => {
    for (const [request] of sent.mock.calls) {
      if (request.t === 'list_paddlers') __testApplyServerMsg({ t: 'paddlers', corrId: request.corrId, paddlers: [], available: [], proposals: [] });
    }
  });
});
