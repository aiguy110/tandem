import { controllableHosts, sessionRoute } from '../messaging';
import type {
  QuickSendAttachment,
  AgentAddress,
  AgentLink,
  AgentLinkInput,
  HeldMessage,
  InviteAgent,
  CreatedInvite,
  InviteInfo,
  InvitePreview,
  CreatedPairing,
  HostLinkAccess,
  HostLinkInfo,
  HostLinkLevel,
  HostLinkList,
  HostPreview,
  InviteTerms,
  RelayConfig,
  RelayStatus,
  SessionLineage,
  StartedSession,
  PaddlerSettings,
  ClientMsg,
  PromptBlock,
} from '../wire';
import { type StoreContext, type MessageHandlers, type MessageOf, type AckMessage, type AckResult, LOCAL_HOST_ID, isLocalHost } from './shared';
import type { SessionView } from './sessions';

// One agent's inbound messaging links as last reported by its host.
export interface AgentLinksState {
  links: AgentLink[];
  listed: boolean;
  card: string;
}

// A little over the daemon's own limit for reaching the other host.
const INVITE_TIMEOUT_MS = 110_000;

// The rail session for a host-local session ID that host named (in a
// notification, an automation run, …).
export function hostSession(sessions: Record<string, SessionView>, hostId: string | undefined, sessionId: string): SessionView | undefined {
  if (isLocalHost(hostId)) return sessions[sessionId];
  return sessions[`fed~${hostId}~${sessionId}`]
    ?? Object.values(sessions).find((session) => {
      const route = sessionRoute(session);
      return route.sessionId === sessionId && route.hostId === hostId;
    });
}

export interface MessagingStore {
  // Agent messaging, both daemon-owned: inbound links per agent (keyed by rail
  // session ID, hydrated by list_agent_links and agent_links broadcasts) and
  // each host's kill-switch flag (keyed by host ID; absent = not yet known).
  agentLinks: Record<string, AgentLinksState>;
  messagingPausedByHost: Record<string, boolean>;
  // Likewise, bumped by its invites_changed.
  inviteVersions: Record<string, number>;
  // Agent messaging. Commands are routed to the host that owns the agent (a
  // rail ID is parent-namespaced; the daemon wants the host-local ID plus
  // hostId, with hostId omitted for the local daemon).
  fetchAgentLinks: (sessionId: string) => void;
  setAgentLink: (sessionId: string, link: AgentLinkInput) => Promise<AckResult>;
  deleteAgentLink: (sessionId: string, from: AgentAddress, scope?: 'session') => Promise<AckResult>;
  setAgentListed: (sessionId: string, listed: boolean) => Promise<AckResult>;
  // The session on a host that sent ('out') or was given ('in') a message.
  findMessageSession: (hostId: string, id: string, direction: 'in' | 'out') => Promise<AckResult>;
  // Who started a session and asked it for work, from its own host, and the
  // sessions on another host that it (`from`) started.
  requestSessionLineage: (sessionId: string, signal?: AbortSignal) => Promise<SessionLineage>;
  requestStartedSessions: (from: AgentAddress, hostId: string, signal?: AbortSignal) => Promise<StartedSession[]>;
  refreshMessagingState: (hostId?: string) => void;
  // Pauses/resumes messaging on every host this Tandem has operate on.
  setMessagingPaused: (paused: boolean) => Promise<AckResult>;
  // Invites to agents outside the fleet. A ticket or phrase is a credential:
  // callers keep it in component state only.
  listInvites: (hostId?: string, agent?: InviteAgent, signal?: AbortSignal) => Promise<InviteInfo[]>;
  createInvite: (agent: InviteAgent, terms: InviteTerms & { phrase?: boolean }, hostId?: string) => Promise<CreatedInvite>;
  // Reads what a ticket offers without using it up.
  checkInvite: (ticket: string, hostId?: string, signal?: AbortSignal) => Promise<InvitePreview>;
  redeemInvite: (ticket: string, agent: InviteAgent, terms: InviteTerms & { alias?: string }, hostId?: string) => Promise<InviteInfo>;
  revokeInvite: (inviteId: string, hostId?: string) => Promise<InviteInfo>;
  listHeldMessages: (hostId?: string, signal?: AbortSignal) => Promise<HeldMessage[]>;
  removeHeldMessage: (id: string, hostId?: string) => Promise<unknown>;
  // Waits for another invite instead of the one mentioned as token; without
  // one, retries a failed message.
  resumeHeldMessage: (id: string, invite?: { token: string; inviteId: string }, hostId?: string) => Promise<HeldMessage>;
  // Pairs this host with one outside its fleet. The ticket is a credential, as above.
  createHostPairing: (terms: HostLinkAccess & { phrase?: boolean }) => Promise<CreatedPairing>;
  checkHostPairing: (ticket: string, signal?: AbortSignal) => Promise<HostPreview>;
  redeemHostPairing: (ticket: string, terms: HostLinkAccess) => Promise<HostLinkInfo>;
  // Agrees to pair with the host that used a phrase made here.
  confirmHostPairing: (hostLinkId: string) => Promise<HostLinkInfo>;
  listHostLinks: (signal?: AbortSignal) => Promise<HostLinkList>;
  // Changes what the other host may do on this one.
  setHostLinkGrants: (hostLinkId: string, grants: HostLinkLevel) => Promise<HostLinkInfo>;
  // Ends a link, withdraws an unredeemed ticket, or gives up a move.
  unpairHost: (hostLinkId: string) => Promise<HostLinkInfo>;
  removeHost: (peerHost: string) => Promise<string>;
  // Asks a parent or child to replace the fleet link with it by a pairing.
  moveHostLink: (peerHost: string, terms: HostLinkAccess) => Promise<HostLinkInfo>;
  // Reads the host's Iroh relays, or saves and applies new ones.
  requestRelaySettings: (hostId?: string, relays?: RelayConfig, signal?: AbortSignal) => Promise<RelayStatus>;
}

export function createMessagingStore({ get, set, send, nextCorr, pendingAcks, routeFor }: StoreContext) {
  // telegram_admin, people_admin, dashboard_access and lineage requests in flight.
  const pendingAdmin = new Map<string | undefined, AdminReply>();

  const requestAdmin: AdminRequests['requestAdmin'] = <T,>(label: string, request: AdminCommand, signal?: AbortSignal, timeoutMs = 30_000) => new Promise<T>((resolve, reject) => {
    signal?.throwIfAborted();
    const corrId = nextCorr();
    const finish = (result?: unknown, error?: string) => {
      pendingAdmin.delete(corrId);
      clearTimeout(timeout);
      signal?.removeEventListener('abort', abort);
      if (result) resolve(result as T);
      else reject(new Error(error ?? `${label} request failed`));
    };
    const abort = () => finish(undefined, `${label} request cancelled`);
    const timeout = setTimeout(() => finish(undefined, `${label} request timed out`), timeoutMs);
    signal?.addEventListener('abort', abort, { once: true });
    pendingAdmin.set(corrId, finish);
    if (!send({ ...request, corrId })) finish(undefined, 'Not connected to Tandem');
  });
  // IDs of messages whose hold was not confirmed. Sending the same message
  // again reuses its ID, so the daemon does not keep, and send, two of them.
  const unconfirmedHolds = new Map<string, string>();
  const holdMessage: HoldMessage = async (agent, message, hostId) => {
    const key = JSON.stringify([hostId, agent, { ...message, attachments: message.attachments?.map((file) => file.name) }]);
    const id = unconfirmedHolds.get(key) ?? crypto.randomUUID();
    unconfirmedHolds.set(key, id);
    try {
      const held = await requestAdmin<HeldMessage>('Waiting message', { t: 'hold_message', id, ...agent, ...message, ...(isLocalHost(hostId) ? {} : { hostId }) });
      unconfirmedHolds.delete(key);
      return held;
    } catch (err) {
      console.warn('Could not hold a message for an invite', { id, hostId, error: (err as Error).message });
      if ((err as Error).message.endsWith('not implemented yet')) throw new Error('Tandem on that host is too old to keep a message until an invite is redeemed. Update it first.');
      throw err;
    }
  };

  function finishAdmin(corrId: string | undefined) {
    return pendingAdmin.get(corrId);
  }

  const settleInvite = (msg: MessageOf<'invite_redeem' | 'invite_revoke'>) => {
    pendingAdmin.get(msg.corrId)?.(msg.invite);
  };

  const settleHeldMessage = (msg: MessageOf<'hold_message' | 'held_resume'>) => {
    pendingAdmin.get(msg.corrId)?.(msg.held);
  };

  const settleHostLink = (msg: MessageOf<'host_pair_redeem' | 'host_pair_confirm' | 'host_link_access' | 'host_link_unpair' | 'host_move'>) => {
    pendingAdmin.get(msg.corrId)?.(msg.link);
  };

  const messages = {
    agent_links(msg) {
      set((st) => ({ agentLinks: { ...st.agentLinks, [msg.sessionId]: { links: msg.links ?? [], listed: msg.listed !== false, card: msg.card ?? '' } } }));
    },
    messaging_state(msg) {
      const hostId = msg.hostId ?? LOCAL_HOST_ID;
      set((st) => (st.messagingPausedByHost[hostId] === !!msg.paused
        ? st
        : { messagingPausedByHost: { ...st.messagingPausedByHost, [hostId]: !!msg.paused } }));
    },
    invite_create(msg) {
      pendingAdmin.get(msg.corrId)?.({ ticket: msg.ticket, phrase: msg.phrase, invite: msg.invite });
    },
    invite_check(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.preview);
    },
    invite_redeem: settleInvite,
    invite_revoke: settleInvite,
    hold_message: settleHeldMessage,
    held_resume: settleHeldMessage,
    held_messages(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.messages ?? []);
    },
    held_remove(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.ok);
    },
    host_pair_create(msg) {
      pendingAdmin.get(msg.corrId)?.({ ticket: msg.ticket, phrase: msg.phrase, link: msg.link });
    },
    host_pair_check(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.preview);
    },
    host_pair_redeem: settleHostLink,
    host_pair_confirm: settleHostLink,
    host_link_access: settleHostLink,
    host_link_unpair: settleHostLink,
    host_move: settleHostLink,
    host_links(msg) {
      pendingAdmin.get(msg.corrId)?.({ links: msg.links ?? [], treeLinks: msg.treeLinks ?? [] });
    },
    host_remove(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.peerHost);
    },
    invite_list(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.invites ?? []);
    },
    relay_settings(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.relays);
    },
    invites_changed(msg) {
      set((st) => {
        const hostId = msg.hostId ?? LOCAL_HOST_ID;
        return { inviteVersions: { ...st.inviteVersions, [hostId]: (st.inviteVersions[hostId] ?? 0) + 1 } };
      });
    },
    session_lineage(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.lineage);
    },
    sessions_started(msg) {
      pendingAdmin.get(msg.corrId)?.(msg.started);
    },
  } satisfies MessageHandlers;

  function onAdminAck(msg: AckMessage): boolean {
    const adminPending = msg.corrId ? pendingAdmin.get(msg.corrId) : undefined;
    if (adminPending) {
      adminPending(undefined, msg.error);
      return true;
    }
    return false;
  }

  function disconnectAdmin(): void {
    for (const finish of pendingAdmin.values()) finish(undefined, 'Disconnected from Tandem');
  }

  const state: MessagingStore = {
    agentLinks: {},
    messagingPausedByHost: {},
    inviteVersions: {},
    fetchAgentLinks: (sessionId) => {
      const route = routeFor(sessionId);
      send({ t: 'list_agent_links', ...route });
    },
    setAgentLink: (sessionId, link) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'set_agent_link', ...routeFor(sessionId), link, corrId });
      }),
    deleteAgentLink: (sessionId, from, scope) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: scope === 'session' ? 'delete_session_link' : 'delete_agent_link', ...routeFor(sessionId), from, corrId });
      }),
    setAgentListed: (sessionId, listed) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          // The daemon broadcasts agent_links on success; re-read as well so a
          // host that does not (or an unsubscribed relay) still converges.
          if (!result.error) get().fetchAgentLinks(sessionId);
          resolve(result);
        });
        send({ t: 'set_agent_listed', ...routeFor(sessionId), listed, corrId });
      }),
    findMessageSession: (hostId, id, direction) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'find_message_session', id, direction, ...(isLocalHost(hostId) ? {} : { hostId }), corrId });
      }),
    requestSessionLineage: (sessionId, signal) =>
      requestAdmin<SessionLineage>('Lineage', { t: 'session_lineage', ...routeFor(sessionId) }, signal),
    requestStartedSessions: (from, hostId, signal) =>
      requestAdmin<StartedSession[]>('Started sessions', { t: 'sessions_started_by', from, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    refreshMessagingState: (hostId) => send(isLocalHost(hostId) ? { t: 'get_messaging_state' } : { t: 'get_messaging_state', hostId }),
    setMessagingPaused: async (paused) => {
      const targets = controllableHosts(get().hosts);
      if (targets.length === 0) return { error: 'no host allows changing messaging state' };
      const results = await Promise.all(targets.map((host) => new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          // The daemon follows an ack with a messaging_state broadcast; set it
          // here too so the indicator does not wait on that event.
          if (!result.error) set((st) => ({ messagingPausedByHost: { ...st.messagingPausedByHost, [host.id]: paused } }));
          resolve(result);
        });
        send(isLocalHost(host.id)
          ? { t: 'set_messaging_paused', paused, corrId }
          : { t: 'set_messaging_paused', paused, hostId: host.id, corrId });
      })));
      return results.find((result) => result.error) ?? {};
    },
    listInvites: (hostId, agent, signal) =>
      requestAdmin<InviteInfo[]>('Invites', { t: 'invite_list', ...agent, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    createInvite: (agent, terms, hostId) =>
      requestAdmin('Invite', { t: 'invite_create', ...agent, ...terms, ...(isLocalHost(hostId) ? {} : { hostId }) }, undefined, INVITE_TIMEOUT_MS),
    checkInvite: (ticket, hostId, signal) =>
      requestAdmin<InvitePreview>('Invite', { t: 'invite_check', ticket, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal, INVITE_TIMEOUT_MS),
    redeemInvite: (ticket, agent, terms, hostId) =>
      requestAdmin<InviteInfo>('Invite', { t: 'invite_redeem', ticket, ...agent, ...terms, ...(isLocalHost(hostId) ? {} : { hostId }) }, undefined, INVITE_TIMEOUT_MS),
    revokeInvite: (inviteId, hostId) =>
      requestAdmin<InviteInfo>('Invite', { t: 'invite_revoke', inviteId, ...(isLocalHost(hostId) ? {} : { hostId }) }),
    listHeldMessages: (hostId, signal) =>
      requestAdmin<HeldMessage[]>('Waiting messages', { t: 'held_messages', ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    removeHeldMessage: (id, hostId) =>
      requestAdmin('Waiting message', { t: 'held_remove', id, ...(isLocalHost(hostId) ? {} : { hostId }) }),
    resumeHeldMessage: (id, invite, hostId) =>
      requestAdmin<HeldMessage>('Waiting message', { t: 'held_resume', id, ...(invite ? { heldToken: invite.token, inviteId: invite.inviteId } : {}), ...(isLocalHost(hostId) ? {} : { hostId }) }),
    createHostPairing: (terms) => requestAdmin<CreatedPairing>('Pairing', { t: 'host_pair_create', ...terms }, undefined, INVITE_TIMEOUT_MS),
    checkHostPairing: (ticket, signal) => requestAdmin<HostPreview>('Pairing', { t: 'host_pair_check', ticket }, signal, INVITE_TIMEOUT_MS),
    redeemHostPairing: (ticket, terms) => requestAdmin<HostLinkInfo>('Pairing', { t: 'host_pair_redeem', ticket, ...terms }, undefined, INVITE_TIMEOUT_MS),
    confirmHostPairing: (hostLinkId) => requestAdmin<HostLinkInfo>('Pairing', { t: 'host_pair_confirm', hostLinkId }),
    listHostLinks: (signal) => requestAdmin<HostLinkList>('Paired hosts', { t: 'host_links' }, signal),
    setHostLinkGrants: (hostLinkId, grants) => requestAdmin<HostLinkInfo>('Access', { t: 'host_link_access', hostLinkId, grants }),
    unpairHost: (hostLinkId) => requestAdmin<HostLinkInfo>('Unpair', { t: 'host_link_unpair', hostLinkId }),
    removeHost: (peerHost) => requestAdmin<string>('Remove host', { t: 'host_remove', peerHost }),
    moveHostLink: (peerHost, terms) => requestAdmin<HostLinkInfo>('Move', { t: 'host_move', peerHost, ...terms }, undefined, INVITE_TIMEOUT_MS),
    requestRelaySettings: (hostId, relays, signal) =>
      requestAdmin<RelayStatus>('Relay settings', { t: 'relay_settings', ...(relays ? { relays } : {}), ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
  };

  return {
    state,
    messages,
    onAdminAck,
    disconnectAdmin,
    holdMessage,
    requestAdmin,
    finishAdmin,
  };
}

type AdminCommand = Extract<ClientMsg, { t: 'telegram_admin' | 'people_admin' | 'dashboard_access' | 'session_lineage' | 'sessions_started_by' | 'invite_create' | 'invite_check' | 'invite_redeem' | 'invite_list' | 'invite_revoke' | 'hold_message' | 'held_messages' | 'held_remove' | 'held_resume' | 'host_pair_create' | 'host_pair_check' | 'host_pair_redeem' | 'host_pair_confirm' | 'host_links' | 'host_link_access' | 'host_link_unpair' | 'host_move' | 'host_remove' | 'relay_settings' }>;
type AdminReply = (result?: unknown, error?: string) => void;

export interface AdminRequests {
  requestAdmin: <T>(label: string, request: AdminCommand, signal?: AbortSignal, timeoutMs?: number) => Promise<T>;
  finishAdmin: (corrId: string | undefined) => AdminReply | undefined;
}

export type HoldMessage = (
  agent: InviteAgent,
  message: { text?: string; blocks?: PromptBlock[]; attachments?: QuickSendAttachment[]; settings?: PaddlerSettings },
  hostId?: string,
) => Promise<HeldMessage>;
