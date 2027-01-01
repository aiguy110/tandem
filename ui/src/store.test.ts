import { afterEach, describe, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, agentBadge, agentBlockedOn, LOCAL_HOST_ID, notificationsSummary, paddlerKey, railVisibleOrder, sessionPaddlers, useStore } from './store';
import { MAX_CLIENT_MESSAGE_BYTES, type SessionSummary, type Annotation } from './wire';
import { WsClient } from './ws/client';
import { buildCommands } from './commands/registry';
import {
  __getElementForTests as __getEngineElementForTests,
  __resetForTests as __resetEngineForTests,
  getState as getEngineState,
  pause as enginePause,
  play as enginePlay,
  setPlaylist as setEnginePlaylist,
} from './audio/engine';

// Exercises the store's ServerMsg reducer for transcript annotations
// (docs/transcript-annotations.md): hydration from `snapshot` and wholesale
// replacement on the `annotations` broadcast. __testApplyServerMsg drives the
// same reducer the WsClient feeds messages into at runtime, without a real
// WebSocket (see store.ts).

function annotation(overrides: Partial<Annotation> = {}): Annotation {
  return {
    id: 'a1',
    sessionId: 'session-1',
    seq: 5,
    role: 'assistant',
    quote: 'quoted text',
    comment: 'a comment',
    createdAt: 1,
    updatedAt: 1,
    ...overrides,
  };
}

afterEach(() => {
	vi.useRealTimers();
  useStore.setState({ sessions: {}, order: [], annotations: {}, focusedId: null, pendingSpawns: [], focusedSpawnId: null, pane: 'chat', panesBySession: {}, drafts: {}, subagentFolds: {}, attentionItems: [], hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }], dirs: [], dirsByHost: {}, dirsStatusByHost: {}, dirsErrorByHost: {}, profilesByHost: {}, agentCatalog: null, agentCatalogByHost: {}, resumeCatalog: null, resumeCatalogByHost: {}, resumePendingHostIds: {}, resumeLoading: false });
  localStorage.removeItem('tandem.agentOrder');
  localStorage.removeItem('tandem.focusedAgent');
  localStorage.removeItem('tandem.agentPanes');
  localStorage.removeItem('tandem.promptDrafts');
  localStorage.removeItem('tandem.spawnCache.v1');
  localStorage.removeItem('tandem.sessionsRail.subagentFolds');
});

describe('session search', () => {
  const summary = (id: string) => ({ session: { sessionId: id, source: 'history' as const, agent: 'pi', cwd: '/r', resumable: true }, score: -1, hits: [] });
  const searches = (send: { mock: { calls: unknown[][] } }) => send.mock.calls.map((call) => call[0] as { t: string; hostId?: string; textOnly?: boolean; searchId?: string; corrId: string });
  const twoHosts = () => useStore.setState({ hosts: [
    { id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true },
    { id: 'laptop', name: 'laptop', status: 'connected' },
  ] });

  it('reports each host as it answers, adds matches by meaning, and survives a failed host', async () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    send.mockClear();
    twoHosts();
    const updates: { ids: string[]; pending: string[] }[] = [];
    const done = useStore.getState().searchSessions('needle', undefined, {
      onUpdate: (next) => updates.push({ ids: next.results.map((r) => r.session.sessionId), pending: next.pendingHosts }),
    });
    const [local, remote] = searches(send);
    expect([local.textOnly, remote.textOnly, remote.hostId]).toEqual([true, true, 'laptop']);
    __testApplyServerMsg({ t: 'session_search', corrId: local.corrId, results: [summary('text')], semanticPending: true });
    await vi.waitFor(() => expect(send).toHaveBeenCalledTimes(3));
    const full = searches(send)[2];
    expect(full.textOnly).toBeUndefined();
    __testApplyServerMsg({ t: 'session_search', corrId: full.corrId, results: [summary('text'), summary('meaning')] });
    __testApplyServerMsg({ t: 'ack', corrId: remote.corrId, error: 'offline' } as Parameters<typeof __testApplyServerMsg>[0]);
    await expect(done).resolves.toMatchObject({ failures: [{ host: 'laptop', error: 'offline' }], pendingHosts: [] });
    expect(updates.slice(0, 2)).toEqual([
      { ids: ['text'], pending: ['This host', 'laptop'] },
      { ids: ['text', 'meaning'], pending: ['laptop'] },
    ]);
  });

  it('cancels only the hosts still searching', async () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    send.mockClear();
    twoHosts();
    const controller = new AbortController();
    void useStore.getState().searchSessions('needle', undefined, { signal: controller.signal });
    const [local, remote] = searches(send);
    __testApplyServerMsg({ t: 'session_search', corrId: local.corrId, results: [] });
    controller.abort();
    const cancels = searches(send).filter((m) => m.t === 'cancel_search');
    expect(cancels).toEqual([expect.objectContaining({ hostId: 'laptop', searchId: remote.searchId })]);
  });
});

it('settles federated inference usage requests independently on the typed reply and an older host error', async () => {
  const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
  const { fetchInferenceUsage } = useStore.getState();
  const controller = new AbortController();
  try {
    const local = fetchInferenceUsage(LOCAL_HOST_ID, 90, 'session', controller.signal);
    const remote = fetchInferenceUsage('laptop', 90, 'session', controller.signal);
    const [localRequest, remoteRequest] = send.mock.calls.map(([msg]) => msg);
    if (localRequest.t !== 'inference_usage' || remoteRequest.t !== 'inference_usage') throw new Error('Unexpected request');
    expect(localRequest).not.toHaveProperty('hostId');
    expect(remoteRequest).toMatchObject({ hostId: 'laptop', days: 90, groupBy: 'session' });
    __testApplyServerMsg({ t: 'ack', corrId: remoteRequest.corrId, error: 'unknown command' });
    await expect(remote).rejects.toThrow('unknown command');
    const usage = { series: [], rows: [], truncated: true };
    __testApplyServerMsg({ t: 'inference_usage', corrId: localRequest.corrId, usage });
    await expect(local).resolves.toEqual(usage);
  } finally {
    controller.abort();
    send.mockRestore();
  }
});

describe('prompt acknowledgements', () => {
  it('times out without leaving the composer waiting forever', async () => {
    vi.useFakeTimers();
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const pending = useStore.getState().prompt('session-1', 'continue');

    await vi.advanceTimersByTimeAsync(15_000);

    await expect(pending).resolves.toEqual(expect.objectContaining({ error: 'Prompt confirmation timed out. Check the queue before retrying.' }));
    expect(sendSpy).toHaveBeenCalledOnce();
  });
  it('retries with the same request ID and accepts the original receipt', async () => {
    vi.useFakeTimers();
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.setState({ conn: 'connected' });
    const pending = useStore.getState().prompt('retry-session', 'hello');
    const original = send.mock.calls[0][0];
    await vi.advanceTimersByTimeAsync(15_000);
    expect(send.mock.calls[1][0]).toEqual(original);
    expect(original).toHaveProperty('requestId');
    __testApplyServerMsg({ t: 'ack', corrId: 'corrId' in original ? original.corrId : undefined, sessionId: 'retry-session' });
    await expect(pending).resolves.toMatchObject({ sessionId: 'retry-session' });
    useStore.setState({ conn: 'connecting' });
  });

  it('reconciles a timed out prompt from replay and preserves a newer draft', async () => {
    vi.useFakeTimers();
    vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.setState({ drafts: { 'session-1': 'continue' } });
    const pending = useStore.getState().prompt('session-1', 'continue');
    await vi.advanceTimersByTimeAsync(15_000);
    const result = await pending;
    expect(useStore.getState().promptTimeouts[result.recoveryId!]).toBe(true);
    useStore.getState().setDraft('session-1', 'next question');
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 1, event: { kind: 'user_message', text: 'different' } });
    expect(useStore.getState().promptTimeouts[result.recoveryId!]).toBe(true);
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'user_message', text: 'continue' } });
    expect(useStore.getState().promptTimeouts[result.recoveryId!]).toBe(false);
    expect(useStore.getState().drafts['session-1']).toBe('next question');
  });

  it('shows spawn progress at once and keeps a slow spawning prompt alive until its ack', async () => {
    vi.useFakeTimers();
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const pending = useStore.getState().prompt('spawn-session', 'ask @new-repo-session:bifrost/tandem/helper to review');
    const sent = send.mock.calls[0][0];
    const corrId = 'corrId' in sent ? sent.corrId : undefined;
    expect(useStore.getState().promptProgress['spawn-session']).toMatchObject({ corrId, phase: 'Spawning new agent…' });
    // Progress every 10 s keeps the 15 s ack timeout from expiring.
    for (const phase of ['Spawning helper on bifrost…', 'helper: Preparing workspace…', 'helper: Launching ACP adapter process…']) {
      await vi.advanceTimersByTimeAsync(10_000);
      __testApplyServerMsg({ t: 'prompt_progress', corrId, sessionId: 'spawn-session', phase });
      expect(useStore.getState().promptProgress['spawn-session']?.phase).toBe(phase);
    }
    expect(send).toHaveBeenCalledOnce();
    __testApplyServerMsg({ t: 'ack', corrId, sessionId: 'spawn-session' });
    await expect(pending).resolves.toMatchObject({ sessionId: 'spawn-session' });
    expect(useStore.getState().promptProgress['spawn-session']).toBeUndefined();
  });

  it('refuses a prompt over the daemon frame limit instead of sending it', async () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.setState({ drafts: { 'session-1': 'huge' } });
    const result = await useStore.getState().prompt('session-1', 'x'.repeat(MAX_CLIENT_MESSAGE_BYTES));
    expect(result.error).toMatch(/MiB per message/);
    expect(send).not.toHaveBeenCalled();
    expect(useStore.getState().drafts['session-1']).toBe('huge');
  });

});

function summary(overrides: Partial<SessionSummary> = {}): SessionSummary {
  return {
    id: 'session-1', name: 'Agent', workspace: { kind: 'existing', repo: 'repo', repoPath: '/repo', branch: 'main', cwd: '/repo' },
    status: 'idle', pendingApprovals: 0, controlMode: 'transcript', adapter: 'acp', canHandoff: true,
    ...overrides,
  };
}

it('deduplicates session summaries before storing rail order', () => {
  const agent = summary();
  __testApplyServerMsg({ t: 'agents', agents: [agent, agent] });
  expect(useStore.getState().order).toEqual([agent.id]);
  __testApplyServerMsg({ t: 'agents', agents: [agent] });
  expect(useStore.getState().order).toEqual([agent.id]);
});

describe('federation projections', () => {
  it('forgets the sessions of a host that is no longer paired, history included', () => {
    const paired = { id: 'desk', name: 'Desk', status: 'connected' as const, link: 'iroh' as const };
    __testApplyServerMsg({ t: 'hosts', hosts: [paired] });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'mine' }), summary({ id: 'fed~desk~x', hostId: 'desk' })] });
    __testApplyServerMsg({ t: 'event', sessionId: 'fed~desk~x', seq: 1, event: { kind: 'agent_message', text: 'theirs' } } as unknown as Parameters<typeof __testApplyServerMsg>[0]);
    __testApplyServerMsg({ t: 'hosts', hosts: [{ ...paired, status: 'offline' }] });
    expect(useStore.getState().sessions['fed~desk~x']).toBeDefined();

    __testApplyServerMsg({ t: 'hosts', hosts: [] });
    expect(Object.keys(useStore.getState().sessions)).toEqual(['mine']);
    expect(useStore.getState().order).toEqual(['mine']);
  });

  it('forgets the sessions of a removed child and of the hosts behind it, also when it asks to join again at once', () => {
    const child = { id: 'kid', status: 'connected' as const, route: ['kid'] };
    const other = { id: 'other', status: 'connected' as const, route: ['other'] };
    const behind = { id: 'route@nas', nodeId: 'nas', status: 'connected' as const, route: ['kid', 'nas'] };
    const ids = () => Object.keys(useStore.getState().sessions).sort();
    __testApplyServerMsg({ t: 'hosts', hosts: [child, other, behind] });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'mine' }), summary({ id: 'a', hostId: 'kid' }), summary({ id: 'b', hostId: 'route@nas' }), summary({ id: 'c', hostId: 'other' })] });
    __testApplyServerMsg({ t: 'hosts', hosts: [{ ...child, status: 'offline' }, other] });
    expect(ids()).toEqual(['a', 'b', 'c', 'mine']);
    __testApplyServerMsg({ t: 'hosts', hosts: [child, other, behind] });

    __testApplyServerMsg({ t: 'hosts', hosts: [{ ...child, status: 'pending' }, other] });
    expect(ids()).toEqual(['c', 'mine']);
  });

  it('keeps host-scoped directories/catalogs separate and synthesizes local compatibility', () => {
    __testApplyServerMsg({ t: 'hosts', hosts: [{ id: 'worker-1', name: 'Build host', status: 'connected' }] });
    __testApplyServerMsg({ t: 'dirs', dirs: [{ path: '/remote/repo', name: 'repo', currentBranch: 'main', dirty: false, hasLiveAgent: false }], hostId: 'worker-1' });
    __testApplyServerMsg({ t: 'agent_catalog', hostId: 'worker-1', catalog: { defaultAgent: 'pi', agents: [], harnesses: [] } });
    __testApplyServerMsg({ t: 'dirs', dirs: [{ path: '/local/repo', name: 'local', currentBranch: 'main', dirty: false, hasLiveAgent: false }] });

    const state = useStore.getState();
    expect(state.hosts.map((host) => host.id)).toEqual([LOCAL_HOST_ID, 'worker-1']);
    expect(state.dirs.map((dir) => dir.path)).toEqual(['/local/repo']);
    expect(state.dirsByHost['worker-1'].map((dir) => dir.path)).toEqual(['/remote/repo']);
    expect(state.agentCatalogByHost['worker-1']?.defaultAgent).toBe('pi');
  });

  it('retains remote host labels on normal agent summaries', () => {
    __testApplyServerMsg({ t: 'agents', agents: [summary({ hostId: 'worker-1', hostName: 'Build host' })] });
    expect(useStore.getState().sessions['session-1']).toMatchObject({ hostId: 'worker-1', hostName: 'Build host' });
  });

  it('keeps session discovery loading until every requested host replies', () => {
    useStore.setState({
      hosts: [{ id: LOCAL_HOST_ID, local: true }, { id: 'worker-1', name: 'Build host', status: 'connected' }],
      resumeLoading: true,
      resumePendingHostIds: { [LOCAL_HOST_ID]: true, 'worker-1': true },
    });
    __testApplyServerMsg({ t: 'sessions', catalog: { sessions: [], adapters: [] } });
    expect(useStore.getState().resumeLoading).toBe(true);
    __testApplyServerMsg({ t: 'sessions', hostId: 'worker-1', catalog: { sessions: [{ sessionId: 'remote', source: 'history', agent: 'pi', cwd: '/repo', resumable: true }], adapters: [] } });
    expect(useStore.getState().resumeLoading).toBe(false);
    expect(useStore.getState().resumeCatalog?.sessions[0]).toMatchObject({ hostId: 'worker-1', hostName: 'Build host' });
  });
});

describe('resuming a session', () => {
  it('names a Tandem session by its own ID and any other by its harness\'s', () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    send.mockClear();
    const row = { sessionId: 'upstream', agent: 'pi', cwd: '/r', resumable: true };
    void useStore.getState().resumeSession({ ...row, source: 'tandem', agentId: 'dev-9' });
    void useStore.getState().resumeSession({ ...row, source: 'history' });
    expect(send.mock.calls.map(([msg]) => msg)).toEqual([
      expect.objectContaining({ t: 'resume_session', source: 'tandem', externalSessionId: 'dev-9' }),
      expect.objectContaining({ t: 'resume_session', source: 'history', externalSessionId: 'upstream' }),
    ]);
  });
});

describe('quick send reconciliation', () => {
  it('asks each host about unsettled sends and applies the states it reports', () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const record = (id: string, key: string, status: 'queued' | 'delivered' | 'failed') => ({ id, key, name: 'P', hostLabel: '', preview: '', at: 1, status });
    useStore.setState({ quickSends: [record('a', `${LOCAL_HOST_ID}/dev`, 'queued'), record('b', 'worker-1/dev', 'queued'), record('c', `${LOCAL_HOST_ID}/dev`, 'delivered'), record('d', `${LOCAL_HOST_ID}/dev`, 'failed')] });
    useStore.getState().reconcileQuickSends();
    expect(send.mock.calls.map(([msg]) => msg)).toEqual([
      expect.objectContaining({ t: 'quick_send_states', ids: ['a', 'd'] }),
      expect.objectContaining({ t: 'quick_send_states', ids: ['b'], hostId: 'worker-1' }),
    ]);
    expect(send.mock.calls[0][0]).not.toHaveProperty('hostId');
    __testApplyServerMsg({ t: 'quick_send_states', states: { a: 'done' } });
    __testApplyServerMsg({ t: 'quick_send_states', hostId: 'worker-1', states: { b: 'pending' } });
    expect(useStore.getState().quickSends.map((r) => r.status)).toEqual(['delivered', 'queued', 'delivered', 'failed']);
    useStore.setState({ quickSends: [] });
    localStorage.removeItem('tandem.quickSends');
  });
});

describe('attention feed', () => {
  it('summarizes the complete snapshot and replaces it on the next push', () => {
    __testApplyServerMsg({
      t: 'attention_feed',
      items: [
        { id: 'update', kind: 'system', severity: 'attention', title: 'Update available', blocking: true, raisedAt: 1 },
        { id: 'failure', kind: 'system', severity: 'failure', title: 'Update failed', blocking: false, raisedAt: 2 },
      ],
    });
    expect(notificationsSummary(useStore.getState())).toEqual({ total: 2, severity: 'failure' });

    __testApplyServerMsg({ t: 'attention_feed', items: [] });
    expect(notificationsSummary(useStore.getState())).toEqual({ total: 0, severity: null });
  });
});

describe('agent ordering', () => {
  it('moves an agent before or after its drop target and asks the daemon to persist it', () => {
    useStore.setState({ order: ['one', 'two', 'three'] });

    useStore.getState().reorderAgent('one', 'three', false);
    expect(useStore.getState().order).toEqual(['two', 'one', 'three']);

    useStore.getState().reorderAgent('three', 'two', true);
    expect(useStore.getState().order).toEqual(['two', 'three', 'one']);
  });

  it('keeps an unconfirmed move over a stale daemon order', () => {
    useStore.setState({ order: ['a', 'b', 'c'] });
    useStore.getState().reorderAgent('c', 'a', false);
    expect(useStore.getState().order).toEqual(['c', 'a', 'b']);

    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'a' }), summary({ id: 'b' }), summary({ id: 'c' })] });
    expect(useStore.getState().order).toEqual(['c', 'a', 'b']);

    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'c' }), summary({ id: 'a' }), summary({ id: 'b' })] });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'a' }), summary({ id: 'c' }), summary({ id: 'b' })] });
    expect(useStore.getState().order).toEqual(['a', 'c', 'b']);
  });

  it('adopts the daemon-reported order', () => {
    useStore.setState({ order: ['a', 'b'] });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'b' }), summary({ id: 'c' }), summary({ id: 'a' })] });
    expect(useStore.getState().order).toEqual(['b', 'c', 'a']);
  });

  it('projects subagent fields and navigates the nested rail, skipping folded children', () => {
    const running = { externalId: 'root/1', title: 'Explore', state: 'running' as const, canPrompt: false };
    __testApplyServerMsg({ t: 'agents', agents: [
      summary({ id: 'kid', parentId: 'root', subagent: running }),
      summary({ id: 'other' }),
      summary({ id: 'root' }),
      summary({ id: 'grandkid', parentId: 'kid', subagent: { ...running, externalId: 'root/1/2' } }),
    ] });
    expect(useStore.getState().sessions.kid).toMatchObject({ parentId: 'root', subagent: running });

    useStore.setState({ focusedId: 'other' });
    const walked: (string | null)[] = [];
    for (let i = 0; i < 4; i++) {
      useStore.getState().nav(1);
      walked.push(useStore.getState().focusedId);
    }
    expect(walked).toEqual(['root', 'kid', 'grandkid', 'other']);

    // Folding the root hides both descendants from navigation. A focused child
    // folded out of view steps back onto its parent, or past it.
    useStore.setState({ focusedId: 'grandkid' });
    useStore.getState().toggleSubagentFold('root');
    useStore.getState().nav(-1);
    expect(useStore.getState().focusedId).toBe('root');
    useStore.setState({ focusedId: 'grandkid' });
    useStore.getState().nav(1);
    expect(useStore.getState().focusedId).toBe('other');

    // Revealing a subagent reopens every ancestor folded shut above it and
    // leaves unrelated fold choices alone.
    useStore.setState({ subagentFolds: { root: true, kid: true, other: true } });
    useStore.getState().focus('grandkid');
    useStore.getState().revealInRail('grandkid');
    expect(useStore.getState().subagentFolds).toEqual({ other: true });
    expect(railVisibleOrder(useStore.getState())).toContain('grandkid');
    expect(useStore.getState().railReveal?.id).toBe('grandkid');
  });
});

describe('thread audio preference', () => {
  it('defaults thread audio to daemon-owned disabled state', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });

    expect(useStore.getState().sessions['session-1'].audioOnTurnEnd).toBe(false);
    expect(useStore.getState().sessions['session-2'].audioOnTurnEnd).toBe(false);
  });

  it('surfaces an agent blocked on user browser control until released or kept', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'user', agentWaiting: true });
    const isBlocked = () => agentBlockedOn(useStore.getState().sessions['session-1'].browserStates.default);
    expect(isBlocked()).toBe(true);
    expect(agentBadge(useStore.getState().sessions['session-1']).severity).toBe('attention');

    useStore.getState().keepBrowserControl('session-1', 'default');
    expect(isBlocked()).toBe(false);
    // Still waiting: stays silenced.
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'user', agentWaiting: true });
    expect(isBlocked()).toBe(false);
    // The wait ends, then a new blocked call notifies again.
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'user' });
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'user', agentWaiting: true });
    expect(isBlocked()).toBe(true);

    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'agent' });
    expect(isBlocked()).toBe(false);
  });

  it('tracks browser instances, per-instance state and pending instance requests', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 2, status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
      transcript: [
        { seq: 1, event: { kind: 'browser_instance_request', requestId: 'r1', source: { kind: 'user_choice' }, reason: 'review' } },
        { seq: 2, event: { kind: 'browser_instances', instances: [{ id: 'default', name: 'Default' }, { id: 'b2', name: 'Work', sourceProfileName: 'Work' }] } },
      ],
    });
    let view = useStore.getState().sessions['session-1'];
    expect(view.browserInstances.map((i) => i.id)).toEqual(['default', 'b2']);
    expect(view.browserInstanceRequests).toHaveLength(1);

    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', browserId: 'b2', active: true, controlOwner: 'user' });
    view = useStore.getState().sessions['session-1'];
    expect(view.browserAnyActive).toBe(true);
    expect(view.browserActive).toBe(false);
    expect(view.browserStates.b2.dialogs).toEqual([]);
    const dialog = { targetId: 'p1', type: 'confirm', message: 'Sure?', openedAt: 5 };
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', browserId: 'b2', active: true, controlOwner: 'user', dialogs: [dialog] });
    expect(useStore.getState().sessions['session-1'].browserStates.b2.dialogs).toEqual([dialog]);
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', browserId: 'b2', active: true, controlOwner: 'user', dialogs: [] });
    view = useStore.getState().sessions['session-1'];
    expect(view.browserStates.b2.dialogs).toEqual([]);

    useStore.getState().setBrowserView('session-1', 'b2');
    view = useStore.getState().sessions['session-1'];
    expect(view.browserViewId).toBe('b2');
    expect(view.browserActive).toBe(true);
    expect(view.browserOwner).toBe('user');

    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 3, event: { kind: 'browser_instance_resolved', requestId: 'r1', granted: true, browserId: 'b2' } });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 4, event: { kind: 'browser_instances', instances: [{ id: 'default', name: 'Default' }] } });
    view = useStore.getState().sessions['session-1'];
    expect(view.browserInstanceRequests).toHaveLength(0);
    expect(view.browserViewId).toBe('default');
    expect(view.browserStates.b2).toBeUndefined();
    expect(view.browserAnyActive).toBe(false);
  });

  it('dismisses a takeover request when the user already has browser control', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [], transcript: [],
    });
    __testApplyServerMsg({ t: 'browser_state', sessionId: 'session-1', active: true, controlOwner: 'user' });
    __testApplyServerMsg({
      t: 'event', sessionId: 'session-1', seq: 1,
      event: { kind: 'takeover_request', reqId: 'takeover-1', reason: 'complete sign-in' },
    });

    expect(useStore.getState().sessions['session-1'].takeovers).toHaveLength(1);
    useStore.getState().acknowledgeTakeover('session-1', 'default');

    const view = useStore.getState().sessions['session-1'];
    expect(view.takeovers).toHaveLength(0);
    expect(view.browserTakeoverHeld).toBe(true);
    expect(notificationsSummary(useStore.getState()).total).toBe(0);
  });

  it('does not notify when a focused agent completes its turn', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ focusedId: 'session-1' });

    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'status', status: 'idle' } });

    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(0);
  });

  it('keeps only the latest completed-turn notification for a background agent', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });

    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'status', status: 'idle' } });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 3, event: { kind: 'status', status: 'working' } });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 4, event: { kind: 'status', status: 'error' } });

    const notifications = useStore.getState().sessions['session-1'].turnNotifications;
    expect(notifications).toHaveLength(1);
    expect(notifications[0]).toMatchObject({ seq: 4, severity: 'failure' });
  });

  it('acknowledges a remote turn card even when the next turn is running', () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
    try {
      const id = 'fed~host~session-1';
      __testApplyServerMsg({ t: 'agents', agents: [
        summary({ id: 'local' }),
        summary({ id, hostId: 'host', status: 'working' }),
      ] });
      __testApplyServerMsg({ t: 'event', sessionId: id, seq: 2, event: { kind: 'status', status: 'idle' } });
      __testApplyServerMsg({ t: 'event', sessionId: id, seq: 3, event: { kind: 'status', status: 'working' } });
      expect(useStore.getState().sessions[id].turnNotifications).toHaveLength(1);

      useStore.getState().focus(id);

      expect(useStore.getState().sessions[id].turnNotifications).toEqual([]);
      expect(send.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'mark_session_read')).toEqual([
        { t: 'mark_session_read', sessionId: id, seq: 2 },
      ]);
    } finally {
      send.mockRestore();
    }
  });

  it('acknowledges a watched remote turn even if its summary arrives first', async () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
    const focus = vi.spyOn(document, 'hasFocus').mockReturnValue(true);
    try {
      const id = 'fed~host~session-1';
      __testApplyServerMsg({ t: 'agents', agents: [summary({ id, hostId: 'host', status: 'idle' })] });
      __testApplyServerMsg({ t: 'event', sessionId: id, seq: 4, event: { kind: 'status', status: 'idle' } });
      await Promise.resolve();
      expect(send).toHaveBeenCalledWith({ t: 'mark_session_read', sessionId: id, seq: 4 });
    } finally {
      focus.mockRestore();
      send.mockRestore();
    }
  });

  it('acknowledges a finished remote transcript when opening directly into it', () => {
    const send = vi.spyOn(WsClient.prototype, 'send').mockReturnValue(true);
    const focus = vi.spyOn(document, 'hasFocus').mockReturnValue(true);
    try {
      const id = 'fed~host~session-1';
      __testApplyServerMsg({ t: 'agents', agents: [summary({ id, hostId: 'host' })] });
      __testApplyServerMsg({
        t: 'snapshot', sessionId: id, seq: 4, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
      });
      expect(send).toHaveBeenCalledWith({ t: 'mark_session_read', sessionId: id, seq: 4 });
    } finally {
      focus.mockRestore();
      send.mockRestore();
    }
  });

  it('suppresses sub-agent completions and failures without hiding permissions', () => {
    __testApplyServerMsg({ t: 'agents', agents: [
      summary({ id: 'parent' }),
      summary({ id: 'child', parentId: 'parent', status: 'working' }),
    ] });
    __testApplyServerMsg({ t: 'event', sessionId: 'child', seq: 1, event: { kind: 'status', status: 'idle' } });
    __testApplyServerMsg({ t: 'event', sessionId: 'child', seq: 2, event: { kind: 'status', status: 'error' } });
    expect(useStore.getState().sessions.child.turnNotifications).toEqual([]);

    __testApplyServerMsg({
      t: 'event', sessionId: 'child', seq: 3,
      event: { kind: 'permission_request', reqId: 'approval', toolCallId: 'tool', title: 'Allow tool?', options: [] },
    });
    expect(useStore.getState().sessions.child.pendingApprovals).toMatchObject([{ reqId: 'approval' }]);
  });

  it('pulses a link only for a live inbound message, not replayed history', () => {
    useStore.setState({ linkPulses: [] });
    for (const sessionId of ['session-1', 'session-2']) {
      __testApplyServerMsg({
        t: 'snapshot', sessionId, seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
      });
    }
    const message = (seq: number, sentAt: string) => __testApplyServerMsg({
      t: 'event', sessionId: 'session-1', seq,
      event: {
        kind: 'agent_message', direction: 'in', status: 'steered',
        envelope: { id: `m${seq}`, threadId: 't', kind: 'send', from: { host: LOCAL_HOST_ID, agent: 'session-2' }, to: { host: LOCAL_HOST_ID, agent: 'session-1' }, body: 'hi', hop: 0, sentAt },
      },
    });

    message(1, new Date(Date.now() - 60_000).toISOString());
    expect(useStore.getState().linkPulses).toEqual([]);
    message(2, new Date().toISOString());
    expect(useStore.getState().linkPulses).toMatchObject([{ from: 'session-2', to: 'session-1' }]);
  });

  it('clears a completed-turn notification acknowledged in another UI', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ focusedId: 'session-2' });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'status', status: 'idle' } });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(1);

    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'session-2' }), summary({ id: 'session-1', readSeq: 2 })] });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(0);

    // A completion relayed after the acknowledgement does not resurface it.
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 2, event: { kind: 'status', status: 'working' } });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(0);
  });

  it('keeps a newer completed turn after an older acknowledgement', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 1, transcript: [], status: 'working', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ focusedId: 'session-2' });
    __testApplyServerMsg({ t: 'event', sessionId: 'session-1', seq: 5, event: { kind: 'status', status: 'idle' } });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'session-2' }), summary({ id: 'session-1', readSeq: 3 })] });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toHaveLength(1);
  });

  it('persists the focused agent', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });

    useStore.getState().focus('session-1');

    expect(localStorage.getItem('tandem.focusedSession')).toBe('session-1');
  });

  it('persists focus changes made by keyboard navigation', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });

    useStore.getState().focus('session-1');
    useStore.getState().nav(1);

    expect(useStore.getState().focusedId).toBe('session-2');
    expect(localStorage.getItem('tandem.focusedSession')).toBe('session-2');
  });

  it('persists every unsent prompt draft', () => {
    useStore.getState().setDraft('session-1', 'Keep this prompt after refreshing.');
    useStore.getState().setDraft('session-2', 'And this one too.');

    expect(JSON.parse(localStorage.getItem('tandem.promptDrafts') ?? '{}')).toEqual({
      'session-1': 'Keep this prompt after refreshing.',
      'session-2': 'And this one too.',
    });
  });

  it('restores the selected pane for each focused agent', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-2', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });

    useStore.getState().focus('session-1');
    useStore.getState().setPane('diff');
    useStore.getState().focus('session-2');
    expect(useStore.getState().pane).toBe('chat');

    useStore.getState().setPane('shell');
    useStore.getState().focus('session-1');
    expect(useStore.getState().pane).toBe('diff');
    expect(JSON.parse(localStorage.getItem('tandem.sessionPanes') ?? '{}')).toEqual({ 'session-1': 'diff', 'session-2': 'shell' });
  });

  it('hydrates daemon-owned audio preference and ready state from transcript events', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 3, status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
      transcript: [
        { seq: 1, event: { kind: 'audio_preference', enabled: true } },
        { seq: 2, event: { kind: 'audio_state', state: 'rendering', seq: 9 } },
        { seq: 3, event: { kind: 'audio_state', state: 'ready', seq: 9 } },
      ],
    });
    const agent = useStore.getState().sessions['session-1'];
    expect(agent.audioOnTurnEnd).toBe(true);
    expect(agent.audioState).toBe('ready');
    expect(agent.audioSeq).toBe(9);
  });
});

describe('annotations store reducer', () => {
  it('hydrates annotations from the snapshot message', () => {
    __testApplyServerMsg({
      t: 'snapshot',
      sessionId: 'session-1',
      seq: 5,
      transcript: [],
      status: 'idle',
      controlMode: 'transcript',
      pendingApprovals: [],
      queuedPrompts: [],
      annotations: [annotation()],
    });
    expect(useStore.getState().annotations['session-1']).toEqual([annotation()]);
  });

  it('defaults to an empty list when the snapshot omits annotations', () => {
    __testApplyServerMsg({
      t: 'snapshot',
      sessionId: 'session-2',
      seq: 0,
      transcript: [],
      status: 'idle',
      controlMode: 'transcript',
      pendingApprovals: [],
      queuedPrompts: [],
    });
    expect(useStore.getState().annotations['session-2']).toEqual([]);
  });

  it('replaces the annotation list wholesale on the annotations broadcast', () => {
    __testApplyServerMsg({
      t: 'snapshot',
      sessionId: 'session-1',
      seq: 5,
      transcript: [],
      status: 'idle',
      controlMode: 'transcript',
      pendingApprovals: [],
      queuedPrompts: [],
      annotations: [annotation(), annotation({ id: 'a2' })],
    });

    __testApplyServerMsg({
      t: 'annotations',
      sessionId: 'session-1',
      annotations: [annotation({ id: 'a2', comment: 'edited' })],
    });

    expect(useStore.getState().annotations['session-1']).toEqual([annotation({ id: 'a2', comment: 'edited' })]);
  });

  it('only replaces annotations for the targeted agent, keyed by sessionId', () => {
    __testApplyServerMsg({ t: 'annotations', sessionId: 'session-1', annotations: [annotation()] });
    __testApplyServerMsg({ t: 'annotations', sessionId: 'session-2', annotations: [] });

    expect(useStore.getState().annotations['session-1']).toEqual([annotation()]);
    expect(useStore.getState().annotations['session-2']).toEqual([]);
  });
});

// The context-usage meter is daemon-owned: usage events carry the timestamp of
// the last real change and live in the event log, so a fresh page load rebuilds
// the meter (and its age) from the snapshot rather than browser storage.
describe('context usage', () => {
  it('rebuilds usage from the replayed transcript with the daemon timestamp', () => {
    __testApplyServerMsg({
      t: 'snapshot',
      sessionId: 'session-1',
      seq: 2,
      transcript: [
        { seq: 1, event: { kind: 'usage', used: 100, size: 1000, updatedAt: 1_700_000_000_000 } },
        { seq: 2, event: { kind: 'usage', used: 250, size: 1000, cost: { amount: 0.5, currency: 'USD' }, markers: [{ tokens: 800, kind: 'auto_compact' }], updatedAt: 1_700_000_060_000 } },
      ],
      status: 'idle',
      controlMode: 'transcript',
      pendingApprovals: [],
      queuedPrompts: [],
    });

    expect(useStore.getState().sessions['session-1'].usage).toEqual({
      used: 250,
      size: 1000,
      cost: { amount: 0.5, currency: 'USD' },
      subscription: false,
      markers: [{ tokens: 800, kind: 'auto_compact' }],
      updatedAt: 1_700_000_060_000,
    });
  });

  it('keeps the daemon timestamp for live usage events instead of arrival time', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    __testApplyServerMsg({
      t: 'event', sessionId: 'session-1', seq: 1, event: { kind: 'usage', used: 42, size: 1000, updatedAt: 1_700_000_000_000 },
    });

    expect(useStore.getState().sessions['session-1'].usage?.updatedAt).toBe(1_700_000_000_000);
  });
});

// The screen-off listening fix: syncAudioFocus (store.ts) must retain audio
// focus on a hidden document while the audio engine is actually playing or
// armed mid-section, and only fall back to "no focus" once the engine is
// genuinely idle. Drives the engine for real (setPlaylist/play/pause) rather
// than faking EngineState, and spies on WsClient.prototype.send (a real
// instance already backs the store's `client` — see store.ts) to observe the
// set_audio_focus messages it sends, since the client never opens a real
// socket in this test environment (send() just queues silently otherwise).
describe('audio focus retention on a hidden document', () => {
  afterEach(() => {
    __resetEngineForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'visible' });
  });

  it('keeps focus pinned on the listening chat while hidden, and drops it once the engine is genuinely idle', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(new Blob(['audio'], { type: 'audio/mpeg' }), { status: 200 })));
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});

    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ order: ['session-1'], pane: 'chat', focusedId: null });

    // Prime the store's internal audioFocusAgent tracking to a known (null)
    // baseline first: syncAudioFocus short-circuits when nothing changed, so
    // asserting on the very first call would be at the mercy of whatever
    // earlier tests in this file left it pointing at.
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });
    useStore.getState().focus('session-1'); // hidden + idle engine -> null baseline

    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);

    setEnginePlaylist('session-1', [1]);
    enginePlay('session-1', 1);
    await vi.waitFor(() => expect(getEngineState().status).toBe('playing'));

    useStore.getState().focus('session-1'); // still hidden, now actually listening

    expect(sendSpy).toHaveBeenLastCalledWith({ t: 'set_audio_focus', sessionId: 'session-1', focused: true });

    // Paused mid-section (not an idle/never-started engine) — still counts
    // as listening, so focus must stay pinned.
    enginePause();
    __getEngineElementForTests()!.dispatchEvent(new Event('pause'));
    sendSpy.mockClear();
    useStore.getState().focus('session-1');
    expect(sendSpy).not.toHaveBeenCalled(); // already pinned to session-1; nothing changed

    // Now the engine is genuinely torn down (e.g. the chat closed) — a
    // hidden document with nothing playing/armed must not keep pre-rendering
    // pinned forever.
    setEnginePlaylist('session-1', []);
    useStore.getState().focus('session-1');
    expect(sendSpy).toHaveBeenLastCalledWith({ t: 'set_audio_focus', sessionId: 'session-1', focused: false });
  });

  it('still uses the plain visible/chat-pane rule when not hidden', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle', controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.setState({ order: ['session-1'], pane: 'chat', focusedId: null });

    // Prime to a known (null) baseline first — see note in the previous test.
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });
    useStore.getState().focus('session-1');

    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'visible' });

    useStore.getState().focus('session-1');

    expect(sendSpy).toHaveBeenLastCalledWith({ t: 'set_audio_focus', sessionId: 'session-1', focused: true });
  });
});

describe('pending spawns', () => {
  const spec = { agent: 'claude', adapter: 'acp' as const, workspace: { kind: 'worktree' as const, repo: '/repo/demo' } };
  function sentSpawnCorr(sendSpy: { mock: { calls: unknown[][] } }): string {
    const msg = sendSpy.mock.calls.map((c: unknown[]) => c[0] as { t: string; corrId?: string }).find((m: { t: string }) => m.t === 'spawn_agent');
    return msg!.corrId!;
  }

  it('shows progress, then focuses the new session when the user is still watching', async () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const done = useStore.getState().spawn(spec);
    const corrId = sentSpawnCorr(sendSpy);
    expect(useStore.getState().focusedSpawnId).toBe(corrId);
    expect(useStore.getState().pendingSpawns[0]).toMatchObject({ label: 'claude · demo', error: null });

    __testApplyServerMsg({ t: 'spawn_progress', corrId, phase: 'Launching ACP adapter process…' });
    expect(useStore.getState().pendingSpawns[0].phase).toBe('Launching ACP adapter process…');
    // A summary refresh mid-spawn must not steal focus from the progress view.
    __testApplyServerMsg({ t: 'agents', agents: [summary()] });
    expect(useStore.getState().focusedId).toBeNull();

    __testApplyServerMsg({ t: 'ack', corrId, sessionId: 'new-1' });
    await done;
    expect(useStore.getState()).toMatchObject({ focusedId: 'new-1', focusedSpawnId: null, pendingSpawns: [] });
    sendSpy.mockRestore();
  });

  it('fails a spawn whose socket died before the daemon acked it', async () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const done = useStore.getState().spawn(spec);
    const corrId = sentSpawnCorr(sendSpy);
    const client = sendSpy.mock.contexts[0] as unknown as { opts: { onState: (s: string) => void } };
    client.opts.onState('reconnecting');
    expect((await done).error).toMatch(/Connection lost/);
    expect(useStore.getState().pendingSpawns).toMatchObject([{ corrId, error: expect.stringMatching(/Connection lost/) }]);
    useStore.getState().dismissPendingSpawn(corrId);
    sendSpy.mockRestore();
  });

  it('keeps a spawn queued while offline pending across the reconnect', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => false);
    void useStore.getState().spawn(spec);
    const corrId = sentSpawnCorr(sendSpy);
    const client = sendSpy.mock.contexts[0] as unknown as { opts: { onState: (s: string) => void } };
    client.opts.onState('reconnecting');
    expect(useStore.getState().pendingSpawns).toMatchObject([{ corrId, error: null }]);
    useStore.getState().dismissPendingSpawn(corrId);
    sendSpy.mockRestore();
  });

  it('keeps a failed spawn in the rail after the user moved elsewhere', async () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    __testApplyServerMsg({ t: 'agents', agents: [summary()] });
    const done = useStore.getState().spawn(spec);
    const corrId = sentSpawnCorr(sendSpy);
    useStore.getState().focus('session-1');
    expect(useStore.getState().focusedSpawnId).toBeNull();

    __testApplyServerMsg({ t: 'ack', corrId, error: 'boom' });
    await done;
    expect(useStore.getState().focusedId).toBe('session-1');
    expect(useStore.getState().pendingSpawns).toMatchObject([{ corrId, error: 'boom' }]);

    useStore.getState().focusSpawn(corrId);
    expect(useStore.getState()).toMatchObject({ focusedId: null, focusedSpawnId: corrId });
    useStore.getState().dismissPendingSpawn(corrId);
    expect(useStore.getState()).toMatchObject({ pendingSpawns: [], focusedSpawnId: null });
    sendSpy.mockRestore();
  });
});

describe('spawn palette data', () => {
  const repo = (path: string) => ({ path, name: path.split('/').pop() ?? path, currentBranch: 'main', dirty: false, hasLiveAgent: false });
  const profile = (id: string) => ({ id, name: id, autoNamed: false, agent: 'claude', harness: '', model: '', effort: '', permission: '', snapshotId: '', createdAt: 1, lastUsedAt: 1 });
  const sentOf = (spy: { mock: { calls: unknown[][] } }, t: string) =>
    spy.mock.calls.map((c) => c[0] as { t: string; corrId?: string; hostId?: string; all?: boolean }).filter((m) => m.t === t);

  it('tracks a host repo scan from loading through refreshing to ready', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshHostDirs('worker-1');
    expect(useStore.getState().dirsStatusByHost['worker-1']).toBe('loading');
    const [req] = sentOf(sendSpy, 'list_dirs');
    expect(req.hostId).toBe('worker-1');

    // A daemon answering from its cache while it rescans.
    __testApplyServerMsg({ t: 'dirs', corrId: req.corrId, dirs: [repo('/r/a')], refreshing: true, hostId: 'worker-1' });
    expect(useStore.getState().dirsStatusByHost['worker-1']).toBe('refreshing');
    // The rescan's broadcast (relayed by the parent with hostId).
    __testApplyServerMsg({ t: 'dirs', dirs: [repo('/r/a'), repo('/r/b')], hostId: 'worker-1' });
    expect(useStore.getState().dirsStatusByHost['worker-1']).toBe('ready');
    expect(useStore.getState().dirsByHost['worker-1']).toHaveLength(2);
    // Persisted for the next page load.
    expect(JSON.parse(localStorage.getItem('tandem.spawnCache.v1') ?? '{}').dirsByHost['worker-1']).toHaveLength(2);
    sendSpy.mockRestore();
  });

  it('reports a failed scan instead of an empty list', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshHostDirs('worker-1');
    const [req] = sentOf(sendSpy, 'list_dirs');
    __testApplyServerMsg({ t: 'ack', corrId: req.corrId, error: 'route to "worker-1" is offline' });
    expect(useStore.getState().dirsStatusByHost['worker-1']).toBe('error');
    expect(useStore.getState().dirsErrorByHost['worker-1']).toContain('offline');
    sendSpy.mockRestore();
  });

  it('fails a remote spawn options request the relay answered with an error ack', async () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    const pending = useStore.getState().getSpawnOptions('omp', '/r/a', undefined, 'worker-1');
    const [req] = sentOf(sendSpy, 'get_spawn_options');
    expect(req.hostId).toBe('worker-1');
    __testApplyServerMsg({ t: 'ack', corrId: req.corrId, error: 'context deadline exceeded' });
    await expect(pending).rejects.toThrow('context deadline exceeded');
    sendSpy.mockRestore();
  });

  it('caches batch profiles per host and applies broadcasts', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshProfiles('worker-1');
    const [req] = sentOf(sendSpy, 'list_profiles');
    expect(req).toMatchObject({ all: true, hostId: 'worker-1' });
    __testApplyServerMsg({ t: 'profiles', corrId: req.corrId, hostId: 'worker-1', profiles: [profile('p1')], recentByProject: { '/r/a': ['p1'] } });
    expect(useStore.getState().profilesByHost['worker-1'].recentByProject['/r/a']).toEqual(['p1']);

    // A spawn elsewhere: the host broadcasts a fresh snapshot.
    __testApplyServerMsg({ t: 'profiles', hostId: 'worker-1', profiles: [profile('p1'), profile('p2')], recentByProject: { '/r/a': ['p2', 'p1'] } });
    expect(useStore.getState().profilesByHost['worker-1'].recentByProject['/r/a']).toEqual(['p2', 'p1']);
    // The local host's cache is untouched by a remote host's broadcast.
    expect(useStore.getState().profilesByHost[LOCAL_HOST_ID]).toBeUndefined();
    sendSpy.mockRestore();
  });

  it('marks a host whose daemon ignores the batch flag as legacy', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.getState().refreshProfiles('old-host');
    const [req] = sentOf(sendSpy, 'list_profiles');
    __testApplyServerMsg({ t: 'profiles', corrId: req.corrId, hostId: 'old-host', profiles: [profile('p1')], recent: [], project: '' });
    expect(useStore.getState().profilesByHost['old-host'].legacy).toBe(true);
    // Legacy markers are never persisted: the host may be upgraded.
    expect(JSON.parse(localStorage.getItem('tandem.spawnCache.v1') ?? '{}').profilesByHost?.['old-host']).toBeUndefined();
    sendSpy.mockRestore();
  });
});

describe('agent messaging projections', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    useStore.setState({ agentLinks: {}, messagingPausedByHost: {} });
  });

  it('carries waitingOn and openAsks from the agent summary', () => {
    const waitingOn = [{ requestId: 'req_1', to: { host: 'n', agent: 'a', name: 'peer' }, since: '2026-01-01T00:00:00Z', deadline: '2026-01-01T00:30:00Z' }];
    __testApplyServerMsg({ t: 'agents', agents: [summary({ waitingOn, openAsks: 2 })] });
    expect(useStore.getState().sessions['session-1']).toMatchObject({ waitingOn, openAsks: 2 });
    __testApplyServerMsg({ t: 'agents', agents: [summary()] });
    expect(useStore.getState().sessions['session-1']).toMatchObject({ waitingOn: [], openAsks: 0 });
  });

  it('stores agent_links per session and tracks messaging_state per host', () => {
    __testApplyServerMsg({ t: 'agent_links', sessionId: 'fed~b~s1', hostId: 'b', links: [], listed: false, card: 'hello' });
    expect(useStore.getState().agentLinks['fed~b~s1']).toEqual({ links: [], listed: false, card: 'hello' });

    __testApplyServerMsg({ t: 'messaging_state', paused: true });
    __testApplyServerMsg({ t: 'messaging_state', hostId: 'b', paused: false });
    expect(useStore.getState().messagingPausedByHost).toEqual({ [LOCAL_HOST_ID]: true, b: false });
  });

  it('reads the kill-switch state of each newly readable host', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    __testApplyServerMsg({ t: 'hosts', hosts: [{ id: 'b', name: 'Builder', status: 'connected', access: 'view' }, { id: 'c', status: 'offline' }, { id: 'd', status: 'connected', access: 'none' }] });
    const asked = sendSpy.mock.calls.map(([m]) => m).filter((m) => m.t === 'get_messaging_state');
    expect(asked).toEqual([{ t: 'get_messaging_state', hostId: 'b' }]);
  });

  it('pauses messaging only on hosts with operate access and drives the palette entries', async () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    __testApplyServerMsg({ t: 'hosts', hosts: [
      { id: 'op', status: 'connected', access: 'operate' },
      { id: 'ro', status: 'connected', access: 'message' },
      { id: 'down', status: 'offline', access: 'admin' },
    ] });
    sendSpy.mockClear();

    const pause = buildCommands().find((c) => c.id === 'messaging.pause')!;
    const resume = buildCommands().find((c) => c.id === 'messaging.resume')!;
    expect(pause.enabled!()).toBe(true);
    expect(resume.enabled!()).toBe(false);

    pause.run();
    const commands = sendSpy.mock.calls.map(([m]) => m).filter((m) => m.t === 'set_messaging_paused');
    expect(commands).toEqual([
      { t: 'set_messaging_paused', paused: true, corrId: expect.any(String) },
      { t: 'set_messaging_paused', paused: true, hostId: 'op', corrId: expect.any(String) },
    ]);
    for (const m of commands) __testApplyServerMsg({ t: 'ack', corrId: m.corrId });
    await Promise.resolve();
    expect(useStore.getState().messagingPausedByHost).toEqual({ [LOCAL_HOST_ID]: true, op: true });
    expect(pause.enabled!()).toBe(false);
    expect(resume.enabled!()).toBe(true);
  });
});

describe('light background subscriptions', () => {
  const snapshot = (sessionId: string, partial: boolean) => ({
    t: 'snapshot' as const, sessionId, seq: 40, status: 'idle' as const, controlMode: 'transcript' as const, pendingApprovals: [], queuedPrompts: [],
    transcript: [{ seq: 40, event: { kind: 'message_chunk' as const, text: 'latest' } }],
    ...(partial ? { partial: true } : {}),
  });

  it('subscribes background sessions light and loads full history on focus', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.setState({ focusedId: 'a' });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'a' }), summary({ id: 'b' })] });
    const subscribes = () => sendSpy.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'subscribe');
    expect(subscribes()).toEqual([
      expect.not.objectContaining({ sessionId: 'a', transcriptTail: expect.anything() }),
      expect.objectContaining({ sessionId: 'b', transcriptTail: 30, stateSnapshot: true }),
    ]);

    __testApplyServerMsg(snapshot('b', true));
    expect(useStore.getState().sessions.b.historyPartial).toBe(true);
    expect(useStore.getState().sessions.b.historyLoaded).toBe(false);
    sendSpy.mockClear();

    useStore.getState().focus('b');
    expect(subscribes()).toEqual([expect.objectContaining({ sessionId: 'b', sinceSeq: 0 })]);
    expect(subscribes()[0]).not.toHaveProperty('transcriptTail');
    expect(subscribes()[0]).not.toHaveProperty('stateSnapshot');
    // A second focus while the full snapshot is in flight does not re-request it.
    useStore.getState().focus('a');
    useStore.getState().focus('b');
    expect(subscribes().filter((msg) => msg.t === 'subscribe' && msg.sessionId === 'b')).toHaveLength(1);

    __testApplyServerMsg(snapshot('b', false));
    expect(useStore.getState().sessions.b.historyPartial).toBe(false);
    expect(useStore.getState().sessions.b.historyLoaded).toBe(true);
    sendSpy.mockRestore();
  });

  it('loads a background session in full on request without focusing it', () => {
    const sendSpy = vi.spyOn(WsClient.prototype, 'send').mockImplementation(() => true);
    useStore.setState({ focusedId: 'a' });
    __testApplyServerMsg({ t: 'agents', agents: [summary({ id: 'a' }), summary({ id: 'b' })] });
    __testApplyServerMsg(snapshot('b', true));
    sendSpy.mockClear();

    useStore.getState().loadHistory('b');
    const subscribes = sendSpy.mock.calls.map(([msg]) => msg).filter((msg) => msg.t === 'subscribe');
    expect(subscribes).toEqual([expect.objectContaining({ sessionId: 'b', sinceSeq: 0 })]);
    expect(subscribes[0]).not.toHaveProperty('stateSnapshot');
    expect(useStore.getState().focusedId).toBe('a');
    sendSpy.mockRestore();
  });
});

describe('manual unread reminders', () => {
  it('adds only a badge and clears it when focused', () => {
    __testApplyServerMsg({
      t: 'snapshot', sessionId: 'session-1', seq: 0, transcript: [], status: 'idle',
      controlMode: 'transcript', pendingApprovals: [], queuedPrompts: [],
    });
    useStore.getState().markAgentUnread('session-1');
    useStore.getState().markAgentUnread('session-1');
    expect(agentBadge(useStore.getState().sessions['session-1'])).toEqual({ count: 1, severity: 'success' });
    expect(useStore.getState().sessions['session-1'].turnNotifications).toEqual([]);
    expect(notificationsSummary(useStore.getState()).total).toBe(0);
    useStore.getState().focus('session-1');
    expect(agentBadge(useStore.getState().sessions['session-1']).count).toBe(0);
  });
});

describe('sessionPaddlers', () => {
  it('maps local and federated sessions to their host paddler, keeping hosts apart', () => {
    __testApplyServerMsg({ t: 'agents', agents: [
      summary({ id: 's1' }),
      summary({ id: 's2' }),
      summary({ id: 'fed~host~s1', hostId: 'host' }),
      summary({ id: 'fed~host~s3', hostId: 'host' }),
    ] });
    const paddler = (slug: string, sessionIds: string[], primarySessionId?: string, status: 'active' | 'archived' = 'active') => ({
      slug, name: slug, status, home: '', homeRepo: '', ref: '', workspaces: [], sessionPolicy: 'per-thread' as const,
      sessionIds, primarySessionId, linkCount: 0, memoryBytes: 0, memoryLimit: 0, createdAt: '',
    });
    const map = sessionPaddlers(useStore.getState().sessions, {
      [LOCAL_HOST_ID]: { paddlers: [paddler('dev', ['s1', 's2'], 's1')], available: [], proposals: [] },
      host: { paddlers: [paddler('ops', ['s1']), paddler('old', ['s3'], undefined, 'archived')], available: [], proposals: [] },
    });
    expect(map.get('s1')).toMatchObject({ key: paddlerKey(LOCAL_HOST_ID, 'dev'), name: 'dev', primary: true });
    expect(map.get('s2')).toMatchObject({ key: paddlerKey(LOCAL_HOST_ID, 'dev'), name: 'dev', primary: false });
    expect(map.get('fed~host~s1')).toMatchObject({ key: paddlerKey('host', 'ops'), name: 'ops', primary: false });
    expect(map.has('fed~host~s3')).toBe(false);
    // Sessions of one paddler share its ring color; different paddlers differ.
    expect(map.get('s2')!.color).toBe(map.get('s1')!.color);
    expect(map.get('fed~host~s1')!.color).not.toBe(map.get('s1')!.color);
  });
});
