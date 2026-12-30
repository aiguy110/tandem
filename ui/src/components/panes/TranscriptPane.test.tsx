import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useStore } from '../../store';
import type { AgentEnvelope, NewRepoSessionTargets, PaddlerView } from '../../wire';
import type { SessionView, StoreState } from '../../store';
import { findSessionToken, findFileToken, findNewRepoSessionToken, findNewPaddlerSessionToken, findPaddlerToken, findSlashToken, TranscriptPane } from './TranscriptPane';
import { __resetForTests } from '../../audio/engine';
import { AudioEngineRoot } from '../audio/AudioEngineRoot';

const initialState = useStore.getState();

// Every render of TranscriptPane sets the audio engine's playlist (even when
// no message has audio yet), and switching agents pauses whatever element it
// was previously driving — jsdom's real HTMLMediaElement.pause() throws "not
// implemented", so stub it globally rather than per audio test.
beforeEach(() => {
  vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
});

describe('message times', () => {
  it('shows when messages were sent, dated once they are not from today', () => {
    const now = new Date();
    const old = new Date(now.getFullYear() - 1, 0, 2, 3, 4).getTime();
    useStore.setState({
      sessions: {
        'session-1': {
          ...agent(),
          events: [
            { seq: 1, ts: old, event: { kind: 'user_message', text: 'Check it.' } },
            { seq: 2, ts: now.getTime() - 1, event: { kind: 'message_chunk', text: 'All ' } },
            { seq: 3, ts: now.getTime(), event: { kind: 'message_chunk', text: 'good.' } },
            { seq: 4, event: { kind: 'user_message', text: 'From an older host.' } },
          ],
          lastSeq: 4,
        },
      },
      order: ['session-1'],
      focusedId: 'session-1',
    });
    const { container } = render(<TranscriptPane />);
    const times = [...container.querySelectorAll('time.message-time')];
    expect(times.map((el) => el.getAttribute('datetime'))).toEqual([new Date(old).toISOString(), now.toISOString()]);
    expect(times[0].textContent).toContain(String(now.getFullYear() - 1));
    expect(times[1].textContent).not.toContain(String(now.getFullYear()));
  });
});

function agent(): SessionView {
  return {
    id: 'session-1',
    name: 'Mobile test',
    workspace: { kind: 'existing', repo: 'repo', repoPath: '/repo', branch: 'main', cwd: '/repo' },
    status: 'idle',
    readSeq: 0,
    events: [{ seq: 1, event: { kind: 'message_chunk', text: 'Select these words on a phone.' } }],
    lastSeq: 1,
    pendingApprovals: [],
    turnNotifications: [],
    hasPty: false,
    shellExited: false,
    historyLoaded: true,
    historyPartial: false,
    shellExitMessage: null,
    browserActive: false,
    browserOwner: 'agent',
    browserTakeoverHeld: false,
    browserAnyActive: false,
    browserInstances: [{ id: 'default', name: 'Default' }],
    browserStates: {},
    browserViewId: 'default',
    browserInstanceRequests: [],
  browserGrants: [],
    takeovers: [],
    secretRequests: [],
    sessionConfig: null,
    usage: null,
    waitingOn: [],
    openAsks: 0,
    commands: [],
    imagePromptSupport: null,
    asideSupport: null,
    steeringSupport: null,
    queuedPrompts: [],
    controlMode: 'transcript',
    adapter: 'acp',
    canHandoff: false,
    audioOnTurnEnd: false,
    audioState: 'idle',
    audioError: null,
    audioSeq: null,
    audioReadySeqs: [],
    audioDurations: {},
    audioReadyRevision: 0,
    audioPosition: null,
  };
}

afterEach(() => {
  cleanup();
  window.getSelection()?.removeAllRanges();
  useStore.setState(initialState, true);
  // Before restoring mocks: __resetForTests() pauses whatever element the
  // engine was driving, and the beforeEach pause() stub needs to still be in
  // place for that (jsdom's real pause() throws "not implemented").
  __resetForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
  delete (URL as unknown as Record<string, unknown>).createObjectURL;
  delete (URL as unknown as Record<string, unknown>).revokeObjectURL;
  delete (navigator as unknown as Record<string, unknown>).mediaSession;
});

describe('TranscriptPane context usage meter', () => {
  it('draws reported markers at their share of the window and turns amber past a soft breakpoint', () => {
    const session = agent();
    session.usage = {
      used: 120_000,
      size: 1_000_000,
      subscription: false,
      updatedAt: Date.now(),
      markers: [
        { tokens: 900_000, kind: 'auto_compact', label: 'Auto-compact' },
        { tokens: 110_000, kind: 'soft_breakpoint' },
        { tokens: 500_000, kind: 'someday_new_kind' },
      ],
    };
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': session }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const meter = render(<TranscriptPane />).getByRole('meter', { name: 'Context window usage' });
    const marks = [...meter.querySelectorAll<HTMLElement>('.usage-meter-mark')];
    expect(marks.map((mark) => [mark.dataset.kind, mark.style.left, mark.className])).toEqual([
      ['soft_breakpoint', '11%', 'usage-meter-mark usage-meter-mark-soft_breakpoint usage-meter-mark-covered'],
      ['someday_new_kind', '50%', 'usage-meter-mark'],
      ['auto_compact', '90%', 'usage-meter-mark usage-meter-mark-auto_compact'],
    ]);
    expect(meter.querySelector('.usage-meter-fill')?.classList.contains('usage-meter-fill-warn')).toBe(true);
    expect(meter.title).toContain('\n110k · Soft breakpoint\n500k · someday_new_kind\n900k · Auto-compact');
  });

  it('keeps the normal fill below every warning marker', () => {
    const session = agent();
    session.usage = {
      used: 90_000, size: 1_000_000, subscription: false, updatedAt: Date.now(),
      markers: [{ tokens: 80_000, kind: 'self_compact_min' }, { tokens: 110_000, kind: 'soft_breakpoint' }],
    };
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': session }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const meter = render(<TranscriptPane />).getByRole('meter', { name: 'Context window usage' });
    expect(meter.querySelector('.usage-meter-fill')?.classList.contains('usage-meter-fill-warn')).toBe(false);
  });
});

describe('TranscriptPane rate-limit widget', () => {
  it('renders daemon state and sends toggle changes back to the daemon', () => {
    const limited = agent();
    limited.events = [{ seq: 2, event: { kind: 'rate_limit', id: 'claude-1', harness: 'claude', resetAt: Date.now() + 3_600_000, detectedAt: Date.now(), enabled: false, state: 'pending' } }];
    const setRateLimitAutoContinue = vi.fn().mockResolvedValue({ sessionId: 'session-1' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': limited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      setRateLimitAutoContinue,
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.getByText('Usage limit reached')).toBeTruthy();
    fireEvent.click(view.getByRole('switch'));
    expect(setRateLimitAutoContinue).toHaveBeenCalledWith('session-1', true, undefined);
  });

  it('uses the normal multiline prompt box to schedule a wake-up message', async () => {
    const limited = agent();
    limited.events = [{ seq: 2, event: { kind: 'rate_limit', id: 'claude-1', harness: 'claude', resetAt: Date.now() + 3_600_000, detectedAt: Date.now(), enabled: false, state: 'pending' } }];
    const setRateLimitAutoContinue = vi.fn().mockResolvedValue({ sessionId: 'session-1' });
    const prompt = vi.fn();
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': limited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'First line.\nSecond line.' }, setRateLimitAutoContinue, prompt,
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.getByPlaceholderText(/Message for the scheduled wake-up/)).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Schedule wake-up' }));
    await waitFor(() => expect(setRateLimitAutoContinue).toHaveBeenCalledWith('session-1', true, 'First line.\nSecond line.'));
    expect(prompt).not.toHaveBeenCalled();
  });

  it('lets "Send now" cancel the wake-up and prompt the agent directly', async () => {
    const limited = agent();
    limited.events = [{ seq: 2, event: { kind: 'rate_limit', id: 'claude-1', harness: 'claude', resetAt: Date.now() + 3_600_000, detectedAt: Date.now(), enabled: true, state: 'pending' } }];
    const setRateLimitAutoContinue = vi.fn().mockResolvedValue({ sessionId: 'session-1' });
    const prompt = vi.fn().mockResolvedValue({ sessionId: 'session-1' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': limited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'continue' }, setRateLimitAutoContinue, prompt,
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.getByRole('button', { name: 'Send now' }));
    expect(setRateLimitAutoContinue).toHaveBeenCalledWith('session-1', false, '');
    fireEvent.click(await view.findByRole('button', { name: 'Send' }));
    await waitFor(() => expect(prompt).toHaveBeenCalled());
  });

  it('restores a wake-up message into the existing queue and edits it in the composer', async () => {
    const limited = agent();
    limited.events = [{ seq: 2, event: { kind: 'rate_limit', id: 'claude-1', harness: 'claude', resetAt: Date.now() + 3_600_000, detectedAt: Date.now(), enabled: true, queuedMessage: 'Resume the deployment notes.\nThen notify me.', state: 'pending' } }];
    const setRateLimitAutoContinue = vi.fn().mockResolvedValue({ sessionId: 'session-1' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': limited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, drafts: {},
      setRateLimitAutoContinue,
    }, true);

    const view = render(<TranscriptPane />);
    const input = view.getByPlaceholderText(/Message for the scheduled wake-up/) as HTMLTextAreaElement;
    expect(input.value).toBe('');
    expect(view.getByText('Wake message (1)')).toBeTruthy();
    expect(view.getByText('Sent when the agent wakes.')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Edit queued prompt 1' }));
    await waitFor(() => expect(input.value).toBe('Resume the deployment notes.\nThen notify me.'));
    fireEvent.change(input, { target: { value: 'A revised wake-up.' } });
    expect(input.value).toBe('A revised wake-up.');
    fireEvent.click(view.getByRole('button', { name: 'Schedule wake-up' }));
    await waitFor(() => expect(setRateLimitAutoContinue).toHaveBeenCalledWith('session-1', true, 'A revised wake-up.'));
    await waitFor(() => expect(input.value).toBe(''));
    fireEvent.click(view.getByRole('button', { name: 'Remove queued prompt 1' }));
    expect(setRateLimitAutoContinue).toHaveBeenCalledWith('session-1', true, '');
  });

  it('hides a rate limit superseded by a later manual prompt', () => {
    const limited = agent();
    limited.events = [{ seq: 2, event: { kind: 'rate_limit', id: 'claude-1', harness: 'claude', resetAt: Date.now() - 60_000, detectedAt: Date.now() - 120_000, enabled: false, state: 'superseded' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': limited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.queryByLabelText('Usage limit')).toBeNull();
  });
});

describe('TranscriptPane prompt submission', () => {
  it('prevents duplicate submissions and reports the daemon queue position', async () => {
    const working = agent();
    working.status = 'working';
    let resolvePrompt!: (result: { disposition: 'queued'; position: number }) => void;
    const prompt = vi.fn().mockImplementation(() => new Promise((resolve) => { resolvePrompt = resolve; }));
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Do the next thing.' }, prompt,
    }, true);

    const view = render(<TranscriptPane />);
    const queue = view.getByRole('button', { name: 'Queue' });
    fireEvent.click(queue);
    fireEvent.click(queue);
    expect(prompt).toHaveBeenCalledOnce();

    await act(async () => resolvePrompt({ disposition: 'queued', position: 2 }));
    expect(view.getByRole('button', { name: 'Queued #2 ✓' })).toBeTruthy();
  });

  function showChild(subagent: Partial<NonNullable<SessionView['subagent']>>, overrides: Partial<SessionView> = {}, state: Partial<StoreState> = {}) {
    const child: SessionView = { ...agent(), parentId: 'parent-1', subagent: { externalId: 'root/1', title: 'Fix tests', state: 'idle', canPrompt: false, ...subagent }, ...overrides };
    useStore.setState({ ...initialState, sessions: { 'session-1': child }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, ...state }, true);
    return render(<TranscriptPane />);
  }

  it('keeps a subagent child the agent no longer runs readable with a disabled composer', () => {
    const view = showChild({ state: 'running', canPrompt: false });
    expect(view.getByText('Select these words on a phone.')).toBeTruthy();
    const input = view.getByPlaceholderText('This subagent is no longer live') as HTMLTextAreaElement;
    expect(input.disabled).toBe(true);
    expect(view.container.querySelector('[data-prompt-agent]')).toBeNull();
    expect(view.queryByRole('button', { name: 'Send result to parent' })).toBeNull();
  });

  it("says Claude subagents can't be messaged", () => {
    const view = showChild({ canPrompt: false }, { agent: 'claude' });
    expect((view.getByPlaceholderText("Claude subagents can't be messaged") as HTMLTextAreaElement).disabled).toBe(true);
  });

  it('prompts a promptable idle child normally', async () => {
    const prompt = vi.fn().mockResolvedValue({});
    const view = showChild({ canPrompt: true }, {}, { drafts: { 'session-1': 'Try again.' }, prompt });
    expect(view.getByPlaceholderText(/^Prompt Fix tests…/)).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Send' }));
    await waitFor(() => expect(prompt).toHaveBeenCalledWith('session-1', 'Try again.'));
  });

  it('steers a running promptable child and offers stop only when it can be cancelled', () => {
    const view = showChild({ state: 'running', canPrompt: true, canCancel: false }, { status: 'working', steeringSupport: true });
    expect(view.getByPlaceholderText(/^Steer the running subagent Fix tests…/)).toBeTruthy();
    expect(view.getByRole('button', { name: 'Steer' })).toBeTruthy();
    expect(view.queryByRole('button', { name: 'Stop subagent' })).toBeNull();
    // The send button already steers; no separate steer control.
    expect(view.queryByRole('button', { name: 'Steer current turn' })).toBeNull();
    cleanup();

    const interrupt = vi.fn();
    const cancellable = showChild({ state: 'running', canPrompt: true, canCancel: true }, { status: 'working' }, { interrupt });
    fireEvent.click(cancellable.getByRole('button', { name: 'Stop subagent' }));
    expect(interrupt).toHaveBeenCalledWith('session-1');
  });

  it("sends the child's result, or the composer text, to its parent", async () => {
    const subagentSendToParent = vi.fn().mockResolvedValue({});
    const view = showChild({ canPrompt: true, canSendToParent: true }, {}, { subagentSendToParent });
    expect(view.queryByRole('button', { name: 'Send text to parent' })).toBeNull();
    const result = view.getByRole('button', { name: 'Send result to parent' });
    expect(result.getAttribute('title')).toMatch(/quiet note/);
    fireEvent.click(result);
    await waitFor(() => expect(subagentSendToParent).toHaveBeenCalledWith('session-1', undefined));

    const input = view.getByPlaceholderText(/^Prompt Fix tests…/) as HTMLTextAreaElement;
    fireEvent.change(input, { target: { value: 'Ship it.' } });
    fireEvent.click(view.getByRole('button', { name: 'Send text to parent' }));
    await waitFor(() => expect(subagentSendToParent).toHaveBeenLastCalledWith('session-1', 'Ship it.'));
    await waitFor(() => expect(input.value).toBe(''));

    fireEvent.change(input, { target: { value: 'Via keyboard.' } });
    fireEvent.keyDown(input, { key: 'Enter', altKey: true });
    await waitFor(() => expect(subagentSendToParent).toHaveBeenLastCalledWith('session-1', 'Via keyboard.'));
  });

  it('shows a send-to-parent rejection', async () => {
    const subagentSendToParent = vi.fn().mockResolvedValue({ error: 'subagent has no result yet' });
    const view = showChild({ canSendToParent: true }, {}, { subagentSendToParent });
    fireEvent.click(view.getByRole('button', { name: 'Send result to parent' }));
    expect((await view.findByRole('alert')).textContent).toBe('subagent has no result yet');
  });
});

describe('TranscriptPane sub-agent groups', () => {
  it('groups attributed output beneath its spawning tool and preserves root output', () => {
    const delegated = agent();
    delegated.events = [
      { seq: 1, event: { kind: 'message_chunk', text: 'Root before.' } },
      { seq: 2, event: { kind: 'tool_call', id: 'task-1', title: 'Explore authentication', status: 'running' } },
      { seq: 3, event: { kind: 'message_chunk', text: 'Child finding.', parentId: 'task-1' } },
      { seq: 4, event: { kind: 'tool_call', id: 'read-1', title: 'Read auth.go', status: 'done', parentId: 'task-1' } },
      { seq: 5, event: { kind: 'message_chunk', text: 'Root after.' } },
    ];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': delegated }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const group = view.getByRole('region', { name: 'Delegated activity for Explore authentication' });
    expect(within(group).getByRole('img', { name: 'Sub-agent' })).toBeTruthy();
    // Delegated activity stays folded inside the spawning card until it is opened.
    expect(within(group).queryByRole('group', { name: 'Sub-agent activity' })).toBeNull();
    expect(view.queryByText('Child finding.')).toBeNull();
    fireEvent.click(within(group).getByText('Explore authentication'));
    const children = within(group).getByRole('group', { name: 'Sub-agent activity' });
    expect(within(children).getByText('Child finding.')).toBeTruthy();
    expect(within(children).getByText('Read auth.go')).toBeTruthy();
    expect(within(children).queryByText('Root after.')).toBeNull();
    expect(view.getByText('Root before.')).toBeTruthy();
    expect(view.getByText('Root after.')).toBeTruthy();
  });

  it('renders nested delegated tool output as nested accessible groups', () => {
    const delegated = agent();
    delegated.events = [
      { seq: 1, event: { kind: 'tool_call', id: 'task-1', title: 'Primary delegate', status: 'running' } },
      { seq: 2, event: { kind: 'tool_call', id: 'task-2', title: 'Nested delegate', status: 'running', parentId: 'task-1' } },
      { seq: 3, event: { kind: 'message_chunk', text: 'Nested result.', parentId: 'task-2' } },
    ];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': delegated }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const outer = view.getByRole('region', { name: 'Delegated activity for Primary delegate' });
    fireEvent.click(within(outer).getByText('Primary delegate'));
    fireEvent.click(within(outer).getByText('Nested delegate'));
    const nested = within(outer).getByRole('region', { name: 'Delegated activity for Nested delegate' });
    expect(within(nested).getByText('Nested result.')).toBeTruthy();
  });

  it('marks an Agent tool call as a sub-agent before any delegated output arrives', () => {
    const delegated = agent();
    delegated.events = [
      { seq: 1, event: { kind: 'tool_call', id: 'task-1', title: 'Review PR', status: 'running', rawInput: { subagent_type: 'general-purpose', prompt: 'Review it' } } },
      { seq: 2, event: { kind: 'tool_call', id: 'read-1', title: 'Read file', status: 'done' } },
    ];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': delegated }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.getAllByRole('img', { name: 'Sub-agent' })).toHaveLength(1);
  });

  it('leaves output with an unknown parent visible at the transcript root', () => {
    const delegated = agent();
    delegated.events = [{ seq: 1, event: { kind: 'message_chunk', text: 'Still visible.', parentId: 'missing-task' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': delegated }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.getByText('Still visible.')).toBeTruthy();
    expect(view.queryByRole('group', { name: 'Sub-agent activity' })).toBeNull();
  });
});

describe('PromptBar attachments', () => {
  it('preserves a pasted image and its upload across session switches', async () => {
    const first = agent();
    first.imagePromptSupport = true;
    const second = { ...agent(), id: 'session-2', name: 'Other session', imagePromptSupport: true };
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': first, 'session-2': second },
      order: ['session-1', 'session-2'],
      focusedId: 'session-1',
      annotations: { 'session-1': [], 'session-2': [] },
    }, true);

    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:pasted-image');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();

    class PendingUpload {
      static current: PendingUpload | null = null;
      upload: { onprogress: ((event: { lengthComputable: boolean; loaded: number; total: number }) => void) | null } = { onprogress: null };
      status = 201;
      responseText = JSON.stringify({ asset: { assetId: 'asset-1', mimeType: 'image/png', name: 'paste.png' } });
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      onabort: (() => void) | null = null;
      open() {}
      setRequestHeader() {}
      send() { PendingUpload.current = this; }
      abort() { this.onabort?.(); }
    }
    vi.stubGlobal('XMLHttpRequest', PendingUpload);

    const view = render(<TranscriptPane />);
    const image = new File(['pixels'], 'paste.png', { type: 'image/png' });
    fireEvent.paste(view.getByPlaceholderText(/Prompt Mobile test/), { clipboardData: { files: [image] } });
    expect(view.getByText(/Uploading/)).toBeTruthy();

    act(() => useStore.getState().focus('session-2'));
    expect(view.queryByAltText('')).toBeNull();
    act(() => useStore.getState().focus('session-1'));
    expect(view.getByAltText('').getAttribute('src')).toBe('blob:pasted-image');
    expect(view.getByText(/Uploading/)).toBeTruthy();

    act(() => PendingUpload.current?.onload?.());
    await waitFor(() => expect(view.getByText('Ready')).toBeTruthy());
    expect(useStore.getState().draftAttachments['session-1']?.[0]?.asset?.assetId).toBe('asset-1');
  });
});

describe('TranscriptPane agent messages', () => {
  const envelope = (overrides: Partial<AgentEnvelope> = {}): AgentEnvelope => ({
    id: 'msg_1', threadId: 'thr_1', kind: 'ask', requestId: 'req_1',
    from: { host: 'node-b', agent: 'sess-b', name: 'api-worker' },
    to: { host: 'node-a', agent: 'session-1', name: 'Mobile test' },
    body: 'Which **port** does the API use?', hop: 0, sentAt: '2026-01-01T00:00:00Z', ...overrides,
  });

  it('renders an inbound message as a card, not a user prompt', () => {
    const view = agent();
    const attachments = [{ name: 'shot.jpg', mimeType: 'image/jpeg', size: 3, assetId: 'a1' }, { name: 'notes.pdf', size: 4 }];
    view.events = [{ seq: 1, event: { kind: 'agent_message', direction: 'in', envelope: envelope({ attachments }), status: 'steered' } }];
    useStore.setState({
      ...initialState,
      hosts: [{ id: 'local', local: true, status: 'connected', nodeId: 'node-a' }, { id: 'b', name: 'Builder', status: 'connected', nodeId: 'node-b' }],
      sessions: { 'session-1': view }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const { container } = render(<TranscriptPane />);
    const card = container.querySelector('[data-envelope-id="msg_1"]') as HTMLElement;
    expect(card.textContent).toContain('✉ from');
    expect(card.textContent).toContain('@session:Builder/api-worker');
    expect(card.textContent).toContain('ask');
    expect(card.textContent).toContain('steered');
    expect(card.querySelector('strong')?.textContent).toBe('port');
    expect(card.textContent).toContain('Loading shot.jpg');
    expect(card.textContent).toContain('notes.pdf');
    expect(container.querySelector('.ev.user')).toBeNull();
  });

  it('renders an outbound message and patches its status by envelope id', () => {
    const view = agent();
    view.events = [
      { seq: 1, event: { kind: 'agent_message', direction: 'out', envelope: envelope({ kind: 'send', from: { host: 'node-a', agent: 'session-1' }, to: { host: 'node-b', agent: 'sess-b', name: 'api-worker' } }), status: 'pending' } },
    ];
    useStore.setState({ ...initialState, sessions: { 'session-1': view }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] } }, true);

    const { container } = render(<TranscriptPane />);
    const card = () => container.querySelector('[data-envelope-id="msg_1"]') as HTMLElement;
    expect(card().textContent).toContain('→');
    expect(card().querySelector('.agent-msg-status')?.textContent).toBe('pending');

    const patched = { ...view, events: [...view.events, { seq: 2, event: { kind: 'agent_message_status', id: 'msg_1', status: 'rejected', error: 'no_link' } as const }] };
    act(() => useStore.setState({ sessions: { 'session-1': patched } }));
    expect(container.querySelectorAll('[data-envelope-id]').length).toBe(1);
    expect(card().querySelector('.agent-msg-status')?.textContent).toBe('rejected · no_link');
  });

  it('shows the system event and opens the peer agent when its name is clicked', () => {
    const view = agent();
    view.events = [{ seq: 1, event: { kind: 'agent_message', direction: 'in', envelope: envelope({ kind: 'system', system: { event: 'timeout' }, body: '' }), status: 'started' } }];
    const peer = { ...agent(), id: 'fed~b~sess-b', name: 'api-worker', hostId: 'b' };
    const focus = vi.fn();
    useStore.setState({
      ...initialState,
      hosts: [{ id: 'local', local: true, status: 'connected', nodeId: 'node-a' }, { id: 'b', name: 'Builder', status: 'connected', nodeId: 'node-b' }],
      sessions: { 'session-1': view, [peer.id]: peer }, order: ['session-1', peer.id], focusedId: 'session-1', annotations: { 'session-1': [] },
      focus,
    }, true);

    const { container, getByText } = render(<TranscriptPane />);
    expect(container.querySelector('.agent-msg-kind')?.textContent).toBe('system · timeout');
    fireEvent.click(getByText('@session:Builder/api-worker'));
    expect(focus).toHaveBeenCalledWith('fed~b~sess-b');
  });
});

describe('TranscriptPane agent message navigation', () => {
  const paddlerCard = (direction: 'in' | 'out', found: { sessionId?: string; error?: string }, open = true) => {
    const me = { host: 'node-a', agent: 'session-1' };
    const janus = { host: 'node-b', agent: 'paddler:janus', name: 'Janus' };
    const view = { ...agent(), events: [{ seq: 1, event: { kind: 'agent_message', direction, status: 'started', envelope: {
      id: 'msg_7', threadId: 'thr_7', kind: 'send', from: direction === 'in' ? janus : me, to: direction === 'in' ? me : janus, body: 'hi', hop: 0, sentAt: '2026-01-01T00:00:00Z',
    } } as const }] };
    const peer = { ...agent(), id: 'fed~b~janus-7', name: 'janus-7', hostId: 'b' };
    const mocks = { findMessageSession: vi.fn().mockResolvedValue(found), focus: vi.fn(), openResume: vi.fn(), showToast: vi.fn() };
    useStore.setState({
      ...initialState,
      hosts: [{ id: 'local', local: true, status: 'connected', nodeId: 'node-a' }, { id: 'b', name: 'Builder', status: 'connected', nodeId: 'node-b' }],
      sessions: { 'session-1': view, ...(open ? { [peer.id]: peer } : {}) }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      ...mocks,
    }, true);
    fireEvent.click(render(<TranscriptPane />).getByText('@session:Builder/Janus'));
    return mocks;
  };

  it.each([['in', 'out'], ['out', 'in']] as const)('opens the paddler session on the other side of an %s message', async (direction, side) => {
    const mocks = paddlerCard(direction, { sessionId: 'fed~b~janus-7' });
    await waitFor(() => expect(mocks.focus).toHaveBeenCalledWith('fed~b~janus-7'));
    expect(mocks.findMessageSession).toHaveBeenCalledWith('b', 'msg_7', side);
  });

  it('offers to resume a paddler session that was closed', async () => {
    const mocks = paddlerCard('in', { sessionId: 'fed~b~janus-7' }, false);
    await waitFor(() => expect(mocks.openResume).toHaveBeenCalledWith('janus-7'));
    expect(mocks.focus).not.toHaveBeenCalled();
  });

  it('says why a paddler session could not be found', async () => {
    const mocks = paddlerCard('in', { error: 'not here' });
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalledWith(expect.stringContaining('not here')));
    expect(mocks.focus).not.toHaveBeenCalled();
  });

  it('scrolls the peer transcript to the card with the same envelope id', () => {
    const scrollTo = vi.fn();
    Element.prototype.scrollTo = scrollTo;
    const sent = { ...agent(), events: [{ seq: 1, event: { kind: 'agent_message', direction: 'out', status: 'started', envelope: {
      id: 'msg_9', threadId: 'thr_9', kind: 'send', from: { host: 'local', agent: 'session-1' }, to: { host: 'b', agent: 'sess-b', name: 'api-worker' }, body: 'hi', hop: 0, sentAt: '2026-01-01T00:00:00Z',
    } } as const }] };
    const received = { ...agent(), id: 'fed~b~sess-b', name: 'api-worker', hostId: 'b', events: [{ seq: 1, event: { kind: 'agent_message', direction: 'in', status: 'started', envelope: {
      id: 'msg_9', threadId: 'thr_9', kind: 'send', from: { host: 'local', agent: 'session-1' }, to: { host: 'b', agent: 'sess-b' }, body: 'hi', hop: 0, sentAt: '2026-01-01T00:00:00Z',
    } } as const }] };
    useStore.setState({
      ...initialState,
      hosts: [{ id: 'local', local: true, status: 'connected' }, { id: 'b', name: 'Builder', status: 'connected' }],
      sessions: { 'session-1': sent, [received.id]: received }, order: ['session-1', received.id], focusedId: 'session-1',
      annotations: { 'session-1': [], [received.id]: [] },
    }, true);

    const { container, getByText } = render(<TranscriptPane />);
    fireEvent.click(getByText('@session:Builder/api-worker'));
    expect(useStore.getState().focusedId).toBe('fed~b~sess-b');
    // The jump scrolls only the transcript, never the document around it.
    expect(scrollTo.mock.contexts).toEqual([container.querySelector('.transcript')]);
    expect(container.querySelector('[data-envelope-id="msg_9"]')?.classList.contains('annotation-flash')).toBe(true);
    expect(container.querySelector('.agent-msg.in')).toBeTruthy();
    delete (Element.prototype as unknown as Record<string, unknown>).scrollTo;
  });
});

describe('TranscriptPane subagent session links', () => {
  function tree(parentEvents: SessionView['events'], childEvents: SessionView['events'] = []) {
    const parent = { ...agent(), events: parentEvents };
    const child: SessionView = {
      ...agent(), id: 'session-1-a4f2c9e1', name: 'session-1-a4f2c9e1', parentId: 'session-1', events: childEvents,
      subagent: { externalId: 'a4f2c9e1', title: 'Find the flaky test', description: 'Explore', state: 'running', canPrompt: false },
    };
    useStore.setState({
      ...initialState,
      sessions: { [parent.id]: parent, [child.id]: child }, order: [parent.id], focusedId: parent.id,
      annotations: { [parent.id]: [], [child.id]: [] },
    }, true);
  }

  it("opens a Claude subagent from its delegation and reply, and its parent from the child's report", () => {
    tree([
      { seq: 1, event: { kind: 'session_message', direction: 'out', peer: 'a4f2c9e1', text: 'Find it.', messageId: 'toolu_1' } },
      { seq: 2, event: { kind: 'session_message', direction: 'in', peer: 'a4f2c9e1', text: 'It was the clock.', messageId: 'toolu_1:reply' } },
    ], [
      { seq: 1, event: { kind: 'user_message', text: 'Find it.' } },
      { seq: 2, event: { kind: 'session_message', direction: 'out', peer: 'root-acp-id', text: 'Report.', messageId: 'toolu_h' } },
    ]);
    const { container, getAllByTitle, getByTitle } = render(<TranscriptPane />);
    expect(container.querySelectorAll('.session-msg')).toHaveLength(2);
    expect(container.textContent).toContain('It was the clock.');
    fireEvent.click(getAllByTitle('Open Find the flaky test')[1]);
    expect(useStore.getState().focusedId).toBe('session-1-a4f2c9e1');
    fireEvent.click(getByTitle('Open Mobile test'));
    expect(useStore.getState().focusedId).toBe('session-1');
  });

  it("heads a subagent's transcript with its latest spawn context, collapsed", () => {
    tree([], [
      { seq: 1, event: { kind: 'user_message', text: 'Find it.' } },
      { seq: 2, event: { kind: 'spawn_prompt', text: '# Goal\nOld context' } },
      { seq: 3, event: { kind: 'spawn_prompt', text: '# Goal\nShared context' } },
    ]);
    useStore.setState({ focusedId: 'session-1-a4f2c9e1' });
    const { container, getByText } = render(<TranscriptPane />);
    const cards = container.querySelectorAll<HTMLDetailsElement>('details.spawn-prompt');
    expect(cards).toHaveLength(1);
    expect(cards[0].open).toBe(false);
    expect(cards[0].textContent).toContain('Shared context');
    expect(cards[0].textContent).not.toContain('Old context');
    expect(cards[0].compareDocumentPosition(getByText('Find it.')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('links a tool call to the subagent sessions it launched without toggling the card', () => {
    tree([
      { seq: 1, event: { kind: 'tool_call', id: 'task-1', title: 'task', status: 'running', subagents: ['a4f2c9e1'] } },
      { seq: 2, event: { kind: 'tool_call_update', id: 'task-1', status: 'done', subagents: ['a4f2c9e1', 'gone'] } },
    ]);
    const { container, getAllByRole } = render(<TranscriptPane />);
    const links = getAllByRole('button', { name: /^Open Find the flaky test/ });
    expect(links).toHaveLength(1);
    fireEvent.click(links[0]);
    expect(useStore.getState().focusedId).toBe('session-1-a4f2c9e1');
    expect(container.querySelector('.card-head.open')).toBeNull();
  });
});

describe('TranscriptPane voice rendering', () => {
  it('shows daemon-reported clip duration before playback', async () => {
    const ready = agent();
    ready.audioReadySeqs = [1];
    ready.audioDurations = { 1: 65_000 };
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 })));
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:ready-voice');
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': ready }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);

    await waitFor(() => expect(view.getByText('-1:05')).toBeTruthy());
  });

  it('shows a failed image in a user prompt without corrupting React text nodes', async () => {
    const withImage = agent();
    withImage.events = [{
      seq: 1,
      event: { kind: 'user_message', blocks: [{ type: 'text', text: 'look' }, { type: 'image', assetId: 'missing', mimeType: 'image/png', name: 'shot.png' }] },
    }];
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 404 })));
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withImage }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);

    await waitFor(() => expect(view.getByText('Image unavailable: shot.png')).toBeTruthy());
  });

  it('patches one compaction card in place and shows its retained summary', () => {
    const withCompaction = agent();
    withCompaction.events = [
      { seq: 1, event: { kind: 'compaction', id: 'c1', status: 'running' } },
      { seq: 2, event: { kind: 'compaction_summary_chunk', id: 'c1', text: 'Partial' } },
      { seq: 3, event: { kind: 'compaction', id: 'c1', status: 'done', summary: 'Fixed the **share** menu.', trigger: 'manual', preTokens: 180000, postTokens: 12000 } },
    ];
    withCompaction.lastSeq = 3;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCompaction }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelectorAll('.compaction-card')).toHaveLength(1);
    expect(view.container.querySelector('.compaction-card .title')?.textContent).toBe('Compacted conversation · 180k → 12k tokens');
    fireEvent.click(view.container.querySelector('.compaction-card .card-head')!);
    expect(view.getByText('Retained summary')).toBeTruthy();
    expect(view.container.querySelector('.compaction-card strong')?.textContent).toBe('share');
    expect(view.queryByText(/Partial/)).toBeNull();
  });

  it('shows complete command and output when an execute tool call is expanded', () => {
    const withTool = agent();
    const command = 'cd /a/very/long/path && npm run a-command-with-a-long-name -- --verbose';
    const output = 'first output line\nsecond output line\nthird output line';
    withTool.events = [{
      seq: 1,
      event: { kind: 'tool_call', id: 'bash-1', title: 'Bash', status: 'done', toolKind: 'execute', rawInput: { command }, content: output },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.container.querySelector('.card-head')!);

    expect(view.getByText('Command')).toBeTruthy();
    expect(view.container.querySelector('.tool-terminal-command')?.textContent).toBe(command);
    expect(view.getByText('Output')).toBeTruthy();
    expect(view.container.querySelector('.tool-terminal-output')?.textContent).toBe(output);
  });

  it('shows a pending execute description in the header instead of as output', () => {
    const withTool = agent();
    const description = 'Update dnsmasq records';
    withTool.events = [{
      seq: 1,
      event: { kind: 'tool_call', id: 'bash-1', title: 'ls', status: 'pending', toolKind: 'execute', rawInput: { command: 'ls', description }, content: [{ type: 'content', content: { type: 'text', text: description } }] },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.card-head .tool-cmd-desc')?.textContent).toBe(description);
    fireEvent.click(view.container.querySelector('.card-head')!);

    expect(view.container.querySelector('.tool-terminal-output')).toBeNull();
    expect(view.getByText('(no output)')).toBeTruthy();
  });

  it('shows a tool call intent as the description, unless it repeats the title', () => {
    const withTool = agent();
    withTool.events = [
      { seq: 1, event: { kind: 'tool_call', id: 'bash-1', title: '$ ls -la', status: 'done', toolKind: 'execute', rawInput: { command: 'ls -la' }, intent: 'Listing files' } },
      { seq: 2, event: { kind: 'tool_call', id: 'read-1', title: 'Reading config', status: 'done', toolKind: 'read', rawInput: { path: 'a.yml' }, intent: 'Reading config' } },
      { seq: 3, event: { kind: 'tool_call', id: 'grep-1', title: 'grep TODO', status: 'pending', toolKind: 'search', rawInput: { pattern: 'TODO' } } },
      { seq: 4, event: { kind: 'tool_call_update', id: 'grep-1', status: 'done', intent: 'Finding TODOs' } },
    ];
    withTool.lastSeq = 4;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const heads = [...view.container.querySelectorAll('.card-head')];
    expect(heads.map((head) => head.querySelector('.tool-cmd-desc')?.textContent ?? null)).toEqual(['Listing files', null, 'Finding TODOs']);
    expect(heads[0].querySelector('.tool-cmd-line')?.textContent).toBe('$ ls -la');
    expect(heads[1].querySelector('.title')?.textContent).toBe('Reading config');
    expect(heads[2].querySelector('.tool-cmd-line')?.textContent).toBe('grep TODO');
  });

  it('shows arguments for an execute tool whose input is not a command string', () => {
    const withTool = agent();
    const code = 'import bpy\nbpy.ops.mesh.primitive_cube_add()';
    withTool.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'mcp-1', title: 'mcp.blender.blender_execute_script', status: 'done',
        toolKind: 'execute', rawInput: { server: 'blender', arguments: { code } },
      },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.container.querySelector('.card-head')!);

    expect(view.getByText('Arguments')).toBeTruthy();
    expect(view.container.querySelector('.tool-args pre')?.textContent).toContain('primitive_cube_add');
  });

  it('prefers an MCP-nested command string over the tool title', () => {
    const withTool = agent();
    withTool.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'mcp-2', title: 'mcp.shell.run', status: 'done',
        toolKind: 'execute', rawInput: { server: 'shell', arguments: { command: 'ls -la' } },
      },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.container.querySelector('.card-head')!);

    expect(view.container.querySelector('.tool-terminal-command')?.textContent).toBe('ls -la');
    expect(view.queryByText('Arguments')).toBeNull();
  });

  it('removes an outer Markdown code fence from execute output', () => {
    const withTool = agent();
    withTool.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'bash-1', title: 'Bash', status: 'done', toolKind: 'execute',
        rawInput: { command: 'git status' }, content: '```console\nOn branch main\n```',
      },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.container.querySelector('.card-head')!);

    expect(view.container.querySelector('.tool-terminal-output')?.textContent).toBe('On branch main');
  });

  it('folds early terminal output into its tool card when a progress update links it', async () => {
    const withTool = agent();
    withTool.events = [
      {
        seq: 1,
        event: {
          kind: 'tool_call', id: 'bash-1', title: 'Bash', status: 'pending', toolKind: 'execute',
          rawInput: { command: 'git branch --show-current' },
        },
      },
      { seq: 2, event: { kind: 'terminal_output', termId: 'terminal-1', chunk: 'first output line\n', truncated: false } },
      { seq: 3, event: { kind: 'tool_call_update', id: 'bash-1', status: 'running', terminalId: 'terminal-1' } },
      { seq: 4, event: { kind: 'terminal_output', termId: 'terminal-1', chunk: 'second output line\n', truncated: false } },
      { seq: 5, event: { kind: 'tool_call_update', id: 'bash-1', status: 'done', content: 'first output line\nsecond output line\n' } },
    ];
    withTool.lastSeq = 5;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.tool-terminal-output')).toBeNull();
    fireEvent.click(view.container.querySelector('.card-head')!);
    await waitFor(() => expect(view.container.querySelector('.tool-terminal-output')?.textContent).toBe('first output line\nsecond output line\n'));
    expect(view.container.querySelector('.mini-term')).toBeNull();
  });

  it('shows tool arguments before output when a tool call is expanded', () => {
    const withTool = agent();
    withTool.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'search-1', title: 'ToolSearch', status: 'done',
        rawInput: { query: 'Microsoft 365', max_results: 15 }, content: 'Tool: ListMcpResourcesTool',
      },
    }];
    withTool.lastSeq = 1;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withTool }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.container.querySelector('.card-head')!);

    const body = view.container.querySelector('.card-body')!;
    const argumentsLabel = Array.from(body.querySelectorAll('.tool-args-label')).find((label) => label.textContent === 'Arguments')!;
    const outputLabel = Array.from(body.querySelectorAll('.tool-args-label')).find((label) => label.textContent === 'Output')!;
    expect(argumentsLabel.compareDocumentPosition(outputLabel) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('requests and exposes audio controls for a completed agent message', async () => {
    localStorage.setItem('tandem.token', 'test-token');
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:voice');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();
    const fetchMock = vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);
    expect(view.getByRole('button', { name: 'Listen' }).closest('.message-audio')?.classList.contains('message-listen')).toBe(true);
    fireEvent.click(view.getByRole('button', { name: 'Listen' }));
    // Rows no longer own a media element (playback is centralized in the
    // engine, see ui/src/audio/engine.ts) -- readiness now shows up as the
    // row's InlineAudioBar play control.
    await waitFor(() => expect(view.getByRole('button', { name: 'Play response audio' })).toBeTruthy());
    expect(fetchMock).toHaveBeenCalledWith('/api/agents/session-1/messages/1/audio', {
      method: 'POST', headers: { Authorization: 'Bearer test-token' },
    });
  });

  it('loads a daemon-cached clip when the chat is opened', async () => {
    const ready = agent();
    ready.audioState = 'ready';
    ready.audioSeq = 1;
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:ready-voice');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();
    const fetchMock = vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 }));
    vi.stubGlobal('fetch', fetchMock);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': ready }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);

    expect(view.getByRole('status').textContent).toBe('Loading speech…');
    expect(view.container.querySelector('.message-audio')?.classList.contains('message-listen')).toBe(false);

    await waitFor(() => expect(view.getByRole('button', { name: 'Play response audio' })).toBeTruthy());
    expect(fetchMock).toHaveBeenCalledOnce();
  });

  it('autoplays through the shared element and ignores duplicate ready events', async () => {
    const ready = agent();
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:auto-voice');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 })));
    const playSpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': ready }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);
    act(() => {
      useStore.setState((state) => ({
        sessions: {
          ...state.sessions,
          'session-1': {
            ...state.sessions['session-1'],
            audioState: 'ready', audioSeq: 1, audioReadySeqs: [1], audioReadyRevision: 1,
          },
        },
      }));
    });

    await waitFor(() => expect(playSpy).toHaveBeenCalledOnce());
    // There is exactly one <audio> element for the whole app -- confirm it's
    // the one that was played, not some per-row element.
    expect(playSpy.mock.instances[0]).toBe(view.getByTestId('audio-engine-element'));

    act(() => {
      useStore.setState((state) => ({
        sessions: {
          ...state.sessions,
          'session-1': { ...state.sessions['session-1'], audioReadyRevision: 2 },
        },
      }));
    });
    await act(async () => { await Promise.resolve(); });
    expect(playSpy).toHaveBeenCalledOnce();
  });

  it('routes earbud seek and track commands to the active audio snippet', async () => {
    const handlers = new Map<string, ((details: { seekOffset?: number; seekTime?: number }) => void) | null>();
    const setPositionState = vi.fn();
    Object.defineProperty(navigator, 'mediaSession', {
      configurable: true,
      value: {
        playbackState: 'none',
        setActionHandler: vi.fn((action: string, handler: ((details: { seekOffset?: number; seekTime?: number }) => void) | null) => handlers.set(action, handler)),
        setPositionState,
      },
    });
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:earbud-voice');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 })));
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);
    fireEvent.click(view.getByRole('button', { name: 'Listen' }));
    await waitFor(() => view.getByRole('button', { name: 'Play response audio' }));
    fireEvent.click(view.getByRole('button', { name: 'Play response audio' }));
    const player = await waitFor(() => view.getByTestId('audio-engine-element')) as HTMLAudioElement;
    await waitFor(() => expect(player.src).toContain('blob:earbud-voice'));

    Object.defineProperty(player, 'duration', { configurable: true, value: 30 });
    player.currentTime = 12;

    handlers.get('seekforward')?.({ seekOffset: 5 });
    expect(player.currentTime).toBe(17);
    handlers.get('seekbackward')?.({ seekOffset: 20 });
    expect(player.currentTime).toBe(0);
    handlers.get('nexttrack')?.({});
    expect(player.currentTime).toBe(10);
    player.currentTime = 28;
    handlers.get('nexttrack')?.({});
    expect(player.currentTime).toBe(30);
    handlers.get('previoustrack')?.({});
    expect(player.currentTime).toBe(20);
    await waitFor(() => expect(setPositionState).toHaveBeenCalled());
  });

  it('keeps earbud play/pause working after a snippet finishes', async () => {
    const handlers = new Map<string, ((details: { seekOffset?: number }) => void) | null>();
    const session = {
      playbackState: 'none',
      setActionHandler: vi.fn((action: string, handler: ((details: { seekOffset?: number }) => void) | null) => handlers.set(action, handler)),
      setPositionState: vi.fn(),
    };
    Object.defineProperty(navigator, 'mediaSession', { configurable: true, value: session });
    (URL as typeof URL & { createObjectURL: (blob: Blob) => string }).createObjectURL = vi.fn().mockReturnValue('blob:earbud-voice');
    (URL as typeof URL & { revokeObjectURL: (url: string) => void }).revokeObjectURL = vi.fn();
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 })));
    const playSpy = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<><AudioEngineRoot /><TranscriptPane /></>);
    fireEvent.click(view.getByRole('button', { name: 'Listen' }));
    await waitFor(() => view.getByRole('button', { name: 'Play response audio' }));
    fireEvent.click(view.getByRole('button', { name: 'Play response audio' }));
    await waitFor(() => expect(playSpy).toHaveBeenCalled());
    expect(handlers.get('play')).toBeTruthy();

    const player = view.getByTestId('audio-engine-element') as HTMLAudioElement;
    Object.defineProperty(player, 'duration', { configurable: true, value: 30 });
    fireEvent.ended(player);

    // The finished clip keeps the OS controls instead of handing them back.
    await waitFor(() => expect(session.playbackState).toBe('paused'));
    expect(session.setActionHandler).not.toHaveBeenCalledWith('play', null);
    expect(session.setActionHandler).not.toHaveBeenCalledWith('pause', null);

    playSpy.mockClear();
    handlers.get('play')?.({});
    expect(playSpy).toHaveBeenCalledOnce();
    expect(handlers.get('pause')).toBeTruthy();
  });
});

describe('TranscriptPane tool diffs', () => {
  it('renders ACP edit content with the shared colored unified diff', () => {
    const edited = agent();
    edited.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'edit-1', title: 'Edit README.md', status: 'done',
        content: [{ type: 'diff', path: 'README.md', oldText: 'before\n', newText: 'after\n' }],
      },
    }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': edited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.getByText('Edit README.md'));

    expect(view.container.querySelector('.diff-file')).not.toBeNull();
    expect(view.container.querySelector('.diff-line.remove .diff-text')?.textContent).toBe('-before');
    expect(view.container.querySelector('.diff-line.add .diff-text')?.textContent).toBe('+after');
  });

  it('shows unchanged ACP snapshot lines as context instead of replacing the entire file', () => {
    const edited = agent();
    edited.events = [{
      seq: 1,
      event: {
        kind: 'tool_call', id: 'edit-1', title: 'Edit README.md', status: 'done',
        content: [{ type: 'diff', path: 'README.md', oldText: 'one\ntwo\nthree\nfour\n', newText: 'one\ntwo changed\nthree\nfour\n' }],
      },
    }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': edited }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    fireEvent.click(view.getByText('Edit README.md'));

    expect([...view.container.querySelectorAll('.diff-line.remove .diff-text')].map((node) => node.textContent)).toEqual(['-two']);
    expect([...view.container.querySelectorAll('.diff-line.add .diff-text')].map((node) => node.textContent)).toEqual(['+two changed']);
    expect([...view.container.querySelectorAll('.diff-line.context .diff-text')].map((node) => node.textContent)).toEqual([' one', ' three', ' four']);
  });
});

describe('TranscriptPane composer completions', () => {
  it('sends /btw through the aside path and renders its durable answer card', async () => {
    const withAside = agent();
    withAside.asideSupport = true;
    withAside.events = [
      { seq: 1, event: { kind: 'aside_started', asideId: 'aside-1', question: 'Why SQLite?' } },
      { seq: 2, event: { kind: 'aside_event', asideId: 'aside-1', event: { kind: 'message_chunk', text: 'It keeps deployment self-contained.' } } },
      { seq: 3, event: { kind: 'aside_completed', asideId: 'aside-1', stopReason: 'end_turn' } },
    ];
    const sendAside = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withAside }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': '/btw Why SQLite?' }, aside: sendAside,
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.getByText('Aside · excluded from future turns')).toBeTruthy();
    expect(view.getByText('It keeps deployment self-contained.')).toBeTruthy();
    fireEvent.keyDown(view.getByRole('textbox'), { key: 'Enter' });
    await waitFor(() => expect(sendAside).toHaveBeenCalledWith('session-1', 'Why SQLite?'));
  });

  it('only recognizes slash commands at a message or whitespace boundary', () => {
    expect(findSlashToken('/help', 5)).toMatchObject({ start: 0, query: 'help' });
    expect(findSlashToken('ask /help', 9)).toMatchObject({ start: 4, query: 'help' });
    expect(findSlashToken('src/help', 8)).toBeNull();
    expect(findSlashToken('email/help', 10)).toBeNull();
    expect(findSlashToken('run /skill:nac-v8', 17)).toMatchObject({ start: 4, query: 'skill:nac-v8' });
    expect(findSlashToken('/skill:', 7)).toMatchObject({ start: 0, query: 'skill:' });
  });

  it('recognizes workspace-relative @ file mentions', () => {
    expect(findFileToken('@src/index', 10)).toMatchObject({ start: 0, query: 'src/index' });
    expect(findFileToken('check @src/', 11)).toMatchObject({ start: 6, query: 'src/' });
	    expect(findFileToken('@~/Projects', 11)).toMatchObject({ start: 0, query: '~/Projects' });
    expect(findFileToken('@~/Downloads/State of Israel', 28)).toMatchObject({ start: 0, query: '~/Downloads/State of Israel' });
    expect(findFileToken('@"~/Downloads/State of Israel"', 30)).toMatchObject({ start: 0, query: '~/Downloads/State of Israel' });
    expect(findFileToken('person@example', 14)).toBeNull();
  });

  it('renders matching slash commands in the picker color after sending', () => {
    const withCommand = agent();
    withCommand.commands = [{ name: 'help', description: 'Show help' }];
    withCommand.events = [{ seq: 1, event: { kind: 'user_message', text: 'Run /help then src/help.' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCommand }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.skill-mention')?.textContent).toBe('/help');
    expect(view.container.querySelectorAll('.skill-mention')).toHaveLength(1);
  });

  it('renders sent user messages as markdown without highlighting mentions in code', () => {
    const withCommand = agent();
    withCommand.commands = [{ name: 'help', description: 'Show help' }];
    withCommand.events = [{ seq: 1, event: { kind: 'user_message', text: 'Use the **agent** user, then /help.\n```\ncurl /help\n```' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCommand }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const user = view.container.querySelector('.ev.user');
    expect(user?.querySelector('strong')?.textContent).toBe('agent');
    expect(user?.querySelector('pre code')?.textContent).toBe('curl /help\n');
    expect(user?.querySelectorAll('.skill-mention')).toHaveLength(1);
  });

  it('renders matching slash commands in the composer highlight layer', () => {
    const withCommand = agent();
    withCommand.commands = [{ name: 'help', description: 'Show help' }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCommand }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Run /help then src/help.' },
    }, true);

    const view = render(<TranscriptPane />);
    const highlight = view.container.querySelector('.prompt-text-highlight');
    expect(highlight?.querySelector('.skill-mention')?.textContent).toBe('/help');
    expect(highlight?.querySelectorAll('.skill-mention')).toHaveLength(1);
  });

  it('highlights namespaced slash commands such as omp skills', () => {
    const withCommand = agent();
    withCommand.commands = [{ name: 'skill:nac-v8-migration', description: 'Migrate' }, { name: 'help', description: 'Show help' }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCommand }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Execute /skill:nac-v8-migration on another host, then /help: done' },
    }, true);

    const view = render(<TranscriptPane />);
    const mentions = Array.from(view.container.querySelectorAll('.prompt-text-highlight .skill-mention')).map((n) => n.textContent);
    expect(mentions).toEqual(['/skill:nac-v8-migration', '/help']);
  });

  it('keeps a trailing newline line box in the composer highlight layer', () => {
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'first line\n' },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.prompt-text-highlight')?.textContent).toBe('first line\n\u200b');
  });

  it('highlights a leading /btw when asides are supported', () => {
    const withAside = agent();
    withAside.asideSupport = true;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withAside }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': '/btw Is this isolated?' },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.aside-mention')?.textContent).toBe('/btw');
  });

  it('does not highlight /btw away from the start of a prompt', () => {
    const withAside = agent();
    withAside.asideSupport = true;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withAside }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Ask first, then /btw this.' },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelector('.aside-mention')).toBeNull();
  });

  it('renders workspace file mentions like slash commands', () => {
    const withCommand = agent();
    withCommand.commands = [{ name: 'help', description: 'Show help' }];
    withCommand.events = [{ seq: 1, event: { kind: 'user_message', text: 'Read @"docs/State of Israel.md" then /help.' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withCommand }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Read @"docs/State of Israel.md" then /help.' },
    }, true);

    const view = render(<TranscriptPane />);
    expect(view.container.querySelectorAll('.skill-mention')).toHaveLength(4);
    expect(Array.from(view.container.querySelectorAll('.skill-mention')).map((node) => node.textContent))
      .toEqual(['@"docs/State of Israel.md"', '/help', '@"docs/State of Israel.md"', '/help']);
  });

  it('highlights a whole @session: reference as one mention', () => {
    const withMention = agent();
    withMention.events = [{ seq: 1, event: { kind: 'user_message', text: 'Ask @session:bifrost/slow-drag. Thanks' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withMention }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      drafts: { 'session-1': 'Ask @session:bifrost/slow-drag. Read @src/a.ts' },
    }, true);

    const view = render(<TranscriptPane />);
    const highlight = view.container.querySelector('.prompt-text-highlight');
    expect(Array.from(highlight?.querySelectorAll('.mention-agent') ?? []).map((n) => n.textContent)).toEqual(['@session:bifrost/slow-drag']);
    expect(Array.from(highlight?.querySelectorAll('.skill-mention') ?? []).map((n) => n.textContent)).toEqual(['@src/a.ts']);
    expect(Array.from(view.container.querySelectorAll('.ev.user .mention-agent')).map((n) => n.textContent)).toEqual(['@session:bifrost/slow-drag']);
  });

  it('clears the profile loading indicator if the target lookup fails', async () => {
    agentComposerState('');
    let rejectTargets!: (error: Error) => void;
    const targets = new Promise<NewRepoSessionTargets>((_, reject) => { rejectTargets = reject; });
    useStore.setState({ listNewRepoSessionTargets: () => targets });
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i);
    const value = '@new-repo-session:bifrost/tandem:';
    fireEvent.change(composer, { target: { value, selectionStart: value.length } });
    expect(view.getByText('Loading profiles from bifrost…')).toBeTruthy();
    await act(async () => rejectTargets(new Error('Remote host unavailable')));
    expect(view.queryByText('Loading profiles from bifrost…')).toBeNull();
  });

  it('recognizes @session: tokens at a mention boundary', () => {
    expect(findSessionToken('@session:', 9)).toMatchObject({ start: 0, end: 9, query: '' });
    expect(findSessionToken('ask @session:bif/sl', 19)).toMatchObject({ start: 4, query: 'bif/sl' });
    expect(findSessionToken('@session:bif/sl more', 15)).toMatchObject({ start: 0, query: 'bif/sl' });
    expect(findSessionToken('x@session:bif', 13)).toBeNull();
    expect(findSessionToken('@agent', 6)).toBeNull();
    expect(findSessionToken('@session:a b', 12)).toBeNull();
    // The file token never claims an agent token.
    expect(findFileToken('@session:sl', 11)).toBeNull();
  });

  const agentComposerState = (draft: string) => {
    const self = agent();
    const remote = { ...agent(), id: 'fed~b~sess-b', name: 'slow-drag', hostId: 'b', status: 'working' as const };
    const hidden = { ...agent(), id: 'fed~b~sess-c', name: 'slow-secret', hostId: 'b', unlisted: true };
    useStore.setState({
      ...initialState,
      hosts: [{ id: 'local', local: true, status: 'connected', nodeId: 'node-a' }, { id: 'b', name: 'bifrost', status: 'connected', nodeId: 'node-b' }],
      sessions: { 'session-1': self, [remote.id]: remote, [hidden.id]: hidden }, order: ['session-1', remote.id, hidden.id],
      focusedId: 'session-1', annotations: { 'session-1': [] }, drafts: { 'session-1': draft },
      listWorkspaceEntries: vi.fn().mockResolvedValue([]),
    }, true);
  };

  it('completes @session: mentions from listed agents on every host', () => {
    agentComposerState('');
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@session:sl', selectionStart: 11 } });

    expect(view.getByText('@slow-drag')).toBeTruthy();
    expect(view.queryByText('@slow-secret')).toBeNull();
    expect(view.queryByText('@Mobile test')).toBeNull();
    fireEvent.keyDown(composer, { key: 'Enter' });
    expect(composer.value).toBe('@session:bifrost/slow-drag ');
  });

  it('offers a session: hint row for @ that switches to session completion', () => {
    agentComposerState('');
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@s', selectionStart: 2 } });

    const hint = view.getByText('session:');
    expect(view.getByText('mention another agent')).toBeTruthy();
    fireEvent.mouseDown(hint);
    expect(composer.value).toBe('@session:');
    expect(view.getByText('@slow-drag')).toBeTruthy();
    expect(view.queryByText('session:')).toBeNull();

    fireEvent.change(composer, { target: { value: '@src', selectionStart: 4 } });
    expect(view.queryByText('session:')).toBeNull();
  });

  it('omits the session: hint when there are no other listed agents', () => {
    useStore.setState({
      ...initialState, sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1',
      annotations: { 'session-1': [] }, listWorkspaceEntries: vi.fn().mockResolvedValue([]),
    }, true);
    const view = render(<TranscriptPane />);
    fireEvent.change(view.getByPlaceholderText(/Prompt Mobile test/i), { target: { value: '@', selectionStart: 1 } });
    expect(view.queryByText('session:')).toBeNull();
  });

  it('recognizes @new-repo-session: tokens across their separators', () => {
    expect(findNewRepoSessionToken('@new-repo-session:', 18)).toMatchObject({ start: 0, end: 18, query: '' });
    expect(findNewRepoSessionToken('ask @new-repo-session:bif/tandem:pro/x', 38)).toMatchObject({ start: 4, query: 'bif/tandem:pro/x' });
    expect(findNewRepoSessionToken('x@new-repo-session:bif', 22)).toBeNull();
    expect(findNewRepoSessionToken('@session:bif', 12)).toBeNull();
    expect(findSessionToken('@new-repo-session:bif/r', 23)).toBeNull();
    expect(findFileToken('@new-repo-session:bif', 21)).toBeNull();
  });

  it('completes @new-repo-session: hosts, repos, then profiles with their settings', async () => {
    agentComposerState('');
    let resolveTargets!: (targets: NewRepoSessionTargets) => void;
    const targets = new Promise<NewRepoSessionTargets>((resolve) => { resolveTargets = resolve; });
    const listNewRepoSessionTargets = vi.fn(() => targets);
    useStore.setState({ listNewRepoSessionTargets });
    const catalog: NewRepoSessionTargets = {
      repos: [{ slug: 'tandem', path: '/p/tandem', name: 'tandem' }, { slug: 'other', path: '/p/other', name: 'other' }],
      profiles: [
        { slug: 'fast', profile: { id: 'p1', name: 'fast', agent: 'codex', harness: '', model: 'gpt-5', effort: 'low', permission: 'auto', snapshotId: '', autoNamed: false, createdAt: 0, lastUsedAt: 0 } },
        { slug: 'opus', profile: { id: 'p2', name: 'opus', agent: 'claude', harness: '', model: 'opus', effort: 'high', permission: 'bypass', snapshotId: 's1', autoNamed: false, createdAt: 0, lastUsedAt: 0 } },
      ],
      recentByProject: { '/p/tandem': ['p2'] },
    };
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;

    fireEvent.change(composer, { target: { value: '@n', selectionStart: 2 } });
    fireEvent.mouseDown(view.getByText('new-repo-session:'));
    expect(composer.value).toBe('@new-repo-session:');
    fireEvent.mouseDown(view.getByText('bifrost'));
    expect(composer.value).toBe('@new-repo-session:bifrost/');
    expect(view.getByText('Loading repositories from bifrost…')).toBeTruthy();
    expect(fireEvent.keyDown(composer, { key: 'Tab' })).toBe(true);

    fireEvent.change(composer, { target: { value: 'ask @new-repo-session:bifrost/tan', selectionStart: 33 } });
    await act(async () => resolveTargets(catalog));
    expect(view.queryByText('Loading repositories from bifrost…')).toBeNull();
    fireEvent.mouseDown(view.getByText('tandem'));
    expect(composer.value).toBe('ask @new-repo-session:bifrost/tandem:');

    // The repo's recent profile comes first, with its full launch settings.
    const rows = Array.from(view.container.querySelectorAll('.slash-popup .slash-row .name')).map((n) => n.textContent);
    expect(rows).toEqual(['(no profile)', 'opus', 'fast']);
    expect(view.getByText('claude, opus, high effort, bypass, browser profile')).toBeTruthy();
    fireEvent.mouseDown(view.getByText('fast'));
    expect(composer.value).toBe('ask @new-repo-session:bifrost/tandem:fast ');
    const highlight = view.container.querySelector('.prompt-text-highlight');
    expect(Array.from(highlight?.querySelectorAll('.mention-new-repo-session') ?? []).map((n) => n.textContent)).toEqual(['@new-repo-session:bifrost/tandem:fast']);
  });

  it('recognizes @paddler: and @new-paddler-session: tokens at a mention boundary', () => {
    expect(findPaddlerToken('@paddler:', 9)).toMatchObject({ start: 0, end: 9, query: '' });
    expect(findPaddlerToken('ask @paddler:bif/rel', 20)).toMatchObject({ start: 4, query: 'bif/rel' });
    expect(findPaddlerToken('@paddler:bif/rel more', 16)).toMatchObject({ start: 0, query: 'bif/rel' });
    expect(findPaddlerToken('x@paddler:bif', 13)).toBeNull();
    expect(findPaddlerToken('@paddler:a b', 12)).toBeNull();
    expect(findPaddlerToken('@session:bif', 12)).toBeNull();
    expect(findSessionToken('@paddler:bif', 12)).toBeNull();
    expect(findFileToken('@paddler:bif', 12)).toBeNull();

    expect(findNewPaddlerSessionToken('@new-paddler-session:', 21)).toMatchObject({ start: 0, end: 21, query: '' });
    expect(findNewPaddlerSessionToken('ask @new-paddler-session:bif/rel/x', 34)).toMatchObject({ start: 4, query: 'bif/rel/x' });
    expect(findNewPaddlerSessionToken('x@new-paddler-session:bif', 25)).toBeNull();
    // Neither the shorter session prefixes nor the repo spawner claim it.
    expect(findSessionToken('@new-paddler-session:bif', 24)).toBeNull();
    expect(findPaddlerToken('@new-paddler-session:bif', 24)).toBeNull();
    expect(findNewRepoSessionToken('@new-paddler-session:bif', 24)).toBeNull();
    expect(findFileToken('@new-paddler-session:bif', 24)).toBeNull();
  });

  const paddler = (slug: string, extra: Partial<PaddlerView> = {}): PaddlerView => ({
    slug, name: slug, status: 'active', home: `/h/${slug}`, homeRepo: '/h', ref: `@paddler:bifrost/${slug}`, workspaces: [],
    sessionPolicy: 'per-thread', sessionIds: [], linkCount: 0, memoryBytes: 0, memoryLimit: 0, createdAt: '2026-01-01T00:00:00Z', ...extra,
  });

  const paddlerComposerState = () => {
    agentComposerState('');
    const refreshPaddlers = vi.fn();
    useStore.setState({
      refreshPaddlers,
      paddlersByHost: {
        local: { paddlers: [paddler('mine', { ref: '@paddler:node-a/mine', sessionIds: ['session-1'] })], available: [], proposals: [] },
        b: {
          paddlers: [
            paddler('release-manager', { name: 'Release manager', card: 'ships releases', status: 'paused' }),
            paddler('reviewer'),
            paddler('broken', { error: 'paddler.md: invalid' }),
            paddler('retired', { status: 'archived' }),
          ],
          available: [], proposals: [],
        },
      },
    });
    return refreshPaddlers;
  };

  it('completes @paddler: mentions from listed paddlers and inserts their ref', () => {
    const refreshPaddlers = paddlerComposerState();
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;

    fireEvent.change(composer, { target: { value: '@p', selectionStart: 2 } });
    expect(view.getByText('message a standing paddler')).toBeTruthy();
    fireEvent.mouseDown(view.getByText('paddler:'));
    expect(composer.value).toBe('@paddler:');
    // Remote hosts' lists are refreshed once; the local list arrives on connect.
    expect(refreshPaddlers).toHaveBeenCalledTimes(1);
    expect(refreshPaddlers).toHaveBeenCalledWith('b');

    // Errored, archived and this session's own paddler are left out.
    const rows = Array.from(view.container.querySelectorAll('.slash-popup .slash-row .name')).map((n) => n.textContent);
    expect(rows).toEqual(['@release-manager', '@reviewer']);
    expect(view.getByText('Release manager · ships releases · paused')).toBeTruthy();

    fireEvent.change(composer, { target: { value: 'ask @paddler:rel', selectionStart: 16 } });
    fireEvent.keyDown(composer, { key: 'Enter' });
    expect(composer.value).toBe('ask @paddler:bifrost/release-manager ');
    expect(refreshPaddlers).toHaveBeenCalledTimes(1);
    const highlight = view.container.querySelector('.prompt-text-highlight');
    expect(Array.from(highlight?.querySelectorAll('.mention-paddler') ?? []).map((n) => n.textContent)).toEqual(['@paddler:bifrost/release-manager']);
  });

  it('completes @new-paddler-session: hosts, then paddler slugs', () => {
    paddlerComposerState();
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;

    fireEvent.change(composer, { target: { value: '@new-p', selectionStart: 6 } });
    fireEvent.mouseDown(view.getByText('new-paddler-session:'));
    expect(composer.value).toBe('@new-paddler-session:');
    fireEvent.mouseDown(view.getByText('bifrost'));
    expect(composer.value).toBe('@new-paddler-session:bifrost/');

    const rows = Array.from(view.container.querySelectorAll('.slash-popup .slash-row .name')).map((n) => n.textContent);
    expect(rows).toEqual(['release-manager', 'reviewer']);
    fireEvent.change(composer, { target: { value: 'ask @new-paddler-session:bifrost/rev', selectionStart: 36 } });
    fireEvent.keyDown(composer, { key: 'Enter' });
    expect(composer.value).toBe('ask @new-paddler-session:bifrost/reviewer ');
    const highlight = view.container.querySelector('.prompt-text-highlight');
    expect(Array.from(highlight?.querySelectorAll('.mention-new-paddler-session') ?? []).map((n) => n.textContent)).toEqual(['@new-paddler-session:bifrost/reviewer']);
  });

  it('opens the paddler a sent @paddler: mention names', () => {
    paddlerComposerState();
    const openPaddlerModal = vi.fn();
    const self = { ...useStore.getState().sessions['session-1'] };
    self.events = [{ seq: 1, event: { kind: 'user_message', text: 'Ask @paddler:bifrost/reviewer about it' } }];
    useStore.setState({ openPaddlerModal, sessions: { ...useStore.getState().sessions, 'session-1': self } });
    const view = render(<TranscriptPane />);

    fireEvent.click(view.container.querySelector('.ev.user .mention-paddler') as HTMLElement);
    expect(openPaddlerModal).toHaveBeenCalledWith('paddler-files', { hostId: 'b', slug: 'reviewer' });
  });

  it('lists and inserts workspace file mentions', async () => {
    const listWorkspaceEntries = vi.fn().mockResolvedValue([{ path: 'src/index.ts', isDir: false }]);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, listWorkspaceEntries,
    }, true);
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@src/in', selectionStart: 7 } });

    const option = await waitFor(() => view.getByText('@src/index.ts'));
    expect(listWorkspaceEntries).toHaveBeenCalledWith('session-1', 'src');
    fireEvent.mouseDown(option);
    expect(composer.value).toBe('@src/index.ts ');
  });

  it('lists and inserts file mentions from the workspace parent', async () => {
    const listWorkspaceEntries = vi.fn().mockResolvedValue([{ path: '../sibling', isDir: true }]);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, listWorkspaceEntries,
    }, true);
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@../', selectionStart: 4 } });

    const option = await waitFor(() => view.getByText('@../sibling/'));
    expect(listWorkspaceEntries).toHaveBeenCalledWith('session-1', '..');
    fireEvent.mouseDown(option);
    expect(composer.value).toBe('@../sibling/');
  });

  it('lists and inserts file mentions from the home directory', async () => {
    const listWorkspaceEntries = vi.fn().mockResolvedValue([{ path: '~/Projects', isDir: true }]);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, listWorkspaceEntries,
    }, true);
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@~/Projects', selectionStart: 11 } });

    const option = await waitFor(() => view.getByText('@~/Projects/'));
    expect(listWorkspaceEntries).toHaveBeenCalledWith('session-1', '~');
    fireEvent.mouseDown(option);
    expect(composer.value).toBe('@~/Projects/');
  });

  it('quotes selected file mentions whose paths contain spaces', async () => {
    const listWorkspaceEntries = vi.fn().mockResolvedValue([{
      path: '~/Downloads/State of Israel - Ministry of Finance.odt', isDir: false,
    }]);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] }, listWorkspaceEntries,
    }, true);
    const view = render(<TranscriptPane />);
    const composer = view.getByPlaceholderText(/Prompt Mobile test/i) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: '@~/Downloads/State', selectionStart: 18 } });

    const option = await waitFor(() => view.getByText('@~/Downloads/State of Israel - Ministry of Finance.odt'));
    fireEvent.mouseDown(option);
    expect(composer.value).toBe('@"~/Downloads/State of Israel - Ministry of Finance.odt" ');
  });
});

describe('TranscriptPane task list', () => {
  it('keeps omp phase groups through a flat refresh, then clears or replaces the plan', () => {
    const session = agent();
    const entries = [
      { label: 'Find the checkout', status: 'done' },
      { label: 'Run tests', status: 'in_progress' },
      { label: 'Manual check', status: 'done' },
    ] as const;
    session.events = [
      { seq: 1, event: {
        kind: 'plan', entries: [...entries], phases: [
          { name: 'Locate', tasks: [{ content: 'Find the checkout', status: 'completed' }] },
          { name: 'Verify', tasks: [{ content: 'Run tests', status: 'in_progress' }, { content: 'Manual check', status: 'abandoned' }] },
        ],
      } },
      { seq: 2, event: { kind: 'plan', entries: [...entries] } },
    ];
    const setEvents = (events: SessionView['events']) => useStore.setState({
      sessions: { [session.id]: { ...session, events } },
    });
    useStore.setState({ ...initialState, order: [session.id], focusedId: session.id }, true);
    setEvents(session.events);

    const view = render(<TranscriptPane />);
    const locate = within(view.getByRole('region', { name: 'Locate' }));
    const verify = within(view.getByRole('region', { name: 'Verify' }));
    expect(locate.getByRole('heading').textContent).toBe('Locate 1/1');
    expect(locate.getByText('Find the checkout')).toBeTruthy();
    expect(verify.getByRole('heading').textContent).toBe('Verify 1/2');
    expect(verify.getByRole('img', { name: 'In progress' }).parentElement?.textContent).toContain('Run tests');
    expect(verify.getByRole('img', { name: 'Abandoned' }).parentElement?.textContent).toContain('Manual check');

    act(() => setEvents([...session.events, { seq: 3, event: { kind: 'plan', entries: [] } }]));
    expect(view.queryByText('Task list')).toBeNull();

    act(() => setEvents([...session.events, { seq: 3, event: { kind: 'plan', entries: [{ label: 'New flat task', status: 'pending' }] } }]));
    expect(view.queryByRole('region', { name: 'Verify' })).toBeNull();
    expect(view.getByText('New flat task')).toBeTruthy();
  });

  it('remembers each session task list collapse across focus switches', () => {
    const first = { ...agent(), id: 'task-a' };
    const second = { ...agent(), id: 'task-b' };
    const plan: SessionView['events'][number] = { seq: 2, event: { kind: 'plan', entries: [{ label: 'Do it', status: 'pending' }] } };
    first.events = [...first.events, plan];
    second.events = [...second.events, plan];
    useStore.setState({ ...initialState, sessions: { 'task-a': first, 'task-b': second }, order: ['task-a', 'task-b'], focusedId: 'task-a' }, true);

    const view = render(<TranscriptPane />);
    const details = () => view.container.querySelector<HTMLDetailsElement>('.task-list')!;
    act(() => {
      details().open = false;
      fireEvent(details(), new Event('toggle'));
    });
    expect(details().open).toBe(false);

    act(() => useStore.setState({ focusedId: 'task-b' }));
    expect(details().open).toBe(true);
    act(() => useStore.setState({ focusedId: 'task-a' }));
    expect(details().open).toBe(false);
  });

  it('hides a finished task list until the plan changes', () => {
    const session = agent();
    const finished: SessionView['events'][number] = { seq: 2, event: { kind: 'plan', entries: [{ label: 'Do it', status: 'done' }] } };
    const setEvents = (events: SessionView['events']) => useStore.setState({ sessions: { [session.id]: { ...session, events } } });
    useStore.setState({ ...initialState, order: [session.id], focusedId: session.id }, true);
    setEvents([...session.events, { seq: 2, event: { kind: 'plan', entries: [{ label: 'Do it', status: 'in_progress' }] } }]);

    const view = render(<TranscriptPane />);
    expect(view.queryByRole('button', { name: 'Hide task list' })).toBeNull();

    act(() => setEvents([...session.events, finished]));
    fireEvent.click(view.getByRole('button', { name: 'Hide task list' }));
    expect(view.queryByText('Task list')).toBeNull();

    act(() => setEvents([...session.events, finished, { seq: 3, event: { kind: 'plan', entries: [{ label: 'Next', status: 'pending' }] } }]));
    expect(view.getByText('Next')).toBeTruthy();
  });
});

describe('TranscriptPane annotations', () => {
  it('renders annotations above the task list', () => {
    const withPlan = agent();
    withPlan.events = [
      ...withPlan.events,
      { seq: 2, event: { kind: 'plan', entries: [{ label: 'Implement the change', status: 'in_progress' }] } },
    ];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withPlan },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: {
        'session-1': [{ id: 'annotation-1', sessionId: 'session-1', seq: 1, role: 'assistant', quote: 'Select these words', comment: 'Clarify this.', createdAt: 1, updatedAt: 1 }],
      },
    }, true);

    const view = render(<TranscriptPane />);
    const tray = view.container.querySelector('.annotation-tray');
    const taskList = view.container.querySelector('.task-list');

    expect(tray).not.toBeNull();
    expect(taskList).not.toBeNull();
    expect(tray!.compareDocumentPosition(taskList!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it('collapses the tray and caps it at a draggable share of the transcript', () => {
    localStorage.removeItem('tandem.annotationTrayMaxFraction');
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: {
        'session-1': [{ id: 'annotation-1', sessionId: 'session-1', seq: 1, role: 'assistant', quote: 'Select these words', comment: 'Clarify this.', createdAt: 1, updatedAt: 1 }],
      },
    }, true);

    const view = render(<TranscriptPane />);
    const tray = view.container.querySelector<HTMLElement>('.annotation-tray')!;
    expect(tray.style.maxHeight).toBe('50%');

    const handle = view.getByRole('separator', { name: 'Resize annotations panel' });
    fireEvent.keyDown(handle, { key: 'ArrowUp' });
    expect(tray.style.maxHeight).toBe('55%');
    expect(localStorage.getItem('tandem.annotationTrayMaxFraction')).toBe('0.55');
    fireEvent.doubleClick(handle);
    expect(tray.style.maxHeight).toBe('50%');

    fireEvent.click(view.getByRole('button', { name: 'Annotations (1)' }));
    expect(view.queryByText('Clarify this.')).toBeNull();
    expect(view.queryByRole('separator', { name: 'Resize annotations panel' })).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Annotations (1)' }));
    expect(view.getByText('Clarify this.')).toBeTruthy();
  });

  it("shows the session's open attention requests as rendered markdown with the clearing note", () => {
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      attentionItems: [
        { id: 'attention:session-1:kit', kind: 'request_attention', subject: 'session-1', title: 'OK to add Kit actions?', message: 'Short summary.', severity: 'attention', blocking: true, raisedAt: 1, details: { actions: [], body: 'Paddler **diorama** asks:\n\n- add `exhibit action`' } },
        { id: 'attention:other', kind: 'request_attention', subject: 'session-2', title: 'Not this session', severity: 'attention', blocking: true, raisedAt: 1 },
      ],
    }, true);

    const view = render(<TranscriptPane />);
    const panel = view.container.querySelector('.attention-panel')!;
    expect(panel.querySelector('strong')?.textContent).toBe('diorama');
    expect(panel.querySelector('li code')?.textContent).toBe('exhibit action');
    expect(view.queryByText('Not this session')).toBeNull();
    expect(panel.querySelector('.attention-panel-note')?.textContent).toContain('clears this request');

    fireEvent.click(view.getByRole('button', { name: 'Attention requested' }));
    expect(view.queryByText('OK to add Kit actions?')).toBeNull();
  });

  it('shrinks a stale attention request to one line that opens on click', () => {
    const actOnSystemNotification = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      actOnSystemNotification,
      attentionItems: [
        { id: 'attention:session-1', kind: 'request_attention', subject: 'session-1', title: 'Log in', severity: 'attention', blocking: true, raisedAt: 1, details: { body: 'Run aws sso login.', turnSeq: 4, stale: true } },
      ],
    }, true);

    const view = render(<TranscriptPane />);
    const line = view.getByRole('button', { name: 'Still waiting: Log in' });
    expect(view.queryByRole('button', { name: /^Attention requested/ })).toBeNull();
    expect(view.container.querySelector('.attention-panel-note')).toBeNull();
    expect(view.getByText('Run aws sso login.').closest('[hidden]')).toBeTruthy();
    fireEvent.click(line);
    expect(view.getByText('Run aws sso login.').closest('[hidden]')).toBeNull();
    expect(line.getAttribute('aria-expanded')).toBe('true');
    fireEvent.click(line);
    expect(view.getByText('Run aws sso login.').closest('[hidden]')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Dismiss: Log in' }));
    expect(actOnSystemNotification.mock.calls).toEqual([['attention:session-1', 'dismiss']]);
  });

  it('dismisses one attention request, with or without questions, and reports a failure', async () => {
    const actOnSystemNotification = vi.fn().mockResolvedValue({ error: 'host offline' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      actOnSystemNotification,
      attentionItems: [
        { id: 'attention:session-1:login', kind: 'request_attention', subject: 'session-1', title: 'Log in', severity: 'attention', blocking: true, raisedAt: 1 },
        { id: 'attention:session-1:ask', kind: 'request_attention', subject: 'session-1', title: 'Which one?', severity: 'attention', blocking: true, raisedAt: 2, details: { questions: [{ id: 'q', type: 'text', prompt: 'Name' }] } },
      ],
    }, true);

    const view = render(<TranscriptPane />);
    const header = view.getByRole('button', { name: /^Attention requested/ });
    if (header.getAttribute('aria-expanded') !== 'true') fireEvent.click(header);
    expect(view.getByRole('button', { name: 'Dismiss: Log in' })).toBeTruthy();
    const dismiss = view.getByRole('button', { name: 'Dismiss: Which one?' }) as HTMLButtonElement;
    fireEvent.click(dismiss);

    expect(actOnSystemNotification.mock.calls).toEqual([['attention:session-1:ask', 'dismiss']]);
    expect(dismiss.disabled).toBe(true);
    expect((await view.findByRole('alert')).textContent).toBe('host offline');
    expect(dismiss.disabled).toBe(false);
  });

  it("submits an attention request's questions as answers", async () => {
    const answerAttention = vi.fn().mockResolvedValue({ error: 'session gone' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      answerAttention,
      attentionItems: [
        { id: 'attention:session-1:deploy', kind: 'request_attention', subject: 'session-1', title: 'Deploy?', severity: 'attention', blocking: true, raisedAt: 1, details: { actions: [], questions: [
          { id: 'env', type: 'choice', prompt: 'Which environment?', options: ['staging', 'prod'] },
          { id: 'regions', type: 'choice', prompt: 'Regions', options: ['us', 'eu'], multiple: true },
          { id: 'note', type: 'text', prompt: 'Anything else?' },
        ] } },
      ],
    }, true);

    const view = render(<TranscriptPane />);
    // The collapsed state is remembered per session across tests.
    const header = view.getByRole('button', { name: 'Attention requested' });
    if (header.getAttribute('aria-expanded') !== 'true') fireEvent.click(header);
    expect(view.container.querySelector('.attention-panel-note')).toBeNull();
    fireEvent.click(view.getByLabelText('staging'));
    fireEvent.click(view.getByLabelText('prod'));
    fireEvent.click(view.getByLabelText('eu'));
    fireEvent.click(view.getByLabelText('us'));
    fireEvent.change(view.getByLabelText('Anything else?'), { target: { value: 'soon' } });
    fireEvent.click(view.getByRole('button', { name: 'Submit' }));

    expect(answerAttention).toHaveBeenCalledWith('attention:session-1:deploy', [
      { id: 'env', choices: ['prod'] },
      { id: 'regions', choices: ['eu', 'us'] },
      { id: 'note', text: 'soon' },
    ]);
    expect((await view.findByRole('alert')).textContent).toBe('session gone');
    expect((view.getByRole('button', { name: 'Submit' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('offers the comment action when native selection emits selectionchange', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    vi.stubGlobal('PointerEvent', MouseEvent);
    const addAnnotation = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: { 'session-1': [] },
      addAnnotation,
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild;
    expect(text).toBeInstanceOf(Text);

    const range = document.createRange();
    range.setStart(text!, 0);
    range.setEnd(text!, 18);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);

    document.dispatchEvent(new Event('selectionchange'));

    const comment = await waitFor(() => view.getByRole('button', { name: /comment/i }));
    fireEvent.click(comment);
    const handle = view.getByTitle('Drag to move comment');
    const popover = handle.parentElement!;
    Object.defineProperties(popover, {
      offsetWidth: { configurable: true, value: 320 },
      offsetHeight: { configurable: true, value: 160 },
    });
    Object.assign(handle, {
      setPointerCapture: vi.fn(),
      hasPointerCapture: vi.fn().mockReturnValue(true),
      releasePointerCapture: vi.fn(),
    });
    fireEvent.pointerDown(handle, { pointerId: 1, clientX: 400, clientY: 30 });
    fireEvent.pointerMove(handle, { pointerId: 1, clientX: 500, clientY: 200 });

    expect(popover.style.left).toBe('432px');
    expect(popover.style.top).toBe('178px');

    fireEvent.change(view.getByPlaceholderText('Add a comment…'), { target: { value: 'Please clarify.' } });
    fireEvent.click(view.getByRole('button', { name: 'Add' }));

    expect(addAnnotation).toHaveBeenCalledWith(
      'session-1',
      { seq: 1, role: 'assistant', quote: 'Select these words' },
      'Please clarify.',
    );
  });

  it('offers the comment action on a finished message while the next turn is working', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    const working = agent();
    working.status = 'working';
    working.events = [
      ...working.events,
      { seq: 2, event: { kind: 'tool_call', id: 'read-1', title: 'Read auth.go', status: 'running' } },
    ];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild as Text;
    const range = document.createRange();
    range.setStart(text, 0);
    range.setEnd(text, 6);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));

    await waitFor(() => view.getByRole('button', { name: /comment/i }));
  });

  it('keeps a selection in the still-streaming message commentable as chunks arrive', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    const working = agent();
    working.status = 'working';
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);
    const row = view.container.querySelector('.ev.msg')!;
    const text = row.querySelector('p')?.firstChild as Text;
    const before = row.textContent;
    const range = document.createRange();
    range.setStart(text, 0);
    range.setEnd(text, 6);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));
    await waitFor(() => view.getByRole('button', { name: /comment/i }));

    const lastSeq = working.events[working.events.length - 1].seq;
    act(() => {
      useStore.setState((st) => ({
        sessions: { 'session-1': { ...st.sessions['session-1'], events: [...st.sessions['session-1'].events, { seq: lastSeq + 1, event: { kind: 'message_chunk', text: ' more streamed text' } }] } },
      }));
    });
    // The selected text node survives the chunk, so the selection does too.
    expect(text.isConnected).toBe(true);
    expect(row.textContent).toBe(before);
    expect(window.getSelection()!.toString()).toBe(text.data.slice(0, 6));

    act(() => {
      selection.removeAllRanges();
      document.dispatchEvent(new Event('selectionchange'));
    });
    await waitFor(() => expect(row.textContent).toContain('more streamed text'));
  });

  it('keeps a native selection anchored when a row already has a highlighted annotation', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: { 'session-1': [{ id: 'a1', sessionId: 'session-1', seq: 1, role: 'assistant', quote: 'Select', comment: 'x', createdAt: 0, updatedAt: 0 }] },
    }, true);
    const view = render(<TranscriptPane />);
    const highlight = view.container.querySelector('.ev.msg .annotation-quote-highlight');
    expect(highlight?.textContent).toBe('Select');
    const text = highlight!.nextSibling as Text;
    expect(text).toBeInstanceOf(Text);

    const range = document.createRange();
    range.setStart(text, 1);
    range.setEnd(text, 6);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));

    await waitFor(() => view.getByRole('button', { name: /comment/i }));
    expect(text.isConnected).toBe(true);
    expect(selection.anchorNode).toBe(text);
    expect(selection.toString()).toBe('these');
  });

  it('saves an edited annotation on Enter, but leaves bare Enter as a newline on soft keyboards', async () => {
    const updateAnnotation = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: { 'session-1': [{ id: 'a1', sessionId: 'session-1', seq: 1, role: 'assistant', quote: 'Select', comment: 'old', createdAt: 0, updatedAt: 0 }] },
      updateAnnotation,
    }, true);
    const view = render(<TranscriptPane />);
    const header = view.getByRole('button', { name: /Annotations \(1\)/ });
    if (header.getAttribute('aria-expanded') !== 'true') fireEvent.click(header);

    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    fireEvent.click(view.getByRole('button', { name: 'Edit annotation' }));
    let input = view.container.querySelector('.annotation-edit textarea')!;
    fireEvent.change(input, { target: { value: 'phone' } });
    expect(fireEvent.keyDown(input, { key: 'Enter' })).toBe(true);
    expect(updateAnnotation).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Cancel' }));

    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    fireEvent.click(view.getByRole('button', { name: 'Edit annotation' }));
    input = view.container.querySelector('.annotation-edit textarea')!;
    fireEvent.change(input, { target: { value: 'new' } });
    expect(fireEvent.keyDown(input, { key: 'Enter', shiftKey: true })).toBe(true);
    expect(updateAnnotation).not.toHaveBeenCalled();
    expect(fireEvent.keyDown(input, { key: 'Enter' })).toBe(false);
    expect(updateAnnotation).toHaveBeenCalledWith('session-1', 'a1', 'new');
  });

  it('adds a comment on Enter and preserves a newline on Shift+Enter', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const addAnnotation = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: { 'session-1': [] },
      addAnnotation,
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild;
    const range = document.createRange();
    range.setStart(text!, 0);
    range.setEnd(text!, 18);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));

    fireEvent.click(await waitFor(() => view.getByRole('button', { name: /comment/i })));
    const input = view.getByPlaceholderText('Add a comment…');
    fireEvent.change(input, { target: { value: 'First line' } });
    expect(fireEvent.keyDown(input, { key: 'Enter', shiftKey: true })).toBe(true);
    expect(addAnnotation).not.toHaveBeenCalled();
    fireEvent.change(input, { target: { value: 'First line\nSecond line' } });
    fireEvent.keyDown(input, { key: 'Enter' });

    expect(addAnnotation).toHaveBeenCalledWith(
      'session-1',
      { seq: 1, role: 'assistant', quote: 'Select these words' },
      'First line\nSecond line',
    );
  });

  it('completes @ file mentions in a comment, with Enter choosing the file rather than adding', async () => {
    const addAnnotation = vi.fn().mockResolvedValue({});
    const listWorkspaceEntries = vi.fn().mockResolvedValue([{ path: 'src/index.ts', isDir: false }]);
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() },
      order: ['session-1'],
      focusedId: 'session-1',
      annotations: { 'session-1': [] },
      addAnnotation,
      listWorkspaceEntries,
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild;
    const range = document.createRange();
    range.setStart(text!, 0);
    range.setEnd(text!, 18);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));

    fireEvent.click(await waitFor(() => view.getByRole('button', { name: /comment/i })));
    const input = view.getByPlaceholderText('Add a comment…') as HTMLTextAreaElement;
    fireEvent.change(input, { target: { value: 'see @src/in', selectionStart: 11 } });
    await waitFor(() => expect(view.container.querySelector('.annotation-popover .slash-row .name')?.textContent).toBe('@src/index.ts'));
    expect(listWorkspaceEntries).toHaveBeenCalledWith('session-1', 'src');
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(input.value).toBe('see @src/index.ts ');
    expect(addAnnotation).not.toHaveBeenCalled();

    fireEvent.keyDown(input, { key: 'Enter' });
    expect(addAnnotation).toHaveBeenCalledWith('session-1', { seq: 1, role: 'assistant', quote: 'Select these words' }, 'see @src/index.ts');
  });

  it('keeps and restores an open comment draft across outside clicks, refreshes, and chat switches', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    const second = agent();
    second.id = 'session-2';
    second.name = 'Second chat';
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent(), 'session-2': second },
      order: ['session-1', 'session-2'],
      focusedId: 'session-1',
      annotations: { 'session-1': [], 'session-2': [] },
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild!;
    const range = document.createRange();
    range.setStart(text, 0);
    range.setEnd(text, 18);
    Object.defineProperty(range, 'getBoundingClientRect', {
      value: () => ({ top: 100, left: 20, width: 140, height: 20, right: 160, bottom: 120, x: 20, y: 100, toJSON: () => ({}) }),
    });
    const selection = window.getSelection()!;
    selection.removeAllRanges();
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));
    fireEvent.click(await waitFor(() => view.getByRole('button', { name: /comment/i })));
    fireEvent.change(view.getByPlaceholderText('Add a comment…'), { target: { value: 'Keep this draft.' } });

    // Outside interaction is intentionally inert while a comment is open.
    fireEvent.pointerDown(document.body);
    expect((view.getByPlaceholderText('Add a comment…') as HTMLTextAreaElement).value).toBe('Keep this draft.');
    const saved = JSON.parse(localStorage.getItem('tandem.annotationCommentDrafts') ?? '{}');
    expect(saved['session-1'][0]).toMatchObject({
      text: 'Keep this draft.',
      anchor: { seq: 1, role: 'assistant', quote: 'Select these words', range: { start: 0, end: 18 } },
    });
    expect(saved['session-1'][0].position).toEqual({ top: 8, left: 332 });

    act(() => useStore.setState({ focusedId: 'session-2' }));
    await waitFor(() => expect(view.queryByPlaceholderText('Add a comment…')).toBeNull());
    act(() => useStore.setState({ focusedId: 'session-1' }));
    await waitFor(() => expect((view.getByPlaceholderText('Add a comment…') as HTMLTextAreaElement).value).toBe('Keep this draft.'));

    view.unmount();
    const restored = render(<TranscriptPane />);
    await waitFor(() => expect((restored.getByPlaceholderText('Add a comment…') as HTMLTextAreaElement).value).toBe('Keep this draft.'));
    const popover = restored.container.querySelector<HTMLElement>('.annotation-popover')!;
    expect(popover.style.top).toBe(`${saved['session-1'][0].position.top}px`);
    expect(popover.style.left).toBe(`${saved['session-1'][0].position.left}px`);
  });

  it('keeps multiple selected comment boxes editable at the same time', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': agent() }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);
    const text = view.container.querySelector('.ev.msg p')?.firstChild!;
    const select = async (start: number, end: number, left: number) => {
      const range = document.createRange();
      range.setStart(text, start);
      range.setEnd(text, end);
      Object.defineProperty(range, 'getBoundingClientRect', { value: () => ({ top: 100, left, width: 80, height: 20, right: left + 80, bottom: 120, x: left, y: 100, toJSON: () => ({}) }) });
      const selection = window.getSelection()!;
      selection.removeAllRanges();
      selection.addRange(range);
      document.dispatchEvent(new Event('selectionchange'));
      fireEvent.click(await waitFor(() => view.getByRole('button', { name: /comment/i })));
    };

    await select(0, 6, 20);
    fireEvent.change(view.getAllByPlaceholderText('Add a comment…')[0], { target: { value: 'First draft' } });
    await select(7, 12, 140);
    const inputs = view.getAllByPlaceholderText('Add a comment…') as HTMLTextAreaElement[];
    expect(inputs).toHaveLength(2);
    expect(inputs[0].value).toBe('First draft');
    fireEvent.change(inputs[1], { target: { value: 'Second draft' } });
    expect((view.getAllByPlaceholderText('Add a comment…') as HTMLTextAreaElement[]).map((input) => input.value)).toEqual(['First draft', 'Second draft']);
    expect(JSON.parse(localStorage.getItem('tandem.annotationCommentDrafts') ?? '{}')['session-1']).toHaveLength(2);
  });
});

describe('TranscriptPane thinking blocks', () => {
  function renderThought() {
    const withThought = agent();
    withThought.events = [{ seq: 1, event: { kind: 'thought_chunk', text: 'I should check the mobile interaction.' } }];
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withThought }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    return render(<TranscriptPane />).container.querySelector<HTMLDetailsElement>('details.ev.thought')!;
  }

  it('collapses an expanded thought when its body is tapped on mobile', () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: true }));
    const thought = renderThought();
    thought.open = true;

    fireEvent.click(thought);

    expect(thought.open).toBe(false);
  });

  it('keeps an expanded thought open when its body is clicked on desktop', () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const thought = renderThought();
    thought.open = true;

    fireEvent.click(thought);

    expect(thought.open).toBe(true);
  });
});

describe('TranscriptPane steering', () => {
  it('shows a steering-wheel action beside the other working controls', () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const working = agent();
    working.status = 'working';
    working.steeringSupport = true;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const steer = view.getByRole('button', { name: 'Steer current turn' });
    const queue = view.getByRole('button', { name: 'Queue' });
    const actions = steer.parentElement!;
    expect(actions).toBe(queue.parentElement);
    expect(actions.classList.contains('working')).toBe(true);
    expect(actions.classList.contains('has-steering')).toBe(true);
    expect(steer.querySelector('svg')).not.toBeNull();
    expect(Array.from(actions.children)).toContain(steer);
    expect(Array.from(actions.children)).toContain(queue);
  });

  it('steers the queued prompts when the prompt box is empty', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const working = agent();
    working.status = 'working';
    working.steeringSupport = true;
    working.queuedPrompts = [{ id: 'q1', blocks: [{ type: 'text', text: 'queued' }], queuedAt: '2026-10-24T00:00:00Z' }];
    const steer = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState, steer,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);

    const view = render(<TranscriptPane />);
    const button = view.getByRole('button', { name: 'Steer current turn' }) as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    fireEvent.click(button);
    await waitFor(() => expect(steer).toHaveBeenCalledWith('session-1', [], { includeQueue: true }));
  });

  it('shows queued agent messages and wake-ups as such, without Edit', async () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const working = agent();
    working.status = 'working';
    const at = '2026-10-24T00:00:00Z';
    working.queuedPrompts = [
      { id: 'q1', blocks: [{ type: 'text', text: 'typed' }], queuedAt: at },
      {
        id: 'q2', queuedAt: at, blocks: [{ type: 'text', text: '<tandem-message from="x">\nplease review\n</tandem-message>' }],
        event: { kind: 'agent_message', direction: 'in', status: 'queued', envelope: { id: 'msg_1', threadId: 'thr_1', kind: 'ask', from: { host: 'node-b', agent: 'janus', name: 'janus' }, to: { host: 'node-a', agent: 'session-1' }, body: 'please review', hop: 0, sentAt: at } },
      },
      { id: 'q3', queuedAt: at, blocks: [{ type: 'text', text: 'timer went off' }], event: { kind: 'user_message', text: 'timer went off', orchestration: { source: 'timer_fired' } } },
      { id: 'q4', queuedAt: at, blocks: [{ type: 'text', text: 'my note' }, { type: 'text', text: 'agent-only note' }], event: { kind: 'user_message', text: 'my note', blocks: [{ type: 'text', text: 'my note' }], orchestration: { source: 'quick_send' } } },
    ];
    const removeQueuedPrompt = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState, removeQueuedPrompt,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);
    const rows = Array.from(view.container.querySelectorAll('.prompt-queue-row'));
    expect(rows.map((row) => row.classList.contains('agent'))).toEqual([false, true, false, false]);
    expect(rows[1].textContent).toContain('janus');
    expect(rows[1].textContent).toContain('ask');
    expect(rows[1].textContent).toContain('please review');
    expect(rows[1].textContent).not.toContain('tandem-message');
    expect(rows[2].textContent).toContain('timer');
    expect(rows[3].textContent).not.toContain('agent-only note');
    expect(rows.map((row) => row.querySelector('[title="Edit queued prompt"]') !== null)).toEqual([true, false, false, true]);

    fireEvent.click(view.getByRole('button', { name: 'Remove queued prompt 2' }));
    expect(removeQueuedPrompt).toHaveBeenLastCalledWith('session-1', 'q2');
    fireEvent.click(view.getByRole('button', { name: 'Edit queued prompt 4' }));
    await waitFor(() => expect((view.container.querySelector('[data-prompt-agent]') as HTMLTextAreaElement).value).toBe('my note'));
  });

  it('keeps steering disabled with nothing typed, queued, or annotated', () => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
    const working = agent();
    working.status = 'working';
    working.steeringSupport = true;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': working }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);
    expect((view.getByRole('button', { name: 'Steer current turn' }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe('TranscriptPane message forking', () => {
  beforeEach(() => {
    vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({ matches: false }));
  });

  function forkable(asideSupport: boolean | null) {
    const view = agent();
    view.asideSupport = asideSupport;
    view.events = [
      { seq: 1, event: { kind: 'user_message', blocks: [{ type: 'text', text: '## Tandem session\n\nguidance\n\n## User task\n\nfix the bug' }] } },
      { seq: 2, event: { kind: 'message_chunk', text: 'Done.' } },
    ];
    return view;
  }

  it('edits a user message into a forked session', async () => {
    const forkSession = vi.fn().mockResolvedValue({ sessionId: 'session-1-fork' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': forkable(true) }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      forkSession,
    }, true);
    const view = render(<TranscriptPane />);

    fireEvent.contextMenu(view.container.querySelector('.ev.user')!);
    fireEvent.click(view.getByRole('menuitem', { name: 'Edit…' }));
    const textarea = view.container.querySelector('.user-edit textarea') as HTMLTextAreaElement;
    // The daemon's first-turn framing is not part of what the user typed.
    expect(textarea.value).toBe('fix the bug');
    fireEvent.change(textarea, { target: { value: 'fix the other bug' } });
    fireEvent.click(within(view.container.querySelector('.user-edit') as HTMLElement).getByRole('button', { name: 'Send' }));

    await waitFor(() => expect(forkSession).toHaveBeenCalledWith('session-1', { seq: 1, edit: [{ type: 'text', text: 'fix the other bug' }] }));
  });

  it('forks after a user message turn', async () => {
    const forkSession = vi.fn().mockResolvedValue({ sessionId: 'session-1-fork' });
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': forkable(true) }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      forkSession,
    }, true);
    const view = render(<TranscriptPane />);

    fireEvent.contextMenu(view.container.querySelector('.ev.user')!);
    fireEvent.click(view.getByRole('menuitem', { name: 'Fork from here' }));

    await waitFor(() => expect(forkSession).toHaveBeenCalledWith('session-1', { seq: 1, edit: undefined }));
  });

  it('offers image download and copy when right-clicking an image', async () => {
    const withImage = forkable(true);
    withImage.events = [
      { seq: 1, event: { kind: 'user_message', blocks: [{ type: 'text', text: 'look' }, { type: 'image', assetId: 'a1', mimeType: 'image/png', name: 'shot.png' }] } },
    ];
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['png'], { type: 'image/png' }))));
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:shot', revokeObjectURL: () => {} }));
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': withImage }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);

    const img = await view.findByRole('img', { name: 'shot.png' });
    fireEvent.contextMenu(img);
    expect(view.getByRole('menuitem', { name: 'Download image' })).toBeTruthy();
    expect(view.getByRole('menuitem', { name: 'Copy image' })).toBeTruthy();

    fireEvent.contextMenu(view.getByText('look'));
    expect(view.queryByRole('menuitem', { name: 'Download image' })).toBeNull();
  });

  it('offers only sending on when the agent cannot fork', () => {
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': forkable(false) }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
    }, true);
    const view = render(<TranscriptPane />);

    fireEvent.contextMenu(view.container.querySelector('.ev.user')!);
    expect(view.queryByRole('menuitem', { name: 'Edit…' })).toBeNull();
    expect(view.queryByRole('menuitem', { name: 'Fork from here' })).toBeNull();
    expect(view.getByRole('menuitem', { name: 'Send to session…' })).toBeTruthy();
  });

  it('sends the same message to another session, copying its images', async () => {
    const source = forkable(true);
    source.events = [
      { seq: 1, event: { kind: 'user_message', blocks: [
        { type: 'text', text: '## Tandem session\n\nguidance\n\n## User task\n\nlook at this' },
        { type: 'image', assetId: 'a1', mimeType: 'image/png', name: 'shot.png' },
        { type: 'quote', refSeq: 0, role: 'assistant', quote: 'old', comment: 'why?' },
      ] } },
    ];
    const target = agent();
    target.id = 'session-2';
    target.name = 'other-work';
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => Promise.resolve(init?.method === 'POST'
      ? new Response(JSON.stringify({ asset: { assetId: 'a1', mimeType: 'image/png', name: 'shot.png' } }), { status: 200 })
      : new Response(new Blob(['png'], { type: 'image/png' }))));
    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:shot', revokeObjectURL: () => {} }));
    const prompt = vi.fn().mockResolvedValue({});
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': source, 'session-2': target }, order: ['session-1', 'session-2'], focusedId: 'session-1', annotations: { 'session-1': [] },
      prompt,
    }, true);
    const view = render(<TranscriptPane />);

    fireEvent.contextMenu(view.container.querySelector('.ev.user')!);
    fireEvent.click(view.getByRole('menuitem', { name: 'Send to session…' }));
    expect(view.queryByRole('menuitem', { name: /session-1/ })).toBeNull();
    fireEvent.click(view.getByRole('menuitem', { name: /other-work/ }));

    await waitFor(() => expect(prompt).toHaveBeenCalledWith('session-2', [
      { type: 'text', text: 'look at this' },
      { type: 'image', assetId: 'a1', mimeType: 'image/png', name: 'shot.png' },
      { type: 'text', text: '> [assistant] "old"\n  why?' },
    ], { keepDraft: true }));
    expect(fetchMock).toHaveBeenCalledWith('/api/agents/session-2/assets', expect.objectContaining({ method: 'POST' }));
    await waitFor(() => expect(view.queryByRole('menu')).toBeNull());
  });

  it('queues the message for a federated paddler, uploading its images to that host', async () => {
    const source = forkable(true);
    source.events = [
      { seq: 1, event: { kind: 'user_message', blocks: [
        { type: 'text', text: '## Tandem session\n\nguidance\n\n## User task\n\nlook at this' },
        { type: 'image', assetId: 'a1', mimeType: 'image/png', name: 'shot.png' },
        { type: 'quote', refSeq: 0, role: 'assistant', quote: 'old', comment: 'why?' },
      ] } },
    ];
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(new Response(new Blob(['png'], { type: 'image/png' })))));
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:shot', revokeObjectURL: () => {} }));
    const uploads: string[] = [];
    vi.stubGlobal('XMLHttpRequest', class {
      status = 0;
      responseText = '';
      upload = {};
      onload?: () => void;
      url = '';
      open(_method: string, url: string) { this.url = url; }
      setRequestHeader() {}
      send() {
        uploads.push(this.url);
        this.status = 201;
        this.responseText = JSON.stringify({ uploadId: 'up-1' });
        this.onload?.();
      }
    });
    const quickSend = vi.fn().mockResolvedValue({ state: 'pending' });
    const paddler = (slug: string, name: string, status: PaddlerView['status'] = 'active') => ({ slug, name, status }) as PaddlerView;
    useStore.setState({
      ...initialState,
      sessions: { 'session-1': source }, order: ['session-1'], focusedId: 'session-1', annotations: { 'session-1': [] },
      hosts: [{ id: 'local', local: true }, { id: 'builder', name: 'Builder', status: 'connected' }] as StoreState['hosts'],
      paddlersByHost: {
        local: { paddlers: [paddler('visa', 'Visa', 'paused')], available: [], proposals: [] },
        builder: { paddlers: [paddler('deploy', 'Deploy')], available: [], proposals: [] },
      } as unknown as StoreState['paddlersByHost'],
      refreshPaddlers: vi.fn(),
      quickSend,
    }, true);
    const view = render(<TranscriptPane />);

    fireEvent.contextMenu(view.container.querySelector('.ev.user')!);
    fireEvent.click(view.getByRole('menuitem', { name: 'Send to paddler…' }));
    expect(view.getByRole('menuitem', { name: /Visa \(paused\)/ })).toBeTruthy();
    fireEvent.click(view.getByRole('menuitem', { name: /Deploy/ }));

    await waitFor(() => expect(quickSend).toHaveBeenCalledWith(
      expect.objectContaining({ hostId: 'builder', slug: 'deploy' }),
      'look at this\n\n> [assistant] "old"\n  why?',
      [{ name: 'shot.png', mimeType: 'image/png', uploadId: 'up-1' }],
    ));
    expect(uploads).toEqual(['/api/quick-send/uploads?hostId=builder']);
    await waitFor(() => expect(view.queryByRole('menu')).toBeNull());
  });
});
