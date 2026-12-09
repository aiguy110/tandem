import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import type { RepoInfo } from '../wire';
import { NewIdentityModal } from './NewIdentityModal';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('creates the entered identity with host repo paths, profile ID, and permissionMode', async () => {
  const repo = (name: string): RepoInfo => ({ name, path: `/projects/${name}`, currentBranch: 'main', dirty: false, hasLiveAgent: false });
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({
    conn: 'connected', modal: 'identity-new',
    hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: 'builder', name: 'Builder', status: 'connected' }],
    dirsByHost: { builder: [repo('api'), repo('web')] },
    profilesByHost: { builder: { profiles: [{ id: 'profile-1', name: 'Code Review', agent: 'claude', harness: '', model: '', effort: '', permission: '', snapshotId: '', autoNamed: false, createdAt: 0, lastUsedAt: 0 }], recentByProject: {} } },
  });
  render(<NewIdentityModal />);
  fireEvent.change(screen.getByLabelText('Host'), { target: { value: 'builder' } });
  for (const [label, value] of [
    ['Slug', 'reviewer'], ['Name', 'Release Reviewer'], ['Card', 'Reviews every release'], ['Charter', 'Review the integration branch.\nAsk before merging.'],
    ['Home', '/projects/api'], ['Default repo', '/projects/web'], ['Profile', 'profile-1'], ['Permission mode', 'plan'], ['Session policy', 'daily'],
  ]) fireEvent.change(screen.getByLabelText(label, { exact: true }), { target: { value } });
  fireEvent.click(screen.getByRole('checkbox', { name: 'api' }));
  fireEvent.click(screen.getByRole('checkbox', { name: 'web' }));
  fireEvent.click(screen.getByRole('button', { name: 'Create identity' }));
  const create = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'identity_create');
  expect(create).toEqual({
    t: 'identity_create', corrId: expect.any(String), hostId: 'builder',
    slug: 'reviewer', name: 'Release Reviewer', card: 'Reviews every release', charter: 'Review the integration branch.\nAsk before merging.',
    home: '/projects/api', workspaces: ['/projects/api', '/projects/web'], defaultRepo: '/projects/web', profile: 'profile-1', permissionMode: 'plan', sessionPolicy: 'daily',
  });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: create?.corrId, error: 'Identity already exists' }));
  expect(screen.getByText('Identity already exists')).toBeTruthy();
  expect((screen.getByLabelText('Slug') as HTMLInputElement).value).toBe('reviewer');
});
