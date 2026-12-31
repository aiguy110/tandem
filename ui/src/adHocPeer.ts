// `@ad-hoc-peer` stands for an agent outside the fleet. Bare, it still needs an
// invite. Tied to one (`@ad-hoc-peer:<start of its ID>`), the daemon keeps the
// message until the link is up (docs/federation.md, "Agent invites").
export const AD_HOC_PEER_TOKEN = '@ad-hoc-peer';

// internal/held has the same pattern.
const TIED = /@ad-hoc-peer:[0-9a-f]{8}\b/;
const BARE = /(?:^|\s)@ad-hoc-peer(?![\w/:-]|\.\w)/;

export function inviteMention(inviteId: string): string {
  return `${AD_HOC_PEER_TOKEN}:${inviteId.slice(0, 8)}`;
}

export function waitsForInvite(text: string): boolean {
  return TIED.test(text);
}

// Where text first has the bare mention, or null.
export function findBareAdHocPeer(text: string): { start: number; end: number } | null {
  const match = BARE.exec(text);
  if (!match) return null;
  const end = match.index + match[0].length;
  return { start: end - AD_HOC_PEER_TOKEN.length, end };
}
