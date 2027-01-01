import type { QuickSendPrefs, QuickSendRecord, QuickSendStatus, QuickSendTarget } from '../quickSend';
import type { QuickSendAttachment, HeldMessage, PaddlerSettings, ClientMsg } from '../wire';
import { type StoreContext, type MessageHandlers, type AckResult, isLocalHost, PROMPT_ACK_TIMEOUT_MS } from './shared';
import type { HoldMessage } from './messaging';

export interface QuickSendStore {
  // Quick send (docs/orchestration.md, "Quick send"): this daemon's target
  // preferences (null until listed) and this browser's sends, newest first.
  quickSendPrefs: QuickSendPrefs | null;
  quickSends: QuickSendRecord[];
  // Asks each target host what became of unsettled sends, whose
  // quick_send_status broadcast this browser may have missed.
  reconcileQuickSends: () => void;
  // Queues text in a paddler's inbox; resolves with the daemon's ack.
  // settings start a session of its own for the message instead of using the
  // paddler's defaults.
  quickSend: (target: QuickSendTarget, text: string, attachments?: QuickSendAttachment[], settings?: PaddlerSettings) => Promise<AckResult>;
  // The same for a text that waits for an invite.
  holdQuickSend: (target: QuickSendTarget, text: string, attachments?: QuickSendAttachment[], settings?: PaddlerSettings) => Promise<AckResult>;
  // key "" clears the default.
  setQuickSendDefault: (key: string) => Promise<AckResult>;
}

export function createQuickSendStore(
  { get, set, send, nextCorr, pendingAcks }: StoreContext,
  holdMessage: HoldMessage,
  quickSendStatus: (state: string | undefined) => QuickSendStatus,
  recentLimit: number,
) {
  // This browser's recent quick sends survive a reload; statuses settled while
  // it was closed stay as last seen.
  const QUICK_SEND_STORAGE_KEY = 'tandem.quickSends';

  function loadQuickSends(): QuickSendRecord[] {
    try {
      const saved: unknown = JSON.parse(localStorage.getItem(QUICK_SEND_STORAGE_KEY) ?? '[]');
      if (!Array.isArray(saved)) return [];
      // A send whose ack never arrived before the page closed.
      return (saved as QuickSendRecord[]).slice(0, recentLimit).map((record) => (record.status === 'sending'
        ? { ...record, status: 'failed', error: 'The page closed before the daemon confirmed this message; it may still have been queued.' }
        : record));
    } catch {
      return [];
    }
  }

  function saveQuickSends(records: QuickSendRecord[]): QuickSendRecord[] {
    const kept = records.slice(0, recentLimit);
    try {
      localStorage.setItem(QUICK_SEND_STORAGE_KEY, JSON.stringify(kept));
    } catch (error) {
      console.warn('Could not save recent quick sends', error);
    }
    return kept;
  }

  const messages = {
    quick_send_prefs(msg) {
      // Preferences live on the daemon this browser talks to; a federated
      // host's broadcast is for its own browsers.
      if (msg.hostId) return;
      set({ quickSendPrefs: { default: msg.default ?? '', recent: msg.recent ?? {} } });
    },
    quick_send_states(msg) {
      const states = msg.states ?? {};
      set((st) => {
        if (!st.quickSends.some((record) => states[record.id])) return st;
        return { quickSends: saveQuickSends(st.quickSends.map((record) => (states[record.id] ? { ...record, status: quickSendStatus(states[record.id]), error: undefined } : record))) };
      });
    },
    quick_send_status(msg) {
      // claimed means a session is handling it; retry and paused leave it queued.
      const status = quickSendStatus(msg.outcome);
      set((st) => {
        if (!st.quickSends.some((record) => record.id === msg.id)) return st;
        return { quickSends: saveQuickSends(st.quickSends.map((record) => (record.id === msg.id ? { ...record, status, error: undefined } : record))) };
      });
    },
  } satisfies MessageHandlers;

  const state: Omit<QuickSendStore, 'quickSends'> = {
    quickSendPrefs: null,
    reconcileQuickSends: () => {
      const byHost = new Map<string, string[]>();
      for (const record of get().quickSends) {
        if (record.status === 'delivered' || record.status === 'sending') continue;
        // Keys are "<hostId>/<slug>" and slugs have no slash.
        const hostId = record.key.slice(0, record.key.lastIndexOf('/'));
        byHost.set(hostId, [...(byHost.get(hostId) ?? []), record.id]);
      }
      for (const [hostId, ids] of byHost) {
        send({ t: 'quick_send_states', ids, ...(isLocalHost(hostId) ? {} : { hostId }), corrId: nextCorr() });
      }
    },
    quickSend: (target, text, attachments = [], settings) => new Promise<AckResult>((resolve) => {
      const id = crypto.randomUUID();
      const corrId = nextCorr();
      const command: ClientMsg = {
        ...(settings ? { t: 'quick_send_launch' as const, settings } : { t: 'quick_send' as const }), id, slug: target.slug, text,
        ...(attachments.length ? { attachments } : {}),
        ...(isLocalHost(target.hostId) ? {} : { hostId: target.hostId }), corrId,
      };
      const files = attachments.length ? `[${attachments.map((a) => a.name).join(', ')}]` : '';
      const preview = [text.trim(), files].filter(Boolean).join(' ').slice(0, 200);
      const record: QuickSendRecord = { id, key: target.key, name: target.name, hostLabel: target.hostLabel, preview, at: Date.now(), status: 'sending' };
      set((st) => ({ quickSends: saveQuickSends([record, ...st.quickSends]) }));
      const finish = (result: AckResult) => {
        if (settings && result.error?.endsWith('not implemented yet')) {
          result = { ...result, error: `Tandem on ${target.hostLabel} is too old for per-message session settings. Update it, or send with the paddler's defaults.` };
        }
        const status = result.error ? 'failed' as const : quickSendStatus(result.state);
        set((st) => ({ quickSends: saveQuickSends(st.quickSends.map((r) => (r.id === id ? { ...r, status, error: result.error } : r))) }));
        if (result.error) console.warn('Quick send failed', { id, target: target.key, error: result.error });
        else send({ t: 'quick_send_used', target: target.key });
        resolve(result);
      };
      // Acks are connection-scoped and the id makes a resend idempotent, so
      // an unconfirmed send is repeated before giving up.
      let resends = 0;
      const check = () => {
        if (!pendingAcks.has(corrId)) return;
        if (resends < 2) {
          resends++;
          console.info('Resending unconfirmed quick send', { id, resends });
          send(command);
          timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
          return;
        }
        pendingAcks.delete(corrId);
        finish({ error: 'The daemon did not confirm this message; it may still have been queued.' });
      };
      let timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
      pendingAcks.set(corrId, (result) => {
        window.clearTimeout(timer);
        finish(result);
      });
      send(command);
    }),
    holdQuickSend: async (target, text, attachments = [], settings) => {
      let held: HeldMessage;
      try {
        held = await holdMessage({ slug: target.slug }, { text, ...(attachments.length ? { attachments } : {}), ...(settings ? { settings } : {}) }, target.hostId);
      } catch (err) {
        return { error: (err as Error).message };
      }
      // It enters the inbox under the same ID, which then updates the record.
      const record: QuickSendRecord = { id: held.id, key: target.key, name: target.name, hostLabel: target.hostLabel, preview: text.trim().slice(0, 200), at: Date.now(), status: 'waiting' };
      set((st) => ({ quickSends: saveQuickSends([record, ...st.quickSends.filter((r) => r.id !== held.id)]) }));
      send({ t: 'quick_send_used', target: target.key });
      return {};
    },
    setQuickSendDefault: (key) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, resolve);
      send({ t: 'set_quick_send_default', target: key, corrId });
    }),
  };

  return {
    state,
    messages,
    loadQuickSends,
  };
}
