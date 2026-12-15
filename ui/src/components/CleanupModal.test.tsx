import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { CleanupItem, CleanupReport } from '../wire';
import { CleanupModal } from './CleanupModal';

afterEach(() => cleanup());

function report(items: CleanupItem[]): CleanupReport {
  return { generatedAt: Date.now(), idleAfterMs: 86_400_000, worktreesDir: '/wt', items };
}

const lossy: CleanupItem = {
  id: 'worktree:/wt/repo/a', kind: 'worktree', path: '/wt/repo/a', repo: '/repo', managed: true, sessions: ['a'],
  git: { branch: 'tandem/a', targetRef: 'master', merged: false, unpushedCount: 1, atRisk: ['abc123 wip'], atRiskCount: 3, uncommitted: ['?? notes.txt'], lossDigest: 'd1' },
};
const busySession: CleanupItem = {
  id: 'session:b', kind: 'session', sessionId: 'b', name: 'busy-one', path: '/wt/repo/b', managed: true, inUse: 'a turn is running',
  git: { merged: true, unpushedCount: 0, atRiskCount: 0 },
};

function mount(items: CleanupItem[], action = vi.fn(async () => ({}))) {
  const list = vi.fn(async () => report(items));
  useStore.setState({
    listCleanup: list,
    cleanupDiskUsage: async () => ({ bytes: 2048, files: 3, measuredAt: 0 }),
    cleanupAction: action,
  });
  render(<CleanupModal />);
  return { list, action };
}

it('removes work at risk only after a confirmation that names it and echoes its digest', async () => {
  const { action } = mount([lossy]);
  fireEvent.click(await screen.findByRole('button', { name: 'Remove' }));
  expect(action).not.toHaveBeenCalled();
  expect(screen.getByText('?? notes.txt')).toBeTruthy();
  expect(screen.getByText(/abc123 wip\s+… and 2 more/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Remove and lose this work' }));
  await waitFor(() => expect(action).toHaveBeenCalledWith('delete', { path: '/wt/repo/a' }, 'd1', undefined));
});

it('re-lists and reports when the work at risk changed before confirmation', async () => {
  const action = vi.fn(async () => ({ error: 'loss_changed: refresh' }));
  const { list } = mount([lossy], action);
  fireEvent.click(await screen.findByRole('button', { name: 'Remove' }));
  fireEvent.click(screen.getByRole('button', { name: 'Remove and lose this work' }));
  expect(await screen.findByText(/changed since this list was built/)).toBeTruthy();
  expect(list).toHaveBeenCalledTimes(2);
  expect(screen.queryByRole('button', { name: 'Remove and lose this work' })).toBeNull();
});

it('disables archive for an item in use', async () => {
  mount([busySession]);
  const archive = await screen.findByRole('button', { name: 'Archive' });
  expect((archive as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByText('a turn is running')).toBeTruthy();
});

it('archives a session removing its worktree unless asked to keep it', async () => {
  const idle: CleanupItem = { ...busySession, inUse: undefined };
  const { action } = mount([idle]);
  fireEvent.click(await screen.findByRole('button', { name: 'Archive' }));
  await waitFor(() => expect(action).toHaveBeenCalledWith('delete', { sessionId: 'b' }, undefined, undefined));
  fireEvent.click(screen.getByRole('checkbox', { name: /Remove worktrees/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Archive' }));
  await waitFor(() => expect(action).toHaveBeenCalledWith('archive', { sessionId: 'b' }, undefined, undefined));
});

it('keeping worktrees, bulk archives every idle session, including ones with unsaved work', async () => {
  const lossySession: CleanupItem = { ...lossy, id: 'session:l', kind: 'session', sessionId: 'l', name: 'lossy-one' };
  const { action } = mount([lossySession, busySession, clean('c1')]);
  fireEvent.click(await screen.findByRole('checkbox', { name: /Remove worktrees/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Archive 1 session…' }));
  expect(screen.queryByText(/NOT included/)).toBeNull();
  expect(screen.queryByText(/\/wt\/repo/)).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Archive 1 session' }));
  expect(await screen.findByText('Done: archived 1 of 1.')).toBeTruthy();
  expect(action).toHaveBeenCalledTimes(1);
  expect(action).toHaveBeenCalledWith('archive', { sessionId: 'l' }, undefined, undefined);
});

const clean = (name: string): CleanupItem => ({
  id: `worktree:/wt/repo/${name}`, kind: 'worktree', path: `/wt/repo/${name}`, repo: '/repo', managed: true,
  git: { branch: `tandem/${name}`, targetRef: 'master', merged: true, unpushedCount: 0, atRiskCount: 0 },
});

it('filters to clean items and bulk removes only those, never accepting loss', async () => {
  const { action } = mount([lossy, busySession, clean('c1'), clean('c2')]);
  fireEvent.click(await screen.findByRole('checkbox', { name: /Only clean/ }));
  expect(screen.queryByText('busy-one')).toBeNull();
  expect(screen.getByText('c1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Clean up 2 clean items…' }));
  expect(screen.getByText(/1 item with unsaved work is NOT included/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Clean up 2 items' }));
  expect(await screen.findByText('Done: cleaned up 2 of 2.')).toBeTruthy();
  expect(action).toHaveBeenCalledTimes(2);
  expect(action).toHaveBeenCalledWith('delete', { path: '/wt/repo/c1' }, undefined, undefined);
  expect(action).toHaveBeenCalledWith('delete', { path: '/wt/repo/c2' }, undefined, undefined);
});

it('loudly reports clean items that gained unsaved work and were not removed', async () => {
  const action = vi.fn(async (_a: string, target: { path?: string }) => target.path === '/wt/repo/c2' ? { error: 'work_at_risk: 1 file' } : {});
  mount([clean('c1'), clean('c2')], action);
  fireEvent.click(await screen.findByRole('button', { name: 'Clean up 2 clean items…' }));
  fireEvent.click(screen.getByRole('button', { name: 'Clean up 2 items' }));
  expect(await screen.findByText(/1 item gained unsaved work and was NOT removed: c2/)).toBeTruthy();
  expect(screen.getByText('Done: cleaned up 1 of 2, 1 skipped.')).toBeTruthy();
});

it('lists every reachable host and acts on the host an item lives on', async () => {
  const idle: CleanupItem = { ...busySession, inUse: undefined };
  const action = vi.fn(async () => ({}));
  const list = vi.fn(async (_hours: number, hostId?: string) => report(hostId === 'h2' ? [{ ...idle, name: 'remote-one' }] : [idle]));
  useStore.setState({
    hosts: [
      { id: 'local', name: 'This host', status: 'connected', local: true },
      { id: 'h2', name: 'laptop', status: 'connected' },
      { id: 'h3', name: 'gone', status: 'offline' },
    ],
    listCleanup: list,
    cleanupDiskUsage: async () => ({ bytes: 2048, files: 3, measuredAt: 0 }),
    cleanupAction: action,
  });
  render(<CleanupModal />);
  await screen.findByText('busy-one');
  fireEvent.change(screen.getByRole('combobox', { name: 'Host' }), { target: { value: '*' } });
  await screen.findByText('remote-one');
  expect(list).toHaveBeenCalledWith(24, undefined);
  expect(list).toHaveBeenCalledWith(24, 'h2');
  expect(list).not.toHaveBeenCalledWith(24, 'h3');
  expect(screen.getByText('laptop', { selector: '.cleanup-badge' })).toBeTruthy();
  fireEvent.click(screen.getAllByRole('button', { name: 'Archive' })[1]);
  await waitFor(() => expect(action).toHaveBeenCalledWith('delete', { sessionId: 'b' }, undefined, 'h2'));
  useStore.setState({ hosts: [] });
});
