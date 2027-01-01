import { type AudioPosition, getListeningAgentId, getState as getEngineState, setPlaylist as setEnginePlaylist, unlockPlayback } from '../audio/engine';
import { ptyHub } from '../terminal/ptyHub';
import { shellHub } from '../terminal/shellHub';
import { browserHub } from '../terminal/browserHub';
import { findAgentByAddress } from '../messaging';
import { parseSessionRoute, sessionUrl } from '../sessionLinks';
import type {
  SessionStatus,
  SessionSummary,
  SummaryWorkspace,
  SubagentInfo,
  SessionBuild,
  AgentLinkPeer,
  AgentWaitingOn,
  Annotation,
  Approval,
  BrowserInputEvent,
  BrowserInstance,
  BrowserInstanceGrant,
  Channel,
  SessionConfigOption,
  SessionModeState,
  SlashCommand,
  PromptBlock,
  QueuedPrompt,
  SessionEvent,
  ContextMarker,
  ElicitationAction,
  ElicitationContent,
} from '../wire';
import type { StoreApi } from 'zustand';
import type { StoreState } from '../store';
import type { StoreContext, MessageHandlers, AckResult } from './shared';
import { type Takeover, type BrowserInstanceRequest, type BrowserInstanceState, DEFAULT_BROWSER_ID, DEFAULT_BROWSER_INSTANCES, type SecretRequest, secretRequestFromEvent, browserInstancesPatch } from './browser';
import type { NotifSeverity, TurnNotification } from './attention';

// The focus/bandwidth rules: browser frames stream only for the focused Browser
// pane, and raw PTY / worktree-shell scrollback streams only for the focused
// CLI or Terminal view. In particular, a page load must not replay every
// agent's terminal history before the user asks to see it.
const BASE_CHANNELS: Channel[] = ['transcript', 'terminals', 'status'];

// Chat = the agent conversation (ACP transcript or the agent's resumable CLI,
// toggled by the selected Chat tab's ACP/CLI switch). Shell = the user's escape-hatch shell
// in the agent's worktree (the Terminal tab).
export type PaneId = 'chat' | 'shell' | 'diff' | 'browser';
export const PANES: PaneId[] = ['chat', 'shell', 'diff', 'browser'];

export type ThreadAudioState = 'idle' | 'rendering' | 'ready' | 'error';

// Why a session's build is outdated and how it moves onto the current one.
export function buildExplanation(build: SessionBuild): string {
  const current = build.current || 'the current build';
  const move = build.updatesOnWake
    ? `It moves to ${current} by itself when its harness next starts; restart the harness to move now.`
    : `Restart the harness to move it to ${current} (this interrupts a running turn).`;
  const install = build.currentInstalled ? '' : ' That build is not installed yet, so moving to it builds or installs it first.';
  return `Running ${build.pinned}; new sessions get ${current}. ${move}${install}`;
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
  workspace: SummaryWorkspace;
  status: SessionStatus;
  events: { seq: number; ts?: number; event: SessionEvent }[]; // transcript/terminals channel, seq-ordered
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
  browserSurface?: BrowserInputEvent['surface'];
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

export interface LinkPulse { from: string; to: string; at: number }
const MAX_LINK_PULSES = 20;
// An inbound message counts as live only when it was sent moments ago; older
// ones are history replayed on (re)subscribe.
const LINK_PULSE_LIVE_MS = 10_000;
function linkPulse(st: Pick<StoreState, 'sessions' | 'hosts'>, to: string, event: SessionEvent): LinkPulse | null {
  if (event.kind !== 'agent_message' || event.direction !== 'in') return null;
  const now = Date.now();
  if (!(now - Date.parse(event.envelope.sentAt) < LINK_PULSE_LIVE_MS)) return null;
  const from = findAgentByAddress(st.sessions, st.hosts, event.envelope.from);
  return from ? { from: from.id, to, at: now } : null;
}

export function rankSessions(sessions: Record<string, SessionView>, order: string[]): string[] {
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

export function loadSubagentFolds(): Record<string, boolean> {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(SUBAGENT_FOLDS_KEY) ?? '{}');
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    return Object.fromEntries(Object.entries(parsed).filter((entry): entry is [string, boolean] => typeof entry[1] === 'boolean'));
  } catch {
    return {};
  }
}

const FOCUSED_SESSION_STORAGE_KEY = 'tandem.focusedSession';
const LEGACY_FOCUSED_AGENT_STORAGE_KEY = 'tandem.focusedAgent';
export const initialFocusedSession = (): string | null => {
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
export const saveFocusedSession = (sessionId: string | null): void => {
	try {
		if (sessionId) localStorage.setItem(FOCUSED_SESSION_STORAGE_KEY, sessionId);
		else localStorage.removeItem(FOCUSED_SESSION_STORAGE_KEY);
  } catch {
    // Focusing still works when browser storage is unavailable.
  }
};

const SESSION_PANES_STORAGE_KEY = 'tandem.sessionPanes';
const LEGACY_AGENT_PANES_STORAGE_KEY = 'tandem.agentPanes';
export const initialSessionPanes = (): Record<string, PaneId> => {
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

// Background sessions subscribe with a state-only snapshot (stateSnapshot), so
// a page load on a slow link (e.g. a phone on a tailnet) downloads only the
// viewed session's transcript. Hosts predating stateSnapshot fall back to a
// light snapshot of this many recent transcript events.
const LIGHT_TRANSCRIPT_TAIL = 30;

// Derived selector: rail order with blocked/error floated to the top.
export function rankedOrder(st: StoreState): string[] {
  return rankSessions(st.sessions, st.order);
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

export function userIsLooking(): boolean {
  return typeof document === 'undefined' || (document.visibilityState === 'visible' && document.hasFocus());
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
function usageUpdatedAt(event: Extract<SessionEvent, { kind: 'usage' }>): number {
  return typeof event.updatedAt === 'number' && event.updatedAt > 0 ? event.updatedAt : Date.now();
}

function usageView(event: Extract<SessionEvent, { kind: 'usage' }>): NonNullable<SessionView['usage']> {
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
function applyEventToView(v: SessionView, event: SessionEvent): void {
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
      v.browserInstanceRequests = [...v.browserInstanceRequests, { requestId: event.requestId, source: event.source, reason: event.reason, name: event.name, window: event.window || undefined }];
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

export interface SessionStore {
  sessions: Record<string, SessionView>;
  order: string[];
  // The daemon has sent its session list since this page loaded.
  agentsListed: boolean;
  focusedId: string | null;
  // The selected pane belongs to an agent/session, rather than to the focus
  // area. `pane` remains the currently focused agent's pane for consumers that
  // need a simple current-view value.
  panesBySession: Record<string, PaneId>;
  pane: PaneId;
  // Pending transcript annotations (review tray), keyed by sessionId. Daemon-owned:
  // hydrated from `snapshot` and replaced wholesale by `annotations` broadcasts —
  // actions never mutate this locally, they only send the WS message and wait
  // for the echo (cross-device correctness).
  annotations: Record<string, Annotation[]>;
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
  // Loads the full transcript of a session that is not focused (focusing loads it already).
  loadHistory: (id: string) => void;
  focus: (id: string, completedTurnSeq?: number) => void;
  reorderAgent: (id: string, targetId: string, after: boolean) => void;
  markAgentUnread: (id: string) => void;
  setPane: (p: PaneId) => void;
  toggleSubagentFold: (parentId: string) => void;
  // Scrolls the rail to a session's row and pulses it. openRail also expands a
  // collapsed rail; without it a collapsed rail stays shut.
  revealInRail: (id: string, openRail?: boolean) => void;
  copySessionLink: (id: string) => Promise<void>;
  toggleThreadAudio: (sessionId: string) => void;
  // The durable half of playback-position restore: ui/src/audio/engine.ts
  // calls this (via a sender it's handed at app root) on its throttled /
  // flush-on-teardown schedule. `seq: 0` means "no active section" and clears
  // the daemon's stored position. Throttling is the caller's responsibility.
  setAudioPosition: (sessionId: string, seq: number, positionMs: number) => void;
  refreshAgents: () => void;
  enterTerminal: (sessionId: string, interrupt?: boolean) => Promise<AckResult>;
  leaveTerminal: (sessionId: string) => Promise<AckResult>;
  // User escape-hatch shell (Terminal tab).
  openShell: (sessionId: string, cols: number, rows: number) => Promise<AckResult>;
  restartShell: (sessionId: string, cols: number, rows: number) => Promise<AckResult>;
  // Runs the agent's terminal sign-in method in the Terminal tab, then shows it.
  signIn: (sessionId: string, methodId: string) => Promise<AckResult>;
  renameAgent: (sessionId: string, name: string) => Promise<AckResult>;
  resolveNameSuggestion: (sessionId: string, accept: boolean) => Promise<AckResult>;
  // Renames the session to a title generated from its latest prompt.
  generateAgentName: (sessionId: string) => Promise<AckResult>;
  addAnnotation: (sessionId: string, anchor: { seq: number; role: string; quote: string }, comment: string) => Promise<AckResult>;
  updateAnnotation: (sessionId: string, id: string, comment: string) => Promise<AckResult>;
  removeAnnotation: (sessionId: string, id: string) => Promise<AckResult>;
  clearAnnotations: (sessionId: string) => Promise<AckResult>;
  interrupt: (sessionId: string) => void;
  // From a subagent child: wakes its parent with `text`, or without it the
  // child's latest reply (docs/subagents.md).
  subagentSendToParent: (sessionId: string, text?: string) => Promise<AckResult>;
  // The form stays open until the daemon accepts the answer.
  respondElicitation: (sessionId: string, reqId: string, action: ElicitationAction, content?: ElicitationContent) => Promise<AckResult>;
  respond: (sessionId: string, reqId: string, optionId: string) => Promise<AckResult>;
  setMode: (sessionId: string, modeId: string) => void;
  setConfigOption: (sessionId: string, configId: string, value: string | boolean) => void;
  restartHarness: (sessionId: string) => Promise<AckResult>;
  forkSession: (sessionId: string, at?: { seq: number; edit?: PromptBlock[] }) => Promise<AckResult>;
  nav: (dir: 1 | -1) => void;
}

export function createSessionsStore({ get, set, send, nextCorr, pendingAcks }: StoreContext, subscribe: StoreApi<StoreState>['subscribe'], isOneRailViewport: () => boolean) {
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
    if (audioFocusAgent) send({ t: 'set_audio_focus', sessionId: audioFocusAgent, focused: false });
    audioFocusAgent = next;
    if (next) send({ t: 'set_audio_focus', sessionId: next, focused: true });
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
    send({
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
  subscribe((state, prev) => {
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


  function acknowledgeViewedTurn(sessionId: string): void {
    const agent = get().sessions[sessionId];
    if (!agent) return;
    // A queued turn can already be running when an earlier turn's card is
    // opened. Send that card's marker without marking the new turn read.
    const seq = agent.status === 'working' ? agent.turnNotifications[0]?.seq : agent.lastSeq;
    if (seq != null) markSessionRead(sessionId, seq);
  }

  // Publishes "seen through seq" to the daemon, which relays it in agent
  // summaries to every other UI and federation parent. Skips no-op sends.
  function markSessionRead(sessionId: string, seq: number): void {
    const agent = get().sessions[sessionId];
    if (agent?.parentId || seq < 1 || (agent && seq <= agent.readSeq)) return;
    set((st) => {
      const a = st.sessions[sessionId];
      if (!a || seq <= a.readSeq) return st;
      return { sessions: { ...st.sessions, [sessionId]: { ...a, readSeq: seq, turnNotifications: a.turnNotifications.filter((n) => n.seq > seq) } } };
    });
    send({ t: 'mark_session_read', sessionId, seq });
  }

  const messages = {
    agents(msg) {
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
    },
    resubscribe(msg) {
      // Resubscribing from lastSeq replays whatever the dropped stream missed.
      for (const id of msg.sessionIds) if (get().sessions[id]) subscribeAgent(id);
    },
    agent_closed(msg) {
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
    },
    snapshot(msg) {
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
            replayedInstanceRequests.push({ requestId: event.requestId, source: event.source, reason: event.reason, name: event.name, window: event.window || undefined });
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
    },
    event(msg) {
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
    },
    annotations(msg) {
      set((st) => ({ annotations: { ...st.annotations, [msg.sessionId]: msg.annotations } }));
    },
    audio_position(msg) {
      // Cross-device sync only: the daemon never echoes this back to the
      // connection that sent set_audio_position, so this only ever reflects
      // another client's playback moving the shared position.
      set((st) => {
        const agent = st.sessions[msg.sessionId];
        if (!agent) return st;
        const audioPosition = msg.seq === 0 ? null : { seq: msg.seq, positionMs: msg.positionMs, updatedAt: msg.updatedAt };
        return { sessions: { ...st.sessions, [msg.sessionId]: { ...agent, audioPosition } } };
      });
    },
  } satisfies MessageHandlers;

  const state: Omit<SessionStore, 'focusedId' | 'panesBySession' | 'subagentFolds'> = {
    sessions: {},
    order: [],
    agentsListed: false,
    pane: 'chat',
    annotations: {},
    railReveal: null,
    linkPulses: [],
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
      send({ t: 'reorder_session', sessionId: id, targetSessionId: targetId, after, corrId });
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
        approvalsRailCollapsed: st.approvalsRailCollapsed || (opening && isOneRailViewport()),
      };
    }),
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
    toggleThreadAudio: (sessionId) => {
      const agent = get().sessions[sessionId];
      if (!agent) return;
      if (!agent.audioOnTurnEnd) unlockPlayback();
      send({ t: 'set_audio_enabled', sessionId, enabled: !agent.audioOnTurnEnd });
    },
    setAudioPosition: (sessionId, seq, positionMs) => send({ t: 'set_audio_position', sessionId, seq, positionMs }),
    refreshAgents: () => send({ t: 'list_agents' }),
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
        send({ t: 'enter_terminal', sessionId, interrupt, corrId });
      }),
    leaveTerminal: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error && !wantsPty(sessionId)) subscribeAgent(sessionId);
          resolve(result);
        });
        send({ t: 'leave_terminal', sessionId, corrId });
      }),
    openShell: (sessionId, cols, rows) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'shell_open', sessionId, cols, rows, corrId });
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
        send({ t: 'shell_open', sessionId, cols, rows, corrId });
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
        send({ t: 'auth_terminal', sessionId, methodId, cols: 100, rows: 30, corrId });
      }),
    renameAgent: (sessionId, name) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        send({ t: 'rename_agent', sessionId, name, corrId });
      }),
    resolveNameSuggestion: (sessionId, accept) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        send({ t: 'resolve_name_suggestion', sessionId, accept, corrId });
      }),
    generateAgentName: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        send({ t: 'generate_agent_name', sessionId, corrId });
      }),
    // Annotations are daemon-authoritative: these actions only send the WS
    // message and resolve the ack. Local `annotations` state updates only via
    // the `annotations` broadcast (and `snapshot` hydration) above.
    addAnnotation: (sessionId, anchor, comment) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'add_annotation', sessionId, seq: anchor.seq, role: anchor.role, quote: anchor.quote, comment, corrId });
      }),
    updateAnnotation: (sessionId, id, comment) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'update_annotation', sessionId, id, comment, corrId });
      }),
    removeAnnotation: (sessionId, id) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'delete_annotation', sessionId, id, corrId });
      }),
    clearAnnotations: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'clear_annotations', sessionId, corrId });
      }),
    interrupt: (sessionId) => send({ t: 'interrupt', sessionId }),
    subagentSendToParent: (sessionId, text) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send(text ? { t: 'subagent_send_to_parent', sessionId, text, corrId } : { t: 'subagent_send_to_parent', sessionId, corrId });
      }),
    respondElicitation: (sessionId, reqId, action, content) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'elicitation_response', sessionId, reqId, action, content, corrId });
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
        send({ t: 'permission_response', sessionId, reqId, optionId, corrId });
      });
    },
    setMode: (sessionId, modeId) => send({ t: 'set_mode', sessionId, modeId }),
    setConfigOption: (sessionId, configId, value) => send({ t: 'set_config_option', sessionId, configId, value }),
    restartHarness: (sessionId) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (result) => {
          if (!result.error) get().refreshAgents();
          resolve(result);
        });
        send({ t: 'restart_harness', sessionId, corrId });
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
        send({
          t: 'fork_session',
          sessionId,
          ...(at ? { seq: at.seq } : {}),
          ...(at?.edit ? { edit: true, blocks: at.edit } : {}),
          corrId,
        });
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

  return {
    state,
    messages,
    subscribeAgent,
    wantsPty,
    syncAudioFocus,
    acknowledgeViewedTurn,
    resetAudioFocus: () => {
      audioFocusAgent = null;
      syncAudioFocus();
    },
    resetHistoryRequests: () => { fullHistoryRequested.clear(); },
  };
}
