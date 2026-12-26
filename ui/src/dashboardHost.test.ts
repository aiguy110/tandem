import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { runDashboard } from './dashboardHost';

type Call = { path: string; body: Record<string, unknown>; auth: string | null; answer: (status: number, out: unknown) => void };

let calls: Call[];
let stop: AbortController;

beforeEach(() => {
  calls = [];
  stop = new AbortController();
  vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => new Promise((resolve) => {
    calls.push({
      path: String(url), body: JSON.parse(String(init!.body)), auth: new Headers(init!.headers).get('Authorization'),
      answer: (status, out) => resolve(new Response(JSON.stringify(out), { status })),
    });
  }));
});

afterEach(() => {
  stop.abort();
  vi.restoreAllMocks();
  document.body.replaceChildren();
});

const app = (initData = 'signed') => ({ initData, ready: vi.fn(), expand: vi.fn() });
const start = () => { void runDashboard(document.body, 'home', app(), stop.signal); };
const view = (revision: string, html?: string) => ({ artifactId: 'art', revision, title: 'Home', ...(html === undefined ? {} : { html }) });
const frame = () => document.querySelector('iframe');
const status = () => document.querySelector('[role=status]')?.textContent;

async function next(path: string): Promise<Call> {
  await vi.waitFor(() => expect(calls[0]?.path).toBe(`/api/${path}`));
  return calls.shift()!;
}

async function open() {
  start();
  const login = await next('login');
  expect(login).toMatchObject({ body: { slug: 'home', initData: 'signed' }, auth: null });
  login.answer(200, { session: 's1', version: 4 });
  const first = await next('view');
  expect(first).toMatchObject({ body: { have: '' }, auth: 'Bearer s1' });
  first.answer(200, view('r1', '<p>one</p>'));
  const changes = await next('changes');
  expect(changes.body).toEqual({ version: 4 });
  return changes;
}

function send(data: Record<string, unknown>) {
  const { srcdoc, contentWindow } = frame()!;
  const token = /const token="([0-9a-f-]{36})"/.exec(srcdoc)![1];
  const port = { postMessage: vi.fn(), close: vi.fn() };
  window.dispatchEvent(new MessageEvent('message', { source: contentWindow, origin: 'null', data: { tandem: 'dashboard/v1', token, ...data }, ports: [port as unknown as MessagePort] }));
  return port.postMessage;
}

it('needs an identity from Telegram', async () => {
  await runDashboard(document.body, 'home', app(''));
  expect(status()).toContain('Telegram');
  expect(calls).toEqual([]);
});

it('shows the dashboard sandboxed, answers its bridge and follows changes', async () => {
  const changes = await open();
  expect(frame()!.getAttribute('sandbox')).not.toContain('allow-same-origin');
  expect(frame()!.srcdoc).toContain('<p>one</p>');
  expect(frame()!.srcdoc).not.toContain('s1');

  const got = send({ op: 'get', collection: 'shopping', id: 'milk' });
  const read = await next('read');
  expect(read).toMatchObject({ body: { op: 'get', collection: 'shopping', id: 'milk', artifactId: 'art', revision: 'r1' }, auth: 'Bearer s1' });
  read.answer(200, { result: { found: true } });
  await vi.waitFor(() => expect(got).toHaveBeenCalledWith({ tandem: 'dashboard/v1', result: { found: true } }));
  const put = send({ op: 'put', collection: 'shopping', data: { n: 1 } });
  (await next('write')).answer(400, { error: 'you can view this dashboard but not change it' });
  await vi.waitFor(() => expect(put).toHaveBeenCalledWith({ tandem: 'dashboard/v1', error: 'you can view this dashboard but not change it' }));
  expect(send({ op: 'spawn', prompt: 'hi' })).toHaveBeenCalledWith({ tandem: 'dashboard/v1', error: expect.stringContaining('cannot start sessions') });

  // A data change keeps the document and tells it to read again.
  const watch = send({ op: 'watch' });
  const before = frame();
  changes.answer(200, { version: 5 });
  const same = await next('view');
  expect(same.body).toEqual({ have: 'art/r1' });
  same.answer(200, view('r1'));
  await vi.waitFor(() => expect(watch).toHaveBeenCalledWith({ tandem: 'dashboard/v1', type: 'changed' }));
  expect(frame()).toBe(before);
  // A new revision replaces it.
  (await next('changes')).answer(200, { version: 6 });
  (await next('view')).answer(200, view('r2', '<p>two</p>'));
  await vi.waitFor(() => expect(frame()!.srcdoc).toContain('<p>two</p>'));
  expect(document.querySelectorAll('iframe')).toHaveLength(1);
});

it('removes the dashboard when access is taken away and shows it again when it returns', async () => {
  const changes = await open();
  changes.answer(200, { version: 5 });
  (await next('view')).answer(400, { error: 'you have no access to this dashboard' });
  const waiting = await next('changes');
  expect(frame()).toBeNull();
  expect(status()).toBe('you have no access to this dashboard');
  waiting.answer(200, { version: 6 });
  const again = await next('view');
  expect(again.body).toEqual({ have: '' });
  again.answer(200, view('r1', '<p>one</p>'));
  await vi.waitFor(() => expect(frame()).not.toBeNull());
  expect(status()).toBeUndefined();
});

it('logs in again when its session is lost, and stops when that is refused', async () => {
  const changes = await open();
  changes.answer(401, { error: 'This dashboard session has ended.' });
  const login = await next('login');
  expect(frame()).not.toBeNull();
  login.answer(200, { session: 's2', version: 0 });
  const refreshed = await next('view');
  expect(refreshed).toMatchObject({ body: { have: 'art/r1' }, auth: 'Bearer s2' });
  refreshed.answer(200, view('r1'));
  (await next('changes')).answer(401, { error: 'This dashboard session has ended.' });
  (await next('login')).answer(401, { error: 'not linked' });
  await vi.waitFor(() => expect(status()).toBe('not linked'));
  expect(frame()).toBeNull();
  expect(calls).toEqual([]);
});
