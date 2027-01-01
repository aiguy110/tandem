import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore, type SessionView } from '../store';
import { WsClient } from '../ws/client';
import type { ClientMsg, HeldMessage, InviteInfo, InvitePreview, PaddlerView, ServerMsg } from '../wire';
import { InviteSection, InvitesModal } from './Invites';
import { QuickSendModal, __testForgetQuickSendDraft } from './QuickSendModal';

const initialState = useStore.getState();
const HOUR = 3_600_000;
let sent: ClientMsg[] = [];

beforeEach(() => {
  sent = [];
  vi.spyOn(WsClient.prototype, 'send').mockImplementation((m) => { sent.push(m); return true; });
  useStore.setState({ conn: 'connected', hosts: [{ id: LOCAL_HOST_ID, name: 'Here', local: true }, { id: 'builder', name: 'Builder', status: 'connected' }] });
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
  localStorage.clear();
  __testForgetQuickSendDraft();
});

const link = (over: Partial<InviteInfo> = {}): InviteInfo => ({
  id: 'inv-1', role: 'importer', state: 'active',
  agent: { host: 'here', agent: 'sess-1', name: 'planner' },
  peer: { host: 'far', agent: 'sess-9', name: 'worker', ref: '@session:farhost/worker' },
  budgetIn: 60, budgetOut: 60, createdAt: Date.now(), expiresAt: Date.now() + 24 * HOUR - 1000, path: 'relayed', ...over,
});
const preview = (): InvitePreview => ({
  id: 'inv-1', peer: { host: 'far', agent: 'sess-9', name: 'worker' }, peerHostName: 'farhost', peerEndpoint: 'endpoint-key',
  budgetIn: 60, budgetOut: 30, expiresAt: Date.now() + 24 * HOUR, actsForOwner: true,
});

const last = <T extends ClientMsg['t']>(t: T) => sent.filter((m): m is Extract<ClientMsg, { t: T }> => m.t === t).at(-1)!;
async function reply(t: ClientMsg['t'], body: object) {
  const { corrId } = last(t) as { corrId?: string };
  await act(async () => __testApplyServerMsg({ t, corrId, ...body } as ServerMsg));
}

it('creates a one-way invite on the agent\'s host and shows its ticket once', async () => {
  render(<InviteSection target={{ hostId: 'builder', agent: { sessionId: 'sess-1' }, name: 'planner' }} />);
  expect(last('invite_list')).toMatchObject({ hostId: 'builder', sessionId: 'sess-1' });
  fireEvent.click(screen.getByRole('button', { name: 'Create invite…' }));
  fireEvent.change(screen.getByLabelText('Lasts for'), { target: { value: 'custom' } });
  fireEvent.change(screen.getByLabelText('Amount of time'), { target: { value: '31' } });
  fireEvent.change(screen.getByLabelText('Who may send messages'), { target: { value: 'in' } });
  fireEvent.change(screen.getByLabelText('Messages per hour to @planner'), { target: { value: '5' } });
  fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
  expect(screen.getByRole('alert').textContent).toContain('30 days');
  expect(last('invite_create')).toBeUndefined();

  fireEvent.change(screen.getByLabelText('Unit of time'), { target: { value: '3600' } });
  fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
  expect(last('invite_create')).toMatchObject({ hostId: 'builder', sessionId: 'sess-1', budgetIn: 5, budgetOut: 0, lifetimeSec: 31 * 3600 });

  await reply('invite_create', { ticket: 'secret-ticket', invite: link({ role: 'issuer', state: 'issued', peer: undefined }) });
  expect((screen.getByLabelText('Ticket') as HTMLTextAreaElement).value).toBe('secret-ticket');
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  expect(document.body.innerHTML).not.toContain('secret-ticket');
});

it('creates an invite as a phrase, and says so when an older host makes a ticket', async () => {
  render(<InviteSection target={{ agent: { sessionId: 'sess-1' }, name: 'planner' }} />);
  const create = async (body: object) => {
    fireEvent.click(screen.getByRole('button', { name: 'Create invite…' }));
    fireEvent.change(screen.getByLabelText('Hand it over as'), { target: { value: 'phrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
    expect(last('invite_create')).toMatchObject({ phrase: true });
    await reply('invite_create', body);
  };
  const redeemBy = Date.now() + HOUR;
  await create({ phrase: 'correct horse battery yo-yo', invite: link({ role: 'issuer', state: 'issued', peer: undefined, redeemBy }) });
  expect((screen.getByLabelText('Phrase') as HTMLTextAreaElement).value).toBe('correct horse battery yo-yo');
  expect(screen.getByRole('dialog').textContent).toContain(`works until ${new Date(redeemBy).toLocaleString()}`);
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  expect(document.body.innerHTML).not.toContain('battery');

  await create({ ticket: 'secret-ticket', invite: link({ role: 'issuer', state: 'issued', peer: undefined }) });
  expect((screen.getByLabelText('Ticket') as HTMLTextAreaElement).value).toBe('secret-ticket');
  expect(screen.getByRole('dialog').textContent).toContain('too old for phrases');
});

it('shows an unused phrase as ended after its hour, and the link it became as live', async () => {
  render(<InviteSection target={{ agent: { slug: 'visa' }, name: 'visa' }} />);
  const redeemBy = Date.now() - 1000;
  await reply('invite_list', { invites: [link({ id: 'used', role: 'issuer', redeemBy }), link({ id: 'unused', role: 'issuer', state: 'issued', peer: undefined, redeemBy })] });
  expect(within(screen.getByRole('list', { name: 'Invites and links' })).getAllByRole('listitem')).toHaveLength(1);
  expect(screen.getByText('@session:farhost/worker')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Show 1 ended' }));
  expect(screen.getByText('Unused invite')).toBeTruthy();
});

it('lists links with their connection, revokes one, and refreshes on invites_changed', async () => {
  render(<InviteSection target={{ agent: { slug: 'visa' }, name: 'visa' }} />);
  expect(last('invite_list')).toMatchObject({ slug: 'visa' });
  await reply('invite_list', { invites: [
    link(),
    link({ id: 'inv-2', peer: { host: 'far', agent: 'old', name: 'old', ref: '@session:farhost/old' }, expiresAt: Date.now() - 1000 }),
    link({ id: 'inv-3', peer: { host: 'far', agent: 'met', name: 'met', ref: '@session:farhost/met' }, expiresAt: Date.now() - 1000, introducedBy: 'office' }),
  ] });
  expect(screen.getByText('relayed')).toBeTruthy();
  expect(screen.getByText(/ends/).textContent).toBe('ends in 24 h');
  // Past its deadline: ended, whatever the daemon last said.
  expect(screen.queryByText('@session:farhost/old')).toBeNull();
  expect(screen.queryByText(/introduced by/)).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Show 2 ended' }));
  expect(screen.getByText('introduced by office')).toBeTruthy();
  expect(screen.getByText('@session:farhost/old')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Revoke @worker' }));
  expect(last('invite_revoke')).toBeUndefined();
  fireEvent.click(screen.getByRole('button', { name: 'End link' }));
  expect(last('invite_revoke')).toMatchObject({ inviteId: 'inv-1' });

  const before = sent.filter((m) => m.t === 'invite_list').length;
  await act(async () => __testApplyServerMsg({ t: 'invites_changed', hostId: 'builder' }));
  expect(sent.filter((m) => m.t === 'invite_list')).toHaveLength(before);
  await act(async () => __testApplyServerMsg({ t: 'invites_changed' }));
  expect(sent.filter((m) => m.t === 'invite_list')).toHaveLength(before + 1);
});

function quickSend(text: string) {
  useStore.setState({
    modal: 'quick-send', sessions: { 'sess-1': { id: 'sess-1', name: 'planner', events: [], workspace: { repo: 'tandem' } } as unknown as SessionView }, focusedId: 'sess-1',
    quickSends: [], quickSendPrefs: { default: 'local/visa', recent: {} },
    paddlersByHost: { [LOCAL_HOST_ID]: { paddlers: [{ slug: 'visa', name: 'Visa', status: 'active' } as PaddlerView], available: [], proposals: [] } },
  });
  render(<QuickSendModal />);
  const input = screen.getAllByRole('textbox').at(-1) as HTMLTextAreaElement;
  fireEvent.change(input, { target: { value: text, selectionStart: text.length } });
  return input;
}

it('redeems before sending a text that names @ad-hoc-peer, then sends it with the mention in its place', async () => {
  const input = quickSend('ask @ad-hoc-peer to help');
  fireEvent.keyDown(input, { key: 'Enter' });
  const dialog = screen.getByRole('dialog', { name: 'Redeem invite' });
  expect(last('quick_send')).toBeUndefined();

  fireEvent.change(within(dialog).getByLabelText('Ticket or phrase'), { target: { value: ' tandem-invite-1:tick et ' } });
  fireEvent.click(within(dialog).getByRole('button', { name: 'Check invite' }));
  expect(last('invite_check').ticket).toBe('tandem-invite-1:ticket');
  await reply('invite_check', { preview: preview() });
  expect(dialog.textContent).toContain('endpoint-key');
  fireEvent.change(within(dialog).getByLabelText(/Name for its host/), { target: { value: 'pal' } });
  fireEvent.change(within(dialog).getByLabelText(/per hour from @worker/), { target: { value: '10' } });
  fireEvent.click(within(dialog).getByRole('button', { name: 'Redeem invite' }));
  // Only what was narrowed is sent.
  const { corrId: _, ...request } = last('invite_redeem');
  expect(request).toEqual({ t: 'invite_redeem', ticket: 'tandem-invite-1:ticket', slug: 'visa', alias: 'pal', budgetIn: 10 });

  await reply('invite_redeem', { invite: link({ peer: { host: 'far', agent: 'sess-9', name: 'worker', ref: '@session:pal/worker' } }) });
  await waitFor(() => expect(last('quick_send')).toMatchObject({ slug: 'visa', text: 'ask @session:pal/worker to help' }));
  expect(screen.queryByRole('dialog', { name: 'Redeem invite' })).toBeNull();
  expect(last('hold_message')).toBeUndefined();
  expect(JSON.stringify(localStorage)).not.toContain('ticket');
});

const issued = (over: Partial<InviteInfo> = {}) => link({ id: 'a1b2c3d4e5f6', role: 'issuer', state: 'issued', peer: undefined, ...over });
const waiting = (over: Partial<HeldMessage> = {}): HeldMessage => ({
  id: 'held-1', slug: 'visa', state: 'waiting', text: 'ask @ad-hoc-peer:a1b2c3d4 to help', createdAt: Date.now(),
  invites: [{ ...issued(), token: 'a1b2c3d4' }], ...over,
});

it('creates an invite instead when sending, then has the daemon keep the message', async () => {
  const input = quickSend('ask @ad-hoc-peer to help');
  fireEvent.keyDown(input, { key: 'Enter' });
  fireEvent.click(screen.getByRole('button', { name: 'Create invite instead…' }));
  fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
  await reply('invite_create', { ticket: 'secret-ticket', invite: issued() });
  expect(last('hold_message')).toBeUndefined();
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  await waitFor(() => expect(last('hold_message')).toMatchObject({ slug: 'visa', text: 'ask @ad-hoc-peer:a1b2c3d4 to help' }));
  expect(last('quick_send')).toBeUndefined();

  // Unconfirmed: the text stays, and sending it again must not keep it twice.
  const { id } = last('hold_message');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: last('hold_message').corrId!, ok: false, error: 'no answer' }));
  expect(input.value).toBe('ask @ad-hoc-peer:a1b2c3d4 to help');
  fireEvent.keyDown(input, { key: 'Enter' });
  await waitFor(() => expect(sent.filter((m) => m.t === 'hold_message')).toHaveLength(2));
  expect(last('hold_message').id).toBe(id);
  await reply('hold_message', { ok: true, held: waiting({ id }) });
  expect(useStore.getState().modal).toBe('none');
  expect(useStore.getState().quickSends).toMatchObject([{ id, status: 'waiting' }]);
  // Entered the inbox.
  await act(async () => __testApplyServerMsg({ t: 'quick_send_states', states: { [id]: 'claimed' } } as ServerMsg));
  expect(useStore.getState().quickSends).toMatchObject([{ id, status: 'pending' }]);
  expect(JSON.stringify(localStorage)).not.toContain('secret-ticket');
});

it('shows what a waiting message waits for, and offers a new invite when it cannot come', async () => {
  const input = quickSend('');
  // Newest request per host: this one asked first, then builder.
  const list = async (...messages: HeldMessage[]) => {
    const { corrId } = sent.filter((m) => m.t === 'held_messages' && !m.hostId).at(-1) as { corrId: string };
    await act(async () => __testApplyServerMsg({ t: 'held_messages', corrId, messages } as ServerMsg));
  };
  const refresh = () => act(async () => __testApplyServerMsg({ t: 'invites_changed' }));
  await list(waiting(), waiting({ id: 'other', slug: undefined, sessionId: 'sess-1' }));
  const group = screen.getByRole('group', { name: 'Waiting for a link' });
  expect(within(group).getAllByRole('status')).toHaveLength(1);
  expect(within(group).getByRole('status').textContent).toBe('Waiting for the invite to be redeemed, ends in 24 h');
  await refresh();
  await list(waiting({ invites: [{ ...issued({ checkedAt: Date.now() }), token: 'a1b2c3d4' }] }));
  expect(within(group).getByRole('status').textContent).toContain('opened the invite');

  const over = waiting({ invites: [{ ...issued({ state: 'ended', endReason: 'revoked' }), token: 'a1b2c3d4' }] });
  await refresh();
  await list(over);
  expect(within(group).getByRole('status').textContent).toBe('Not sent: the invite was revoked here');
  fireEvent.click(within(group).getByRole('button', { name: 'New invite…' }));
  fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
  expect(last('invite_create')).toMatchObject({ slug: 'visa' });
  await reply('invite_create', { ticket: 'secret-ticket', invite: issued({ id: 'ffff0000eeee' }) });
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  expect(last('held_resume')).toMatchObject({ id: 'held-1', heldToken: 'a1b2c3d4', inviteId: 'ffff0000eeee' });
  await reply('held_resume', { ok: true, held: waiting() });
  await list(over);

  // Editing takes the message back; its dead mention asks for an invite again.
  fireEvent.change(input, { target: { value: 'busy' } });
  fireEvent.click(within(group).getByRole('button', { name: 'Edit' }));
  expect(last('held_remove')).toBeUndefined();
  fireEvent.change(input, { target: { value: '' } });
  fireEvent.click(within(group).getByRole('button', { name: 'Edit' }));
  expect(last('held_remove')).toMatchObject({ id: 'held-1' });
  await reply('held_remove', { ok: true });
  await list();
  expect(input.value).toBe('ask @ad-hoc-peer to help');
  expect(screen.queryByRole('group', { name: 'Waiting for a link' })).toBeNull();
});

it('retries a waiting message that failed', async () => {
  quickSend('');
  const { corrId } = sent.filter((m) => m.t === 'held_messages' && !m.hostId).at(-1) as { corrId: string };
  await act(async () => __testApplyServerMsg({ t: 'held_messages', corrId, messages: [waiting({ state: 'failed', error: 'the session is not open', text: 'ask @session:pal/worker', invites: [] })] } as ServerMsg));
  expect(screen.getByRole('status').textContent).toBe('Not sent: the session is not open');
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(last('held_resume')).toMatchObject({ id: 'held-1' });
  expect(last('held_resume').inviteId).toBeUndefined();
});

it('creates an invite from @ad-hoc-peer and ties the mention to it', async () => {
  const input = quickSend('hi @ad-h');
  fireEvent.keyDown(input, { key: 'Enter' });
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(input.value).toBe('hi @ad-h');

  fireEvent.change(input, { target: { value: 'hi @ad-ho', selectionStart: 9 } });
  fireEvent.mouseDown(screen.getByText('create invite'));
  fireEvent.click(screen.getByRole('button', { name: 'Create invite' }));
  expect(last('invite_create')).toMatchObject({ slug: 'visa' });
  await reply('invite_create', { ticket: 'secret-ticket', invite: issued() });
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  expect(input.value).toBe('hi @ad-hoc-peer:a1b2c3d4 ');
  expect(useStore.getState().modal).toBe('quick-send');
  expect(last('hold_message')).toBeUndefined();
  expect(last('quick_send')).toBeUndefined();
});

it.each([
  ['at the caret', 'ask to help', 3, 'ask @session:pal/worker to help'],
  ['in place of @ad-hoc-peer', 'ask @ad-hoc-peer to help', 0, 'ask @session:pal/worker to help'],
])('redeems a ticket pasted into the text, %s', async (_, text, caret, want) => {
  const input = quickSend(text);
  input.setSelectionRange(caret, caret);
  // Not prevented: an ordinary paste.
  expect(fireEvent.paste(input, { clipboardData: { files: [], getData: () => 'see tandem-invite-1:abc' } })).toBe(true);
  expect(fireEvent.paste(input, { clipboardData: { files: [], getData: () => ' tandem-invite-1:ab\r\n  c_-9\n' } })).toBe(false);
  expect(input.value).toBe(text);
  const dialog = screen.getByRole('dialog', { name: 'Redeem invite' });
  expect((within(dialog).getByLabelText('Ticket or phrase') as HTMLInputElement).value).toBe('tandem-invite-1:abc_-9');
  // Checking contacts the issuer, so it waits for the user.
  expect(last('invite_check')).toBeUndefined();
  fireEvent.click(within(dialog).getByRole('button', { name: 'Check invite' }));
  await reply('invite_check', { preview: preview() });
  fireEvent.click(within(dialog).getByRole('button', { name: 'Redeem invite' }));
  await reply('invite_redeem', { invite: link({ peer: { host: 'far', agent: 'sess-9', name: 'worker', ref: '@session:pal/worker' } }) });
  await waitFor(() => expect(input.value).toBe(want));
  expect(JSON.stringify(localStorage)).not.toContain('tandem-invite-1');
});

it('offers to redeem at @ad-hoc-peer, and Escape cancels only the dialog', () => {
  const input = quickSend('hi @ad-h');
  fireEvent.mouseDown(screen.getByText('redeem invite'));
  const ticket = screen.getByLabelText('Ticket or phrase');
  fireEvent.keyDown(ticket, { key: 'Escape' });
  expect(screen.queryByRole('dialog', { name: 'Redeem invite' })).toBeNull();
  expect(useStore.getState().modal).toBe('quick-send');
  expect(input.value).toBe('hi @ad-h');
});

it('sends a phrase as typed, and keeps it after a failed check', async () => {
  render(<InviteSection target={{ agent: { sessionId: 'sess-1' }, name: 'planner' }} />);
  fireEvent.click(screen.getByRole('button', { name: 'Redeem invite…' }));
  fireEvent.change(screen.getByLabelText('Ticket or phrase'), { target: { value: 'correct horse ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Check invite' }));
  expect(last('invite_check').ticket).toBe('correct horse ');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: last('invite_check').corrId!, ok: false, error: 'no answer from the peer' }));
  expect(screen.getByRole('alert').textContent).toBe('no answer from the peer');
  expect((screen.getByLabelText('Ticket or phrase') as HTMLInputElement).value).toBe('correct horse ');
});

it('saves relays for the picked host, keeping edits across a refresh', async () => {
  render(<InvitesModal />);
  fireEvent.change(screen.getByLabelText('Host'), { target: { value: 'builder' } });
  expect(last('invite_list')).toMatchObject({ hostId: 'builder' });
  const relays = { public: true, custom: [], available: true, running: false, connected: [], endpointId: 'key' };
  await reply('relay_settings', { relays });
  fireEvent.click(screen.getByLabelText(/public relays/));
  expect(screen.getByText(/Without a relay/)).toBeTruthy();
  fireEvent.change(screen.getByLabelText(/Your own relays/), { target: { value: 'https://a.example\n\nhttps://b.example\n' } });
  await act(async () => __testApplyServerMsg({ t: 'invites_changed', hostId: 'builder' }));
  await reply('relay_settings', { relays });
  fireEvent.click(screen.getByRole('button', { name: 'Save relays' }));
  expect(last('relay_settings')).toMatchObject({ hostId: 'builder', relays: { public: false, custom: ['https://a.example', 'https://b.example'] } });
  await reply('relay_settings', { relays: { ...relays, public: false, custom: ['https://a.example', 'https://b.example'] } });
  expect(screen.getByText('Saved')).toBeTruthy();
});
