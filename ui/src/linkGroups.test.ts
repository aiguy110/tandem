import { describe, expect, it } from 'vitest';
import { dockOrder, dockedBlock, linkGroups, railHost } from './linkGroups';
import type { LinkSession } from './linkGroups';
import type { FederationHost } from './wire';

const hosts = [
  { id: 'local', name: 'This host', local: true, nodeId: 'node-local' },
  { id: 'remote', name: 'Remote', status: 'connected', nodeId: 'node-remote' },
] as FederationHost[];

const local = (id: string, linkedFrom: LinkSession['linkedFrom'] = [], extra: Partial<LinkSession> = {}): LinkSession => ({ id, name: id, linkedFrom, ...extra });
const from = (agent: string, host = 'node-local', paused = false) => ({ from: { host, agent }, paused });

describe('linkGroups', () => {
  it('groups transitively linked sessions and docks same-host members at the highest one', () => {
    const sessions: Record<string, LinkSession> = {
      a: local('a'),
      b: local('b'),
      c: local('c', [from('e')]),
      d: local('d'),
      e: local('e', [from('a')]),
    };
    const { groupOf, peersOf } = linkGroups(sessions, hosts);
    expect(groupOf.get('a')).toBe(groupOf.get('c'));
    expect(groupOf.get('a')?.members.sort()).toEqual(['a', 'c', 'e']);
    expect(groupOf.has('b')).toBe(false);
    expect(peersOf.get('e')).toEqual([
      { id: 'c', sends: true, receives: false, paused: false },
      { id: 'a', sends: false, receives: true, paused: false },
    ]);
    const hostOf = (id: string) => railHost(sessions[id]);
    const docked = dockOrder(['a', 'b', 'c', 'd', 'e'], groupOf, hostOf);
    expect(docked).toEqual(['a', 'c', 'e', 'b', 'd']);
    expect(dockedBlock('e', docked, groupOf, hostOf)).toEqual(['a', 'c', 'e']);
  });

  it('marks a pair paused only when every link between them is paused', () => {
    const sessions = { a: local('a', [from('b', 'node-local', true)]), b: local('b', [from('a')]) };
    expect(linkGroups(sessions, hosts).peersOf.get('a')).toEqual([{ id: 'b', sends: true, receives: true, paused: false }]);
    const paused = { a: local('a', [from('b', 'node-local', true)]), b: local('b') };
    expect(linkGroups(paused, hosts).peersOf.get('a')).toEqual([{ id: 'b', sends: false, receives: true, paused: true }]);
  });

  it('links across hosts without docking members on different hosts together', () => {
    const sessions: Record<string, LinkSession> = {
      a: local('a', [from('x', 'node-remote')]),
      b: local('b'),
      'fed~remote~x': { id: 'fed~remote~x', name: 'x', hostId: 'remote' },
      'fed~remote~y': { id: 'fed~remote~y', name: 'y', hostId: 'remote', linkedFrom: [from('b')] },
    };
    const { groupOf } = linkGroups(sessions, hosts);
    expect(groupOf.get('a')).toBe(groupOf.get('fed~remote~x'));
    expect(groupOf.get('a')).not.toBe(groupOf.get('b'));
    const hostOf = (id: string) => railHost(sessions[id]);
    expect(dockedBlock('a', ['a', 'b'], groupOf, hostOf)).toEqual(['a']);
  });

  it('ignores subagents and senders that are no longer in the rail', () => {
    const sessions = {
      a: local('a', [from('child'), from('gone')]),
      child: local('child', [], { parentId: 'a' }),
    };
    expect(linkGroups(sessions, hosts).groupOf.size).toBe(0);
  });
});
