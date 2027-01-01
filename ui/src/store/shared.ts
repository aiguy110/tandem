import type { StoreApi } from 'zustand';
import type { StoreState } from '../store';
import type { ClientMsg, ServerMsg } from '../wire';

export interface AckResult {
  recoveryId?: string;
  sessionId?: string;
  // dashboard_spawn: the new session's `@session:` reference.
  ref?: string;
  error?: string;
  promptId?: string;
  disposition?: 'started' | 'queued' | 'steered';
  position?: number;
  cleared?: number;
  // quick_send: the message's inbox state.
  state?: string;
}

export const LOCAL_HOST_ID = 'local';

// Never put the synthesized local ID on the wire: an older daemon sees the
// exact commands it has always seen. Federation-aware parents may explicitly
// include their local host in the hosts list, so normalize that shape too.
export function isLocalHost(hostId: string | undefined): boolean {
  return !hostId || hostId === LOCAL_HOST_ID;
}

export const PROMPT_ACK_TIMEOUT_MS = 15_000;

// Features share the same Zustand state, command stream and correlation IDs.
export interface StoreContext {
  get: StoreApi<StoreState>['getState'];
  set: StoreApi<StoreState>['setState'];
  send: (msg: ClientMsg) => boolean;
  nextCorr: () => string;
  pendingAcks: Map<string, (result: AckResult) => void>;
  inFlightSpawns: Set<string>;
  routeFor: (sessionId: string) => { hostId?: string; sessionId: string };
}

export type MessageOf<K, M = ServerMsg> = M extends { t: string } ? K extends M['t'] ? M : never : never;
export type MessageHandlers = { [K in ServerMsg['t']]?: (msg: MessageOf<K>) => void };
export type AckMessage = MessageOf<'ack'>;
export type PendingReply = Map<string, { reject: (error: Error) => void }>;
