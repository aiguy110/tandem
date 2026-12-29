import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { TriggerSpec, TriggerView } from '../wire';
import { WsClient } from '../ws/client';
import { ApprovalsRail } from './ApprovalsRail';
import { TriggerProposalModal } from './TriggerProposalModal';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const proposal: TriggerView = {
  id: 'trig-1', owner: 'reviewer', name: 'Review finished work', status: 'proposed',
  match: { kind: 'turn_ended', scope: 'any', fields: { stopReason: 'end_turn' } },
  action: { type: 'wake_paddler', slug: 'reviewer' },
  debounceSec: 30, maxPerHour: 6, reason: 'Catch work as it lands', proposerSessionId: 'plan', proposerName: 'Planner',
  createdAt: '2026-12-09T00:00:00Z', firesLastHour: 0, pendingCount: 0,
};

it('reviews a proposed trigger from its card, rejects invalid JSON, and approves the edited spec', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({ approvalsRailCollapsed: false });
  __testApplyServerMsg({ t: 'orchestration', triggers: [proposal], timers: [], intents: [] });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'attention-1', kind: 'trigger_proposal', sourceRef: proposal.id, severity: 'attention',
    title: 'Trigger proposal: Review finished work from Planner', message: 'When a turn ends (any) → wake reviewer',
    blocking: true, raisedAt: 1,
  }] });
  render(<><ApprovalsRail /><TriggerProposalModal /></>);

  expect(screen.getByText('Trigger proposal: Review finished work from Planner')).toBeTruthy();
  expect(screen.getByText('When a turn ends (any) → wake reviewer')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Review' }));
  expect(screen.getByText('Catch work as it lands')).toBeTruthy();

  const editor = screen.getByRole('textbox', { name: 'Trigger spec (JSON)' });
  fireEvent.change(editor, { target: { value: '{"name": ' } });
  expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Approve' }).disabled).toBe(true);

  const spec: TriggerSpec = { name: 'Review finished work', match: { kind: 'turn_ended', scope: 'any' }, action: { type: 'wake_paddler', slug: 'reviewer' }, maxPerHour: 3 };
  fireEvent.change(editor, { target: { value: JSON.stringify(spec) } });
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
  const approval = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'trigger_resolve');
  expect(approval).toEqual({ t: 'trigger_resolve', id: 'trig-1', approve: true, spec, corrId: expect.any(String) });

  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: approval?.corrId });
    __testApplyServerMsg({ t: 'orchestration', triggers: [{ ...proposal, ...spec, status: 'active', maxPerHour: 3 }], timers: [], intents: [] });
    __testApplyServerMsg({ t: 'attention_feed', items: [] });
  });
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Review' })).toBeNull();
});

it('shows what a replacement changes and warns when the replaced trigger is gone', () => {
  vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const current: TriggerView = { ...proposal, id: 'trig-old', status: 'paused', action: { type: 'wake_paddler', slug: 'reviewer', prompt: 'old' } };
  const change: TriggerView = { ...proposal, id: 'trig-2', replaces: current.id, maxPerHour: 2, action: { type: 'wake_paddler', slug: 'reviewer', prompt: 'new' } };
  __testApplyServerMsg({ t: 'orchestration', triggers: [current, change], timers: [], intents: [] });
  useStore.setState({ triggerProposal: { hostId: LOCAL_HOST_ID, id: change.id } });
  render(<TriggerProposalModal />);

  expect(screen.getByText('Trigger change: Review finished work from Planner')).toBeTruthy();
  expect(screen.getByText('trig-old')).toBeTruthy();
  const rows = screen.getAllByRole('row').slice(1).map((row) => row.textContent);
  expect(rows).toEqual([
    'action{"type":"wake_paddler","slug":"reviewer","prompt":"old"}{"type":"wake_paddler","slug":"reviewer","prompt":"new"}',
    'maxPerHour62',
  ]);

  act(() => __testApplyServerMsg({ t: 'orchestration', triggers: [change], timers: [], intents: [] }));
  expect(screen.getByText(/which no longer exists, so approving will fail/)).toBeTruthy();
});
