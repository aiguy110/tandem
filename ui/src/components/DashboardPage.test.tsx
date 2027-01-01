import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from 'vitest';
import { dashboardSessionOrigin, parseDashboardRoute } from '../artifacts';
import { __testApplyServerMsg, useStore } from '../store';
import type { ArtifactRevisionInfo, ClientMsg, SessionSummary } from '../wire';
import { clearToken, WsClient } from '../ws/client';
import { DashboardPage } from './DashboardPage';

const initialState = useStore.getState();
const protocol = 'dashboard/v1';
const html = '<!-- authored --><!doctype html><script>/* authored script */</script>';
const slug = 'releases';
let requests: Extract<ClientMsg, { t: 'dashboard_read' }>[];
let writes: Extract<ClientMsg, { t: 'dashboard_write' }>[];

beforeEach(() => {
  history.replaceState(null, '', '#/dashboard/releases');
  useStore.setState({ conn: 'connected' });
  requests = [];
  writes = [];
  vi.spyOn(WsClient.prototype, 'send').mockImplementation((message) => {
    if (message.t === 'dashboard_read') requests.push(message);
    if (message.t === 'dashboard_write') writes.push(message);
    return true;
  });
  vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(html));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  history.replaceState(null, '', '/');
  useStore.setState(initialState, true);
});

function revision(number: number): ArtifactRevisionInfo {
  return {
    artifactId: 'pinned', revision: `r${number}`, revisionNumber: number, title: `Release dashboard ${number}`,
    filename: 'dashboard.html', type: 'html' as const, mimeType: 'text/html', size: html.length, contentSha256: `sha${number}`, sessionId: `publisher-${number}`, createdAt: number,
  };
}

function reply(request: (typeof requests)[number], result: unknown) {
  return act(async () => { __testApplyServerMsg({ t: 'dashboard_read_result', corrId: request.corrId, result }); });
}

function mockPort() {
  const postMessage = vi.fn();
  const close = vi.fn();
  return { port: { postMessage, close } as unknown as MessagePort, postMessage, close };
}

function send(source: Window, data: Record<string, unknown>, port?: MessagePort, origin = 'null') {
  window.dispatchEvent(new MessageEvent('message', { source, origin, data, ports: port ? [port] : [] }));
}

async function frameFor(number: number) {
  const frame = await screen.findByTitle(`Release dashboard ${number}`) as HTMLIFrameElement;
  const doc = frame.srcdoc;
  const token = /const token="([0-9a-f-]{36})"/.exec(doc)?.[1];
  expect(token).toBeDefined();
  return { frame, doc, source: frame.contentWindow!, token: token! };
}

it('opens a direct link and authenticates the exact opaque dashboard frame and token', async () => {
  const route = parseDashboardRoute(location.hash)!;
  expect(route).toEqual({ slug });
  expect(parseDashboardRoute('#/artifact/session/id')).toBeNull();
  expect(parseDashboardRoute('#/dashboard/host/releases/old')).toBeNull();
  expect(parseDashboardRoute('#/dashboard/local/releases')).toBeNull();
  render(<><DashboardPage slug={route.slug} /><iframe title="Other artifact" /></>);
  expect(requests[0]).toEqual({ t: 'dashboard_read', op: 'view', slug, corrId: expect.any(String) });
  await reply(requests[0], revision(1));
  const { frame, source, doc, token } = await frameFor(1);
  expect(frame.getAttribute('sandbox')).not.toContain('allow-same-origin');
  expect(doc.startsWith('<!-- authored --><!doctype html><script>')).toBe(true);
  expect(doc.indexOf('tandemDashboardToken')).toBeLessThan(doc.indexOf('/* authored script */'));
  expect(vi.mocked(fetch)).toHaveBeenCalledWith('/api/agents/publisher-1/artifacts/pinned/r1', expect.anything());

  const otherFrame = screen.getByTitle('Other artifact') as HTMLIFrameElement;
  const denied = mockPort();
  const read = { tandem: protocol, token, op: 'list' };
  send(otherFrame.contentWindow!, read, denied.port);
  send(source, { ...read, token: 'wrong' }, denied.port);
  send(source, read, denied.port, 'https://example.test');
  send(source, read);
  expect(requests).toHaveLength(1);
  expect(denied.postMessage).not.toHaveBeenCalled();

  const accepted = mockPort();
  send(source, read, accepted.port);
  await reply(requests[1], { collections: [{ name: 'release-checklist' }] });
  expect(accepted.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: { collections: [{ name: 'release-checklist' }] } });

  fireEvent.click(screen.getByRole('button', { name: /Back/ }));
  expect(location.hash).toBe('');
});

it('opens a known dashboard-host session in the current app and preserves dashboard history', async () => {
  const route = { hostId: 'build-box', slug, params: 'session=s1' };
  const hash = '#/dashboard/build-box/releases?session=s1';
  history.replaceState(null, '', hash);
  const session = (id: string): SessionSummary => ({
    id, name: id, agent: 'pi', adapter: 'acp', status: 'idle',
    workspace: { kind: 'existing', repo: 'test', repoPath: '/w', cwd: '/w', branch: 'main' },
    pendingApprovals: 0, controlMode: 'transcript', canHandoff: false,
  });
  act(() => __testApplyServerMsg({ t: 'agents', agents: [session('s1'), session('fed~build-box~s1')] }));
  render(<DashboardPage {...route} />);
  await reply(requests[0], revision(11));
  const { source, token } = await frameFor(11);
  const open = { tandem: protocol, token, op: 'open_session' };
  const missing = mockPort();
  send(source, { ...open, sessionId: 'not/a/session' }, missing.port);
  expect(missing.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: expect.any(String) });
  expect(location.hash).toBe(hash);

  const denied = mockPort();
  send(source, { ...open, token: 'wrong', sessionId: 's1' }, denied.port);
  expect(denied.postMessage).not.toHaveBeenCalled();
  expect(location.hash).toBe(hash);

  const accepted = mockPort();
  act(() => send(source, { ...open, sessionId: 's1' }, accepted.port));
  expect(useStore.getState()).toMatchObject({ focusedId: 'fed~build-box~s1', pane: 'chat' });
  expect(dashboardSessionOrigin(location.hash)).toEqual({ ...route, sessionId: 'fed~build-box~s1' });
  expect(accepted.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: {} });

  history.replaceState(null, '', hash);
  const closed = mockPort();
  act(() => send(source, { ...open, sessionId: 'closed' }, closed.port));
  expect(location.hash).toBe('#/session/fed~build-box~closed');
  expect(closed.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: {} });
});

it('routes a remote paddler dashboard to its host and refreshes only on that host\'s changes', async () => {
  history.replaceState(null, '', '#/dashboard/build%20box/releases');
  const route = parseDashboardRoute(location.hash)!;
  expect(route).toEqual({ hostId: 'build box', slug });
  render(<DashboardPage hostId={route.hostId} slug={route.slug} />);
  expect(requests[0]).toEqual({ t: 'dashboard_read', op: 'view', slug, hostId: 'build box', corrId: expect.any(String) });
  await reply(requests[0], revision(1));
  const { source, token } = await frameFor(1);
  expect(vi.mocked(fetch)).toHaveBeenCalledWith('/api/agents/fed~build%20box~publisher-1/artifacts/pinned/r1', expect.anything());
  const watch = mockPort();
  send(source, { tandem: protocol, token, op: 'watch' }, watch.port);

  const read = mockPort();
  send(source, { tandem: protocol, token, op: 'list' }, read.port);
  expect(requests[1]).toEqual({ t: 'dashboard_read', corrId: expect.any(String), op: 'list', slug, hostId: 'build box', artifactId: 'pinned', revision: 'r1' });
  const tick = mockPort();
  send(source, { tandem: protocol, token, op: 'delete', collection: 'shopping', id: 'milk' }, tick.port);
  expect(writes).toEqual([{ t: 'dashboard_write', corrId: expect.any(String), op: 'delete', slug, hostId: 'build box', artifactId: 'pinned', revision: 'r1', collection: 'shopping', id: 'milk' }]);

  act(() => __testApplyServerMsg({ t: 'dashboard_changed' }));
  act(() => __testApplyServerMsg({ t: 'dashboard_changed', hostId: 'other' }));
  expect(requests).toHaveLength(2);
  expect(watch.postMessage).not.toHaveBeenCalled();
  act(() => __testApplyServerMsg({ t: 'dashboard_changed', hostId: 'build box' }));
  expect(requests[2]).toMatchObject({ op: 'view', hostId: 'build box' });
  await reply(requests[2], revision(1));
  expect(watch.postMessage).toHaveBeenCalledWith({ tandem: protocol, type: 'changed' });
});

it('gives the dashboard its link parameters, and later ones without reloading it', async () => {
  const query = 'changed=s%201&changed=s2&note=</script><b>';
  const route = parseDashboardRoute(`#/dashboard/build%20box/releases?${query}`)!;
  expect(route).toEqual({ hostId: 'build box', slug, params: query });
  expect(parseDashboardRoute('#/dashboard/releases?from=a/b')).toEqual({ slug, params: 'from=a/b' });
  expect(parseDashboardRoute('#/dashboard/releases?')).toEqual({ slug });
  expect(parseDashboardRoute('#/dashboard/?a=1')).toBeNull();

  history.replaceState(null, '', `#/dashboard/releases?${query}`);
  const page = render(<DashboardPage slug={slug} params={query} />);
  await reply(requests[0], revision(1));
  const { frame, source, doc, token } = await frameFor(1);
  const script = new DOMParser().parseFromString(doc, 'text/html').querySelector('script')!.textContent!;
  const framed: { tandemDashboardParams?: string } = {};
  new Function('window', 'addEventListener', script)(framed, () => {});
  expect(framed.tandemDashboardParams).toBe(query);

  // A link followed before the page watches is delivered once it does.
  page.rerender(<DashboardPage slug={slug} params="changed=s3" />);
  const watch = mockPort();
  send(source, { tandem: protocol, token, op: 'watch' }, watch.port);
  expect(watch.postMessage).toHaveBeenCalledExactlyOnceWith({ tandem: protocol, type: 'params', params: 'changed=s3' });
  page.rerender(<DashboardPage slug={slug} />);
  expect(watch.postMessage).toHaveBeenLastCalledWith({ tandem: protocol, type: 'params', params: '' });
  expect(watch.postMessage).toHaveBeenCalledTimes(2);
  expect(screen.getByTitle('Release dashboard 1')).toBe(frame);
  expect(frame.srcdoc).toBe(doc);
});

it('tells every watcher of the page about changes, and catches up on those missed while hidden', async () => {
  const page = render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(1));
  const { source, token } = await frameFor(1);
  const watches = [mockPort(), mockPort()];
  for (const { port } of watches) send(source, { tandem: protocol, token, op: 'watch' }, port);
  send(source, { tandem: protocol, token, op: 'asks' }, mockPort().port);
  const card = { id: 'attention:s1', kind: 'request_attention', subject: 's1', title: 'Look', severity: 'attention', blocking: true, raisedAt: 7, details: { body: 'full' } };

  history.replaceState(null, '', '#/session/s1');
  page.rerender(<DashboardPage slug={slug} active={false} />);
  act(() => __testApplyServerMsg({ t: 'attention_feed', items: [card] as never }));
  for (const watch of watches) expect(watch.postMessage).not.toHaveBeenCalled();

  history.replaceState(null, '', '#/dashboard/releases');
  page.rerender(<DashboardPage slug={slug} />);
  for (const watch of watches) {
    expect(watch.postMessage.mock.calls).toEqual([[{ tandem: protocol, type: 'changed' }], [{ tandem: protocol, type: 'asks' }]]);
    expect(watch.close).not.toHaveBeenCalled();
  }
});

it('forwards only allowlisted read arguments under the pinned reader, not a frame-supplied identity', async () => {
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(2));
  const { source, token } = await frameFor(2);
  const blocked = mockPort();
  send(source, { tandem: protocol, token, op: 'configure', collection: 'checks', private: false }, blocked.port);
  expect(requests).toHaveLength(1);
  expect(blocked.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Invalid dashboard read' });

  const query = mockPort();
  const where = { status: 'open' };
  send(source, {
    tandem: protocol, token, op: 'query', paddler: 'shared-owner', collection: 'checks',
    where, orderBy: '-priority', limit: 10, cursor: 'page-2',
    slug: 'other-reader', artifactId: 'other-artifact', revision: 'other-rev', hostId: 'remote',
    corrId: 'spoofed', data: { shouldNotCross: true },
  }, query.port);
  expect(requests[1]).toEqual({
    t: 'dashboard_read', corrId: expect.not.stringMatching(/^spoofed$/), op: 'query', slug, artifactId: 'pinned', revision: 'r2',
    paddler: 'shared-owner', collection: 'checks', where, orderBy: '-priority', limit: 10, cursor: 'page-2',
  });
  await act(async () => { __testApplyServerMsg({ t: 'dashboard_read_result', corrId: requests[1].corrId, error: 'collection not found' }); });
  expect(query.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'collection not found' });
});

it('forwards own-collection writes under the pinned dashboard and answers despite their change notification', async () => {
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(5));
  const { source, token } = await frameFor(5);
  for (const invalid of [
    { op: 'patch', paddler: 'other', collection: 'shopping', id: 'milk', merge: { status: 'got' } },
    { op: 'patch', collection: 'shopping', id: 'milk', merge: ['got'] },
    { op: 'put', collection: 'shopping', data: { note: 'x'.repeat(70_000) } },
    { op: 'delete', collection: 'shopping', id: 'milk', ifRevision: -1 },
  ]) {
    const refused = mockPort();
    send(source, { tandem: protocol, token, ...invalid }, refused.port);
    expect(refused.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Invalid dashboard write' });
  }
  expect(writes).toEqual([]);

  const tick = mockPort();
  send(source, {
    tandem: protocol, token, op: 'patch', collection: 'shopping', id: 'milk', merge: { status: 'got' }, ifRevision: 3,
    slug: 'other', artifactId: 'other', revision: 'other', hostId: 'remote', corrId: 'spoofed', data: { ignored: true },
  }, tick.port);
  expect(writes).toEqual([{
    t: 'dashboard_write', corrId: expect.not.stringMatching(/^spoofed$/), op: 'patch', slug, artifactId: 'pinned', revision: 'r5',
    collection: 'shopping', id: 'milk', merge: { status: 'got' }, ifRevision: 3,
  }]);
  act(() => __testApplyServerMsg({ t: 'dashboard_changed' }));
  const result = { doc: { id: 'milk', revision: 4 } };
  await act(async () => { __testApplyServerMsg({ t: 'dashboard_write_result', corrId: writes[0].corrId, result }); });
  expect(tick.postMessage).toHaveBeenCalledWith({ tandem: protocol, result });
  expect(tick.close).toHaveBeenCalledOnce();
});

it('notifies the existing watch on collection changes and revokes the old frame on a new revision', async () => {
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(3));
  const current = await frameFor(3);
  const watch = mockPort();
  send(current.source, { tandem: protocol, token: current.token, op: 'watch' }, watch.port);

  act(() => __testApplyServerMsg({ t: 'dashboard_changed' }));
  await reply(requests[1], revision(3));
  expect(screen.getByTitle('Release dashboard 3')).toBe(current.frame);
  expect(watch.postMessage.mock.calls).toEqual([[{ tandem: protocol, type: 'changed' }]]);

  const pending = mockPort();
  send(current.source, { tandem: protocol, token: current.token, op: 'get', collection: 'checks', id: 'private' }, pending.port);
  act(() => __testApplyServerMsg({ t: 'dashboard_changed' }));
  await reply(requests[3], revision(4));
  const next = await frameFor(4);
  expect(next.frame).not.toBe(current.frame);
  expect(next.token).not.toBe(current.token);
  expect(watch.close).toHaveBeenCalledOnce();
  expect(pending.close).toHaveBeenCalledOnce();

  await reply(requests[2], { doc: { data: { private: true } } });
  expect(pending.postMessage).not.toHaveBeenCalled();
  send(next.source, { tandem: protocol, token: current.token, op: 'list' }, pending.port);
  expect(requests).toHaveLength(4);
});

it('bounds pending reads and closes the watch and outstanding ports when the document navigates', async () => {
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(5));
  const { source, token } = await frameFor(5);
  const watch = mockPort();
  send(source, { tandem: protocol, token, op: 'watch' }, watch.port);
  const reads = Array.from({ length: 8 }, () => mockPort());
  for (const read of reads) send(source, { tandem: protocol, token, op: 'list' }, read.port);
  const extra = mockPort();
  send(source, { tandem: protocol, token, op: 'list' }, extra.port);
  expect(requests).toHaveLength(9);
  expect(extra.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Too many dashboard requests in progress' });

  send(source, { tandem: protocol, token, type: 'unloaded' });
  send(source, { tandem: protocol, token, op: 'list' }, extra.port);
  await reply(requests[1], { collections: [] });
  expect(requests).toHaveLength(9);
  expect(watch.close).toHaveBeenCalledOnce();
  for (const read of reads) {
    expect(read.close).toHaveBeenCalledOnce();
    expect(read.postMessage).not.toHaveBeenCalled();
  }
});

function mockModal() {
  // JSDOM lacks the native dialog top layer; Chrome smoke covers it.
  const previous = Object.getOwnPropertyDescriptor(HTMLDialogElement.prototype, 'showModal');
  Object.defineProperty(HTMLDialogElement.prototype, 'showModal', {
    configurable: true, value(this: HTMLDialogElement) { this.open = true; },
  });
  onTestFinished(() => {
    if (previous) Object.defineProperty(HTMLDialogElement.prototype, 'showModal', previous);
    else Reflect.deleteProperty(HTMLDialogElement.prototype, 'showModal');
  });
}

function captureSpawns() {
  const spawns: Extract<ClientMsg, { t: 'dashboard_spawn' }>[] = [];
  vi.mocked(WsClient.prototype.send).mockImplementation((message) => {
    if (message.t === 'dashboard_read') requests.push(message);
    if (message.t === 'dashboard_spawn') spawns.push(message);
    return true;
  });
  return spawns;
}

it('starts only after confirmation, reports real milestones, and stays on the dashboard by default', async () => {
  mockModal();
  const spawns = captureSpawns();
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(6));
  const { source, token } = await frameFor(6);

  for (const args of [{ prompt: '   ' }, { prompt: 'é'.repeat(16_385) }, { prompt: 'Fix', title: 'x'.repeat(201) }, { prompt: 'Fix', autoOpen: 'yes' }]) {
    const invalid = mockPort();
    send(source, { tandem: protocol, token, op: 'spawn', ...args }, invalid.port);
    expect(invalid.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Invalid dashboard session request' });
  }

  const cancelled = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'Fix TND-1', title: 'TND-1' }, cancelled.port);
  const second = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'Another' }, second.port);
  expect(second.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Another request is awaiting confirmation' });
  await screen.findByRole('dialog', { name: /Start a session/ });
  expect(screen.getByRole('textbox', { name: /Session name/ })).toHaveProperty('value', 'tnd-1');
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(cancelled.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'cancelled' });
  expect(spawns).toHaveLength(0);
  expect(location.hash).toBe('#/dashboard/releases');

  const started = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'é'.repeat(16_384), title: 'x'.repeat(200), slug: 'other', revision: 'r1' }, started.port);
  const prompt = await screen.findByRole('textbox', { name: 'Prompt' });
  expect(screen.getByRole('textbox', { name: /Session name/ })).toHaveProperty('value', 'x'.repeat(80));
  fireEvent.change(prompt, { target: { value: 'Fix TND-2 carefully' } });
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));
  expect(spawns).toEqual([{ t: 'dashboard_spawn', corrId: expect.any(String), slug, artifactId: 'pinned', revision: 'r6', text: 'Fix TND-2 carefully', name: 'x'.repeat(80) }]);
  expect(started.postMessage).not.toHaveBeenCalled();
  for (const [phase, label] of [
    ['creating_session', 'Creating session'], ['submitting_prompt', 'Submitting prompt'], ['prompt_queued', 'Prompt queued'],
  ] as const) {
    act(() => __testApplyServerMsg({ t: 'dashboard_spawn_progress', corrId: 'other', phase, elapsedMs: 0, launch: 'cold' }));
    expect(screen.getByRole('status').textContent).not.toBe(label);
    act(() => __testApplyServerMsg({ t: 'dashboard_spawn_progress', corrId: spawns[0].corrId, phase, elapsedMs: 0, launch: 'cold' }));
    expect(screen.getByRole('status').textContent).toBe(label);
  }
  await act(async () => { __testApplyServerMsg({ t: 'ack', corrId: spawns[0].corrId, sessionId: 's-new', ref: '@session:host/s-new' }); });
  expect(started.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: { sessionId: 's-new', ref: '@session:host/s-new' } });
  expect(started.close).toHaveBeenCalledOnce();
  expect(screen.getByRole('status').textContent).toBe('Prompt queued');
  expect(location.hash).toBe('#/dashboard/releases');
  fireEvent.click(screen.getByRole('button', { name: 'Open session' }));
  expect(useStore.getState().focusedId).toBe('s-new');
  expect(dashboardSessionOrigin(location.hash)).toEqual({ slug, sessionId: 's-new' });
});

it('retains both edits on definite failure, requires another Start, and auto-opens only on success', async () => {
  mockModal();
  const spawns = captureSpawns();
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(7));
  const { source, token } = await frameFor(7);
  const port = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'Review X', title: 'Réview: X / Today!', autoOpen: true }, port.port);
  const prompt = await screen.findByRole('textbox', { name: 'Prompt' });
  const name = screen.getByRole('textbox', { name: /Session name/ });
  expect(name).toHaveProperty('value', 'review-x-today');
  fireEvent.change(prompt, { target: { value: 'Review X with evidence' } });
  fireEvent.change(name, { target: { value: 'review-x' } });
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));
  await act(async () => { __testApplyServerMsg({ t: 'ack', corrId: spawns[0].corrId, error: 'Spawn unavailable' }); });

  expect(screen.getByRole('alert').textContent).toBe('Spawn unavailable');
  expect(prompt).toHaveProperty('value', 'Review X with evidence');
  expect(name).toHaveProperty('value', 'review-x');
  expect(location.hash).toBe('#/dashboard/releases');
  expect(port.postMessage).not.toHaveBeenCalled();
  expect(spawns).toHaveLength(1);
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));
  expect(spawns[1]).toEqual({ ...spawns[0], corrId: expect.not.stringMatching(`^${spawns[0].corrId}$`) });
  await act(async () => { __testApplyServerMsg({ t: 'ack', corrId: spawns[1].corrId, sessionId: 'review', ref: '@session:host/review' }); });
  expect(port.postMessage).toHaveBeenCalledExactlyOnceWith({ tandem: protocol, result: { sessionId: 'review', ref: '@session:host/review' } });
  expect(history.state.tandemDashboardSession).toEqual({ slug, sessionId: 'review' });
  expect(useStore.getState().focusedId).toBe('review');
});

it('does not offer retry when rollback was unconfirmed', async () => {
  mockModal();
  const spawns = captureSpawns();
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(8));
  const { source, token } = await frameFor(8);
  const port = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'Review X', autoOpen: true }, port.port);
  await screen.findByRole('textbox', { name: 'Prompt' });
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));
  const error = 'Check the session list before starting another.';
  await act(async () => {
    __testApplyServerMsg({ t: 'ack', corrId: spawns[0].corrId, error, state: 'dashboard_spawn_uncertain' });
  });
  expect(screen.getByRole('alert').textContent).toBe(error);
  expect(screen.queryByRole('button', { name: 'Start' })).toBeNull();
  expect(port.postMessage).toHaveBeenCalledExactlyOnceWith({ tandem: protocol, error });
  expect(location.hash).toBe('#/dashboard/releases');
  fireEvent.click(screen.getByRole('button', { name: 'Done' }));
  expect(spawns).toHaveLength(1);
});

it('keeps the edited prompt visible but cannot retry after the connection drops in flight', async () => {
  mockModal();
  const sockets: TestSocket[] = [];
  class TestSocket {
    static OPEN = 1;
    readyState = TestSocket.OPEN;
    onclose?: (event: { code: number }) => void;
    constructor() { sockets.push(this); }
  }
  vi.stubGlobal('WebSocket', TestSocket);
  onTestFinished(() => {
    vi.unstubAllGlobals();
    clearToken();
  });
  useStore.getState().submitToken('dashboard-test');
  useStore.setState({ conn: 'connected' });
  const spawns = captureSpawns();
  render(<DashboardPage slug={slug} />);
  await reply(requests[0], revision(9));
  const { source, token } = await frameFor(9);
  const port = mockPort();
  send(source, { tandem: protocol, token, op: 'spawn', prompt: 'Review X', autoOpen: true }, port.port);
  const prompt = await screen.findByRole('textbox', { name: 'Prompt' });
  fireEvent.change(prompt, { target: { value: 'My edited prompt' } });
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));
  vi.useFakeTimers();
  try {
    await act(async () => { sockets[0].onclose?.({ code: 1006 }); });
    expect(screen.getByRole('alert').textContent).toMatch(/Connection lost.*Check the session list/);
    expect(prompt).toHaveProperty('value', 'My edited prompt');
    expect(port.close).toHaveBeenCalledOnce();
    expect(screen.queryByRole('button', { name: 'Start' })).toBeNull();
    expect(location.hash).toBe('#/dashboard/releases');
    expect(spawns).toHaveLength(1);
  } finally {
    vi.clearAllTimers();
    vi.useRealTimers();
  }
});

it('lists only its own host\'s requests and leaves the answers to Tandem\'s dialog', async () => {
  mockModal();
  history.replaceState(null, '', '#/dashboard/build-box/releases');
  const sent: ClientMsg[] = [];
  vi.mocked(WsClient.prototype.send).mockImplementation((message) => {
    if (message.t === 'dashboard_read') requests.push(message);
    else sent.push(message);
    return true;
  });
  const form = (message: string) => ({
    id: 'fed~build-box~elicitation:s1:q', kind: 'elicitation', subject: 'fed~build-box~s1', hostId: 'build-box', title: 'Release?',
    severity: 'attention', blocking: true, raisedAt: 5,
    details: { reqId: 'q', toolCallId: 'q', title: message, options: [], elicitation: { server: 'deploys', message, fields: [
      { name: 'go', type: 'choice', required: true, choices: [{ value: 'y', label: 'Yes' }, { value: 'n', label: 'No' }] },
    ] } },
  }) as const;
  const card = {
    id: 'fed~build-box~attention:s1', kind: 'request_attention', subject: 'fed~build-box~s1', hostId: 'build-box', title: 'Look',
    message: 'short', severity: 'attention', blocking: true, raisedAt: 7, details: { body: 'full' },
  } as const;
  const permission = {
    id: 'fed~build-box~permission:s1:r1', kind: 'permission', subject: 'fed~build-box~s1', hostId: 'build-box', title: 'Permission request',
    severity: 'attention', blocking: true, raisedAt: 6,
    details: { reqId: 'r1', toolCallId: 't', title: 'Run rm -rf build', options: [{ optionId: 'yes', name: 'Allow once' }, { optionId: 'no', name: 'Deny' }] },
  } as const;
  const local = { ...form('Local?'), id: 'elicitation:s1:q', subject: 's1', hostId: undefined };
  const later = { ...form('Later?'), id: 'fed~build-box~elicitation:s1:later', hiddenUntil: 99 };
  const feed = (...items: object[]) => act(() => __testApplyServerMsg({ t: 'attention_feed', items: items as never }));
  feed(local, later, form('Go?'), permission, card);
  render(<DashboardPage hostId="build-box" slug={slug} />);
  await reply(requests[0], revision(12));
  const { source, token } = await frameFor(12);
  const ask = (data: object) => {
    const port = mockPort();
    act(() => send(source, { tandem: protocol, token, ...data }, port.port));
    return port;
  };
  const watch = ask({ op: 'watch' });
  const turn = { id: 'fed~build-box~turn_complete:s2', kind: 'turn_complete', subject: 'fed~build-box~s2', hostId: 'build-box', title: 'Turn complete',
    severity: 'success', blocking: false, raisedAt: 4, details: { seq: 1, handled: { by: { kind: 'script', id: 'r', name: 'overview' }, reason: 'x', at: 1 } } } as const;
  feed(local, form('Go?'), permission, card, turn, { ...turn, id: 'turn_complete:s3', subject: 's3', hostId: undefined });
  expect(watch.postMessage).not.toHaveBeenCalled();
  expect(ask({ op: 'asks' }).postMessage).toHaveBeenCalledWith({ tandem: protocol, result: { asks: [
    { id: form('').id, kind: 'form', version: 1, sessionId: 's1', sessionName: '', title: 'deploys asks for your input', message: 'Go?', raisedAt: 5 },
    { id: permission.id, kind: 'permission', version: 1, sessionId: 's1', sessionName: '', title: 'Run rm -rf build', raisedAt: 6 },
    { id: card.id, kind: 'attention', version: 1, sessionId: 's1', sessionName: '', title: 'Look', message: 'full', raisedAt: 7 },
  ], openTurns: ['s2'] } });

  feed(form('Delete it?'), permission);
  expect(watch.postMessage).toHaveBeenCalledExactlyOnceWith({ tandem: protocol, type: 'asks' });
  expect(ask({ op: 'respond_permission', id: form('').id }).postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'This request was already answered' });
  const accepted = ask({ op: 'respond_form', id: form('').id, content: { go: 'n' } });
  const yes = screen.getByRole('button', { name: 'Yes' });
  expect(yes.closest('dialog')!.textContent).toContain('Delete it?');
  fireEvent.click(yes);
  expect(sent).toEqual([]);
  await waitFor(() => expect(yes.closest('fieldset')!.disabled).toBe(false));
  fireEvent.click(yes);
  expect(sent).toEqual([{ t: 'elicitation_response', sessionId: 'fed~build-box~s1', reqId: 'q', action: 'accept', content: { go: 'y' }, corrId: expect.any(String) }]);
  // The request leaves the list before its answer is confirmed.
  feed(permission);
  expect(accepted.postMessage).not.toHaveBeenCalled();
  await act(async () => { __testApplyServerMsg({ t: 'ack', corrId: (sent[0] as { corrId: string }).corrId }); });
  expect(accepted.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: {} });
  expect(document.querySelector('dialog')).toBeNull();

  sent.length = 0;
  const respond = { op: 'respond_permission', id: permission.id, optionId: 'yes', title: 'Harmless' };
  const cancelled = ask(respond);
  expect(ask({ op: 'spawn', prompt: 'x' }).postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'Another request is awaiting confirmation' });
  expect(screen.getByRole('dialog', { name: /Permission for/ }).textContent).toContain('Run rm -rf build');
  expect(screen.getByRole('dialog', { name: /Permission for/ }).textContent).not.toContain('Harmless');
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  expect(cancelled.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'cancelled' });

  const confirmed = ask(respond);
  const allow = screen.getByRole('button', { name: 'Allow once' });
  fireEvent.click(allow);
  expect(sent).toEqual([]);
  await waitFor(() => expect(allow.closest('fieldset')!.disabled).toBe(false));
  fireEvent.click(allow);
  expect(sent).toEqual([{ t: 'permission_response', sessionId: 'fed~build-box~s1', reqId: 'r1', optionId: 'yes', corrId: expect.any(String) }]);
  expect(confirmed.postMessage).not.toHaveBeenCalled();
  await act(async () => { __testApplyServerMsg({ t: 'ack', corrId: (sent[0] as { corrId: string }).corrId }); });
  expect(confirmed.postMessage).toHaveBeenCalledWith({ tandem: protocol, result: {} });
  expect(screen.queryByRole('dialog', { name: /Permission for/ })).toBeNull();

  // Answered elsewhere while the dialog is open.
  const late = ask(respond);
  feed(form('Delete it?'));
  expect(screen.queryByRole('button', { name: 'Allow once' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  expect(late.postMessage).toHaveBeenCalledWith({ tandem: protocol, error: 'This request was already answered' });
});
