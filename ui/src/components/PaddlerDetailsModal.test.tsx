import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { AutomationJob, ClientMsg, PaddlerDetails, PaddlerView } from '../wire';
import { WsClient } from '../ws/client';
import { PaddlerDetailsModal } from './PaddlerDetailsModal';
import { PaddlerRenameModal } from './PaddlerRenameModal';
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

const openTab = (name: string) => fireEvent.click(screen.getByRole('tab', { name: new RegExp(`^${name}`) }));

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
  __testApplyServerMsg({ t: 'agents', agents: [{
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
  openTab('Access');
  expect(dialog.getByText('Can receive from @Triage (Builder) · paused')).toBeTruthy();
  expect(dialog.getByText('Can message @Shipping (Builder)')).toBeTruthy();
  // Collections and schedules are local-only surfaces.
  openTab('Settings');
  expect(dialog.queryByRole('button', { name: 'Collections' })).toBeNull();

  act(() => __testApplyServerMsg({
    t: 'paddler_details', corrId: request.corrId!, hostId: owner, slug: paddler.slug,
    inbox: [{ id: 'qs-1', kind: 'quick_send', state: 'pending', lane: 'default', summary: 'quick send: ship it', createdAt: '2026-12-02T00:00:00Z' }],
    threads: [{ thread: 'thread-7', sessionId: 'gone', createdAt: '2026-12-02T00:00:00Z', lastActiveAt: '2026-12-02T00:00:00Z' }],
  }));
  openTab('Inbox');
  expect(await dialog.findByText('quick send: ship it')).toBeTruthy();
  openTab('Overview');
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
  openTab('Automation');
  const scripts = within(dialog.getByRole('region', { name: 'Scheduled scripts' }));
  expect(await scripts.findByText('release-watch')).toBeTruthy();
  expect(scripts.queryByText('other-watch')).toBeNull();
  fireEvent.click(scripts.getByRole('button', { name: 'Pause' }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'set_automation_enabled', id: 'release-watch', enabled: false, hostId: owner, corrId: expect.any(String) });

  openTab('Overview');
  fireEvent.click(dialog.getByRole('button', { name: 'Release work' }));
  expect(focus).toHaveBeenCalledWith(primaryId);
  expect(useStore.getState().modal).toBe('none');
});

it('jumps from an inbox item to the session that got it', async () => {
  const focus = vi.fn();
  const at = paddler.createdAt;
  const getPaddlerDetails = vi.fn(async () => ({
    slug: 'dev',
    threads: [],
    inbox: [
      { id: 'a', kind: 'quick_send', state: 'done' as const, lane: 'a', summary: 'delivered', sessionId: 'primary', createdAt: at },
      { id: 'b', kind: 'quick_send', state: 'done' as const, lane: 'b', summary: 'finished', sessionId: 'gone', createdAt: at },
      { id: 'c', kind: 'quick_send', state: 'pending' as const, lane: 'c', summary: 'waiting', createdAt: at },
    ],
  }));
  useStore.setState({ focus, refreshAutomation: async () => undefined, getPaddlerDetails });
  const agents = (status: 'idle' | 'working') => __testApplyServerMsg({ t: 'agents', agents: [{
    id: `fed~${owner}~primary`, name: 'Release work', hostId: owner, status,
    pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: false,
    workspace: { kind: 'worktree', repo: '', repoPath: '', cwd: '', branch: '' },
  }] });
  agents('idle');
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: owner, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('Inbox');
  const row = async (summary: string) => within((await screen.findByText(summary)).closest('li')!);
  expect((await row('finished')).getByText('session closed')).toBeTruthy();
  expect((await row('waiting')).queryByRole('button')).toBeNull();

  // The session starting a turn may mean a queued item just reached it.
  const loads = getPaddlerDetails.mock.calls.length;
  await act(async () => agents('working'));
  expect(getPaddlerDetails.mock.calls.length).toBe(loads + 1);

  fireEvent.click((await row('delivered')).getByRole('button', { name: 'Release work' }));
  expect(focus).toHaveBeenCalledWith(`fed~${owner}~primary`);
  expect(useStore.getState().modal).toBe('none');
});

it('previews five items per section and expands only the selected section', async () => {
  const ids = ['1', '2', '3', '4', '5', '6', '7'];
  const at = paddler.createdAt;
  const target = { hostId: owner, slug: paddler.slug };
  const job = (id: string, wake: string): AutomationJob => ({
    id, repositoryId: '/repo/.git', scriptPath: `${id}.ts`, name: `script-${id}`, cron: '*/30 * * * *', timezone: '',
    browserSnapshotId: '', defaultAgentProfile: wake, wakePrompt: '', wakeSuppression: 'while_open', concurrency: 'skip',
    manifestHash: '', enabled: true, createdAt: 0, updatedAt: 0,
  });
  const hostAutomation = { runs: [], loading: false, error: null };
  useStore.setState({
    refreshAutomation: async () => undefined,
    getPaddlerDetails: async () => ({
      slug: 'dev',
      threads: ids.map((id) => ({ thread: `thread-${id}`, sessionId: id, createdAt: at, lastActiveAt: at })),
      inbox: ids.map((id) => ({ id, kind: 'quick_send', state: 'done', lane: 'default', summary: `message-${id}`, createdAt: at })),
    }),
    automationByHost: {
      [LOCAL_HOST_ID]: { ...hostAutomation, jobs: ids.slice(0, 3).map((id) => job(id, `paddler:${owner}/${paddler.slug}`)) },
      [owner]: { ...hostAutomation, jobs: ids.slice(3).map((id) => job(id, `paddler:${paddler.slug}`)) },
    },
  });
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, available: [], proposals: [], paddlers: [{
    ...paddler, sessionIds: ids.slice(0, 5).map((id) => `session-${id}`), linkCount: ids.length,
    links: ids.map((id) => ({ peer: { host: owner, agent: `peer-${id}` } })),
  }] });
  useStore.getState().openPaddlerModal('paddler-details', target);
  render(<PaddlerDetailsModal />);

  const section = (name: string) => within(screen.getByRole('region', { name }));
  await screen.findByRole('region', { name: 'Threads' });
  expect(section('Sessions').getAllByRole('row')).toHaveLength(6); // with the header
  expect(section('Sessions').queryByRole('button', { name: /Show/ })).toBeNull();

  for (const [tab, name] of [['Overview', 'Threads'], ['Inbox', 'Inbox'], ['Access', 'Links']]) {
    openTab(tab);
    expect(section(name).getAllByRole('listitem')).toHaveLength(5);
  }
  openTab('Automation');
  const scripts = section('Scheduled scripts');
  expect(scripts.getAllByRole('button', { name: 'Run now' })).toHaveLength(5);
  expect(scripts.getByText('script-5')).toBeTruthy();
  expect(scripts.queryByText('script-6')).toBeNull();
  fireEvent.click(scripts.getByRole('button', { name: 'Show 2 more' }));
  expect(scripts.getAllByRole('button', { name: 'Run now' })).toHaveLength(7);
  expect(scripts.getByText('script-7')).toBeTruthy();

  openTab('Overview');
  const threads = section('Threads');
  fireEvent.click(threads.getByRole('button', { name: 'Show 2 more' }));
  expect(threads.getByText('thread-7')).toBeTruthy();
  openTab('Inbox');
  expect(section('Inbox').queryByText('message-6')).toBeNull();
  openTab('Access');
  expect(section('Links').getAllByRole('listitem')).toHaveLength(5);
  openTab('Overview');
  fireEvent.click(threads.getByRole('button', { name: 'Show less' }));
  expect(threads.queryByText('thread-6')).toBeNull();
  expect(scripts.getByText('script-7')).toBeTruthy();
});

it('lists sessions newest message first with their turn state', async () => {
  const hour = 3_600_000;
  const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
  const lastMessages: Record<string, string> = { old: ago(5 * hour), fresh: ago(2 * hour) };
  const getPaddlerDetails = vi.fn(async (): Promise<PaddlerDetails> => ({ slug: 'dev', threads: [], inbox: [], lastMessages }));
  useStore.setState({ refreshAutomation: async () => undefined, getPaddlerDetails });
  const agents = (old: 'working' | 'idle') => __testApplyServerMsg({ t: 'agents', agents: ([['old', old], ['fresh', 'blocked'], ['silent', 'idle']] as const).map(([id, status]) => ({
    id: `fed~${owner}~${id}`, name: `${id} work`, hostId: owner, status,
    pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: false,
    workspace: { kind: 'worktree', repo: '', repoPath: '', cwd: '', branch: '' },
  })) });
  agents('working');
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [{ ...paddler, sessionIds: ['silent', 'old', 'fresh', 'unlisted'] }], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: owner, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  const rows = () => within(screen.getByRole('region', { name: 'Sessions' })).getAllByRole('row').slice(1)
    .map((row) => within(row).getAllByRole('cell').map((cell) => cell.textContent));
  await screen.findByText('5h ago');
  expect(rows()).toEqual([
    ['fresh work', '2h ago', 'Waiting for you'],
    ['old work', '5h ago', 'Running'],
    ['silent work', 'none', 'Not running'],
    ['unlisted', 'none', '—'],
  ]);

  // The turn's end updates the state and fetches the new message time.
  lastMessages.old = ago(0);
  await act(async () => agents('idle'));
  expect(rows()[0]).toEqual(['old work', 'just now', 'Not running']);

  // A host that does not report message times is not shown as having none.
  getPaddlerDetails.mockResolvedValue({ slug: 'dev', threads: [], inbox: [] });
  await act(async () => agents('working'));
  expect(rows().map(([, at]) => at)).toEqual(['—', '—', '—', '—']);
});

it('shows a details load error', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  const request = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_details') as Extract<ClientMsg, { t: 'paddler_details' }>;
  expect(request).toEqual({ t: 'paddler_details', slug: paddler.slug, corrId: expect.any(String) });
  act(() => __testApplyServerMsg({ t: 'ack', corrId: request.corrId, ok: false, error: 'unknown paddler' }));
  openTab('Inbox');
  expect(await screen.findByText('unknown paddler')).toBeTruthy();
});

it('connects a Telegram bot, adds a person and creates owner and granted-person invites on its host', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  useStore.setState({ hosts: [{ id: owner, name: 'Builder', status: 'connected', access: 'admin' }] });
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: owner, slug: paddler.slug });
  render(<PaddlerDetailsModal />);

  openTab('People');
  const telegram = within(screen.getByRole('region', { name: 'Telegram' }));
  expect(telegram.getByRole('status').textContent).toContain('Loading');
  const status = sent.mock.calls.map(([msg]) => msg).find((msg) => msg.t === 'telegram_admin');
  expect(status).toEqual({ t: 'telegram_admin', action: 'status', slug: paddler.slug, hostId: owner, corrId: expect.any(String) });
  await act(async () => __testApplyServerMsg({ t: 'telegram_admin', corrId: status!.corrId!, bots: [] }));

  const token = '123456:fake-bot-token';
  const field = telegram.getByLabelText('BotFather token') as HTMLInputElement;
  expect(field.type).toBe('password');
  fireEvent.change(field, { target: { value: token } });
  fireEvent.click(telegram.getByRole('button', { name: 'Connect bot' }));
  const connect = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'telegram_admin' }>;
  expect(connect).toEqual({ t: 'telegram_admin', action: 'connect', slug: paddler.slug, hostId: owner, corrId: expect.any(String), botToken: token });
  expect(field.value).toBe('');
  const bots = [{ paddler: paddler.slug, username: 'captain_bot', topics: true, links: [] }];
  await act(async () => __testApplyServerMsg({ t: 'telegram_admin', corrId: connect.corrId!, bots }));
  expect(telegram.getByText('@captain_bot')).toBeTruthy();
  expect(telegram.queryByLabelText('BotFather token')).toBeNull();
  expect(JSON.stringify(useStore.getState())).not.toContain(token);

  const submit = telegram.getByRole('button', { name: 'Create invite' }) as HTMLButtonElement;
  const picker = telegram.getByRole('combobox', { name: 'Invite' }) as HTMLSelectElement;
  expect(picker.value).toBe('');
  expect(submit.disabled).toBe(true);
  fireEvent.change(picker, { target: { value: 'owner' } });
  expect(telegram.getByRole('note').textContent).toContain('treated as you');
  fireEvent.click(submit);
  const invite = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'telegram_admin' }>;
  expect(invite).toEqual({ t: 'telegram_admin', action: 'invite', person: 'owner', slug: paddler.slug, hostId: owner, corrId: expect.any(String) });
  expect(submit.disabled).toBe(true);
  const link = 'https://t.me/captain_bot?start=test-invite';
  await act(async () => __testApplyServerMsg({ t: 'telegram_admin', corrId: invite.corrId!, bots, invite: { link, expiresAt: '2026-12-18T16:55:00Z' } }));
  const inviteLink = telegram.getByRole('textbox', { name: 'Telegram invite link for yourself (owner)' }) as HTMLInputElement;
  expect(inviteLink.value).toBe(link);
  expect(inviteLink.readOnly).toBe(true);

  const people = within(screen.getByRole('region', { name: 'People' }));
  const list = sent.mock.calls.map(([msg]) => msg).find((msg) => msg.t === 'people_admin');
  expect(list).toEqual({ t: 'people_admin', action: 'list', slug: paddler.slug, hostId: owner, corrId: expect.any(String) });
  await act(async () => __testApplyServerMsg({ t: 'people_admin', corrId: list!.corrId!, people: [] }));
  fireEvent.change(people.getByLabelText('Handle'), { target: { value: 'tien' } });
  fireEvent.change(people.getByLabelText('Name (optional)'), { target: { value: ' Tien ' } });
  fireEvent.click(people.getByRole('button', { name: 'Add person with access' }));
  const add = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'people_admin' }>;
  expect(add).toEqual({ ...list, action: 'add', person: 'tien', name: 'Tien', corrId: expect.any(String) });
  const tien = { handle: 'tien', name: 'Tien', paddlers: [paddler.slug], createdAt: '2026-12-25T00:00:00Z' };
  await act(async () => __testApplyServerMsg({ t: 'people_admin', corrId: add.corrId!, people: [tien] }));
  expect(picker.value).toBe('tien');
  fireEvent.click(submit);
  const grantedInvite = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'telegram_admin' }>;
  expect(grantedInvite).toEqual({ ...invite, person: 'tien', corrId: expect.any(String) });
  expect(telegram.queryByRole('textbox', { name: /Telegram invite link/ })).toBeNull();
  await act(async () => __testApplyServerMsg({
    t: 'ack', corrId: grantedInvite.corrId, ok: false, error: 'person does not have a grant for this paddler',
  }));
  expect(telegram.getByRole('alert').textContent).toBe('person does not have a grant for this paddler');
  expect(submit.disabled).toBe(false);
});

it('revokes, grants and removes people, and refreshes the Telegram links a change may drop', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('People');
  const section = within(screen.getByRole('region', { name: 'People' }));
  const requests = <T extends 'people_admin' | 'telegram_admin'>(t: T) => sent.mock.calls.map(([msg]) => msg)
    .filter((msg): msg is Extract<ClientMsg, { t: T }> => msg.t === t);
  const answer = async (people: string[] | null) => act(async () => __testApplyServerMsg({
    t: 'people_admin', corrId: requests('people_admin').at(-1)!.corrId!,
    people: people ? [{ handle: 'tien', name: 'Tien', paddlers: people, createdAt: '2026-12-25T00:00:00Z' }] : [],
  }));
  await answer([paddler.slug, 'household']);
  expect(section.getByText('may message release-captain, household')).toBeTruthy();
  expect(requests('telegram_admin')).toHaveLength(1);

  fireEvent.click(section.getByRole('button', { name: 'Revoke access for Tien (tien)' }));
  expect(requests('people_admin').at(-1)).toEqual({ t: 'people_admin', action: 'revoke', person: 'tien', slug: paddler.slug, corrId: expect.any(String) });
  await answer(['household']);
  expect(requests('telegram_admin')).toHaveLength(2);

  fireEvent.click(section.getByRole('button', { name: 'Give access to Tien (tien)' }));
  expect(requests('people_admin').at(-1)).toMatchObject({ action: 'grant', person: 'tien' });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: requests('people_admin').at(-1)!.corrId!, ok: false, error: 'no person "tien" on this host' }));
  expect(section.getByRole('alert').textContent).toBe('no person "tien" on this host');

  const before = requests('people_admin').length;
  fireEvent.click(section.getByRole('button', { name: 'Remove Tien (tien)' }));
  expect(requests('people_admin')).toHaveLength(before);
  fireEvent.click(section.getByRole('button', { name: 'Remove person' }));
  expect(requests('people_admin').at(-1)).toMatchObject({ action: 'remove', person: 'tien' });
  await answer(null);
  expect(section.getByText('Nobody added on this host yet.')).toBeTruthy();
  expect(requests('telegram_admin')).toHaveLength(3);
});

it('sets who else may use the dashboard and with which collections', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, dashboardArtifactId: 'art-1' }], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('People');
  const last = (t: ClientMsg['t']) => sent.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === t).at(-1) as { corrId: string };
  const person = (handle: string) => ({ handle, paddlers: [], createdAt: '2026-12-25T00:00:00Z' });
  const people = (...handles: string[]) => act(async () => __testApplyServerMsg({ t: 'people_admin', corrId: last('people_admin').corrId, people: handles.map(person) }));
  const collections = [{ paddler: paddler.slug, name: 'shopping', allowed: false }, { paddler: 'chef', name: 'menu', allowed: false }];
  const answer = (levels: Record<string, 'view' | 'edit'>, allowed: boolean) => act(async () => __testApplyServerMsg({
    t: 'dashboard_access', corrId: last('dashboard_access').corrId, access: { levels, collections: collections.map((c) => ({ ...c, allowed })) },
  }));
  await people('sam', 'tien');
  const section = within(screen.getByRole('region', { name: 'Dashboard access' }));
  expect(last('dashboard_access')).toMatchObject({ action: 'status', slug: paddler.slug });
  await answer({ sam: 'view' }, false);
  expect((section.getByLabelText('sam') as HTMLSelectElement).value).toBe('view');
  const tien = section.getByLabelText('tien') as HTMLSelectElement;
  expect(tien.value).toBe('none');

  fireEvent.change(tien, { target: { value: 'edit' } });
  expect(last('dashboard_access')).toMatchObject({ action: 'set_level', person: 'tien', dashboardLevel: 'edit' });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: last('dashboard_access').corrId, ok: false, error: 'no such person on this host' }));
  expect(section.getByRole('alert').textContent).toBe('no such person on this host');
  expect(tien.value).toBe('none');

  fireEvent.click(section.getByLabelText('chef / menu'));
  expect(last('dashboard_access')).toMatchObject({ action: 'set_collection', paddler: 'chef', collection: 'menu', allowed: true });
  await answer({}, true);
  expect((section.getByLabelText('shopping') as HTMLInputElement).checked).toBe(true);
});

it('invites the bot to a group, sets the group default and unlinks it', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('People');
  const telegram = within(screen.getByRole('region', { name: 'Telegram' }));
  const last = () => sent.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'telegram_admin').at(-1)!;
  const bot = { paddler: paddler.slug, username: 'captain_bot', topics: true, links: [] };
  const answer = (groups?: { chatId: number; title: string; default: boolean }[], invite?: { link: string; command?: string; expiresAt: string }) =>
    act(async () => __testApplyServerMsg({ t: 'telegram_admin', corrId: last().corrId!, bots: [{ ...bot, ...(groups ? { groups } : {}) }], ...(invite ? { invite } : {}) }));

  // A host that predates group chats offers none.
  await answer();
  expect(telegram.queryByRole('button', { name: 'Create group invite' })).toBeNull();
  fireEvent.click(telegram.getByRole('button', { name: 'Refresh status' }));
  await answer([]);

  fireEvent.click(telegram.getByRole('button', { name: 'Create group invite' }));
  expect(last()).toMatchObject({ action: 'invite_group', slug: paddler.slug });
  const link = 'https://t.me/captain_bot?startgroup=code&admin=manage_topics';
  const command = '/start@captain_bot code';
  await answer([], { link, command, expiresAt: '2026-12-26T00:00:00Z' });
  expect((telegram.getByRole('textbox', { name: 'Telegram group invite link' }) as HTMLInputElement).value).toBe(link);
  expect((telegram.getByRole('textbox', { name: 'Or send this in the group' }) as HTMLInputElement).value).toBe(command);

  fireEvent.click(telegram.getByRole('button', { name: 'Refresh status' }));
  await answer([{ chatId: -1001, title: 'Family', default: false }]);
  fireEvent.click(telegram.getByRole('checkbox', { name: 'Default paddler in Family' }));
  expect(last()).toMatchObject({ action: 'default_group', chatId: -1001, groupDefault: true });
  await answer([{ chatId: -1001, title: 'Family', default: true }]);
  expect((telegram.getByRole('checkbox', { name: 'Default paddler in Family' }) as HTMLInputElement).checked).toBe(true);
  fireEvent.click(telegram.getByRole('button', { name: 'Unlink group Family' }));
  expect(last()).toMatchObject({ action: 'unlink_group', chatId: -1001 });
  await answer([]);
  expect(telegram.getByText('Not in any group.')).toBeTruthy();
});

it('turns approvals in Telegram off, and hides the choice for an older host', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('People');
  const telegram = within(screen.getByRole('region', { name: 'Telegram' }));
  const last = () => sent.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'telegram_admin').at(-1)!;
  const answer = (approvals?: boolean) => act(async () => __testApplyServerMsg({
    t: 'telegram_admin', corrId: last().corrId!,
    bots: [{ paddler: paddler.slug, username: 'captain_bot', topics: true, links: [], ...(approvals === undefined ? {} : { approvals }) }],
  }));
  const name = 'Answer permission requests and forms in Telegram';

  await answer();
  expect(telegram.getByText('@captain_bot')).toBeTruthy();
  expect(telegram.queryByRole('checkbox', { name })).toBeNull();

  fireEvent.click(telegram.getByRole('button', { name: 'Refresh status' }));
  await answer(true);
  const box = telegram.getByRole('checkbox', { name }) as HTMLInputElement;
  expect(box.checked).toBe(true);
  fireEvent.click(box);
  expect(last()).toMatchObject({ action: 'approvals', approvals: false, slug: paddler.slug });
  await answer(false);
  expect(box.checked).toBe(false);
});

it('gives the address BotFather needs for a dashboard in groups, then the link', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<PaddlerDetailsModal />);
  openTab('People');
  const telegram = within(screen.getByRole('region', { name: 'Telegram' }));
  const link = 'https://t.me/captain_bot?startapp';
  const appUrl = 'https://host.example/d/captain';
  const answer = (state: 'ready' | 'setup') => act(async () => __testApplyServerMsg({
    t: 'telegram_admin', corrId: sent.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'telegram_admin').at(-1)!.corrId!,
    bots: [{ paddler: paddler.slug, username: 'captain_bot', topics: true, links: [], groups: [{ chatId: -1001, title: 'Family', default: false }], groupDashboard: { state, link, appUrl } }],
  }));
  await answer('setup');
  expect((telegram.getByRole('textbox', { name: 'Mini App address' }) as HTMLInputElement).value).toBe(appUrl);
  expect(telegram.queryByText(link)).toBeNull();
  fireEvent.click(telegram.getByRole('button', { name: 'Refresh status' }));
  await answer('ready');
  expect(telegram.getByText(link)).toBeTruthy();
  expect(telegram.queryByRole('textbox', { name: 'Mini App address' })).toBeNull();
});

it('returns Telegram bot metadata without retaining the bot token', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  const token = '123456:fake-bot-token';
  const result = useStore.getState().requestTelegramAdmin(paddler.slug, { action: 'connect', botToken: token });
  const command = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'telegram_admin' }>;
  const bots = [{ paddler: paddler.slug, username: 'captain_bot', topics: false, links: [] }];
  const reply = { t: 'telegram_admin' as const, corrId: command.corrId!, bots, botToken: token };
  __testApplyServerMsg(reply);
  expect(await result).toEqual({ bots });
  expect(JSON.stringify(useStore.getState())).not.toContain(token);
});

it('renames from the remote rail menu, keeps the form open on conflict, and refreshes the owner on success', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  useStore.setState({ hosts: [{ id: owner, name: 'Builder', status: 'connected' }] });
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [paddler], available: [], proposals: [] });
  render(<><PaddlersSection hostId={owner} /><PaddlerRenameModal /></>);
  fireEvent.click(screen.getByRole('button', { name: `Actions for ${paddler.name}` }));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Rename…' }));

  const dialog = within(screen.getByRole('dialog', { name: 'Rename paddler' }));
  const input = dialog.getByRole('textbox', { name: 'New slug' }) as HTMLInputElement;
  const submit = dialog.getByRole('button', { name: 'Rename' }) as HTMLButtonElement;
  expect(dialog.getByText(/Builder/)).toBeTruthy();
  expect(input.value).toBe(paddler.slug);
  expect(submit.disabled).toBe(true);
  fireEvent.change(input, { target: { value: 'Not a slug' } });
  expect(submit.disabled).toBe(true);

  sent.mockClear();
  fireEvent.change(input, { target: { value: 'release-lead' } });
  fireEvent.click(submit);
  expect(submit.disabled).toBe(true);
  const first = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_rename' }>;
  expect(first).toEqual({ t: 'paddler_rename', slug: paddler.slug, newSlug: 'release-lead', hostId: owner, corrId: expect.any(String) });

  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: first.corrId, ok: false, error: 'Slug already in use' }));
  expect(dialog.getByRole('alert').textContent).toBe('Slug already in use');
  expect(input.value).toBe('release-lead');
  expect(sent).toHaveBeenCalledTimes(1);

  fireEvent.change(input, { target: { value: 'shipping-lead' } });
  fireEvent.click(submit);
  const retry = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_rename' }>;
  expect(retry.newSlug).toBe('shipping-lead');
  expect(retry.corrId).not.toBe(first.corrId);
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: retry.corrId, ok: true }));
  const refresh = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'list_paddlers' }>;
  expect(refresh).toEqual({ t: 'list_paddlers', hostId: owner, corrId: expect.any(String) });
  expect(screen.queryByRole('dialog')).toBeNull();
  act(() => __testApplyServerMsg({
    t: 'paddlers', corrId: refresh.corrId, paddlers: [{ ...paddler, slug: retry.newSlug }], available: [], proposals: [],
  }));
  fireEvent.click(screen.getByTitle('Ships releases'));
  expect(useStore.getState().paddlerTarget).toEqual({ hostId: owner, slug: retry.newSlug });
});

it('closes local details for the old slug even if they were reopened before the rename ack', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  const target = { hostId: LOCAL_HOST_ID, slug: paddler.slug };
  const { openPaddlerModal } = useStore.getState();
  __testApplyServerMsg({ t: 'paddlers', paddlers: [paddler], available: [], proposals: [] });
  openPaddlerModal('paddler-details', target);
  function Modal() {
    const modal = useStore((s) => s.modal);
    if (modal === 'paddler-details') return <PaddlerDetailsModal />;
    if (modal === 'paddler-rename') return <PaddlerRenameModal />;
    return null;
  }
  render(<Modal />);

  openTab('Settings');
  fireEvent.click(screen.getByRole('button', { name: 'Rename…' }));
  fireEvent.change(screen.getByRole('textbox', { name: 'New slug' }), { target: { value: 'release-lead' } });
  fireEvent.click(screen.getByRole('button', { name: 'Rename' }));
  const request = sent.mock.lastCall?.[0] as Extract<ClientMsg, { t: 'paddler_rename' }>;
  expect(request).toEqual({ t: 'paddler_rename', slug: paddler.slug, newSlug: 'release-lead', corrId: expect.any(String) });

  act(() => openPaddlerModal('paddler-details', target));
  expect(screen.getByRole('dialog', { name: /Release Captain/ })).toBeTruthy();
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: request.corrId, ok: true }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'list_paddlers', corrId: expect.any(String) });
  expect(screen.queryByRole('dialog')).toBeNull();
});

it('does not offer rename for an archived paddler', () => {
  vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  __testApplyServerMsg({ t: 'paddlers', paddlers: [{ ...paddler, status: 'archived' }], available: [], proposals: [] });
  useStore.getState().openPaddlerModal('paddler-details', { hostId: LOCAL_HOST_ID, slug: paddler.slug });
  render(<><PaddlersSection hostId={LOCAL_HOST_ID} /><PaddlerDetailsModal /></>);
  const dialog = within(screen.getByRole('dialog', { name: /Release Captain/ }));
  openTab('Settings');
  expect(dialog.getByRole('button', { name: 'Edit charter' })).toBeTruthy();
  expect(dialog.queryByRole('button', { name: 'Rename…' })).toBeNull();
  expect(screen.queryByRole('button', { name: `Actions for ${paddler.name}` })).toBeNull();
});

it('dismisses one failed inbox item or clears every failure on the paddler\'s host', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: owner, name: 'Builder', status: 'connected' }] });
  __testApplyServerMsg({ t: 'paddlers', hostId: owner, paddlers: [{ ...paddler, inboxFailed: 1 }], available: [], proposals: [] });
  render(<><PaddlersSection hostId={owner} /><PaddlerDetailsModal /></>);
  fireEvent.click(screen.getByTitle('Ships releases'));
  const request = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_details') as Extract<ClientMsg, { t: 'paddler_details' }>;
  act(() => __testApplyServerMsg({
    t: 'paddler_details', corrId: request.corrId!, hostId: owner, slug: paddler.slug, threads: [],
    inbox: [
      { id: 'sch-1', kind: 'timer_fired', state: 'failed', lane: 'default', summary: 'schedule morning', createdAt: '2026-12-02T00:00:00Z' },
      { id: 'msg-1', kind: 'message_received', state: 'failed', acknowledged: true, lane: 'default', summary: 'old message', createdAt: '2026-12-01T00:00:00Z' },
      { id: 'msg-2', kind: 'message_received', state: 'discarded', lane: 'default', summary: 'unread message', createdAt: '2026-12-01T00:00:00Z' },
    ],
  }));
  const dialog = within(screen.getByRole('dialog'));
  openTab('Inbox');
  await dialog.findByText('schedule morning');
  expect(dialog.getByText('dismissed')).toBeTruthy();
  expect(dialog.getByText('removed').title).toContain('before the agent read it');
  expect(dialog.getAllByRole('button', { name: 'Dismiss' })).toHaveLength(1);

  fireEvent.click(dialog.getByRole('button', { name: 'Dismiss' }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'paddler_inbox_dismiss', slug: paddler.slug, inboxKind: 'timer_fired', id: 'sch-1', hostId: owner, corrId: expect.any(String) });
  const dismissAck = sent.mock.lastCall?.[0] as { corrId: string };
  act(() => __testApplyServerMsg({ t: 'ack', ok: true, corrId: dismissAck.corrId }));

  fireEvent.click(await dialog.findByRole('button', { name: 'Clear failures' }));
  expect(sent.mock.lastCall?.[0]).toEqual({ t: 'paddler_inbox_dismiss', slug: paddler.slug, hostId: owner, corrId: expect.any(String) });
});
