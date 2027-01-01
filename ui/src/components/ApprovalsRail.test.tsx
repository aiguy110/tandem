import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import { ApprovalsRail } from './ApprovalsRail';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('groups by the feed blocking flag and counts only feed items', () => {
  useStore.setState({ approvalsRailCollapsed: false });
  __testApplyServerMsg({
    t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'blocked', controlMode: 'transcript',
    pendingApprovals: [{ reqId: 'legacy', toolCallId: 'legacy-tool', title: 'Only in session state', options: [] }],
    queuedPrompts: [],
  });
  __testApplyServerMsg({
    t: 'attention_feed',
    items: [
      { id: 'fyi', kind: 'example', severity: 'failure', blocking: false, title: 'A failed background job', raisedAt: 1 },
      { id: 'blocked', kind: 'example', severity: 'attention', blocking: true, title: 'A decision needed', raisedAt: 2 },
    ],
  });
  render(<ApprovalsRail />);

  const groups = screen.getAllByRole('region');
  expect(groups.map((group) => group.getAttribute('aria-label'))).toEqual(['Blocking', 'FYI']);
  expect(within(groups[0]).getByText('A decision needed')).toBeTruthy();
  expect(within(groups[1]).getByText('A failed background job')).toBeTruthy();
  expect(screen.queryByText('Only in session state')).toBeNull();
  expect(screen.getByText('2').classList.contains('sev-failure')).toBe(true);

  act(() => __testApplyServerMsg({ t: 'attention_feed', items: [] }));
  expect(screen.getByText('0')).toBeTruthy();
  expect(screen.queryByRole('region')).toBeNull();
  expect(screen.getByText(/No notifications/)).toBeTruthy();
});

it.each([
  { screen: 'phone', phone: true },
  { screen: 'desktop', phone: false },
])('opens the sessions rail from a card on a $screen, folding notifications only on a phone', ({ phone }) => {
  vi.stubGlobal('matchMedia', () => ({ matches: phone }));
  try {
    useStore.setState({ approvalsRailCollapsed: false, sessionsRailCollapsed: true });
    __testApplyServerMsg({ t: 'attention_feed', items: [
      { id: 'turn-1', kind: 'turn_complete', subject: 'session-1', title: 'Turn complete', severity: 'success', blocking: false, raisedAt: 1, details: { seq: 8 } },
    ] });
    render(<ApprovalsRail />);
    fireEvent.click(screen.getByText('session-1'));
    const state = useStore.getState();
    expect(state.focusedId).toBe('session-1');
    expect(state.railReveal?.id).toBe('session-1');
    expect(state.sessionsRailCollapsed).toBe(false);
    expect(state.approvalsRailCollapsed).toBe(phone);
  } finally {
    vi.unstubAllGlobals();
  }
});

it('dispatches browser-local system actions to the host and sends daemon actions with sourceRef', async () => {
  const send = vi.fn(async () => ({}));
  const openAdapters = vi.fn();
  useStore.setState({ approvalsRailCollapsed: false, actOnSystemNotification: send, openAdapters });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'attention-1', kind: 'system', sourceRef: 'remote-1/agent-update:omp', severity: 'failure',
    title: 'omp ACP fork rebase could not start', message: 'profile option is no longer available',
    hostId: 'remote-1', hostName: 'LLU', blocking: false, raisedAt: 1,
    details: { actions: [{ id: 'rebase', label: 'Retry', primary: true }, { id: 'ui:open-adapters', label: 'Choose profile' }] },
  }] });
  render(<ApprovalsRail />);
  expect(screen.getByText('LLU')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Choose profile' }));
  expect(openAdapters).toHaveBeenCalledWith('remote-1');
  expect(send).not.toHaveBeenCalled();
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Retry' })));
  expect(send).toHaveBeenCalledWith('remote-1/agent-update:omp', 'rebase');
});

it('opens a remote dashboard with its parameters and clears only the clicked version', async () => {
  const updateAttention = vi.fn(async () => ({}));
  useStore.setState({ approvalsRailCollapsed: false, updateAttention });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'fed~remote-1~card', kind: 'script_notification', severity: 'success',
    title: 'Three updates', hostId: 'remote-1', blocking: false, raisedAt: 1,
    details: { script: 'Digest', version: 'version-3', link: { dashboard: 'ops', params: 'turn=a%2Fb&tag=two' } },
  }] });
  const original = window.location.href;
  try {
    render(<ApprovalsRail />);
    await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Open dashboard' })));
    expect(window.location.hash).toBe('#/dashboard/remote-1/ops?turn=a%2Fb&tag=two');
    expect(updateAttention).toHaveBeenCalledWith('fed~remote-1~card', { action: 'open', attentionVersion: 'version-3' });
  } finally {
    history.replaceState(null, '', original);
  }
});

it('keeps a session notification when its destination is no longer open', async () => {
  const updateAttention = vi.fn(async () => ({}));
  useStore.setState({ approvalsRailCollapsed: false, updateAttention });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'card', kind: 'script_notification', severity: 'success',
    title: 'Session update', blocking: false, raisedAt: 1,
    details: { script: 'Digest', version: 'version-3', link: { sessionId: 'gone' } },
  }] });
  render(<ApprovalsRail />);
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Open session' })));
  expect(screen.getByText('That session is no longer open.')).toBeTruthy();
  expect(updateAttention).not.toHaveBeenCalled();
});

it('dismisses an unknown Telegram user warning by its item ID', async () => {
  const send = vi.fn(async () => ({}));
  useStore.setState({ approvalsRailCollapsed: false, actOnSystemNotification: send });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'fed~remote-1~telegram_stranger:research', kind: 'telegram_stranger', subject: 'paddler:research', sourceRef: 'fed~remote-1~42',
    severity: 'attention', title: 'Unknown Telegram user wrote to @research_bot', hostId: 'remote-1', blocking: false, raisedAt: 1,
  }] });
  render(<ApprovalsRail />);
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Dismiss' })));
  expect(send).toHaveBeenCalledWith('fed~remote-1~telegram_stranger:research', 'dismiss');
});

it('does not start provider authorization for a relayed MCP sign-in request', () => {
  const authorize = vi.fn(async () => {});
  useStore.setState({ approvalsRailCollapsed: false, authorizeMcpServer: authorize });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'attention-2', kind: 'mcp_sign_in', sourceRef: 'fed~remote-1~mcp-auth:example', severity: 'attention',
    title: 'Sign in to Example', hostId: 'remote-1', blocking: true, raisedAt: 1,
    details: { actions: [{ id: 'authorize', label: 'Authorize', primary: true }] },
  }] });
  render(<ApprovalsRail />);
  const button = screen.getByRole<HTMLButtonElement>('button', { name: 'Authorize' });
  expect(button.disabled).toBe(true);
  fireEvent.click(button);
  expect(authorize).not.toHaveBeenCalled();
});

it('uses feed session and request IDs for permission and browser decisions without session snapshots', async () => {
  const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  const systemAction = vi.fn(async () => ({}));
  const session = 'fed~remote-1~session-1';
  useStore.setState({ approvalsRailCollapsed: false, actOnSystemNotification: systemAction });
  __testApplyServerMsg({ t: 'attention_feed', items: [
    {
      id: 'permission-1', kind: 'permission', subject: session, severity: 'attention', blocking: true, raisedAt: 1,
      title: 'Permission request', details: { reqId: 'req-1', title: 'Review command', options: [{ optionId: 'yes', name: 'Allow once' }, { optionId: 'no', name: 'Deny' }] },
    },
    { id: 'wait-1', kind: 'browser_blocked', subject: session, sourceRef: 'browser-2', title: 'Browser blocked', severity: 'attention', blocking: true, raisedAt: 2 },
    { id: 'turn-1', kind: 'turn_complete', subject: session, title: 'Turn complete', severity: 'success', blocking: false, raisedAt: 3, details: { seq: 8 } },
  ] });
  render(<ApprovalsRail />);
  fireEvent.click(screen.getByRole('button', { name: /Allow once/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Release control' }));
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Keep control' })));
  fireEvent.click(screen.getByText('Turn complete'));

  expect(send).toHaveBeenCalledWith({ t: 'permission_response', sessionId: session, reqId: 'req-1', optionId: 'yes', corrId: expect.any(String) });
  expect(send).toHaveBeenCalledWith({ t: 'browser_control', sessionId: session, browserId: 'browser-2', action: 'release' });
  expect(systemAction).toHaveBeenCalledWith('wait-1', 'keep-control');
  expect(useStore.getState().focusedId).toBe(session);
  expect(send).toHaveBeenCalledWith({ t: 'mark_session_read', sessionId: session, seq: 8 });
});

it('answers a secret request from a session on another host', async () => {
  const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  const session = 'fed~remote-1~session-1';
  useStore.setState({ approvalsRailCollapsed: false });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'fed~remote-1~secret-1', kind: 'secret_request', subject: session, sourceRef: 'sr_1', severity: 'attention', blocking: true, raisedAt: 1,
    title: 'Secret request', hostId: 'remote-1', hostName: 'LLU',
    details: { requestId: 'sr_1', service: 'Example token', reason: 'deploy', usage: 'file', origin: '', path: '.env', headerName: '' },
  }] });
  render(<ApprovalsRail />);
  const answer = () => {
    fireEvent.click(screen.getByRole('button', { name: 'Enter securely…' }));
    fireEvent.change(screen.getByLabelText('Secret value'), { target: { value: 'hunter2' } });
    fireEvent.click(screen.getByRole('button', { name: 'Grant for session' }));
    return send.mock.calls.at(-1)![0] as { corrId: string };
  };
  const command = answer();
  expect(command).toMatchObject({ t: 'resolve_secret', sessionId: session, reqId: 'sr_1', action: 'approve', secret: 'hunter2' });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: command.corrId, error: 'host is offline' }));
  expect(screen.getByText('host is offline')).toBeTruthy();
  send.mockReturnValue(false);
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Grant for session' })));
  expect(screen.getByText(/Not connected to Tandem/)).toBeTruthy();
  send.mockReturnValue(true);
  fireEvent.click(screen.getByRole('button', { name: 'Grant for session' }));
  const retry = send.mock.calls.at(-1)![0] as { corrId: string };
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: retry.corrId }));
  expect(screen.queryByRole('dialog')).toBeNull();
});

const judged = (id: string, bin: string, score: number, folded = false) => ({
  id, kind: 'turn_complete', subject: id, severity: 'success' as const, blocking: false, title: 'Turn complete', raisedAt: 1,
  details: { seq: 1, triage: { bin, score, folded } },
});
const headings = () => screen.getAllByRole('region').map((group) => group.getAttribute('aria-label'));

it('folds low scorers out of the badge and switches back to plain order', () => {
  localStorage.clear();
  useStore.setState({ approvalsRailCollapsed: false });
  __testApplyServerMsg({ t: 'attention_feed', items: [judged('quiet', 'task_done', 0.1, true), judged('ask', 'needs_decision', 0.9)] as never });
  render(<ApprovalsRail />);
  expect(headings()).toEqual(['Needs decision', 'Task done']);
  expect(screen.getByText('1').classList.contains('sev-attention')).toBe(true);
  expect(screen.queryByText('quiet')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '1 card' }));
  expect(screen.getByText('quiet')).toBeTruthy();
  expect(screen.getByRole('button', { pressed: true }).textContent).toBe('By need');
  fireEvent.click(screen.getByRole('button', { name: 'By time' }));
  expect(screen.getByRole('button', { pressed: true }).textContent).toBe('By time');
  expect(headings()).toEqual(['FYI']);
  expect(screen.getByText('2')).toBeTruthy();
  localStorage.clear();
});

it('waits for the user to stop moving in the rail before re-sorting', () => {
  vi.useFakeTimers();
  try {
    useStore.setState({ approvalsRailCollapsed: false });
    __testApplyServerMsg({ t: 'attention_feed', items: [judged('a', 'task_done', 0.6), judged('b', 'needs_decision', 0.5)] as never });
    render(<ApprovalsRail />);
    fireEvent.pointerMove(screen.getByText('a'));
    act(() => __testApplyServerMsg({ t: 'attention_feed', items: [judged('a', 'task_done', 0.6), judged('b', 'needs_decision', 0.9)] as never }));
    expect(headings()).toEqual(['Task done', 'Needs decision']);
    act(() => { vi.advanceTimersByTime(5000); });
    expect(headings()).toEqual(['Needs decision', 'Task done']);
  } finally {
    vi.useRealTimers();
  }
});

it('keeps handled turns in their own list, with who, why, what covers them and an undo', async () => {
  const update = vi.fn(async () => ({ error: 'this turn is not marked handled' }));
  const open = vi.fn(() => ({ error: 'That session is no longer open.' }));
  useStore.setState({ approvalsRailCollapsed: false, updateAttention: update, runNotificationUiAction: open });
  const mark = (coveredBy: object) => ({ by: { kind: 'script', id: 'run-1', name: 'digest' }, reason: 'Summarized', at: 5, coveredBy });
  __testApplyServerMsg({ t: 'attention_feed', items: [
    { ...judged('a', 'blocked', 1), hostId: 'remote-1', details: { seq: 1, handled: mark({ sessionId: 's2', promptId: 'p', name: 'Lead' }) } },
  ] as never });
  render(<ApprovalsRail />);
  expect(screen.getByText('0')).toBeTruthy();
  expect(screen.getByText(/No notifications/)).toBeTruthy();
  expect(screen.queryByText('a')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Handled (1)' }));
  expect(screen.getByText('digest').parentElement?.textContent).toBe('digest: Summarized');
  fireEvent.click(screen.getByRole('button', { name: 'Lead' }));
  expect(open).toHaveBeenCalledWith('ui:focus-session:s2', 'remote-1');
  expect(screen.getByText('That session is no longer open.')).toBeTruthy();
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Undo' })));
  expect(update).toHaveBeenCalledWith('a', { action: 'unhandle' });
  expect(screen.getByText('this turn is not marked handled')).toBeTruthy();

  act(() => __testApplyServerMsg({ t: 'attention_feed', items: [
    { ...judged('a', 'blocked', 1), hostId: 'remote-1', details: { seq: 1, handled: mark({ dashboard: 'ops', name: 'Ops' }) } },
  ] as never }));
  fireEvent.click(screen.getByRole('button', { name: 'Ops dashboard' }));
  expect(decodeURIComponent(location.hash)).toContain('remote-1/ops');
  location.hash = '';
});

it('shows a summary with its details, and covered turns under the card that covers them', () => {
  const focus = vi.fn();
  useStore.setState({ approvalsRailCollapsed: false, focus });
  const lead = { ...judged('lead', 'task_done', 0.6), details: { seq: 1, promptId: 'p',
    triage: { bin: 'task_done', score: 0.6 }, policy: { summary: 'Shipped it.', detail: 'Two files changed.' } } };
  const worker = { ...judged('worker', 'task_done', 0.1), details: { seq: 1,
    handled: { by: { kind: 'script', id: 'r', name: 'policy' }, reason: 'Already reported', at: 5, coveredBy: { sessionId: 'lead', promptId: 'p', name: 'Lead' } } } };
  __testApplyServerMsg({ t: 'attention_feed', items: [lead, worker] as never });
  render(<ApprovalsRail />);
  expect(screen.getByText('1')).toBeTruthy();
  expect(screen.getByText('Shipped it.')).toBeTruthy();
  expect(screen.queryByText('Turn complete')).toBeNull();
  expect(screen.queryByText('Two files changed.')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Details' }));
  expect(screen.getByText('Two files changed.')).toBeTruthy();
  expect(focus).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Less' }));
  expect(screen.queryByText('Two files changed.')).toBeNull();

  expect(screen.queryByRole('button', { name: /Handled/ })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '1 covered turn' }));
  expect(within(screen.getByRole('group', { name: 'Covered turns' })).getByText('policy')).toBeTruthy();

  // The covering card is gone: the mark is still in the Handled list.
  act(() => __testApplyServerMsg({ t: 'attention_feed', items: [worker] as never }));
  expect(screen.queryByRole('group', { name: 'Covered turns' })).toBeNull();
  expect(screen.getByRole('button', { name: 'Handled (1)' })).toBeTruthy();

  act(() => __testApplyServerMsg({ t: 'attention_feed', items: [{ ...lead, severity: 'failure' }] as never }));
  expect(screen.getByText('Turn failed')).toBeTruthy();
});

it('names the other host a turn was marked from, and opens what covers it there', () => {
  const open = vi.fn(() => ({}));
  useStore.setState({ approvalsRailCollapsed: false, runNotificationUiAction: open, hosts: [
    { id: LOCAL_HOST_ID, name: 'Laptop', local: true, status: 'connected', nodeId: 'node-a' },
    { id: 'route-b', name: 'Builder', status: 'connected', nodeId: 'node-b' },
  ] });
  const show = (coveredBy: object) => __testApplyServerMsg({ t: 'attention_feed', items: [
    { ...judged('a', 'blocked', 1), hostId: 'route-c', details: { seq: 1, handled: { by: { kind: 'script', id: 'r', name: 'digest', host: 'node-b' }, reason: 'Summarized', at: 5, coveredBy } } },
  ] as never });
  show({ sessionId: 's2', name: 'Lead', host: 'node-b' });
  render(<ApprovalsRail />);
  fireEvent.click(screen.getByRole('button', { name: 'Handled (1)' }));
  expect(screen.getByText('digest').parentElement?.textContent).toBe('digest on Builder: Summarized');
  fireEvent.click(screen.getByRole('button', { name: 'Lead' }));
  expect(open).toHaveBeenLastCalledWith('ui:focus-session:s2', 'route-b');

  act(() => show({ dashboard: 'ops', name: 'Ops', host: 'node-a' }));
  fireEvent.click(screen.getByRole('button', { name: 'Ops dashboard' }));
  expect(location.hash).toBe('#/dashboard/ops');
  location.hash = '';

  act(() => show({ sessionId: 's2', name: 'Lead', host: 'node-x' }));
  expect(screen.queryByRole('button', { name: 'Lead' })).toBeNull();
  expect(screen.getByText('Lead on node-x')).toBeTruthy();
});

it('sends reminders and corrections from the right-click menu', async () => {
  const update = vi.fn(async () => ({}));
  useStore.setState({ approvalsRailCollapsed: false, updateAttention: update });
  __testApplyServerMsg({ t: 'attention_feed', items: [judged('a', 'task_done', 0.6),
    { id: 'plain', kind: 'example', severity: 'attention', blocking: true, title: 'Other', raisedAt: 1 }] as never });
  render(<ApprovalsRail />);
  fireEvent.contextMenu(screen.getByText('a'));
  const before = Date.now();
  await act(async () => fireEvent.click(screen.getByRole('menuitem', { name: 'Remind again: 1 hour' })));
  const [id, change] = update.mock.calls[0] as unknown as [string, { action: string; until: number }];
  expect([id, change.action]).toEqual(['a', 'remind']);
  expect(change.until - before).toBeGreaterThanOrEqual(3_600_000);
  expect(screen.queryByRole('menu')).toBeNull();

  fireEvent.contextMenu(screen.getByText('a'));
  fireEvent.click(screen.getByRole('menuitem', { name: 'Wrong call…' }));
  expect(screen.queryByRole('menuitem', { name: 'Task done' })).toBeNull();
  await act(async () => fireEvent.click(screen.getByRole('menuitem', { name: 'Needs decision' })));
  expect(update).toHaveBeenLastCalledWith('a', { action: 'correct', bin: 'needs_decision' });

  fireEvent.contextMenu(screen.getByText('Other'));
  expect(screen.queryByRole('menuitem', { name: 'Wrong call…' })).toBeNull();
  update.mockResolvedValueOnce({ error: 'host offline' } as never);
  await act(async () => fireEvent.click(screen.getByRole('menuitem', { name: 'Dismiss' })));
  expect(screen.getByRole('alert').textContent).toBe('host offline');
});

it('opens the menu on a touch long-press without opening the session', () => {
  vi.useFakeTimers();
  try {
    const focus = vi.fn();
    useStore.setState({ approvalsRailCollapsed: false, focus });
    __testApplyServerMsg({ t: 'attention_feed', items: [judged('a', 'task_done', 0.6)] as never });
    render(<ApprovalsRail />);
    const card = screen.getByText('a');
    // jsdom has no PointerEvent, so set the pointer type by hand.
    const down = new MouseEvent('pointerdown', { bubbles: true, clientX: 5, clientY: 5 });
    Object.defineProperty(down, 'pointerType', { value: 'touch' });
    fireEvent(card, down);
    act(() => { vi.advanceTimersByTime(600); });
    expect(screen.getByRole('menu')).toBeTruthy();
    fireEvent.click(card);
    expect(focus).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
  }
});
