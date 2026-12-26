import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { ClientMsg, PaddlerView, Profile, SpawnOptions } from '../wire';
import { WsClient } from '../ws/client';
import { PaddlerDetailsModal } from './PaddlerDetailsModal';
import { PaddlersSection } from './PaddlersSection';
import { SpawnPalette } from './SpawnPalette';

const initialState = useStore.getState();
const paddler: PaddlerView = {
  slug: 'captain', name: 'Captain', status: 'active', home: '/base/paddlers/captain', homeRepo: '/base', ref: '@paddler:local/captain',
  profile: 'Careful Opus', defaultRepo: '/src/app', primarySessionId: 'main', sessionIds: ['main'], workspaces: ['/src/lib'],
  sessionPolicy: 'persistent', createdAt: '2026-12-02T00:00:00Z', linkCount: 0, memoryBytes: 1, memoryLimit: 12288,
};
const profile = (id: string, change: Partial<Profile>): Profile => ({
  id, name: id, autoNamed: true, agent: 'claude', harness: '', model: '', effort: '', permission: '', snapshotId: '', createdAt: 0, lastUsedAt: 0, ...change,
});
const opus = profile('p-opus', { name: 'careful opus', model: 'opus', permission: 'plan' });
const gpt = profile('p-gpt', { name: 'GPT', agent: 'codex', model: 'gpt' });
const select = (id: string, category: string, ...values: string[]) => ({ id, name: id, category, type: 'select' as const, currentValue: values[0], options: values.map((value) => ({ value, name: value })) });
const options = {
  modes: { currentModeId: 'default', availableModes: ['default', 'plan', 'ask'].map((id) => ({ id, name: id })) },
  configOptions: [select('model', 'model', 'opus', 'sonnet', 'gpt')],
} as unknown as SpawnOptions;
let sent: ReturnType<typeof vi.spyOn>;
const last = <T extends ClientMsg['t']>(t: T) => (sent.mock.calls as [ClientMsg][]).map(([m]) => m).filter((m) => m.t === t).at(-1) as Extract<ClientMsg, { t: T }> | undefined;

beforeEach(() => {
  Element.prototype.scrollIntoView = () => undefined; // jsdom has none
  sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true) as never;
  const agents = ['claude', 'codex'].map((id) => ({ id, name: id, hasAcp: true, hasTerminal: true, canResume: true }));
  const repo = (path: string) => ({ path, name: path.split('/').pop()!, currentBranch: 'main', dirty: false, hasLiveAgent: false });
  useStore.setState({
    hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: 'other', name: 'Other', status: 'connected' }],
    agentCatalog: { defaultAgent: 'claude', agents, harnesses: [] },
    dirs: [repo('/src/app'), repo('/src/lib')],
    profilesByHost: { [LOCAL_HOST_ID]: { profiles: [gpt, opus], recentByProject: { '/src/app': ['p-gpt'], '/base': ['p-gpt'] } } },
    getSpawnOptions: async () => options, listGitRefs: async () => [], listSnapshots: async () => [],
  });
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const roster = (change: Partial<PaddlerView> = {}) => __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, ...change }], available: [], proposals: [] });

function Modals() {
  return useStore((s) => s.modal) === 'spawn' ? <SpawnPalette /> : null;
}

const openFromRail = async () => {
  render(<><PaddlersSection hostId={LOCAL_HOST_ID} /><Modals /></>);
  fireEvent.click(screen.getByRole('button', { name: 'Actions for Captain' }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'New session…' }));
  expect(last('paddler_action')).toBeUndefined();
  const launch = await screen.findByRole('button', { name: 'Launch' }) as HTMLButtonElement;
  await waitFor(() => expect(launch.disabled).toBe(false));
  return launch;
};

it('opens the spawn modal on the paddler\'s own repo and profile and launches a session of it', async () => {
  roster();
  const launch = await openFromRail();
  expect(screen.getByText('New session of Captain')).toBeTruthy();
  expect((screen.getByLabelText('Harness') as HTMLSelectElement).value).toBe('agent:claude');
  expect((screen.getByLabelText('Permissions') as HTMLSelectElement).value).toBe('plan');
  expect((screen.getByRole('option', { name: 'Direct Terminal' }) as HTMLOptionElement).disabled).toBe(true);
  fireEvent.click(launch);
  await waitFor(() => expect(last('spawn_agent')).toBeTruthy());
  expect(last('spawn_agent')!.spec).toMatchObject({
    paddler: { slug: 'captain' }, agent: 'claude', workspace: { kind: 'worktree', repo: '/src/app' },
    profile: { id: 'p-opus', model: 'opus', permission: 'plan' },
  });
});

it('falls back to an unlisted home repo and its last profile, with the charter\'s permission mode', async () => {
  roster({ profile: undefined, defaultRepo: undefined, workspaces: [], permissionMode: 'ask' });
  const launch = await openFromRail();
  fireEvent.click(launch);
  await waitFor(() => expect(last('spawn_agent')).toBeTruthy());
  expect(last('spawn_agent')!.spec).toMatchObject({ agent: 'codex', workspace: { repo: '/base' }, profile: { model: 'gpt', permission: 'ask' } });
});

it('picks another repo for the session without offering other hosts, still with the paddler\'s profile', async () => {
  roster();
  await openFromRail();
  fireEvent.click(screen.getByRole('button', { name: 'Choose other repo' }));
  expect(screen.queryByLabelText('Host')).toBeNull();
  fireEvent.change(screen.getByPlaceholderText(/Spawn in a directory/), { target: { value: 'lib' } });
  fireEvent.click(screen.getByText('/src/lib'));
  const launch = await screen.findByRole('button', { name: 'Launch' }) as HTMLButtonElement;
  await waitFor(() => expect(launch.disabled).toBe(false));
  fireEvent.click(launch);
  await waitFor(() => expect(last('spawn_agent')).toBeTruthy());
  expect(last('spawn_agent')!.spec).toMatchObject({ paddler: { slug: 'captain' }, workspace: { repo: '/src/lib' }, profile: { id: 'p-opus' } });
});

const openSettings = async () => {
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: 'captain' });
  render(<PaddlerDetailsModal />);
  fireEvent.click(screen.getByRole('tab', { name: 'Settings' }));
  const form = within(screen.getByRole('region', { name: 'New sessions' }));
  const save = form.getByRole('button', { name: 'Save' }) as HTMLButtonElement;
  await act(async () => undefined);
  expect((form.getByLabelText('Default repo') as HTMLSelectElement).value).toBe(paddler.defaultRepo);
  return { form, save };
};

it('saves only the changed defaults and keeps unsaved ones across tabs', async () => {
  roster();
  const { form, save } = await openSettings();
  expect(save.disabled).toBe(true);
  fireEvent.change(form.getByLabelText('Default repo'), { target: { value: '/src/lib' } });
  fireEvent.click(screen.getByRole('tab', { name: 'Overview' }));
  fireEvent.click(screen.getByRole('tab', { name: 'Settings' }));
  fireEvent.click(save);
  expect(last('paddler_settings')).toMatchObject({ slug: 'captain', settings: { defaultRepo: '/src/lib' } });
  expect(last('paddler_settings')!.settings).not.toHaveProperty('launch');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: last('paddler_settings')!.corrId, ok: false, error: 'not a repository' }));
  expect(form.getByRole('alert').textContent).toBe('not a repository');
  await waitFor(() => expect((form.getByLabelText('Permissions') as HTMLSelectElement).disabled).toBe(false));

  fireEvent.change(form.getByLabelText('Permissions'), { target: { value: 'ask' } });
  fireEvent.click(save);
  expect(last('paddler_settings')!.settings.launch).toEqual({ agent: 'claude', harness: undefined, profile: { id: 'p-opus', model: 'opus', effort: '', permission: 'ask', snapshot: undefined } });
});

it('replaces a launch profile that no longer exists, or goes back to automatic', async () => {
  roster({ profile: 'p-gone' });
  const { form, save } = await openSettings();
  expect(form.getByRole('alert').textContent).toContain('p-gone');
  fireEvent.click(save);
  expect(last('paddler_settings')!.settings).toEqual({ launch: { profile: {} } });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: last('paddler_settings')!.corrId, ok: true }));
  fireEvent.change(form.getByLabelText('Saved profile'), { target: { value: 'p-gpt' } });
  await waitFor(() => expect(save.disabled).toBe(false));
  fireEvent.click(save);
  expect(last('paddler_settings')!.settings.launch).toMatchObject({ agent: 'codex', profile: { id: 'p-gpt', model: 'gpt' } });
});
