import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import type { ClientMsg, HostLinkInfo, InviteInfo, ServerMsg } from '../wire';
import { FleetView } from './FleetView';

const initialState = useStore.getState();
let sent: ClientMsg[] = [];

beforeEach(() => {
  sent = [];
  vi.spyOn(WsClient.prototype, 'send').mockImplementation((m) => { sent.push(m); return true; });
  useStore.setState({ conn: 'connected', hosts: [{ id: LOCAL_HOST_ID, name: 'Here', local: true }] });
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const last = <T extends ClientMsg['t']>(t: T) => sent.filter((m): m is Extract<ClientMsg, { t: T }> => m.t === t).at(-1)!;
async function reply(t: ClientMsg['t'], body: object) {
  const { corrId } = last(t) as { corrId?: string };
  await act(async () => __testApplyServerMsg({ t, corrId, ...body } as ServerMsg));
}
const link = (over: Partial<HostLinkInfo> = {}): HostLinkInfo => ({
  id: 'hl-1', role: 'issuer', state: 'active', peerHost: 'far', peerName: 'desk', access: 'none', grants: 'operate', createdAt: 1, path: 'direct', ...over,
});

it('creates a ticket with each level in its own direction, and shows it once', async () => {
  render(<FleetView />);
  fireEvent.click(screen.getByRole('button', { name: 'Add host…' }));
  fireEvent.change(screen.getByLabelText('What the other host may do here'), { target: { value: 'message' } });
  fireEvent.change(screen.getByLabelText('What this host asks to do there'), { target: { value: 'admin' } });
  fireEvent.click(screen.getByRole('button', { name: 'Create ticket' }));
  expect(last('host_pair_create')).toMatchObject({ grants: 'message', access: 'admin' });

  await reply('host_pair_create', { ticket: 'secret-ticket', link: link({ state: 'issued', expiresAt: Date.now() + 3_600_000 }) });
  expect((screen.getByLabelText('Ticket') as HTMLTextAreaElement).value).toBe('secret-ticket');
  // Escape closes the dialog, not Fleet View under it.
  fireEvent.keyDown(screen.getByLabelText('Ticket'), { key: 'Escape' });
  expect(document.body.innerHTML).not.toContain('secret-ticket');
  expect(screen.getByRole('dialog', { name: 'Fleet View' })).toBeTruthy();
});

it('redeems at levels no higher than the ticket offers', async () => {
  render(<FleetView />);
  fireEvent.click(screen.getByRole('button', { name: 'Enter ticket or phrase…' }));
  fireEvent.change(screen.getByLabelText('Ticket or phrase'), { target: { value: ' tandem-tic\nket ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Check' }));
  expect(last('host_pair_check')).toMatchObject({ ticket: 'tandem-ticket' });
  await reply('host_pair_check', { preview: { id: 'hl-1', peerHost: 'far', peerEndpoint: 'key', access: 'view', grants: 'operate', expiresAt: Date.now() + 1000 } });

  const values = (label: string) => within(screen.getByLabelText(label)).getAllByRole('option').map((o) => (o as HTMLOptionElement).value);
  expect(values('What this host may do there')).toEqual(['none', 'view']);
  expect(values('What the other host may do here')).toEqual(['none', 'view', 'message', 'operate']);
  fireEvent.change(screen.getByLabelText('What the other host may do here'), { target: { value: 'none' } });
  fireEvent.click(screen.getByRole('button', { name: 'Pair' }));
  expect(last('host_pair_redeem')).toMatchObject({ ticket: 'tandem-ticket', access: 'view', grants: 'none' });
});

it('pairs by phrase once the issuer confirms the key of the other host', async () => {
  const here = 'aaaabbbbccccdddd1111', there = '0123456789abcdef2222';
  render(<FleetView />);
  // As the host that makes the phrase.
  fireEvent.click(screen.getByRole('button', { name: 'Add host…' }));
  fireEvent.change(screen.getByLabelText('Hand it over as'), { target: { value: 'phrase' } });
  fireEvent.click(screen.getByRole('button', { name: 'Create phrase' }));
  expect(last('host_pair_create')).toMatchObject({ phrase: true });
  await reply('host_pair_create', { phrase: 'one two three four', link: link({ state: 'issued', endpoint: here, peerHost: undefined, peerName: undefined, expiresAt: Date.now() + 3_600_000 }) });
  expect((screen.getByLabelText('Phrase') as HTMLTextAreaElement).value).toBe('one two three four');
  expect(screen.getByText('aaaa bbbb cccc dddd')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));

  const claim = link({ state: 'claimed', endpoint: here, peerEndpoint: there, peerName: 'far', peerHostName: 'Laptop', expiresAt: Date.now() + 3_600_000 });
  await reply('host_links', { links: [claim] });
  expect(screen.getByText(/its key starts with 0123 4567 89ab cdef/)).toBeTruthy();
  expect(screen.queryByLabelText('What Laptop may do here')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Keys match, pair with Laptop' }));
  expect(last('host_pair_confirm')).toMatchObject({ hostLinkId: 'hl-1' });
  await reply('host_pair_confirm', { link: { ...claim, state: 'confirmed' } });
  await reply('host_links', { links: [{ ...claim, state: 'confirmed' }] });
  expect(screen.queryByRole('button', { name: /Keys match/ })).toBeNull();

  // As the host that uses one.
  fireEvent.click(screen.getByRole('button', { name: 'Enter ticket or phrase…' }));
  fireEvent.change(screen.getByLabelText('Ticket or phrase'), { target: { value: 'one two three four' } });
  fireEvent.click(screen.getByRole('button', { name: 'Check' }));
  await reply('host_pair_check', { preview: { id: 'hl-2', peerHost: 'far', peerEndpoint: there, access: 'view', grants: 'none', expiresAt: Date.now() + 1000, confirm: true } });
  expect(screen.getByText('0123 4567 89ab cdef')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Pair' }));
  const mine = link({ id: 'hl-2', role: 'importer', state: 'claimed', endpoint: here, peerEndpoint: there });
  await reply('host_pair_redeem', { link: mine });
  const waiting = () => screen.queryByRole('dialog', { name: 'Waiting for the other host' });
  expect(waiting()?.textContent).toContain('aaaa bbbb cccc dddd');
  for (const state of ['claimed', 'active'] as const) {
    act(() => __testApplyServerMsg({ t: 'invites_changed', hostId: LOCAL_HOST_ID } as ServerMsg));
    await reply('host_links', { links: [{ ...mine, state }] });
    expect(!!waiting()).toBe(state === 'claimed');
  }
});

it('asks to move a fleet link, keeping the access the hosts have', async () => {
  const child = { peerHost: 'kid', peerName: 'laptop', side: 'child', connected: true, access: 'admin', grants: 'directory', behind: ['nas'] };
  const offline = { ...child, peerHost: 'off', peerName: 'attic', connected: false };
  const button = (name: string) => screen.getByRole('button', { name: `Move the link with ${name} to Iroh` }) as HTMLButtonElement;
  render(<FleetView />);
  await reply('host_links', { treeLinks: [child, offline] });
  expect(button('attic').disabled).toBe(true);
  fireEvent.click(button('laptop'));

  const dialog = within(screen.getByRole('dialog', { name: 'Move the link with laptop to Iroh' }));
  expect(dialog.getByText(/no longer reaches nas/)).toBeTruthy();
  // The messages the child may send today would end with the old link.
  expect(dialog.getByText('Agents on laptop can no longer message agents here.')).toBeTruthy();
  fireEvent.change(dialog.getByLabelText('What laptop may do here'), { target: { value: 'message' } });
  expect(dialog.queryByText(/can no longer message/)).toBeNull();
  fireEvent.click(dialog.getByRole('button', { name: 'Move' }));
  expect(last('host_move')).toMatchObject({ peerHost: 'kid', access: 'admin', grants: 'message' });

  const move = link({ peerHost: 'kid', peerName: 'laptop', replaces: 'child', state: 'issued', expiresAt: Date.now() + 3_600_000 });
  await reply('host_move', { link: move });
  await reply('host_links', { links: [move], treeLinks: [child] });
  expect(button('laptop').disabled).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'Withdraw move with laptop' }));
  fireEvent.click(screen.getByRole('button', { name: 'Withdraw move' }));
  expect(last('host_link_unpair')).toMatchObject({ hostLinkId: 'hl-1' });
});

it('removes a child after confirmation, also from its offline node', async () => {
  const child = { peerHost: 'off', peerName: 'attic', side: 'child', connected: false, access: 'admin', grants: 'message', lastSeen: 1 };
  useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, name: 'Here', local: true }, { id: 'off', name: 'attic', status: 'offline', route: ['off'] }, { id: 'on', name: 'nas', status: 'connected', route: ['on'] }] });
  render(<FleetView />);
  await reply('host_links', { treeLinks: [child, { ...child, peerHost: 'up', peerName: 'root', side: 'parent' }, { ...child, peerHost: 'on', peerName: 'nas', connected: true, dialed: true }] });
  const row = (name: string) => screen.queryByRole('button', { name: `Remove ${name}…` }) as HTMLButtonElement | null;
  expect(row('root')).toBeNull();
  expect(row('nas')?.disabled).toBe(true);
  expect(screen.queryByRole('button', { name: 'Remove nas from the fleet…' })).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: 'Remove attic from the fleet…' }));
  fireEvent.click(screen.getByRole('button', { name: 'Keep' }));
  fireEvent.click(row('attic')!);
  expect(last('host_remove')).toBeUndefined();
  fireEvent.click(screen.getByRole('button', { name: 'Remove attic' }));
  expect(last('host_remove')).toMatchObject({ peerHost: 'off' });
  await reply('host_remove', { peerHost: 'off' });
  await act(async () => __testApplyServerMsg({ t: 'hosts', hosts: [] }));
  await reply('host_links', { treeLinks: [] });
  expect(screen.queryByText('attic')).toBeNull();
});

it('shows a host that only agents link, with its links', async () => {
  const invite = (over: Partial<InviteInfo>): InviteInfo => ({
    id: 'i1', role: 'issuer', state: 'active', agent: { host: 'me', agent: 'a', name: 'yours' }, peer: { host: 'far', agent: 'b', name: 'theirs' },
    peerHostName: 'Janus', budgetIn: 1, budgetOut: 1, createdAt: 1, expiresAt: Date.now() + 23 * 3_600_000, path: 'relayed', ...over,
  });
  useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, name: 'Here', local: true }, { id: 'route@x', nodeId: 'known', name: 'nas', status: 'connected' }] });
  render(<FleetView />);
  await reply('invite_list', { invites: [
    invite({}), invite({ id: 'i2', peer: { host: 'known', agent: 'c', name: 'known' }, peerHostName: 'Known' }),
    invite({ id: 'i3', state: 'ended', peer: { host: 'old', agent: 'c', name: 'old' }, peerHostName: 'Old' }), invite({ id: 'i4', state: 'issued', peer: undefined, peerHostName: undefined }),
  ] });
  expect(screen.getAllByRole('button', { name: /^Agent links with/ })).toHaveLength(1);
  fireEvent.keyDown(screen.getByRole('button', { name: 'Agent links with Janus: @yours ↔ @theirs · ends in 23 h' }), { key: 'Enter' });
  const links = within(screen.getByRole('region', { name: 'Agent links' }));
  fireEvent.click(links.getByRole('button', { name: 'Revoke @theirs' }));
  fireEvent.click(links.getByRole('button', { name: 'End link' }));
  expect(last('invite_revoke')).toMatchObject({ inviteId: 'i1' });
  await reply('invite_revoke', { invite: invite({ state: 'ended' }) });
  await reply('invite_list', { invites: [] });
  expect(screen.queryByText('Janus')).toBeNull();
  expect(screen.queryByRole('region', { name: 'Agent links' })).toBeNull();
});

it('changes what a paired host may do here, and unpairs it after confirmation', async () => {
  render(<FleetView />);
  await reply('host_links', { links: [link()] });
  const select = screen.getByLabelText('What desk may do here');
  // It has no access the other way, so taking this away would end the link.
  expect(within(select).queryByRole('option', { name: 'No access' })).toBeNull();
  fireEvent.change(select, { target: { value: 'view' } });
  expect(last('host_link_access')).toMatchObject({ hostLinkId: 'hl-1', grants: 'view' });
  await reply('host_link_access', { link: link({ grants: 'view' }) });
  await reply('host_links', { links: [link({ grants: 'view' })] });

  fireEvent.click(screen.getByRole('button', { name: 'Unpair desk' }));
  expect(last('host_link_unpair')).toBeUndefined();
  fireEvent.click(screen.getByRole('button', { name: 'Unpair' }));
  expect(last('host_link_unpair')).toMatchObject({ hostLinkId: 'hl-1' });
});
