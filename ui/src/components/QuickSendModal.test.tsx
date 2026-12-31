import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore, type SessionView } from '../store';
import { WsClient } from '../ws/client';
import type { ClientMsg, PaddlerView, SpawnOptions } from '../wire';
import { sessionRef } from '../messaging';
import { QuickSendModal, __testForgetQuickSendDraft } from './QuickSendModal';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  useStore.setState(initialState, true);
  localStorage.clear();
  __testForgetQuickSendDraft();
});

const paddler = (slug: string, name: string, status: PaddlerView['status'] = 'active') => ({ slug, name, status }) as PaddlerView;

// Accepts every attachment upload; `uploads` records each request.
function stubUploads() {
  const uploads: { url: string; body: string }[] = [];
  class FakeUpload {
    status = 0;
    responseText = '';
    upload: { onprogress?: (event: { loaded: number }) => void } = {};
    onload?: () => void;
    onerror?: () => void;
    url = '';
    open(_method: string, url: string) { this.url = url; }
    setRequestHeader() {}
    send(file: File) {
      const reader = new FileReader();
      reader.onload = () => {
        uploads.push({ url: this.url, body: String(reader.result) });
        this.upload.onprogress?.({ loaded: file.size });
        this.status = 201;
        this.responseText = JSON.stringify({ uploadId: `up-${uploads.length}`, size: file.size });
        this.onload?.();
      };
      reader.readAsText(file);
    }
  }
  vi.stubGlobal('XMLHttpRequest', FakeUpload);
  return uploads;
}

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

const highlighted = () => screen.getByRole('option', { selected: true }).textContent;
const target = () => document.querySelector('.quick-send-target')?.textContent;

it('shows only the default until Tab opens the picker, then sends to the picked federated paddler', async () => {
  const { messages, ref } = setup();
  expect(screen.queryByRole('listbox')).toBeNull();
  expect(target()).toContain('Visa');
  expect(messages()).toContainEqual(expect.objectContaining({ t: 'list_paddlers', hostId: 'builder' }));
  const input = screen.getByLabelText('Message');
  fireEvent.keyDown(input, { key: 'Tab' });
  expect(screen.getAllByRole('option').map((row) => row.textContent?.split('/')[0])).toEqual(['DeployBuilder', 'Taxeslocal', 'Visalocal']);
  const filter = screen.getByLabelText('Filter paddlers');
  expect(document.activeElement).toBe(filter);
  expect(highlighted()).toContain('Visa');
  fireEvent.keyDown(filter, { key: 'Tab' });
  fireEvent.keyDown(filter, { key: 'Tab' });
  expect(highlighted()).toContain('Taxes');
  expect(highlighted()).toContain('paused');
  // Escape leaves the picker, not the modal, and keeps the target.
  fireEvent.keyDown(filter, { key: 'Escape' });
  expect(screen.queryByRole('listbox')).toBeNull();
  expect(useStore.getState().modal).toBe('quick-send');
  expect(target()).toContain('Visa');

  fireEvent.keyDown(input, { key: 'Tab' });
  fireEvent.change(screen.getByLabelText('Filter paddlers'), { target: { value: 'dep' } });
  expect(screen.getAllByRole('option')).toHaveLength(1);
  expect((input as HTMLTextAreaElement).value).toBe('');
  fireEvent.keyDown(screen.getByLabelText('Filter paddlers'), { key: 'Enter' });
  expect(screen.queryByRole('listbox')).toBeNull();
  expect(target()).toContain('Deploy');
  expect(document.activeElement).toBe(input);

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
  // The closing modal still holds the text; Enter there must not send it again.
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(messages().filter((m) => m.t === 'quick_send')).toHaveLength(1);
});

it('closes the picker on a click elsewhere', () => {
  setup();
  fireEvent.keyDown(screen.getByLabelText('Message'), { key: 'Tab' });
  fireEvent.blur(screen.getByLabelText('Filter paddlers'));
  expect(screen.queryByRole('listbox')).toBeNull();
  expect(target()).toContain('Visa');
});

it('completes @new-repo-session: references', () => {
  setup();
  const input = screen.getByLabelText('Message') as HTMLTextAreaElement;
  fireEvent.change(input, { target: { value: 'ask @new-repo', selectionStart: 13, selectionEnd: 13 } });
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(input.value).toBe('ask @new-repo-session:');
  // Hosts to spawn on follow.
  expect(screen.getAllByText('host to spawn on').length).toBeGreaterThan(0);
  fireEvent.change(input, { target: { value: '' } });
});

it('completes @current-session to the focused session reference', () => {
  const { ref } = setup();
  const input = screen.getByLabelText('Message') as HTMLTextAreaElement;
  fireEvent.change(input, { target: { value: 'look at @cur', selectionStart: 12, selectionEnd: 12 } });
  expect(screen.getByText(/planner/)).toBeTruthy();
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(input.value).toBe(`look at ${ref} `);
});

it('completes @files from the selected paddler workspace on its host', async () => {
  const { messages } = setup();
  const input = screen.getByLabelText('Message') as HTMLTextAreaElement;
  fireEvent.keyDown(input, { key: 'Tab' });
  fireEvent.change(screen.getByLabelText('Filter paddlers'), { target: { value: 'dep' } });
  fireEvent.keyDown(screen.getByLabelText('Filter paddlers'), { key: 'Enter' });
  fireEvent.change(input, { target: { value: 'read @src/ma', selectionStart: 12, selectionEnd: 12 } });
  const list = await vi.waitFor(() => {
    const request = messages().find((m) => m.t === 'list_workspace_entries');
    if (!request) throw new Error('not requested yet');
    return request;
  });
  expect(list).toEqual({ t: 'list_workspace_entries', paddler: 'deploy', hostId: 'builder', path: 'src', corrId: expect.any(String) });
  await act(async () => __testApplyServerMsg({ t: 'workspace_entries', corrId: list.corrId, entries: [{ path: 'src/main.go', isDir: false }] }));
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(input.value).toBe('read @src/main.go ');
  fireEvent.change(input, { target: { value: '' } });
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

it('uploads attached files and names them in the send, even without text', async () => {
  const uploads = stubUploads();
  const { messages } = setup();
  fireEvent.change(screen.getByLabelText('Message'), { target: { value: '' } });
  const file = new File(['hello log'], 'run.log', { type: 'text/plain' });
  fireEvent.change(screen.getByLabelText('Attach files'), { target: { files: [file] } });
  expect(screen.getByText('run.log')).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: 'Send' }));
    await vi.waitFor(() => {
      if (!messages().some((m) => m.t === 'quick_send')) throw new Error('not sent yet');
    });
  });
  expect(uploads).toEqual([{ url: '/api/quick-send/uploads', body: 'hello log' }]);
  const send = messages().find((m) => m.t === 'quick_send');
  expect(send).toMatchObject({ slug: 'visa', text: '', attachments: [{ name: 'run.log', mimeType: 'text/plain', uploadId: 'up-1' }] });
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

it('restores the text, picked paddler and pasted image after a reload', async () => {
  const uploads = stubUploads();
  setup();
  const input = screen.getByLabelText('Message');
  fireEvent.keyDown(input, { key: 'Tab' });
  fireEvent.change(screen.getByLabelText('Filter paddlers'), { target: { value: 'dep' } });
  fireEvent.keyDown(screen.getByLabelText('Filter paddlers'), { key: 'Enter' });
  fireEvent.change(input, { target: { value: 'see this' } });
  const image = new File(['png bytes'], 'shot.png', { type: 'image/png' });
  await act(async () => {
    fireEvent.paste(input, { clipboardData: { files: [image] } });
    await vi.waitFor(() => {
      if (!localStorage.getItem('tandem.quickSendDraftFiles')) throw new Error('not saved yet');
    });
  });

  cleanup();
  __testForgetQuickSendDraft();
  const { messages } = setup();
  expect((screen.getByLabelText('Message') as HTMLTextAreaElement).value).toBe('see this');
  expect(target()).toContain('Deploy');
  expect(screen.getByText('shot.png')).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: 'Send' }));
    await vi.waitFor(() => {
      if (!messages().some((m) => m.t === 'quick_send')) throw new Error('not sent yet');
    });
  });
  // The browsed daemon relays a federated paddler's upload to its host.
  expect(uploads).toEqual([{ url: '/api/quick-send/uploads?hostId=builder', body: 'png bytes' }]);
  const send = messages().find((m) => m.t === 'quick_send');
  expect(send).toMatchObject({ slug: 'deploy', hostId: 'builder', text: 'see this', attachments: [{ name: 'shot.png', mimeType: 'image/png', uploadId: 'up-1' }] });
  if (send?.t !== 'quick_send') throw new Error('no quick_send');
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: send.corrId, ok: true, state: 'pending' }));
  expect(localStorage.getItem('tandem.quickSendDraft')).toBeNull();
  expect(localStorage.getItem('tandem.quickSendDraftFiles')).toBeNull();
});

it('refuses attachments over the image limit', () => {
  setup();
  fireEvent.change(screen.getByLabelText('Message'), { target: { value: '' } });
  const images = Array.from({ length: 5 }, (_, i) => new File(['x'], `${i}.png`, { type: 'image/png' }));
  fireEvent.change(screen.getByLabelText('Attach files'), { target: { files: images } });
  expect(screen.getByRole('alert').textContent).toBe('Quick send takes at most 4 images.');
  expect(screen.getByRole('button', { name: 'Send' })).toHaveProperty('disabled', true);
});

it('sends one message with its own session settings, kept across a reload and only for that paddler', async () => {
  const option = (id: string, category: string, ...values: string[]) => ({ id, name: id, category, type: 'select' as const, currentValue: values[0], options: values.map((value) => ({ value, name: value })) });
  const options = { modes: null, configOptions: [option('model', 'model', 'opus', 'sonnet'), option('effort', 'thought_level', 'low', 'high')] } as unknown as SpawnOptions;
  const profile = { id: 'p-opus', name: 'Opus', autoNamed: true, agent: 'claude', harness: '', model: 'opus', effort: 'low', permission: '', snapshotId: '', createdAt: 0, lastUsedAt: 0 };
  const open = () => {
    const { messages } = setup();
    act(() => useStore.setState({
      agentCatalog: { defaultAgent: 'claude', agents: [{ id: 'claude', name: 'Claude', hasAcp: true, hasTerminal: true, canResume: true }], harnesses: [] },
      profilesByHost: { [LOCAL_HOST_ID]: { profiles: [profile], recentByProject: {} } },
      getSpawnOptions: async () => options, listSnapshots: async () => [],
      paddlersByHost: {
        [LOCAL_HOST_ID]: { paddlers: [{ ...paddler('visa', 'Visa'), profile: 'p-opus', workspaces: [], homeRepo: '/base' }], available: [], proposals: [] },
        builder: { paddlers: [paddler('deploy', 'Deploy')], available: [], proposals: [] },
      },
    }));
    return messages;
  };
  const toggle = () => screen.queryByRole('button', { name: 'Session settings for this message' });
  open();
  expect(toggle()!.textContent).toBe('⋯');
  fireEvent.click(toggle()!);
  const effort = await screen.findByLabelText('Effort') as HTMLSelectElement;
  await vi.waitFor(() => { if (effort.disabled) throw new Error('options not loaded'); });
  expect(effort.value).toBe('low');
  // Escape leaves the settings, not the modal.
  fireEvent.keyDown(effort, { key: 'Escape' });
  expect(screen.queryByLabelText('Effort')).toBeNull();
  expect(useStore.getState().modal).toBe('quick-send');

  fireEvent.click(toggle()!);
  const again = await screen.findByLabelText('Effort') as HTMLSelectElement;
  await vi.waitFor(() => { if (again.disabled) throw new Error('options not loaded'); });
  fireEvent.change(again, { target: { value: 'high' } });
  fireEvent.click(screen.getByRole('button', { name: 'Use for this message' }));
  expect(toggle()!.textContent).toBe('opus · high⋯');
  fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'think hard' } });

  cleanup();
  __testForgetQuickSendDraft();
  const messages = open();
  expect(toggle()!.textContent).toBe('opus · high⋯');
  // Another paddler does not inherit them, nor offer any without admin access.
  act(() => useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: 'builder', name: 'Builder', status: 'connected', access: 'operate' }], quickSendPrefs: { default: 'builder/deploy', recent: {} } }));
  expect(target()).toContain('Deploy');
  expect(toggle()).toBeNull();
  act(() => useStore.setState({ quickSendPrefs: { default: 'local/visa', recent: {} } }));
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Send' })); });
  const send = messages().find((m) => m.t === 'quick_send_launch');
  expect(send).toMatchObject({
    slug: 'visa', text: 'think hard',
    settings: { launch: { agent: 'claude', profile: { id: 'p-opus', model: 'opus', effort: 'high' } } },
  });
  expect(messages().some((m) => m.t === 'quick_send')).toBe(false);
});
