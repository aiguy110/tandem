import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, LOCAL_HOST_ID, useStore } from '../store';
import type { AutomationJob, ClientMsg, TimerView } from '../wire';
import { WsClient } from '../ws/client';
import { OrchestrationModal } from './OrchestrationModal';

const initialState = useStore.getState();
const builder = 'builder';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
});

const timer = (id: string, note: string): TimerView => ({ id, paddler: 'janus', note, fireAt: '2027-01-01T00:00:00Z', status: 'armed', createdAt: '2026-12-01T00:00:00Z' });

const job = (id: string): AutomationJob => ({
  id, repositoryId: '/repo/.git', scriptPath: `.tandem/scripts/${id}.ts`, name: id, cron: 'every 30m', timezone: '',
  browserSnapshotId: '', defaultAgentProfile: 'paddler:janus', wakePrompt: '', wakeSuppression: 'until_closed', concurrency: 'skip',
  manifestHash: '', enabled: true, createdAt: 0, updatedAt: 0, health: { state: 'ok' },
});

function setup() {
  const sent = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
  useStore.setState({ hosts: [
    { id: 'laptop-1', name: 'Laptop', local: true },
    { id: builder, name: 'Builder', status: 'connected' },
    { id: 'gone', name: 'Gone', status: 'offline' },
    { id: 'peer', name: 'Peer', status: 'connected', access: 'none' },
  ] });
  // The latest request of a type, answered as the daemon would.
  const last = <T extends ClientMsg['t']>(t: T) => sent.mock.calls.map(([message]) => message).filter((message) => message.t === t).at(-1) as Extract<ClientMsg, { t: T }>;
  return { last };
}

it('shows one host at a time and sends its commands there', () => {
  const { last } = setup();
  useStore.getState().openOrchestration({ tab: 'timers' });
  render(<OrchestrationModal />);
  act(() => {
    __testApplyServerMsg({ t: 'orchestration', corrId: last('list_orchestration').corrId, triggers: [], timers: [timer('local-1', 'local follow-up')], intents: [] });
    __testApplyServerMsg({ t: 'automation', corrId: last('list_automation').corrId, jobs: [job('local-script')], runs: [] });
  });
  expect(screen.getByText('local follow-up')).toBeTruthy();

  const picker = screen.getByRole<HTMLSelectElement>('combobox', { name: 'Host' });
  expect([...picker.options].map((option) => option.text)).toEqual(['Laptop (local)', 'Builder']);
  fireEvent.change(picker, { target: { value: builder } });
  expect(last('list_orchestration')).toMatchObject({ hostId: builder });
  expect(last('list_automation')).toMatchObject({ hostId: builder });
  expect(screen.queryByText('local follow-up')).toBeNull();
  expect(screen.getByText('Loading…')).toBeTruthy();

  act(() => {
    __testApplyServerMsg({ t: 'orchestration', corrId: last('list_orchestration').corrId, hostId: builder, triggers: [], timers: [timer('remote-1', 'remote follow-up')], intents: [] });
    __testApplyServerMsg({ t: 'automation', corrId: last('list_automation').corrId, jobs: [job('remote-script')], runs: [] });
  });
  // This daemon's own broadcast must not replace the other host's lists.
  act(() => __testApplyServerMsg({ t: 'orchestration', triggers: [], timers: [], intents: [] }));
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(last('timer_cancel')).toMatchObject({ id: 'remote-1', hostId: builder });

  fireEvent.click(screen.getByRole('tab', { name: /Schedules/ }));
  expect(screen.getByText('remote-script')).toBeTruthy();
  expect(screen.queryByText('local-script')).toBeNull();
});

it('still lists scripts of a host that refuses to list the rest', () => {
  const { last } = setup();
  useStore.getState().openOrchestration({ tab: 'schedules', hostId: builder });
  render(<OrchestrationModal />);
  act(() => {
    __testApplyServerMsg({ t: 'ack', corrId: last('list_orchestration').corrId, error: 'orchestration is only available on its own host' });
    __testApplyServerMsg({ t: 'automation', corrId: last('list_automation').corrId, jobs: [job('remote-script')], runs: [] });
  });
  expect(screen.getByText('remote-script')).toBeTruthy();
  expect(screen.getByText(/older Tandem/)).toBeTruthy();
});

it('lists every script waking a remote paddler, whichever host runs it', () => {
  const { last } = setup();
  useStore.setState({ automationByHost: {
    [LOCAL_HOST_ID]: { jobs: [{ ...job('from-laptop'), defaultAgentProfile: 'paddler:janus' }], runs: [], loading: false, error: null },
    [builder]: { jobs: [job('from-builder')], runs: [], loading: false, error: null },
  } });
  useStore.getState().openOrchestration({ tab: 'schedules', hostId: builder, paddler: 'janus' });
  render(<OrchestrationModal />);
  act(() => __testApplyServerMsg({ t: 'orchestration', corrId: last('list_orchestration').corrId, hostId: builder, triggers: [], timers: [], intents: [] }));
  // paddler:janus in a local script names this host's janus, not Builder's.
  expect(screen.getByText('from-builder')).toBeTruthy();
  expect(screen.queryByText('from-laptop')).toBeNull();
  expect(screen.queryByRole('combobox', { name: 'Host' })).toBeNull();
});
