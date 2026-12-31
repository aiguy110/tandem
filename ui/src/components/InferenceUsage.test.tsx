import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { FederationHost, InferenceBilling, InferenceUsageCounts, InferenceUsageReport } from '../wire';
import { InferenceUsage } from './InferenceUsage';

const originalFetch = useStore.getState().fetchInferenceUsage;
const today = '2026-12-31';
const hosts: FederationHost[] = [
  { id: 'local', name: 'Desk', status: 'connected', local: true },
  { id: 'remote', name: 'Laptop', status: 'connected', access: 'view' },
  { id: 'old', name: 'Old laptop', status: 'connected' },
  { id: 'away', name: 'Away', status: 'offline', access: 'view' },
  { id: 'invisible', name: 'Invisible', status: 'connected', access: 'directory' },
];
const noUsage: InferenceUsageReport = { series: [], rows: [], truncated: false };

function point(billing: InferenceBilling, overrides: Partial<InferenceUsageCounts> = {}, day = today) {
  return {
    day, billing, calls: 1, failures: 0, withoutUsage: 0, durationMs: 0, tokens: 0,
    characters: 0, reportedUsd: 0, estimatedUsd: 0, unknownCost: 0, ...overrides,
  };
}

beforeEach(() => vi.setSystemTime(new Date(`${today}T19:22:12Z`)));
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  useStore.setState({ fetchInferenceUsage: originalFetch });
});

it('keeps costs separate and shows usage missing from the billing totals and daily chart', async () => {
  useStore.setState({ fetchInferenceUsage: async () => ({
    series: [
      point('local', { calls: 2, failures: 1, withoutUsage: 1, characters: 66 }),
      point('subscription', { calls: 3, tokens: 2600, estimatedUsd: 0.714, unknownCost: 1 }),
      point('payPerUse', { reportedUsd: 2.34, estimatedUsd: 1.22, calls: 2 }, '2026-12-30'),
      point('extraUsage', { reportedUsd: 1.90 }),
      point('', { calls: 2, estimatedUsd: 49.19, withoutUsage: 1 }),
    ],
    rows: [{ ...point('', { estimatedUsd: 49.19 }), feature: 'chat', callerKind: '', callerId: '', model: 'm', provider: 'p' }], truncated: false,
  }) });
  render(<InferenceUsage hostId="local" hosts={[]} />);
  const overview = within(await screen.findByRole('region', { name: 'Billing overview' }));
  const card = (name: string) => within(overview.getByRole('region', { name }));
  expect(card('Local').getByText('No provider charge')).toBeTruthy();
  expect(card('Local').getByText('1 call without usage data')).toBeTruthy();
  expect(card('Subscription').getByText('list-price equivalent').parentElement?.textContent).toContain('0.714');
  expect(card('Subscription').getByText('1 call with unknown cost')).toBeTruthy();
  expect(card('Pay-per-use').getByText('known cost including estimates').parentElement?.textContent).toContain('5.46');
  expect(card('Pay-per-use').getAllByText('reported')[0].parentElement?.textContent).toContain('4.24');
  expect(card('Pay-per-use').getByText('estimated').parentElement?.textContent).toContain('1.22');
  expect(card('Extra usage').getByText('reported').parentElement?.textContent).toContain('1.90');
  expect(card('Unclassified').getByText('2 calls · excluded from cost totals')).toBeTruthy();
  expect(screen.queryByText(/49\.19/)).toBeNull();
  const trend = within(screen.getByRole('region', { name: 'Daily trend' }));
  const day = trend.getByRole('slider', { name: 'Inspect day' });
  expect(day.getAttribute('aria-valuetext')).toBe(`${today} UTC: 8 calls`);
  expect(within(trend.getByRole('region', { name: 'Daily cost' })).getByText('list-price equivalent').parentElement?.textContent).toContain('0.714');
  fireEvent.change(day, { target: { value: '28' } });
  expect(day.getAttribute('aria-valuetext')).toBe('2026-12-30 UTC: 2 calls');
  const cost = within(trend.getByRole('region', { name: 'Daily cost' }));
  expect(cost.getByText('reported').parentElement?.textContent).toContain('2.34');
  expect(cost.getByText('estimated').parentElement?.textContent).toContain('1.22');
  expect(cost.queryByText('list-price equivalent')).toBeNull();
  fireEvent.change(trend.getByRole('combobox', { name: 'Metric' }), { target: { value: 'characters' } });
  fireEvent.change(day, { target: { value: '29' } });
  expect(day.getAttribute('aria-valuetext')).toBe(`${today} UTC: 66 characters`);
});

it('combines fleet trend totals, names offline and older hosts, and keeps colliding session IDs on separate rows', async () => {
  const fetchInferenceUsage = vi.fn(async (id: string): Promise<InferenceUsageReport> => {
    if (id === 'old') throw new Error('unknown command');
    const calls = id === 'local' ? 2 : 3;
    return {
      series: [point('local', { calls })],
      rows: [{ ...point('local', { calls: 1 }), feature: 'agent', callerKind: 'session', callerId: 'same-id', sessionLabel: 'My session', model: 'm', provider: 'p' }],
      truncated: id === 'remote',
    };
  });
  useStore.setState({ fetchInferenceUsage });
  render(<InferenceUsage hostId="remote" hosts={hosts} />);
  expect(fetchInferenceUsage.mock.calls).toEqual([['remote', 30, 'feature', expect.any(AbortSignal)]]);
  fireEvent.change(screen.getByRole('combobox', { name: 'Usage hosts' }), { target: { value: 'all' } });
  fireEvent.change(screen.getByRole('combobox', { name: 'Group by' }), { target: { value: 'session' } });
  expect((await screen.findByRole('alert')).textContent).toMatch(/Partial data.*Old laptop: unknown command.*Away: Host is offline.*older Tandem/);
  expect(fetchInferenceUsage.mock.calls.slice(-3)).toEqual(['local', 'remote', 'old'].map((id) => [id, 30, 'session', expect.any(AbortSignal)]));
  expect(within(screen.getByRole('region', { name: 'Daily trend' })).getByRole('slider').getAttribute('aria-valuetext')).toBe(`${today} UTC: 5 calls`);
  expect(screen.queryByRole('region', { name: 'Unclassified' })).toBeNull();
  const breakdown = within(screen.getByRole('region', { name: 'Usage breakdown' }));
  expect(breakdown.getByText(/Only the most-called rows are shown for Laptop/)).toBeTruthy();
  const rows = breakdown.getAllByRole('rowheader');
  expect(rows).toHaveLength(2);
  for (const name of ['Desk', 'Laptop']) {
    const row = rows.find((header) => within(header).queryByText(name))!;
    expect(within(row).getByText('My session')).toBeTruthy();
    expect(within(row).getByText('same-id')).toBeTruthy();
  }
});

it('paginates, filters by caller title and drops late results after changing the date range', async () => {
  let resolveInitial!: (report: InferenceUsageReport) => void;
  let initialSignal!: AbortSignal;
  const fetchInferenceUsage: typeof originalFetch = (_id, days, _group, signal) => {
    if (days === 30) {
      initialSignal = signal;
      return new Promise((resolve) => { resolveInitial = resolve; });
    }
    return Promise.resolve({
      series: [point('local', { calls: 100 })],
      rows: Array.from({ length: 19 }, (_, i) => ({
        ...point('local', { calls: 19 - i, tokens: i }), feature: 'chat', callerKind: 'session',
        callerId: `id-${i}`, sessionLabel: `Project ${i}`, model: 'm', provider: 'p',
      })),
      truncated: false,
    });
  };
  useStore.setState({ fetchInferenceUsage });
  render(<InferenceUsage hostId="local" hosts={[]} />);
  fireEvent.change(screen.getByRole('combobox', { name: 'Date range' }), { target: { value: '90' } });
  fireEvent.change(screen.getByRole('combobox', { name: 'Group by' }), { target: { value: 'session' } });
  expect(initialSignal.aborted).toBe(true);
  await act(async () => resolveInitial(noUsage));
  const breakdown = within(await screen.findByRole('region', { name: 'Usage breakdown' }));
  expect(breakdown.getByRole('status').textContent).toBe('Showing 1–15 of 19 rows');
  expect(breakdown.queryByText('Project 18')).toBeNull();
  fireEvent.click(breakdown.getByRole('button', { name: 'Next' }));
  expect(breakdown.getByRole('status').textContent).toBe('Showing 16–19 of 19 rows');
  expect(breakdown.getByText('Project 18')).toBeTruthy();
  fireEvent.change(breakdown.getByRole('combobox', { name: 'Sort by' }), { target: { value: 'tokens' } });
  expect(breakdown.getAllByRole('rowheader')[0].textContent).toContain('Project 18');
  fireEvent.change(breakdown.getByRole('searchbox', { name: 'Filter rows' }), { target: { value: 'project 18' } });
  expect(breakdown.getByRole('status').textContent).toBe('Showing 1–1 of 1 rows');
  expect(breakdown.getByText('Project 18')).toBeTruthy();
});
