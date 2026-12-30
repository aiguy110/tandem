import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, useStore } from '../store';
import type { Elicitation } from '../wire';
import { ElicitationCard } from './ElicitationCard';
import { TranscriptPane } from './panes/TranscriptPane';

const initialState = useStore.getState();
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

function show(request: Elicitation, error?: string) {
  const respond = vi.fn(async () => ({ error }));
  useStore.setState({ respondElicitation: respond });
  render(<ElicitationCard sessionId="s1" reqId="r1" request={request} />);
  return respond;
}
const click = (role: string, name: string | RegExp) => act(async () => { fireEvent.click(screen.getByRole(role, { name })); });

it('answers a single required choice with one press and never preselects', async () => {
  const respond = show({ server: 'deploy', inferred: true, message: 'Ship **it**?', fields: [
    { name: 'value', type: 'choice', required: true, default: 'no', choices: [{ value: 'yes', label: 'Ship' }, { value: 'no', label: 'Hold' }] },
  ] });
  expect(screen.getByText('Ship **it**?')).toBeTruthy();
  expect(screen.getByText('MCP server, probably')).toBeTruthy();
  expect(screen.getByText('Suggested: Hold')).toBeTruthy();
  expect(respond).not.toHaveBeenCalled();
  await click('button', 'Ship');
  expect(respond).toHaveBeenCalledWith('s1', 'r1', 'accept', { value: 'yes' });
});

it('requires an answer or its companion text, converts numbers and keeps the form after an error', async () => {
  const respond = show({ message: 'Details', fields: [
    { name: 'env', type: 'choice', required: true, other: 'env__other', default: 'prod', choices: [{ value: 'prod', label: 'Production' }] },
    { name: 'env__other', title: 'Other', type: 'string' },
    { name: 'count', type: 'integer', default: 3 },
    { name: 'force', type: 'boolean', default: true },
    { name: 'tags', type: 'choices', required: true, choices: [{ value: 'a', label: 'A' }, { value: 'b', label: 'B' }] },
  ] }, 'count must be at most 2');
  expect(screen.getAllByRole('radio').some((radio) => (radio as HTMLInputElement).checked)).toBe(false);
  await click('button', 'Submit');
  expect(respond).not.toHaveBeenCalled();
  expect(screen.getByRole('alert').textContent).toBe('env is required');

  fireEvent.change(screen.getByLabelText(/^Other/), { target: { value: 'staging' } });
  await click('checkbox', 'B');
  await click('radio', 'No');
  await click('radio', 'No'); // an optional answer can be taken back
  await click('button', 'Submit');
  expect(respond).toHaveBeenCalledWith('s1', 'r1', 'accept', { env__other: 'staging', count: 3, tags: ['b'] });
  expect(screen.getByRole('alert').textContent).toBe('count must be at most 2');
  expect((screen.getByRole('button', { name: 'Submit' }) as HTMLButtonElement).disabled).toBe(false);

  await click('button', 'Dismiss');
  expect(respond).toHaveBeenLastCalledWith('s1', 'r1', 'cancel', undefined);
});

it('opens with the event, counts as pending, and leaves the answer in the transcript', () => {
  act(() => {
    __testApplyServerMsg({ t: 'snapshot', sessionId: 's1', seq: 0, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [] });
    useStore.setState({ focusedId: 's1', order: ['s1'] });
    __testApplyServerMsg({ t: 'event', sessionId: 's1', seq: 1, event: { kind: 'elicitation_request', reqId: 'r1', toolCallId: '', title: 'The agent asks for your input', options: [],
      elicitation: { agent: true, message: 'Which one?', fields: [{ name: 'value', type: 'choice', required: true, choices: [{ value: 'x', label: 'The first' }] }] } } });
  });
  expect(useStore.getState().sessions.s1.status).toBe('blocked');
  render(<TranscriptPane />);
  expect(screen.getByRole('button', { name: 'The first' })).toBeTruthy();
  act(() => __testApplyServerMsg({ t: 'event', sessionId: 's1', seq: 2, event: { kind: 'elicitation_resolved', reqId: 'r1', resolution: 'answered', content: { value: 'x' }, via: 'telegram' } }));
  expect(useStore.getState().sessions.s1.pendingApprovals).toEqual([]);
  expect(screen.queryByRole('button', { name: 'The first' })).toBeNull();
  expect(screen.getByText('Answered in Telegram')).toBeTruthy();
  expect(screen.getByText('The first')).toBeTruthy();
});
