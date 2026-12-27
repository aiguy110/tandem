import { expect, it } from 'vitest';
import { holdLayout, layoutAttention } from './attentionLayout';
import type { AttentionItem, TurnBin } from './wire';

const item = (id: string, extra: Partial<AttentionItem> = {}): AttentionItem =>
  ({ id, kind: 'example', title: id, severity: 'attention', blocking: false, raisedAt: 1, ...extra });
const turn = (id: string, bin?: TurnBin, score = 0, folded = false): AttentionItem =>
  item(id, { kind: 'turn_complete', severity: 'success', details: { seq: 1, ...(bin && { triage: { bin, score, folded } }) } });
const summary = (sections: ReturnType<typeof layoutAttention>) => sections.map((s) => [s.label, s.shown, s.folded]);

it('orders bins by their most urgent card and cards by score', () => {
  const items = [
    turn('done-low', 'task_done', 0.05, true), turn('done-high', 'task_done', 0.7), turn('decide-low', 'needs_decision', 0.4),
    turn('answer', 'question_answered', 0.3), turn('decide-high', 'needs_decision', 0.6), turn('pending'),
    item('permission', { blocking: true }), item('update'),
    item('snoozed', { hiddenUntil: 99 }), item('dismissed', { blocking: true, hiddenUntil: -1 }),
  ];
  expect(summary(layoutAttention(items, 'need'))).toEqual([
    ['Requests', ['permission'], []],
    ['Task done', ['done-high'], ['done-low']],
    ['Needs decision', ['decide-high', 'decide-low'], []],
    ['Turn ended', ['pending'], []],
    ['Question answered', ['answer'], []],
    ['FYI', ['update'], []],
  ]);
  expect(layoutAttention(items, 'time').map((s) => s.label)).toEqual(['Blocking', 'FYI']);
});

it('keeps the plain order when no host judges turns', () => {
  expect(summary(layoutAttention([turn('a'), item('b')], 'need'))).toEqual([['FYI', ['a', 'b'], []]]);
});

it('ranks a failed turn above most judged ones', () => {
  const failed = { ...turn('failed'), severity: 'failure' as const };
  expect(layoutAttention([turn('a', 'blocked', 0.9), failed], 'need')[0].shown).toEqual(['failed']);
});

it('holds every card in place while the user works in the rail', () => {
  const before = layoutAttention([turn('a', 'needs_decision', 0.9), turn('b', 'needs_decision', 0.8), turn('c', 'task_done', 0.3)], 'need');
  const after = layoutAttention([turn('b', 'needs_decision', 0.1, true), turn('c', 'task_done', 1), turn('d', 'blocked', 1)], 'need');
  expect(summary(holdLayout(before, after))).toEqual([
    ['Needs decision', ['b'], []],
    ['Task done', ['c'], []],
    ['New', ['d'], []],
  ]);
});
