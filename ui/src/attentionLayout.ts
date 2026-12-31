import { addressHost } from './messaging';
import type { AttentionItem, FederationHost, TurnBin, TurnCardPolicy, TurnCardTriage, TurnHandled } from './wire';

export type NotificationsOrder = 'need' | 'time';

export const TURN_BINS: readonly { id: TurnBin; label: string }[] = [
  { id: 'blocked', label: 'Blocked' },
  { id: 'needs_decision', label: 'Needs decision' },
  { id: 'next_steps', label: 'Next steps available' },
  { id: 'question_answered', label: 'Question answered' },
  { id: 'task_done', label: 'Task done' },
  { id: 'waiting', label: 'Waiting' },
];

// Turn-ends without a verdict: failures, no final text, or no answer (yet) from
// the model. Failures rank with the most urgent cards, the rest mid-way.
const UNSORTED = { id: 'turn_ended', label: 'Turn ended' };
// Cards scripts gave a score.
const UPDATES = { id: 'updates', label: 'Updates' };
const FAILED_SCORE = 0.95;
const UNSORTED_SCORE = 0.5;

export interface AttentionSection {
  key: string;
  label: string;
  shown: string[];
  folded: string[];
}

export function turnTriage(item: AttentionItem): TurnCardTriage | undefined {
  return item.kind === 'turn_complete' ? (item.details as { triage?: TurnCardTriage } | undefined)?.triage : undefined;
}

export function turnPolicy(item: AttentionItem): TurnCardPolicy | undefined {
  return item.kind === 'turn_complete' ? (item.details as { policy?: TurnCardPolicy } | undefined)?.policy : undefined;
}

// Where a turn's card goes: what a script set outranks the verdict, and the
// user's own correction outranks both.
export function turnPlacement(item: AttentionItem): Pick<TurnCardPolicy, 'bin' | 'score' | 'folded'> {
  const triage = turnTriage(item);
  const policy = triage?.corrected ? undefined : turnPolicy(item);
  return { bin: policy?.bin ?? triage?.bin, score: policy?.score ?? triage?.score, folded: policy?.folded ?? triage?.folded };
}

// The mark that keeps a turn's card in the Handled list, unless it was undone.
export function turnHandled(item: AttentionItem): TurnHandled | undefined {
  const handled = item.kind === 'turn_complete' ? (item.details as { handled?: TurnHandled } | undefined)?.handled : undefined;
  return handled?.undoneAt ? undefined : handled;
}

// The open request that already tells the user about a turn.
const coveringRequest = (item: AttentionItem): string | undefined =>
  item.kind === 'turn_complete' ? (item.details as { coveredByRequest?: string } | undefined)?.coveredByRequest : undefined;
const isCovered = (item: AttentionItem): boolean => !!coveringRequest(item);

export const isHidden = (item: AttentionItem): boolean => !!item.hiddenUntil || !!turnHandled(item) || isCovered(item);

// The Handled list, latest mark first. Turns shown under the card that covers
// them are left out.
export function handledItems(items: AttentionItem[], covered: CoveredCards = new Map()): AttentionItem[] {
  const nested = new Set([...covered.values()].flat());
  return items.filter((item) => !item.hiddenUntil && turnHandled(item) && !nested.has(item))
    .sort((a, b) => turnHandled(b)!.at - turnHandled(a)!.at);
}

// Covered turns by the ID of the card they are shown under.
export type CoveredCards = Map<string, AttentionItem[]>;

// Finds, for each covered turn, the card on the rail or in the Handled list
// that tells the user about it. A turn covered by a covered one goes under the
// outermost card. Turns whose covering card is gone are not in the result.
export function coveredCards(items: AttentionItem[], hosts: FederationHost[]): CoveredCards {
  // IDs inside a card's details are local to its host; the feed's own IDs of
  // other hosts' cards carry that host.
  const feedId = (hostId: string | undefined, id: string) => hostId ? `fed~${hostId}~${id}` : id;
  const turnKey = (session: string, promptId: string) => JSON.stringify([session, promptId]);
  const cards = new Map<string, AttentionItem>();
  for (const item of items) {
    if (item.hiddenUntil) continue;
    cards.set(item.id, item);
    const promptId = item.kind === 'turn_complete' && (item.details as { promptId?: string } | undefined)?.promptId;
    if (promptId) cards.set(turnKey(item.subject ?? '', promptId), item);
  }
  const parentOf = (item: AttentionItem): AttentionItem | undefined => {
    const request = coveringRequest(item);
    const { sessionId, promptId, host: nodeId } = turnHandled(item)?.coveredBy ?? {};
    const byRequest = request ? cards.get(feedId(item.hostId, request)) : undefined;
    if (byRequest || !sessionId || !promptId) return byRequest;
    const host = nodeId ? addressHost(hosts, { host: nodeId }) : undefined;
    if (nodeId && !host) return undefined;
    const hostId = host ? (host.local ? undefined : host.id) : item.hostId;
    return cards.get(turnKey(feedId(hostId, sessionId), promptId));
  };
  const covered: CoveredCards = new Map();
  for (const item of items) {
    if (item.hiddenUntil) continue;
    const seen = new Set([item]);
    let root = item;
    for (let parent = parentOf(item); parent; parent = parentOf(parent)) {
      root = parent;
      // Turns that cover each other have no outermost card.
      if (seen.has(parent)) break;
      seen.add(parent);
    }
    const outermost = root !== item && !parentOf(root);
    if (!outermost || (isHidden(root) && !turnHandled(root))) continue;
    const members = covered.get(root.id);
    if (members) members.push(item);
    else covered.set(root.id, [item]);
  }
  return covered;
}

// The place a script asked for on the scale of turn scores.
function scriptScore(item: AttentionItem): number | undefined {
  return item.kind === 'script_notification' ? (item.details as { score?: number } | undefined)?.score : undefined;
}

function needScore(item: AttentionItem): number {
  return scriptScore(item) ?? turnPlacement(item).score ?? (item.severity === 'failure' ? FAILED_SCORE : UNSORTED_SCORE);
}

// Whether sorting by need would differ from the plain order.
export const canSortByNeed = (items: AttentionItem[]): boolean =>
  items.some((item) => !isHidden(item) && (scriptScore(item) !== undefined || Object.values(turnPlacement(item)).some((value) => value !== undefined)));

// Sorts by need only when some host judges turns or a script scored its card;
// otherwise the rail keeps its plain order. Bins sort by their highest-scoring
// card, cards by score.
export function layoutAttention(items: AttentionItem[], order: NotificationsOrder): AttentionSection[] {
  const visible = items.filter((item) => !isHidden(item));
  const blocking: string[] = [];
  const fyi: string[] = [];
  if (order === 'time' || !canSortByNeed(visible)) {
    for (const item of visible) (item.blocking ? blocking : fyi).push(item.id);
    return [
      { key: 'blocking', label: 'Blocking', shown: blocking, folded: [] },
      { key: 'fyi', label: 'FYI', shown: fyi, folded: [] },
    ].filter((section) => section.shown.length);
  }
  // Of sections with equal scores the first stays first: a script's card may
  // stand for several turns.
  const bins = new Map<string, AttentionItem[]>([[UPDATES.id, []]]);
  for (const item of visible) {
    const scored = scriptScore(item) !== undefined;
    if (scored || item.kind === 'turn_complete') {
      const bin = scored ? UPDATES.id : turnPlacement(item).bin ?? UNSORTED.id;
      const members = bins.get(bin);
      if (members) members.push(item);
      else bins.set(bin, [item]);
    } else {
      (item.blocking ? blocking : fyi).push(item.id);
    }
  }
  const sections = [...bins].filter(([, members]) => members.length).map(([id, members]) => {
    // Array sorting is stable, so equal scores stay newest first.
    members.sort((a, b) => needScore(b) - needScore(a));
    const folded = (item: AttentionItem) => !!turnPlacement(item).folded;
    return {
      key: id,
      label: [...TURN_BINS, UPDATES].find((bin) => bin.id === id)?.label ?? UNSORTED.label,
      shown: members.filter((item) => !folded(item)).map((item) => item.id),
      folded: members.filter(folded).map((item) => item.id),
      top: needScore(members[0]),
    };
  }).sort((a, b) => b.top - a.top);
  return [
    // "Blocking" would read like the Blocked bin.
    { key: 'blocking', label: 'Requests', shown: blocking, folded: [] },
    ...sections.map(({ top: _top, ...section }) => section),
    { key: 'fyi', label: 'FYI', shown: fyi, folded: [] },
  ].filter((section) => section.shown.length || section.folded.length);
}

// The layout while the user is working in the rail: nothing moves. Cards that
// are gone drop out, and new ones wait at the bottom.
export function holdLayout(held: AttentionSection[], live: AttentionSection[]): AttentionSection[] {
  const present = new Set(live.flatMap((section) => [...section.shown, ...section.folded]));
  const known = new Set<string>();
  const keep = (ids: string[]) => ids.filter((id) => {
    known.add(id);
    return present.has(id);
  });
  const sections = held.map((section) => ({ ...section, shown: keep(section.shown), folded: keep(section.folded) }))
    .filter((section) => section.shown.length || section.folded.length);
  const fresh = [...present].filter((id) => !known.has(id));
  return fresh.length ? [...sections, { key: 'new', label: 'New', shown: fresh, folded: [] }] : sections;
}
