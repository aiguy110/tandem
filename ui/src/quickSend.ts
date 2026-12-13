// Quick send (docs/orchestration.md, "Quick send"): a user message queued in
// a standing paddler's inbox from anywhere in the UI.
import type { FederationHost, PaddlerView } from './wire';
import { LOCAL_HOST_ID, isLocalHost } from './store';
import type { HostPaddlers } from './store';
import { hostRefLabel, readableHosts } from './messaging';
import { fuzzyFilterFields } from './fuzzy';

// Typed by hand, it names whichever session is focused when the message is sent.
export const CURRENT_SESSION_TOKEN = '@current-session';

export interface QuickSendTarget {
  // "<hostId>/<slug>", the daemon's preference key; hostId is LOCAL_HOST_ID here.
  key: string;
  hostId: string;
  hostLabel: string;
  slug: string;
  name: string;
  paused: boolean;
}

export interface QuickSendPrefs {
  default: string;
  // Target key → last use, ms since epoch.
  recent: Record<string, number>;
}

export type QuickSendStatus = 'sending' | 'queued' | 'delivered' | 'failed';

export interface QuickSendRecord {
  id: string;
  key: string;
  name: string;
  hostLabel: string;
  preview: string;
  at: number;
  status: QuickSendStatus;
  error?: string;
}

export const QUICK_SEND_HISTORY = 20;

export function quickSendKey(hostId: string, slug: string): string {
  return `${isLocalHost(hostId) ? LOCAL_HOST_ID : hostId}/${slug}`;
}

// Every registered, valid, unarchived paddler on a host this Tandem can read.
export function quickSendTargets(hosts: FederationHost[], paddlersByHost: Record<string, HostPaddlers>): QuickSendTarget[] {
  return readableHosts(hosts).flatMap((host) => {
    const hostId = host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id;
    const hostLabel = hostRefLabel(hosts, host);
    return (paddlersByHost[hostId]?.paddlers ?? [])
      .filter((paddler: PaddlerView) => !paddler.error && paddler.status !== 'archived')
      .map((paddler) => ({ key: quickSendKey(hostId, paddler.slug), hostId, hostLabel, slug: paddler.slug, name: paddler.name || paddler.slug, paused: paddler.status === 'paused' }));
  });
}

// The default first, then most recently used, then by display name.
export function orderQuickSendTargets(targets: QuickSendTarget[], prefs: QuickSendPrefs | null): QuickSendTarget[] {
  const recent = prefs?.recent ?? {};
  const rank = (target: QuickSendTarget) => (target.key === prefs?.default ? Infinity : recent[target.key] ?? -Infinity);
  return [...targets].sort((a, b) => {
    const ra = rank(a);
    const rb = rank(b);
    if (ra !== rb) return rb > ra ? 1 : -1;
    return a.name.localeCompare(b.name) || a.key.localeCompare(b.key);
  });
}

// Fuzzy filter over display name, slug and host; an empty query keeps the order.
export function filterQuickSendTargets(query: string, ordered: QuickSendTarget[]): QuickSendTarget[] {
  return fuzzyFilterFields(query.trim(), ordered, (target) => [
    [target.name, 3],
    [target.slug, 3],
    [`${target.hostLabel}/${target.slug}`, 2],
    [target.hostLabel, 1],
  ]);
}

const CURRENT_SESSION_PATTERN = /(^|\s)@current-session(?=$|[\s.,;:!?)\]])/g;

// Replaces each `@current-session` with the focused session's mention. Throws
// when the text uses it and no session is focused.
export function expandCurrentSession(text: string, ref: string | null): string {
  return text.replace(CURRENT_SESSION_PATTERN, (_match, lead: string) => {
    if (!ref) throw new Error(`${CURRENT_SESSION_TOKEN} needs a focused session`);
    return `${lead}${ref}`;
  });
}

// What a daemon inbox state or settle outcome means for a sent message.
export function quickSendStatus(state: string | undefined): QuickSendStatus {
  switch (state) {
    case 'done':
      return 'delivered';
    case 'failed':
    case 'discarded':
      return 'failed';
    default:
      return 'queued';
  }
}
