import { sessionRoute } from '../messaging';
import type {
  AutomationJob,
  AutomationRun,
  AvailablePaddler,
  PaddlerAction,
  PaddlerCommit,
  PaddlerDetails,
  DashboardAccess,
  DashboardAccessAction,
  PeopleAdminAction,
  PersonInfo,
  TelegramAdminAction,
  TelegramAdminResult,
  CollectionsPage,
  DashboardRead,
  DashboardWrite,
  DashboardSpawn,
  DashboardSpawnPhase,
  PaddlerCreateInput,
  PaddlerProposal,
  PaddlerSettings,
  PaddlerView,
  IntentView,
  ScheduleView,
  TimerView,
  TriggerActionVerb,
  TriggerSpec,
  TriggerView,
  ClientMsg,
  ArtifactRevisionInfo,
} from '../wire';
import { type StoreContext, type MessageHandlers, type MessageOf, type AckMessage, type AckResult, LOCAL_HOST_ID, isLocalHost } from './shared';
import type { AdminRequests } from './messaging';
import type { SessionView } from './sessions';

// One host's triggers, timers, standing intents, and paddler.md schedules
// (docs/orchestration.md, "Step 3 design"), as last listed or, for this daemon,
// broadcast.
export interface OrchestrationState {
  triggers: TriggerView[];
  timers: TimerView[];
  intents: IntentView[];
  schedules: ScheduleView[];
}

export interface HostOrchestration {
  // null until the first list_orchestration reply or broadcast.
  lists: OrchestrationState | null;
  // Why the last list_orchestration failed (e.g. an older daemon).
  error: string | null;
}

export type OrchestrationTab = 'triggers' | 'schedules' | 'timers' | 'intents';

// What the orchestration modal shows: a tab of one host's lists, optionally
// filtered to one of that host's paddlers.
export interface OrchestrationView {
  tab: OrchestrationTab;
  hostId: string;
  paddler?: string;
}

// One host's standing paddlers as last listed or broadcast by it.
export interface HostPaddlers {
  paddlers: PaddlerView[];
  available: AvailablePaddler[];
  proposals: PaddlerProposal[];
  error?: string;
}

// What a paddler modal acts on: a paddler (slug) or a proposal (id), on a host.
export interface PaddlerTarget {
  hostId: string;
  slug?: string;
  proposalId?: string;
  // The file the files modal opens on.
  file?: 'paddler' | 'memory';
}

// One host's scheduled scripts and their recent runs (list_automation).
export interface HostAutomation {
  jobs: AutomationJob[];
  runs: AutomationRun[];
  loading: boolean;
  error: string | null;
}
const EMPTY_HOST_AUTOMATION: HostAutomation = { jobs: [], runs: [], loading: false, error: null };
type AutomationCommand =
  | { t: 'list_automation' }
  | { t: 'set_automation_enabled'; id: string; enabled: boolean }
  | { t: 'delete_automation_job' | 'sync_automation_job' | 'run_automation_job'; id: string; reviewToken?: string };

// A standing paddler, unique across hosts.
export function paddlerKey(hostId: string, slug: string): string {
  return `${hostId}\n${slug}`;
}

// Ring colors that tell paddlers apart in the rail: each non-archived paddler,
// in key order across hosts, steps the hue by the golden angle so neighbors
// stay far apart however many there are.
export function paddlerColors(paddlersByHost: Record<string, HostPaddlers>): Map<string, string> {
  const keys: string[] = [];
  for (const [hostId, list] of Object.entries(paddlersByHost)) {
    for (const paddler of list.paddlers) {
      if (paddler.status !== 'archived') keys.push(paddlerKey(hostId, paddler.slug));
    }
  }
  keys.sort();
  return new Map(keys.map((key, index) => [key, `oklch(70% 0.16 ${Math.round((25 + index * 137.508) % 360)})`]));
}

// The standing paddler a rail session speaks for, from its host's roster.
// `primary` is false for a per-thread paddler's other sessions.
export interface SessionPaddler {
  key: string;
  hostId: string;
  slug: string;
  name: string;
  primary: boolean;
  color: string;
}

export function sessionPaddlers(sessions: Record<string, SessionView>, paddlersByHost: Record<string, HostPaddlers>): Map<string, SessionPaddler> {
  const byRoute = new Map<string, SessionPaddler>();
  const colors = paddlerColors(paddlersByHost);
  for (const [hostId, list] of Object.entries(paddlersByHost)) {
    for (const paddler of list.paddlers) {
      if (paddler.status === 'archived') continue;
      const key = paddlerKey(hostId, paddler.slug);
      const color = colors.get(key)!;
      for (const id of paddler.sessionIds) {
        byRoute.set(`${hostId}\n${id}`, { key, hostId, slug: paddler.slug, name: paddler.name, primary: id === paddler.primarySessionId, color });
      }
    }
  }
  const result = new Map<string, SessionPaddler>();
  if (!byRoute.size) return result;
  for (const session of Object.values(sessions)) {
    const route = sessionRoute(session);
    const paddler = byRoute.get(`${route.hostId ?? LOCAL_HOST_ID}\n${route.sessionId}`);
    if (paddler) result.set(session.id, paddler);
  }
  return result;
}

export interface OrchestrationStore {
  // Scheduled scripts per host (LOCAL_HOST_ID for this daemon).
  automationByHost: Record<string, HostAutomation>;
  // Standing paddlers per host (keyed by host ID): hydrated by
  // list_paddlers and replaced wholesale by each host's broadcasts.
  paddlersByHost: Record<string, HostPaddlers>;
  paddlerTarget: PaddlerTarget | null;
  // Per host (LOCAL_HOST_ID for this one): bumped by its dashboard_changed.
  dashboardVersions: Record<string, number>;
  // Keyed by host (LOCAL_HOST_ID for this one).
  orchestrationByHost: Record<string, HostOrchestration>;
  orchestrationView: OrchestrationView | null;
  // The proposed trigger the review modal shows.
  triggerProposal: { hostId: string; id: string } | null;
  openPaddlerModal: (modal: 'paddler-new' | 'paddler-details' | 'paddler-rename' | 'paddler-files' | 'paddler-history' | 'paddler-collections' | 'paddler-proposal', target: PaddlerTarget) => void;
  openOrchestration: (view?: Partial<OrchestrationView>) => void;
  openTriggerProposal: (id: string, hostId?: string) => void;
  // The spawn modal for a session of a paddler, filled in with its defaults.
  openSpawnForPaddler: (hostId: string, slug: string) => void;
  /** Re-lists one host's scheduled scripts, or every reachable host's without one. */
  refreshAutomation: (hostId?: string) => Promise<void>;
  setAutomationEnabled: (hostId: string, id: string, enabled: boolean) => Promise<void>;
  /** Unregister a scheduled script, or re-register it from its current frontmatter,
   * approving the source change reviewToken names. */
  automationJobCommand: (hostId: string, t: 'delete_automation_job' | 'sync_automation_job' | 'run_automation_job', id: string, reviewToken?: string) => Promise<void>;
  // Standing paddlers (docs/orchestration.md). hostId omitted = this daemon.
  refreshPaddlers: (hostId?: string) => void;
  createPaddler: (input: PaddlerCreateInput, hostId?: string) => Promise<AckResult>;
  registerPaddler: (home: string, hostId?: string) => Promise<AckResult>;
  actOnPaddler: (slug: string, action: PaddlerAction, hostId?: string) => Promise<AckResult>;
  // Dismisses one failed inbox item, or all of them without item.
  dismissPaddlerInbox: (slug: string, item?: { kind: string; id: string }, hostId?: string) => Promise<AckResult>;
  revokePaddlerFileGrant: (slug: string, path: string, hostId?: string) => Promise<AckResult>;
  renamePaddler: (slug: string, newSlug: string, hostId: string) => Promise<AckResult>;
  // Moves slug next to targetSlug (after it when after) in hostId's roster.
  reorderPaddler: (slug: string, targetSlug: string, after: boolean, hostId: string) => Promise<AckResult>;
  getPaddlerFiles: (slug: string, hostId?: string) => Promise<{ paddlerMd: string; memoryMd: string }>;
  updatePaddlerFiles: (slug: string, files: { paddlerMd?: string; memoryMd?: string }, hostId?: string) => Promise<AckResult>;
  updatePaddlerSettings: (slug: string, settings: PaddlerSettings, hostId?: string) => Promise<AckResult>;
  getPaddlerHistory: (slug: string, hostId?: string) => Promise<PaddlerCommit[]>;
  getPaddlerDetails: (slug: string, hostId?: string) => Promise<PaddlerDetails>;
  requestTelegramAdmin: (slug: string, action: TelegramAdminAction, hostId?: string, signal?: AbortSignal) => Promise<TelegramAdminResult>;
  // Lists or changes who else may message paddlers on the host; resolves to
  // everyone on it afterwards.
  requestPeopleAdmin: (slug: string, action: PeopleAdminAction, hostId?: string, signal?: AbortSignal) => Promise<PersonInfo[]>;
  // Reads or changes who else may use the paddler's dashboard; resolves to
  // the access afterwards.
  requestDashboardAccess: (slug: string, action: DashboardAccessAction, hostId?: string, signal?: AbortSignal) => Promise<DashboardAccess>;
  // Local host only: a paddler's collections, plus one page of collection's documents.
  getPaddlerCollections: (slug: string, collection?: string, cursor?: string) => Promise<CollectionsPage>;
  getPaddlerDashboard: (slug: string, hostId: string | undefined, signal: AbortSignal) => Promise<ArtifactRevisionInfo>;
  readDashboardCollections: (read: Exclude<DashboardRead, { op: 'view' }>, signal: AbortSignal) => Promise<unknown>;
  // Changes a document in the pinned dashboard paddler's own collections.
  // Never queued for replay: a lost connection fails the write instead.
  writeDashboardCollection: (write: DashboardWrite, signal: AbortSignal) => Promise<unknown>;
  // Starts a session of the dashboard's paddler with a user-confirmed prompt.
  startDashboardSession: (request: DashboardSpawn, onProgress: (phase: DashboardSpawnPhase) => void) => Promise<AckResult>;
  revertPaddler: (slug: string, sha: string, hostId?: string) => Promise<AckResult>;
  // Asks a rail session to draft a paddler from what it has learned.
  promoteToPaddler: (sessionId: string) => Promise<AckResult>;
  resolvePaddlerProposal: (id: string, approve: boolean, edits: { paddlerMd?: string; memoryMd?: string }, hostId?: string) => Promise<AckResult>;
  // Proactive orchestration (docs/orchestration.md, "Step 3 design").
  // hostId omitted = this daemon.
  refreshOrchestration: (hostId?: string) => void;
  // spec replaces the proposed spec when approving.
  resolveTrigger: (id: string, approve: boolean, spec?: TriggerSpec, hostId?: string) => Promise<AckResult>;
  actOnTrigger: (id: string, action: TriggerActionVerb, hostId?: string) => Promise<AckResult>;
  cancelTimer: (id: string, hostId?: string) => Promise<AckResult>;
  cancelIntent: (id: string, hostId?: string) => Promise<AckResult>;
}

export function createOrchestrationStore({ get, set, send, nextCorr, pendingAcks, inFlightSpawns, routeFor }: StoreContext, { requestAdmin, finishAdmin }: AdminRequests) {
  // list_paddlers requests in flight, by corrId → host.
  const pendingPaddlerLists = new Map<string, string>();
  const pendingPaddlerFiles = new Map<string | undefined, { resolve: (files: { paddlerMd: string; memoryMd: string }) => void; reject: (error: Error) => void }>();
  const pendingPaddlerHistory = new Map<string | undefined, { resolve: (commits: PaddlerCommit[]) => void; reject: (error: Error) => void }>();
  const pendingPaddlerDetails = new Map<string | undefined, { resolve: (details: PaddlerDetails) => void; reject: (error: Error) => void }>();

  const pendingCollections = new Map<string | undefined, { resolve: (page: CollectionsPage) => void; reject: (error: Error) => void }>();
  const pendingDashboardReads = new Map<string | undefined, (result?: unknown, error?: string) => void>();
  const dashboardSpawnProgress = new Map<string | undefined, (phase: DashboardSpawnPhase) => void>();
  // list_orchestration requests in flight, by the host they list.
  const pendingOrchestrationLists = new Map<string, string>();

  const pendingAutomation = new Map<string, { hostId: string; listing: boolean; resolve: () => void; reject: (error: Error) => void }>();

  // Orchestration commands answer with a plain ack; this daemon broadcasts its
  // changed lists to every client, a remote host's are listed again.
  const sendOrchestrationCommand = (msg: Extract<ClientMsg, { t: 'trigger_resolve' | 'trigger_action' | 'timer_cancel' | 'intent_cancel' }>, hostId?: string) => new Promise<AckResult>((resolve) => {
    const corrId = nextCorr();
    const remote = !isLocalHost(hostId);
    pendingAcks.set(corrId, (result) => {
      if (result.error) console.warn('Orchestration command failed', { command: msg.t, id: msg.id, hostId, error: result.error });
      else if (remote) get().refreshOrchestration(hostId);
      resolve(result);
    });
    send({ ...msg, ...(remote ? { hostId } : {}), corrId });
  });
  // Every automation command answers with its host's fresh job list (or an
  // error), so the reply settles that host's entry.
  const sendAutomation = (hostId: string, msg: AutomationCommand) => new Promise<void>((resolve, reject) => {
    const corrId = nextCorr();
    const key = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId;
    const listing = msg.t === 'list_automation';
    pendingAutomation.set(corrId, { hostId: key, listing, resolve, reject });
    if (listing) set((st) => ({ automationByHost: { ...st.automationByHost, [key]: { ...(st.automationByHost[key] ?? EMPTY_HOST_AUTOMATION), loading: true, error: null } } }));
    send({ ...msg, ...(key === LOCAL_HOST_ID ? {} : { hostId: key }), corrId });
  });
  const settleAutomation = (corrId: string | undefined, error: string | undefined, listing?: { jobs: AutomationJob[]; runs: AutomationRun[] }) => {
    const pending = corrId ? pendingAutomation.get(corrId) : undefined;
    // Only correlated replies are sent; one without a pending request is stale.
    if (!pending || !corrId) return;
    pendingAutomation.delete(corrId);
    // A failed job command leaves the host's list as it was; the row shows the error.
    if (listing || pending.listing) {
      set((st) => {
        const previous = st.automationByHost[pending.hostId] ?? EMPTY_HOST_AUTOMATION;
        const next: HostAutomation = listing ? { ...listing, loading: false, error: null } : { ...previous, loading: false, error: error ?? null };
        return { automationByHost: { ...st.automationByHost, [pending.hostId]: next } };
      });
    }
    if (error) pending.reject(new Error(error));
    else pending.resolve();
  };
  // Paddler commands answer with a plain ack. Re-list remote hosts because
  // their broadcasts don't reach this browser, and re-list after any rename.
  const sendPaddlerCommand = (msg: Extract<ClientMsg, { t: `paddler_${string}` }>, hostId?: string) => new Promise<AckResult>((resolve) => {
    const corrId = nextCorr();
    pendingAcks.set(corrId, (result) => {
      if (!result.error && (msg.t === 'paddler_rename' || !isLocalHost(hostId))) get().refreshPaddlers(hostId);
      resolve(result);
    });
    if (!send({ ...msg, ...(isLocalHost(hostId) ? {} : { hostId }), corrId })) {
      pendingAcks.delete(corrId);
      resolve({ error: 'Not connected to Tandem' });
    }
  });
  const requestDashboard = (request: ({ t: 'dashboard_read' } & DashboardRead) | ({ t: 'dashboard_write' } & DashboardWrite), signal: AbortSignal) => new Promise<unknown>((resolve, reject) => {
    signal.throwIfAborted();
    const corrId = nextCorr();
    const finish = (result?: unknown, error?: string) => {
      pendingDashboardReads.delete(corrId);
      clearTimeout(timeout);
      signal.removeEventListener('abort', abort);
      if (error || result === undefined) reject(new Error(error || 'Dashboard unavailable'));
      else resolve(result);
    };
    const abort = () => finish(undefined, 'Dashboard request cancelled');
    const timeout = setTimeout(() => finish(undefined, 'Dashboard request timed out'), 15_000);
    signal.addEventListener('abort', abort, { once: true });
    pendingDashboardReads.set(corrId, finish);
    if (!send({ ...request, corrId })) finish(undefined, 'Not connected to Tandem');
  });

  const settleDashboard = (msg: MessageOf<'dashboard_read_result' | 'dashboard_write_result'>) => {
    pendingDashboardReads.get(msg.corrId)?.(msg.result, msg.error);
  };

  const messages = {
    automation(msg) {
      settleAutomation(msg.corrId, msg.error, msg.error ? undefined : { jobs: msg.jobs ?? [], runs: msg.runs ?? [] });
    },
    paddlers(msg) {
      const listedHost = msg.corrId ? pendingPaddlerLists.get(msg.corrId) : undefined;
      if (msg.corrId) pendingPaddlerLists.delete(msg.corrId);
      // A broadcast carries no corrId and comes from this daemon.
      const hostId = listedHost ?? msg.hostId ?? LOCAL_HOST_ID;
      set((st) => ({
        paddlersByHost: {
          ...st.paddlersByHost,
          [hostId]: { paddlers: msg.paddlers ?? [], available: msg.available ?? [], proposals: msg.proposals ?? [] },
        },
      }));
    },
    orchestration(msg) {
      const host = isLocalHost(msg.hostId) ? LOCAL_HOST_ID : msg.hostId!;
      if (msg.corrId) pendingOrchestrationLists.delete(msg.corrId);
      const lists = { triggers: msg.triggers ?? [], timers: msg.timers ?? [], intents: msg.intents ?? [], schedules: msg.schedules ?? [] };
      set((st) => ({ orchestrationByHost: { ...st.orchestrationByHost, [host]: { lists, error: null } } }));
    },
    paddler_files(msg) {
      const pending = pendingPaddlerFiles.get(msg.corrId);
      if (pending) {
        pendingPaddlerFiles.delete(msg.corrId);
        pending.resolve({ paddlerMd: msg.paddlerMd ?? '', memoryMd: msg.memoryMd ?? '' });
      }
    },
    paddler_history(msg) {
      const pending = pendingPaddlerHistory.get(msg.corrId);
      if (pending) {
        pendingPaddlerHistory.delete(msg.corrId);
        pending.resolve(msg.commits ?? []);
      }
    },
    paddler_details(msg) {
      const pending = pendingPaddlerDetails.get(msg.corrId);
      if (pending) {
        pendingPaddlerDetails.delete(msg.corrId);
        pending.resolve({ slug: msg.slug, inbox: msg.inbox ?? [], threads: msg.threads ?? [], fileGrants: msg.fileGrants ?? [], lastMessages: msg.lastMessages });
      }
    },
    telegram_admin(msg) {
      const finish = finishAdmin(msg.corrId);
      if (finish) {
        if (msg.error) finish(undefined, msg.error);
        else finish({
          bots: msg.bots ?? [],
          ...(msg.invite ? { invite: msg.invite } : {}),
        });
      }
    },
    people_admin(msg) {
      finishAdmin(msg.corrId)?.(msg.people ?? []);
    },
    dashboard_access(msg) {
      finishAdmin(msg.corrId)?.(msg.access);
    },
    collections(msg) {
      const pending = pendingCollections.get(msg.corrId);
      if (pending) {
        pendingCollections.delete(msg.corrId);
        pending.resolve({ slug: msg.slug, collections: msg.collections ?? [], docs: msg.docs, nextCursor: msg.nextCursor });
      }
    },
    dashboard_spawn_progress(msg) {
      dashboardSpawnProgress.get(msg.corrId)?.(msg.phase);
    },
    dashboard_read_result: settleDashboard,
    dashboard_write_result: settleDashboard,
    dashboard_changed(msg) {
      set((st) => {
        const hostId = msg.hostId ?? LOCAL_HOST_ID;
        return { dashboardVersions: { ...st.dashboardVersions, [hostId]: (st.dashboardVersions[hostId] ?? 0) + 1 } };
      });
    },
  } satisfies MessageHandlers;

  function onAutomationAck(msg: AckMessage): boolean {
    if (msg.corrId && pendingAutomation.has(msg.corrId)) {
      // An unreachable or refusing host answers a routed command with an error ack.
      settleAutomation(msg.corrId, msg.error ?? 'automation request failed');
      return true;
    }
    return false;
  }

  function onDashboardAck(msg: AckMessage): boolean {
    const dashboardPending = msg.corrId ? pendingDashboardReads.get(msg.corrId) : undefined;
    if (dashboardPending) {
      dashboardPending(undefined, msg.error ?? 'Dashboard unavailable');
      return true;
    }
    return false;
  }

  function onListsAck(msg: AckMessage): boolean {
    const paddlerListHost = msg.corrId ? pendingPaddlerLists.get(msg.corrId) : undefined;
    if (msg.corrId && paddlerListHost !== undefined) {
      pendingPaddlerLists.delete(msg.corrId);
      const error = msg.error ?? 'paddlers unavailable';
      set((st) => ({
        paddlersByHost: { ...st.paddlersByHost, [paddlerListHost]: { ...(st.paddlersByHost[paddlerListHost] ?? { paddlers: [], available: [], proposals: [] }), error } },
      }));
      return true;
    }
    const orchestrationHost = msg.corrId ? pendingOrchestrationLists.get(msg.corrId) : undefined;
    if (msg.corrId && orchestrationHost !== undefined) {
      pendingOrchestrationLists.delete(msg.corrId);
      console.warn('list_orchestration failed', { hostId: orchestrationHost, error: msg.error });
      const error = msg.error ?? 'orchestration unavailable';
      set((st) => ({ orchestrationByHost: { ...st.orchestrationByHost, [orchestrationHost]: { lists: st.orchestrationByHost[orchestrationHost]?.lists ?? null, error } } }));
      return true;
    }
    const paddlerReadPending = msg.corrId ? (pendingPaddlerFiles.get(msg.corrId) ?? pendingPaddlerHistory.get(msg.corrId) ?? pendingPaddlerDetails.get(msg.corrId) ?? pendingCollections.get(msg.corrId)) : undefined;
    if (paddlerReadPending && msg.corrId) {
      pendingPaddlerFiles.delete(msg.corrId);
      pendingPaddlerHistory.delete(msg.corrId);
      pendingPaddlerDetails.delete(msg.corrId);
      pendingCollections.delete(msg.corrId);
      paddlerReadPending.reject(new Error(msg.error ?? 'paddler unavailable'));
      return true;
    }
    return false;
  }

  function disconnectDashboard(): void {
    for (const finish of pendingDashboardReads.values()) finish(undefined, 'Disconnected from Tandem');
  }

  function clearPendingLists(): void {
    pendingPaddlerLists.clear();
    pendingOrchestrationLists.clear();
  }

  const state: OrchestrationStore = {
    automationByHost: {},
    paddlersByHost: {},
    paddlerTarget: null,
    dashboardVersions: {},
    orchestrationByHost: {},
    orchestrationView: null,
    triggerProposal: null,
    openPaddlerModal: (modal, target) => {
      set({ modal, spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: null, adaptersHostId: null, paddlerTarget: target, orchestrationView: null, triggerProposal: null });
    },
    openOrchestration: (view) => {
      const hostId = isLocalHost(view?.hostId) ? LOCAL_HOST_ID : view!.hostId!;
      get().refreshOrchestration(hostId);
      // The schedules tab also lists scheduled scripts: the host's own, or,
      // for one paddler, those on any host that wake it.
      void get().refreshAutomation(view?.paddler ? undefined : hostId).catch(() => undefined);
      set({ modal: 'orchestration', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: null, adaptersHostId: null, paddlerTarget: null, triggerProposal: null, orchestrationView: { tab: view?.tab ?? 'triggers', hostId, ...(view?.paddler ? { paddler: view.paddler } : {}) } });
    },
    openTriggerProposal: (id, hostId) => {
      const host = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId!;
      // A remote host's changes are not broadcast here.
      if (host !== LOCAL_HOST_ID) get().refreshOrchestration(host);
      set({ modal: 'trigger-proposal', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: null, adaptersHostId: null, paddlerTarget: null, orchestrationView: null, triggerProposal: { hostId: host, id } });
    },
    openSpawnForPaddler: (hostId, slug) => {
      get().refreshHosts();
      set({ modal: 'spawn', spawnHandoffFrom: null, spawnHostId: hostId, fleetFocusHostId: null, paddlerTarget: { hostId, slug } });
    },
    refreshAutomation: (hostId) => {
      const targets = hostId ? [hostId] : [LOCAL_HOST_ID, ...get().hosts
        .filter((host) => !host.local && !isLocalHost(host.id) && (host.status === 'connected' || host.status === 'accepted'))
        .map((host) => host.id)];
      if (!hostId) {
        // A full refresh drops hosts that are no longer reachable.
        set((st) => ({ automationByHost: Object.fromEntries(targets.map((id) => [id, st.automationByHost[id] ?? EMPTY_HOST_AUTOMATION])) }));
      }
      return Promise.all(targets.map((target) => sendAutomation(target, { t: 'list_automation' }))).then(() => undefined);
    },
    setAutomationEnabled: (hostId, id, enabled) => sendAutomation(hostId, { t: 'set_automation_enabled', id, enabled }),
    automationJobCommand: (hostId, t, id, reviewToken) => sendAutomation(hostId, { t, id, ...(reviewToken && { reviewToken }) }),
    refreshPaddlers: (hostId) => {
      const host = hostId || LOCAL_HOST_ID;
      const corrId = nextCorr();
      pendingPaddlerLists.set(corrId, host);
      send(isLocalHost(host) ? { t: 'list_paddlers', corrId } : { t: 'list_paddlers', hostId: host, corrId });
    },
    createPaddler: (input, hostId) => sendPaddlerCommand({ t: 'paddler_create', ...input }, hostId),
    registerPaddler: (home, hostId) => sendPaddlerCommand({ t: 'paddler_register', home }, hostId),
    actOnPaddler: (slug, action, hostId) => sendPaddlerCommand({ t: 'paddler_action', slug, action }, hostId),
    dismissPaddlerInbox: (slug, item, hostId) => sendPaddlerCommand({ t: 'paddler_inbox_dismiss', slug, ...(item ? { inboxKind: item.kind, id: item.id } : {}) }, hostId),
    revokePaddlerFileGrant: (slug, path, hostId) => sendPaddlerCommand({ t: 'paddler_file_grant_revoke', slug, path }, hostId),
    renamePaddler: async (slug, newSlug, hostId) => {
      const result = await sendPaddlerCommand({ t: 'paddler_rename', slug, newSlug }, hostId);
      if (!result.error) {
        const { modal, paddlerTarget, setModal } = get();
        if ((modal === 'paddler-rename' || modal === 'paddler-details')
          && paddlerTarget?.hostId === hostId && paddlerTarget.slug === slug) setModal('none');
      }
      return result;
    },
    reorderPaddler: async (slug, targetSlug, after, hostId) => {
      // Show the move at once; the daemon's roster replaces it either way.
      set((st) => {
        const list = st.paddlersByHost[hostId];
        if (!list) return {};
        const moved = list.paddlers.find((paddler) => paddler.slug === slug);
        const rest = list.paddlers.filter((paddler) => paddler.slug !== slug);
        const at = rest.findIndex((paddler) => paddler.slug === targetSlug);
        if (!moved || at < 0) return {};
        rest.splice(after ? at + 1 : at, 0, moved);
        return { paddlersByHost: { ...st.paddlersByHost, [hostId]: { ...list, paddlers: rest } } };
      });
      const result = await sendPaddlerCommand({ t: 'paddler_reorder', slug, targetSlug, after }, hostId);
      if (result.error) get().refreshPaddlers(hostId);
      return result;
    },
    getPaddlerFiles: (slug, hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingPaddlerFiles.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'paddler_files', slug, corrId } : { t: 'paddler_files', slug, hostId, corrId });
    }),
    updatePaddlerFiles: (slug, files, hostId) => sendPaddlerCommand({ t: 'paddler_update', slug, ...files }, hostId),
    updatePaddlerSettings: (slug, settings, hostId) => sendPaddlerCommand({ t: 'paddler_settings', slug, settings }, hostId),
    getPaddlerHistory: (slug, hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingPaddlerHistory.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'paddler_history', slug, corrId } : { t: 'paddler_history', slug, hostId, corrId });
    }),
    getPaddlerDetails: (slug, hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingPaddlerDetails.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'paddler_details', slug, corrId } : { t: 'paddler_details', slug, hostId, corrId });
    }),
    requestTelegramAdmin: (slug, action, hostId, signal) =>
      requestAdmin<TelegramAdminResult>('Telegram', { t: 'telegram_admin', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    requestPeopleAdmin: (slug, action, hostId, signal) =>
      requestAdmin<PersonInfo[]>('People', { t: 'people_admin', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    requestDashboardAccess: (slug, action, hostId, signal) =>
      requestAdmin<DashboardAccess>('Dashboard access', { t: 'dashboard_access', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    getPaddlerCollections: (slug, collection, cursor) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingCollections.set(corrId, { resolve, reject });
      send({ t: 'list_collections', slug, ...(collection ? { collection } : {}), ...(cursor ? { cursor } : {}), corrId });
    }),
    getPaddlerDashboard: (slug, hostId, signal) => requestDashboard({ t: 'dashboard_read', slug, ...(isLocalHost(hostId) ? {} : { hostId }), op: 'view' }, signal) as Promise<ArtifactRevisionInfo>,
    readDashboardCollections: (read, signal) => requestDashboard({ t: 'dashboard_read', ...read }, signal),
    writeDashboardCollection: (write, signal) => requestDashboard({ t: 'dashboard_write', ...write }, signal),
    startDashboardSession: (request, onProgress) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      dashboardSpawnProgress.set(corrId, onProgress);
      pendingAcks.set(corrId, (result) => {
        inFlightSpawns.delete(corrId);
        dashboardSpawnProgress.delete(corrId);
        resolve(result);
      });
      // Never queued for replay: a reconnect must not start a second session.
      if (!send({ t: 'dashboard_spawn', ...request, corrId })) {
        const finish = pendingAcks.get(corrId);
        pendingAcks.delete(corrId);
        finish?.({ error: 'Not connected to Tandem' });
        return;
      }
      inFlightSpawns.add(corrId);
    }),
    revertPaddler: (slug, sha, hostId) => sendPaddlerCommand({ t: 'paddler_revert', slug, sha }, hostId),
    promoteToPaddler: (sessionId) => {
      const route = routeFor(sessionId);
      return sendPaddlerCommand({ t: 'paddler_promote', sessionId: route.sessionId }, route.hostId);
    },
    resolvePaddlerProposal: (id, approve, edits, hostId) => sendPaddlerCommand({ t: 'paddler_proposal_resolve', id, approve, ...edits }, hostId),
    refreshOrchestration: (hostId) => {
      const corrId = nextCorr();
      const remote = !isLocalHost(hostId);
      pendingOrchestrationLists.set(corrId, remote ? hostId! : LOCAL_HOST_ID);
      send({ t: 'list_orchestration', ...(remote ? { hostId } : {}), corrId });
    },
    resolveTrigger: (id, approve, spec, hostId) => sendOrchestrationCommand({ t: 'trigger_resolve', id, approve, ...(approve && spec ? { spec } : {}) }, hostId),
    actOnTrigger: (id, action, hostId) => sendOrchestrationCommand({ t: 'trigger_action', id, action }, hostId),
    cancelTimer: (id, hostId) => sendOrchestrationCommand({ t: 'timer_cancel', id }, hostId),
    cancelIntent: (id, hostId) => sendOrchestrationCommand({ t: 'intent_cancel', id }, hostId),
  };

  return {
    state,
    messages,
    onAutomationAck,
    onDashboardAck,
    onListsAck,
    disconnectDashboard,
    clearPendingLists,
  };
}
