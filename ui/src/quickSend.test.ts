import { expect, it } from 'vitest';
import { LOCAL_HOST_ID, type HostPaddlers } from './store';
import type { FederationHost, PaddlerView } from './wire';
import { expandCurrentSession, filterQuickSendTargets, orderQuickSendTargets, quickSendStatus, quickSendTargets } from './quickSend';

const paddler = (slug: string, name: string, status: PaddlerView['status'] = 'active', error?: string) =>
  ({ slug, name, status, error }) as PaddlerView;
const listed = (...paddlers: PaddlerView[]): HostPaddlers => ({ paddlers, available: [], proposals: [] });

const hosts: FederationHost[] = [
  { id: LOCAL_HOST_ID, local: true },
  { id: 'builder', name: 'Builder', status: 'connected' },
  { id: 'cold', name: 'Cold', status: 'offline' },
];
const byHost = {
  [LOCAL_HOST_ID]: listed(paddler('visa', 'Visa'), paddler('taxes', 'Taxes', 'paused'), paddler('old', 'Old', 'archived'), paddler('broken', 'Broken', 'active', 'bad paddler.md')),
  builder: listed(paddler('deploy', 'Deploy')),
  cold: listed(paddler('ice', 'Ice')),
};

it('lists registered paddlers on readable hosts, excluding archived and invalid ones', () => {
  const targets = quickSendTargets(hosts, byHost);
  expect(targets.map((t) => [t.key, t.paused])).toEqual([['local/visa', false], ['local/taxes', true], ['builder/deploy', false]]);
});

it('orders most recent first, followed by unused paddlers by name', () => {
  const targets = quickSendTargets(hosts, byHost);
  expect(orderQuickSendTargets(targets).map((t) => t.slug)).toEqual(['deploy', 'taxes', 'visa']);
  const ordered = orderQuickSendTargets(targets, { 'local/taxes': 9, 'builder/deploy': 5, 'local/visa': 1 });
  expect(ordered.map((t) => t.slug)).toEqual(['taxes', 'deploy', 'visa']);
  expect(orderQuickSendTargets(targets, { 'local/visa': 1 }).map((t) => t.slug)).toEqual(['visa', 'deploy', 'taxes']);
  // Filtering matches the host label too, keeping the order for an empty query.
  expect(filterQuickSendTargets('', ordered)).toEqual(ordered);
  expect(filterQuickSendTargets('builder', ordered).map((t) => t.slug)).toEqual(['deploy']);
});

it('expands @current-session to the session focused at send time', () => {
  expect(expandCurrentSession('see @current-session, and @current-session.', '@session:local/a1')).toBe('see @session:local/a1, and @session:local/a1.');
  expect(expandCurrentSession('mail me@current-session.com', null)).toBe('mail me@current-session.com');
  expect(() => expandCurrentSession('@current-session please', null)).toThrow('needs a focused session');
});

it('maps inbox states to send status', () => {
  expect(['pending', 'claimed', 'done', 'failed', 'discarded', 'retry', 'paused'].map(quickSendStatus)).toEqual(['queued', 'pending', 'delivered', 'failed', 'removed', 'queued', 'queued']);
});
