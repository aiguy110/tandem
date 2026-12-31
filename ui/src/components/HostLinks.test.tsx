import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import type { ClientMsg, HostLinkInfo, ServerMsg } from '../wire';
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
  fireEvent.click(screen.getByRole('button', { name: 'Enter ticket…' }));
  fireEvent.change(screen.getByLabelText('Ticket'), { target: { value: ' tic\nket ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Check ticket' }));
  expect(last('host_pair_check')).toMatchObject({ ticket: 'ticket' });
  await reply('host_pair_check', { preview: { id: 'hl-1', peerHost: 'far', peerEndpoint: 'key', access: 'view', grants: 'operate', expiresAt: Date.now() + 1000 } });

  const values = (label: string) => within(screen.getByLabelText(label)).getAllByRole('option').map((o) => (o as HTMLOptionElement).value);
  expect(values('What this host may do there')).toEqual(['none', 'view']);
  expect(values('What the other host may do here')).toEqual(['none', 'view', 'message', 'operate']);
  fireEvent.change(screen.getByLabelText('What the other host may do here'), { target: { value: 'none' } });
  fireEvent.click(screen.getByRole('button', { name: 'Pair' }));
  expect(last('host_pair_redeem')).toMatchObject({ ticket: 'ticket', access: 'view', grants: 'none' });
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
