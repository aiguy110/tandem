import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { ClientMsg, PaddlerView } from '../wire';
import { WsClient } from '../ws/client';
import { DASHBOARD_REQUEST, PaddlersSection } from './PaddlersSection';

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

it('opens a dashboard for a paddler with a pin on its own host', () => {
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
  render(<><PaddlersSection hostId={LOCAL_HOST_ID} /><PaddlersSection hostId={owner} /></>);

  fireEvent.click(screen.getByRole('button', { name: 'Actions for Remote Release' }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Dashboard' }));
  expect(window.location.hash).toBe(`#/dashboard/${owner}/release-captain`);
  history.replaceState(null, '', '/');
  fireEvent.click(screen.getByRole('button', { name: 'Actions for No Pin' }));
  expect(screen.queryByRole('menuitem', { name: 'Dashboard' })).toBeNull();
  fireEvent.keyDown(window, { key: 'Escape' });

  fireEvent.click(screen.getByRole('button', { name: 'Actions for Release Captain' }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Dashboard' }));
  expect(window.location.hash).toBe('#/dashboard/release-captain');
  expect(screen.queryByRole('menuitem', { name: 'Dashboard' })).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: "Open Remote Release's dashboard" }));
  expect(window.location.hash).toBe(`#/dashboard/${owner}/release-captain`);
  expect(screen.queryByRole('button', { name: "Open No Pin's dashboard" })).toBeNull();
  history.replaceState(null, '', '/');
  fireEvent.click(screen.getByRole('button', { name: "Open Release Captain's dashboard" }));
  expect(window.location.hash).toBe('#/dashboard/release-captain');
  history.replaceState(null, '', '/');
});

it('offers an unpinned local paddler an editable request to propose its dashboard', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({ conn: 'connected', hosts: [{ id: LOCAL_HOST_ID, local: true }] });
  __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, status: 'paused' }], available: [], proposals: [] });
  render(<PaddlersSection hostId={LOCAL_HOST_ID} />);

  fireEvent.click(screen.getByRole('button', { name: 'Actions for Release Captain' }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Dashboard (none pinned)…' }));
  const offer = screen.getByRole('dialog', { name: 'Ask Release Captain for a dashboard' });
  expect(within(offer).getByText(/paused, so the message waits/)).toBeTruthy();
  const box = within(offer).getByRole('textbox', { name: 'Dashboard request' }) as HTMLTextAreaElement;
  expect(box.value).toBe(DASHBOARD_REQUEST);

  fireEvent.change(box, { target: { value: '  ' } });
  expect((within(offer).getByRole('button', { name: 'Send' }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.change(box, { target: { value: ' Show open releases. ' } });
  sent.mockClear();
  fireEvent.click(within(offer).getByRole('button', { name: 'Send' }));
  const request = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'quick_send') as Extract<ClientMsg, { t: 'quick_send' }>;
  expect(request).toEqual({ t: 'quick_send', id: expect.any(String), slug: paddler.slug, text: 'Show open releases.', corrId: expect.any(String) });

  act(() => __testApplyServerMsg({ t: 'ack', corrId: request.corrId, ok: false, error: 'inbox full' }));
  expect(await screen.findByText('inbox full')).toBeTruthy();
  expect(screen.getByRole('dialog', { name: 'Ask Release Captain for a dashboard' })).toBeTruthy();

  sent.mockClear();
  fireEvent.click(within(offer).getByRole('button', { name: 'Send' }));
  const retry = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'quick_send') as Extract<ClientMsg, { t: 'quick_send' }>;
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: retry.corrId, ok: true, state: 'queued' }));
  expect(screen.queryByRole('dialog', { name: 'Ask Release Captain for a dashboard' })).toBeNull();
  expect(useStore.getState().toast?.text).toBe('Asked Release Captain to propose a dashboard');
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
  __testApplyServerMsg({ t: 'agents', agents: [{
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
  render(<><PaddlersSection hostId={LOCAL_HOST_ID} /><PaddlersSection hostId={owner} /></>);
  const list = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'list_paddlers');
  expect(list).toEqual({ t: 'list_paddlers', hostId: owner, corrId: expect.any(String) });
  expect(screen.getAllByRole('region', { name: 'Paddlers' })).toHaveLength(1);
  act(() => __testApplyServerMsg({ t: 'paddlers', corrId: list?.corrId, paddlers: [{ ...paddler, inboxPending: 3, inboxFailed: 1 }], available: [], proposals: [] }));
  const [localRegion, remoteRegion] = screen.getAllByRole('region', { name: 'Paddlers' });
  const local = within(localRegion);
  const section = within(remoteRegion);
  expect(local.getByText('Local Release')).toBeTruthy();
  expect(local.queryByText('Release Captain')).toBeNull();
  expect(local.getByText('1 proposal')).toBeTruthy();
  expect(local.getByText('Available')).toBeTruthy();
  expect(local.getByText('Issue Triage')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();
  expect(section.getByRole('img', { name: 'active' })).toBeTruthy();
  expect(section.getByText('3 queued')).toBeTruthy();
  expect(section.getByText('1 failed')).toBeTruthy();
  expect(section.queryByText('1 proposal')).toBeNull();
  expect(document.querySelector('.session-host-badge')).toBeNull();

  fireEvent.click(section.getByRole('button', { name: 'Actions for Release Captain' }));
  fireEvent.click(section.getByRole('menuitem', { name: 'Pause' }));
  const pause = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_action' }>;
  expect(pause).toEqual({ t: 'paddler_action', slug: paddler.slug, action: 'pause', hostId: owner, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'ack', corrId: pause.corrId, ok: false, error: 'Paddler is busy' }));
  expect(await section.findByText('Paddler is busy')).toBeTruthy();

  fireEvent.click(local.getByRole('button', { name: 'Register' }));
  const register = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_register' }>;
  expect(register).toEqual({ t: 'paddler_register', home: available.home, corrId: expect.any(String) });
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: register.corrId, ok: true });
    __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, name: 'Local Release' }, { ...paddler, ...available }], available: [], proposals: [] });
  });
  expect(local.queryByRole('button', { name: 'Register' })).toBeNull();
  expect(local.getByText('Issue Triage')).toBeTruthy();
  expect(section.getByText('Release Captain')).toBeTruthy();

  sent.mockClear();
  fireEvent.click(section.getByRole('button', { name: 'Refresh paddlers' }));
  expect(sent.mock.calls.map(([message]) => message)).toEqual([
    { t: 'list_paddlers', hostId: owner, corrId: expect.any(String) },
  ]);

  fireEvent.click(section.getByRole('button', { name: 'New paddler' }));
  expect(useStore.getState().modal).toBe('paddler-new');
  expect(useStore.getState().paddlerTarget).toEqual({ hostId: owner });
  act(() => {
    for (const [request] of sent.mock.calls) {
      if (request.t === 'list_paddlers') __testApplyServerMsg({ t: 'paddlers', corrId: request.corrId, paddlers: [], available: [], proposals: [] });
    }
  });
});

it('drags a paddler row to reorder the roster', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  __testApplyServerMsg({
    t: 'paddlers',
    paddlers: ['alpha', 'bravo', 'charlie'].map((slug) => ({ ...paddler, slug, name: slug.toUpperCase() })),
    available: [], proposals: [],
  });
  render(<PaddlersSection hostId={LOCAL_HOST_ID} />);
  const row = (name: string) => screen.getByText(name).closest('.paddler-row') as HTMLElement;
  const types: string[] = [];
  const dataTransfer = { types, effectAllowed: '', dropEffect: '', setData: (type: string) => { types.push(type); } };
  const drag = (kind: string, target: HTMLElement, clientY = 0) => {
    const event = new MouseEvent(kind, { bubbles: true, cancelable: true, clientY });
    Object.defineProperty(event, 'dataTransfer', { value: dataTransfer });
    fireEvent(target, event);
  };
  const names = () => [...document.querySelectorAll('.paddler-name')].map((node) => node.textContent);

  // Dropping just above the next row leaves the order alone.
  drag('dragstart', row('ALPHA'));
  drag('dragover', row('BRAVO'), -1);
  expect(row('BRAVO').className).not.toContain('drop-');
  drag('drop', row('BRAVO'), -1);
  expect(sent.mock.calls.some(([message]) => message.t === 'paddler_reorder')).toBe(false);

  drag('dragstart', row('ALPHA'));
  drag('dragover', row('CHARLIE'), 1);
  expect(row('CHARLIE').className).toContain('drop-after');
  drag('drop', row('CHARLIE'), 1);
  const move = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_reorder' }>;
  expect(move).toEqual({ t: 'paddler_reorder', slug: 'alpha', targetSlug: 'charlie', after: true, corrId: expect.any(String) });
  expect(names()).toEqual(['BRAVO', 'CHARLIE', 'ALPHA']);

  // A refused move re-lists from the daemon.
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: move.corrId, ok: false, error: 'nope' }));
  expect(sent.mock.lastCall?.[0]).toMatchObject({ t: 'list_paddlers' });
});
