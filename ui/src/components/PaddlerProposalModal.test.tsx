import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import { ApprovalsRail } from './ApprovalsRail';
import { PaddlerProposalModal } from './PaddlerProposalModal';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

it('opens the pending proposal from its review card and approves the edited files', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const draft = '---\nname: Reviewer\n---\nProposed charter';
  useStore.setState({ approvalsRailCollapsed: false });
  __testApplyServerMsg({
    t: 'paddlers', paddlers: [], available: [], proposals: [{
      id: 'draft-1', proposerSessionId: 'plan', proposerName: 'Planner', promote: true, slug: 'reviewer', home: '',
      paddlerMd: draft, memoryMd: 'Do not keep this', createdAt: '2026-12-02T00:00:00Z',
    }],
  });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'attention-1', kind: 'paddler_proposal', sourceRef: 'draft-1', severity: 'attention',
    title: 'Paddler proposal: Reviewer from Planner', message: 'Promote this session to a standing paddler',
    blocking: true, raisedAt: 1,
  }] });
  render(<><ApprovalsRail /><PaddlerProposalModal /></>);
  expect(screen.getByText('Paddler proposal: Reviewer from Planner')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Review' }));
  const paddlerMd = '---\nname: Reviewer\n---\nRevised charter';
  fireEvent.change(screen.getByRole('textbox', { name: 'paddler.md' }), { target: { value: paddlerMd } });
  fireEvent.change(screen.getByRole('textbox', { name: 'MEMORY.md' }), { target: { value: '' } });
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
  const approval = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_proposal_resolve');
  expect(approval).toEqual({ t: 'paddler_proposal_resolve', id: 'draft-1', corrId: expect.any(String), approve: true, paddlerMd, memoryMd: '' });
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: approval?.corrId });
    __testApplyServerMsg({ t: 'paddlers', hostId: LOCAL_HOST_ID, paddlers: [], available: [], proposals: [] });
    __testApplyServerMsg({ t: 'attention_feed', items: [] });
  });
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Review' })).toBeNull();
});

it('shows a self-revision diff and approves the latest reviewed draft without memory', async () => {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({ approvalsRailCollapsed: false });
  const proposal = {
    id: 'draft-2', proposerSessionId: 'reviewer', proposerName: 'Reviewer', promote: false, slug: 'reviewer', home: '',
    basePaddlerMd: '---\nname: Reviewer\n---\nCurrent charter',
    paddlerMd: '---\nname: Reviewer\n---\nFirst proposed charter', memoryMd: '', createdAt: '2026-12-02T00:00:00Z',
  };
  __testApplyServerMsg({ t: 'paddlers', paddlers: [], available: [], proposals: [proposal] });
  __testApplyServerMsg({ t: 'attention_feed', items: [{
    id: 'attention-2', kind: 'paddler_proposal', sourceRef: 'draft-2', severity: 'attention',
    title: 'Paddler self-revision: Reviewer from Reviewer', message: 'Review proposed changes to paddler.md',
    blocking: true, raisedAt: 1,
  }] });
  render(<><ApprovalsRail /><PaddlerProposalModal /></>);
  fireEvent.click(screen.getByRole('button', { name: 'Review' }));
  expect(screen.getByText('-Current charter')).toBeTruthy();
  expect(screen.getByText('+First proposed charter')).toBeTruthy();
  expect(screen.queryByRole('textbox', { name: 'MEMORY.md' })).toBeNull();

  const paddlerMd = '---\nname: Reviewer\n---\nUpdated proposed charter';
  act(() => {
    __testApplyServerMsg({ t: 'paddlers', paddlers: [], available: [], proposals: [{ ...proposal, paddlerMd }] });
  });
  expect(screen.queryByText('+First proposed charter')).toBeNull();
  expect(screen.getByText('+Updated proposed charter')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
  const approval = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'paddler_proposal_resolve');
  expect(approval).toEqual({ t: 'paddler_proposal_resolve', id: 'draft-2', corrId: expect.any(String), approve: true, paddlerMd });
  await act(async () => __testApplyServerMsg({ t: 'ack', corrId: approval?.corrId }));
});
