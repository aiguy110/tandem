import type { Approval, AttentionItem, AttentionUpdate } from '../wire';
import { isHidden, turnPlacement, type NotificationsOrder } from '../attentionLayout';
import type { StoreState } from '../store';
import type { StoreContext, MessageHandlers, AckResult } from './shared';
import { rankSessions, type SessionView } from './sessions';
import { agentBlockedOn } from './browser';
import { hostSession } from './messaging';

// Severity of a completed-turn notification, in ascending order of urgency.
// success = the agent finished its turn cleanly (green); attention = it needs
// user input, e.g. a pending approval or browser takeover (yellow); failure =
// the turn errored out (red).
export type NotifSeverity = 'success' | 'attention' | 'failure';

const SEVERITY_RANK: Record<NotifSeverity, number> = { success: 1, attention: 2, failure: 3 };

// Highest-urgency severity in the list, or null when the list is empty.
export function maxSeverity(severities: NotifSeverity[]): NotifSeverity | null {
  return severities.reduce<NotifSeverity | null>(
    (acc, s) => (acc && SEVERITY_RANK[acc] >= SEVERITY_RANK[s] ? acc : s),
    null,
  );
}

// Unread state is local to this browser; the underlying completed turn remains
// available in the durable transcript.
export interface TurnNotification {
  seq: number;
  createdAt: number;
  severity: NotifSeverity;
}

// Aggregate notification state for one agent's tab badge: the count of items
// living under it (unread turns + pending approvals + browser takeovers) and
// the highest severity among them, so the badge can be colored red > yellow >
// green.
export function agentBadge(agent: SessionView): { count: number; severity: NotifSeverity | null } {
  const severities = agent.turnNotifications.map((n) => n.severity);
  if (agent.manuallyUnread && severities.length === 0) severities.push('success');
  const blockedBrowsers = Object.values(agent.browserStates ?? {}).filter(agentBlockedOn).length;
  const attention = agent.pendingApprovals.length + agent.takeovers.length + blockedBrowsers + (agent.secretRequests?.length ?? 0) + (agent.browserInstanceRequests?.length ?? 0);
  for (let i = 0; i < attention; i++) severities.push('attention');
  return { count: severities.length, severity: maxSeverity(severities) };
}

// All pending approvals across sessions, urgent first, for approval shortcuts.
export function allApprovals(st: StoreState): { sessionId: string; approval: Approval }[] {
  const out: { sessionId: string; approval: Approval }[] = [];
  for (const id of rankSessions(st.sessions, st.order)) {
    const a = st.sessions[id];
    for (const ap of a.pendingApprovals) out.push({ sessionId: id, approval: ap });
  }
  return out;
}

// A judged turn that needs the user stands out like any other request.
export function attentionSeverity(item: AttentionItem, order: NotificationsOrder): NotifSeverity {
  const bin = order === 'need' ? turnPlacement(item).bin : undefined;
  return bin === 'blocked' || bin === 'needs_decision' ? 'attention' : item.severity;
}

// Notifications-panel badge summary from the same items rendered in the rail.
// Hidden cards, and folded ones when sorting by need, do not count.
export function notificationsSummary(st: Pick<StoreState, 'attentionItems'>, order: NotificationsOrder = 'time'): { total: number; severity: NotifSeverity | null } {
  let severity: NotifSeverity | null = null;
  let total = 0;
  for (const item of st.attentionItems) {
    if (isHidden(item) || (order === 'need' && turnPlacement(item).folded)) continue;
    total++;
    const own = attentionSeverity(item, order);
    if (severity === null || SEVERITY_RANK[own] > SEVERITY_RANK[severity]) severity = own;
  }
  return { total, severity };
}

// Browser-handled notification action ids (docs/orchestration.md, "Notification cards").
export const NOTIFICATION_UI_PREFIX = 'ui:';
const OPEN_ADAPTERS_ACTION = 'ui:open-adapters';
const OPEN_TRIGGERS_ACTION = 'ui:open-triggers';
const OPEN_PADDLER_PREFIX = 'ui:open-paddler:';
export const FOCUS_SESSION_PREFIX = 'ui:focus-session:';

export interface AttentionStore {
  // Complete open-items snapshot from the daemon, including federated items.
  attentionItems: AttentionItem[];
  // A transient confirmation; id distinguishes repeats of the same text.
  toast: { id: number; text: string } | null;
  actOnSystemNotification: (notificationId: string, action: string) => Promise<AckResult>;
  // A command from a notification card's menu.
  updateAttention: (notificationId: string, update: AttentionUpdate) => Promise<AckResult>;
  showToast: (text: string) => void;
  dismissToast: (id: number) => void;
  // Runs a notification action the browser handles itself (`ui:` ids); never
  // sent to the daemon. hostId is the host that raised the notification.
  runNotificationUiAction: (action: string, hostId?: string) => AckResult;
}

export function createAttentionStore({ get, set, send, nextCorr, pendingAcks }: StoreContext) {
  const messages = {
    attention_feed(msg) {
      set({ attentionItems: msg.items });
    },
    notice(msg) {
      get().showToast(msg.text);
    },
  } satisfies MessageHandlers;

  const state: AttentionStore = {
    attentionItems: [],
    toast: null,
    actOnSystemNotification: (notificationId, action) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (result.sessionId && !result.error) {
            get().refreshAgents();
            set({ focusedId: result.sessionId, pane: 'chat' });
          }
          resolve(result);
        });
        send({ t: 'system_notification_action', notificationId, action, corrId });
      }),
    updateAttention: (notificationId, update) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'attention_update', notificationId, ...update, corrId });
      }),
    showToast: (text) => set({ toast: { id: Date.now(), text } }),
    dismissToast: (id) => set((st) => (st.toast?.id === id ? { toast: null } : st)),
    runNotificationUiAction: (action, hostId) => {
      if (action === OPEN_ADAPTERS_ACTION) {
        // Scoped to the host that raised it: that daemon owns the profile
        // setting and the fork being rebased.
        get().openAdapters(hostId);
        return {};
      }
      if (action === OPEN_TRIGGERS_ACTION) {
        get().openOrchestration({ tab: 'triggers', hostId });
        return {};
      }
      const paddlerSlug = action.startsWith(OPEN_PADDLER_PREFIX) ? action.slice(OPEN_PADDLER_PREFIX.length) : undefined;
      if (paddlerSlug !== undefined) {
        get().openOrchestration({ tab: 'triggers', hostId, paddler: paddlerSlug });
        return {};
      }
      if (action.startsWith(FOCUS_SESSION_PREFIX)) {
        const sessionId = action.slice(FOCUS_SESSION_PREFIX.length);
        const session = hostSession(get().sessions, hostId, sessionId);
        if (!session) return { error: 'That session is no longer open.' };
        get().focus(session.id);
        get().setPane('chat');
        get().revealInRail(session.id, true);
        return {};
      }
      console.warn('Unsupported notification action', { action });
      return { error: `Unsupported action ${action}` };
    },
  };

  return {
    state,
    messages,
  };
}
