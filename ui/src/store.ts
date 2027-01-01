// The client state store: a projection of daemon messages (docs/ui.md). The
// browser holds no authoritative state — every field here is derived from a
// ServerMsg. Built on zustand (lightweight, no framework). The WsClient is owned
// here so actions and the reducer share one socket.

import { create } from 'zustand';
import { WsClient, resolveToken, type ConnState, type LinkHealth } from './ws/client';
import { frontendVersion } from './version';
import { loadAppearance, saveAppearance, type Appearance } from './appearance';
import { readableHosts, sessionRoute } from './messaging';
import { QUICK_SEND_HISTORY, quickSendStatus } from './quickSend';
import type { ClientMsg, FederationHost, ServerMsg, SpawnSpec, ClientDiag } from './wire';
import { type StoreContext, type MessageHandlers, type PendingReply, type AckResult, LOCAL_HOST_ID, isLocalHost } from './store/shared';
import { initialDrafts, saveDrafts, createPromptsStore, type PromptStore } from './store/prompts';
import { loadSubagentFolds, initialFocusedSession, saveFocusedSession, initialSessionPanes, userIsLooking, createSessionsStore, type SessionStore } from './store/sessions';
import { createBrowserStore, type BrowserStore } from './store/browser';
import { createWorkspaceStore, type WorkspaceStore } from './store/workspace';
import { createObservabilityStore, type ObservabilityStore } from './store/observability';
import { createOrchestrationStore, type OrchestrationStore } from './store/orchestration';
import { createMessagingStore, type MessagingStore } from './store/messaging';
import { createQuickSendStore, type QuickSendStore } from './store/quickSend';
import { createHistoryStore, type HistoryStore } from './store/history';
import { createAdaptersStore, type AdapterStore } from './store/adapters';
import { createAttentionStore, type AttentionStore } from './store/attention';

export type { Takeover, BrowserInstanceRequest, BrowserInstanceState, SecretRequest } from './store/browser';
export { agentBlockedOn, DEFAULT_BROWSER_ID, secretRequestFromEvent } from './store/browser';
export type { OrchestrationState, HostOrchestration, OrchestrationTab, OrchestrationView, HostPaddlers, PaddlerTarget, HostAutomation, SessionPaddler } from './store/orchestration';
export { paddlerKey, paddlerColors, sessionPaddlers } from './store/orchestration';
export type { AgentLinksState } from './store/messaging';
export { hostSession } from './store/messaging';
export type { SessionSearchProgress } from './store/history';
export type { NotifSeverity, TurnNotification } from './store/attention';
export { maxSeverity, agentBadge, allApprovals, attentionSeverity, notificationsSummary, NOTIFICATION_UI_PREFIX, FOCUS_SESSION_PREFIX } from './store/attention';
export type { DraftAttachment, PromptProgress } from './store/prompts';
export type { PaneId, ThreadAudioState, SessionView, LinkPulse, RailNode } from './store/sessions';
export { PANES, buildExplanation, sessionForest, railDescendants, subagentActive, subagentChildrenFolded, subagentPeer, railVisibleOrder, rankedOrder } from './store/sessions';
export { LOCAL_HOST_ID, isLocalHost } from './store/shared';
export type { AckResult } from './store/shared';

export interface PendingSpawn {
  corrId: string;
  name?: string;
  hostId?: string;
  hostName?: string;
  // Slug of the paddler this starts a session of.
  paddler?: string;
  label: string;
  phase: string;
  // Wall-clock ms when the spawn was requested, for an elapsed-time readout.
  startedAt: number;
  error: string | null;
}

export type ModalKind = 'none' | 'spawn' | 'command' | 'resume' | 'fleet' | 'host-metrics' | 'inference' | 'lineage' | 'adapters' | 'mcp' | 'invites' | 'appearance' | 'artifacts' | 'cleanup'
  | 'paddler-new' | 'paddler-details' | 'paddler-rename' | 'paddler-files' | 'paddler-history' | 'paddler-collections' | 'paddler-proposal' | 'orchestration' | 'trigger-proposal' | 'quick-send';

export interface StoreState extends BrowserStore,
  WorkspaceStore,
  ObservabilityStore,
  OrchestrationStore,
  MessagingStore,
  QuickSendStore,
  HistoryStore,
  AdapterStore,
  AttentionStore,
  PromptStore,
  SessionStore {
  conn: ConnState;
  // Round-trip health of the daemon socket, from periodic pings.
  linkHealth: LinkHealth;
  theme: 'dark' | 'light';
  appearance: Appearance;
  // Spawns the daemon is still working on, shown as rail entries. Each clears
  // on success or holds its error until dismissed. When one is focused
  // (focusedSpawnId, with focusedId null) the focus area shows its progress.
  pendingSpawns: PendingSpawn[];
  focusedSpawnId: string | null;
  focusSpawn: (corrId: string) => void;
  dismissPendingSpawn: (corrId: string) => void;
  modal: ModalKind;
  // Agent the spawn palette should offer to hand off from ('' / null = none).
  // Set by the rail's "Hand off" action; cleared whenever the modal changes.
  spawnHandoffFrom: string | null;
  // Host scopes supplied by dock actions, available when their modals open.
  spawnHostId: string | null;
  fleetFocusHostId: string | null;
  inspectorOpen: boolean;
  hosts: FederationHost[];
  // Left/right rail collapse (mobile-friendly docking). Defaults from a
  // matchMedia breakpoint at boot, then user-toggleable regardless of width.
  sessionsRailCollapsed: boolean;
  approvalsRailCollapsed: boolean;
  // actions
  boot: () => void;
  submitToken: (t: string) => void;
  toggleTheme: () => void;
  setTheme: (theme: 'dark' | 'light') => void;
  setAppearance: (a: Appearance) => void;
  toggleSessionsRail: () => void;
  toggleApprovalsRail: () => void;
  setModal: (m: ModalKind) => void;
  openSpawnAtHost: (hostId: string) => void;
  openFleetAtHost: (hostId: string) => void;
  clearFleetFocusHost: () => void;
  // Open the spawn palette pre-selected to hand off from this agent.
  handOffAgent: (sessionId: string) => void;
  toggleInspector: () => void;
  refreshHosts: () => void;
  spawn: (spec: SpawnSpec) => Promise<AckResult>;
  renameHost: (hostId: string, name: string) => Promise<AckResult>;
  // Sends a latency observation to the daemon log (rate limited).
  reportClientDiag: (diag: ClientDiag) => void;
  send: (m: ClientMsg) => void;
}

// ---- ack correlation (spawn/close want structured results) ----
let corrCounter = 0;
const nextCorr = () => `c${++corrCounter}`;
const pendingAcks = new Map<string, (r: AckResult) => void>();
// Spawns written to the current socket and still awaiting their ack. Acks are
// connection-scoped, so if that socket dies they can never arrive.
const inFlightSpawns = new Set<string>();
// Spawns queued in the client outbox while offline; it flushes them on open.
const queuedSpawns = new Set<string>();
const SPAWN_CONNECTION_LOST = 'Connection lost before the daemon confirmed this spawn. Check the session list before retrying.';

function failInFlightSpawns(): void {
  if (!inFlightSpawns.size) return;
  console.warn('Tandem WebSocket lost with spawns awaiting ack', { corrIds: [...inFlightSpawns] });
  for (const corrId of [...inFlightSpawns]) {
    inFlightSpawns.delete(corrId);
    const ack = pendingAcks.get(corrId);
    pendingAcks.delete(corrId);
    ack?.({ error: SPAWN_CONNECTION_LOST, state: 'connection_lost' });
  }
}

let client: WsClient;

// Latency reports exist to be read in the daemon log next to its own view of
// the same moment. Cap them so a persistently bad link cannot turn diagnostics
// into traffic of its own.
const DIAG_WINDOW_MS = 5 * 60_000;
const DIAG_MAX_PER_WINDOW = 30;
const SLOW_RTT_MS = 2000;
const SLOW_RTT_REPORT_GAP_MS = 30_000;
const LONG_TASK_REPORT_MS = 1500;
let diagSentAt: number[] = [];
let linkStaleSince = 0;
let lastSlowRttReportAt = 0;

function sendClientDiag(diag: ClientDiag): void {
  const now = Date.now();
  diagSentAt = diagSentAt.filter((at) => now - at < DIAG_WINDOW_MS);
  if (diagSentAt.length >= DIAG_MAX_PER_WINDOW) return;
  diagSentAt.push(now);
  client.send({ t: 'client_diag', diag: { ...diag, visible: document.visibilityState === 'visible' } });
}

// Guards the one-time window 'hashchange' listener boot() installs (boot may run
// twice under React StrictMode in dev).
let hashListenerAttached = false;
let gitRefreshListenersAttached = false;
// Tests can drive the same message dispatch as the socket, without connecting.
let applyServerMsg: (msg: ServerMsg) => void;
export function __testApplyServerMsg(msg: ServerMsg): void {
  applyServerMsg(msg);
}

const GIT_REFRESH_INTERVAL_MS = 15_000;

function normalizedHosts(hosts: FederationHost[]): FederationHost[] {
  const local: FederationHost = { id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true, buildVersion: frontendVersion };
  const explicitLocal = hosts.find((host) => host.local || host.id === LOCAL_HOST_ID);
  const remotes = hosts.filter((host) => host !== explicitLocal && host.id !== LOCAL_HOST_ID);
  return [explicitLocal ? { ...local, ...explicitLocal, id: LOCAL_HOST_ID, local: true } : local, ...remotes];
}

const initialTheme = (): 'dark' | 'light' => {
  const saved = localStorage.getItem('tandem.theme');
  return saved === 'light' ? 'light' : 'dark';
};

// Rails collapse by default on narrow viewports (phones/small tablets), but the
// user can still toggle them open regardless of width.
const MOBILE_BREAKPOINT = '(max-width: 860px)';
// Below this width two open rails leave no room for the focus pane.
const ONE_RAIL_BREAKPOINT = '(max-width: 640px)';
const viewportMatches = (query: string): boolean =>
  typeof window !== 'undefined' && !!window.matchMedia && window.matchMedia(query).matches;
const isNarrowViewport = (): boolean => viewportMatches(MOBILE_BREAKPOINT);

export const useStore = create<StoreState>((set, get, api) => {
  // Resolve rail IDs to their owning host and host-local wire IDs.
  const routeFor = (sessionId: string) => sessionRoute({ id: sessionId, hostId: get().sessions[sessionId]?.hostId });
  const ctx: StoreContext = { get, set, send: (msg) => client.send(msg), nextCorr, pendingAcks, inFlightSpawns, routeFor };
  const sessions = createSessionsStore(ctx, api.subscribe, () => viewportMatches(ONE_RAIL_BREAKPOINT));
  const { subscribeAgent, wantsPty, syncAudioFocus, acknowledgeViewedTurn } = sessions;
  const browser = createBrowserStore(ctx, subscribeAgent);
  const workspace = createWorkspaceStore(ctx);
  const observability = createObservabilityStore(ctx);
  const messaging = createMessagingStore(ctx);
  const orchestration = createOrchestrationStore(ctx, messaging);
  // The quick-send helpers already use the public store host utilities.
  // Pass them in here rather than importing that runtime cycle in the feature.
  const quickSend = createQuickSendStore(ctx, messaging.holdMessage, quickSendStatus, QUICK_SEND_HISTORY);
  const history = createHistoryStore(ctx);
  const adapters = createAdaptersStore(ctx);
  const attention = createAttentionStore(ctx);
  const prompts = createPromptsStore(ctx, messaging.holdMessage);

  // A command answered by a typed reply can get an error ack instead if it
  // couldn't reach its handler (for example, on an unreachable remote host).
  const pendingRequests: PendingReply[] = [
    ...workspace.fallback, ...browser.fallback, workspace.profileReplies, ...history.fallback,
    ...adapters.fallback, ...observability.fallback,
  ];

  const messages: MessageHandlers = Object.assign(Object.create(null), {
    ...browser.messages,
    ...workspace.messages,
    ...observability.messages,
    ...orchestration.messages,
    ...messaging.messages,
    ...quickSend.messages,
    ...history.messages,
    ...adapters.messages,
    ...attention.messages,
    ...prompts.messages,
    ...sessions.messages,
    hosts(msg) {
      const previous = get().hosts;
      const hosts = normalizedHosts(msg.hosts);
      set({ hosts });
      // A paired host leaves the list when it unpairs or gives this one no
      // access, and a direct child when it is removed, after which it may
      // ask to join again. What it showed goes too, transcripts included.
      // Hosts behind a child also leave while it is offline, and stay shown.
      const present = new Set(hosts.filter((host) => host.status !== 'pending' && host.status !== 'rejected').map((host) => host.id));
      const directChild = (host: FederationHost) => !host.local && !host.upstream && host.route?.length === 1;
      const gone = new Set(previous.filter((host) => (host.link || directChild(host)) && !present.has(host.id)).map((host) => host.id));
      if (gone.size) {
        for (const host of previous) {
          if (host.route && gone.has(host.route[0]) && !host.upstream && !present.has(host.id)) gone.add(host.id);
        }
        for (const session of Object.values(get().sessions)) {
          if (session.hostId && gone.has(session.hostId)) sessions.messages.agent_closed({ t: 'agent_closed', sessionId: session.id });
        }
      }
      // Learn the kill-switch state of every host that has just become
      // readable (first list, a reconnect, or an access change).
      const wasReadable = new Set(readableHosts(previous).map((host) => host.id));
      for (const host of readableHosts(hosts)) {
        if (!wasReadable.has(host.id)) get().refreshMessagingState(host.id);
      }
    },
    ack(msg) {
      if (messaging.onAdminAck(msg)
        || orchestration.onAutomationAck(msg)
        || orchestration.onDashboardAck(msg)
        || workspace.onRepoTargetsAck(msg)
        || browser.onPagesAck(msg)
        || observability.onSettingsAck(msg)
        || workspace.onCleanupAck(msg)
        || orchestration.onListsAck(msg)
        || observability.onListAck(msg)) return;
      if (msg.corrId) {
        const requests = pendingRequests.find((pending) => pending.has(msg.corrId!));
        if (requests) {
          const pending = requests.get(msg.corrId)!;
          requests.delete(msg.corrId);
          pending.reject(new Error(msg.error ?? 'request failed'));
          return;
        }
      }
      if (workspace.onDirectoryAck(msg)) return;
      if (msg.corrId && pendingAcks.has(msg.corrId)) {
        pendingAcks.get(msg.corrId)!({
          sessionId: msg.sessionId,
          ref: msg.ref,
          error: msg.error,
          promptId: msg.promptId,
          disposition: msg.disposition || undefined,
          position: msg.position,
          cleared: msg.cleared,
          state: msg.state,
        });
        pendingAcks.delete(msg.corrId);
      }
    },
    spawn_progress(msg) {
      set((st) => (st.pendingSpawns.some((p) => p.corrId === msg.corrId)
        ? { pendingSpawns: st.pendingSpawns.map((p) => (p.corrId === msg.corrId ? { ...p, phase: msg.phase } : p)) }
        : st));
    },
  } satisfies MessageHandlers);

  function apply(msg: ServerMsg): void {
    // Each table key is checked against its message type above. The lookup
    // uses that same discriminant; TypeScript can't correlate the two here.
    const handle = messages[msg.t] as ((message: ServerMsg) => void) | undefined;
    handle?.(msg);
  }
  applyServerMsg = apply;

  client = new WsClient({
    onMessage: apply,
    onState: (conn) => {
      if (conn !== 'connected') {
        orchestration.disconnectDashboard();
        observability.disconnectInferenceUsage();
        messaging.disconnectAdmin();
        workspace.disconnectRepoTargets();
        failInFlightSpawns();
        orchestration.clearPendingLists();
        linkStaleSince = 0;
        set({ linkHealth: { rttMs: null, stale: false, bufferedBytes: 0 } });
      }
      set({ conn });
    },
    onHealth: (health) => {
      const previous = get().linkHealth;
      if (previous.rttMs === health.rttMs && previous.stale === health.stale && previous.bufferedBytes === health.bufferedBytes) return;
      set({ linkHealth: health });
      const now = Date.now();
      if (health.stale && !previous.stale) {
        linkStaleSince = now;
        console.warn('Tandem daemon link stalled: ping unanswered', { bufferedBytes: health.bufferedBytes });
      } else if (!health.stale && previous.stale) {
        sendClientDiag({ kind: 'link_recovered', staleMs: now - linkStaleSince, rttMs: health.rttMs ?? undefined, bufferedBytes: health.bufferedBytes });
      } else if (health.rttMs !== null && health.rttMs >= SLOW_RTT_MS && now - lastSlowRttReportAt >= SLOW_RTT_REPORT_GAP_MS) {
        lastSlowRttReportAt = now;
        sendClientDiag({ kind: 'slow_rtt', rttMs: health.rttMs, bufferedBytes: health.bufferedBytes });
      }
    },
    onSlowCommand: (report) => {
      console.warn('Tandem daemon reply was slow', report);
      sendClientDiag({ kind: 'slow_command', ...report, rttMs: get().linkHealth.rttMs ?? undefined });
    },
    onLinkSwitched: (report) => {
      sendClientDiag({ kind: 'link_switched', staleMs: report.staleMs, latencyMs: report.connectMs });
    },
    onOpen: () => {
      // Repeat with the same durable request ID, including commands whose ack
      // was lost. The daemon returns the saved receipt without executing again.
      prompts.resend();
      // The outbox was just flushed onto this socket.
      for (const corrId of queuedSpawns) inFlightSpawns.add(corrId);
      queuedSpawns.clear();
      // The daemon drops connection-scoped audio focus on a socket close, so
      // always re-announce the active chat after reconnecting.
      sessions.resetAudioFocus();
      sessions.resetHistoryRequests();
      // Rediscover sessions (and their metadata) and re-subscribe with sinceSeq.
      client.send({ t: 'list_agents' });
      client.send({ t: 'list_agent_catalog' });
      client.send({ t: 'list_hosts' });
      client.send({ t: 'list_attention' });
      // The kill-switch state is per host and may have changed while offline;
      // remote hosts are re-read as their entries arrive with list_hosts.
      get().refreshMessagingState(LOCAL_HOST_ID);
      get().refreshPaddlers(LOCAL_HOST_ID);
      get().refreshOrchestration();
      client.send({ t: 'get_quick_send' });
      get().reconcileQuickSends();
      for (const host of readableHosts(get().hosts)) if (!isLocalHost(host.id)) get().refreshMessagingState(host.id);
      // Warm the spawn palette so pressing C opens it populated.
      get().refreshHostDirs(LOCAL_HOST_ID);
      get().refreshProfiles(LOCAL_HOST_ID);
      // Also re-subscribe to anything we already track, immediately (idempotent).
      const focused = get().focusedId;
      if (focused) subscribeAgent(focused);
      for (const id of get().order) if (id !== focused) subscribeAgent(id);
    },
  });


  // Some focus changes are part of higher-level actions (spawn, resume, and
  // keyboard navigation) rather than `focus()`. Subscribe once at the store
  // boundary so persistence cannot depend on which action made the mutation.
  // Do the same for drafts: every keystroke reaches localStorage synchronously,
  // before a refresh or daemon restart can discard the browser state.
  api.subscribe((state, previous) => {
    // Focusing a real session by any route leaves the in-progress spawn view.
    if (state.focusedId && state.focusedSpawnId && state.focusedId !== previous.focusedId) {
      set({ focusedSpawnId: null });
    }
    if (state.focusedId !== previous.focusedId) saveFocusedSession(state.focusedId);
    if (state.drafts !== previous.drafts) saveDrafts(state.drafts);
  });
  api.subscribe(prompts.reconcilePromptDelivery);

  return {
    ...browser.state,
    ...workspace.state,
    ...observability.state,
    ...orchestration.state,
    ...messaging.state,
    ...quickSend.state,
    ...history.state,
    ...adapters.state,
    ...attention.state,
    ...prompts.state,
    ...sessions.state,
    conn: 'connecting',
    linkHealth: { rttMs: null, stale: false, bufferedBytes: 0 },
    theme: initialTheme(),
    appearance: loadAppearance(),
    focusedId: initialFocusedSession(),
    pendingSpawns: [],
    focusedSpawnId: null,
    focusSpawn: (corrId) => {
      const previous = get().focusedId;
      if (previous && wantsPty(previous)) subscribeAgent(previous);
      set({ focusedId: null, focusedSpawnId: corrId });
      syncAudioFocus();
    },
    dismissPendingSpawn: (corrId) => set((st) => ({
      pendingSpawns: st.pendingSpawns.filter((p) => p.corrId !== corrId),
      focusedSpawnId: st.focusedSpawnId === corrId ? null : st.focusedSpawnId,
    })),
    panesBySession: initialSessionPanes(),
    modal: 'none',
    spawnHandoffFrom: null,
    spawnHostId: null,
    fleetFocusHostId: null,
    inspectorOpen: false,
    hosts: normalizedHosts([]),
    drafts: initialDrafts(),
    	sessionsRailCollapsed: isNarrowViewport(),
    subagentFolds: loadSubagentFolds(),
    approvalsRailCollapsed: isNarrowViewport(),
    quickSends: quickSend.loadQuickSends(),
    boot: () => {
      const tok = resolveToken();
      client.start(tok);
      // Adopt a token pasted into the URL fragment AFTER boot — e.g. opening a
      // fresh bootstrap URL (#t=…) in the already-open tab after the daemon
      // restarted with a new token. That's a same-document hash change, so the
      // SPA never re-runs boot(); without this the tab stays stuck on the old
      // (now-rejected) token until a manual reload.
      if (!hashListenerAttached) {
        hashListenerAttached = true;
        window.addEventListener('hashchange', () => {
          const next = resolveToken({ fragmentOnly: true });
          if (next) client.setToken(next);
        });
      }
      if (!gitRefreshListenersAttached) {
        gitRefreshListenersAttached = true;
        const refreshVisibleAgents = () => {
          if (document.visibilityState === 'visible' && get().conn === 'connected') {
            client.send({ t: 'list_agents' });
          }
        };
        const acknowledgeFocusedTurn = () => {
          const id = get().focusedId;
          if (id && userIsLooking()) acknowledgeViewedTurn(id);
        };
        document.addEventListener('visibilitychange', refreshVisibleAgents);
        document.addEventListener('visibilitychange', syncAudioFocus);
        document.addEventListener('visibilitychange', acknowledgeFocusedTurn);
        window.addEventListener('focus', refreshVisibleAgents);
        window.addEventListener('focus', acknowledgeFocusedTurn);
        setInterval(refreshVisibleAgents, GIT_REFRESH_INTERVAL_MS);
        // A frozen (screen-off) page's WS can silently die with the client
        // unaware — refreshVisibleAgents above only re-fetches state on a
        // healthy connection, it doesn't detect/fix a dead one. Force a fast
        // reconnect on both signals the platform gives us for "the page just
        // came back": visibilitychange -> visible, and pageshow (notably
        // fired on iOS's back-forward-cache restore, which visibilitychange
        // alone can miss).
        const wake = () => { if (document.visibilityState === 'visible') client.wake(); };
        document.addEventListener('visibilitychange', wake);
        window.addEventListener('pageshow', wake);
        // A frozen main thread delays clicks and message handling exactly like
        // a slow network does; report long tasks so the two can be told apart.
        if (typeof PerformanceObserver !== 'undefined' && PerformanceObserver.supportedEntryTypes?.includes('longtask')) {
          new PerformanceObserver((list) => {
            for (const entry of list.getEntries()) {
              if (entry.duration >= LONG_TASK_REPORT_MS) {
                console.warn('Tandem UI main thread blocked', { durationMs: Math.round(entry.duration) });
                sendClientDiag({ kind: 'long_task', latencyMs: Math.round(entry.duration) });
              }
            }
          }).observe({ entryTypes: ['longtask'] });
        }
      }
    },
    submitToken: (t) => client.setToken(t.trim()),
    toggleTheme: () =>
      set((st) => {
        const theme = st.theme === 'dark' ? 'light' : 'dark';
        localStorage.setItem('tandem.theme', theme);
        return { theme };
      }),
    setTheme: (theme) => {
      localStorage.setItem('tandem.theme', theme);
      set({ theme });
    },
    setAppearance: (appearance) => {
      saveAppearance(appearance);
      set({ appearance });
    },
    	toggleSessionsRail: () => set((st) => ({ sessionsRailCollapsed: !st.sessionsRailCollapsed })),
    toggleApprovalsRail: () => set((st) => ({ approvalsRailCollapsed: !st.approvalsRailCollapsed })),
    setModal: (m) => {
      // The spawn palette requests its host's dirs, catalog, and profiles
      // itself on mount (host-scoped), so only the host list is needed here.
      if (m === 'spawn') get().refreshHosts();
      if (m === 'fleet' || m === 'inference') get().refreshHosts();
      if (m === 'resume') get().refreshSessions();
      set({ modal: m, resumeQuery: '', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: null, adaptersHostId: null, paddlerTarget: null, orchestrationView: null, triggerProposal: null });
    },
    openSpawnAtHost: (hostId) => {
      get().refreshHosts();
      set({ modal: 'spawn', spawnHandoffFrom: null, spawnHostId: hostId, fleetFocusHostId: null, paddlerTarget: null });
    },
    openFleetAtHost: (hostId) => {
      get().refreshHosts();
      set({ modal: 'fleet', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: hostId });
    },
    clearFleetFocusHost: () => set({ fleetFocusHostId: null }),
    handOffAgent: (sessionId) => {
      get().setModal('spawn');
      set({ spawnHandoffFrom: sessionId });
    },
    toggleInspector: () => set((st) => ({ inspectorOpen: !st.inspectorOpen })),
    refreshHosts: () => client.send({ t: 'list_hosts' }),
    spawn: (spec) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (r) => {
          inFlightSpawns.delete(corrId);
          queuedSpawns.delete(corrId);
          const st = get();
          const ok = !!r.sessionId && !r.error;
          if (ok) {
            st.refreshAgents();
            // Only take over the focus area if the user is still watching this
            // spawn (they may have moved to another session meanwhile).
            const watching = st.focusedSpawnId === corrId;
            set((cur) => ({
              pendingSpawns: cur.pendingSpawns.filter((p) => p.corrId !== corrId),
              ...(watching ? { focusedId: r.sessionId, focusedSpawnId: null, pane: 'chat' as const } : {}),
            }));
          } else {
            set((cur) => ({
              pendingSpawns: cur.pendingSpawns.map((p) => (p.corrId === corrId ? { ...p, error: r.error ?? 'Spawn failed' } : p)),
            }));
          }
          resolve(r);
        });
        const remote = spec.hostId ? get().hosts.find((h) => h.id === spec.hostId) : undefined;
        const where = (spec.workspace.kind === 'worktree' ? spec.workspace.repo : spec.workspace.cwd) ?? '';
        const previous = get().focusedId;
        if (previous && wantsPty(previous)) subscribeAgent(previous);
        set((st) => ({
          modal: 'none',
          focusedId: null,
          focusedSpawnId: corrId,
          pendingSpawns: [...st.pendingSpawns, {
            corrId,
            name: spec.name,
            hostId: remote ? remote.id : undefined,
            hostName: remote ? remote.name ?? remote.id : undefined,
            paddler: spec.paddler?.slug,
            label: [spec.paddler?.slug, spec.agent, where.split('/').filter(Boolean).pop()].filter(Boolean).join(' · '),
            // Until the daemon's first progress report arrives, say what the
            // client is actually waiting on rather than implying work has begun.
            phase: get().conn !== 'connected'
              ? 'Offline — will send once reconnected…'
              : remote ? `Waiting for ${remote.name ?? remote.id} to start the session…` : 'Waiting for daemon to start the session…',
            startedAt: Date.now(),
            error: null,
          }],
        }));
        syncAudioFocus();
        (client.send({ t: 'spawn_agent', spec, corrId }) ? inFlightSpawns : queuedSpawns).add(corrId);
      }),
    // The daemon broadcasts the renamed host list to every browser.
    renameHost: (hostId, name) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'rename_host', hostId, name, corrId });
      }),
    reportClientDiag: sendClientDiag,
    send: (m) => client.send(m),
  };
});
