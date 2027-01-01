import { NEW_REPO_SESSION_PREFIX } from '../newRepoSession';
import { NEW_PADDLER_SESSION_PREFIX } from '../newPaddlerSession';
import { type ClientMsg, type PromptBlock, MAX_CLIENT_MESSAGE_BYTES } from '../wire';
import type { StoreState } from '../store';
import { type StoreContext, type MessageHandlers, type AckResult, PROMPT_ACK_TIMEOUT_MS } from './shared';
import type { HoldMessage } from './messaging';

// Browser-owned prompt attachments. Files and object URLs intentionally stay
// in memory: the daemon owns the uploaded asset, while this state keeps an
// unfinished composer intact when its session pane unmounts and remounts.
export interface DraftAttachment {
  localId: string;
  file: File;
  previewUrl?: string;
  status: 'uploading' | 'ready' | 'error';
  uploadProgress?: number;
  asset?: Extract<PromptBlock, { type: 'image' }>;
  uploadPath?: string;
  error?: string;
}

const RATE_LIMIT_ACK_TIMEOUT_MS = 5_000;

export interface PromptProgress { corrId: string; phase: string; startedAt: number }

// Prompt drafts are deliberately browser-owned. Unlike queued or submitted
// prompts, they have not reached the daemon yet, so keeping them here also
// makes a daemon restart harmless to an in-progress composition.
const DRAFTS_STORAGE_KEY = 'tandem.promptDrafts';
export const initialDrafts = (): Record<string, string> => {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(DRAFTS_STORAGE_KEY) ?? '{}');
    if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return {};
    return Object.fromEntries(
      Object.entries(saved).filter((entry): entry is [string, string] =>
        typeof entry[0] === 'string' && typeof entry[1] === 'string'),
    );
  } catch {
    return {};
  }
};
export const saveDrafts = (drafts: Record<string, string>): void => {
  try {
    localStorage.setItem(DRAFTS_STORAGE_KEY, JSON.stringify(drafts));
  } catch {
    // Drafting still works when browser storage is unavailable.
  }
};

export interface PromptStore {
  promptTimeouts: Record<string, boolean>;
  // Per session, the prompt awaiting its ack while the daemon spawns the
  // agents its `@new-repo-session:` and `@new-paddler-session:` references
  // name, with the latest phase.
  promptProgress: Record<string, PromptProgress>;
  // Unsent prompt drafts, keyed by sessionId. Lives here (not in the pane's local
  // state) so a draft survives tab switches and agent switches, which remount the
  // TranscriptPane.
  drafts: Record<string, string>;
  draftAttachments: Record<string, DraftAttachment[]>;
  // keepDraft: the prompt did not come from this session's composer (e.g. a
  // message sent on from another session), so leave its draft alone.
  prompt: (sessionId: string, input: string | PromptBlock[], opts?: { keepDraft?: boolean }) => Promise<AckResult>;
  // Keeps a prompt on its host until the invites it mentions are redeemed.
  // Clears the draft it came from, like prompt.
  holdPrompt: (sessionId: string, input: string | PromptBlock[]) => Promise<AckResult>;
  /** includeQueue appends the session's queued prompts and removes them from the queue. */
  steer: (sessionId: string, input: string | PromptBlock[], opts?: { includeQueue?: boolean }) => Promise<AckResult>;
  aside: (sessionId: string, question: string) => Promise<AckResult>;
  removeQueuedPrompt: (sessionId: string, promptId: string) => Promise<AckResult>;
  clearPromptQueue: (sessionId: string) => Promise<AckResult>;
  setRateLimitAutoContinue: (sessionId: string, enabled: boolean, message?: string) => Promise<AckResult>;
  interruptAndClearQueue: (sessionId: string) => Promise<AckResult>;
  setDraft: (sessionId: string, text: string) => void;
}

export function createPromptsStore({ get, set, send, nextCorr, pendingAcks, routeFor }: StoreContext, holdMessage: HoldMessage) {
  const promptCommands = new Map<string, ClientMsg>();
  const promptAttempts = new Map<string, { sessionId: string; baseline: number; blocks: PromptBlock[]; queueIds: Set<string>; accept: () => void; aside: boolean }>();
  // Restarts a pending prompt's ack timeout: progress shows the daemon is still
  // working on it (spawning agents), so it has not been lost.
  const promptAckKeepalives = new Map<string, () => void>();

  function clearPromptProgress(sessionId: string, corrId: string): void {
    set(st => {
      if (st.promptProgress[sessionId]?.corrId !== corrId) return st;
      const promptProgress = { ...st.promptProgress };
      delete promptProgress[sessionId];
      return { promptProgress };
    });
  }

  function registerPromptAck(corrId: string, resolve: (result: AckResult) => void, onAccepted: () => void, sessionId: string, input: string | PromptBlock[], aside = false): void {
    const view = get().sessions[sessionId];
    const blocks: PromptBlock[] = typeof input === 'string' ? [{ type: 'text', text: input }] : input;
    promptAttempts.set(corrId, { sessionId, baseline: view?.lastSeq ?? 0, blocks, queueIds: new Set(view?.queuedPrompts.map(p => p.id)), accept: onAccepted, aside });
    // Spawning the referenced agents happens before the daemon acks the prompt
    // and can take many seconds; show that it started right away.
    if (!aside && blocks.some((b) => {
      const text = b.type === 'text' ? b.text : b.type === 'quote' ? b.comment : undefined;
      return !!text && (text.includes(NEW_REPO_SESSION_PREFIX) || text.includes(NEW_PADDLER_SESSION_PREFIX));
    })) {
      set(st => ({ promptProgress: { ...st.promptProgress, [sessionId]: { corrId, phase: 'Spawning new agent…', startedAt: Date.now() } } }));
    }
    promptAckKeepalives.set(corrId, () => {
      window.clearTimeout(timer);
      timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
    });
    let retries = 0;
    const check = () => {
      if (!pendingAcks.has(corrId)) return;
      const command = promptCommands.get(corrId);
      if (command && get().conn === 'connected' && retries < 2) {
        retries++;
        console.info('Retrying unconfirmed prompt', { corrId, sessionId, retries });
        send(command);
        timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
        return;
      }
      set(st => ({ promptTimeouts: { ...st.promptTimeouts, [corrId]: true } }));
      promptAckKeepalives.delete(corrId);
      clearPromptProgress(sessionId, corrId);
      console.warn('Prompt confirmation timed out', { corrId, sessionId });
      resolve({ error: 'Prompt confirmation timed out. Check the queue before retrying.', recoveryId: corrId });
    };
    let timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
    pendingAcks.set(corrId, (result) => {
      window.clearTimeout(timer);
      promptAttempts.delete(corrId);
      promptCommands.delete(corrId);
      promptAckKeepalives.delete(corrId);
      clearPromptProgress(sessionId, corrId);
      set(st => ({ promptTimeouts: { ...st.promptTimeouts, [corrId]: false } }));
      if (!result.error) onAccepted();
      resolve(result);
    });
  }

  const sendPromptCommand = (corrId: string, command: ClientMsg) => {
    const message = { ...command, requestId: crypto.randomUUID() } as ClientMsg;
    // An oversized frame makes the daemon close the socket, and unacked prompts
    // are resent on every reconnect, so sending it would loop forever.
    // 1 KiB headroom covers the clientTs the transport adds.
    const bytes = new TextEncoder().encode(JSON.stringify(message)).length;
    if (bytes > MAX_CLIENT_MESSAGE_BYTES - 1024) {
      const ack = pendingAcks.get(corrId);
      pendingAcks.delete(corrId);
      console.warn('Prompt too large to send', { corrId, bytes });
      ack?.({ error: `Prompt is ${(bytes / 2 ** 20).toFixed(1)} MiB; the daemon accepts up to ${MAX_CLIENT_MESSAGE_BYTES / 2 ** 20} MiB per message. Attach it as a file instead.` });
      return;
    }
    promptCommands.set(corrId, message);
    send(message);
  };

  // Reconcile after both live updates and reconnect snapshots. Old identical chat
  // messages and pre-existing queue entries cannot confirm a new attempt.
  function reconcilePromptDelivery(state: StoreState): void {
    for (const [corrId, attempt] of promptAttempts) {
      const view = state.sessions[attempt.sessionId];
      if (!view) continue;
      const same = (blocks: PromptBlock[]) => JSON.stringify(blocks) === JSON.stringify(attempt.blocks);
      const delivered = view.events.some(({ seq, event }) => seq > attempt.baseline && (
        attempt.aside
          ? event.kind === 'aside_started' && same([{ type: 'text', text: event.question }])
          : event.kind === 'user_message' && same(event.blocks ?? [{ type: 'text', text: event.text ?? '' }])
      ));
      const queued = !attempt.aside && view.queuedPrompts.some(p => !attempt.queueIds.has(p.id) && same(p.blocks));
      if (!delivered && !queued) continue;
      console.info('Prompt delivery reconciled', { corrId, sessionId: attempt.sessionId, queued });
      pendingAcks.get(corrId)?.({ sessionId: attempt.sessionId });
      pendingAcks.delete(corrId);
    }
  }

  const messages = {
    prompt_progress(msg) {
      const attempt = msg.corrId ? promptAttempts.get(msg.corrId) : undefined;
      if (!msg.corrId || !attempt) return;
      promptAckKeepalives.get(msg.corrId)?.();
      const corrId = msg.corrId;
      set((st) => {
        const current = st.promptProgress[attempt.sessionId];
        if (current?.corrId === corrId && current.phase === msg.phase) return st;
        return { promptProgress: { ...st.promptProgress, [attempt.sessionId]: { corrId, phase: msg.phase, startedAt: current?.corrId === corrId ? current.startedAt : Date.now() } } };
      });
    },
    prompt_queue(msg) {
      set((st) => {
        const agent = st.sessions[msg.sessionId];
        if (!agent) return st;
        return { sessions: { ...st.sessions, [msg.sessionId]: { ...agent, queuedPrompts: msg.queuedPrompts } } };
      });
    },
  } satisfies MessageHandlers;

  const state: Omit<PromptStore, 'drafts'> = {
    promptTimeouts: {},
    promptProgress: {},
    draftAttachments: {},
    prompt: (sessionId, input, opts) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        const draft = get().drafts[sessionId];
        registerPromptAck(corrId, resolve, opts?.keepDraft ? () => {} : () => set((st) => st.drafts[sessionId] === draft ? ({ drafts: { ...st.drafts, [sessionId]: '' } }) : st), sessionId, input);
        sendPromptCommand(corrId, typeof input === 'string'
          ? { t: 'prompt', sessionId, text: input, corrId }
          : { t: 'prompt', sessionId, blocks: input, corrId });
      }),
    holdPrompt: async (sessionId, input) => {
      const draft = get().drafts[sessionId];
      const { hostId, sessionId: id } = routeFor(sessionId);
      try {
        await holdMessage({ sessionId: id }, typeof input === 'string' ? { text: input } : { blocks: input }, hostId);
      } catch (err) {
        return { error: (err as Error).message };
      }
      set((st) => (st.drafts[sessionId] === draft ? { drafts: { ...st.drafts, [sessionId]: '' } } : st));
      return {};
    },
    steer: (sessionId, input, opts) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        const draft = get().drafts[sessionId];
        registerPromptAck(corrId, resolve, () => set((st) => st.drafts[sessionId] === draft ? ({ drafts: { ...st.drafts, [sessionId]: '' } }) : st), sessionId, input);
        const includeQueue = opts?.includeQueue ? { includeQueue: true } : {};
        sendPromptCommand(corrId, typeof input === 'string'
          ? { t: 'steer', sessionId, text: input, corrId, ...includeQueue }
          : { t: 'steer', sessionId, blocks: input, corrId, ...includeQueue });
      }),
    aside: (sessionId, question) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        const draft = get().drafts[sessionId];
        registerPromptAck(corrId, resolve, () => set((st) => st.drafts[sessionId] === draft ? ({ drafts: { ...st.drafts, [sessionId]: '' } }) : st), sessionId, question, true);
        sendPromptCommand(corrId, { t: 'aside', sessionId, text: question, corrId });
      }),
    removeQueuedPrompt: (sessionId, promptId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'remove_queued_prompt', sessionId, promptId, corrId });
      }),
    clearPromptQueue: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'clear_prompt_queue', sessionId, corrId });
      }),
    setRateLimitAutoContinue: (sessionId, enabled, message) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        const timer = window.setTimeout(() => {
          if (!pendingAcks.delete(corrId)) return;
          resolve({ sessionId, error: 'Wake-up confirmation timed out. The schedule may still have been saved; refresh to verify before retrying.' });
        }, RATE_LIMIT_ACK_TIMEOUT_MS);
        pendingAcks.set(corrId, (result) => {
          window.clearTimeout(timer);
          resolve(result);
        });
        send({ t: 'set_rate_limit_auto_continue', sessionId, enabled, message, corrId });
      }),
    interruptAndClearQueue: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'interrupt_and_clear_queue', sessionId, corrId });
      }),
    setDraft: (sessionId, text) => set((st) => ({ drafts: { ...st.drafts, [sessionId]: text } })),
  };

  return {
    state,
    messages,
    reconcilePromptDelivery,
    resend: () => {
      for (const command of promptCommands.values()) send(command);
    },
  };
}
