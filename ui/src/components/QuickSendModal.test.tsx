import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore, type SessionView } from '../store';
import { WsClient } from '../ws/client';
import type { ClientMsg, PaddlerView } from '../wire';
import { sessionRef } from '../messaging';
import { QuickSendModal } from './QuickSendModal';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const paddler = (slug: string, name: string, status: PaddlerView['status'] = 'active') => ({ slug, name, status }) as PaddlerView;

function setup() {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const session = { id: 'sess-1', name: 'planner', events: [] } as unknown as SessionView;
  const hosts = [{ id: LOCAL_HOST_ID, local: true }, { id: 'builder', name: 'Builder', status: 'connected' as const }];
  useStore.setState({
    conn: 'connected', modal: 'quick-send', hosts, sessions: { 'sess-1': session }, focusedId: 'sess-1', quickSends: [],
    quickSendPrefs: { default: 'local/visa', recent: { 'builder/deploy': 5 } },
    paddlersByHost: {
      [LOCAL_HOST_ID]: { paddlers: [paddler('visa', 'Visa'), paddler('taxes', 'Taxes', 'paused')], available: [], proposals: [] },
      builder: { paddlers: [paddler('deploy', 'Deploy')], available: [], proposals: [] },
    },
  });
  render(<QuickSendModal />);
  const messages = () => sent.mock.calls.map(([message]) => message as ClientMsg);
  return { messages, ref: sessionRef(session, hosts) };
}

const selected = () => screen.getByRole('option', { selected: true }).textContent;

it('preselects the default, cycles with Tab, and sends to a federated paddler', async () => {
  const { messages, ref } = setup();
  expect(screen.getAllByRole('option').map((row) => row.textContent?.split('/')[0])).toEqual(['Visalocal', 'DeployBuilder', 'Taxeslocal']);
  expect(messages()).toContainEqual(expect.objectContaining({ t: 'list_paddlers', hostId: 'builder' }));
  const input = screen.getByLabelText('Message');
  fireEvent.keyDown(input, { key: 'Tab' });
  expect(selected()).toContain('Deploy');
  fireEvent.keyDown(input, { key: 'Tab', shiftKey: true });
  fireEvent.keyDown(input, { key: 'Tab', shiftKey: true });
  expect(selected()).toContain('Taxes');
  expect(selected()).toContain('paused');
  fireEvent.keyDown(input, { key: 'Tab', shiftKey: true });

  fireEvent.change(input, { target: { value: 'see @current-session, then ship' } });
  fireEvent.keyDown(input, { key: 'Enter' });
  const send = messages().find((m) => m.t === 'quick_send');
  expect(send).toEqual({ t: 'quick_send', id: expect.any(String), slug: 'deploy', hostId: 'builder', text: `see ${ref}, then ship`, corrId: expect.any(String) });
  if (send?.t !== 'quick_send') throw new Error('no quick_send');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: send.corrId, ok: true, state: 'pending' }));
  expect(useStore.getState().toast?.text).toBe('Queued for Deploy');
  expect(useStore.getState().modal).toBe('none');
  expect(useStore.getState().quickSends[0]).toMatchObject({ id: send.id, key: 'builder/deploy', status: 'queued' });
  expect(messages()).toContainEqual({ t: 'quick_send_used', target: 'builder/deploy' });
});

it('completes @current-session to the focused session reference', () => {
  const { ref } = setup();
  const input = screen.getByLabelText('Message') as HTMLTextAreaElement;
  fireEvent.change(input, { target: { value: 'look at @cur', selectionStart: 12, selectionEnd: 12 } });
  expect(screen.getByText(/planner/)).toBeTruthy();
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(input.value).toBe(`look at ${ref} `);
});

it('keeps the draft and shows the error when the daemon refuses', async () => {
  const { messages } = setup();
  const input = screen.getByLabelText('Message');
  fireEvent.change(input, { target: { value: 'hello' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send' }));
  const send = messages().find((m) => m.t === 'quick_send');
  expect(send).toMatchObject({ slug: 'visa', text: 'hello' });
  expect(send).not.toHaveProperty('hostId');
  if (send?.t !== 'quick_send') throw new Error('no quick_send');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: send.corrId, error: 'paddler is not available' }));
  expect(screen.getByRole('alert').textContent).toBe('paddler is not available');
  expect((input as HTMLTextAreaElement).value).toBe('hello');
  expect(useStore.getState().modal).toBe('quick-send');
});

it('sends attached files inline, even without text', async () => {
  const { messages } = setup();
  fireEvent.change(screen.getByLabelText('Message'), { target: { value: '' } });
  const file = new File(['hello log'], 'run.log', { type: 'text/plain' });
  fireEvent.change(screen.getByLabelText('Attach files'), { target: { files: [file] } });
  expect(screen.getByText('run.log')).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: 'Send' }));
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  const send = messages().find((m) => m.t === 'quick_send');
  expect(send).toMatchObject({ slug: 'visa', text: '', attachments: [{ name: 'run.log', mimeType: 'text/plain', dataB64: btoa('hello log') }] });
  if (send?.t !== 'quick_send') throw new Error('no quick_send');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: send.corrId, ok: true, state: 'pending' }));
  expect(useStore.getState().quickSends[0].preview).toBe('[run.log]');
  expect(useStore.getState().modal).toBe('none');
});

it('lists three recent sends until asked for more', () => {
  const records = Array.from({ length: 5 }, (_, i) => ({ id: `q${i}`, key: 'local/visa', name: 'Visa', hostLabel: 'local', preview: `note ${i}`, at: Date.now(), status: 'delivered' as const }));
  setup();
  act(() => useStore.setState({ quickSends: records }));
  const shown = () => screen.getByLabelText('Recent sends').querySelectorAll('.quick-send-record').length;
  expect(shown()).toBe(3);
  fireEvent.click(screen.getByRole('button', { name: 'Show 2 more' }));
  expect(shown()).toBe(5);
  fireEvent.click(screen.getByRole('button', { name: 'Show less' }));
  expect(shown()).toBe(3);
});

it('offers the photo gallery and files from the attachment menu', () => {
  setup();
  fireEvent.click(screen.getByRole('button', { name: 'Add an attachment' }));
  expect(screen.getAllByRole('menuitem').map((item) => item.textContent)).toEqual(['Photo gallery', 'Files']);
  expect(screen.getByLabelText('Attach photos').getAttribute('accept')).toBe('image/*');
  const photo = new File(['x'], 'shot.png', { type: 'image/png' });
  fireEvent.change(screen.getByLabelText('Attach photos'), { target: { files: [photo] } });
  expect(screen.getByText('shot.png')).toBeTruthy();
  // The draft outlives the modal; leave it empty for the next test.
  fireEvent.click(screen.getByRole('button', { name: 'Remove shot.png' }));
});

it('refuses attachments over the image limit', () => {
  setup();
  fireEvent.change(screen.getByLabelText('Message'), { target: { value: '' } });
  const images = Array.from({ length: 5 }, (_, i) => new File(['x'], `${i}.png`, { type: 'image/png' }));
  fireEvent.change(screen.getByLabelText('Attach files'), { target: { files: images } });
  expect(screen.getByRole('alert').textContent).toBe('Quick send takes at most 4 images.');
  expect(screen.getByRole('button', { name: 'Send' })).toHaveProperty('disabled', true);
});
