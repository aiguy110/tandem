import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, useStore } from '../store';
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

  expect(send).toHaveBeenCalledWith({ t: 'permission_response', sessionId: session, reqId: 'req-1', optionId: 'yes' });
  expect(send).toHaveBeenCalledWith({ t: 'browser_control', sessionId: session, browserId: 'browser-2', action: 'release' });
  expect(systemAction).toHaveBeenCalledWith('wait-1', 'keep-control');
  expect(useStore.getState().focusedId).toBe(session);
  expect(send).toHaveBeenCalledWith({ t: 'mark_session_read', sessionId: session, seq: 8 });
});
