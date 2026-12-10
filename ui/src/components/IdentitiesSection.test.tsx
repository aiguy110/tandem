import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { ClientMsg, IdentityView } from '../wire';
import { WsClient } from '../ws/client';
import { IdentitiesSection } from './IdentitiesSection';

const initialState = useStore.getState();
const owner = 'builder';
const identity: IdentityView = {
  slug: 'release-captain', name: 'Release Captain', status: 'active',
  home: '/repo/.tandem/identities/release-captain', homeRepo: '/repo', ref: '@identity:builder/release-captain',
  primarySessionId: 'primary', sessionIds: ['primary'], workspaces: [], sessionPolicy: 'persistent',
  createdAt: '2026-12-02T00:00:00Z', linkCount: 2, memoryBytes: 512, memoryLimit: 12288,
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('lists identities and available homes, routes actions to their owner, and shows ack errors', async () => {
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
  const available = { slug: 'triage', name: 'Issue Triage', home: '/home-base/identities/triage', homeRepo: '/home-base' };
  __testApplyServerMsg({
    t: 'identities',
    identities: [{ ...identity, name: 'Local Release' }],
    available: [available],
    proposals: [{ id: 'proposal-1', proposerName: 'Planner', proposerSessionId: 'plan', promote: false, slug: 'plan', home: '', identityMd: '', memoryMd: '', createdAt: identity.createdAt }],
  });
  render(<IdentitiesSection />);
  const list = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'list_identities');
  expect(list).toEqual({ t: 'list_identities', hostId: owner, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'identities', corrId: list?.corrId, identities: [{ ...identity, inboxPending: 3, inboxFailed: 1 }], available: [], proposals: [] }));
  const section = within(screen.getByRole('region', { name: 'Identities' }));
  expect(section.getByText('Local Release')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();
  expect(section.getAllByText('active')).toHaveLength(2);
  expect(section.getAllByText('2 links')).toHaveLength(2);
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
  const pause = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'identity_action' }>;
  expect(pause).toEqual({ t: 'identity_action', slug: identity.slug, action: 'pause', hostId: owner, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'ack', corrId: pause.corrId, ok: false, error: 'Identity is busy' }));
  expect(await section.findByText('Identity is busy')).toBeTruthy();

  fireEvent.click(section.getByRole('button', { name: 'Register' }));
  const register = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'identity_register' }>;
  expect(register).toEqual({ t: 'identity_register', home: available.home, corrId: expect.any(String) });
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: register.corrId, ok: true });
    __testApplyServerMsg({ t: 'identities', identities: [{ ...identity, name: 'Local Release' }, { ...identity, ...available }], available: [], proposals: [] });
  });
  expect(section.queryByRole('button', { name: 'Register' })).toBeNull();
  expect(section.getByText('Issue Triage')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();

  sent.mockClear();
  fireEvent.click(section.getByRole('button', { name: 'Refresh identities' }));
  expect(sent.mock.calls.map(([message]) => message)).toEqual([
    { t: 'list_identities', corrId: expect.any(String) },
    { t: 'list_identities', hostId: owner, corrId: expect.any(String) },
  ]);
  act(() => {
    for (const [request] of sent.mock.calls) {
      if (request.t === 'list_identities') __testApplyServerMsg({ t: 'identities', corrId: request.corrId, identities: [], available: [], proposals: [] });
    }
  });
});
