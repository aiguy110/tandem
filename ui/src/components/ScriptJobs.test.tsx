import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { AutomationJob, AutomationRun, ClientMsg } from '../wire';
import { WsClient } from '../ws/client';
import { ScriptJobRows } from './ScriptJobs';

const initialState = useStore.getState();
const owner = 'builder';
const wakeSessionId = 'fed~builder~wake-1';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const job: AutomationJob = {
  id: 'ad-watch', repositoryId: '/repo/.git', scriptPath: '.tandem/scripts/ad-watch.ts', name: 'ad-watch', cron: 'every 30m', timezone: '',
  browserSnapshotId: '', defaultAgentProfile: 'omp', wakePrompt: '', wakeSuppression: 'until_closed', concurrency: 'skip',
  manifestHash: '', enabled: true, createdAt: 0, updatedAt: 0, health: { state: 'ok' },
  wakeHold: { sessionId: 'wake-1', since: Date.now() - 60_000, until: Date.now() + 11 * 3_600_000 },
};

const run: AutomationRun = {
  id: 'run-1', jobId: job.id, repositoryId: job.repositoryId, scriptPath: job.scriptPath, trigger: 'manual', sourceHash: 'abc',
  browserSnapshotId: '', browserCloneId: '', startedAt: Date.now() - 60_000, completedAt: Date.now() - 59_000,
  outcome: 'succeeded_wake_requested', reason: '', exitCode: 0, stdout: 'found 2 new ads', stderr: '', report: { wake: true },
  wakeup: { agentProfile: 'omp', sessionId: 'wake-1', status: 'working' },
};

function setup() {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  const closeAgent = vi.fn(async () => ({}));
  const focus = vi.fn();
  useStore.setState({ hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: owner, name: 'Builder', status: 'connected' }], closeAgent, focus });
  __testApplyServerMsg({ t: 'agents', agents: [{
    id: wakeSessionId, name: 'Ad triage', hostId: owner, status: 'idle',
    pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: false,
    workspace: { kind: 'worktree', repo: '', repoPath: '', cwd: '', branch: '' },
  }] });
  void useStore.getState().refreshAutomation(owner);
  const listing = sent.mock.calls.map(([message]) => message)
    .find((message) => message.t === 'list_automation') as Extract<ClientMsg, { t: 'list_automation' }>;
  act(() => __testApplyServerMsg({ t: 'automation', corrId: listing.corrId, jobs: [job], runs: [run] }));
  render(<ScriptJobRows hostId={owner} jobs={[job]} />);
  return { sent, closeAgent, focus };
}

it('runs a job now on its host and shows a run\'s output and woken session', async () => {
  const { sent, focus } = setup();
  expect(screen.getByText('woke agent')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Run now' }));
  const request = sent.mock.lastCall?.[0];
  expect(request).toEqual({ t: 'run_automation_job', id: job.id, hostId: owner, corrId: expect.any(String) });
  if (request?.t !== 'run_automation_job') throw new Error('Run now sent no run_automation_job');
  act(() => __testApplyServerMsg({ t: 'automation', corrId: request.corrId, jobs: [job], runs: [run] }));

  // A successful Run now opens the run list; a run opens its detail.
  const row = await screen.findByRole('button', { name: /run now/, expanded: false });
  fireEvent.click(row);
  expect(screen.getByText('found 2 new ads')).toBeTruthy();
  expect(screen.getByText('woke omp (working)')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Open session' }));
  expect(focus).toHaveBeenCalledWith(wakeSessionId);
});

it('shows the events a script subscribes to and how many wait or failed', () => {
  render(<ScriptJobRows hostId={LOCAL_HOST_ID} jobs={[{
    ...job, cron: '', wakeHold: undefined, defaultAgentProfile: 'paddler:heimdall',
    events: [{ kind: 'turn_ended', scope: 'own' }], pendingEvents: 1, failedEvents: 3,
  }]} />);
  expect(screen.getByText('when a turn ends (own: heimdall)')).toBeTruthy();
  expect(screen.getByText('1 event waiting')).toBeTruthy();
  expect(screen.getByText('3 events failed')).toBeTruthy();
  expect(screen.queryByTitle('@tandem schedule')).toBeNull();
  expect(screen.getByRole('button', { name: 'Run now' }).title).toBe('Deliver the events it failed on again');
});

it('approves the script change that was reviewed, not a later one', async () => {
  const { sent } = setup();
  cleanup();
  const changed = (text: string, token: string): AutomationJob => ({
    ...job, health: { state: 'source_changed', review: { path: job.scriptPath, old: 'one\n', new: `${text}\n`, token } },
  });
  const view = render(<ScriptJobRows hostId={owner} jobs={[changed('two', 'token-2')]} />);
  expect(screen.queryByRole('button', { name: 'Sync from file' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Review change' }));
  view.rerender(<ScriptJobRows hostId={owner} jobs={[changed('three', 'token-3')]} />);
  expect(screen.getByText(/two/)).toBeTruthy();
  expect(screen.queryByText(/three/)).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Approve this version' }));
  const request = sent.mock.lastCall?.[0];
  expect(request).toEqual({ t: 'sync_automation_job', id: job.id, reviewToken: 'token-2', hostId: owner, corrId: expect.any(String) });
  if (request?.t !== 'sync_automation_job') throw new Error('Approve sent no sync_automation_job');
  act(() => __testApplyServerMsg({ t: 'automation', corrId: request.corrId, jobs: [job], runs: [run] }));
  await vi.waitFor(() => expect(screen.queryByRole('button', { name: 'Approve this version' })).toBeNull());
});

it('turns on a script that comes with Tandem only through its review, which lists what it may do', () => {
  const { sent } = setup();
  cleanup();
  const shipped: AutomationJob = { ...job, enabled: false, pausedBy: 'setup', wakeHold: undefined, health: { state: 'off', review: {
    path: job.scriptPath, old: '', new: 'one\n', token: 'token-1',
    tools: [{ name: 'tandem-control.turn_read', reason: 'Read the reply' }], events: ['turn_ended, about any session'],
  } } };
  render(<ScriptJobRows hostId={owner} jobs={[shipped]} />);
  expect(screen.queryByText(/Paused by/)).toBeNull();
  expect(screen.queryByRole('button', { name: /^(Resume|Turn on)$/ })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Review and turn on' }));
  expect(screen.getByText('tandem-control.turn_read')).toBeTruthy();
  expect(screen.getByText('turn_ended, about any session')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Approve and turn on' }));
  expect(sent.mock.lastCall?.[0]).toMatchObject({ t: 'sync_automation_job', id: job.id, reviewToken: 'token-1' });
});

it('closes the wake session holding a job and refreshes its host', async () => {
  const { sent, closeAgent } = setup();
  expect(screen.getByText('Ad triage')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Close wake session' }));
  expect(closeAgent).toHaveBeenCalledWith(wakeSessionId);
  await vi.waitFor(() => expect(sent.mock.lastCall?.[0]).toEqual({ t: 'list_automation', hostId: owner, corrId: expect.any(String) }));
});

it('surfaces a close error instead of refreshing', async () => {
  const { sent, closeAgent } = setup();
  closeAgent.mockResolvedValueOnce({ error: 'session is busy' });
  const before = sent.mock.calls.length;
  fireEvent.click(screen.getByRole('button', { name: 'Close wake session' }));
  expect(await screen.findByText('session is busy')).toBeTruthy();
  expect(sent.mock.calls.length).toBe(before);
});
