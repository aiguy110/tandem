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

it('deletes work at risk only after a confirmation that names it and echoes its digest', async () => {
  const { action } = mount([lossy]);
  fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
  expect(action).not.toHaveBeenCalled();
  expect(screen.getByText('?? notes.txt')).toBeTruthy();
  expect(screen.getByText(/abc123 wip\s+… and 2 more/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Delete and lose this work' }));
  await waitFor(() => expect(action).toHaveBeenCalledWith('delete', { path: '/wt/repo/a' }, 'd1', undefined));
});

it('re-lists and reports when the work at risk changed before confirmation', async () => {
  const action = vi.fn(async () => ({ error: 'loss_changed: refresh' }));
  const { list } = mount([lossy], action);
  fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
  fireEvent.click(screen.getByRole('button', { name: 'Delete and lose this work' }));
  expect(await screen.findByText(/changed since this list was built/)).toBeTruthy();
  expect(list).toHaveBeenCalledTimes(2);
  expect(screen.queryByRole('button', { name: 'Delete and lose this work' })).toBeNull();
});

it('disables archive and delete for an item in use', async () => {
  mount([busySession]);
  const archive = await screen.findByRole('button', { name: 'Archive' });
  expect((archive as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole('button', { name: 'Delete' }) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.getByText('a turn is running')).toBeTruthy();
});
