import { afterEach, describe, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, notificationsSummary, proposedTriggers, useStore } from './store';
import type { TriggerView } from './wire';
import { WsClient } from './ws/client';

const initialState = useStore.getState();
afterEach(() => {
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

function trigger(overrides: Partial<TriggerView> = {}): TriggerView {
  return {
    id: 't1', owner: 'reviewer', name: 'Review on idle', status: 'active',
    match: { kind: 'session_idle' }, action: { type: 'wake_identity', slug: 'reviewer' },
    debounceSec: 30, maxPerHour: 6, createdAt: '2026-12-09T00:00:00Z', firesLastHour: 0, pendingCount: 0,
    ...overrides,
  };
}

describe('orchestration lists', () => {
  it('hydrates from the list reply, follows broadcasts, and counts proposals in the rail badge', () => {
    const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshOrchestration();
    const list = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'list_orchestration');
    expect(list).toEqual({ t: 'list_orchestration', corrId: expect.any(String) });

    __testApplyServerMsg({ t: 'orchestration', corrId: list?.corrId, triggers: [trigger()], timers: [], intents: [] });
    expect(useStore.getState().orchestration?.triggers.map((entry) => entry.id)).toEqual(['t1']);
    expect(notificationsSummary(useStore.getState()).total).toBe(0);

    // A broadcast carries no corrId and replaces the lists wholesale.
    __testApplyServerMsg({
      t: 'orchestration',
      triggers: [trigger(), trigger({ id: 't2', status: 'proposed', proposerName: 'Planner' })],
      timers: [{ id: 'tm1', identity: 'reviewer', note: 'check the embassy', fireAt: '2026-12-10T00:00:00Z', status: 'armed', createdAt: '2026-12-09T00:00:00Z' }],
      intents: [],
    });
    const st = useStore.getState();
    expect(st.orchestration?.timers).toHaveLength(1);
    expect(proposedTriggers(st).map((entry) => entry.id)).toEqual(['t2']);
    expect(notificationsSummary(st)).toEqual({ total: 1, severity: 'attention' });
  });

  it('records a failed list instead of leaving the modal loading', () => {
    const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshOrchestration();
    const list = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'list_orchestration');
    __testApplyServerMsg({ t: 'ack', corrId: list?.corrId, error: 'unknown message type' });
    expect(useStore.getState().orchestrationError).toBe('unknown message type');
    expect(useStore.getState().orchestration).toBeNull();
  });

  it('resolves trigger commands on their ack', async () => {
    const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const pending = useStore.getState().actOnTrigger('t1', 'pause');
    const command = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'trigger_action');
    expect(command).toEqual({ t: 'trigger_action', id: 't1', action: 'pause', corrId: expect.any(String) });
    __testApplyServerMsg({ t: 'ack', corrId: command?.corrId, error: 'trigger not found' });
    await expect(pending).resolves.toMatchObject({ error: 'trigger not found' });
  });
});

describe('notification ui: actions', () => {
  it('focuses the named session chat without contacting the daemon', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ pane: 'diff' });
    const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);

    expect(useStore.getState().runNotificationUiAction('ui:focus-session:session-1')).toEqual({});
    expect(useStore.getState().focusedId).toBe('session-1');
    expect(useStore.getState().pane).toBe('chat');
    expect(sent.mock.calls.map(([message]) => message.t)).not.toContain('system_notification_action');

    expect(useStore.getState().runNotificationUiAction('ui:focus-session:gone').error).toBeTruthy();
  });

  it('opens the orchestration modal filtered to an identity or on the triggers tab', () => {
    vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().runNotificationUiAction('ui:open-identity:reviewer');
    expect(useStore.getState()).toMatchObject({ modal: 'orchestration', orchestrationView: { tab: 'triggers', identity: 'reviewer' } });

    useStore.getState().runNotificationUiAction('ui:open-triggers');
    expect(useStore.getState().modal).toBe('orchestration');
    expect(useStore.getState().orchestrationView).toEqual({ tab: 'triggers' });
  });
});

describe('quiet turns', () => {
  it('raises no completed-turn card for a turn marked quiet', () => {
    // The first session seen is auto-focused, and a focused thread never gets a card.
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'status', status: 'idle', quiet: true } });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(0);

    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 3, event: { kind: 'status', status: 'working' } });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 4, event: { kind: 'status', status: 'idle' } });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(1);
  });
});
