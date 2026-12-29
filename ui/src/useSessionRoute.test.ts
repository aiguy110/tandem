import { act, cleanup, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { __testApplyServerMsg, useStore } from './store';
import { parseSessionRoute, sessionUrl } from './sessionLinks';
import { SESSION_LINK_WAIT_MS, useSessionRoute } from './useSessionRoute';
import type { SessionSummary } from './wire';

const REMOTE = 'fed~node-1~s2';

const summary = (id: string) => ({
  id, name: id, agent: 'pi', adapter: 'acp', status: 'idle', workspace: { kind: 'dir', cwd: '/w' }, lastSeq: 0,
}) as unknown as SessionSummary;
const list = (...ids: string[]) => act(() => __testApplyServerMsg({ t: 'agents', agents: ids.map(summary) }));
const follow = (id: string) => act(() => {
  history.pushState(null, '', new URL(sessionUrl(id)).hash);
  window.dispatchEvent(new Event('hashchange'));
});

beforeEach(() => {
  vi.useFakeTimers();
  useStore.setState({ sessions: {}, order: [], agentsListed: false, focusedId: null, conn: 'connected', modal: 'none', toast: null });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  history.replaceState(null, '', '/');
});

it('round-trips session IDs and rejects other hashes', () => {
  for (const id of ['s1', REMOTE, 'a b%#']) expect(parseSessionRoute(new URL(sessionUrl(id)).hash)).toBe(id);
  for (const hash of ['', '#/session/', '#/session/a/b', '#/session/%', '#/artifact/a/b', '#t=x']) expect(parseSessionRoute(hash)).toBeNull();
});

it('focuses a listed session in an open tab and drops the link', () => {
  renderHook(() => useSessionRoute());
  list('s1', REMOTE);
  act(() => useStore.getState().setModal('fleet'));
  follow(REMOTE);
  expect(useStore.getState()).toMatchObject({ focusedId: REMOTE, modal: 'none' });
  expect(useStore.getState().railReveal?.id).toBe(REMOTE);
  expect(location.hash).toBe('');
});

it('waits for a session whose host connects late', () => {
  history.replaceState(null, '', new URL(sessionUrl(REMOTE)).hash);
  renderHook(() => useSessionRoute());
  // Nothing is known before the first list, however long that takes.
  act(() => vi.advanceTimersByTime(SESSION_LINK_WAIT_MS * 3));
  expect(location.hash).not.toBe('');
  list('s1');
  act(() => vi.advanceTimersByTime(SESSION_LINK_WAIT_MS - 1));
  list('s1', REMOTE);
  expect(useStore.getState().focusedId).toBe(REMOTE);
  act(() => vi.advanceTimersByTime(SESSION_LINK_WAIT_MS * 2));
  expect(useStore.getState().modal).toBe('none');
});

it('offers to resume a session that is not open', () => {
  renderHook(() => useSessionRoute());
  list('s1');
  follow(REMOTE);
  act(() => vi.advanceTimersByTime(SESSION_LINK_WAIT_MS));
  expect(useStore.getState()).toMatchObject({ focusedId: 's1', modal: 'resume', resumeQuery: 's2' });
  expect(location.hash).toBe('');
  act(() => useStore.getState().setModal('resume'));
  expect(useStore.getState().resumeQuery).toBe('');
});
