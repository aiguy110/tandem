import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import { WsClient } from '../ws/client';
import { ApprovalsRail } from './ApprovalsRail';
import { IdentityProposalModal } from './IdentityProposalModal';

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
    t: 'identities', identities: [], available: [], proposals: [{
      id: 'draft-1', proposerSessionId: 'plan', proposerName: 'Planner', promote: true, slug: 'reviewer', home: '',
      identityMd: draft, memoryMd: 'Do not keep this', createdAt: '2026-12-02T00:00:00Z',
    }],
  });
  render(<><ApprovalsRail /><IdentityProposalModal /></>);
  expect(screen.getByText('Identity proposal: Reviewer from Planner')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Review' }));
  const identityMd = '---\nname: Reviewer\n---\nRevised charter';
  fireEvent.change(screen.getByRole('textbox', { name: 'identity.md' }), { target: { value: identityMd } });
  fireEvent.change(screen.getByRole('textbox', { name: 'MEMORY.md' }), { target: { value: '' } });
  fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
  const approval = sent.mock.calls.map(([message]) => message).find((message) => message.t === 'identity_proposal_resolve');
  expect(approval).toEqual({ t: 'identity_proposal_resolve', id: 'draft-1', corrId: expect.any(String), approve: true, identityMd, memoryMd: '' });
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: approval?.corrId });
    __testApplyServerMsg({ t: 'identities', hostId: LOCAL_HOST_ID, identities: [], available: [], proposals: [] });
  });
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Review' })).toBeNull();
});
