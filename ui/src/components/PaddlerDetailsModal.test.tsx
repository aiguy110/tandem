import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { AutomationJob, ClientMsg, PaddlerView } from '../wire';
import { WsClient } from '../ws/client';
import { PaddlerDetailsModal } from './PaddlerDetailsModal';
import { PaddlersSection } from './PaddlersSection';

const initialState = useStore.getState();
const owner = 'builder';
const paddler: PaddlerView = {
  slug: 'release-captain', name: 'Release Captain', status: 'active', card: 'Ships releases',
  home: '/repo/.tandem/paddlers/release-captain', homeRepo: '/repo', ref: '@paddler:builder/release-captain',
  primarySessionId: 'primary', sessionIds: ['primary'], workspaces: [], sessionPolicy: 'per-thread',
  createdAt: '2026-12-02T00:00:00Z', linkCount: 2, memoryBytes: 512, memoryLimit: 12288, inboxPending: 1,
  links: [
    { peer: { host: owner, agent: 'paddler:triage', name: 'Triage' }, paused: true },
    { peer: { host: owner, agent: 'shipping', name: 'Shipping' }, outgoing: true },
  ],
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('opens a remote paddler\'s details from its rail row and focuses its sessions', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const focus = vi.fn();
  const primaryId = 'fed~builder~primary';
  useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: owner, name: 'Builder', status: 'connected' }], focus });
  __testApplyServerMsg({ t: 'agents', sessions: [{
    id: primaryId, name: 'Release work', hostId: owner, status: 'idle',
    pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: false,
    workspace: { kind: 'worktree', repo: '', repoPath: '', cwd: '', branch: '' },
  }] });
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [paddler], available: [], proposals: [] });
  render(<><PaddlersSection hostId={owner} /><PaddlerDetailsModal /></>);
  expect(screen.queryByText('Ships releases')).toBeNull();

  fireEvent.click(screen.getByTitle('Ships releases'));
  const request = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_details') as Extract<ClientMsg, { t: 'paddler_details' }>;
  expect(request).toEqual({ t: 'paddler_details', slug: paddler.slug, hostId: owner, corrId: expect.any(String) });
  const dialog = within(screen.getByRole('dialog'));
  expect(dialog.getByText('Ships releases')).toBeTruthy();
  expect(dialog.getByText('512 B of 12 KB')).toBeTruthy();
  expect(dialog.getByText('primary')).toBeTruthy();
  expect(dialog.getByText('Can receive from @Triage (Builder) · paused')).toBeTruthy();
  expect(dialog.getByText('Can message @Shipping (Builder)')).toBeTruthy();
  // Collections and schedules are local-only surfaces.
  expect(dialog.queryByRole('button', { name: 'Collections' })).toBeNull();

  act(() => __testApplyServerMsg({
    t: 'paddler_details', corrId: request.corrId!, hostId: owner, slug: paddler.slug,
    inbox: [{ id: 'qs-1', kind: 'quick_send', state: 'pending', lane: 'default', summary: 'quick send: ship it', createdAt: '2026-12-02T00:00:00Z' }],
    threads: [{ thread: 'thread-7', sessionId: 'gone', createdAt: '2026-12-02T00:00:00Z', lastActiveAt: '2026-12-02T00:00:00Z' }],
  }));
  expect(await dialog.findByText('quick send: ship it')).toBeTruthy();
  expect(dialog.getByText('thread-7')).toBeTruthy();
  expect(dialog.getByText('closed')).toBeTruthy();

  fireEvent.click(dialog.getByRole('button', { name: 'Pause' }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'paddler_action', slug: paddler.slug, action: 'pause', hostId: owner, corrId: expect.any(String) });

  // Scripts on the paddler's host that wake it are listed, and their
  // commands are routed to that host.
  const listing = sent.mock.calls.map(([message]) => message)
    .find((message) => message.t === 'list_automation' && message.hostId === owner) as Extract<ClientMsg, { t: 'list_automation' }>;
  expect(listing).toBeTruthy();
  const job = (id: string, wake: string): AutomationJob => ({
    id, repositoryId: '/repo/.git', scriptPath: `.tandem/scripts/${id}.ts`, name: id, cron: '*/30 * * * *', timezone: '',
    browserSnapshotId: '', defaultAgentProfile: wake, wakePrompt: '', wakeSuppression: 'while_open', concurrency: 'skip',
    manifestHash: '', enabled: true, createdAt: 0, updatedAt: 0, health: { state: 'ok' },
  });
  act(() => __testApplyServerMsg({ t: 'automation', corrId: listing.corrId, jobs: [job('release-watch', 'paddler:release-captain'), job('other-watch', 'paddler:triage')], runs: [] }));
  const scripts = within(dialog.getByRole('region', { name: 'Scheduled scripts' }));
  expect(await scripts.findByText('release-watch')).toBeTruthy();
  expect(scripts.queryByText('other-watch')).toBeNull();
  fireEvent.click(scripts.getByRole('button', { name: 'Pause' }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'set_automation_enabled', id: 'release-watch', enabled: false, hostId: owner, corrId: expect.any(String) });

  fireEvent.click(dialog.getByRole('button', { name: 'Release work' }));
  expect(focus).toHaveBeenCalledWith(primaryId);
  expect(useStore.getState().modal).toBe('none');
});

it('shows a details load error', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  const request = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_details') as Extract<ClientMsg, { t: 'paddler_details' }>;
  expect(request).toEqual({ t: 'paddler_details', slug: paddler.slug, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'ack', corrId: request.corrId, ok: false, error: 'unknown paddler' }));
  expect(await screen.findByText('unknown paddler')).toBeTruthy();
});
