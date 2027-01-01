// The client state store: a projection of daemon messages (docs/ui.md). The
// browser holds no authoritative state — every field here is derived from a
// ServerMsg. Built on zustand (lightweight, no framework). The WsClient is owned
// here so actions and the reducer share one socket.

import { create } from 'zustand';
import { WsClient, resolveToken, type ConnState, type LinkHealth } from './ws/client';
import type { AudioPosition } from './audio/engine';
import { getListeningAgentId, getState as getEngineState, setPlaylist as setEnginePlaylist, unlockPlayback } from './audio/engine';
import { ptyHub } from './terminal/ptyHub';
import { shellHub } from './terminal/shellHub';
import { browserHub } from './terminal/browserHub';
import { frontendVersion } from './version';
import { loadAppearance, saveAppearance, type Appearance } from './appearance';
import { loadSpawnCache, saveSpawnCache, type DirsStatus, type HostProfiles } from './spawnCache';
import { controllableHosts, findAgentByAddress, readableHosts, sessionRoute } from './messaging';
import { NEW_REPO_SESSION_PREFIX } from './newRepoSession';
import { parseSessionRoute, sessionUrl } from './sessionLinks';
import { NEW_PADDLER_SESSION_PREFIX } from './newPaddlerSession';
import { QUICK_SEND_HISTORY, quickSendStatus, type QuickSendPrefs, type QuickSendRecord, type QuickSendTarget } from './quickSend';
import type {
  QuickSendAttachment,
  SessionStatus,
  SessionSummary,
  SubagentInfo,
  SessionBuild,
  AgentAddress,
  AgentCatalog,
  AgentLink,
  AgentLinkPeer,
  AgentLinkInput,
  AgentWaitingOn,
  Annotation,
  Approval,
  AutomationJob,
  AutomationRun,
  BrowserDialog,
  BrowserInputWire,
  BrowserSurface,
  BrowserInstance,
  BrowserInstanceGrant,
  BrowserInstanceSource,
  BrowserWindowMode,
  BrowserPages,
  BrowserSnapshot,
  Channel,
  ClosePreview,
  CleanupDiskUsage,
  CleanupReport,
  AvailablePaddler,
  PaddlerAction,
  PaddlerCommit,
  PaddlerDetails,
  DashboardAccess,
  DashboardAccessAction,
  PeopleAdminAction,
  PersonInfo,
  HeldMessage,
  InviteAgent,
  CreatedInvite,
  InviteInfo,
  InvitePreview,
CreatedPairing, HostLinkAccess, HostLinkInfo, HostLinkLevel, HostLinkList, HostPreview,
  InviteTerms,
  RelaySettings,
  RelayStatus,
  SessionLineage,
  StartedSession,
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
  GitRefInfo,
  AgentDistributions,
  McpServerStatus,
  FederationHost,
  HostMetric,
  EmbeddingStatus,
  InferenceSettings,
  InferenceUsageDays,
  InferenceUsageGrouping,
  InferenceUsageReport,
  GalleryArtifact,
  ArtifactRevisionInfo,
  Profile,
  NewRepoSessionTargets,
  RepoInfo,
  ResumableSession,
  ResumeCatalog,
  SessionSearchResult,
  ServerMsg,
  SessionConfigOption,
  SessionModeState,
  AttentionItem,
  AttentionUpdate,
  SlashCommand,
  SpawnSpec,
  SpawnOptions,
  PromptBlock,
  QueuedPrompt,
  WireEvent,
  WorkspaceDiff,
  WorkspaceEntry,
  ClientDiag,
  ContextMarker,
  SessionEvent,
  ElicitationAction,
  ElicitationContent,
} from './wire';
import { MAX_CLIENT_MESSAGE_BYTES } from './wire';
import { isHidden, turnPlacement, type NotificationsOrder } from './attentionLayout';

// The focus/bandwidth rules: browser frames stream only for the focused Browser
// pane, and raw PTY / worktree-shell scrollback streams only for the focused
// CLI or Terminal view. In particular, a page load must not replay every
// agent's terminal history before the user asks to see it.
const BASE_CHANNELS: Channel[] = ['transcript', 'terminals', 'status'];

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
const DEFAULT_BROWSER_INSTANCES: BrowserInstance[] = [{ id: DEFAULT_BROWSER_ID, name: 'Default' }];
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

export function secretRequestFromEvent({ kind: _kind, ...request }: Extract<SessionEvent, { kind: 'secret_request' }>): SecretRequest {
  return request;
}

// Severity of a completed-turn notification, in ascending order of urgency.
// success = the agent finished its turn cleanly (green); attention = it needs
// user input, e.g. a pending approval or browser takeover (yellow); failure =
// the turn errored out (red).
export type NotifSeverity = 'success' | 'attention' | 'failure';
export type ThreadAudioState = 'idle' | 'rendering' | 'ready' | 'error';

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

// Severity a status transition should raise as a completed-turn notification,
// or null when the transition is not worth notifying about. A pending approval
// or browser takeover surfaces its own actionable card and contributes
// 'attention' to the badges directly (see agentBadge), so 'blocked' itself is
// intentionally not notified here to avoid duplicate cards.
function turnNotificationSeverity(prev: SessionStatus, next: SessionStatus): NotifSeverity | null {
  if (next === 'error' && prev !== 'error') return 'failure';
  if (next === 'idle' && prev === 'working') return 'success';
  return null;
}

// Why a session's build is outdated and how it moves onto the current one.
export function buildExplanation(build: SessionBuild): string {
  const current = build.current || 'the current build';
  const move = build.updatesOnWake
    ? `It moves to ${current} by itself when its harness next starts; restart the harness to move now.`
    : `Restart the harness to move it to ${current} (this interrupts a running turn).`;
  const install = build.currentInstalled ? '' : ' That build is not installed yet, so moving to it builds or installs it first.';
  return `Running ${build.pinned}; new sessions get ${current}. ${move}${install}`;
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

// Chat = the agent conversation (ACP transcript or the agent's resumable CLI,
// toggled by the selected Chat tab's ACP/CLI switch). Shell = the user's escape-hatch shell
// in the agent's worktree (the Terminal tab).
export type PaneId = 'chat' | 'shell' | 'diff' | 'browser';
export const PANES: PaneId[] = ['chat', 'shell', 'diff', 'browser'];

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

export interface SessionView {
  id: string;
  name: string;
  // How the name was chosen: "" generated, "fixed", "model" (auto title), "user".
  nameSource?: string;
  // A fresh auto title offered in place of a drifted model-chosen name.
  nameSuggestion?: string;
  agent?: string;
  hostId?: string;
  hostName?: string;
  profile?: {
    id?: string;
    model?: string;
    effort?: string;
    permission?: string;
    snapshot?: string;
  };
  workspace: {
    kind: 'worktree' | 'existing' | 'sandbox';
    repo: string;
    repoPath: string;
    branch: string;
    cwd: string;
    gitState?: 'dirty' | 'ahead' | 'behind' | 'diverged' | 'merged' | 'synced' | 'target_missing' | 'unknown';
    ahead?: number;
    behind?: number;
    targetRef?: string;
    targetKind?: 'local-branch' | 'remote-branch' | 'detached';
    startCommit?: string;
  };
  status: SessionStatus;
  events: { seq: number; ts?: number; event: WireEvent }[]; // transcript/terminals channel, seq-ordered
  lastSeq: number;
  pendingApprovals: Approval[];
  turnNotifications: TurnNotification[];
  // Daemon-owned acknowledgement marker (see markSessionRead): completed-turn
  // notifications at or below it were already seen in some Tandem UI.
  readSeq: number;
  manuallyUnread?: boolean;
  hasPty: boolean; // any raw_pty seen → the agent CLI view has live content
  // User escape-hatch shell (Terminal tab). shellExited flips true when the
  // shell process ends (shell_exit) so the pane can offer a restart.
  shellExited: boolean;
  shellExitMessage: string | null;
  // False until the first transcript snapshot for this session arrives, so the
  // transcript can show a loading state instead of claiming it is empty.
  historyLoaded: boolean;
  // The last snapshot was light (request and state events only, sent for
  // sessions not being viewed); opening the session loads the full one.
  historyPartial: boolean;
  // Browser subsystem (Phase 5): whether a browser exists for this agent and who
  // holds the wheel, plus any pending session-initiated takeover requests.
  // browserActive/browserOwner/browserTakeoverHeld describe the browser
  // instance this client is viewing (browserViewId); browserAnyActive enables
  // the Browser tab when any of the session's browsers is running.
  browserActive: boolean;
  browserOwner: 'agent' | 'user';
  // True while the user is satisfying an session-requested takeover. This keeps
  // the hand-back action visually distinct from an unsolicited manual grab.
  browserTakeoverHeld: boolean;
  browserAnyActive: boolean;
  browserInstances: BrowserInstance[];
  browserStates: Record<string, BrowserInstanceState>;
  // Browser-local choice of which instance to watch; never redirects the agent.
  browserViewId: string;
  // Browser-local choice to watch the viewed instance's whole display
  // (native dialogs, file pickers) instead of its page.
  browserSurface?: BrowserSurface;
  browserInstanceRequests: BrowserInstanceRequest[];
  // Standing approvals: matching browser requests open without asking.
  browserGrants: BrowserInstanceGrant[];
  takeovers: Takeover[];
  secretRequests: SecretRequest[];
  // Permission-mode + config-option (incl. model selector) state, from the last
  // session_config event. Null until the ACP agent reports it (or for pty sessions,
  // which never do) — the picker bar hides itself in that case.
  sessionConfig: { modes: SessionModeState | null; configOptions: SessionConfigOption[] } | null;
  // subscription: the cost is notional (the model bills a subscription), not spend.
  // markers: agent-reported context gauge points (compaction thresholds,
  // self-compact breakpoints), each 0 < tokens <= size.
  usage: { used: number; size: number; cost?: { amount: number; currency: string } | null; subscription: boolean; markers: ContextMarker[]; updatedAt: number } | null;
  // Agent messaging: open outbound asks this agent is waiting on, and inbound
  // asks it has not answered yet (both daemon-owned, from the agent summary).
  waitingOn: AgentWaitingOn[];
  openAsks: number;
  unlisted?: boolean;
  linkedFrom?: AgentLinkPeer[];
  // Subagent child sessions: the immediate parent's session ID and the
  // child's ACP state. Children render nested under the parent in the rail.
  parentId?: string;
  subagent?: SubagentInfo;
  // Managed ACP build pinned vs current (daemon summary); absent when unmanaged.
  build?: SessionBuild;
  // The agent's slash-command menu (ACP available_commands_update), for the
  // fuzzy-find popup in PromptBar. Empty for pty sessions / until first reported.
  commands: SlashCommand[];
  // null until the adapter reports ACP prompt capabilities.
  imagePromptSupport: boolean | null;
  asideSupport: boolean | null;
  steeringSupport: boolean | null;
  // Daemon-owned FIFO entries waiting behind the active turn.
  queuedPrompts: QueuedPrompt[];
  controlMode: 'transcript' | 'switching' | 'terminal';
  // Stable adapter kind + whether the Chat tab offers the ACP/CLI switch.
  adapter: 'acp' | 'pty';
  canHandoff: boolean;
  // Daemon-owned preference and render state, replayed to every client.
  audioOnTurnEnd: boolean;
  audioState: ThreadAudioState;
  audioError: string | null;
  audioSeq: number | null;
  // Every persisted clip, supplied by daemon snapshots so a second device can
  // reconstruct each message player without re-rendering speech.
  audioReadySeqs: number[];
  // Known clip durations (ms) by seq, for spacing timeline tick marks
  // without downloading audio. A seq absent here (or a live ready event
  // without durationMs) means unknown duration.
  audioDurations: Record<number, number>;
  // Advances only for a live ready event. It lets the focused chat autoplay
  // newly completed clips without replaying historical audio on reconnect.
  audioReadyRevision: number;
  // Daemon-persisted "where was this chat's playback last" — the durable half
  // of position restore (ui/src/audio/engine.ts owns the browser-side
  // localStorage half), so the player resumes across a session switch or a
  // closed tab. null means nothing is stored: never played, or cleared by a
  // `seq: 0` write. See docs/ws-protocol.md for the wire contract.
  audioPosition: AudioPosition | null;
}

// One agent's inbound messaging links as last reported by its host.
export interface AgentLinksState {
  links: AgentLink[];
  listed: boolean;
  card: string;
}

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

// A little over the daemon's own limit for reaching the other host.
const INVITE_TIMEOUT_MS = 110_000;

export type ModalKind = 'none' | 'spawn' | 'command' | 'resume' | 'fleet' | 'host-metrics' | 'inference' | 'lineage' | 'adapters' | 'mcp' | 'invites' | 'appearance' | 'artifacts' | 'cleanup'
  | 'paddler-new' | 'paddler-details' | 'paddler-rename' | 'paddler-files' | 'paddler-history' | 'paddler-collections' | 'paddler-proposal' | 'orchestration' | 'trigger-proposal' | 'quick-send';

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

// A session search's results so far, across hosts.
export interface SessionSearchProgress {
  results: SessionSearchResult[];
  // Names of hosts yet to answer in full.
  pendingHosts: string[];
  failures: { host: string; error: string }[];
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

export interface PromptProgress { corrId: string; phase: string; startedAt: number }

export interface StoreState {
  promptTimeouts: Record<string, boolean>;
  // Per session, the prompt awaiting its ack while the daemon spawns the
  // agents its `@new-repo-session:` and `@new-paddler-session:` references
  // name, with the latest phase.
  promptProgress: Record<string, PromptProgress>;
  conn: ConnState;
  // Round-trip health of the daemon socket, from periodic pings.
  linkHealth: LinkHealth;
  theme: 'dark' | 'light';
  appearance: Appearance;
  sessions: Record<string, SessionView>;
  order: string[];
  // The daemon has sent its session list since this page loaded.
  agentsListed: boolean;
  focusedId: string | null;
  // Spawns the daemon is still working on, shown as rail entries. Each clears
  // on success or holds its error until dismissed. When one is focused
  // (focusedSpawnId, with focusedId null) the focus area shows its progress.
  pendingSpawns: PendingSpawn[];
  focusedSpawnId: string | null;
  focusSpawn: (corrId: string) => void;
  dismissPendingSpawn: (corrId: string) => void;
  // The selected pane belongs to an agent/session, rather than to the focus
  // area. `pane` remains the currently focused agent's pane for consumers that
  // need a simple current-view value.
  panesBySession: Record<string, PaneId>;
  pane: PaneId;
  modal: ModalKind;
  // Agent the spawn palette should offer to hand off from ('' / null = none).
  // Set by the rail's "Hand off" action; cleared whenever the modal changes.
  spawnHandoffFrom: string | null;
  // Optional host scopes supplied by host-level dock actions. They are kept in
  // the store so the modal can receive the selection on its first render.
  spawnHostId: string | null;
  fleetFocusHostId: string | null;
  hostMetricsHostId: string | null;
  adaptersHostId: string | null;
  inspectorOpen: boolean;
  dirs: RepoInfo[];
  agentCatalog: AgentCatalog | null;
  // Federation data is keyed by host ID. `dirs` and `agentCatalog` remain the
  // local aliases so existing consumers and older daemons need no migration.
  hosts: FederationHost[];
  dirsByHost: Record<string, RepoInfo[]>;
  // Whether each host's repo list is known, being scanned, or failed, so the
  // spawn palette never presents "not scanned yet" as "no repos".
  dirsStatusByHost: Record<string, DirsStatus>;
  dirsErrorByHost: Record<string, string>;
  // Every profile plus each project's recency, per host, kept current by
  // daemon broadcasts so the palette renders recent profiles immediately.
  profilesByHost: Record<string, HostProfiles>;
  agentCatalogByHost: Record<string, AgentCatalog | null>;
  // Captured browser snapshots (seed states), refreshed on demand.
  snapshots: BrowserSnapshot[];
  // Scheduled scripts per host (LOCAL_HOST_ID for this daemon).
  automationByHost: Record<string, HostAutomation>;
  // Resume palette: the resumable-session catalog (null until first fetched) and
  // a loading flag while the daemon probes sessions for external sessions.
  resumeCatalog: ResumeCatalog | null;
  resumeCatalogByHost: Record<string, ResumeCatalog>;
  resumePendingHostIds: Record<string, boolean>;
  resumeLoading: boolean;
  // What the Resume palette searches for when it opens.
  resumeQuery: string;
  // Bumped by each history_updated broadcast so an open Resume palette can
  // re-list the host whose history index changed.
  historyUpdate: { revision: number; hostId: string };
  // Unsent prompt drafts, keyed by sessionId. Lives here (not in the pane's local
  // state) so a draft survives tab switches and agent switches, which remount the
  // TranscriptPane.
  drafts: Record<string, string>;
  draftAttachments: Record<string, DraftAttachment[]>;
  // Pending transcript annotations (review tray), keyed by sessionId. Daemon-owned:
  // hydrated from `snapshot` and replaced wholesale by `annotations` broadcasts —
  // actions never mutate this locally, they only send the WS message and wait
  // for the echo (cross-device correctness).
  annotations: Record<string, Annotation[]>;
  // Which agent (if any) currently has its browser channel subscribed (i.e. the
  // focused agent with the Browser pane open) — drives the screencast focus rule.
  browserSubAgent: string | null;
  // Left/right rail collapse (mobile-friendly docking). Defaults from a
  // matchMedia breakpoint at boot, then user-toggleable regardless of width.
	sessionsRailCollapsed: boolean;
  // User overrides of each parent's subagent-children fold (true = folded),
  // keyed by parent session ID. Absent parents use subagentChildrenFolded's
  // default (expanded only while the parent or one of its subagents is
  // focused). Persisted in localStorage like the rail's collapsed hosts.
  subagentFolds: Record<string, boolean>;
  // A request for the sessions rail to bring a session's row into view and
  // pulse it; `nonce` changes per request so repeating one re-runs it.
  railReveal: { id: string; nonce: number } | null;
  // Recently delivered agent messages between rail sessions, newest last, so
  // the rail can pulse the link they travelled. Browser-local and live-only:
  // replayed history never pulses.
  linkPulses: LinkPulse[];
  approvalsRailCollapsed: boolean;
  // Complete open-items snapshot from the daemon, including federated items.
  attentionItems: AttentionItem[];
  // HTTP MCP servers' sign-in states; null until first listed.
  mcpServers: McpServerStatus[] | null;
  // Agent messaging, both daemon-owned: inbound links per agent (keyed by rail
  // session ID, hydrated by list_agent_links and agent_links broadcasts) and
  // each host's kill-switch flag (keyed by host ID; absent = not yet known).
  agentLinks: Record<string, AgentLinksState>;
  messagingPausedByHost: Record<string, boolean>;
  // Standing paddlers per host (keyed by host ID): hydrated by
  // list_paddlers and replaced wholesale by each host's broadcasts.
  paddlersByHost: Record<string, HostPaddlers>;
  paddlerTarget: PaddlerTarget | null;
  // Per host (LOCAL_HOST_ID for this one): bumped by its dashboard_changed.
  dashboardVersions: Record<string, number>;
  // Likewise, bumped by its invites_changed.
  inviteVersions: Record<string, number>;
  // Keyed by host (LOCAL_HOST_ID for this one).
  orchestrationByHost: Record<string, HostOrchestration>;
  orchestrationView: OrchestrationView | null;
  // The proposed trigger the review modal shows.
  triggerProposal: { hostId: string; id: string } | null;
  // Quick send (docs/orchestration.md, "Quick send"): this daemon's target
  // preferences (null until listed) and this browser's sends, newest first.
  quickSendPrefs: QuickSendPrefs | null;
  quickSends: QuickSendRecord[];
  // A transient confirmation; id distinguishes repeats of the same text.
  toast: { id: number; text: string } | null;

  // actions
  boot: () => void;
  submitToken: (t: string) => void;
  focus: (id: string, completedTurnSeq?: number) => void;
  // Loads the full transcript of a session that is not focused (focusing loads it already).
  loadHistory: (id: string) => void;
  reorderAgent: (id: string, targetId: string, after: boolean) => void;
  markAgentUnread: (id: string) => void;
  setPane: (p: PaneId) => void;
  toggleTheme: () => void;
  setTheme: (theme: 'dark' | 'light') => void;
  setAppearance: (a: Appearance) => void;
  toggleSessionsRail: () => void;
  toggleSubagentFold: (parentId: string) => void;
  // Scrolls the rail to a session's row and pulses it. openRail also expands a
  // collapsed rail; without it a collapsed rail stays shut.
  revealInRail: (id: string, openRail?: boolean) => void;
  toggleApprovalsRail: () => void;
  setModal: (m: ModalKind) => void;
  openResume: (query: string) => void;
  copySessionLink: (id: string) => Promise<void>;
  openSpawnAtHost: (hostId: string) => void;
  // The spawn modal for a session of a paddler, filled in with its defaults.
  openSpawnForPaddler: (hostId: string, slug: string) => void;
  openFleetAtHost: (hostId: string) => void;
  openHostMetrics: (hostId: string) => void;
  // Opens the ACP adapter manager scoped to a host (omitted/local = this host).
  openAdapters: (hostId?: string) => void;
  fetchHostMetrics: (hostId: string, since?: number, maxPoints?: number) => Promise<HostMetric[]>;
  fetchEmbeddingStatus: (hostId: string) => Promise<EmbeddingStatus>;
  fetchInferenceSettings: (hostId: string) => Promise<InferenceSettings>;
  fetchInferenceUsage: (hostId: string, days: InferenceUsageDays, groupBy: InferenceUsageGrouping, signal: AbortSignal) => Promise<InferenceUsageReport>;
  // One host's published artifacts, newest first (the artifacts gallery).
  listArtifacts: (hostId: string) => Promise<GalleryArtifact[]>;
  // One artifact's revisions, newest first, from the host owning the session.
  listArtifactRevisions: (sessionId: string, artifactId: string) => Promise<ArtifactRevisionInfo[]>;
  clearFleetFocusHost: () => void;
  // Open the spawn palette pre-selected to hand off from this agent.
  handOffAgent: (sessionId: string) => void;
  toggleInspector: () => void;
  toggleThreadAudio: (sessionId: string) => void;
  // The durable half of playback-position restore: ui/src/audio/engine.ts
  // calls this (via a sender it's handed at app root) on its throttled /
  // flush-on-teardown schedule. `seq: 0` means "no active section" and clears
  // the daemon's stored position. Throttling is the caller's responsibility.
  setAudioPosition: (sessionId: string, seq: number, positionMs: number) => void;
  refreshHostDirs: (hostId: string) => void;
  refreshProfiles: (hostId: string) => void;
  refreshHosts: () => void;
  refreshAgentCatalog: (hostId: string) => void;
  refreshAgents: () => void;
  refreshSessions: (hostId?: string) => void;
  // Re-lists one host's catalog in place: rows stay visible while it loads.
  reloadSessions: (hostId: string) => void;
  /** Re-lists one host's scheduled scripts, or every reachable host's without one. */
  refreshAutomation: (hostId?: string) => Promise<void>;
  setAutomationEnabled: (hostId: string, id: string, enabled: boolean) => Promise<void>;
  /** Unregister a scheduled script, or re-register it from its current frontmatter,
   * approving the source change reviewToken names. */
  automationJobCommand: (hostId: string, t: 'delete_automation_job' | 'sync_automation_job' | 'run_automation_job', id: string, reviewToken?: string) => Promise<void>;
  // Searches one host or all connected ones. onUpdate receives the growing
  // results as hosts answer; the promise resolves with the final ones, or
  // never once signal aborts the search.
  searchSessions: (query: string, hostId?: string, options?: { signal?: AbortSignal; onUpdate?: (progress: SessionSearchProgress) => void }) => Promise<SessionSearchProgress>;
  resumeSession: (s: ResumableSession) => Promise<AckResult>;
  enterTerminal: (sessionId: string, interrupt?: boolean) => Promise<AckResult>;
  leaveTerminal: (sessionId: string) => Promise<AckResult>;
  // User escape-hatch shell (Terminal tab).
  openShell: (sessionId: string, cols: number, rows: number) => Promise<AckResult>;
  restartShell: (sessionId: string, cols: number, rows: number) => Promise<AckResult>;
  // Runs the agent's terminal sign-in method in the Terminal tab, then shows it.
  signIn: (sessionId: string, methodId: string) => Promise<AckResult>;
  spawn: (spec: SpawnSpec) => Promise<AckResult>;
  actOnSystemNotification: (notificationId: string, action: string) => Promise<AckResult>;
  // A command from a notification card's menu.
  updateAttention: (notificationId: string, update: AttentionUpdate) => Promise<AckResult>;
  listAgentDistributions: (hostId?: string) => Promise<AgentDistributions>;
  installAgentDistribution: (agent: string, version: string, hostId?: string) => Promise<void>;
  setAcpForkRebaseProfile: (profile: string, hostId?: string) => Promise<void>;
  listMcpServers: () => Promise<McpServerStatus[]>;
  // Must be called from the click handler: it opens the sign-in tab before
  // the daemon round trip so popup blockers allow it.
  authorizeMcpServer: (key: string) => Promise<void>;
  signOutMcpServer: (key: string) => Promise<void>;
  recheckMcpServer: (key: string) => Promise<void>;
  getSpawnOptions: (agent: string, cwd: string, harness?: string, hostId?: string) => Promise<SpawnOptions>;
  listGitRefs: (repo: string, hostId?: string) => Promise<GitRefInfo[]>;
  listWorkspaceEntries: (sessionId: string, path: string) => Promise<WorkspaceEntry[]>;
  listPaddlerEntries: (hostId: string, slug: string, path: string) => Promise<WorkspaceEntry[]>;
  // Browser snapshots + agent profiles.
  captureSnapshot: (sessionId: string, name: string) => Promise<BrowserSnapshot[]>; // captures the viewed browser
  // hostId scopes to a federated host; only this daemon's list feeds `snapshots`.
  listSnapshots: (hostId?: string) => Promise<BrowserSnapshot[]>;
  deleteSnapshot: (id: string) => Promise<BrowserSnapshot[]>;
  listProfiles: (project?: string, hostId?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  // What `@new-repo-session:` references may name on a host (hostId omitted: this daemon).
  listNewRepoSessionTargets: (hostId?: string) => Promise<NewRepoSessionTargets>;
  renameProfile: (id: string, name: string, project?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  renameAgent: (sessionId: string, name: string) => Promise<AckResult>;
  resolveNameSuggestion: (sessionId: string, accept: boolean) => Promise<AckResult>;
  // Renames the session to a title generated from its latest prompt.
  generateAgentName: (sessionId: string) => Promise<AckResult>;
  renameHost: (hostId: string, name: string) => Promise<AckResult>;
  deleteProfile: (id: string, project?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  // Drops a profile from one repo's recency list; the profile itself survives.
  forgetProfile: (id: string, project: string, hostId?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  // keepDraft: the prompt did not come from this session's composer (e.g. a
  // message sent on from another session), so leave its draft alone.
  prompt: (sessionId: string, input: string | PromptBlock[], opts?: { keepDraft?: boolean }) => Promise<AckResult>;
  /** includeQueue appends the session's queued prompts and removes them from the queue. */
  steer: (sessionId: string, input: string | PromptBlock[], opts?: { includeQueue?: boolean }) => Promise<AckResult>;
  aside: (sessionId: string, question: string) => Promise<AckResult>;
  removeQueuedPrompt: (sessionId: string, promptId: string) => Promise<AckResult>;
  clearPromptQueue: (sessionId: string) => Promise<AckResult>;
  setRateLimitAutoContinue: (sessionId: string, enabled: boolean, message?: string) => Promise<AckResult>;
  interruptAndClearQueue: (sessionId: string) => Promise<AckResult>;
  addAnnotation: (sessionId: string, anchor: { seq: number; role: string; quote: string }, comment: string) => Promise<AckResult>;
  updateAnnotation: (sessionId: string, id: string, comment: string) => Promise<AckResult>;
  removeAnnotation: (sessionId: string, id: string) => Promise<AckResult>;
  clearAnnotations: (sessionId: string) => Promise<AckResult>;
  setDraft: (sessionId: string, text: string) => void;
  interrupt: (sessionId: string) => void;
  // From a subagent child: wakes its parent with `text`, or without it the
  // child's latest reply (docs/subagents.md).
  subagentSendToParent: (sessionId: string, text?: string) => Promise<AckResult>;
  // The form stays open until the daemon accepts the answer.
  respondElicitation: (sessionId: string, reqId: string, action: ElicitationAction, content?: ElicitationContent) => Promise<AckResult>;
  respond: (sessionId: string, reqId: string, optionId: string) => Promise<AckResult>;
  setMode: (sessionId: string, modeId: string) => void;
  setConfigOption: (sessionId: string, configId: string, value: string | boolean) => void;
  getClosePreview: (sessionId: string) => Promise<ClosePreview>;
  getDiff: (sessionId: string) => Promise<WorkspaceDiff>;
  closeAgent: (sessionId: string, force?: boolean, deleteWorktree?: boolean, deinitSubmodules?: boolean) => Promise<AckResult>;
  // Stale sessions and worktrees on one host (docs/orchestration.md, cleanup).
  listCleanup: (idleHours: number, hostId?: string) => Promise<CleanupReport>;
  cleanupDiskUsage: (path: string, hostId?: string) => Promise<CleanupDiskUsage>;
  // acceptLoss must be the item's current git.lossDigest when deleting would lose work.
  cleanupAction: (action: 'archive' | 'delete', target: { sessionId?: string; path?: string }, acceptLoss?: string, hostId?: string) => Promise<AckResult>;
  // Sends a latency observation to the daemon log (rate limited).
  reportClientDiag: (diag: ClientDiag) => void;
  send: (m: ClientMsg) => void;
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
  // Standing paddlers (docs/orchestration.md). hostId omitted = this daemon.
  refreshPaddlers: (hostId?: string) => void;
  openPaddlerModal: (modal: 'paddler-new' | 'paddler-details' | 'paddler-rename' | 'paddler-files' | 'paddler-history' | 'paddler-collections' | 'paddler-proposal', target: PaddlerTarget) => void;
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
  // Invites to agents outside the fleet. A ticket or phrase is a credential:
  // callers keep it in component state only.
  listInvites: (hostId?: string, agent?: InviteAgent, signal?: AbortSignal) => Promise<InviteInfo[]>;
  createInvite: (agent: InviteAgent, terms: InviteTerms & { phrase?: boolean }, hostId?: string) => Promise<CreatedInvite>;
  // Keeps a prompt on its host until the invites it mentions are redeemed.
  // Clears the draft it came from, like prompt.
  holdPrompt: (sessionId: string, input: string | PromptBlock[]) => Promise<AckResult>;
  listHeldMessages: (hostId?: string, signal?: AbortSignal) => Promise<HeldMessage[]>;
  removeHeldMessage: (id: string, hostId?: string) => Promise<unknown>;
  // Waits for another invite instead of the one mentioned as token; without
  // one, retries a failed message.
  resumeHeldMessage: (id: string, invite?: { token: string; inviteId: string }, hostId?: string) => Promise<HeldMessage>;
  // Reads what a ticket offers without using it up.
  checkInvite: (ticket: string, hostId?: string, signal?: AbortSignal) => Promise<InvitePreview>;
  redeemInvite: (ticket: string, agent: InviteAgent, terms: InviteTerms & { alias?: string }, hostId?: string) => Promise<InviteInfo>;
  revokeInvite: (inviteId: string, hostId?: string) => Promise<InviteInfo>;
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
  // Asks a parent or child to replace the fleet link with it by a pairing.
  moveHostLink: (peerHost: string, terms: HostLinkAccess) => Promise<HostLinkInfo>;
  removeHost: (peerHost: string) => Promise<string>;
  // Reads the host's Iroh relays, or saves and applies new ones.
  requestRelaySettings: (hostId?: string, relays?: RelaySettings, signal?: AbortSignal) => Promise<RelayStatus>;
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
  openOrchestration: (view?: Partial<OrchestrationView>) => void;
  openTriggerProposal: (id: string, hostId?: string) => void;
  // spec replaces the proposed spec when approving.
  resolveTrigger: (id: string, approve: boolean, spec?: TriggerSpec, hostId?: string) => Promise<AckResult>;
  actOnTrigger: (id: string, action: TriggerActionVerb, hostId?: string) => Promise<AckResult>;
  cancelTimer: (id: string, hostId?: string) => Promise<AckResult>;
  cancelIntent: (id: string, hostId?: string) => Promise<AckResult>;
  // Queues text in a paddler's inbox; resolves with the daemon's ack.
  // settings start a session of its own for the message instead of using the
  // paddler's defaults.
  quickSend: (target: QuickSendTarget, text: string, attachments?: QuickSendAttachment[], settings?: PaddlerSettings) => Promise<AckResult>;
  // The same for a text that waits for an invite.
  holdQuickSend: (target: QuickSendTarget, text: string, attachments?: QuickSendAttachment[], settings?: PaddlerSettings) => Promise<AckResult>;
  // Asks each target host what became of unsettled sends, whose
  // quick_send_status broadcast this browser may have missed.
  reconcileQuickSends: () => void;
  // key "" clears the default.
  setQuickSendDefault: (key: string) => Promise<AckResult>;
  showToast: (text: string) => void;
  dismissToast: (id: number) => void;
  // Runs a notification action the browser handles itself (`ui:` ids); never
  // sent to the daemon. hostId is the host that raised the notification.
  runNotificationUiAction: (action: string, hostId?: string) => AckResult;
  nav: (dir: 1 | -1) => void;
  // Browser pane control (Phase 5).
  setBrowserSub: (sessionId: string | null) => void;
  browserControl: (sessionId: string, action: 'grab' | 'release') => void;
  restartBrowser: (sessionId: string, snapshotId?: string) => Promise<AckResult>;
  restartHarness: (sessionId: string) => Promise<AckResult>;
  forkSession: (sessionId: string, at?: { seq: number; edit?: PromptBlock[] }) => Promise<AckResult>;
  browserInput: (sessionId: string, event: BrowserInputWire) => void;
  /** Lists tabs in the viewed browser, optionally after selecting, opening, or closing one. */
  browserPages: (sessionId: string, action?: string | { newPage: true } | { closePage: string }) => Promise<BrowserPages>;
  browserNavigate: (sessionId: string, event: BrowserInputWire) => Promise<AckResult>;
  toggleWheel: (sessionId: string) => void;
  setBrowserControl: (sessionId: string, browserId: string, action: 'grab' | 'release') => void;
  // Acknowledge an agent's request when the user already owns this browser.
  // The request remains live in the daemon until the user returns control.
  acknowledgeTakeover: (sessionId: string, browserId: string) => void;
  // Hands a browser the user holds back to the agent (any instance, not only
  // the viewed one).
  releaseBrowser: (sessionId: string, browserId: string) => void;
  // Keeps holding a browser an agent is blocked on, silencing its notice
  // until the agent's wait ends.
  keepBrowserControl: (sessionId: string, browserId: string, attentionId?: string) => Promise<AckResult>;
  // Browser instances. Commands above act on the session's viewed instance.
  setBrowserView: (sessionId: string, browserId: string) => void;
  // Switches the viewed instance between its page and its whole display.
  setBrowserSurface: (sessionId: string, surface: BrowserSurface | undefined) => void;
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

// This browser's recent quick sends survive a reload; statuses settled while
// it was closed stay as last seen.
const QUICK_SEND_STORAGE_KEY = 'tandem.quickSends';

function loadQuickSends(): QuickSendRecord[] {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(QUICK_SEND_STORAGE_KEY) ?? '[]');
    if (!Array.isArray(saved)) return [];
    // A send whose ack never arrived before the page closed.
    return (saved as QuickSendRecord[]).slice(0, QUICK_SEND_HISTORY).map((record) => (record.status === 'sending'
      ? { ...record, status: 'failed', error: 'The page closed before the daemon confirmed this message; it may still have been queued.' }
      : record));
  } catch {
    return [];
  }
}

function saveQuickSends(records: QuickSendRecord[]): QuickSendRecord[] {
  const kept = records.slice(0, QUICK_SEND_HISTORY);
  try {
    localStorage.setItem(QUICK_SEND_STORAGE_KEY, JSON.stringify(kept));
  } catch (error) {
    console.warn('Could not save recent quick sends', error);
  }
  return kept;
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
const PROMPT_ACK_TIMEOUT_MS = 15_000;
const RATE_LIMIT_ACK_TIMEOUT_MS = 5_000;

const promptCommands = new Map<string, ClientMsg>();
let retryPromptCommand: (command: ClientMsg) => void;
const promptAttempts = new Map<string, { sessionId: string; baseline: number; blocks: PromptBlock[]; queueIds: Set<string>; accept: () => void; aside: boolean }>();
// Restarts a pending prompt's ack timeout: progress shows the daemon is still
// working on it (spawning agents), so it has not been lost.
const promptAckKeepalives = new Map<string, () => void>();

function clearPromptProgress(sessionId: string, corrId: string): void {
  useStore.setState(st => {
    if (st.promptProgress[sessionId]?.corrId !== corrId) return st;
    const promptProgress = { ...st.promptProgress };
    delete promptProgress[sessionId];
    return { promptProgress };
  });
}

function registerPromptAck(corrId: string, resolve: (result: AckResult) => void, onAccepted: () => void, sessionId: string, input: string | PromptBlock[], aside = false): void {
  const view = useStore.getState().sessions[sessionId];
  const blocks: PromptBlock[] = typeof input === 'string' ? [{ type: 'text', text: input }] : input;
  promptAttempts.set(corrId, { sessionId, baseline: view?.lastSeq ?? 0, blocks, queueIds: new Set(view?.queuedPrompts.map(p => p.id)), accept: onAccepted, aside });
  // Spawning the referenced agents happens before the daemon acks the prompt
  // and can take many seconds; show that it started right away.
  if (!aside && blocks.some((b) => {
    const text = b.type === 'text' ? b.text : b.type === 'quote' ? b.comment : undefined;
    return !!text && (text.includes(NEW_REPO_SESSION_PREFIX) || text.includes(NEW_PADDLER_SESSION_PREFIX));
  })) {
    useStore.setState(st => ({ promptProgress: { ...st.promptProgress, [sessionId]: { corrId, phase: 'Spawning new agent…', startedAt: Date.now() } } }));
  }
  promptAckKeepalives.set(corrId, () => {
    window.clearTimeout(timer);
    timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
  });
  let retries = 0;
  const check = () => {
    if (!pendingAcks.has(corrId)) return;
    const command = promptCommands.get(corrId);
    if (command && useStore.getState().conn === 'connected' && retries < 2) {
      retries++;
      console.info('Retrying unconfirmed prompt', { corrId, sessionId, retries });
      retryPromptCommand(command);
      timer = window.setTimeout(check, PROMPT_ACK_TIMEOUT_MS);
      return;
    }
    useStore.setState(st => ({ promptTimeouts: { ...st.promptTimeouts, [corrId]: true } }));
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
    useStore.setState(st => ({ promptTimeouts: { ...st.promptTimeouts, [corrId]: false } }));
    if (!result.error) onAccepted();
    resolve(result);
  });
}

// Rail moves the daemon has not yet reflected back. An `agents` message built
// before the move landed (a concurrent broadcast, or a federation parent still
// holding the host's previous snapshot) would otherwise snap the card back
// until the fresh order arrives, making it flip back and forth. Each move is
// reapplied over incoming orders until one already satisfies it, or until it
// expires after the daemon has acknowledged it.
type PendingReorder = { id: string; targetId: string; after: boolean; expiresAt: number };
let pendingReorders: PendingReorder[] = [];
const REORDER_SETTLE_MS = 5000;

function moveInOrder(order: string[], id: string, targetId: string, after: boolean): boolean {
  const from = order.indexOf(id);
  if (from < 0 || !order.includes(targetId) || id === targetId) return false;
  order.splice(from, 1);
  order.splice(order.indexOf(targetId) + (after ? 1 : 0), 0, id);
  return true;
}

function reorderSatisfied(order: string[], move: PendingReorder): boolean {
  const at = order.indexOf(move.id);
  const target = order.indexOf(move.targetId);
  return at < 0 || target < 0 || at === target + (move.after ? 1 : -1);
}

function applyPendingReorders(order: string[]): void {
  const now = Date.now();
  pendingReorders = pendingReorders.filter((move) => move.expiresAt > now && !reorderSatisfied(order, move));
  for (const move of pendingReorders) moveInOrder(order, move.id, move.targetId, move.after);
}
export interface LinkPulse { from: string; to: string; at: number }
const MAX_LINK_PULSES = 20;
// An inbound message counts as live only when it was sent moments ago; older
// ones are history replayed on (re)subscribe.
const LINK_PULSE_LIVE_MS = 10_000;
function linkPulse(st: Pick<StoreState, 'sessions' | 'hosts'>, to: string, event: WireEvent): LinkPulse | null {
  if (event.kind !== 'agent_message' || event.direction !== 'in') return null;
  const now = Date.now();
  if (!(now - Date.parse(event.envelope.sentAt) < LINK_PULSE_LIVE_MS)) return null;
  const from = findAgentByAddress(st.sessions, st.hosts, event.envelope.from);
  return from ? { from: from.id, to, at: now } : null;
}

const pendingSpawnOptions = new Map<string, { resolve: (options: SpawnOptions) => void; reject: (error: Error) => void }>();
const pendingGitRefs = new Map<string, { resolve: (refs: GitRefInfo[]) => void; reject: (error: Error) => void }>();
const pendingWorkspaceEntries = new Map<string, { resolve: (entries: WorkspaceEntry[]) => void; reject: (error: Error) => void }>();
const pendingClosePreviews = new Map<string, { resolve: (preview: ClosePreview) => void; reject: (error: Error) => void }>();
const pendingDiffs = new Map<string, { resolve: (diff: WorkspaceDiff) => void; reject: (error: Error) => void }>();
const pendingCleanupLists = new Map<string, { resolve: (report: CleanupReport) => void; reject: (error: Error) => void }>();
const pendingCleanupDiskUsage = new Map<string, { resolve: (usage: CleanupDiskUsage) => void; reject: (error: Error) => void }>();
// list_paddlers requests in flight, by corrId → host.
const pendingPaddlerLists = new Map<string, string>();
const pendingPaddlerFiles = new Map<string, { resolve: (files: { paddlerMd: string; memoryMd: string }) => void; reject: (error: Error) => void }>();
const pendingPaddlerHistory = new Map<string, { resolve: (commits: PaddlerCommit[]) => void; reject: (error: Error) => void }>();
const pendingPaddlerDetails = new Map<string, { resolve: (details: PaddlerDetails) => void; reject: (error: Error) => void }>();
// telegram_admin, people_admin, dashboard_access and lineage requests in flight.
const pendingAdmin = new Map<string, (result?: unknown, error?: string) => void>();
const pendingCollections = new Map<string, { resolve: (page: CollectionsPage) => void; reject: (error: Error) => void }>();
const pendingDashboardReads = new Map<string, (result?: unknown, error?: string) => void>();
const dashboardSpawnProgress = new Map<string, (phase: DashboardSpawnPhase) => void>();
// list_orchestration requests in flight, by the host they list.
const pendingOrchestrationLists = new Map<string, string>();
const pendingSnapshots = new Map<string, { resolve: (snaps: BrowserSnapshot[]) => void; reject: (error: Error) => void }>();
const pendingBrowserPages = new Map<string, { resolve: (pages: BrowserPages) => void; reject: (error: Error) => void }>();
// list_dirs / batch list_profiles requests in flight, by corrId → host.
const pendingDirs = new Map<string, string>();
const pendingAllProfiles = new Map<string, string>();
// A 'refreshing' list whose confirming broadcast never arrives (dropped relay
// event, failed rescan) stops claiming to refresh after this long.
const DIRS_REFRESH_GIVE_UP_MS = 60_000;
const dirsRefreshTimers = new Map<string, ReturnType<typeof setTimeout>>();
const pendingProfiles = new Map<string, { resolve: (r: { profiles: Profile[]; recent: string[] }) => void; reject: (error: Error) => void }>();
const pendingNewRepoSessionTargets = new Map<string, { resolve: (targets: NewRepoSessionTargets) => void; reject: (error: Error) => void }>();
const pendingSessionSearches = new Map<string, { resolve: (reply: { results: SessionSearchResult[]; semanticPending: boolean }) => void; reject: (error: Error) => void }>();
const pendingAutomation = new Map<string, { hostId: string; listing: boolean; resolve: () => void; reject: (error: Error) => void }>();
const pendingAgentDistributions = new Map<string, { resolve: (result: AgentDistributions) => void; reject: (error: Error) => void }>();
const pendingMcpServers = new Map<string, { resolve: (servers: McpServerStatus[]) => void; reject: (error: Error) => void }>();
const pendingMcpAuth = new Map<string, { resolve: (url: string) => void; reject: (error: Error) => void }>();
const pendingHostMetrics = new Map<string, { resolve: (metrics: HostMetric[]) => void; reject: (error: Error) => void }>();
const pendingEmbeddingStatus = new Map<string, { resolve: (status: EmbeddingStatus) => void; reject: (error: Error) => void }>();
const pendingInferenceSettings = new Map<string, { resolve: (settings: InferenceSettings) => void; reject: (error: Error) => void }>();
const pendingInferenceUsage = new Map<string, { resolve: (usage: InferenceUsageReport) => void; reject: (error: Error) => void }>();
const pendingArtifactRevisions = new Map<string, { resolve: (revisions: ArtifactRevisionInfo[]) => void; reject: (error: Error) => void }>();
const pendingArtifacts = new Map<string, { resolve: (artifacts: GalleryArtifact[]) => void; reject: (error: Error) => void }>();
// Requests answered by a typed reply and needing no ack handling of their own.
// A command that fails before reaching its handler (a federation relay
// timeout, an unreachable host) is answered with a plain error `ack` instead,
// which must still settle the caller's promise.
const pendingRequests: Map<string, { reject: (error: Error) => void }>[] = [
  pendingSpawnOptions, pendingGitRefs, pendingWorkspaceEntries, pendingClosePreviews, pendingDiffs,
  pendingSnapshots, pendingProfiles, pendingSessionSearches, pendingAgentDistributions, pendingMcpServers,
  pendingMcpAuth, pendingInferenceUsage,
];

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
// The store's ServerMsg reducer (`apply`, defined inside the `create` factory
// below) captured here so tests can drive it directly without a real
// WebSocket — this is the ONLY place the daemon mutates agent/annotation
// state, so exercising it is how a "store reducer test" is possible at all.
// Not used by runtime code outside this module.
let applyServerMsg: (msg: ServerMsg) => void;
export function __testApplyServerMsg(msg: ServerMsg): void {
  applyServerMsg(msg);
}

const GIT_REFRESH_INTERVAL_MS = 15_000;
export const LOCAL_HOST_ID = 'local';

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

// Never put the synthesized local ID on the wire: an older daemon sees the
// exact commands it has always seen. Federation-aware parents may explicitly
// include their local host in the hosts list, so normalize that shape too.
export function isLocalHost(hostId: string | undefined): boolean {
  return !hostId || hostId === LOCAL_HOST_ID;
}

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

function normalizedHosts(hosts: FederationHost[]): FederationHost[] {
  const local: FederationHost = { id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true, buildVersion: frontendVersion };
  const explicitLocal = hosts.find((host) => host.local || host.id === LOCAL_HOST_ID);
  const remotes = hosts.filter((host) => host !== explicitLocal && host.id !== LOCAL_HOST_ID);
  return [explicitLocal ? { ...local, ...explicitLocal, id: LOCAL_HOST_ID, local: true } : local, ...remotes];
}

function catalogForHost(catalog: ResumeCatalog, hostId: string, hosts: FederationHost[]): ResumeCatalog {
  const host = hosts.find((entry) => entry.id === hostId);
  return {
    ...catalog,
    sessions: catalog.sessions.map((session) => isLocalHost(hostId)
      ? session
      : { ...session, hostId, hostName: host?.name ?? hostId }),
  };
}

function combinedCatalog(catalogs: Record<string, ResumeCatalog>): ResumeCatalog | null {
  const values = Object.values(catalogs);
  if (!values.length) return null;
  return {
    sessions: values.flatMap((catalog) => catalog.sessions),
    adapters: values.flatMap((catalog) => catalog.adapters),
  };
}

function rankSessions(sessions: Record<string, SessionView>, order: string[]): string[] {
  // `order` is the daemon-owned rail order (shared by every browser and
  // federation parent). Filter stale entries rather than re-sorting it.
  return [...new Set(order)].filter((id) => !!sessions[id]);
}

// One rail entry: a session and its subagent children, in rail order.
export interface RailNode { id: string; depth: number; children: RailNode[] }

// The rail's nesting: each subagent child sits under its immediate parent
// (recursively). A child whose parent is not listed (or whose parent chain
// loops) is a root, so no session ever disappears from the rail.
export function sessionForest(sessions: Record<string, SessionView>, ids: string[]): RailNode[] {
  const listed = new Set(ids);
  const nestsUnder = (id: string): string | null => {
    const parentId = sessions[id]?.parentId;
    if (!parentId || !listed.has(parentId)) return null;
    const seen = new Set([id]);
    for (let at: string | undefined = parentId; at && listed.has(at); at = sessions[at]?.parentId) {
      if (seen.has(at)) return null;
      seen.add(at);
    }
    return parentId;
  };
  const childIds = new Map<string, string[]>();
  const rootIds: string[] = [];
  for (const id of ids) {
    const parentId = nestsUnder(id);
    if (!parentId) rootIds.push(id);
    else childIds.set(parentId, [...(childIds.get(parentId) ?? []), id]);
  }
  const build = (id: string, depth: number): RailNode => ({ id, depth, children: (childIds.get(id) ?? []).map((child) => build(child, depth + 1)) });
  return rootIds.map((id) => build(id, 0));
}

export function railDescendants(node: RailNode): string[] {
  return node.children.flatMap((child) => [child.id, ...railDescendants(child)]);
}

// Whether a subagent's foreground work is in progress (running, or waiting on
// a permission or question).
export function subagentActive(info: SubagentInfo | undefined): boolean {
  return info?.state === 'running' || info?.state === 'requires_action';
}

// Whether a parent's children are folded away: the user's choice when they
// made one, otherwise folded unless the focused session is the parent or one
// of its subagents, so only the tree being worked in spreads out in the rail.
export function subagentChildrenFolded(node: RailNode, focusedId: string | null, folds: Record<string, boolean>): boolean {
  const chosen = folds[node.id];
  if (chosen !== undefined) return chosen;
  return !focusedId || (focusedId !== node.id && !railDescendants(node).includes(focusedId));
}

// The session an ACP session id names, seen from `from`'s subagent tree: the
// child whose Summary.subagent.externalId it is, else (from inside a tree) the
// tree's root, whose own ACP id summaries do not carry. Children are matched
// on `from`'s host so federated trees cannot collide.
export function subagentPeer(sessions: Record<string, SessionView>, from: SessionView, externalId: string): SessionView | undefined {
  const child = Object.values(sessions).find((s) => s.subagent?.externalId === externalId && s.hostId === from.hostId);
  if (child) return child;
  let root: SessionView = from;
  const seen = new Set([from.id]);
  while (root.parentId && sessions[root.parentId] && !seen.has(root.parentId)) {
    root = sessions[root.parentId];
    seen.add(root.id);
  }
  return root === from ? undefined : root;
}

// Sessions in the rail's visual order: parents before their children, with
// folded children skipped (keyboard navigation walks this).
export function railVisibleOrder(st: Pick<StoreState, 'sessions' | 'order' | 'subagentFolds' | 'focusedId'>): string[] {
  const out: string[] = [];
  const walk = (node: RailNode) => {
    out.push(node.id);
    if (node.children.length && !subagentChildrenFolded(node, st.focusedId, st.subagentFolds)) node.children.forEach(walk);
  };
  sessionForest(st.sessions, rankSessions(st.sessions, st.order)).forEach(walk);
  return out;
}

const SUBAGENT_FOLDS_KEY = 'tandem.sessionsRail.subagentFolds';

function loadSubagentFolds(): Record<string, boolean> {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(SUBAGENT_FOLDS_KEY) ?? '{}');
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    return Object.fromEntries(Object.entries(parsed).filter((entry): entry is [string, boolean] => typeof entry[1] === 'boolean'));
  } catch {
    return {};
  }
}

const initialTheme = (): 'dark' | 'light' => {
  const saved = localStorage.getItem('tandem.theme');
  return saved === 'light' ? 'light' : 'dark';
};

const FOCUSED_SESSION_STORAGE_KEY = 'tandem.focusedSession';
const LEGACY_FOCUSED_AGENT_STORAGE_KEY = 'tandem.focusedAgent';
const initialFocusedSession = (): string | null => {
	// A page opened from a session link must not first show, and mark read, the
	// session focused last time.
	const linked = parseSessionRoute(window.location.hash);
	if (linked) return linked;
	try {
		const saved = localStorage.getItem(FOCUSED_SESSION_STORAGE_KEY) ?? localStorage.getItem(LEGACY_FOCUSED_AGENT_STORAGE_KEY);
    return saved && saved.trim() ? saved : null;
  } catch {
    return null;
  }
};
const saveFocusedSession = (sessionId: string | null): void => {
	try {
		if (sessionId) localStorage.setItem(FOCUSED_SESSION_STORAGE_KEY, sessionId);
		else localStorage.removeItem(FOCUSED_SESSION_STORAGE_KEY);
  } catch {
    // Focusing still works when browser storage is unavailable.
  }
};

// Prompt drafts are deliberately browser-owned. Unlike queued or submitted
// prompts, they have not reached the daemon yet, so keeping them here also
// makes a daemon restart harmless to an in-progress composition.
const DRAFTS_STORAGE_KEY = 'tandem.promptDrafts';
const initialDrafts = (): Record<string, string> => {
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
const saveDrafts = (drafts: Record<string, string>): void => {
  try {
    localStorage.setItem(DRAFTS_STORAGE_KEY, JSON.stringify(drafts));
  } catch {
    // Drafting still works when browser storage is unavailable.
  }
};

const SESSION_PANES_STORAGE_KEY = 'tandem.sessionPanes';
const LEGACY_AGENT_PANES_STORAGE_KEY = 'tandem.agentPanes';
const initialSessionPanes = (): Record<string, PaneId> => {
  try {
		const saved: unknown = JSON.parse(localStorage.getItem(SESSION_PANES_STORAGE_KEY) ?? localStorage.getItem(LEGACY_AGENT_PANES_STORAGE_KEY) ?? '{}');
    if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return {};
    return Object.fromEntries(
      Object.entries(saved).filter((entry): entry is [string, PaneId] =>
        typeof entry[0] === 'string' && PANES.includes(entry[1] as PaneId)),
    );
  } catch {
    return {};
  }
};
const saveSessionPanes = (panes: Record<string, PaneId>) => {
  try {
		localStorage.setItem(SESSION_PANES_STORAGE_KEY, JSON.stringify(panes));
  } catch {
    // Switching panes still works when browser storage is unavailable.
  }
};

// Rails collapse by default on narrow viewports (phones/small tablets), but the
// user can still toggle them open regardless of width.
const MOBILE_BREAKPOINT = '(max-width: 860px)';
// Below this width two open rails leave no room for the focus pane.
const ONE_RAIL_BREAKPOINT = '(max-width: 640px)';
const viewportMatches = (query: string): boolean =>
  typeof window !== 'undefined' && !!window.matchMedia && window.matchMedia(query).matches;
const isNarrowViewport = (): boolean => viewportMatches(MOBILE_BREAKPOINT);

// Background sessions subscribe with a state-only snapshot (stateSnapshot), so
// a page load on a slow link (e.g. a phone on a tailnet) downloads only the
// viewed session's transcript. Hosts predating stateSnapshot fall back to a
// light snapshot of this many recent transcript events.
const LIGHT_TRANSCRIPT_TAIL = 30;

export const useStore = create<StoreState>((set, get, api) => {
  let audioFocusAgent: string | null = null;
  function syncAudioFocus(): void {
    const state = get();
    // Normally focus tracks "chat pane, document visible" — but a hidden
    // document is exactly the phone-screen-off listening case this exists
    // for, so don't drop focus (and thus tell the daemon to stop
    // pre-rendering speech) while the audio engine is actually playing or
    // armed mid-section for some chat. Only fall back to "no focus" when the
    // engine is genuinely not listening (no playlist, idle) — see
    // getListeningAgentId's doc in engine.ts.
    const visible = document.visibilityState === 'visible' && state.pane === 'chat';
    const next = visible ? state.focusedId : getListeningAgentId();
    if (next === audioFocusAgent) return;
    if (audioFocusAgent) client.send({ t: 'set_audio_focus', sessionId: audioFocusAgent, focused: false });
    audioFocusAgent = next;
    if (next) client.send({ t: 'set_audio_focus', sessionId: next, focused: true });
  }
  // Channels to subscribe for an agent: base always; browser only for the
  // focused Browser pane; and terminal bytes only when the user is looking at
  // the agent CLI or worktree Terminal. raw_pty and shell_pty share the daemon
  // `pty` channel, so visiting either terminal surface enables it.
  const wantsPty = (id: string): boolean => {
    const state = get();
    if (state.focusedId !== id) return false;
    if (state.pane === 'shell') return true;
    const agent = state.sessions[id];
    return state.pane === 'chat' && !!agent && (agent.adapter === 'pty' || agent.controlMode === 'terminal');
  };
  const viewedBrowser = (id: string): string => get().sessions[id]?.browserViewId ?? DEFAULT_BROWSER_ID;
  const channelsFor = (id: string): Channel[] => {
    const channels = [...BASE_CHANNELS];
    if (wantsPty(id)) channels.push('pty');
    if (get().browserSubAgent === id) channels.push('browser');
    return channels;
  };
  // Sessions whose full transcript was requested to replace a light snapshot.
  const fullHistoryRequested = new Set<string>();
  function subscribeAgent(id: string, replayPty = false): void {
    const view = get().sessions[id];
    const full = id === get().focusedId || fullHistoryRequested.has(id);
    // Terminal output was deliberately skipped while this agent was in the
    // background. Request its full channel history only on the first visit to
    // a terminal surface; normal re-subscriptions continue incrementally. A
    // light transcript cannot be extended into a full one, so replace it.
    const sinceSeq = replayPty || (full && view?.historyPartial) ? 0 : view?.lastSeq ?? 0;
    const browserId = view?.browserViewId;
    client.send({
      t: 'subscribe', sessionId: id, channels: channelsFor(id), sinceSeq, pagedReplay: true,
      ...(browserId && browserId !== DEFAULT_BROWSER_ID ? { browserId } : {}),
      ...(view?.browserSurface ? { surface: view.browserSurface } : {}),
      ...(full ? {} : { transcriptTail: LIGHT_TRANSCRIPT_TAIL, stateSnapshot: true }),
    });
  }
  function ensureFullHistory(id: string): void {
    if (!get().sessions[id]?.historyPartial || fullHistoryRequested.has(id)) return;
    fullHistoryRequested.add(id);
    subscribeAgent(id);
  }
  // Every focus path (rail click, spawn, close, restore) funnels through
  // focusedId, so load the full transcript here rather than at each caller.
  api.subscribe((state, prev) => {
    if (state.focusedId && state.focusedId !== prev.focusedId) ensureFullHistory(state.focusedId);
  });
  function replayPtyFor(id: string): void {
    if (!get().sessions[id]) return;
    // A full terminal replay replaces prior terminal state. Clear the client
    // buffers first so re-visiting a pane never appends duplicate scrollback.
    ptyHub.clear(id);
    shellHub.clear(id);
    subscribeAgent(id, true);
  }

  // Apply one server message. This is the ONLY place agent state is mutated by
  // the daemon (actions mutate only local UI concerns like focus/pane/theme).
  const apply = (msg: ServerMsg): void => {
    switch (msg.t) {
		case 'agents': {
        const newlyDiscovered = msg.agents.filter((s) => !get().sessions[s.id]).map((s) => s.id);
        set((st) => {
          const sessions = { ...st.sessions };
          // The daemon owns rail order: adopt the reported order, then append
          // any retained local session it did not report (the cleanup below
          // drops the ones with no history).
          const live = new Set(msg.agents.map((a) => a.id));
          const order = [...new Set(msg.agents.map((a) => a.id))];
          for (const id of st.order) if (!live.has(id) && sessions[id]) order.push(id);
          applyPendingReorders(order);
          for (const s of msg.agents) {
            const prev = sessions[s.id];
            sessions[s.id] = mergeSummary(prev, s);
          }
          // Drop any local agent the daemon no longer reports (e.g. closed elsewhere).
          for (const id of order.slice()) {
            if (!live.has(id) && sessions[id] && sessions[id].events.length === 0) {
              delete sessions[id];
              order.splice(order.indexOf(id), 1);
            }
          }
          // Viewing an in-progress spawn deliberately has no focused session.
          const focusedId = st.focusedId && sessions[st.focusedId] ? st.focusedId : st.focusedSpawnId ? null : order[0] ?? null;
          const pane = focusedId ? st.panesBySession[focusedId] ?? 'chat' : 'chat';
          if (focusedId !== st.focusedId) saveFocusedSession(focusedId);
          return { sessions, order, focusedId, pane, agentsListed: true };
        });
        // The reconnect path already re-subscribes tracked sessions. Summary
        // refreshes only need to subscribe sessions discovered for the first time.
        for (const id of newlyDiscovered) subscribeAgent(id);
        return;
      }
      case 'dirs': {
        const requested = msg.corrId ? pendingDirs.get(msg.corrId) : undefined;
        if (msg.corrId) pendingDirs.delete(msg.corrId);
        // A forwarded reply carries the remote hostId; a local one carries
        // none, so fall back to the host this corrId was sent for.
        const hostId = msg.hostId ?? requested ?? LOCAL_HOST_ID;
        clearTimeout(dirsRefreshTimers.get(hostId));
        dirsRefreshTimers.delete(hostId);
        if (msg.refreshing) {
          dirsRefreshTimers.set(hostId, setTimeout(() => {
            dirsRefreshTimers.delete(hostId);
            set((st) => (st.dirsStatusByHost[hostId] === 'refreshing'
              ? { dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: 'ready' } }
              : st));
          }, DIRS_REFRESH_GIVE_UP_MS));
        }
        set((st) => {
          const dirsByHost = { ...st.dirsByHost, [hostId]: msg.dirs };
          saveSpawnCache(dirsByHost, st.profilesByHost);
          const dirsErrorByHost = { ...st.dirsErrorByHost };
          delete dirsErrorByHost[hostId];
          return {
            dirs: isLocalHost(hostId) ? msg.dirs : st.dirs,
            dirsByHost,
            dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: msg.refreshing ? 'refreshing' : 'ready' },
            dirsErrorByHost,
          };
        });
        return;
      }
      case 'git_refs': {
        const pending = msg.corrId ? pendingGitRefs.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingGitRefs.delete(msg.corrId);
          if (msg.error || !msg.refs) pending.reject(new Error(msg.error ?? 'Git refs unavailable'));
          else pending.resolve(msg.refs);
        }
        return;
      }
      case 'workspace_entries': {
        const pending = msg.corrId ? pendingWorkspaceEntries.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingWorkspaceEntries.delete(msg.corrId);
          if (msg.error || !msg.entries) pending.reject(new Error(msg.error ?? 'Workspace entries unavailable'));
          else pending.resolve(msg.entries);
        }
        return;
      }
      case 'agent_catalog':
        set((st) => {
          const hostId = msg.hostId ?? LOCAL_HOST_ID;
          return {
            agentCatalog: isLocalHost(hostId) ? msg.catalog : st.agentCatalog,
            agentCatalogByHost: { ...st.agentCatalogByHost, [hostId]: msg.catalog },
          };
        });
        return;
      case 'hosts': {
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
            if (session.hostId && gone.has(session.hostId)) apply({ t: 'agent_closed', sessionId: session.id });
          }
        }
        // Learn the kill-switch state of every host that has just become
        // readable (first list, a reconnect, or an access change).
        const wasReadable = new Set(readableHosts(previous).map((host) => host.id));
        for (const host of readableHosts(hosts)) {
          if (!wasReadable.has(host.id)) get().refreshMessagingState(host.id);
        }
        return;
      }
      case 'host_metrics': {
		const pending = msg.corrId ? pendingHostMetrics.get(msg.corrId) : undefined;
		if (pending && msg.corrId) {
			pendingHostMetrics.delete(msg.corrId);
			if (msg.error) pending.reject(new Error(msg.error)); else pending.resolve(msg.metrics ?? []);
		}
		return;
      }
      case 'embedding_status': {
        const pending = msg.corrId ? pendingEmbeddingStatus.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingEmbeddingStatus.delete(msg.corrId);
          pending.resolve(msg.status);
        }
        return;
      }
      case 'inference_settings': {
        const pending = msg.corrId ? pendingInferenceSettings.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingInferenceSettings.delete(msg.corrId);
          pending.resolve(msg.settings);
        }
        return;
      }
      case 'inference_usage': {
        if (msg.corrId) pendingInferenceUsage.get(msg.corrId)?.resolve(msg.usage);
        return;
      }
      case 'artifact_revisions': {
        const pending = msg.corrId ? pendingArtifactRevisions.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingArtifactRevisions.delete(msg.corrId);
          if (msg.error) pending.reject(new Error(msg.error)); else pending.resolve(msg.revisions ?? []);
        }
        return;
      }
      case 'artifacts': {
        const pending = msg.corrId ? pendingArtifacts.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingArtifacts.delete(msg.corrId);
          if (msg.error) pending.reject(new Error(msg.error)); else pending.resolve(msg.artifacts ?? []);
        }
        return;
      }
      case 'spawn_options': {
        const pending = msg.corrId ? pendingSpawnOptions.get(msg.corrId) : undefined;
        if (pending) {
          pendingSpawnOptions.delete(msg.corrId!);
          if (msg.error || !msg.options) pending.reject(new Error(msg.error ?? 'ACP server returned no spawn options'));
          else pending.resolve(msg.options);
        }
        return;
      }
      case 'snapshots': {
        const pending = msg.corrId ? pendingSnapshots.get(msg.corrId) : undefined;
        const snaps = msg.snapshots ?? [];
        // A remote host's list answers only its request; `snapshots` is this daemon's.
        if (!msg.error && msg.snapshots && !msg.hostId) set({ snapshots: snaps });
        if (pending && msg.corrId) {
          pendingSnapshots.delete(msg.corrId);
          if (msg.error) pending.reject(new Error(msg.error));
          else pending.resolve(snaps);
        }
        break;
      }
      case 'attention_feed':
        set({ attentionItems: msg.items });
        return;
      case 'mcp_servers': {
        const pending = msg.corrId ? pendingMcpServers.get(msg.corrId) : undefined;
        if (msg.corrId) pendingMcpServers.delete(msg.corrId);
        if (msg.servers) set({ mcpServers: msg.servers });
        if (pending) {
          if (msg.error) pending.reject(new Error(msg.error));
          else pending.resolve(msg.servers ?? []);
        }
        return;
      }
      case 'mcp_auth_url': {
        const pending = msg.corrId ? pendingMcpAuth.get(msg.corrId) : undefined;
        if (!pending || !msg.corrId) return;
        pendingMcpAuth.delete(msg.corrId);
        if (msg.error || !msg.url) pending.reject(new Error(msg.error ?? 'no authorization URL'));
        else pending.resolve(msg.url);
        return;
      }
      case 'agent_distributions': {
        const pending = msg.corrId ? pendingAgentDistributions.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingAgentDistributions.delete(msg.corrId);
          if (msg.error) pending.reject(new Error(msg.error));
          else pending.resolve({ adapters: msg.adapters ?? [], rebaseProfile: msg.rebaseProfile });
        }
        return;
      }
      case 'new_repo_session_targets': {
        const pending = msg.corrId ? pendingNewRepoSessionTargets.get(msg.corrId) : undefined;
        if (!pending || !msg.corrId) return;
        pendingNewRepoSessionTargets.delete(msg.corrId);
        if (msg.error || !msg.repos || !msg.profiles) pending.reject(new Error(msg.error ?? 'new-repo-session targets unavailable'));
        else pending.resolve({ repos: msg.repos, profiles: msg.profiles, recentByProject: msg.recentByProject ?? {} });
        return;
      }
      case 'profiles': {
        const requestedAll = msg.corrId ? pendingAllProfiles.get(msg.corrId) : undefined;
        if (msg.corrId) pendingAllProfiles.delete(msg.corrId);
        const hostId = msg.hostId ?? requestedAll ?? LOCAL_HOST_ID;
        const pending = msg.corrId ? pendingProfiles.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingProfiles.delete(msg.corrId);
          if (msg.error || !msg.profiles) pending.reject(new Error(msg.error ?? 'profiles unavailable'));
          else pending.resolve({ profiles: msg.profiles, recent: msg.recent ?? [] });
        }
        if (msg.error || !msg.profiles) break;
        const profiles = msg.profiles;
        let next: HostProfiles | undefined;
        if (msg.recentByProject) {
          // A batch snapshot: a reply to refreshProfiles or a daemon broadcast
          // after a spawn or profile edit (relayed with hostId by a parent).
          next = { profiles, recentByProject: msg.recentByProject };
        } else if (requestedAll !== undefined) {
          // An older daemon ignored `all`; the palette asks per repo instead.
          next = { profiles, recentByProject: get().profilesByHost[hostId]?.recentByProject ?? {}, legacy: true };
        } else if (pending && msg.project) {
          // A per-project reply (forget/rename/delete) patches that project.
          const current = get().profilesByHost[hostId];
          if (current) next = { ...current, profiles, recentByProject: { ...current.recentByProject, [msg.project]: msg.recent ?? [] } };
        }
        if (next) {
          const entry = next;
          set((st) => {
            const profilesByHost = { ...st.profilesByHost, [hostId]: entry };
            saveSpawnCache(st.dirsByHost, profilesByHost);
            return { profilesByHost };
          });
        }
        break;
      }
      case 'sessions':
        set((st) => {
          const hostId = msg.hostId ?? LOCAL_HOST_ID;
          const tagged = catalogForHost(msg.catalog, hostId, st.hosts);
          const resumeCatalogByHost = { ...st.resumeCatalogByHost, [hostId]: tagged };
          const resumePendingHostIds = { ...st.resumePendingHostIds };
          delete resumePendingHostIds[hostId];
          return {
            resumeCatalogByHost,
            resumeCatalog: combinedCatalog(resumeCatalogByHost),
            resumePendingHostIds,
            resumeLoading: Object.keys(resumePendingHostIds).length > 0,
          };
        });
        return;
      case 'history_updated':
        set((st) => ({ historyUpdate: { revision: st.historyUpdate.revision + 1, hostId: msg.hostId ?? LOCAL_HOST_ID } }));
        return;
      case 'automation':
        settleAutomation(msg.corrId, msg.error, msg.error ? undefined : { jobs: msg.jobs ?? [], runs: msg.runs ?? [] });
        return;
      case 'session_search': {
        const pending = msg.corrId ? pendingSessionSearches.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingSessionSearches.delete(msg.corrId);
          if (msg.error) pending.reject(new Error(msg.error));
          else pending.resolve({ results: msg.results ?? [], semanticPending: !!msg.semanticPending });
        }
        return;
      }
      case 'close_preview': {
        const pending = msg.corrId ? pendingClosePreviews.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingClosePreviews.delete(msg.corrId);
          if (msg.error || !msg.preview) pending.reject(new Error(msg.error || 'close preview unavailable'));
          else pending.resolve(msg.preview);
        }
        return;
      }
      case 'cleanup_list': {
        const pending = msg.corrId ? pendingCleanupLists.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingCleanupLists.delete(msg.corrId);
          if (msg.error || !msg.report) pending.reject(new Error(msg.error || 'cleanup list unavailable'));
          // Daemons up to v0.51.5 encode an empty report's items as null.
          else pending.resolve({ ...msg.report, items: msg.report.items ?? [] });
        }
        return;
      }
      case 'cleanup_disk_usage': {
        const pending = msg.corrId ? pendingCleanupDiskUsage.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingCleanupDiskUsage.delete(msg.corrId);
          if (msg.error || !msg.usage) pending.reject(new Error(msg.error || 'disk usage unavailable'));
          else pending.resolve(msg.usage);
        }
        return;
      }
      case 'paddlers': {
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
        return;
      }
      case 'quick_send_prefs': {
        // Preferences live on the daemon this browser talks to; a federated
        // host's broadcast is for its own browsers.
        if (msg.hostId) return;
        set({ quickSendPrefs: { default: msg.default ?? '', recent: msg.recent ?? {} } });
        return;
      }
      case 'quick_send_states': {
        const states = msg.states ?? {};
        set((st) => {
          if (!st.quickSends.some((record) => states[record.id])) return st;
          return { quickSends: saveQuickSends(st.quickSends.map((record) => (states[record.id] ? { ...record, status: quickSendStatus(states[record.id]), error: undefined } : record))) };
        });
        return;
      }
      case 'quick_send_status': {
        // claimed means a session is handling it; retry and paused leave it queued.
        const status = quickSendStatus(msg.outcome);
        set((st) => {
          if (!st.quickSends.some((record) => record.id === msg.id)) return st;
          return { quickSends: saveQuickSends(st.quickSends.map((record) => (record.id === msg.id ? { ...record, status, error: undefined } : record))) };
        });
        return;
      }
      case 'orchestration': {
        const host = isLocalHost(msg.hostId) ? LOCAL_HOST_ID : msg.hostId!;
        if (msg.corrId) pendingOrchestrationLists.delete(msg.corrId);
        const lists = { triggers: msg.triggers ?? [], timers: msg.timers ?? [], intents: msg.intents ?? [], schedules: msg.schedules ?? [] };
        set((st) => ({ orchestrationByHost: { ...st.orchestrationByHost, [host]: { lists, error: null } } }));
        return;
      }
      case 'paddler_files': {
        const pending = pendingPaddlerFiles.get(msg.corrId);
        if (pending) {
          pendingPaddlerFiles.delete(msg.corrId);
          pending.resolve({ paddlerMd: msg.paddlerMd ?? '', memoryMd: msg.memoryMd ?? '' });
        }
        return;
      }
      case 'paddler_history': {
        const pending = pendingPaddlerHistory.get(msg.corrId);
        if (pending) {
          pendingPaddlerHistory.delete(msg.corrId);
          pending.resolve(msg.commits ?? []);
        }
        return;
      }
      case 'paddler_details': {
        const pending = pendingPaddlerDetails.get(msg.corrId);
        if (pending) {
          pendingPaddlerDetails.delete(msg.corrId);
          pending.resolve({ inbox: msg.inbox ?? [], threads: msg.threads ?? [], fileGrants: msg.fileGrants ?? [], lastMessages: msg.lastMessages });
        }
        return;
      }
      case 'telegram_admin': {
        const finish = pendingAdmin.get(msg.corrId);
        if (finish) {
          if (msg.error) finish(undefined, msg.error);
          else finish({
            bots: msg.bots ?? [],
            ...(msg.invite ? { invite: msg.invite } : {}),
          });
        }
        return;
      }
      case 'people_admin': {
        pendingAdmin.get(msg.corrId)?.(msg.people ?? []);
        return;
      }
      case 'invite_create':
        pendingAdmin.get(msg.corrId)?.({ ticket: msg.ticket, phrase: msg.phrase, invite: msg.invite });
        return;
      case 'invite_check':
        pendingAdmin.get(msg.corrId)?.(msg.preview);
        return;
      case 'invite_redeem':
      case 'invite_revoke':
        pendingAdmin.get(msg.corrId)?.(msg.invite);
        return;
      case 'hold_message':
      case 'held_resume':
        pendingAdmin.get(msg.corrId)?.(msg.held);
        return;
      case 'held_messages':
        pendingAdmin.get(msg.corrId)?.(msg.messages ?? []);
        return;
      case 'held_remove':
        pendingAdmin.get(msg.corrId)?.(msg.ok);
        return;
      case 'host_pair_create':
        pendingAdmin.get(msg.corrId)?.({ ticket: msg.ticket, phrase: msg.phrase, link: msg.link });
        return;
      case 'host_pair_check':
        pendingAdmin.get(msg.corrId)?.(msg.preview);
        return;
      case 'host_pair_redeem':
      case 'host_pair_confirm':
      case 'host_link_access':
      case 'host_link_unpair':
      case 'host_move':
        pendingAdmin.get(msg.corrId)?.(msg.link);
        return;
      case 'host_links':
        pendingAdmin.get(msg.corrId)?.({ links: msg.links ?? [], treeLinks: msg.treeLinks ?? [] });
        return;
      case 'host_remove':
        pendingAdmin.get(msg.corrId)?.(msg.peerHost);
        return;
      case 'invite_list':
        pendingAdmin.get(msg.corrId)?.(msg.invites ?? []);
        return;
      case 'relay_settings':
        pendingAdmin.get(msg.corrId)?.(msg.relays);
        return;
      case 'notice':
        get().showToast(msg.text);
        return;
      case 'invites_changed':
        set((st) => {
          const hostId = msg.hostId ?? LOCAL_HOST_ID;
          return { inviteVersions: { ...st.inviteVersions, [hostId]: (st.inviteVersions[hostId] ?? 0) + 1 } };
        });
        return;
      case 'dashboard_access':
        pendingAdmin.get(msg.corrId)?.(msg.access);
        return;
      case 'session_lineage':
        pendingAdmin.get(msg.corrId)?.(msg.lineage);
        return;
      case 'sessions_started':
        pendingAdmin.get(msg.corrId)?.(msg.started);
        return;
      case 'collections': {
        const pending = pendingCollections.get(msg.corrId);
        if (pending) {
          pendingCollections.delete(msg.corrId);
          pending.resolve({ collections: msg.collections ?? [], docs: msg.docs, nextCursor: msg.nextCursor });
        }
        return;
      }
      case 'dashboard_spawn_progress':
        dashboardSpawnProgress.get(msg.corrId)?.(msg.phase);
        return;
      case 'dashboard_read_result':
      case 'dashboard_write_result':
        pendingDashboardReads.get(msg.corrId)?.(msg.result, msg.error);
        return;
      case 'dashboard_changed':
        set((st) => {
          const hostId = msg.hostId ?? LOCAL_HOST_ID;
          return { dashboardVersions: { ...st.dashboardVersions, [hostId]: (st.dashboardVersions[hostId] ?? 0) + 1 } };
        });
        return;
      case 'diff': {
        const pending = msg.corrId ? pendingDiffs.get(msg.corrId) : undefined;
        if (pending && msg.corrId) {
          pendingDiffs.delete(msg.corrId);
          if (msg.error || !msg.diff) pending.reject(new Error(msg.error || 'diff unavailable'));
          else pending.resolve(msg.diff);
        }
        return;
      }
      case 'browser_pages': {
        const pending = msg.corrId ? pendingBrowserPages.get(msg.corrId) : undefined;
        if (msg.corrId) pendingBrowserPages.delete(msg.corrId);
        if (msg.error) pending?.reject(new Error(msg.error));
        else pending?.resolve(msg.data);
        return;
      }
      case 'browser_frame':
        // Frames bypass the reactive store (browserHub) to avoid re-render storms.
        // A switch of the watched browser can race a frame from the old one.
        if ((msg.browserId ?? DEFAULT_BROWSER_ID) !== (get().sessions[msg.sessionId]?.browserViewId ?? DEFAULT_BROWSER_ID)) return;
        if (msg.surface !== get().sessions[msg.sessionId]?.browserSurface) return;
        browserHub.push(msg.sessionId, { dataB64: msg.dataB64, meta: msg.meta });
        return;
      case 'browser_state': {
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
        return;
      }
      case 'ack': {
        const adminPending = msg.corrId ? pendingAdmin.get(msg.corrId) : undefined;
        if (adminPending) {
          adminPending(undefined, msg.error);
          return;
        }
        if (msg.corrId && pendingAutomation.has(msg.corrId)) {
          // An unreachable or refusing host answers a routed command with an error ack.
          settleAutomation(msg.corrId, msg.error ?? 'automation request failed');
          return;
        }
        const dashboardPending = msg.corrId ? pendingDashboardReads.get(msg.corrId) : undefined;
        if (dashboardPending) {
          dashboardPending(undefined, msg.error ?? 'Dashboard unavailable');
          return;
        }
        const repoTargetsPending = msg.corrId ? pendingNewRepoSessionTargets.get(msg.corrId) : undefined;
        if (repoTargetsPending && msg.corrId) {
          pendingNewRepoSessionTargets.delete(msg.corrId);
          repoTargetsPending.reject(new Error(msg.error ?? 'new-repo-session targets unavailable'));
          return;
        }
        const pagesPending = msg.corrId ? pendingBrowserPages.get(msg.corrId) : undefined;
        if (pagesPending && msg.corrId) {
          pendingBrowserPages.delete(msg.corrId);
          pagesPending.reject(new Error(msg.error ?? 'browser tabs unavailable'));
          return;
        }
        const embeddingPending = msg.corrId ? pendingEmbeddingStatus.get(msg.corrId) : undefined;
        if (embeddingPending && msg.corrId) {
          pendingEmbeddingStatus.delete(msg.corrId);
          embeddingPending.reject(new Error(msg.error ?? 'embedding status unavailable'));
          return;
        }
        const inferencePending = msg.corrId ? pendingInferenceSettings.get(msg.corrId) : undefined;
        if (inferencePending && msg.corrId) {
          pendingInferenceSettings.delete(msg.corrId);
          inferencePending.reject(new Error(msg.error ?? 'inference settings unavailable'));
          return;
        }
        // An older host answers unknown cleanup requests with an error ack.
        const cleanupPending = msg.corrId ? (pendingCleanupLists.get(msg.corrId) ?? pendingCleanupDiskUsage.get(msg.corrId)) : undefined;
        if (cleanupPending && msg.corrId) {
          pendingCleanupLists.delete(msg.corrId);
          pendingCleanupDiskUsage.delete(msg.corrId);
          cleanupPending.reject(new Error(msg.error ?? 'cleanup unavailable'));
          return;
        }
        const paddlerListHost = msg.corrId ? pendingPaddlerLists.get(msg.corrId) : undefined;
        if (msg.corrId && paddlerListHost !== undefined) {
          pendingPaddlerLists.delete(msg.corrId);
          const error = msg.error ?? 'paddlers unavailable';
          set((st) => ({
            paddlersByHost: { ...st.paddlersByHost, [paddlerListHost]: { ...(st.paddlersByHost[paddlerListHost] ?? { paddlers: [], available: [], proposals: [] }), error } },
          }));
          return;
        }
        const orchestrationHost = msg.corrId ? pendingOrchestrationLists.get(msg.corrId) : undefined;
        if (msg.corrId && orchestrationHost !== undefined) {
          pendingOrchestrationLists.delete(msg.corrId);
          console.warn('list_orchestration failed', { hostId: orchestrationHost, error: msg.error });
          const error = msg.error ?? 'orchestration unavailable';
          set((st) => ({ orchestrationByHost: { ...st.orchestrationByHost, [orchestrationHost]: { lists: st.orchestrationByHost[orchestrationHost]?.lists ?? null, error } } }));
          return;
        }
        const paddlerReadPending = msg.corrId ? (pendingPaddlerFiles.get(msg.corrId) ?? pendingPaddlerHistory.get(msg.corrId) ?? pendingPaddlerDetails.get(msg.corrId) ?? pendingCollections.get(msg.corrId)) : undefined;
        if (paddlerReadPending && msg.corrId) {
          pendingPaddlerFiles.delete(msg.corrId);
          pendingPaddlerHistory.delete(msg.corrId);
          pendingPaddlerDetails.delete(msg.corrId);
          pendingCollections.delete(msg.corrId);
          paddlerReadPending.reject(new Error(msg.error ?? 'paddler unavailable'));
          return;
        }
        const metricsPending = msg.corrId ? pendingHostMetrics.get(msg.corrId) : undefined;
        if (metricsPending && msg.corrId) {
          pendingHostMetrics.delete(msg.corrId);
          metricsPending.reject(new Error(msg.error ?? 'host metrics unavailable'));
          return;
        }
        const revisionsPending = msg.corrId ? pendingArtifactRevisions.get(msg.corrId) : undefined;
        if (revisionsPending && msg.corrId) {
          pendingArtifactRevisions.delete(msg.corrId);
          revisionsPending.reject(new Error(msg.error ?? 'artifact revisions unavailable'));
          return;
        }
        const artifactsPending = msg.corrId ? pendingArtifacts.get(msg.corrId) : undefined;
        if (artifactsPending && msg.corrId) {
          pendingArtifacts.delete(msg.corrId);
          artifactsPending.reject(new Error(msg.error ?? 'artifacts unavailable'));
          return;
        }
        if (msg.corrId) {
          const requests = pendingRequests.find((pending) => pending.has(msg.corrId!));
          if (requests) {
            const pending = requests.get(msg.corrId)!;
            requests.delete(msg.corrId);
            pending.reject(new Error(msg.error ?? 'request failed'));
            return;
          }
        }
        const dirsHost = msg.corrId ? pendingDirs.get(msg.corrId) : undefined;
        if (msg.corrId && dirsHost !== undefined) {
          pendingDirs.delete(msg.corrId);
          const error = msg.error ?? 'repository list unavailable';
          set((st) => ({
            dirsStatusByHost: { ...st.dirsStatusByHost, [dirsHost]: 'error' },
            dirsErrorByHost: { ...st.dirsErrorByHost, [dirsHost]: error },
          }));
          return;
        }
        if (msg.corrId && pendingAllProfiles.has(msg.corrId)) {
          // An unreachable host: keep whatever profiles are cached.
          pendingAllProfiles.delete(msg.corrId);
          return;
        }
        if (msg.corrId && pendingAcks.has(msg.corrId)) {
          pendingAcks.get(msg.corrId)!({
            sessionId: msg.sessionId,
            ref: msg.ref,
            error: msg.error,
            promptId: msg.promptId,
            disposition: msg.disposition,
            position: msg.position,
            cleared: msg.cleared,
            state: msg.state,
          });
          pendingAcks.delete(msg.corrId);
        }
        return;
      }
      case 'prompt_progress': {
        const attempt = msg.corrId ? promptAttempts.get(msg.corrId) : undefined;
        if (!msg.corrId || !attempt) return;
        promptAckKeepalives.get(msg.corrId)?.();
        const corrId = msg.corrId;
        set((st) => {
          const current = st.promptProgress[attempt.sessionId];
          if (current?.corrId === corrId && current.phase === msg.phase) return st;
          return { promptProgress: { ...st.promptProgress, [attempt.sessionId]: { corrId, phase: msg.phase, startedAt: current?.corrId === corrId ? current.startedAt : Date.now() } } };
        });
        return;
      }
      case 'spawn_progress': {
        set((st) => (st.pendingSpawns.some((p) => p.corrId === msg.corrId)
          ? { pendingSpawns: st.pendingSpawns.map((p) => (p.corrId === msg.corrId ? { ...p, phase: msg.phase } : p)) }
          : st));
        return;
      }
      case 'resubscribe':
        // Resubscribing from lastSeq replays whatever the dropped stream missed.
        for (const id of msg.sessionIds) if (get().sessions[id]) subscribeAgent(id);
        return;
      case 'agent_closed': {
        set((st) => {
          if (!st.sessions[msg.sessionId]) return st;
          const sessions = { ...st.sessions };
          delete sessions[msg.sessionId];
          const order = st.order.filter((id) => id !== msg.sessionId);
          const focusedId = st.focusedId === msg.sessionId ? order[0] ?? null : st.focusedId;
          const pane = focusedId ? st.panesBySession[focusedId] ?? 'chat' : 'chat';
          if (focusedId !== st.focusedId) saveFocusedSession(focusedId);
          const annotations = { ...st.annotations };
          delete annotations[msg.sessionId];
          const agentLinks = { ...st.agentLinks };
          delete agentLinks[msg.sessionId];
          return { sessions, order, focusedId, pane, annotations, agentLinks };
        });
        ptyHub.clear(msg.sessionId);
        shellHub.clear(msg.sessionId);
        browserHub.clear(msg.sessionId);
        // Tear the engine's playlist down if it was this (now-closed) chat's
        // — otherwise a silence keepalive (or pinned audio focus) could keep
        // running for a chat that no longer exists.
        if (getEngineState().sessionId === msg.sessionId) setEnginePlaylist(msg.sessionId, []);
        return;
      }
      case 'snapshot': {
        set((st) => {
          const sessions = { ...st.sessions };
          const prev = sessions[msg.sessionId] ?? shell(msg.sessionId);
          // raw_pty (agent CLI) and shell_pty/shell_exit (user Terminal shell)
          // are byte/lifecycle streams routed to their hubs, not the transcript.
          const transcript = msg.transcript.filter(
            (e) => e.event.kind !== 'raw_pty' && e.event.kind !== 'shell_pty' && e.event.kind !== 'shell_exit',
          );
          // Feed any pty frames in the snapshot into the terminal hubs (rehydrate).
          for (const e of msg.transcript) {
            if (e.event.kind === 'raw_pty') ptyHub.push(msg.sessionId, e.event.dataB64, true);
            else if (e.event.kind === 'shell_pty') shellHub.push(msg.sessionId, e.event.dataB64, true);
          }
          // The shell is exited iff its last lifecycle event is shell_exit (a
          // restart appends fresh shell_pty after it).
          const lastShell = [...msg.transcript].reverse().find((e) => e.event.kind === 'shell_pty' || e.event.kind === 'shell_exit');
          const shellExited = !!lastShell && lastShell.event.kind === 'shell_exit';
          const shellExitMessage = shellExited && lastShell.event.kind === 'shell_exit' ? lastShell.event.message : null;
          // session_config/available_commands aren't top-level snapshot fields
          // (unlike status/pendingApprovals) — fold the latest one out of the
          // replayed transcript, mirroring the live 'event' path's applyEventToView.
          const lastConfig = [...transcript].reverse().find((e) => e.event.kind === 'session_config');
          const lastCommands = [...transcript].reverse().find((e) => e.event.kind === 'available_commands');
          const lastPromptCapabilities = [...transcript].reverse().find((e) => e.event.kind === 'prompt_capabilities');
          const lastAsideCapabilities = [...transcript].reverse().find((e) => e.event.kind === 'aside_capabilities');
          const lastSteeringCapabilities = [...transcript].reverse().find((e) => e.event.kind === 'steering_capabilities');
          const lastUsage = [...transcript].reverse().find((e) => e.event.kind === 'usage');
          const audioEvents = transcript.filter((e) => e.event.kind === 'audio_preference' || e.event.kind === 'audio_state');
          let audioOnTurnEnd = prev.audioOnTurnEnd;
          let audioState = prev.audioState;
          let audioError = prev.audioError;
          let audioSeq = prev.audioSeq;
          for (const entry of audioEvents) {
            if (entry.event.kind === 'audio_preference') audioOnTurnEnd = entry.event.enabled;
            if (entry.event.kind === 'audio_state') {
              audioState = entry.event.state;
              audioError = entry.event.state === 'error' ? entry.event.message ?? 'Speech rendering failed' : null;
              audioSeq = entry.event.seq;
            }
          }
          // Takeovers are daemon-owned durable events rather than part of the
          // session snapshot fields. Rebuild the pending set from the complete
          // transcript so reconnecting cannot erase a prompt while its MCP call
          // remains blocked.
          const replayedTakeovers: Takeover[] = [];
          const replayedSecrets: SecretRequest[] = [];
          const replayedInstanceRequests: BrowserInstanceRequest[] = [];
          let replayedInstances: BrowserInstance[] | null = null;
          let replayedGrants: BrowserInstanceGrant[] | null = null;
          for (const entry of transcript) {
            const event = entry.event;
            if (event.kind === 'browser_instances') {
              replayedInstances = event.instances;
            } else if (event.kind === 'browser_instance_grants') {
              replayedGrants = event.grants ?? [];
            } else if (event.kind === 'browser_instance_request' && !replayedInstanceRequests.some((r) => r.requestId === event.requestId)) {
              replayedInstanceRequests.push({ requestId: event.requestId, source: event.source, reason: event.reason, name: event.name, window: event.window });
            } else if (event.kind === 'browser_instance_resolved') {
              const index = replayedInstanceRequests.findIndex((r) => r.requestId === event.requestId);
              if (index !== -1) replayedInstanceRequests.splice(index, 1);
            } else if (event.kind === 'takeover_request' && !replayedTakeovers.some((t) => t.reqId === event.reqId)) {
              replayedTakeovers.push({ reqId: event.reqId, reason: event.reason, browserId: event.browserId });
            } else if (event.kind === 'takeover_resolved') {
              const index = replayedTakeovers.findIndex((t) => t.reqId === event.reqId);
              if (index !== -1) replayedTakeovers.splice(index, 1);
            } else if (event.kind === 'secret_request' && !replayedSecrets.some((s) => s.requestId === event.requestId)) {
              replayedSecrets.push(secretRequestFromEvent(event));
            } else if (event.kind === 'secret_resolved') {
              const index = replayedSecrets.findIndex((s) => s.requestId === event.requestId);
              if (index !== -1) replayedSecrets.splice(index, 1);
            }
          }
          sessions[msg.sessionId] = {
            ...prev,
            status: msg.status,
            controlMode: msg.controlMode,
            pendingApprovals: msg.pendingApprovals,
            queuedPrompts: msg.queuedPrompts,
            events: transcript,
            lastSeq: msg.seq,
            sessionConfig:
              lastConfig && lastConfig.event.kind === 'session_config'
                ? { modes: lastConfig.event.modes, configOptions: lastConfig.event.configOptions }
                : prev.sessionConfig,
            commands: lastCommands && lastCommands.event.kind === 'available_commands' ? lastCommands.event.commands : prev.commands,
            imagePromptSupport:
              lastPromptCapabilities && lastPromptCapabilities.event.kind === 'prompt_capabilities'
                ? lastPromptCapabilities.event.image
                : prev.imagePromptSupport,
            asideSupport:
              lastAsideCapabilities && lastAsideCapabilities.event.kind === 'aside_capabilities'
                ? lastAsideCapabilities.event.fork
                : prev.asideSupport,
            steeringSupport:
              lastSteeringCapabilities && lastSteeringCapabilities.event.kind === 'steering_capabilities'
                ? lastSteeringCapabilities.event.supported
                : prev.steeringSupport,
            usage:
              lastUsage && lastUsage.event.kind === 'usage'
                ? usageView(lastUsage.event)
                : prev.usage,
            // Pane-change subscriptions replay the still-pending request while
            // the user holds the wheel. Keep it acknowledged in that case.
            takeovers: replayedTakeovers.filter((t) => !prev.browserStates[t.browserId ?? DEFAULT_BROWSER_ID]?.takeoverHeld),
            secretRequests: replayedSecrets,
            browserInstanceRequests: replayedInstanceRequests,
            ...(replayedGrants ? { browserGrants: replayedGrants } : {}),
            ...(replayedInstances ? browserInstancesPatch(prev, replayedInstances) : {}),
            hasPty: prev.hasPty || msg.transcript.some((e) => e.event.kind === 'raw_pty'),
            shellExited,
            shellExitMessage,
            historyLoaded: !msg.partial,
            historyPartial: !!msg.partial,
            audioOnTurnEnd,
            audioState,
            audioError,
            audioSeq,
            audioReadySeqs: msg.audioReadySeqs ?? [],
            audioDurations: Object.fromEntries((msg.audioReady ?? []).map((clip) => [clip.seq, clip.durationMs])),
            audioPosition: msg.audioPosition ?? null,
          };
          const order = st.order.includes(msg.sessionId) ? st.order : [msg.sessionId, ...st.order];
          return {
            sessions,
            order,
            focusedId: st.focusedId ?? (st.focusedSpawnId ? null : msg.sessionId),
            annotations: { ...st.annotations, [msg.sessionId]: msg.annotations ?? [] },
          };
        });
        if (!msg.partial) fullHistoryRequested.delete(msg.sessionId);
        else if (get().focusedId === msg.sessionId) ensureFullHistory(msg.sessionId);
        if (get().focusedId === msg.sessionId && userIsLooking()) acknowledgeViewedTurn(msg.sessionId);
        syncAudioFocus();
        return;
      }
      case 'event': {
        const { sessionId, seq, ts, event } = msg;
        if (event.kind === 'raw_pty') {
          ptyHub.push(sessionId, event.dataB64);
          set((st) => {
            const a = st.sessions[sessionId];
            if (!a || (a.hasPty && seq <= a.lastSeq)) return st;
            return { sessions: { ...st.sessions, [sessionId]: { ...a, hasPty: true, lastSeq: Math.max(a.lastSeq, seq) } } };
          });
          return;
        }
        if (event.kind === 'shell_pty') {
          shellHub.push(sessionId, event.dataB64);
          set((st) => {
            const a = st.sessions[sessionId];
            if (!a) return st;
            // Live output implies a running shell; clear any stale exited flag.
            if (!a.shellExited && seq <= a.lastSeq) return st;
            return { sessions: { ...st.sessions, [sessionId]: { ...a, shellExited: false, shellExitMessage: null, lastSeq: Math.max(a.lastSeq, seq) } } };
          });
          return;
        }
        if (event.kind === 'shell_exit') {
          const message = event.message;
          set((st) => {
            const a = st.sessions[sessionId];
            if (!a) return st;
            return { sessions: { ...st.sessions, [sessionId]: { ...a, shellExited: true, shellExitMessage: message, lastSeq: Math.max(a.lastSeq, seq) } } };
          });
          return;
        }
        set((st) => {
          const a = st.sessions[sessionId] ?? shell(sessionId);
          if (seq <= a.lastSeq && st.sessions[sessionId]) return st; // already applied (dedupe)
          const prevStatus = a.status;
          const next: SessionView = { ...a, events: [...a.events, { seq, ts, event }], lastSeq: Math.max(a.lastSeq, seq) };
          applyEventToView(next, event);
          if (event.kind === 'audio_state' && event.state === 'ready') {
            next.audioReadySeqs = [...new Set([...next.audioReadySeqs, event.seq])].sort((a, b) => a - b);
            if (event.durationMs != null) {
              next.audioDurations = { ...next.audioDurations, [event.seq]: event.durationMs };
            }
            next.audioReadyRevision++;
          }
          // Only live events create cards, and sub-agents never create them.
          // The focused thread is already visible, so it does not need a card.
          if (!next.parentId) {
            // A quiet turn (an inbox-driven turn that replied NO_REPLY) raises
            // no completed-turn card or unread marker.
            const quiet = event.kind === 'status' && event.quiet === true;
            const severity = quiet ? null : turnNotificationSeverity(prevStatus, next.status);
            if (severity && st.focusedId !== sessionId && seq > a.readSeq) {
              next.turnNotifications = [{ seq, createdAt: Date.now(), severity }];
            } else if (st.focusedId === sessionId && userIsLooking() && (event.kind === 'error'
              || (event.kind === 'status' && (event.status === 'idle' || event.status === 'error')))) {
              // A fleet summary can report the new status before its live
              // event arrives. Still acknowledge the turn on the owning host.
              queueMicrotask(() => markSessionRead(sessionId, seq));
            }
          }
          const sessions = { ...st.sessions, [sessionId]: next };
          const order = st.order.includes(sessionId) ? st.order : [sessionId, ...st.order];
          const pulse = linkPulse(st, sessionId, event);
          return pulse ? { sessions, order, linkPulses: [...st.linkPulses.slice(-(MAX_LINK_PULSES - 1)), pulse] } : { sessions, order };
        });
        return;
      }
      case 'prompt_queue':
        set((st) => {
          const agent = st.sessions[msg.sessionId];
          if (!agent) return st;
          return { sessions: { ...st.sessions, [msg.sessionId]: { ...agent, queuedPrompts: msg.queuedPrompts } } };
        });
        return;
      case 'annotations':
        set((st) => ({ annotations: { ...st.annotations, [msg.sessionId]: msg.annotations } }));
        return;
      case 'agent_links':
        set((st) => ({ agentLinks: { ...st.agentLinks, [msg.sessionId]: { links: msg.links ?? [], listed: msg.listed !== false, card: msg.card ?? '' } } }));
        return;
      case 'messaging_state': {
        const hostId = msg.hostId ?? LOCAL_HOST_ID;
        set((st) => (st.messagingPausedByHost[hostId] === !!msg.paused
          ? st
          : { messagingPausedByHost: { ...st.messagingPausedByHost, [hostId]: !!msg.paused } }));
        return;
      }
      case 'audio_position':
        // Cross-device sync only: the daemon never echoes this back to the
        // connection that sent set_audio_position, so this only ever reflects
        // another client's playback moving the shared position.
        set((st) => {
          const agent = st.sessions[msg.sessionId];
          if (!agent) return st;
          const audioPosition = msg.seq === 0 ? null : { seq: msg.seq, positionMs: msg.positionMs, updatedAt: msg.updatedAt };
          return { sessions: { ...st.sessions, [msg.sessionId]: { ...agent, audioPosition } } };
        });
        return;
    }
  };
  applyServerMsg = apply;
  const spawnCache = loadSpawnCache();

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
    client.send(message);
  };
  retryPromptCommand = command => { client.send(command); };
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
    client.send({ ...msg, ...(remote ? { hostId } : {}), corrId });
  });
  // Every automation command answers with its host's fresh job list (or an
  // error), so the reply settles that host's entry.
  const sendAutomation = (hostId: string, msg: AutomationCommand) => new Promise<void>((resolve, reject) => {
    const corrId = nextCorr();
    const key = isLocalHost(hostId) ? LOCAL_HOST_ID : hostId;
    const listing = msg.t === 'list_automation';
    pendingAutomation.set(corrId, { hostId: key, listing, resolve, reject });
    if (listing) set((st) => ({ automationByHost: { ...st.automationByHost, [key]: { ...(st.automationByHost[key] ?? EMPTY_HOST_AUTOMATION), loading: true, error: null } } }));
    client.send({ ...msg, ...(key === LOCAL_HOST_ID ? {} : { hostId: key }), corrId });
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
    if (!client.send({ ...msg, ...(isLocalHost(hostId) ? {} : { hostId }), corrId })) {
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
    if (!client.send({ ...request, corrId })) finish(undefined, 'Not connected to Tandem');
  });
  const requestAdmin = <T,>(label: string, request: Extract<ClientMsg, { t: 'telegram_admin' | 'people_admin' | 'dashboard_access' | 'session_lineage' | 'sessions_started_by' | 'invite_create' | 'invite_check' | 'invite_redeem' | 'invite_list' | 'invite_revoke' | 'hold_message' | 'held_messages' | 'held_remove' | 'held_resume' | 'host_pair_create' | 'host_pair_check' | 'host_pair_redeem' | 'host_pair_confirm' | 'host_links' | 'host_link_access' | 'host_link_unpair' | 'host_move' | 'host_remove' | 'relay_settings' }>, signal?: AbortSignal, timeoutMs = 30_000) => new Promise<T>((resolve, reject) => {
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
    if (!client.send({ ...request, corrId })) finish(undefined, 'Not connected to Tandem');
  });
  // IDs of messages whose hold was not confirmed. Sending the same message
  // again reuses its ID, so the daemon does not keep, and send, two of them.
  const unconfirmedHolds = new Map<string, string>();
  const holdMessage = async (
    agent: InviteAgent,
    message: { text?: string; blocks?: PromptBlock[]; attachments?: QuickSendAttachment[]; settings?: PaddlerSettings },
    hostId?: string,
  ): Promise<HeldMessage> => {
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
  client = new WsClient({
    onMessage: apply,
    onState: (conn) => {
      if (conn !== 'connected') {
        for (const finish of pendingDashboardReads.values()) finish(undefined, 'Disconnected from Tandem');
        for (const pending of pendingInferenceUsage.values()) pending.reject(new Error('Disconnected from Tandem'));
        for (const finish of pendingAdmin.values()) finish(undefined, 'Disconnected from Tandem');
        for (const pending of pendingNewRepoSessionTargets.values()) pending.reject(new Error('Disconnected from Tandem'));
        pendingNewRepoSessionTargets.clear();
        failInFlightSpawns();
        pendingPaddlerLists.clear();
        pendingOrchestrationLists.clear();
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
      for (const command of promptCommands.values()) client.send(command);
      // The outbox was just flushed onto this socket.
      for (const corrId of queuedSpawns) inFlightSpawns.add(corrId);
      queuedSpawns.clear();
      // The daemon drops connection-scoped audio focus on a socket close, so
      // always re-announce the active chat after reconnecting.
      audioFocusAgent = null;
      syncAudioFocus();
      fullHistoryRequested.clear();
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

  return {
    promptTimeouts: {},
    promptProgress: {},
    conn: 'connecting',
    linkHealth: { rttMs: null, stale: false, bufferedBytes: 0 },
    theme: initialTheme(),
    appearance: loadAppearance(),
    sessions: {},
    order: [],
    agentsListed: false,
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
    pane: 'chat',
    modal: 'none',
    spawnHandoffFrom: null,
    spawnHostId: null,
    fleetFocusHostId: null,
    hostMetricsHostId: null,
    adaptersHostId: null,
    inspectorOpen: false,
    dirs: spawnCache.dirsByHost[LOCAL_HOST_ID] ?? [],
    agentCatalog: null,
    hosts: normalizedHosts([]),
    dirsByHost: spawnCache.dirsByHost,
    dirsStatusByHost: Object.fromEntries(Object.keys(spawnCache.dirsByHost).map((hostId) => [hostId, 'cached' as DirsStatus])),
    dirsErrorByHost: {},
    profilesByHost: spawnCache.profilesByHost,
    agentCatalogByHost: {},
    snapshots: [],
    automationByHost: {},
    resumeCatalog: null,
    resumeCatalogByHost: {},
    resumePendingHostIds: {},
    resumeLoading: false,
    resumeQuery: '',
    historyUpdate: { revision: 0, hostId: LOCAL_HOST_ID },
    drafts: initialDrafts(),
    draftAttachments: {},
    annotations: {},
    browserSubAgent: null,
	sessionsRailCollapsed: isNarrowViewport(),
    subagentFolds: loadSubagentFolds(),
    railReveal: null,
    linkPulses: [],
    approvalsRailCollapsed: isNarrowViewport(),
    attentionItems: [],
    mcpServers: null,
    agentLinks: {},
    messagingPausedByHost: {},
    paddlersByHost: {},
    paddlerTarget: null,
    dashboardVersions: {},
    inviteVersions: {},
    orchestrationByHost: {},
    quickSendPrefs: null,
    quickSends: loadQuickSends(),
    toast: null,
    orchestrationView: null,
    triggerProposal: null,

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
    loadHistory: (id) => ensureFullHistory(id),
    // Focusing an agent acknowledges its completed-turn notifications, whether
    // the user came from the left rail or the notifications rail.
    focus: (id, completedTurnSeq) => {
      const previous = get().focusedId;
      const previousHadPty = previous ? wantsPty(previous) : false;
      set((st) => {
        const agent = st.sessions[id];
        const pane = st.panesBySession[id] ?? 'chat';
        if (!agent?.manuallyUnread) return { focusedId: id, pane };
        return { focusedId: id, pane, sessions: { ...st.sessions, [id]: { ...agent, manuallyUnread: false } } };
      });
      if (get().sessions[id]) saveFocusedSession(id);
      if (completedTurnSeq == null) acknowledgeViewedTurn(id);
      else markSessionRead(id, completedTurnSeq);
      syncAudioFocus();
      if (previous && previous !== id && previousHadPty) subscribeAgent(previous);
      if (wantsPty(id)) replayPtyFor(id);
    },
    reorderAgent: (id, targetId, after) => {
      const order = [...get().order];
      if (!moveInOrder(order, id, targetId, after)) return;
      // Apply optimistically; the daemon persists the move and broadcasts the
      // authoritative order to every browser (and federation parent).
      set({ order });
      const move: PendingReorder = { id, targetId, after, expiresAt: Infinity };
      pendingReorders.push(move);
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => {
        if (result.error) {
          pendingReorders = pendingReorders.filter((m) => m !== move);
          get().refreshAgents();
          return;
        }
        move.expiresAt = Date.now() + REORDER_SETTLE_MS;
      });
      client.send({ t: 'reorder_session', sessionId: id, targetSessionId: targetId, after, corrId });
    },
    // Manual unread is a browser-local reminder, independent of the notification queue.
    markAgentUnread: (id) => set((st) => {
      const agent = st.sessions[id];
      if (!agent || agent.manuallyUnread) return st;
      return { sessions: { ...st.sessions, [id]: { ...agent, manuallyUnread: true } } };
    }),
    // Selecting Terminal is view-only until its shroud's explicit Take control
    // action calls enterTerminal. Even an idle ACP session must never be swapped
    // merely because the user inspected the tab.
    setPane: (p) => {
      if (get().pane === p) return;
      const id = get().focusedId;
      const hadPty = id ? wantsPty(id) : false;
      if (id) {
        set((st) => {
          const panesBySession = { ...st.panesBySession, [id]: p };
          saveSessionPanes(panesBySession);
          return { pane: p, panesBySession };
        });
      } else {
        set({ pane: p });
      }
      syncAudioFocus();
      if (!id) return;
      if (wantsPty(id) && !hadPty) replayPtyFor(id);
      else if (hadPty && !wantsPty(id)) subscribeAgent(id);
    },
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
    toggleSubagentFold: (parentId) => set((st) => {
      const find = (nodes: RailNode[]): RailNode | undefined => {
        for (const n of nodes) {
          const hit = n.id === parentId ? n : find(n.children);
          if (hit) return hit;
        }
        return undefined;
      };
      const node = find(sessionForest(st.sessions, rankSessions(st.sessions, st.order)));
      if (!node) return st;
      // Drop choices for parents that are gone so the stored map stays small.
      const subagentFolds: Record<string, boolean> = Object.fromEntries(Object.entries(st.subagentFolds).filter(([id]) => st.sessions[id]));
      subagentFolds[parentId] = !subagentChildrenFolded(node, st.focusedId, st.subagentFolds);
      try { localStorage.setItem(SUBAGENT_FOLDS_KEY, JSON.stringify(subagentFolds)); } catch { /* storage unavailable */ }
      return { subagentFolds };
    }),
    // Ancestors the user folded shut would hide the row, so drop those
    // choices: the default keeps a focused subagent's parents open.
    revealInRail: (id, openRail = false) => set((st) => {
      let subagentFolds = st.subagentFolds;
      const seen = new Set([id]);
      for (let parent = st.sessions[id]?.parentId; parent && !seen.has(parent); parent = st.sessions[parent]?.parentId) {
        seen.add(parent);
        if (!subagentFolds[parent]) continue;
        if (subagentFolds === st.subagentFolds) subagentFolds = { ...subagentFolds };
        delete subagentFolds[parent];
      }
      if (subagentFolds !== st.subagentFolds) {
        try { localStorage.setItem(SUBAGENT_FOLDS_KEY, JSON.stringify(subagentFolds)); } catch { /* storage unavailable */ }
      }
      const opening = openRail && st.sessionsRailCollapsed;
      return {
        subagentFolds,
        railReveal: { id, nonce: (st.railReveal?.nonce ?? 0) + 1 },
        sessionsRailCollapsed: st.sessionsRailCollapsed && !openRail,
        approvalsRailCollapsed: st.approvalsRailCollapsed || (opening && viewportMatches(ONE_RAIL_BREAKPOINT)),
      };
    }),
    toggleApprovalsRail: () => set((st) => ({ approvalsRailCollapsed: !st.approvalsRailCollapsed })),
    setModal: (m) => {
      // The spawn palette requests its host's dirs, catalog, and profiles
      // itself on mount (host-scoped), so only the host list is needed here.
      if (m === 'spawn') get().refreshHosts();
      if (m === 'fleet' || m === 'inference') get().refreshHosts();
      if (m === 'resume') get().refreshSessions();
      set({ modal: m, resumeQuery: '', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: null, adaptersHostId: null, paddlerTarget: null, orchestrationView: null, triggerProposal: null });
    },
    openResume: (query) => {
      get().setModal('resume');
      set({ resumeQuery: query });
    },
    copySessionLink: async (id) => {
      const url = sessionUrl(id);
      try {
        await navigator.clipboard.writeText(url);
        get().showToast('Link copied');
      } catch {
        // No clipboard on plain HTTP, or permission refused.
        window.prompt('Copy the link to this session:', url);
      }
    },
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
    openAdapters: (hostId) => {
      get().refreshHosts();
      set({ modal: 'adapters', adaptersHostId: isLocalHost(hostId) ? null : hostId! });
    },
    openSpawnAtHost: (hostId) => {
      get().refreshHosts();
      set({ modal: 'spawn', spawnHandoffFrom: null, spawnHostId: hostId, fleetFocusHostId: null, paddlerTarget: null });
    },
    openSpawnForPaddler: (hostId, slug) => {
      get().refreshHosts();
      set({ modal: 'spawn', spawnHandoffFrom: null, spawnHostId: hostId, fleetFocusHostId: null, paddlerTarget: { hostId, slug } });
    },
    openFleetAtHost: (hostId) => {
      get().refreshHosts();
      set({ modal: 'fleet', spawnHandoffFrom: null, spawnHostId: null, fleetFocusHostId: hostId });
    },
    openHostMetrics: (hostId) => {
      get().refreshHosts();
      set({ modal: 'host-metrics', hostMetricsHostId: hostId });
    },
    fetchHostMetrics: (hostId, since = Date.now() - 24 * 60 * 60 * 1000, maxPoints) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingHostMetrics.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId)
        ? { t: 'list_host_metrics', sinceSeq: since, limit: 20000, maxPoints, corrId }
        : { t: 'list_host_metrics', hostId, sinceSeq: since, limit: 20000, maxPoints, corrId });
    }),
    fetchEmbeddingStatus: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingEmbeddingStatus.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'embedding_status', corrId } : { t: 'embedding_status', hostId, corrId });
    }),
    fetchInferenceSettings: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingInferenceSettings.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'inference_settings', corrId } : { t: 'inference_settings', hostId, corrId });
    }),
    fetchInferenceUsage: (hostId, days, groupBy, signal) => new Promise((resolve, reject) => {
      signal.throwIfAborted();
      const corrId = nextCorr();
      const cleanup = () => {
        pendingInferenceUsage.delete(corrId);
        clearTimeout(timeout);
        signal.removeEventListener('abort', abort);
      };
      const fail = (error: Error) => { cleanup(); reject(error); };
      const abort = () => fail(new Error('Inference usage request cancelled'));
      const timeout = setTimeout(() => fail(new Error('Inference usage request timed out')), 30_000);
      signal.addEventListener('abort', abort, { once: true });
      pendingInferenceUsage.set(corrId, { resolve: (usage) => { cleanup(); resolve(usage); }, reject: fail });
      if (!client.send({ t: 'inference_usage', days, groupBy, corrId, ...(isLocalHost(hostId) ? {} : { hostId }) })) {
        fail(new Error('Not connected to Tandem'));
      }
    }),
    listArtifactRevisions: (sessionId, artifactId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingArtifactRevisions.set(corrId, { resolve, reject });
      const { hostId } = sessionRoute({ id: sessionId });
      client.send(hostId ? { t: 'list_artifact_revisions', artifactId, hostId, corrId } : { t: 'list_artifact_revisions', artifactId, corrId });
    }),
    listArtifacts: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingArtifacts.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'list_artifacts', corrId } : { t: 'list_artifacts', hostId, corrId });
    }),
    clearFleetFocusHost: () => set({ fleetFocusHostId: null }),
    handOffAgent: (sessionId) => {
      get().setModal('spawn');
      set({ spawnHandoffFrom: sessionId });
    },
    toggleInspector: () => set((st) => ({ inspectorOpen: !st.inspectorOpen })),
    toggleThreadAudio: (sessionId) => {
      const agent = get().sessions[sessionId];
      if (!agent) return;
      if (!agent.audioOnTurnEnd) unlockPlayback();
      client.send({ t: 'set_audio_enabled', sessionId, enabled: !agent.audioOnTurnEnd });
    },
    setAudioPosition: (sessionId, seq, positionMs) => client.send({ t: 'set_audio_position', sessionId, seq, positionMs }),
    refreshHostDirs: (hostId) => {
      const corrId = nextCorr();
      pendingDirs.set(corrId, hostId);
      set((st) => {
        const status = st.dirsStatusByHost[hostId];
        // A shown list stays visible (marked refreshing) while the daemon answers.
        const next: DirsStatus = !st.dirsByHost[hostId] ? 'loading' : status === 'cached' || status === 'refreshing' ? status : 'ready';
        return { dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: next } };
      });
      client.send(isLocalHost(hostId) ? { t: 'list_dirs', corrId } : { t: 'list_dirs', hostId, corrId });
    },
    refreshProfiles: (hostId) => {
      const corrId = nextCorr();
      pendingAllProfiles.set(corrId, hostId);
      client.send(isLocalHost(hostId) ? { t: 'list_profiles', all: true, corrId } : { t: 'list_profiles', all: true, hostId, corrId });
    },
    refreshHosts: () => client.send({ t: 'list_hosts' }),
    refreshAgentCatalog: (hostId) => client.send(isLocalHost(hostId) ? { t: 'list_agent_catalog' } : { t: 'list_agent_catalog', hostId }),
    refreshAgents: () => client.send({ t: 'list_agents' }),
    refreshSessions: (hostId) => {
      const targets = get().hosts.filter((host) => (hostId ? host.id === hostId : host.local || host.status === 'connected' || host.status === 'accepted'));
      set({
        resumeLoading: targets.length > 0,
        resumeCatalogByHost: {},
        resumeCatalog: null,
        resumePendingHostIds: Object.fromEntries(targets.map((host) => [host.id, true])),
      });
      for (const host of targets) client.send(isLocalHost(host.id) ? { t: 'list_sessions' } : { t: 'list_sessions', hostId: host.id });
    },
    reloadSessions: (hostId) => client.send(isLocalHost(hostId) ? { t: 'list_sessions' } : { t: 'list_sessions', hostId }),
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
    searchSessions: (query, hostId, { signal, onUpdate } = {}) => {
      const targets = get().hosts.filter((host) => (hostId ? host.id === hostId : host.local || host.status === 'connected' || host.status === 'accepted'));
      const results = new Map<string, SessionSearchResult[]>();
      const pending = new Map(targets.map((host) => [host.id, host.name ?? host.id]));
      const failures: SessionSearchProgress['failures'] = [];
      const progress = (): SessionSearchProgress => ({
        results: targets.flatMap((host) => results.get(host.id) ?? []),
        pendingHosts: [...pending.values()],
        failures: [...failures],
      });
      // Not crypto.randomUUID: it is missing on plain-HTTP origins.
      const searchId = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
      const inFlight = new Map<string, string>(); // host ID → corrId
      const request = (host: FederationHost, textOnly: boolean) => new Promise<boolean>((resolve, reject) => {
        const corrId = nextCorr();
        const remote = isLocalHost(host.id) ? {} : { hostId: host.id };
        inFlight.set(host.id, corrId);
        pendingSessionSearches.set(corrId, {
          resolve: (reply) => {
            inFlight.delete(host.id);
            results.set(host.id, isLocalHost(host.id) ? reply.results : reply.results.map((result) => ({
              ...result,
              session: { ...result.session, hostId: host.id, hostName: host.name ?? host.id },
            })));
            resolve(reply.semanticPending);
          },
          reject: (error) => {
            inFlight.delete(host.id);
            reject(error);
          },
        });
        client.send({ t: 'search_sessions', query, limit: 30, maxHitsPerSession: 3, ...(textOnly ? { textOnly } : {}), searchId, ...remote, corrId });
      });
      const searchHost = async (host: FederationHost) => {
        try {
          // Text matches come first, since matching by meaning can wait on a
          // model. An older host ignores textOnly and answers in full at once.
          if (await request(host, true)) {
            onUpdate?.(progress());
            if (signal?.aborted) return;
            await request(host, false);
          }
        } catch (cause) {
          const error = cause instanceof Error ? cause.message : String(cause);
          console.warn('session search failed', { hostId: host.id, error });
          // A failed second pass still leaves the text matches.
          if (!results.has(host.id)) failures.push({ host: host.name ?? host.id, error });
        }
        pending.delete(host.id);
        onUpdate?.(progress());
      };
      return new Promise((resolve) => {
        signal?.addEventListener('abort', () => {
          for (const [host, corrId] of inFlight) {
            pendingSessionSearches.delete(corrId);
            client.send({ t: 'cancel_search', searchId, ...(isLocalHost(host) ? {} : { hostId: host }), corrId: nextCorr() });
          }
          inFlight.clear();
        }, { once: true });
        void Promise.all(targets.map(searchHost)).then(() => {
          if (!signal?.aborted) resolve(progress());
        });
      });
    },
    resumeSession: (session) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (r) => {
          if (r.sessionId && !r.error) {
            get().refreshAgents();
            set({ focusedId: r.sessionId, modal: 'none', pane: 'chat' });
          }
          resolve(r);
        });
        client.send({
          t: 'resume_session',
          // A Tandem row has two paddlers: its durable Tandem ID and the
          // upstream agent's opaque session ID.  Use the durable ID when it
          // is available so the daemon can recover its saved workspace even
          // if the upstream ID is no longer discoverable.
          externalSessionId: session.source === 'tandem' && session.sessionId
            ? session.sessionId
            : session.externalSessionId,
          source: session.source,
          agent: session.agent,
          cwd: session.cwd || undefined,
          ...(isLocalHost(session.hostId) ? {} : { hostId: session.hostId }),
          corrId,
        });
      }),
    enterTerminal: (sessionId, interrupt = false) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          // The CLI switch is an explicit request to view terminal output. It
          // may emit control_state before its ack, so opt into PTY replay here
          // rather than waiting for a later pane change.
          if (!result.error) replayPtyFor(sessionId);
          resolve(result);
        });
        client.send({ t: 'enter_terminal', sessionId, interrupt, corrId });
      }),
    leaveTerminal: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error && !wantsPty(sessionId)) subscribeAgent(sessionId);
          resolve(result);
        });
        client.send({ t: 'leave_terminal', sessionId, corrId });
      }),
    openShell: (sessionId, cols, rows) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'shell_open', sessionId, cols, rows, corrId });
      }),
    restartShell: (sessionId, cols, rows) => {
      // Clear the exited flag + prior scrollback so the fresh shell starts clean.
      shellHub.reset(sessionId);
      set((st) => {
        const a = st.sessions[sessionId];
        if (!a) return st;
        return { sessions: { ...st.sessions, [sessionId]: { ...a, shellExited: false, shellExitMessage: null } } };
      });
      return new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'shell_open', sessionId, cols, rows, corrId });
      });
    },
    signIn: (sessionId, methodId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // The sign-in replaces the Terminal tab's shell. Clear its scrollback
        // and exit state now: the sign-in's first output (often a URL to open)
        // may stream before the ack.
        shellHub.reset(sessionId);
        set((st) => {
          const a = st.sessions[sessionId];
          if (!a) return st;
          return { sessions: { ...st.sessions, [sessionId]: { ...a, shellExited: false, shellExitMessage: null } } };
        });
        pendingAcks.set(corrId, (result) => {
          if (!result.error && get().focusedId === sessionId) get().setPane('shell');
          resolve(result);
        });
        // The Terminal tab resizes the pty to its fitted size on mount.
        client.send({ t: 'auth_terminal', sessionId, methodId, cols: 100, rows: 30, corrId });
      }),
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
        const where = spec.workspace.kind === 'worktree' ? spec.workspace.repo : spec.workspace.cwd;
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
        client.send({ t: 'system_notification_action', notificationId, action, corrId });
      }),
    updateAttention: (notificationId, update) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'attention_update', notificationId, ...update, corrId });
      }),
    listAgentDistributions: (hostId) => new Promise<AgentDistributions>((resolve,reject) => {
      const corrId=nextCorr(); pendingAgentDistributions.set(corrId,{resolve,reject});
      client.send(isLocalHost(hostId) ? {t:'list_agent_distributions',corrId} : {t:'list_agent_distributions',hostId,corrId});
    }),
    installAgentDistribution: (agent,version,hostId) => new Promise<void>((resolve,reject) => {
      const corrId=nextCorr();pendingAcks.set(corrId,(result)=>result.error?reject(new Error(result.error)):resolve());
      client.send(isLocalHost(hostId) ? {t:'install_agent_distribution',agent,version,corrId} : {t:'install_agent_distribution',agent,version,hostId,corrId});
    }),
    setAcpForkRebaseProfile: (profile, hostId) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      client.send(isLocalHost(hostId) ? { t: 'set_acp_fork_rebase_profile', profile, corrId } : { t: 'set_acp_fork_rebase_profile', profile, hostId, corrId });
    }),
    listMcpServers: () => new Promise<McpServerStatus[]>((resolve, reject) => {
      const corrId = nextCorr();
      pendingMcpServers.set(corrId, { resolve, reject });
      client.send({ t: 'list_mcp_servers', corrId });
    }),
    authorizeMcpServer: (key) => {
      // The sign-in URL needs a daemon round trip (OAuth discovery, client
      // registration). Opening the tab first, inside the user's click, keeps
      // popup blockers from swallowing it; it is pointed at the URL once known.
      const tab = window.open('', '_blank');
      if (!tab) return Promise.reject(new Error('The browser blocked the sign-in tab. Allow pop-ups for Tandem and try again.'));
      // The tab hosts a third-party sign-in page; cut its handle back to Tandem.
      tab.opener = null;
      tab.document.title = 'Signing in…';
      tab.document.body.textContent = 'Contacting the MCP server…';
      return new Promise<void>((resolve, reject) => {
        const corrId = nextCorr();
        pendingMcpAuth.set(corrId, {
          resolve: (url) => {
            tab.location.href = url;
            resolve();
          },
          reject: (error) => {
            tab.close();
            reject(error);
          },
        });
        client.send({ t: 'begin_mcp_auth', id: key, origin: window.location.origin, corrId });
      });
    },
    signOutMcpServer: (key) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      client.send({ t: 'sign_out_mcp_server', id: key, corrId });
    }),
    recheckMcpServer: (key) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      client.send({ t: 'recheck_mcp_server', id: key, corrId });
    }),
    getSpawnOptions: (agent, cwd, harness, hostId) =>
      new Promise<SpawnOptions>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSpawnOptions.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId)
          ? { t: 'get_spawn_options', agent, harness, cwd, corrId }
          : { t: 'get_spawn_options', agent, harness, cwd, hostId, corrId });
      }),
    listGitRefs: (repo, hostId) =>
      new Promise<GitRefInfo[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingGitRefs.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId)
          ? { t: 'list_git_refs', repo, corrId }
          : { t: 'list_git_refs', repo, hostId, corrId });
      }),
    listWorkspaceEntries: (sessionId, path) =>
      new Promise<WorkspaceEntry[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingWorkspaceEntries.set(corrId, { resolve, reject });
        client.send({ t: 'list_workspace_entries', sessionId, path, corrId });
      }),
    listPaddlerEntries: (hostId, slug, path) =>
      new Promise<WorkspaceEntry[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingWorkspaceEntries.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId)
          ? { t: 'list_workspace_entries', paddler: slug, path, corrId }
          : { t: 'list_workspace_entries', paddler: slug, hostId, path, corrId });
      }),
    captureSnapshot: (sessionId, name) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        client.send({ t: 'capture_snapshot', sessionId, browserId: viewedBrowser(sessionId), name, corrId });
      }),
    listSnapshots: (hostId) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId) ? { t: 'list_snapshots', corrId } : { t: 'list_snapshots', hostId, corrId });
      }),
    deleteSnapshot: (id) =>
      new Promise<BrowserSnapshot[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSnapshots.set(corrId, { resolve, reject });
        client.send({ t: 'delete_snapshot', id, corrId });
      }),
    listProfiles: (project, hostId) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId) ? { t: 'list_profiles', project, corrId } : { t: 'list_profiles', project, hostId, corrId });
      }),
    listNewRepoSessionTargets: (hostId) =>
      new Promise<NewRepoSessionTargets>((resolve, reject) => {
        if (get().conn !== 'connected') {
          reject(new Error('Disconnected from Tandem'));
          return;
        }
        const corrId = nextCorr();
        pendingNewRepoSessionTargets.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId) ? { t: 'new_repo_session_targets', corrId } : { t: 'new_repo_session_targets', hostId, corrId });
      }),
    renameProfile: (id, name, project) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        client.send({ t: 'rename_profile', id, name, project, corrId });
      }),
    renameAgent: (sessionId, name) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        client.send({ t: 'rename_agent', sessionId, name, corrId });
      }),
    resolveNameSuggestion: (sessionId, accept) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        client.send({ t: 'resolve_name_suggestion', sessionId, accept, corrId });
      }),
    generateAgentName: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        client.send({ t: 'generate_agent_name', sessionId, corrId });
      }),
    // The daemon broadcasts the renamed host list to every browser.
    renameHost: (hostId, name) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'rename_host', hostId, name, corrId });
      }),
    deleteProfile: (id, project) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        client.send({ t: 'delete_profile', id, project, corrId });
      }),
    forgetProfile: (id, project, hostId) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        client.send(isLocalHost(hostId) ? { t: 'forget_profile', id, project, corrId } : { t: 'forget_profile', id, project, hostId, corrId });
      }),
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
        client.send({ t: 'remove_queued_prompt', sessionId, promptId, corrId });
      }),
    clearPromptQueue: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'clear_prompt_queue', sessionId, corrId });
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
        client.send({ t: 'set_rate_limit_auto_continue', sessionId, enabled, message, corrId });
      }),
    interruptAndClearQueue: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'interrupt_and_clear_queue', sessionId, corrId });
      }),
    // Annotations are daemon-authoritative: these actions only send the WS
    // message and resolve the ack. Local `annotations` state updates only via
    // the `annotations` broadcast (and `snapshot` hydration) above.
    addAnnotation: (sessionId, anchor, comment) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'add_annotation', sessionId, seq: anchor.seq, role: anchor.role, quote: anchor.quote, comment, corrId });
      }),
    updateAnnotation: (sessionId, id, comment) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'update_annotation', sessionId, id, comment, corrId });
      }),
    removeAnnotation: (sessionId, id) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'delete_annotation', sessionId, id, corrId });
      }),
    clearAnnotations: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'clear_annotations', sessionId, corrId });
      }),
    setDraft: (sessionId, text) => set((st) => ({ drafts: { ...st.drafts, [sessionId]: text } })),
    interrupt: (sessionId) => client.send({ t: 'interrupt', sessionId }),
    subagentSendToParent: (sessionId, text) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send(text ? { t: 'subagent_send_to_parent', sessionId, text, corrId } : { t: 'subagent_send_to_parent', sessionId, corrId });
      }),
    respondElicitation: (sessionId, reqId, action, content) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'elicitation_response', sessionId, reqId, action, content, corrId });
      }),
    respond: (sessionId, reqId, optionId) => {
      // Optimistically drop the approval so the rail feels instant; the daemon
      // confirms via a status/event stream.
      set((st) => {
        const a = st.sessions[sessionId];
        if (!a) return st;
        return { sessions: { ...st.sessions, [sessionId]: { ...a, pendingApprovals: a.pendingApprovals.filter((p) => p.reqId !== reqId) } } };
      });
      return new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'permission_response', sessionId, reqId, optionId, corrId });
      });
    },
    setMode: (sessionId, modeId) => client.send({ t: 'set_mode', sessionId, modeId }),
    setConfigOption: (sessionId, configId, value) => client.send({ t: 'set_config_option', sessionId, configId, value }),
    getClosePreview: (sessionId) =>
      new Promise<ClosePreview>((resolve, reject) => {
        const corrId = nextCorr();
        pendingClosePreviews.set(corrId, { resolve, reject });
        client.send({ t: 'get_close_preview', sessionId, corrId });
      }),
    getDiff: (sessionId) =>
      new Promise<WorkspaceDiff>((resolve, reject) => {
        const corrId = nextCorr();
        pendingDiffs.set(corrId, { resolve, reject });
        client.send({ t: 'get_diff', sessionId, corrId });
      }),
    closeAgent: (sessionId, force, deleteWorktree, deinitSubmodules) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'close_agent', sessionId, force, deleteWorktree, deinitSubmodules, corrId });
      }),
    listCleanup: (idleHours, hostId) => new Promise<CleanupReport>((resolve, reject) => {
      const corrId = nextCorr();
      pendingCleanupLists.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'list_cleanup', idleHours, corrId } : { t: 'list_cleanup', idleHours, hostId, corrId });
    }),
    cleanupDiskUsage: (path, hostId) => new Promise<CleanupDiskUsage>((resolve, reject) => {
      const corrId = nextCorr();
      pendingCleanupDiskUsage.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'cleanup_disk_usage', path, corrId } : { t: 'cleanup_disk_usage', path, hostId, corrId });
    }),
    cleanupAction: (action, target, acceptLoss, hostId) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, resolve);
      const msg = { t: 'cleanup_action' as const, action, ...target, ...(acceptLoss ? { acceptLoss } : {}), corrId };
      client.send(isLocalHost(hostId) ? msg : { ...msg, hostId });
    }),
    reportClientDiag: sendClientDiag,
    send: (m) => client.send(m),
    fetchAgentLinks: (sessionId) => {
      const route = routeFor(sessionId);
      client.send({ t: 'list_agent_links', ...route });
    },
    setAgentLink: (sessionId, link) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'set_agent_link', ...routeFor(sessionId), link, corrId });
      }),
    deleteAgentLink: (sessionId, from, scope) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: scope === 'session' ? 'delete_session_link' : 'delete_agent_link', ...routeFor(sessionId), from, corrId });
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
        client.send({ t: 'set_agent_listed', ...routeFor(sessionId), listed, corrId });
      }),
    findMessageSession: (hostId, id, direction) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'find_message_session', id, direction, ...(isLocalHost(hostId) ? {} : { hostId }), corrId });
      }),
    requestSessionLineage: (sessionId, signal) =>
      requestAdmin<SessionLineage>('Lineage', { t: 'session_lineage', ...routeFor(sessionId) }, signal),
    requestStartedSessions: (from, hostId, signal) =>
      requestAdmin<StartedSession[]>('Started sessions', { t: 'sessions_started_by', from, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    refreshMessagingState: (hostId) => client.send(isLocalHost(hostId) ? { t: 'get_messaging_state' } : { t: 'get_messaging_state', hostId }),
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
        client.send(isLocalHost(host.id)
          ? { t: 'set_messaging_paused', paused, corrId }
          : { t: 'set_messaging_paused', paused, hostId: host.id, corrId });
      })));
      return results.find((result) => result.error) ?? {};
    },
    refreshPaddlers: (hostId) => {
      const host = hostId || LOCAL_HOST_ID;
      const corrId = nextCorr();
      pendingPaddlerLists.set(corrId, host);
      client.send(isLocalHost(host) ? { t: 'list_paddlers', corrId } : { t: 'list_paddlers', hostId: host, corrId });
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
      client.send(isLocalHost(hostId) ? { t: 'paddler_files', slug, corrId } : { t: 'paddler_files', slug, hostId, corrId });
    }),
    updatePaddlerFiles: (slug, files, hostId) => sendPaddlerCommand({ t: 'paddler_update', slug, ...files }, hostId),
    updatePaddlerSettings: (slug, settings, hostId) => sendPaddlerCommand({ t: 'paddler_settings', slug, settings }, hostId),
    getPaddlerHistory: (slug, hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingPaddlerHistory.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'paddler_history', slug, corrId } : { t: 'paddler_history', slug, hostId, corrId });
    }),
    getPaddlerDetails: (slug, hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingPaddlerDetails.set(corrId, { resolve, reject });
      client.send(isLocalHost(hostId) ? { t: 'paddler_details', slug, corrId } : { t: 'paddler_details', slug, hostId, corrId });
    }),
    requestTelegramAdmin: (slug, action, hostId, signal) =>
      requestAdmin<TelegramAdminResult>('Telegram', { t: 'telegram_admin', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    requestPeopleAdmin: (slug, action, hostId, signal) =>
      requestAdmin<PersonInfo[]>('People', { t: 'people_admin', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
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
    requestDashboardAccess: (slug, action, hostId, signal) =>
      requestAdmin<DashboardAccess>('Dashboard access', { t: 'dashboard_access', slug, ...action, ...(isLocalHost(hostId) ? {} : { hostId }) }, signal),
    getPaddlerCollections: (slug, collection, cursor) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingCollections.set(corrId, { resolve, reject });
      client.send({ t: 'list_collections', slug, ...(collection ? { collection } : {}), ...(cursor ? { cursor } : {}), corrId });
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
      if (!client.send({ t: 'dashboard_spawn', ...request, corrId })) {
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
      client.send({ t: 'list_orchestration', ...(remote ? { hostId } : {}), corrId });
    },
    resolveTrigger: (id, approve, spec, hostId) => sendOrchestrationCommand({ t: 'trigger_resolve', id, approve, ...(approve && spec ? { spec } : {}) }, hostId),
    actOnTrigger: (id, action, hostId) => sendOrchestrationCommand({ t: 'trigger_action', id, action }, hostId),
    cancelTimer: (id, hostId) => sendOrchestrationCommand({ t: 'timer_cancel', id }, hostId),
    cancelIntent: (id, hostId) => sendOrchestrationCommand({ t: 'intent_cancel', id }, hostId),
    reconcileQuickSends: () => {
      const byHost = new Map<string, string[]>();
      for (const record of get().quickSends) {
        if (record.status === 'delivered' || record.status === 'sending') continue;
        // Keys are "<hostId>/<slug>" and slugs have no slash.
        const hostId = record.key.slice(0, record.key.lastIndexOf('/'));
        byHost.set(hostId, [...(byHost.get(hostId) ?? []), record.id]);
      }
      for (const [hostId, ids] of byHost) {
        client.send({ t: 'quick_send_states', ids, ...(isLocalHost(hostId) ? {} : { hostId }), corrId: nextCorr() });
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
        else client.send({ t: 'quick_send_used', target: target.key });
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
          client.send(command);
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
      client.send(command);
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
      client.send({ t: 'quick_send_used', target: target.key });
      return {};
    },
    setQuickSendDefault: (key) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, resolve);
      client.send({ t: 'set_quick_send_default', target: key, corrId });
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
    browserControl: (sessionId, action) => client.send({ t: 'browser_control', sessionId, browserId: viewedBrowser(sessionId), action }),
    restartBrowser: (sessionId, snapshotId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'restart_browser', sessionId, browserId: viewedBrowser(sessionId), snapshotId, corrId });
      }),
    restartHarness: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        client.send({ t: 'restart_harness', sessionId, corrId });
      }),
    forkSession: (sessionId, at) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          // An edit whose replacement prompt was rejected still created the
          // fork, so focus whatever session the ack names.
          if (result.sessionId && result.sessionId !== sessionId) {
            get().refreshAgents();
            set({ focusedId: result.sessionId, pane: 'chat' });
          }
          resolve(result);
        });
        client.send({
          t: 'fork_session',
          sessionId,
          ...(at ? { seq: at.seq } : {}),
          ...(at?.edit ? { edit: true, blocks: at.edit } : {}),
          corrId,
        });
      }),
    browserInput: (sessionId, event) => {
      const surface = get().sessions[sessionId]?.browserSurface;
      client.send({ t: 'browser_input', sessionId, browserId: viewedBrowser(sessionId), event: surface ? { ...event, surface } : event });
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
        if ('closePage' in action) client.send({ t: 'browser_close_page', sessionId, browserId, event: { targetId: action.closePage }, corrId });
        else client.send({ t: 'browser_new_page', sessionId, browserId, corrId });
      } else {
        client.send({ t: action ? 'browser_select_page' : 'browser_pages', sessionId, browserId, ...(action ? { event: { targetId: action } } : {}), corrId });
      }
    }),
    browserNavigate: (sessionId, event) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Browser navigation timed out' }); }, 20000);
      pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
      client.send({ t: 'browser_input', sessionId, browserId: viewedBrowser(sessionId), event, corrId });
    }),
    toggleWheel: (sessionId) => {
      const a = get().sessions[sessionId];
      if (!a || !a.browserActive) return;
      get().setBrowserControl(sessionId, a.browserViewId, a.browserOwner === 'user' ? 'release' : 'grab');
    },
    setBrowserControl: (sessionId, browserId, action) => {
      client.send({ t: 'browser_control', sessionId, browserId, action });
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
      client.send({ t: 'browser_view', sessionId, browserId });
    },
    setBrowserSurface: (sessionId, surface) => {
      const a = get().sessions[sessionId];
      if (!a || a.browserSurface === surface) return;
      browserHub.forget(sessionId);
      set((st) => ({ sessions: { ...st.sessions, [sessionId]: { ...st.sessions[sessionId], browserSurface: surface } } }));
      client.send({ t: 'browser_view', sessionId, browserId: a.browserViewId, ...(surface ? { surface } : {}) });
    },
    closeBrowserInstance: (sessionId, browserId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'close_browser_instance', sessionId, browserId, corrId });
      }),
    dismissTakeover: (sessionId, reqId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'dismiss_takeover', sessionId, reqId, corrId });
      }),
    resolveSecret: (sessionId, reqId, approve, secret) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Longer than the daemon's own limit for a remote host.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Tandem did not answer in time. If the card is still there, try again.' }); }, 130000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        if (!client.send({ t: 'resolve_secret', sessionId, reqId, action: approve ? 'approve' : 'deny', ...(approve && secret ? { secret } : {}), corrId })) {
          clearTimeout(timer);
          pendingAcks.delete(corrId);
          resolve({ error: 'Not connected to Tandem. Try again once it reconnects.' });
        }
      }),
    answerBrowserDialog: (sessionId, browserId, targetId, accept, promptText) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'browser_dialog', sessionId, browserId, action: accept ? 'accept' : 'dismiss', event: { targetId, text: promptText }, corrId });
      }),
    setBrowserWindow: (sessionId, browserId, window) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Switching relaunches the browser and reopens its pages.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Moving the browser timed out' }); }, 60000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        client.send({ t: 'set_browser_window', sessionId, browserId, window, corrId });
      }),
    setBrowserGrant: (sessionId, profileId, enabled) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        client.send({ t: 'set_browser_grant', sessionId, snapshotId: profileId, enabled, corrId });
      }),
    resolveBrowserInstance: (sessionId, requestId, approve, savedProfileId, always) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        // Approval launches the browser before the daemon acknowledges.
        const timer = setTimeout(() => { pendingAcks.delete(corrId); resolve({ error: 'Opening the browser timed out' }); }, 60000);
        pendingAcks.set(corrId, (result) => { clearTimeout(timer); resolve(result); });
        client.send({ t: 'resolve_browser_instance', sessionId, id: requestId, action: approve ? 'approve' : 'deny', ...(savedProfileId ? { snapshotId: savedProfileId } : {}), ...(approve && always ? { always: true } : {}), corrId });
      }),
    nav: (dir) => {
      const previous = get().focusedId;
      const previousHadPty = previous ? wantsPty(previous) : false;
      set((st) => {
        // Walk the rail as drawn: parents before their children, folded
        // children skipped. A focused child folded out of view steps from
        // its nearest visible ancestor (back onto it, or past it).
        const visible = railVisibleOrder(st);
        if (visible.length === 0) return st;
        let at: string | undefined = st.focusedId ?? undefined;
        const seen = new Set<string>();
        while (at && !visible.includes(at) && !seen.has(at)) {
          seen.add(at);
          at = st.sessions[at]?.parentId;
        }
        const i = at ? visible.indexOf(at) : -1;
        const hidden = i >= 0 && at !== st.focusedId;
        const step = hidden && dir < 0 ? 0 : dir;
        const next = visible[(i + step + visible.length) % visible.length];
        return { focusedId: next };
      });
      const next = get().focusedId;
      if (next) acknowledgeViewedTurn(next);
      if (previous && previous !== next && previousHadPty) subscribeAgent(previous);
      if (next && wantsPty(next)) replayPtyFor(next);
      syncAudioFocus();
    },
  };
});

// Some focus changes are part of higher-level actions (spawn, resume, and
// keyboard navigation) rather than `focus()`. Subscribe once at the store
// boundary so persistence cannot depend on which action made the mutation.
// Do the same for drafts: every keystroke reaches localStorage synchronously,
// before a refresh or daemon restart can discard the browser state.
useStore.subscribe((state, previous) => {
  // Focusing a real session by any route leaves the in-progress spawn view.
  if (state.focusedId && state.focusedSpawnId && state.focusedId !== previous.focusedId) {
    useStore.setState({ focusedSpawnId: null });
  }
  if (state.focusedId !== previous.focusedId) saveFocusedSession(state.focusedId);
  if (state.drafts !== previous.drafts) saveDrafts(state.drafts);
});

// Derived selector: rail order with blocked/error floated to the top.
export function rankedOrder(st: StoreState): string[] {
  return rankSessions(st.sessions, st.order);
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

// Command routing for a rail agent: its owning host (omitted when local) and
// host-local session ID, from the store's session when known.
function routeFor(sessionId: string): { hostId?: string; sessionId: string } {
  const agent = useStore.getState().sessions[sessionId];
  return sessionRoute({ id: sessionId, hostId: agent?.hostId });
}

function shell(id: string): SessionView {
  return {
    id,
    name: id,
    workspace: { kind: 'worktree', repo: '', repoPath: '', branch: '', cwd: '' },
    status: 'idle',
    events: [],
    lastSeq: 0,
    pendingApprovals: [],
    turnNotifications: [],
    readSeq: 0,
    hasPty: false,
    shellExited: false,
    shellExitMessage: null,
    historyLoaded: false,
    historyPartial: false,
    browserActive: false,
    browserOwner: 'agent',
    browserTakeoverHeld: false,
    browserAnyActive: false,
    browserInstances: DEFAULT_BROWSER_INSTANCES,
    browserStates: {},
    browserViewId: DEFAULT_BROWSER_ID,
    browserInstanceRequests: [],
    browserGrants: [],
    takeovers: [],
    secretRequests: [],
    sessionConfig: null,
    usage: null,
    waitingOn: [],
    openAsks: 0,
    commands: [],
    imagePromptSupport: null,
    asideSupport: null,
    steeringSupport: null,
    queuedPrompts: [],
    controlMode: 'transcript',
    adapter: 'acp',
    canHandoff: false,
    audioOnTurnEnd: false,
    audioState: 'idle',
    audioError: null,
    audioSeq: null,
    audioReadySeqs: [],
    audioDurations: {},
    audioReadyRevision: 0,
    audioPosition: null,
  };
}

function userIsLooking(): boolean {
  return typeof document === 'undefined' || (document.visibilityState === 'visible' && document.hasFocus());
}

function acknowledgeViewedTurn(sessionId: string): void {
  const agent = useStore.getState().sessions[sessionId];
  if (!agent) return;
  // A queued turn can already be running when an earlier turn's card is
  // opened. Send that card's marker without marking the new turn read.
  const seq = agent.status === 'working' ? agent.turnNotifications[0]?.seq : agent.lastSeq;
  if (seq != null) markSessionRead(sessionId, seq);
}

// Publishes "seen through seq" to the daemon, which relays it in agent
// summaries to every other UI and federation parent. Skips no-op sends.
function markSessionRead(sessionId: string, seq: number): void {
  const agent = useStore.getState().sessions[sessionId];
  if (agent?.parentId || seq < 1 || (agent && seq <= agent.readSeq)) return;
  useStore.setState((st) => {
    const a = st.sessions[sessionId];
    if (!a || seq <= a.readSeq) return st;
    return { sessions: { ...st.sessions, [sessionId]: { ...a, readSeq: seq, turnNotifications: a.turnNotifications.filter((n) => n.seq > seq) } } };
  });
  client.send({ t: 'mark_session_read', sessionId, seq });
}

function mergeSummary(prev: SessionView | undefined, s: SessionSummary): SessionView {
  const base = prev ?? shell(s.id);
  const readSeq = Math.max(base.readSeq, s.readSeq ?? 0);
  // A turn acknowledged in another UI (another browser, or a federation
  // child/parent) is no longer unread here either.
  const turnNotifications = s.parentId
    ? []
    : readSeq > base.readSeq ? base.turnNotifications.filter((n) => n.seq > readSeq) : base.turnNotifications;
  return { ...base, name: s.name, agent: s.agent, hostId: s.hostId, hostName: s.hostName, profile: s.profile, workspace: s.workspace, status: s.status, controlMode: s.controlMode, adapter: s.adapter, canHandoff: s.canHandoff, waitingOn: s.waitingOn ?? [], openAsks: s.openAsks ?? 0, unlisted: s.unlisted, linkedFrom: s.linkedFrom, parentId: s.parentId, subagent: s.subagent, build: s.build, readSeq, turnNotifications };
}

// Fold status/permission side effects of an event into the view (mirrors the
// daemon's session-side handling so the rail stays correct between snapshots).
// The daemon stamps usage events with the moment the reported totals last
// changed and persists that with the event, so age survives reconnects, page
// loads, and other browsers. Pre-updatedAt events fall back to arrival time.
function usageUpdatedAt(event: Extract<WireEvent, { kind: 'usage' }>): number {
  return typeof event.updatedAt === 'number' && event.updatedAt > 0 ? event.updatedAt : Date.now();
}

function usageView(event: Extract<WireEvent, { kind: 'usage' }>): NonNullable<SessionView['usage']> {
  return {
    used: event.used,
    size: event.size,
    cost: event.cost,
    subscription: event.subscription === true,
    markers: event.markers ?? [],
    updatedAt: usageUpdatedAt(event),
  };
}

// Takeover, browser, and secret requests do not imply a status: the daemon sends
// 'blocked' itself when the request interrupts running work, and an idle session
// that raised one from a background job stays idle.
function applyEventToView(v: SessionView, event: WireEvent): void {
  if (event.kind === 'status') v.status = event.status;
  if (event.kind === 'permission_request' || event.kind === 'elicitation_request') {
    v.status = 'blocked';
    if (!v.pendingApprovals.some((p) => p.reqId === event.reqId)) {
      const { reqId, toolCallId, title, options } = event;
      const elicitation = event.kind === 'elicitation_request' ? event.elicitation : undefined;
      const source = event.kind === 'permission_request' ? event.source : undefined;
      v.pendingApprovals = [...v.pendingApprovals, { reqId, toolCallId, title, options, elicitation, source }];
    }
  }
  if ((event.kind === 'permission_resolved' || event.kind === 'elicitation_resolved') && v.pendingApprovals.some((p) => p.reqId === event.reqId)) {
    v.pendingApprovals = v.pendingApprovals.filter((p) => p.reqId !== event.reqId);
  }
  if (event.kind === 'error') v.status = 'error';
  if (event.kind === 'takeover_request') {
    const browserID = event.browserId ?? DEFAULT_BROWSER_ID;
    // A replayed/live request for a browser the user has already acknowledged
    // must stay hidden until handing control back resolves it at the daemon.
    if (!v.browserStates[browserID]?.takeoverHeld && !v.takeovers.some((t) => t.reqId === event.reqId)) {
      v.takeovers = [...v.takeovers, { reqId: event.reqId, reason: event.reason, browserId: event.browserId }];
    }
  }
  if (event.kind === 'browser_instances') Object.assign(v, browserInstancesPatch(v, event.instances));
  if (event.kind === 'browser_instance_request') {
    if (!v.browserInstanceRequests.some((r) => r.requestId === event.requestId)) {
      v.browserInstanceRequests = [...v.browserInstanceRequests, { requestId: event.requestId, source: event.source, reason: event.reason, name: event.name, window: event.window }];
    }
  }
  if (event.kind === 'browser_instance_grants') v.browserGrants = event.grants ?? [];
  if (event.kind === 'browser_instance_resolved') v.browserInstanceRequests = v.browserInstanceRequests.filter((r) => r.requestId !== event.requestId);
  if (event.kind === 'takeover_resolved') {
    v.takeovers = v.takeovers.filter((t) => t.reqId !== event.reqId);
  }
  if (event.kind === 'secret_request') {
    if (!(v.secretRequests ?? []).some((s) => s.requestId === event.requestId)) v.secretRequests = [...(v.secretRequests ?? []), secretRequestFromEvent(event)];
  }
  if (event.kind === 'secret_resolved') v.secretRequests = (v.secretRequests ?? []).filter((s) => s.requestId !== event.requestId);
  if (event.kind === 'session_config') v.sessionConfig = { modes: event.modes, configOptions: event.configOptions };
  if (event.kind === 'available_commands') v.commands = event.commands;
  if (event.kind === 'prompt_capabilities') v.imagePromptSupport = event.image;
  if (event.kind === 'aside_capabilities') v.asideSupport = event.fork;
  if (event.kind === 'steering_capabilities') v.steeringSupport = event.supported;
  if (event.kind === 'usage') v.usage = usageView(event);
  if (event.kind === 'control_state') v.controlMode = event.mode;
  if (event.kind === 'audio_preference') {
    v.audioOnTurnEnd = event.enabled;
    if (!event.enabled) { v.audioState = 'idle'; v.audioError = null; v.audioSeq = null; }
  }
  if (event.kind === 'audio_state') {
    v.audioState = event.state;
    v.audioError = event.state === 'error' ? event.message ?? 'Speech rendering failed' : null;
    v.audioSeq = event.seq;
  }
  if (event.kind === 'prompt_queued' && !v.queuedPrompts.some((prompt) => prompt.id === event.promptId)) {
    v.queuedPrompts = [...v.queuedPrompts, { id: event.promptId, blocks: event.blocks, queuedAt: event.queuedAt, ...(event.event ? { event: event.event } : {}) }];
  }
  if (event.kind === 'prompt_started' || event.kind === 'prompt_removed') {
    v.queuedPrompts = v.queuedPrompts.filter((prompt) => prompt.id !== event.promptId);
  }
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
function browserInstancesPatch(v: SessionView, instances: BrowserInstance[]): Partial<SessionView> {
  const list = instances.length > 0 ? instances : DEFAULT_BROWSER_INSTANCES;
  const ids = new Set(list.map((instance) => instance.id));
  const browserStates = Object.fromEntries(Object.entries(v.browserStates).filter(([id]) => ids.has(id)));
  const browserViewId = ids.has(v.browserViewId) ? v.browserViewId : DEFAULT_BROWSER_ID;
  const { browserActive, browserOwner, browserTakeoverHeld, browserAnyActive } = projectBrowserView({ ...v, browserStates, browserViewId });
  return { browserInstances: list, browserStates, browserViewId, browserActive, browserOwner, browserTakeoverHeld, browserAnyActive };
}

// Reconcile after both live updates and reconnect snapshots. Old identical chat
// messages and pre-existing queue entries cannot confirm a new attempt.
useStore.subscribe((state) => {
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
});
