// Messaging link groups for the sessions rail (docs/ui.md "Linked sessions").
// A group is a connected component of messaging links among top-level
// sessions, links taken as undirected. Subagent children never count: they
// stay nested under their parent and travel with it.

import type { AgentAddress, FederationHost } from './wire';
import { hostNodeId, sessionRoute } from './messaging';

export interface LinkSession {
  id: string;
  name: string;
  hostId?: string;
  parentId?: string;
  subagent?: unknown;
  linkedFrom?: { from: AgentAddress; paused?: boolean }[];
}

// A directed grant between two rail sessions: `from` may message `to`.
export interface LinkEdge { from: string; to: string; paused: boolean }

// A peer of one row, with which directions the pair may message.
export interface LinkPeer {
  id: string;
  // The row may message the peer / the peer may message the row.
  sends: boolean;
  receives: boolean;
  // Every link between the pair is paused.
  paused: boolean;
}

export interface LinkGroup {
  key: string;
  // Palette index: stable while the group keeps its smallest member.
  color: number;
  members: string[];
}

export interface LinkGroups {
  groupOf: Map<string, LinkGroup>;
  peersOf: Map<string, LinkPeer[]>;
}

export const LINK_PALETTE_SIZE = 6;

const LOCAL_HOST = 'local';

export function railHost(session: { hostId?: string }): string {
  return session.hostId ?? LOCAL_HOST;
}

function hashColor(key: string): number {
  let hash = 0;
  for (let i = 0; i < key.length; i++) hash = (hash * 31 + key.charCodeAt(i)) | 0;
  return Math.abs(hash) % LINK_PALETTE_SIZE;
}

export function linkEdges(sessions: Record<string, LinkSession>, hosts: FederationHost[]): LinkEdge[] {
  const byAddress = new Map<string, string>();
  const topLevel = Object.values(sessions).filter((session) => !session.parentId && !session.subagent);
  for (const session of topLevel) {
    const route = sessionRoute(session);
    byAddress.set(`${hostNodeId(hosts, route.hostId)}~${route.sessionId}`, session.id);
  }
  const edges: LinkEdge[] = [];
  for (const session of topLevel) {
    for (const peer of session.linkedFrom ?? []) {
      // Unknown senders are closed sessions or subagents: neither is drawn.
      const from = byAddress.get(`${peer.from.host}~${peer.from.agent}`);
      if (from && from !== session.id) edges.push({ from, to: session.id, paused: !!peer.paused });
    }
  }
  return edges;
}

export function linkGroups(sessions: Record<string, LinkSession>, hosts: FederationHost[]): LinkGroups {
  const edges = linkEdges(sessions, hosts);
  const parent = new Map<string, string>();
  const root = (id: string): string => {
    let at = id;
    while (parent.has(at) && parent.get(at) !== at) at = parent.get(at)!;
    // Path compression keeps chains short for large groups.
    let walk = id;
    while (walk !== at) {
      const next = parent.get(walk)!;
      parent.set(walk, at);
      walk = next;
    }
    return at;
  };
  const peers = new Map<string, Map<string, LinkPeer>>();
  const peerOf = (id: string, other: string): LinkPeer => {
    const byPeer = peers.get(id) ?? new Map<string, LinkPeer>();
    peers.set(id, byPeer);
    const entry = byPeer.get(other) ?? { id: other, sends: false, receives: false, paused: true };
    byPeer.set(other, entry);
    return entry;
  };
  for (const edge of edges) {
    for (const id of [edge.from, edge.to]) if (!parent.has(id)) parent.set(id, id);
    const a = root(edge.from);
    const b = root(edge.to);
    if (a !== b) parent.set(a < b ? b : a, a < b ? a : b);
    const out = peerOf(edge.from, edge.to);
    out.sends = true;
    out.paused &&= edge.paused;
    const back = peerOf(edge.to, edge.from);
    back.receives = true;
    back.paused &&= edge.paused;
  }
  const members = new Map<string, string[]>();
  for (const id of parent.keys()) {
    const key = root(id);
    members.set(key, [...(members.get(key) ?? []), id]);
  }
  const groupOf = new Map<string, LinkGroup>();
  for (const ids of members.values()) {
    const key = ids.reduce((min, id) => (id < min ? id : min));
    const group = { key, color: hashColor(key), members: ids };
    for (const id of ids) groupOf.set(id, group);
  }
  const peersOf = new Map([...peers].map(([id, byPeer]) => [id, [...byPeer.values()]]));
  return { groupOf, peersOf };
}

// The rail order with each group's members on one host docked together at
// the position of the highest of them; the rest keep their relative order.
// Members on other hosts sit in their own host's section and are unaffected.
export function dockOrder(ids: string[], groupOf: Map<string, LinkGroup>, hostOf: (id: string) => string): string[] {
  const blocks = new Map<string, string[]>();
  for (const id of ids) {
    const group = groupOf.get(id);
    if (!group) continue;
    const key = `${group.key}\u0000${hostOf(id)}`;
    blocks.set(key, [...(blocks.get(key) ?? []), id]);
  }
  const placed = new Set<string>();
  const docked: string[] = [];
  for (const id of ids) {
    if (placed.has(id)) continue;
    const group = groupOf.get(id);
    const block = group ? blocks.get(`${group.key}\u0000${hostOf(id)}`)! : [id];
    for (const member of block) {
      placed.add(member);
      docked.push(member);
    }
  }
  return docked;
}

// The same-host members docked with `id` (itself included), in rail order.
export function dockedBlock(id: string, ids: string[], groupOf: Map<string, LinkGroup>, hostOf: (id: string) => string): string[] {
  const group = groupOf.get(id);
  if (!group) return [id];
  return ids.filter((other) => groupOf.get(other) === group && hostOf(other) === hostOf(id));
}
