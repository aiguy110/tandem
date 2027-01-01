import { browserHub } from '../terminal/browserHub';
import type {
  BrowserDialog,
  BrowserInputEvent,
  BrowserInstance,
  BrowserInstanceSource,
  BrowserWindowMode,
  BrowserPages,
  BrowserSnapshot,
  SessionEvent,
} from '../wire';
import { type StoreContext, type MessageHandlers, type AckMessage, type AckResult, isLocalHost } from './shared';
import type { SessionView } from './sessions';

// A pending session-initiated takeover (browser.request_takeover) for the rail.
export interface Takeover {
  reqId: string;
  reason: string;
  browserId?: string;
}
// A pending agent request for an additional browser instance; nothing opens
// until the human approves it.
export interface BrowserInstanceRequest {
  requestId: string;
  source: BrowserInstanceSource;
  reason: string;
  name?: string;
  window?: BrowserWindowMode;
}
// Live state of one browser instance (from browser_state).
export interface BrowserInstanceState {
  active: boolean;
  owner: 'agent' | 'user';
  // The user grabbed this browser to satisfy an agent's takeover request.
  takeoverHeld: boolean;
  // JavaScript dialogs currently blocking pages of this browser.
  dialogs: BrowserDialog[];
  // An agent browser tool call is stalled because the user holds control.
  agentWaiting?: boolean;
  // The user chose to keep control despite agentWaiting; cleared once the
  // agent stops waiting so the next blocked call notifies again.
  waitDismissed?: boolean;
  // 'native' while the browser is a real window on the daemon host's desktop.
  window?: BrowserWindowMode;
  // The daemon's host has a desktop a native window could open on.
  nativeAvailable?: boolean;
  // The browser runs on a private display the whole-screen view can show.
  displayAvailable?: boolean;
}

// True when the agent is blocked on this browser and the user has not chosen
// to keep holding control.
export function agentBlockedOn(state: BrowserInstanceState | undefined): boolean {
  return !!state?.agentWaiting && !state.waitDismissed && state.owner === 'user';
}
export const DEFAULT_BROWSER_ID = 'default';
export const DEFAULT_BROWSER_INSTANCES: BrowserInstance[] = [{ id: DEFAULT_BROWSER_ID, name: 'Default' }];
export interface SecretRequest {
  requestId: string;
  service: string;
  reason: string;
  usage?: 'http' | 'file' | 'vault' | 'vault_create' | 'vault_capture' | 'vault_file' | 'vault_unlock';
  origin: string;
  path?: string;
  headerName: string;
  // Bitwarden login metadata (usage 'vault'), verified by the daemon.
  itemId?: string;
  itemName?: string;
  username?: string;
  hosts?: string[];
  fields?: string[];
  hasTotp?: boolean;
  hasHidden?: boolean;
  // Usage 'vault_capture' (field to add, page element) and 'vault_file'
  // (field to write to path).
  field?: string;
  selector?: string;
  copy?: boolean;
  // Usage 'vault_create': rules for the generated password, and the logins
  // already saved for the origin.
  passwordPolicy?: { length: number; symbols: string };
  existing?: { name: string; username?: string }[];
}

export function secretRequestFromEvent({ kind: _kind, hosts, fields, ...request }: Extract<SessionEvent, { kind: 'secret_request' }>): SecretRequest {
  return { ...request, hosts: hosts ?? undefined, fields: fields ?? undefined };
}

// Recomputes the viewed-browser projections from per-instance state.
function projectBrowserView(v: SessionView): SessionView {
  const viewed = v.browserStates[v.browserViewId];
  return {
    ...v,
    browserActive: viewed?.active ?? false,
    browserOwner: viewed?.owner ?? 'agent',
    browserTakeoverHeld: viewed?.takeoverHeld ?? false,
    browserAnyActive: Object.values(v.browserStates).some((state) => state.active),
  };
}

// Applies a new instance list, falling back to the default browser when the
// viewed one was closed. Closed instances also drop their state.
export function browserInstancesPatch(v: SessionView, instances: BrowserInstance[]): Partial<SessionView> {
  const list = instances.length > 0 ? instances : DEFAULT_BROWSER_INSTANCES;
  const ids = new Set(list.map((instance) => instance.id));
  const browserStates = Object.fromEntries(Object.entries(v.browserStates).filter(([id]) => ids.has(id)));
  const browserViewId = ids.has(v.browserViewId) ? v.browserViewId : DEFAULT_BROWSER_ID;
  const { browserActive, browserOwner, browserTakeoverHeld, browserAnyActive } = projectBrowserView({ ...v, browserStates, browserViewId });
  return { browserInstances: list, browserStates, browserViewId, browserActive, browserOwner, browserTakeoverHeld, browserAnyActive };
}

export interface BrowserStore {
  // Captured browser snapshots (seed states), refreshed on demand.
  snapshots: BrowserSnapshot[];
  // Which agent (if any) currently has its browser channel subscribed (i.e. the
  // focused agent with the Browser pane open) — drives the screencast focus rule.
  browserSubAgent: string | null;
  // Captures the viewed browser.
  captureSnapshot: (sessionId: string, name: string) => Promise<BrowserSnapshot[]>;
   // captures the viewed browser
  // hostId scopes to a federated host; only this daemon's list feeds `snapshots`.
  listSnapshots: (hostId?: string) => Promise<BrowserSnapshot[]>;
  deleteSnapshot: (id: string) => Promise<BrowserSnapshot[]>;
  // Browser pane control (Phase 5).
  setBrowserSub: (sessionId: string | null) => void;
  browserControl: (sessionId: string, action: 'grab' | 'release') => void;
  restartBrowser: (sessionId: string, snapshotId?: string) => Promise<AckResult>;
  browserInput: (sessionId: string, event: BrowserInputEvent) => void;
  /** Lists tabs in the viewed browser, optionally after selecting, opening, or closing one. */
  browserPages: (sessionId: string, action?: string | { newPage: true } | { closePage: string }) => Promise<BrowserPages>;
  browserNavigate: (sessionId: string, event: BrowserInputEvent) => Promise<AckResult>;
  toggleWheel: (sessionId: string) => void;
  setBrowserControl: (sessionId: string, browserId: string, action: 'grab' | 'release') => void;
  // Hands a browser the user holds back to the agent (any instance, not only
  // the viewed one).
  releaseBrowser: (sessionId: string, browserId: string) => void;
  // Keeps holding a browser an agent is blocked on, silencing its notice
  // until the agent's wait ends.
  keepBrowserControl: (sessionId: string, browserId: string, attentionId?: string) => Promise<AckResult>;
  // Acknowledge an agent's request when the user already owns this browser.
  // The request remains live in the daemon until the user returns control.
  acknowledgeTakeover: (sessionId: string, browserId: string) => void;
  // Browser instances. Commands above act on the session's viewed instance.
  setBrowserView: (sessionId: string, browserId: string) => void;
  // Switches the viewed instance between its page and its whole display.
  setBrowserSurface: (sessionId: string, surface: BrowserInputEvent['surface']) => void;
  closeBrowserInstance: (sessionId: string, browserId: string) => Promise<AckResult>;
  // Clears an agent's takeover request without taking the wheel (e.g. its
  // browser died); the waiting tool call is told it was dismissed.
  dismissTakeover: (sessionId: string, reqId: string) => Promise<AckResult>;
  // Answers an agent's secret or vault request on the host that owns the session.
  resolveSecret: (sessionId: string, reqId: string, approve: boolean, secret: string) => Promise<AckResult>;
  // Answers a JavaScript dialog in one of the session's browsers. Works
  // without holding control: a dialog blocks the agent and the human alike.
  answerBrowserDialog: (sessionId: string, browserId: string, targetId: string, accept: boolean, promptText?: string) => Promise<AckResult>;
  resolveBrowserInstance: (sessionId: string, requestId: string, approve: boolean, savedProfileId?: string, always?: boolean) => Promise<AckResult>;
  setBrowserWindow: (sessionId: string, browserId: string, window: BrowserWindowMode) => Promise<AckResult>;
  // profileId '' is a fresh profile.
  setBrowserGrant: (sessionId: string, profileId: string, enabled: boolean) => Promise<AckResult>;
}

export function createBrowserStore({ get, set, send, nextCorr, pendingAcks }: StoreContext, subscribeAgent: (id: string) => void) {
  const pendingSnapshots = new Map<string, { resolve: (snaps: BrowserSnapshot[]) => void; reject: (error: Error) => void }>();
  const pendingBrowserPages = new Map<string, { resolve: (pages: BrowserPages) => void; reject: (error: Error) => void }>();

  const viewedBrowser = (id: string): string => get().sessions[id]?.browserViewId ?? DEFAULT_BROWSER_ID;

  const messages = {
    snapshots(msg) {
      const pending = msg.corrId ? pendingSnapshots.get(msg.corrId) : undefined;
      const snaps = msg.snapshots ?? [];
      // A remote host's list answers only its request; `snapshots` is this daemon's.
      if (!msg.error && msg.snapshots && !msg.hostId) set({ snapshots: snaps });
      if (pending && msg.corrId) {
        pendingSnapshots.delete(msg.corrId);
        if (msg.error) pending.reject(new Error(msg.error));
        else pending.resolve(snaps);
      }
    },
    browser_pages(msg) {
      const pending = msg.corrId ? pendingBrowserPages.get(msg.corrId) : undefined;
      if (msg.corrId) pendingBrowserPages.delete(msg.corrId);
      if (msg.error || !msg.data) pending?.reject(new Error(msg.error || 'browser pages unavailable'));
      else pending?.resolve(msg.data);
    },
    browser_frame(msg) {
      // Frames bypass the reactive store (browserHub) to avoid re-render storms.
      // A switch of the watched browser can race a frame from the old one.
      if ((msg.browserId ?? DEFAULT_BROWSER_ID) !== (get().sessions[msg.sessionId]?.browserViewId ?? DEFAULT_BROWSER_ID)) return;
      if (msg.surface !== get().sessions[msg.sessionId]?.browserSurface) return;
      browserHub.push(msg.sessionId, { dataB64: msg.dataB64, meta: msg.meta });
    },
    browser_state(msg) {
      set((st) => {
        const a = st.sessions[msg.sessionId];
        if (!a) return st;
        // Only an actual grab acknowledges the attention item. Re-subscribing
        // while changing panes can refresh agent ownership and must not dismiss
        // a takeover the user has not acted on. The daemon keeps the tool call
        // pending until release, when takeover_resolved clears it durably.
        const browserId = msg.browserId ?? DEFAULT_BROWSER_ID;
        const previous = a.browserStates[browserId];
        const userJustGrabbed = msg.controlOwner === 'user' && previous?.owner !== 'user';
        const waiting = a.takeovers.filter((t) => (t.browserId ?? DEFAULT_BROWSER_ID) === browserId);
        const takeoverGrab = userJustGrabbed && waiting.length > 0;
        const takeovers = takeoverGrab ? a.takeovers.filter((t) => !waiting.includes(t)) : a.takeovers;
        const takeoverHeld = msg.controlOwner === 'user' && ((previous?.takeoverHeld ?? false) || takeoverGrab);
        const agentWaiting = msg.controlOwner === 'user' && !!msg.agentWaiting;
        const waitDismissed = agentWaiting && !!previous?.agentWaiting && !!previous?.waitDismissed;
        const browserStates = { ...a.browserStates, [browserId]: { active: msg.active, owner: msg.controlOwner, takeoverHeld, dialogs: msg.dialogs ?? [], agentWaiting, waitDismissed, window: msg.window || undefined, nativeAvailable: !!msg.nativeAvailable, displayAvailable: !!msg.displayAvailable } };
        return {
          sessions: {
            ...st.sessions,
            [msg.sessionId]: projectBrowserView({ ...a, browserStates, takeovers }),
          },
        };
      });
    },
  } satisfies MessageHandlers;

  function onPagesAck(msg: AckMessage): boolean {
    const pagesPending = msg.corrId ? pendingBrowserPages.get(msg.corrId) : undefined;
    if (pagesPending && msg.corrId) {
      pendingBrowserPages.delete(msg.corrId);
      pagesPending.reject(new Error(msg.error ?? 'browser tabs unavailable'));
      return true;
    }
    return false;
  }

  const state: BrowserStore = {
    snapshots: [],
    browserSubAgent: null,
    captureSnapshot: (sessionId, name) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        send({ t: 'capture_snapshot', sessionId, browserId: viewedBrowser(sessionId), name, corrId });
      }),
    listSnapshots: (hostId) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        send(isLocalHost(hostId) ? { t: 'list_snapshots', corrId } : { t: 'list_snapshots', hostId, corrId });
      }),
    deleteSnapshot: (id) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        send({ t: 'delete_snapshot', id, corrId });
      }),
    // Opt an agent's browser channel in/out (screencast focus rule). Re-subscribe
    // both the previously- and newly-viewing sessions so the daemon starts/stops the
    // screencast accordingly.
    setBrowserSub: (sessionId) => {
      const prev = get().browserSubAgent;
      if (prev === sessionId) return;
      set({ browserSubAgent: sessionId });
      if (prev && get().sessions[prev]) subscribeAgent(prev);
      if (sessionId && get().sessions[sessionId]) subscribeAgent(sessionId);
    },
    browserControl: (sessionId, action) => send({ t: 'browser_control', sessionId, browserId: viewedBrowser(sessionId), action }),
    restartBrowser: (sessionId, snapshotId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'restart_browser', sessionId, browserId: viewedBrowser(sessionId), snapshotId, corrId });
      }),
    browserInput: (sessionId, event) => {
      const surface = get().sessions[sessionId]?.browserSurface;
      send({ t: 'browser_input', sessionId, browserId: viewedBrowser(sessionId), event: surface ? { ...event, surface } : event });
    },
    browserPages: (sessionId, action) => new Promise<BrowserPages>((resolve, reject) => {
      const corrId = nextCorr();
      const timer = setTimeout(() => { pendingBrowserPages.delete(corrId); reject(new Error('Browser tabs request timed out')); }, 7000);
      pendingBrowserPages.set(corrId, {
        resolve: (pages) => { clearTimeout(timer); resolve(pages); },
        reject: (error) => { clearTimeout(timer); reject(error); },
      });
      const browserId = viewedBrowser(sessionId);
      if (typeof action === 'object') {
        if ('closePage' in action) send({ t: 'browser_close_page', sessionId, browserId, event: { targetId: action.closePage }, corrId });
        else send({ t: 'browser_new_page', sessionId, browserId, corrId });
      } else {
        send({ t: action ? 'browser_select_page' : 'browser_pages', sessionId, browserId, ...(action ? { event: { targetId: action } } : {}), corrId });
      }
    }),
    browserNavigate: (sessionId, event) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Browser navigation timed out' }); }, 20000);
      pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
      send({ t: 'browser_input', sessionId, browserId: viewedBrowser(sessionId), event, corrId });
    }),
    toggleWheel: (sessionId) => {
      const a = get().sessions[sessionId];
      if (!a || !a.browserActive) return;
      get().setBrowserControl(sessionId, a.browserViewId, a.browserOwner === 'user' ? 'release' : 'grab');
    },
    setBrowserControl: (sessionId, browserId, action) => {
      send({ t: 'browser_control', sessionId, browserId, action });
    },
    releaseBrowser: (sessionId, browserId) => {
      if (get().sessions[sessionId]?.browserStates[browserId]?.owner !== 'user') return;
      get().setBrowserControl(sessionId, browserId, 'release');
    },
    keepBrowserControl: async (sessionId, browserId, attentionId) => {
      const id = attentionId ?? get().attentionItems.find((item) =>
        item.kind === 'browser_blocked' && item.subject === sessionId && item.sourceRef === browserId)?.id;
      const result: AckResult = id ? await get().actOnSystemNotification(id, 'keep-control') : {};
      if (!result.error) {
        set((st) => {
          const agent = st.sessions[sessionId];
          const browser = agent?.browserStates[browserId];
          if (!agent || !browser?.agentWaiting) return st;
          const browserStates = { ...agent.browserStates, [browserId]: { ...browser, waitDismissed: true } };
          return { sessions: { ...st.sessions, [sessionId]: { ...agent, browserStates } } };
        });
      }
      return result;
    },
    acknowledgeTakeover: (sessionId, browserId) => set((st) => {
      const agent = st.sessions[sessionId];
      const browser = agent?.browserStates[browserId];
      // A request can only be acknowledged locally once this client holds the
      // wheel. The daemon resolves the pending MCP call when control returns.
      if (!agent || browser?.owner !== 'user') return st;
      const waiting = agent.takeovers.filter((takeover) => (takeover.browserId ?? DEFAULT_BROWSER_ID) === browserId);
      if (waiting.length === 0) return st;
      const browserStates = { ...agent.browserStates, [browserId]: { ...browser, takeoverHeld: true } };
      return {
        sessions: {
          ...st.sessions,
          [sessionId]: projectBrowserView({ ...agent, browserStates, takeovers: agent.takeovers.filter((takeover) => !waiting.includes(takeover)) }),
        },
      };
    }),
    setBrowserView: (sessionId, browserId) => {
      const a = get().sessions[sessionId];
      if (!a || a.browserViewId === browserId || !a.browserInstances.some((i) => i.id === browserId)) return;
      browserHub.forget(sessionId);
      set((st) => ({ sessions: { ...st.sessions, [sessionId]: projectBrowserView({ ...st.sessions[sessionId], browserViewId: browserId, browserSurface: undefined }) } }));
      send({ t: 'browser_view', sessionId, browserId });
    },
    setBrowserSurface: (sessionId, surface) => {
      const a = get().sessions[sessionId];
      if (!a || a.browserSurface === surface) return;
      browserHub.forget(sessionId);
      set((st) => ({ sessions: { ...st.sessions, [sessionId]: { ...st.sessions[sessionId], browserSurface: surface } } }));
      send({ t: 'browser_view', sessionId, browserId: a.browserViewId, ...(surface ? { surface } : {}) });
    },
    closeBrowserInstance: (sessionId, browserId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'close_browser_instance', sessionId, browserId, corrId });
      }),
    dismissTakeover: (sessionId, reqId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'dismiss_takeover', sessionId, reqId, corrId });
      }),
    resolveSecret: (sessionId, reqId, approve, secret) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Longer than the daemon's own limit for a remote host.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Tandem did not answer in time. If the card is still there, try again.' }); }, 130000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        if (!send({ t: 'resolve_secret', sessionId, reqId, action: approve ? 'approve' : 'deny', ...(approve && secret ? { secret } : {}), corrId })) {
          clearTimeout(timer);
          pendingAcks.delete(corrId);
          resolve({ error: 'Not connected to Tandem. Try again once it reconnects.' });
        }
      }),
    answerBrowserDialog: (sessionId, browserId, targetId, accept, promptText) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'browser_dialog', sessionId, browserId, action: accept ? 'accept' : 'dismiss', event: { targetId, text: promptText }, corrId });
      }),
    resolveBrowserInstance: (sessionId, requestId, approve, savedProfileId, always) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Approval launches the browser before the daemon acknowledges.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Opening the browser timed out' }); }, 60000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        send({ t: 'resolve_browser_instance', sessionId, id: requestId, action: approve ? 'approve' : 'deny', ...(savedProfileId ? { snapshotId: savedProfileId } : {}), ...(approve && always ? { always: true } : {}), corrId });
      }),
    setBrowserWindow: (sessionId, browserId, window) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Switching relaunches the browser and reopens its pages.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Moving the browser timed out' }); }, 60000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        send({ t: 'set_browser_window', sessionId, browserId, window, corrId });
      }),
    setBrowserGrant: (sessionId, profileId, enabled) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'set_browser_grant', sessionId, snapshotId: profileId, enabled, corrId });
      }),
  };

  return {
    state,
    messages,
    onPagesAck,
    fallback: [pendingSnapshots],
  };
}
