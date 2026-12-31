import { expect, it } from 'vitest';
import { handledItems, holdLayout, isHidden, layoutAttention } from './attentionLayout';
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

it('places a script card by its score, first among equals but below requests', () => {
  const card = (id: string, score?: number) => item(id, { kind: 'script_notification', details: { score } });
  const turns = [turn('blocked', 'blocked', 1), turn('done', 'task_done', 0.1), item('permission', { blocking: true }), card('plain')];
  expect(summary(layoutAttention([...turns, card('top', 1), card('low', 0)], 'need'))).toEqual([
    ['Requests', ['permission'], []], ['Updates', ['top', 'low'], []], ['Blocked', ['blocked'], []], ['Task done', ['done'], []], ['FYI', ['plain'], []],
  ]);
  expect(layoutAttention([...turns, card('middle', 0.5)], 'need').map((s) => s.label)).toEqual(['Requests', 'Blocked', 'Updates', 'Task done', 'FYI']);
  // No host judges turns, but the script's score still counts.
  expect(layoutAttention([turn('a'), card('top', 1)], 'need').map((s) => s.label)).toEqual(['Updates', 'Turn ended']);
  expect(layoutAttention([...turns, card('top', 1)], 'time').map((s) => s.label)).toEqual(['Blocking', 'FYI']);
});

it('lists handled turns apart from the rail until the mark is undone', () => {
  const handled = (id: string, at: number, extra: object = {}): AttentionItem => item(id, { kind: 'turn_complete', severity: 'success',
    details: { seq: 1, triage: { bin: 'blocked', score: 1 }, handled: { by: { kind: 'script', id: 'run', name: 'digest' }, reason: 'r', at, ...extra } } });
  const items = [handled('old', 1), handled('new', 2), handled('undone', 3, { undoneAt: 4 }), turn('open', 'task_done', 0.5)];
  expect(summary(layoutAttention(items, 'need'))).toEqual([['Blocked', ['undone'], []], ['Task done', ['open'], []]]);
  expect(handledItems(items).map((i) => i.id)).toEqual(['new', 'old']);
});

it('leaves out a turn while a request covers it', () => {
  const covered = item('turn', { kind: 'turn_complete', severity: 'success', details: { seq: 1, coveredByRequest: 'attention:s' } });
  const request = item('attention:s', { kind: 'request_attention', blocking: true });
  expect(summary(layoutAttention([covered, request], 'need'))).toEqual([['Blocking', ['attention:s'], []]]);
  expect(isHidden(covered)).toBe(true);
  expect(isHidden({ ...covered, details: { seq: 1 } })).toBe(false);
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

it('puts a turn where a script wants it, unless the user corrected it', () => {
  const set = (id: string, triage: object | undefined, policy: object) =>
    item(id, { kind: 'turn_complete', severity: 'success', details: { seq: 1, triage, policy } });
  const verdict = { bin: 'task_done', score: 0.1, folded: true };
  expect(summary(layoutAttention([
    set('moved', verdict, { bin: 'blocked', score: 0.9, folded: false }),
    set('corrected', { ...verdict, corrected: true }, { bin: 'blocked', score: 0.9, folded: false }),
    set('unjudged', undefined, { bin: 'waiting' }),
    set('rule-only', verdict, { clearOn: 'reply' }),
  ], 'need'))).toEqual([['Blocked', ['moved'], []], ['Waiting', ['unjudged'], []], ['Task done', [], ['corrected', 'rule-only']]]);
});
