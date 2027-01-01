// The browser wire contract. The Go server implementation lives in internal/wsserver.
// The browser holds NO authoritative state; every shape here is a projection of
// what the daemon sends. Kept as a hand-maintained copy so the UI has no build
// dependency on the daemon package.

// A JavaScript dialog (alert/confirm/prompt/beforeunload) blocking a page of
// a shared browser until someone answers it (docs/browser.md).
export interface BrowserDialog {
  targetId: string;
  type: 'alert' | 'confirm' | 'prompt' | 'beforeunload' | string;
  message: string;
  defaultPrompt?: string;
  url?: string;
  openedAt: number;
}

export type SessionStatus = 'idle' | 'working' | 'blocked' | 'error';
export type ControlMode = 'transcript' | 'switching' | 'terminal';
export type ToolStatus = 'pending' | 'running' | 'done' | 'error' | 'cancelled';
export type Channel = 'transcript' | 'pty' | 'terminals' | 'browser' | 'status';

export interface SessionMode {
  id: string;
  name: string;
  description?: string;
}
export interface SessionModeState {
  currentModeId: string;
  availableModes: SessionMode[];
}
export interface SessionConfigSelectOption {
  value: string;
  name: string;
  description?: string;
}
export interface SessionConfigOption {
  id: string;
  name: string;
  description?: string;
  category?: string;
  type: 'select' | 'boolean';
  currentValue: string | boolean;
  options?: SessionConfigSelectOption[];
}

export interface SlashCommand {
  name: string;
  description?: string;
  input?: string;
}

export interface ImageAssetRef {
  assetId: string;
  mimeType: string;
  name?: string;
}

// Agent messaging (docs/agent-messaging.md). An address names an agent by its
// host's stable federation node ID plus its host-local session ID, never by a
// view-relative route ID; `name` is informational.
export interface AgentAddress {
  host: string;
  agent: string;
  name?: string;
}
export interface AgentLinkPeer {
  from: AgentAddress;
  paused?: boolean;
}
export type AgentMessageKind = 'send' | 'ask' | 'reply' | 'decline' | 'system';
export interface AgentEnvelope {
  id: string;
  threadId: string;
  kind: AgentMessageKind;
  requestId?: string;
  from: AgentAddress;
  to: AgentAddress;
  body: string;
  hop: number;
  sentAt: string;
  timeoutSec?: number;
  system?: { event: string };
  // A reply that is an interim update: the ask stays open.
  progress?: boolean;
  // Files a person sent with the message. assetId is set for an image the
  // session got as a prompt image.
  attachments?: { name: string; mimeType?: string; size: number; assetId?: string }[];
}
export type AgentLinkDelivery = 'steer' | 'queue';
// A directed grant from -> to, stored on the recipient's host. `to` is the
// recipient's host-local session ID.
export interface AgentLink {
  id: string;
  from: AgentAddress;
  to: string;
  delivery: AgentLinkDelivery;
  budgetPerHour: number;
  maxHops: number;
  paused: boolean;
  source: 'user' | 'approval' | 'reciprocal';
  createdAt: string;
  usedLastHour: number;
}
// What set_agent_link accepts; the daemon fills id/to/source/createdAt/usedLastHour.
export interface AgentLinkInput {
  from: AgentAddress;
  delivery: AgentLinkDelivery;
  budgetPerHour: number;
  maxHops: number;
  paused: boolean;
}
export interface AgentDirectoryEntry {
  address: AgentAddress;
  agent: string;
  repo: string;
  cwd: string;
  card: string;
  status: string;
  canMessage: boolean;
}
// An open outbound ask the agent is waiting on (SessionSummary.waitingOn).
export interface AgentWaitingOn {
  requestId: string;
  to: AgentAddress;
  since: string;
  deadline: string;
}

// Mirrors wsserver.MaxClientMessageBytes: the daemon drops the whole socket on
// a larger frame, so callers must refuse oversized commands before sending.
export const MAX_CLIENT_MESSAGE_BYTES = 32 << 20;

export type PromptBlock =
  | { type: 'text'; text: string }
  | ({ type: 'image' } & ImageAssetRef)
  | { type: 'quote'; refSeq: number; role: string; quote: string; comment: string };

// What a queued prompt will be recorded as, when it is not a message typed in
// this session: an agent message, or a paddler inbox item (orchestration).
export type QueuedPromptEvent =
  | { kind: 'agent_message'; direction: 'in' | 'out'; envelope: AgentEnvelope; status: string; error?: string }
  | { kind: 'user_message'; text?: string; blocks?: PromptBlock[]; orchestration?: { source: string } };

export interface QueuedPrompt {
  id: string;
  blocks: PromptBlock[];
  queuedAt: string;
  // Omitted for typed prompts and by older hosts.
  event?: QueuedPromptEvent;
}

// A durable, mutable draft comment anchored to one transcript row (the
// representative seq encoded in the row's React key). Persisted in the
// daemon so the review tray syncs across devices; consumed (cleared) once
// sent as `quote` prompt blocks. docs/transcript-annotations.md.
export interface Annotation {
  id: string;
  sessionId: string;
  seq: number;
  role: 'assistant' | 'user' | 'thought' | 'tool';
  quote: string;
  comment: string;
  createdAt: number;
  updatedAt: number;
}

// An agent's terminal sign-in method (ACP `authMethods`, type "terminal").
export interface AuthMethod {
  id: string;
  name: string;
  description?: string;
}

// A context gauge point the agent reports with usage: a compaction threshold
// ('auto_compact', 'compaction_speculation') or an extension's mark (omp's
// self-compact plugin: 'soft_breakpoint', 'self_compact_min'). Other kinds
// may appear and are drawn with a default style.
export type ContextMarker = { tokens: number; kind: string; label?: string };

export type SessionEvent =
  | { kind: 'user_message'; text?: string; blocks?: PromptBlock[] }
  // parentId (when present) is the toolCallId of the tool call that spawned the
  // emitter — e.g. a subagent's parent Task call — normalized by the daemon from
  // an session-specific `_meta` path. Absent for top-level activity. Lets the
  // transcript group subagent output under its spawn instead of interleaving it.
  // startSeq is set on replayed chunks the daemon merged into one event, whose
  // own seq is the last merged row; it is the block's first row.
  | { kind: 'message_chunk'; text: string; parentId?: string; startSeq?: number }
  | { kind: 'thought_chunk'; text: string; parentId?: string; startSeq?: number }
  // subagents: ACP ids of the subagent child sessions the call launched or
  // operates on (Summary.subagent.externalId); the transcript links to them.
  | { kind: 'tool_call'; id: string; title: string; status: ToolStatus; content?: unknown; rawInput?: unknown; toolKind?: string; intent?: string; terminalId?: string; parentId?: string; subagents?: string[] }
  | { kind: 'tool_call_update'; id: string; status?: ToolStatus; content?: unknown; title?: string; rawInput?: unknown; toolKind?: string; intent?: string; terminalId?: string; parentId?: string; subagents?: string[] }
  // A message between this session and another session of its ACP subagent
  // tree: a delegation to a child, a child's reply, or agent messaging. `peer`
  // is the other session's ACP id (a child's Summary.subagent.externalId).
  | { kind: 'session_message'; direction: 'in' | 'out'; peer: string; text: string; messageId?: string }
  // A subagent's per-spawn system prompt block (omp: role, the parent's
  // shared task context, plan and completion rules), which its transcript
  // otherwise never shows. Sent once per child stream; the latest wins.
  | { kind: 'spawn_prompt'; text: string }
  // ACP context compaction (unstable spec). `summary`/`error` follow patch
  // semantics: absent = unchanged, '' = cleared, otherwise a full replacement.
  | { kind: 'compaction'; id: string; status: ToolStatus; summary?: string; error?: string; trigger?: string; preTokens?: number; postTokens?: number; durationMs?: number }
  | { kind: 'compaction_summary_chunk'; id: string; text: string }
  | { kind: 'plan'; entries: { label: string; status: 'pending' | 'in_progress' | 'done' }[]; phases?: { name: string; tasks: { content: string; status: 'pending' | 'in_progress' | 'completed' | 'abandoned' }[] }[] }
  | { kind: 'terminal_output'; termId: string; chunk: string; truncated: boolean }
  | { kind: 'permission_request'; reqId: string; toolCallId: string; title: string; options: ApprovalOption[]; source?: SourceChange }
  | { kind: 'permission_resolved'; reqId: string; resolution: string }
  // A form from an MCP server or the agent. It shares the pending list with
  // permission requests; `options` is always empty.
  | { kind: 'elicitation_request'; reqId: string; toolCallId: string; title: string; options: ApprovalOption[]; elicitation: Elicitation }
  // via: 'telegram' or the host the answer came from; absent for this daemon.
  | { kind: 'elicitation_resolved'; reqId: string; resolution: ElicitationResolution; content?: ElicitationContent; via?: string }
  // quiet: an inbox-driven turn that replied exactly NO_REPLY; it raises no
  // completed-turn notification or unread marker (docs/orchestration.md).
  | { kind: 'status'; status: SessionStatus; quiet?: boolean }
  // authRequired: the agent rejected the prompt for missing credentials;
  // authMethods lists its terminal sign-in methods (auth_terminal).
  | { kind: 'error'; message: string; authRequired?: boolean; authMethods?: AuthMethod[] }
  // An HTTP MCP server was withheld from this session because it needs a
  // sign-in Tandem does not hold yet (docs/mcp-auth.md).
  | { kind: 'mcp_auth_required'; server: string; serverKey: string }
  // Resuming found the worktree's branch deleted and recreated it at `commit`
  // (docs/spawn-and-workspaces.md).
  | { kind: 'workspace_rebuilt'; branch: string; from: 'saved-tip' | 'integration' | 'source'; ref: string; commit: string }
  | { kind: 'takeover_request'; reqId: string; reason: string; browserId?: string }
  // Durable full list of the session's browser instances (newest wins).
  | { kind: 'browser_instances'; instances: BrowserInstance[] }
  | { kind: 'browser_instance_request'; requestId: string; source: BrowserInstanceSource; reason: string; name?: string; window?: BrowserWindowMode }
  | { kind: 'browser_instance_resolved'; requestId: string; granted: boolean; browserId?: string; autoApproved?: boolean }
  // Durable full list of the session's standing browser approvals (newest wins).
  | { kind: 'browser_instance_grants'; grants: BrowserInstanceGrant[] }
  | { kind: 'takeover_resolved'; reqId: string }
  | { kind: 'secret_request'; requestId: string; service: string; reason: string; usage?: 'http' | 'file' | 'vault' | 'vault_create' | 'vault_capture' | 'vault_file' | 'vault_unlock'; origin: string; path?: string; headerName: string; itemId?: string; itemName?: string; username?: string; hosts?: string[]; fields?: string[]; hasTotp?: boolean; hasHidden?: boolean; field?: string; selector?: string; copy?: boolean; passwordPolicy?: { length: number; symbols: string }; existing?: { name: string; username?: string }[] }
  | { kind: 'secret_resolved'; requestId: string; granted: boolean }
  | { kind: 'session_config'; modes: SessionModeState | null; configOptions: SessionConfigOption[] }
  | { kind: 'available_commands'; commands: SlashCommand[] }
  | { kind: 'prompt_capabilities'; image: boolean }
  | { kind: 'aside_capabilities'; fork: boolean }
  | { kind: 'steering_capabilities'; supported: boolean }
  | { kind: 'aside_started'; asideId: string; question: string }
  | { kind: 'aside_event'; asideId: string; event: SessionEvent }
  | { kind: 'aside_completed'; asideId: string; stopReason?: string; error?: string }
  | { kind: 'usage'; used: number; size: number; cost?: { amount: number; currency: string } | null; subscription?: boolean; markers?: ContextMarker[]; updatedAt?: number }
  | { kind: 'control_state'; mode: ControlMode }
  | { kind: 'prompt_queued'; promptId: string; blocks: PromptBlock[]; queuedAt: string; position: number; event?: QueuedPromptEvent }
  | { kind: 'prompt_started'; promptId: string; blocks: PromptBlock[]; queuedAt: string }
  | { kind: 'prompt_removed'; promptId: string; blocks: PromptBlock[]; queuedAt: string }
  | { kind: 'audio_preference'; enabled: boolean }
  | { kind: 'audio_state'; state: 'rendering' | 'ready' | 'error'; seq: number; message?: string; durationMs?: number }
  // A message to or from another agent, on both transcripts. Rendered as its
  // own card (not a user prompt); agent_message_status later patches the card
  // for the envelope with the same id (e.g. pending -> started).
  | { kind: 'agent_message'; direction: 'in' | 'out'; envelope: AgentEnvelope; status: string; error?: string }
  | { kind: 'agent_message_status'; id: string; status: string; error?: string }
  // A rendered artifact revision the agent published (docs/artifacts.md).
  // revision is the git commit holding exactly this version; events logged
  // before revisions existed lack it, and their artifactId is the session
  // asset (content hash) holding the document.
  | { kind: 'artifact'; artifactId: string; revision?: string; revisionNumber?: number; contentSha256?: string; sessionId?: string; type: 'html' | 'pdf'; title: string; filename: string; mimeType: string; size: number; sourcePath?: string; createdAt: number }
  | { kind: 'rate_limit'; id: string; harness: string; resetAt: number; detectedAt: number; enabled: boolean; state: 'pending' | 'sent' | 'failed' | 'superseded'; queuedMessage?: string; error?: string }
  | { kind: 'handoff_received'; sourceSessionId: string; cutoffSeq: number; mode: 'full' | 'brief'; rendererVersion: number; sourceWasActive: boolean; delegations: { completed: number; failed: number; running: number; unresolved: number } };

// On the wire raw_pty/shell_pty bytes are base64; everything else is a plain
// SessionEvent. shell_pty/shell_exit carry the user escape-hatch shell (Terminal
// tab), kept separate from the agent's raw_pty stream.
export type WireEvent =
  | SessionEvent
  | { kind: 'raw_pty'; dataB64: string }
  | { kind: 'shell_pty'; dataB64: string }
  | { kind: 'shell_exit'; message: string };

export interface ApprovalOption {
  optionId: string;
  name: string;
  kind?: string;
  // Consecutive options sharing a group are alternatives of one choice.
  group?: string;
}

export interface Approval {
  reqId: string;
  toolCallId: string;
  title: string;
  options: ApprovalOption[];
  // Set when this is a form rather than a permission request.
  elicitation?: Elicitation;
  // The script version the request asks to approve.
  source?: SourceChange;
}

// A file's proposed text next to the current one (absent for a new file).
export interface SourceChange {
  path: string;
  old?: string;
  new: string;
}

export type ElicitationAction = 'accept' | 'decline' | 'cancel';
export type ElicitationResolution = 'answered' | 'declined' | 'dismissed' | 'expired';
export type ElicitationContent = Record<string, string | number | boolean | string[]>;

export interface ElicitationField {
  name: string;
  title?: string;
  description?: string;
  type: 'string' | 'number' | 'integer' | 'boolean' | 'choice' | 'choices';
  required?: boolean;
  format?: 'email' | 'uri' | 'date' | 'date-time';
  minLength?: number;
  maxLength?: number;
  minimum?: number;
  maximum?: number;
  minItems?: number;
  maxItems?: number;
  choices?: { value: string; label: string; description?: string }[];
  default?: unknown;
  // Text field whose value answers this choice instead of an offered one.
  other?: string;
}

export interface Elicitation {
  // Empty when the asker is unknown or, with `agent`, the agent itself.
  server?: string;
  // The server was guessed from the running tool call.
  inferred?: boolean;
  agent?: boolean;
  message: string;
  fields: ElicitationField[];
  raisedAt?: number;
}

export interface SystemNotificationAction {
  id: string;
  label: string;
  primary?: boolean;
}

export interface SystemNotification {
  id: string;
  severity: 'success' | 'attention' | 'failure';
  title: string;
  message?: string;
  actions?: SystemNotificationAction[];
  // Set when a parent relays a notification raised by one of its agent hosts.
  hostId?: string;
  hostName?: string;
}

export interface AttentionItem {
  id: string;
  kind: string;
  subject?: string;
  sourceRef?: string;
  title: string;
  message?: string;
  severity: SystemNotification['severity'];
  hostId?: string;
  hostName?: string;
  blocking: boolean;
  raisedAt: number;
  resolvedAt?: number;
  expiresAt?: number;
  resolution?: string;
  // Keeps the card out of the rail: until this time, or while the item is open
  // when negative. The daemon clears it when a reminder is due.
  hiddenUntil?: number;
  details?: unknown;
}

export type TurnBin = 'blocked' | 'needs_decision' | 'next_steps' | 'question_answered' | 'task_done' | 'waiting';

// A decision model's placement of a turn_complete card, in its details.triage.
export interface TurnCardTriage {
  bin: TurnBin;
  score: number;
  folded?: boolean;
  needsUser?: boolean;
  corrected?: boolean;
}

// What a script set on a turn_complete card, in its details.policy.
export interface TurnCardPolicy {
  bin?: TurnBin;
  score?: number;
  folded?: boolean;
  summary?: string;
  detail?: string;
  clearOn?: 'read' | 'reply' | 'dismiss';
}

// A script's or paddler's mark on a turn_complete card, in its details.handled.
// It names sessions and paddlers of the card's own host unless `host` holds
// the node ID of another one.
export interface TurnHandled {
  by: { kind: 'script' | 'paddler'; id: string; name: string; host?: string };
  reason: string;
  coveredBy?: { dashboard?: string; sessionId?: string; promptId?: string; name?: string; host?: string };
  at: number;
  undoneAt?: number;
}

export type AttentionUpdate =
  | { action: 'dismiss' }
  | { action: 'remind'; until: number }
  | { action: 'correct'; bin: TurnBin }
  | { action: 'correct'; rank: 'higher' | 'lower' }
  | { action: 'unhandle' }
  | { action: 'open'; attentionVersion: string };

export interface RepoInfo {
  path: string;
  name: string;
  currentBranch: string;
  dirty: boolean;
  hasLiveAgent: boolean;
}

// A host registered with this Tandem instance.  `local` is deliberately
// optional: older daemons do not advertise hosts at all, in which case the UI
// synthesizes the local host and keeps using the original unscoped commands.
export interface FederationHost {
  id: string;
  name?: string;
  // The machine's OS hostname; reported only for the local host.
  hostname?: string;
  // The immediate upstream. A missing parent on a non-local host is
  // interpreted as the local Tandem instance for compatibility with the
  // original one-hop federation response.
  parentId?: string;
  // Ordered route from this Tandem instance to a descendant host.
  route?: string[];
  status?: 'connected' | 'accepted' | 'pending' | 'offline' | 'rejected';
  local?: boolean;
  // Reported by the host on its last connection; absent for a host running a
  // Tandem old enough not to report either.
  protocolVersion?: number;
  buildVersion?: string;
  // Reached through this Tandem's parent (the parent itself, its other
  // branches, and anything above it) rather than one of its descendants.
  upstream?: boolean;
  // Stable federation node identity (what agent-messaging addresses use);
  // `id` is relative to this Tandem's view and can differ for descendants.
  nodeId?: string;
  // What this Tandem may do on the host under that host's access policy.
  // Absent from daemons predating federation access control (full access).
  // 'directory' shows a parent's agents to this host's agents, not to its UI.
  access?: 'none' | 'directory' | 'view' | 'message' | 'operate' | 'admin';
  // Which end of the link to parentId opened the TCP connection: the child
  // (the usual --parent dial) or the parent (adoption). Absent when unknown.
  dialer?: 'child' | 'parent';
  // Set for a host paired with this one instead of being in its fleet, and
  // how it is reached; path is absent before the first connection.
  link?: 'iroh';
  path?: LinkPath;
}

export type LinkPath = 'direct' | 'relayed' | 'unreachable';

// One entry of the artifacts gallery: an artifact event and the session that
// published it. sessionId is local to the host that answered list_artifacts.
export interface GalleryArtifact {
  sessionId: string;
  sessionName: string;
  artifact: Extract<SessionEvent, { kind: 'artifact' }>;
}

// One revision in an artifact's history (list_artifact_revisions), newest
// first. sessionId is local to the host that owns the artifact.
export interface ArtifactRevisionInfo {
  artifactId: string;
  revision: string;
  revisionNumber: number;
  title: string;
  filename: string;
  size: number;
  contentSha256: string;
  sessionId: string;
  sessionName?: string;
  createdAt: number;
}

export interface HostMetric {
  ts: number;
  cpuPercent: number;
  memoryUsed: number;
  memoryTotal: number;
  diskUsed: number;
  diskTotal: number;
  disks?: { id: string; used: number; total: number }[];
  vramUsed?: number;
  vramTotal?: number;
}

export type GitRefKind = 'local-branch' | 'remote-branch' | 'tag' | 'detached';
export interface GitRefInfo {
  ref: string;
  displayName: string;
  kind: GitRefKind;
  commit: string;
  subject?: string;
  updatedAt?: string;
  upstream?: string;
  ahead?: number;
  behind?: number;
  checkedOutAt?: string;
  isCurrent: boolean;
  isDefault: boolean;
  tandem?: {
    sessionId: string;
    agentName: string;
    integrationRef?: string;
    integrationKind?: 'local-branch' | 'remote-branch' | 'detached';
    live: boolean;
    closed: boolean;
  };
}

export interface SessionSummary {
  id: string;
  name: string;
  agent?: string;
  workspace: {
    /** 'sandbox': files in a container the daemon does not inspect (docs/sandboxes.md). */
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
  pendingApprovals: number;
  controlMode: ControlMode;
  // Stable adapter kind (does not change across an ACP↔CLI handoff) and whether
  // the Chat tab should offer the ACP/CLI switch for this agent.
  adapter: 'acp' | 'pty';
  canHandoff: boolean;
  // Set by a federation-aware parent for agents running on a registered host.
  // Agent IDs remain the routing identity for all ordinary controls.
  hostId?: string;
  hostName?: string;
  profile?: {
    id?: string;
    model?: string;
    effort?: string;
    permission?: string;
    snapshot?: string;
  };
  // Agent messaging: asks this agent sent and is waiting on, and inbound asks
  // it has not answered yet.
  waitingOn?: AgentWaitingOn[];
  openAsks?: number;
  // Hidden from other agents' directories (and from @session: completion).
  unlisted?: boolean;
  // Messaging links granted to this session: each sender that may message it,
  // and whether the human paused that link. Drives the rail's link groups.
  linkedFrom?: AgentLinkPeer[];
  // Highest transcript seq a user has acknowledged in any Tandem UI.
  readSeq?: number;
  // Subagent sessions (ACP children, e.g. omp task workers and Claude Agent
  // subagents): the immediate parent's Tandem session ID (federation-
  // namespaced like `id`) and the child's ACP state.
  parentId?: string;
  subagent?: SubagentInfo;
  // Managed ACP build: absent for launches Tandem does not manage.
  build?: SessionBuild;
}

// The managed ACP build a session is pinned to against the one a new session
// would get. A session moves onto `current` only when its harness restarts;
// `updatesOnWake` means it will do so by itself on its next start.
export interface SessionBuild {
  pinned: string;
  // Empty when the daemon cannot know it without consulting the registry.
  current?: string;
  // False when moving onto `current` first builds or installs it.
  currentInstalled?: boolean;
  outdated?: boolean;
  updatesOnWake?: boolean;
}

// An ACP subagent child session's daemon-reported state. Capabilities are the
// live agent process's: all false for a child the current process has not
// (re)announced, e.g. after a daemon restart or idle hibernation. Older
// daemons omit canCancel/canSendToParent; treat missing as false.
export interface SubagentInfo {
  externalId: string;
  title?: string;
  description?: string;
  // ACP work state; requires_action = waiting on a permission or question,
  // unknown = the agent can no longer observe it.
  state: 'running' | 'requires_action' | 'idle' | 'unknown';
  stopReason?: 'end_turn' | 'error' | 'cancelled' | (string & {});
  // Prompts are accepted (on a running child they steer its current run).
  canPrompt: boolean;
  // The child's own run can be stopped (session interrupt on its id).
  canCancel?: boolean;
  // subagent_send_to_parent delivers this child's reply (or given text) to
  // its parent and wakes it.
  canSendToParent?: boolean;
}

// A resumable coding-agent session for the Resume picker — either a session
// Tandem spawned ('tandem', with full linkage), ACP-discovered ('acp'), or
// transcript-imported ('history'). Identity is `(agent, externalSessionId)`.
export interface ResumableSession {
	externalSessionId: string;
  source: 'tandem' | 'acp' | 'history';
  agent: string;
  adapter?: 'acp' | 'pty';
  cwd: string;
  // Source repository the session belongs to — the Resume palette's grouping
  // identity (repoPath) and its display label (repo).
  repo?: string;
  repoPath?: string;
  title?: string;
  updatedAt?: string;
	// Tandem's own session identity when this upstream session is (or was) live.
	sessionId?: string;
  agentName?: string;
  branch?: string;
  live?: boolean;
  closed?: boolean;
  status?: SessionStatus;
  resumable: boolean;
  historyOnly?: boolean;
  // The session's repo is under a configured project root or one a Tandem
  // session has used. Resume ranks untracked sessions lower, never hides them.
  tracked?: boolean;
  resumeError?: string;
  // Federation-aware catalog/search replies retain where a resumable session
  // lives. Undefined remains the local daemon for old servers.
  hostId?: string;
  hostName?: string;
}
export interface ResumeAdapterInfo {
  agent: string;
  supportsList: boolean;
}
export interface ResumeCatalog {
  sessions: ResumableSession[];
  adapters: ResumeAdapterInfo[];
}
export interface HistoryHighlight {
  start: number;
  end: number;
}
export interface HistoryExcerpt {
  text: string;
  highlights: HistoryHighlight[];
}
export interface SessionSearchHit {
  entryId: string;
  role?: string;
  kind?: string;
  timestamp?: string;
  match: HistoryExcerpt;
  before?: HistoryExcerpt;
  after?: HistoryExcerpt;
  // Title of the subagent whose transcript matched, when the hit is in a
  // child of the listed session rather than the session itself.
  subagent?: string;
  // Found by meaning (semantic search) rather than by its words.
  semantic?: boolean;
  // The entry contains the query verbatim, or a passage of it. Hosts older
  // than the field never set it.
  phrase?: 'exact' | 'passage';
}
// Which model each feature on a host uses and where each value comes from.
// The daemon sends no key, header value, or URL path.
export interface InferenceSettings {
  features?: InferenceFeature[];
  models?: InferenceModel[];
}

export type InferenceUsageDays = 7 | 30 | 90 | 365;
export type InferenceUsageGrouping = 'feature' | 'session';
export type InferenceBilling = 'local' | 'subscription' | 'payPerUse' | 'extraUsage' | '';

export interface InferenceUsageCounts {
  calls: number;
  failures: number;
  withoutUsage: number;
  durationMs: number;
  tokens: number;
  characters: number;
  reportedUsd: number;
  estimatedUsd: number;
  unknownCost: number;
}

export interface InferenceUsagePoint extends InferenceUsageCounts {
  day: string;
  billing: InferenceBilling;
}

export interface InferenceUsageRow extends InferenceUsageCounts {
  feature: string;
  callerKind: string;
  callerId: string;
  sessionLabel?: string;
  model: string;
  provider: string;
  billing: InferenceBilling;
}

export interface InferenceUsageReport {
  series: InferenceUsagePoint[];
  rows: InferenceUsageRow[];
  truncated: boolean;
}

export interface InferenceFeature {
  id: string;
  name: string;
  state: 'on' | 'off' | 'unconfigured' | 'error';
  detail?: string;
  settings?: InferenceSetting[];
  routes?: { kind: string; model: string; providers?: InferenceProvider[] }[];
  last?: { provider: string; model: string; at: number };
}

export interface InferenceSetting {
  name?: string;
  label: string;
  value: string;
  // `name` is the variable or setting that supplied the value.
  source?: { kind: 'env' | 'config' | 'default' | 'unset'; name?: string };
}

export interface InferenceProvider {
  kind: 'endpoint' | 'host' | 'builtin';
  name: string;
  hostId?: string;
  model: string;
  down?: boolean;
}

export interface InferenceModel {
  name: string;
  kind: string;
  model: string;
  endpoint: string;
  endpointModel?: string;
  apiKeySet: boolean;
  headers?: string[];
  shareWith?: string[];
  billing?: string;
}

// Progress of a host's semantic-search embedding backfill.
export interface EmbeddingStatus {
  // 'disabled' when the host has semantic search off.
  state: 'disabled' | 'idle' | 'indexing' | 'waiting';
  model?: string;
  provider?: string;
  total?: number;
  embedded?: number;
  entriesPerSecond?: number;
  etaSeconds?: number;
  error?: string;
  retryAt?: string;
  updatedAt?: string;
}
export interface SessionSearchResult {
  session: ResumableSession;
  score: number;
  hits: SessionSearchHit[];
}

export type Workspace =
  | {
      kind: 'worktree';
      repo: string;
      branch?: string;
      branchMode?: 'create' | 'attach';
      source?: { ref: string; commit?: string };
      integration?: { kind: 'local-branch' | 'remote-branch' | 'detached'; ref: string };
      baseRef?: string;
    }
  | { kind: 'existing'; cwd: string };

export interface SpawnSpec {
  adapter: 'acp' | 'pty';
  agent?: string; // configured agent definition; applies to both ACP and direct Terminal launches
  harness?: string; // configured harness id (agent launch variant); agent remains populated for older daemons
  terminalArgs?: string[]; // argv entries appended to a configured direct-terminal launch
  workspace: Workspace;
  name?: string;
  // Starts a session of this standing paddler; the daemon adds its charter and memory.
  paddler?: { slug: string };
  task?: string;
  sessionConfig?: { modeId?: string; configOptions?: Record<string, string | boolean> };
  preset?: string;
  // Human-facing profile identity + browser snapshot seed. The daemon resolves
  // or creates a Profile from these and fills in `id`; snapshot '' = fresh state.
  // `id` reuses that profile while its settings still match; `name` names a new
  // one explicitly (omitted = auto-named).
  profile?: { id?: string; name?: string; model?: string; effort?: string; permission?: string; snapshot?: string };
  // Agent id whose transcript is rendered (without any model inference) into
  // this agent's first user message, so it can pick up where that agent stopped.
  handoffFrom?: string;
  // 'full' (default) keeps every message verbatim with per-tool-call summaries;
  // 'brief' keeps user messages and each turn's closing message, counting the
  // tool calls in between.
  handoffMode?: 'full' | 'brief';
  // Omitted for this daemon. A parent forwards a non-local target to its
  // registered child before creating the agent.
  hostId?: string;
}

// BrowserSnapshot is a saved browser profile: a captured, named copy of a
// browser's user data used to start a browser from (at spawn, on restart, or
// as an additional approved browser instance). The wire keeps the older
// "snapshot" name; user-facing text says "saved browser profile".
export interface BrowserSnapshot {
  id: string;
  name: string;
  kind: string;
  ref: string;
  createdAt: number;
}

// One of a session's browsers. "default" is the browser every session starts
// with; others were approved by the human on the agent's request.
export interface BrowserInstance {
  id: string;
  name: string;
  sourceProfileId?: string;
  sourceProfileName?: string;
  createdAt?: number;
  // 'native' while shown as a real window on the daemon host's desktop.
  window?: BrowserWindowMode;
}

// 'mirrored' browsers are shown through Tandem's screencast; 'native' ones
// open as a real window on the desktop of the daemon's host.
export type BrowserWindowMode = 'mirrored' | 'native';

// A standing approval: the session's browser requests starting from this
// saved profile (or a fresh profile, when profileId is empty) open unasked.
export interface BrowserInstanceGrant {
  profileId: string;
  profileName?: string;
  createdAt?: number;
}

export interface BrowserInstanceSource {
  kind: 'fresh' | 'saved_profile' | 'user_choice';
  profileId?: string;
  profileName?: string;
}

export interface AutomationJob {
  id: string;
  repositoryId: string;
  scriptPath: string;
  name: string;
  // Empty for a script that only subscribes to events.
  cron: string;
  timezone: string;
  // The events that run the script, and how many of them it has yet to handle
  // or was given up on.
  events?: OrchMatch[];
  pendingEvents?: number;
  failedEvents?: number;
  browserSnapshotId: string;
  defaultAgentProfile: string;
  wakePrompt: string;
  wakeSuppression: string;
  concurrency: string;
  manifestHash: string;
  enabled: boolean;
  // Who paused the job ('user', 'scheduler', or 'setup' for a script that came
  // with Tandem and is not turned on), when, and why.
  pausedBy?: string;
  pausedAt?: number;
  pausedReason?: string;
  createdAt: number;
  // Unix ms of the next scheduled run; absent while paused.
  nextAt?: number;
  updatedAt: number;
  health?: AutomationJobHealth;
  // The open wake session holding back scheduled runs, until it closes (or
  // goes idle, for while_active) or `until` (unix ms) passes.
  wakeHold?: { sessionId: string; since: number; until: number };
}

// Whether a registered job can run as registered.
export interface AutomationJobHealth {
  state: 'ok' | 'paused' | 'off' | 'broken' | 'missing' | 'invalid' | 'awaiting_approval' | 'drifted' | 'source_changed';
  detail?: string;
  // The script file's version, if the user has to approve it, with the MCP
  // tools and events that approving it allows as well. The token names all of
  // this in sync_automation_job.
  review?: SourceChange & { tools?: { name: string; reason: string }[]; events?: string[]; token: string };
}

export interface AutomationRun {
  id: string;
  jobId?: string;
  repositoryId: string;
  scriptPath: string;
  trigger: string;
  sourceHash: string;
  browserSnapshotId: string;
  browserCloneId: string;
  scheduledAt?: number;
  startedAt: number;
  completedAt?: number;
  outcome: string;
  reason: string;
  exitCode?: number;
  stdout: string;
  stderr: string;
  report?: unknown;
  error?: string;
  // Consecutive identical skips this row stands for: startedAt is the first,
  // completedAt the latest.
  repeatCount?: number;
  // The agent profile or paddler this run woke, and its session when one started.
  wakeup?: { agentProfile: string; sessionId?: string; status: string };
}

// Profile is a daemon-owned, auto-created, renamable bundle of launch settings.
export interface Profile {
  id: string;
  name: string;
  autoNamed: boolean;
  agent: string;
  harness: string;
  model: string;
  effort: string;
  permission: string;
  snapshotId: string;
  createdAt: number;
  lastUsedAt: number;
}

// What an `@new-repo-session:` reference may name on one host, with the slugs the
// daemon resolves (docs/agent-messaging.md).
export interface NewRepoSessionTargets {
  repos: { slug: string; path: string; name: string }[];
  profiles: { slug: string; profile: Profile }[];
  recentByProject: Record<string, string[]>;
}

export interface AgentCatalogEntry {
  id: string;
  name: string;
  hasAcp: boolean;
  hasTerminal: boolean;
  canResume: boolean;
}
export interface AgentHarnessEntry {
  id: string;
  agent: string;
  name: string;
  acpArgs: string[];
  terminalArgs: string[];
}
export interface AgentCatalog {
  defaultAgent: string;
  defaultHarness?: string;
  agents: AgentCatalogEntry[];
  harnesses: AgentHarnessEntry[];
}

export interface SpawnOptions {
  modes: SessionModeState | null;
  configOptions: SessionConfigOption[];
}

export interface ClosePreview {
  kind: 'worktree' | 'existing' | 'sandbox';
  uncommitted: string;
  unmerged: string;
  targetRef?: string;
  ahead?: number;
  behind?: number;
  notGitRepo?: boolean;
  submodules?: {
    path: string;
    uncommitted?: string;
    untracked?: string;
    localCommits?: string;
    stashes?: string;
    head?: string;
    branch?: string;
    upstream?: string;
    ahead?: number;
    behind?: number;
  }[];
  // Work (commits on no remote, stashes) in repositories of deinitialized
  // submodules that removing the worktree deletes.
  leftoverModules?: LeftoverModule[];
  // Other open agents working in the same directory. While any remain, closing
  // this agent leaves the worktree in place.
  cohabitants?: string[];
}
export interface LeftoverModule {
  name: string;
  localCommits?: string;
  stashes?: string;
}
export interface WorkspaceDiff {
  uncommitted: string;
  committed: string;
  targetRef?: string;
}

// Git state of a worktree as the cleanup view sees it. A commit is "at risk"
// when it is neither merged into targetRef nor on any remote; deleting the
// worktree keeps its branch, so only uncommitted files and submodule work are
// unrecoverable, but at-risk commits are still listed for confirmation.
export interface CleanupInspection {
  branch?: string;
  targetRef?: string;
  targetMissing?: boolean;
  ahead?: number;
  behind?: number;
  merged: boolean;
  unpushed?: string[];
  unpushedCount: number;
  atRisk?: string[];
  atRiskCount: number;
  uncommitted?: string[];
  submodules?: NonNullable<ClosePreview['submodules']>;
  leftoverModules?: LeftoverModule[];
  headTime?: number;
  // Set when deleting would lose work; a delete must echo it as acceptLoss.
  lossDigest?: string;
}

export interface CleanupItem {
  id: string;
  kind: 'session' | 'worktree';
  sessionId?: string;
  name?: string;
  agent?: string;
  status?: string;
  // Closed sessions that last used this worktree (worktree items).
  sessions?: string[];
  path?: string;
  repo?: string;
  managed: boolean;
  missing?: boolean;
  lastActivity?: number;
  git?: CleanupInspection;
  // Why the item cannot be archived or deleted right now.
  inUse?: string;
  cohabitants?: string[];
  error?: string;
}

export interface CleanupReport {
  generatedAt: number;
  idleAfterMs: number;
  worktreesDir: string;
  items: CleanupItem[];
}

export interface CleanupDiskUsage {
  bytes: number;
  files: number;
  measuredAt: number;
}

// Standing paddlers (docs/orchestration.md, "Sessions and paddlers"). A
// host lists its registered paddlers, paddler homes on disk that are not
// registered yet (available), and agent-drafted proposals awaiting review.
export type PaddlerStatus = 'active' | 'paused' | 'archived';
export type PaddlerSessionPolicy = 'per-thread' | 'per-wake' | 'daily' | 'persistent';
// Session defaults in paddler.md; omitted fields stay as they are. launch
// without an agent goes back to the repo's most recent profile, browser '' to
// the launch profile's own.
export interface PaddlerSettings {
  defaultRepo?: string;
  browser?: string;
  launch?: { agent?: string; harness?: string; profile: { id?: string; model?: string; effort?: string; permission?: string; snapshot?: string } };
}

export type PaddlerAction = 'pause' | 'resume' | 'reset_memory' | 'archive' | 'delete';

export interface PaddlerView {
  slug: string;
  name: string;
  card?: string;
  status: PaddlerStatus;
  home: string;
  homeRepo: string;
  ref: string;
  profile?: string;
  permissionMode?: string;
  // Saved browser profile (id or name) each session's default browser starts from.
  browser?: string;
  // Sandbox (config.yml `sandboxes`) its sessions run in instead of on the host.
  sandbox?: string;
  workspaces: string[];
  defaultRepo?: string;
  sessionPolicy: PaddlerSessionPolicy;
  primarySessionId?: string;
  sessionIds: string[];
  dashboardArtifactId?: string;
  // RFC3339.
  lastActivity?: string;
  linkCount: number;
  links?: { peer: AgentAddress; outgoing?: boolean; paused?: boolean }[];
  inboxPending?: number;
  inboxFailed?: number;
  memoryBytes: number;
  memoryLimit: number;
  createdAt: string;
  // paddler.md is unreadable or invalid.
  error?: string;
}

export interface AvailablePaddler {
  slug: string;
  name: string;
  card?: string;
  home: string;
  homeRepo: string;
  error?: string;
}

export interface PaddlerProposal {
  id: string;
  proposerSessionId: string;
  proposerName: string;
  promote: boolean;
  slug: string;
  // '' = home-base, else a repo's absolute path.
  home: string;
  paddlerMd: string;
  memoryMd: string;
  basePaddlerMd?: string;
  createdAt: string;
}

// A paddler's collections (docs/orchestration.md, "Collections"). Local host only.
export interface CollectionSummary {
  name: string;
  count: number;
  updatedAt: number;
  // Hidden from other paddlers' reads.
  private: boolean;
}

export interface CollectionDoc {
  collection: string;
  id: string;
  data: unknown;
  revision: number;
  createdAt: number;
  updatedAt: number;
}

export interface CollectionsPage {
  collections: CollectionSummary[];
  docs?: CollectionDoc[];
  nextCursor?: string;
}

// A dashboard reads as its pinned paddler (slug). `paddler` selects a
// collection owner, and does not change the authenticated reader.
export type DashboardCollectionRead = { paddler?: string } & (
  | { op: 'list' }
  | { op: 'get'; collection: string; id: string }
  | { op: 'query'; collection: string; where?: Record<string, unknown>; orderBy?: string; limit?: number; cursor?: string }
);

// hostId routes a dashboard request to the paddler's host (omitted locally);
// that host checks the pin and applies its federation access policy.
export type DashboardRead = { slug: string; hostId?: string } & (
  | { op: 'view' }
  | ({ artifactId: string; revision: string } & DashboardCollectionRead)
);

// A pinned dashboard's change to one of its own paddler's collection
// documents, mirroring collection_put / collection_patch / collection_delete.
export type DashboardCollectionWrite = { collection: string; ifRevision?: number } & (
  | { op: 'put'; id?: string; data: Record<string, unknown> }
  | { op: 'patch'; id: string; merge: Record<string, unknown> }
  | { op: 'delete'; id: string }
);

export type DashboardWrite = { slug: string; hostId?: string; artifactId: string; revision: string } & DashboardCollectionWrite;

// A user-confirmed request from a pinned dashboard to start a session of its
// paddler. text is the prompt; name optionally names the session.
export interface DashboardSpawn {
  slug: string;
  hostId?: string;
  artifactId: string;
  revision: string;
  text: string;
  name?: string;
}

export type DashboardSpawnPhase = 'creating_session' | 'submitting_prompt' | 'prompt_queued';

export interface PaddlerCommit {
  sha: string;
  subject: string;
  at: string;
}

// One recent paddler inbox item (paddler_details). Times are RFC3339.
export interface PaddlerInboxEntry {
  id: string;
  kind: string;
  state: 'pending' | 'done' | 'failed' | 'discarded';
  claimed?: boolean;
  attempts?: number;
  lane: string;
  summary: string;
  // The session the item was handed to (possibly closed since). Absent
  // before that, and from older hosts.
  sessionId?: string;
  createdAt: string;
  // A pending item waiting out a retry delay.
  retryAt?: string;
  finishedAt?: string;
  // A failed item the user dismissed or a later run of its schedule
  // superseded: no longer counted as a failure.
  acknowledged?: boolean;
}

// A conversation thread a paddler session holds (paddler_details).
export interface PaddlerThread {
  thread: string;
  sessionId: string;
  live?: boolean;
  createdAt: string;
  lastActiveAt: string;
}

// A directory every session of the paddler may access outside its workspace.
export interface PaddlerFileGrant {
  path: string;
  createdAt: string;
}

export interface PaddlerDetails {
  inbox: PaddlerInboxEntry[];
  threads: PaddlerThread[];
  // Absent from hosts older than file grants.
  fileGrants?: PaddlerFileGrant[];
  // Live session id to when it last had a message. Absent from older hosts.
  lastMessages?: Record<string, string>;
}

export type TelegramAdminAction =
  | { action: 'status' | 'disconnect' | 'invite_group' }
  | { action: 'unlink_group'; chatId: number }
  | { action: 'default_group'; chatId: number; groupDefault: boolean }
  | { action: 'approvals'; approvals: boolean }
  | { action: 'connect'; botToken: string }
  | { action: 'invite'; person: string }
  | { action: 'unlink'; person: string };

export interface TelegramBotStatus {
  paddler: string;
  username: string;
  topics: boolean;
  links: { person: string; telegramName: string }[];
  // Permission requests and forms go to the owner's chat. Absent from older
  // hosts.
  approvals?: boolean;
  // Absent from hosts older than group chats.
  groups?: TelegramGroupStatus[];
  // How the dashboard opens from groups; only when it has one and is in one.
  // link works once state is ready; appUrl is what BotFather asks for.
  groupDashboard?: { state: 'ready' | 'setup' | 'unknown'; link: string; appUrl: string };
}

export interface TelegramGroupStatus {
  chatId: number;
  title: string;
  // Main-chat messages that address no bot go to this paddler.
  default: boolean;
}

export interface TelegramInvite {
  link: string;
  // Group invites: authorizes the group when sent there, as the link does.
  // Absent from older hosts.
  command?: string;
  expiresAt: string;
}

export interface TelegramAdminResult {
  bots: TelegramBotStatus[];
  invite?: TelegramInvite;
}

// Who started a session, or asked it for work (docs/session-overview.md,
// "Lineage"), and how: see internal/lineage for the kinds.
export interface LineageSource {
  kind: string;
  /** Node ID of the asker's host; absent for the host that recorded this. */
  host?: string;
  /** The messaging endpoint that asked: a session ID, paddler:<slug> or user:<handle>. */
  agent?: string;
  /** The session behind it, as its own host knows it. */
  session?: string;
  name?: string;
  threadId?: string;
  messageId?: string;
}

export interface SessionOrigin extends LineageSource {
  /** Current name of `session` when it is on the recording host. */
  sessionName?: string;
  /** Unix milliseconds. */
  at: number;
}

export interface SessionRequest extends SessionOrigin {
  /** The request's event in the transcript, and the turn that handled it. */
  seq: number;
  promptId: string;
}

export interface StartedSession {
  sessionId: string;
  name: string;
  kind: string;
  at: number;
  closed?: boolean;
}

export interface SessionLineage {
  /** Absent for a session started before this was recorded. */
  origin?: SessionOrigin;
  /** Sessions it started on its own host. */
  started: StartedSession[];
  /** The latest requests, newest first; requestCount counts them all. */
  requests: SessionRequest[];
  requestCount: number;
}

// Someone other than the owner who may message paddlers on a host.
export interface PersonInfo {
  handle: string;
  name?: string;
  // Slugs of the paddlers the person may message.
  paddlers: string[];
  createdAt: string;
}

// Which agent an invite links: a session of the host, or a paddler (its
// primary session, whichever that is).
export type InviteAgent = { sessionId: string } | { slug: string };

// Budgets are messages per hour as the host asked sees them: budgetIn from
// the peer, budgetOut to it. Absent = the default, or the issuer's on redeem.
export interface InviteTerms {
  budgetIn?: number;
  budgetOut?: number;
  lifetimeSec?: number;
}

export interface InviteAddress extends AgentAddress {
  // The mention that reaches it.
  ref?: string;
}

// A new invite with what redeems it: one of ticket and phrase. Hosts before
// v0.129 know only tickets.
export interface CreatedInvite {
  ticket?: string;
  phrase?: string;
  invite: InviteInfo;
}

// An invite to an agent on a host outside the fleet, and the link it became
// once redeemed (docs/federation.md, "Agent invites"). Times are Unix ms.
export interface InviteInfo {
  id: string;
  role: 'issuer' | 'importer';
  state: 'issued' | 'active' | 'ended';
  endReason?: string;
  agent: InviteAddress;
  peer?: InviteAddress;
  // The name the peer's host gives itself; unverified.
  peerHostName?: string;
  peerEndpoint?: string;
  budgetIn: number;
  budgetOut: number;
  createdAt: number;
  redeemedAt?: number;
  expiresAt: number;
  // When an unredeemed invite stops working, if before expiresAt.
  redeemBy?: number;
  endedAt?: number;
  // How the peer is reached; absent before the first connection.
  path?: LinkPath;
  // The peer has not been told yet that the link ended.
  peerUnaware?: boolean;
  // The host whose user's mention made the link; absent for an invite.
  introducedBy?: string;
  // When the other host last checked an unredeemed ticket.
  checkedAt?: number;
}

// An invite a held message waits for. token is the start of its ID, as
// mentioned. One that is no longer stored has ended and has an empty id.
export type HeldInvite = InviteInfo & { token: string };

// A message the daemon sends once every invite it mentions is redeemed
// (docs/federation.md, "Agent invites"): a prompt, or a quick send to slug.
export interface HeldMessage {
  id: string;
  sessionId?: string;
  slug?: string;
  state: 'waiting' | 'sending' | 'failed' | 'done';
  error?: string;
  text?: string;
  blocks?: PromptBlock[];
  files?: { name: string; mimeType: string; size: number }[];
  createdAt: number;
  // Empty once delivery has started.
  invites: HeldInvite[];
}

export interface InvitePreview {
  id: string;
  peer: AgentAddress;
  peerHostName?: string;
  peerEndpoint: string;
  budgetIn: number;
  budgetOut: number;
  expiresAt: number;
  actsForOwner: boolean;
}

export type HostLinkLevel = 'none' | 'view' | 'message' | 'operate' | 'admin';

// What a host link allows, seen from the host that was asked.
export interface HostLinkAccess {
  // What that host may do on the other one.
  access: HostLinkLevel;
  // What the other one may do on it.
  grants: HostLinkLevel;
}

// A pairing of two hosts, or the ticket for one (docs/federation.md, "Host
// links"). Times are Unix ms.
export interface HostLinkInfo extends HostLinkAccess {
  id: string;
  // The asked host's own key, which the peer's user sees.
  endpoint?: string;
  role: 'issuer' | 'importer';
  // Of a move (see replaces), also: 'offered' waits for the user of the asked
  // host, 'accepted' until the new link works. Of a pairing by phrase, also:
  // 'claimed' waits for the issuer's user, 'confirmed' for the other host.
  state: 'issued' | 'offered' | 'accepted' | 'claimed' | 'confirmed' | 'active' | 'ended';
  endReason?: string;
  // The link takes the place of the fleet link with this parent or child.
  replaces?: 'parent' | 'child';
  // Absent until the ticket is redeemed, except in a move.
  peerHost?: string;
  // What the asked host calls it.
  peerName?: string;
  // The name it gives itself; unverified.
  peerHostName?: string;
  peerEndpoint?: string;
  createdAt: number;
  // Until the link is active; it then has no deadline.
  expiresAt?: number;
  pairedAt?: number;
  endedAt?: number;
  path?: LinkPath;
  // The peer has not been told yet of a change made here.
  peerUnaware?: boolean;
}

// The asked host's link with its parent or a direct child. Like the hosts of
// the fleet, it can have the level 'directory': reach agents, see nothing.
export interface TreeLinkInfo {
  peerHost: string;
  peerName: string;
  side: 'parent' | 'child';
  connected: boolean;
  access: HostLinkLevel | 'directory';
  grants: HostLinkLevel | 'directory';
  // The names of the hosts reached through it.
  behind?: string[];
  // Of a child: when it was last connected, and whether the asked host's
  // configuration names it, so that it cannot be removed.
  lastSeen?: number;
  dialed?: boolean;
}

export interface HostLinkList {
  links: HostLinkInfo[];
  treeLinks: TreeLinkInfo[];
}

// What a pairing ticket offers: the most either host may get.
export interface HostPreview extends HostLinkAccess {
  id: string;
  peerHost: string;
  peerHostName?: string;
  peerEndpoint: string;
  expiresAt: number;
  // The two hosts are paired already, and this would replace that link.
  replaces?: boolean;
  // The other host's user has to agree before the link starts.
  confirm?: boolean;
}

// A new pairing ticket, or the phrase that was asked for instead.
export interface CreatedPairing {
  ticket?: string;
  phrase?: string;
  link: HostLinkInfo;
}

export interface RelaySettings {
  // Iroh's public relays.
  public: boolean;
  custom: string[];
}

export interface RelayStatus extends RelaySettings {
  // This build can use invites at all.
  available: boolean;
  running: boolean;
  // Relays the endpoint is connected to.
  connected?: string[];
  error?: string;
  endpointId?: string;
}

export type PeopleAdminAction =
  | { action: 'list' }
  | { action: 'add'; person: string; name?: string }
  | { action: 'grant' | 'revoke' | 'remove'; person: string };

export type DashboardLevel = 'none' | 'view' | 'edit';

// Who besides the owner may use a paddler's dashboard, and with which
// collections.
export interface DashboardAccess {
  // By handle; people not listed have no access.
  levels: Record<string, 'view' | 'edit'>;
  collections: { paddler: string; name: string; allowed: boolean }[];
}

export type DashboardAccessAction =
  | { action: 'status' }
  | { action: 'set_level'; person: string; dashboardLevel: DashboardLevel }
  | { action: 'set_collection'; paddler: string; collection: string; allowed: boolean };

export interface PaddlerCreateInput {
  slug: string;
  name: string;
  card?: string;
  charter: string;
  // Repo absolute path; omitted = home-base.
  home?: string;
  workspaces?: string[];
  defaultRepo?: string;
  profile?: string;
  permissionMode?: string;
  sessionPolicy?: PaddlerSessionPolicy;
  memory?: string;
}

// Proactive orchestration (docs/orchestration.md, "Step 3 design").
export type OrchEventKind = 'session_idle' | 'session_requires_action' | 'turn_ended' | 'message_received' | 'script_reported' | 'timer_fired' | 'collection_changed' | 'proposal_decided' | 'rate_limited' | 'turn_card_changed'
  | 'automation_job_broken' | 'automation_job_drifted' | 'automation_job_suppressed' | 'automation_job_wake_failed' | 'automation_job_events_failed' | 'automation_job_update' | 'source_update_diverged';

export interface OrchMatch {
  kind: OrchEventKind;
  // Exact equality; all must hold.
  fields?: Record<string, string>;
  // 'own' | 'any' | 'session:<id>' | 'paddler:<slug>' | 'repo:<abs>'.
  scope?: string;
  // Script subscriptions only: another host's name or node ID, or 'any'.
  // Unset means this host.
  host?: string;
  // OR of AND-groups of whole tokens, case-insensitive.
  keywords?: string[][];
}

export type TriggerAction =
  | { type: 'wake_paddler'; slug: string; prompt?: string }
  | { type: 'prompt_session'; sessionId: string; prompt: string }
  | { type: 'run_script'; repo: string; script: string; args?: string[] }
  | { type: 'notify'; title: string; message?: string };

export interface TriggerSpec {
  name: string;
  match: OrchMatch;
  action: TriggerAction;
  debounceSec?: number;
  maxPerHour?: number;
}

export type TriggerStatus = 'proposed' | 'active' | 'paused' | 'escalated';

export interface TriggerView extends TriggerSpec {
  id: string;
  // Paddler slug or 'user'.
  owner: string;
  status: TriggerStatus;
  // Effective values.
  debounceSec: number;
  maxPerHour: number;
  reason?: string;
  proposerSessionId?: string;
  proposerName?: string;
  // Declared in the owner paddler's paddler.md wake block: pause only;
  // removing it from the file deletes it.
  declared?: boolean;
  // On a proposal: the trigger approval updates in place (same id, status
  // and fire history).
  replaces?: string;
  // RFC3339.
  createdAt: string;
  lastFiredAt?: string;
  firesLastHour: number;
  pendingCount: number;
}

export interface TimerView {
  id: string;
  paddler: string;
  note: string;
  // RFC3339.
  fireAt: string;
  status: 'armed' | 'fired' | 'cancelled';
  createdAt: string;
}

// A schedule declared in a paddler's paddler.md wake block.
export interface ScheduleView {
  paddler: string;
  name: string;
  cron: string;
  timezone?: string;
  note: string;
  // RFC3339.
  nextAt: string;
  lastAt?: string;
}

export interface IntentView {
  id: string;
  paddler: string;
  description: string;
  match: OrchMatch;
  action: 'inject' | 'wake';
  status: 'armed' | 'fired' | 'done' | 'expired' | 'cancelled';
  fires: number;
  maxFires: number;
  cooldownSec: number;
  // RFC3339.
  lastFiredAt?: string;
  expiresAt: string;
  createdAt: string;
}

export type TriggerActionVerb = 'pause' | 'resume' | 'delete';

export interface WorkspaceEntry {
  path: string;
  isDir: boolean;
}

// A latency observation the browser reports so it appears in the daemon log.
export interface ClientDiag {
  kind: 'slow_command' | 'slow_rtt' | 'link_recovered' | 'link_switched' | 'slow_action' | 'long_task' | 'document_scrolled' | 'viewport';
  command?: string;
  corrId?: string;
  latencyMs?: number;
  queuedMs?: number;
  bufferedBytes?: number;
  rttMs?: number;
  staleMs?: number;
  visible?: boolean;
  detail?: string;
}

// A file attached to a quick_send, uploaded first to POST /api/quick-send/uploads.
export interface QuickSendAttachment {
  name: string;
  mimeType: string;
  uploadId: string;
}

export type ClientMsg =
  | { t: 'ping'; corrId: string }
  | { t: 'client_diag'; diag: ClientDiag }
  | { t: 'subscribe'; sessionId: string; channels?: Channel[]; sinceSeq?: number; corrId?: string; pagedReplay?: boolean; browserId?: string; surface?: BrowserSurface; transcriptTail?: number; stateSnapshot?: boolean }
  | { t: 'unsubscribe'; sessionId: string; channels?: Channel[]; corrId?: string }
  | { t: 'prompt'; requestId?: string; sessionId: string; text?: string; blocks?: PromptBlock[]; corrId?: string }
  | { t: 'steer'; requestId?: string; sessionId: string; text?: string; blocks?: PromptBlock[]; includeQueue?: boolean; corrId?: string }
  | { t: 'aside'; requestId?: string; sessionId: string; text: string; corrId?: string }
  | { t: 'remove_queued_prompt'; sessionId: string; promptId: string; corrId?: string }
  | { t: 'clear_prompt_queue'; sessionId: string; corrId?: string }
  | { t: 'set_rate_limit_auto_continue'; sessionId: string; enabled: boolean; message?: string; corrId?: string }
  | { t: 'add_annotation'; sessionId: string; seq: number; role: string; quote: string; comment: string; corrId?: string }
  | { t: 'update_annotation'; sessionId: string; id: string; comment: string; corrId?: string }
  | { t: 'delete_annotation'; sessionId: string; id: string; corrId?: string }
  | { t: 'clear_annotations'; sessionId: string; corrId?: string }
  | { t: 'interrupt_and_clear_queue'; sessionId: string; corrId?: string }
  | { t: 'input'; sessionId: string; bytesB64: string; corrId?: string }
  | { t: 'resize'; sessionId: string; cols: number; rows: number; corrId?: string }
  | { t: 'permission_response'; sessionId: string; reqId: string; optionId: string; corrId?: string }
  | { t: 'elicitation_response'; sessionId: string; reqId: string; action: ElicitationAction; content?: ElicitationContent; corrId?: string }
  | { t: 'interrupt'; sessionId: string; corrId?: string }
  // Delivers text (or, without it, the child's latest reply) from a subagent
  // child session to its parent and wakes the parent.
  | { t: 'subagent_send_to_parent'; sessionId: string; text?: string; corrId?: string }
  | { t: 'set_mode'; sessionId: string; modeId: string; corrId?: string }
  | { t: 'set_config_option'; sessionId: string; configId: string; value: string | boolean; corrId?: string }
  | { t: 'set_audio_enabled'; sessionId: string; enabled: boolean; corrId?: string }
  | { t: 'set_audio_focus'; sessionId: string; focused: boolean; corrId?: string }
  | { t: 'set_audio_position'; sessionId: string; seq: number; positionMs: number; corrId?: string }
  | { t: 'spawn_agent'; spec: SpawnSpec; corrId?: string }
  | { t: 'list_attention'; corrId?: string }
  | { t: 'system_notification_action'; notificationId: string; action: string; corrId?: string }
  | ({ t: 'attention_update'; notificationId: string; corrId?: string } & AttentionUpdate)
  | { t: 'list_agent_distributions'; hostId?: string; corrId?: string }
  | { t: 'install_agent_distribution'; agent: string; version: string; hostId?: string; corrId?: string }
  // Agent profile (ID or name; '' clears it) spawned to rebase a tracked ACP fork.
  | { t: 'set_acp_fork_rebase_profile'; profile: string; hostId?: string; corrId?: string }
  | { t: 'list_mcp_servers'; corrId?: string }
  | { t: 'begin_mcp_auth'; id: string; origin: string; corrId?: string }
  | { t: 'sign_out_mcp_server'; id: string; corrId?: string }
  | { t: 'recheck_mcp_server'; id: string; corrId?: string }
  | { t: 'get_spawn_options'; agent: string; harness?: string; acpArgs?: string[]; cwd: string; hostId?: string; corrId?: string }
  | { t: 'capture_snapshot'; sessionId: string; browserId?: string; name: string; corrId?: string }
  | { t: 'list_snapshots'; hostId?: string; corrId?: string }
  | { t: 'delete_snapshot'; id: string; corrId?: string }
  | { t: 'list_profiles'; project?: string; all?: boolean; hostId?: string; corrId?: string }
  | { t: 'new_repo_session_targets'; hostId?: string; corrId?: string }
  | { t: 'rename_profile'; id: string; name: string; project?: string; corrId?: string }
  | { t: 'forget_profile'; id: string; project: string; hostId?: string; corrId?: string }
  | { t: 'rename_agent'; sessionId: string; name: string; corrId?: string }
  // Accepts (renames to) or dismisses an agent's pending auto-title suggestion.
  | { t: 'resolve_name_suggestion'; sessionId: string; accept: boolean; corrId?: string }
  | { t: 'generate_agent_name'; sessionId: string; corrId?: string }
  // Acknowledges completed turns through seq on every UI (and federation parent).
  | { t: 'mark_session_read'; sessionId: string; seq: number; corrId?: string }
  // Sets this daemon's display name for a host; "" restores the reported name.
  | { t: 'rename_host'; hostId: string; name: string; corrId?: string }
  | { t: 'reorder_session'; sessionId: string; targetSessionId: string; after: boolean; corrId?: string }
  | { t: 'delete_profile'; id: string; project?: string; corrId?: string }
  | { t: 'get_close_preview'; sessionId: string; corrId?: string }
  | { t: 'get_diff'; sessionId: string; corrId?: string }
  | { t: 'close_agent'; sessionId: string; force?: boolean; deleteWorktree?: boolean; deinitSubmodules?: boolean; corrId?: string }
  | { t: 'list_cleanup'; idleHours?: number; hostId?: string; corrId?: string }
  | { t: 'cleanup_disk_usage'; path: string; hostId?: string; corrId?: string }
  | { t: 'cleanup_action'; action: 'archive' | 'delete'; sessionId?: string; path?: string; acceptLoss?: string; hostId?: string; corrId?: string }
  | { t: 'list_paddlers'; hostId?: string; corrId?: string }
  | ({ t: 'paddler_create'; hostId?: string; corrId?: string } & PaddlerCreateInput)
  | { t: 'paddler_register'; home: string; hostId?: string; corrId?: string }
  | { t: 'paddler_action'; slug: string; action: PaddlerAction; hostId?: string; corrId?: string }
  | { t: 'paddler_rename'; slug: string; newSlug: string; hostId?: string; corrId?: string }
  | { t: 'paddler_reorder'; slug: string; targetSlug: string; after: boolean; hostId?: string; corrId?: string }
  | { t: 'paddler_files'; slug: string; hostId?: string; corrId?: string }
  | { t: 'paddler_update'; slug: string; paddlerMd?: string; memoryMd?: string; hostId?: string; corrId?: string }
  | { t: 'paddler_settings'; slug: string; settings: PaddlerSettings; hostId?: string; corrId?: string }
  | { t: 'paddler_history'; slug: string; hostId?: string; corrId?: string }
  | { t: 'paddler_details'; slug: string; hostId?: string; corrId?: string }
  | ({ t: 'telegram_admin'; slug: string; hostId?: string; corrId?: string } & TelegramAdminAction)
  | ({ t: 'people_admin'; slug: string; hostId?: string; corrId?: string } & PeopleAdminAction)
  // phrase asks for a phrase instead of a ticket.
  | ({ t: 'invite_create'; phrase?: boolean; hostId?: string; corrId?: string } & InviteAgent & InviteTerms)
  // ticket may be a phrase, here and in invite_redeem.
  | { t: 'invite_check'; ticket: string; hostId?: string; corrId?: string }
  | ({ t: 'invite_redeem'; ticket: string; alias?: string; hostId?: string; corrId?: string } & InviteAgent & InviteTerms)
  // Without an agent, every invite of the host.
  | { t: 'invite_list'; sessionId?: string; slug?: string; hostId?: string; corrId?: string }
  | { t: 'invite_revoke'; inviteId: string; hostId?: string; corrId?: string }
  // id makes a repeat harmless. attachments and settings are for quick sends.
  | ({ t: 'hold_message'; id: string; text?: string; blocks?: PromptBlock[]; attachments?: QuickSendAttachment[]; settings?: PaddlerSettings; hostId?: string; corrId?: string } & InviteAgent)
  | { t: 'held_messages'; hostId?: string; corrId?: string }
  | { t: 'held_remove'; id: string; hostId?: string; corrId?: string }
  // Ties the mention heldToken to another invite, or retries a failed message.
  | { t: 'held_resume'; id: string; heldToken?: string; inviteId?: string; hostId?: string; corrId?: string }
  | ({ t: 'host_pair_create'; phrase?: boolean; hostId?: string; corrId?: string } & HostLinkAccess)
  | { t: 'host_pair_check'; ticket: string; hostId?: string; corrId?: string }
  | ({ t: 'host_pair_redeem'; ticket: string; hostId?: string; corrId?: string } & HostLinkAccess)
  | { t: 'host_pair_confirm'; hostLinkId: string; hostId?: string; corrId?: string }
  | { t: 'host_links'; hostId?: string; corrId?: string }
  | { t: 'host_link_access'; hostLinkId: string; grants: HostLinkLevel; hostId?: string; corrId?: string }
  | { t: 'host_link_unpair'; hostLinkId: string; hostId?: string; corrId?: string }
  | ({ t: 'host_move'; peerHost: string; hostId?: string; corrId?: string } & HostLinkAccess)
  // Forgets a direct child.
  | { t: 'host_remove'; peerHost: string; hostId?: string; corrId?: string }
  // Without relays, only reads them.
  | { t: 'relay_settings'; relays?: RelaySettings; hostId?: string; corrId?: string }
  | ({ t: 'dashboard_access'; slug: string; hostId?: string; corrId?: string } & DashboardAccessAction)
  | { t: 'paddler_revert'; slug: string; sha: string; hostId?: string; corrId?: string }
  | { t: 'paddler_promote'; sessionId: string; hostId?: string; corrId?: string }
  | { t: 'paddler_proposal_resolve'; id: string; approve: boolean; paddlerMd?: string; memoryMd?: string; hostId?: string; corrId?: string }
  // Without id, dismisses every failed inbox item of the paddler.
  | { t: 'paddler_inbox_dismiss'; slug: string; inboxKind?: string; id?: string; hostId?: string; corrId?: string }
  | { t: 'paddler_file_grant_revoke'; slug: string; path: string; hostId?: string; corrId?: string }
  | { t: 'list_orchestration'; hostId?: string; corrId?: string }
  | { t: 'quick_send'; id: string; slug: string; text: string; attachments?: QuickSendAttachment[]; hostId?: string; corrId?: string }
  // A quick_send that starts a session of its own with these settings.
  | { t: 'quick_send_launch'; id: string; slug: string; text: string; settings: PaddlerSettings; attachments?: QuickSendAttachment[]; hostId?: string; corrId?: string }
  | { t: 'quick_send_states'; ids: string[]; hostId?: string; corrId?: string }
  | { t: 'get_quick_send'; corrId?: string }
  | { t: 'set_quick_send_default'; target: string; corrId?: string }
  | { t: 'quick_send_used'; target: string; corrId?: string }
  // spec replaces the proposed spec when approving (the user's edit).
  | { t: 'trigger_resolve'; id: string; approve: boolean; spec?: TriggerSpec; hostId?: string; corrId?: string }
  | { t: 'trigger_action'; id: string; action: TriggerActionVerb; hostId?: string; corrId?: string }
  | { t: 'timer_cancel'; id: string; hostId?: string; corrId?: string }
  | { t: 'intent_cancel'; id: string; hostId?: string; corrId?: string }
  | { t: 'list_collections'; slug: string; collection?: string; cursor?: string; corrId?: string }
  | ({ t: 'dashboard_read'; corrId: string } & DashboardRead)
  | ({ t: 'dashboard_write'; corrId: string } & DashboardWrite)
  | ({ t: 'dashboard_spawn'; corrId: string } & DashboardSpawn)
  | { t: 'merge_back'; sessionId: string; mode: 'merge' | 'pr'; corrId?: string }
  | { t: 'browser_control'; sessionId: string; browserId?: string; action: 'grab' | 'release'; corrId?: string }
  | { t: 'restart_browser'; sessionId: string; browserId?: string; snapshotId?: string; corrId?: string }
  // Which browser instance this client watches; independent of the agent's target.
  | { t: 'browser_view'; sessionId: string; browserId: string; surface?: BrowserSurface; corrId?: string }
  | { t: 'close_browser_instance'; sessionId: string; browserId: string; corrId?: string }
  | { t: 'dismiss_takeover'; sessionId: string; reqId: string; corrId?: string }
  // Answers a secret_request; secret is the typed value, when the usage needs one.
  | { t: 'resolve_secret'; sessionId: string; reqId: string; action: 'approve' | 'deny'; secret?: string; corrId?: string }
  // Answers a JavaScript dialog; event.text is the prompt reply.
  | { t: 'browser_dialog'; sessionId: string; browserId?: string; action: 'accept' | 'dismiss'; event: { targetId: string; text?: string }; corrId?: string }
  // always, on approve, also pre-approves later requests from the same profile.
  | { t: 'resolve_browser_instance'; sessionId: string; id: string; action: 'approve' | 'deny'; snapshotId?: string; always?: boolean; corrId?: string }
  // Moves a browser between Tandem's mirrored view and a native desktop window.
  | { t: 'set_browser_window'; sessionId: string; browserId: string; window: BrowserWindowMode; corrId?: string }
  // Adds (enabled) or removes a standing approval; snapshotId '' means fresh.
  | { t: 'set_browser_grant'; sessionId: string; snapshotId: string; enabled: boolean; corrId?: string }
  | { t: 'restart_harness'; sessionId: string; corrId?: string }
  // Starts a new agent on a conversation-only fork of sessionId (workspace is
  // shared, not rolled back). seq anchors it to a user message; edit replaces
  // that message with blocks instead of keeping its turn.
  | { t: 'fork_session'; sessionId: string; seq?: number; edit?: boolean; blocks?: PromptBlock[]; corrId?: string }
  | { t: 'browser_input'; sessionId: string; browserId?: string; event: BrowserInputWire; corrId?: string }
  | { t: 'browser_pages' | 'browser_select_page' | 'browser_new_page' | 'browser_close_page'; sessionId: string; browserId?: string; event?: { targetId: string }; corrId?: string }
  | { t: 'list_dirs'; hostId?: string; corrId?: string }
  | { t: 'list_workspace_entries'; sessionId: string; path: string; corrId?: string }
  // Quick send: entries under the repository a paddler's sessions start in.
  | { t: 'list_workspace_entries'; paddler: string; hostId?: string; path: string; corrId?: string }
  | { t: 'list_git_refs'; repo: string; hostId?: string; corrId?: string }
  | { t: 'list_agents'; corrId?: string }
  | { t: 'list_agent_catalog'; hostId?: string; corrId?: string }
  | { t: 'list_hosts'; corrId?: string }
  | { t: 'list_host_metrics'; hostId?: string; sinceSeq?: number; limit?: number; maxPoints?: number; corrId?: string }
  | { t: 'list_sessions'; hostId?: string; corrId?: string }
  | { t: 'list_artifacts'; hostId?: string; limit?: number; corrId?: string }
  | { t: 'list_artifact_revisions'; artifactId: string; hostId?: string; corrId?: string }
  | { t: 'list_automation'; repositoryId?: string; hostId?: string; corrId?: string }
  | { t: 'set_automation_enabled'; id: string; enabled: boolean; hostId?: string; corrId?: string }
  | { t: 'delete_automation_job' | 'sync_automation_job' | 'run_automation_job'; id: string; reviewToken?: string; hostId?: string; corrId?: string }
  // textOnly skips the slower semantic search; searchId names the search for cancel_search.
  | { t: 'search_sessions'; query: string; limit?: number; maxHitsPerSession?: number; textOnly?: boolean; searchId?: string; hostId?: string; corrId?: string }
  | { t: 'cancel_search'; searchId: string; hostId?: string; corrId?: string }
  | { t: 'refresh_history'; agent: string; reindex?: boolean; corrId?: string }
  | { t: 'history_status'; agent?: string; corrId?: string }
  | { t: 'embedding_status'; hostId?: string; corrId?: string }
  | { t: 'inference_settings'; hostId?: string; corrId?: string }
  | { t: 'inference_usage'; hostId?: string; days: InferenceUsageDays; groupBy: InferenceUsageGrouping; corrId?: string }
  | { t: 'resume_session'; externalSessionId: string; source: ResumableSession['source']; agent: string; cwd?: string; hostId?: string; corrId?: string }
  | { t: 'enter_terminal'; sessionId: string; interrupt?: boolean; corrId?: string }
  | { t: 'leave_terminal'; sessionId: string; corrId?: string }
  | { t: 'shell_open'; sessionId: string; cols: number; rows: number; corrId?: string }
  // Run the agent's terminal sign-in method in the Terminal tab (ACP auth).
  | { t: 'auth_terminal'; sessionId: string; methodId: string; cols: number; rows: number; corrId?: string }
  | { t: 'shell_input'; sessionId: string; bytesB64: string; corrId?: string }
  | { t: 'shell_resize'; sessionId: string; cols: number; rows: number; corrId?: string }
  | { t: 'shell_close'; sessionId: string; corrId?: string }
  | { t: 'session_lineage'; sessionId: string; hostId?: string; corrId?: string }
  // The sessions on a host that session `from` (possibly on another) started.
  | { t: 'sessions_started_by'; from: AgentAddress; hostId?: string; corrId?: string }
  // Agent messaging (docs/agent-messaging.md). sessionId is the host-local
  // recipient session; hostId routes to the host that owns it (omitted = local).
  | { t: 'list_agent_links'; sessionId: string; hostId?: string; corrId?: string }
  | { t: 'set_agent_link'; sessionId: string; link: AgentLinkInput; hostId?: string; corrId?: string }
  | { t: 'delete_agent_link' | 'delete_session_link'; sessionId: string; from: AgentAddress; hostId?: string; corrId?: string }
  | { t: 'set_agent_listed'; sessionId: string; listed: boolean; hostId?: string; corrId?: string }
  | { t: 'get_messaging_state'; hostId?: string; corrId?: string }
  // Which session sent ('out') or was given ('in') a message; acks its sessionId.
  | { t: 'find_message_session'; id: string; direction: 'in' | 'out'; hostId?: string; corrId?: string }
  | { t: 'set_messaging_paused'; paused: boolean; hostId?: string; corrId?: string };

export interface BrowserInputWire {
  kind: 'mousemove' | 'mousedown' | 'mouseup' | 'click' | 'wheel' | 'keydown' | 'keyup' | 'text' | 'navigate' | 'back' | 'forward' | 'reload';
  url?: string;
  x?: number;
  y?: number;
  button?: 'left' | 'middle' | 'right';
  buttons?: number;
  clickCount?: number;
  deltaX?: number;
  deltaY?: number;
  key?: string;
  code?: string;
  keyCode?: number;
  autoRepeat?: boolean;
  /** CDP modifier bitmask: Alt=1, Ctrl=2, Meta=4, Shift=8. */
  modifiers?: number;
  text?: string;
  /** 'display' targets the whole private display instead of the page. */
  surface?: BrowserSurface;
}

/** What the Browser pane streams: the page, or the browser's whole display. */
export type BrowserSurface = 'display';

export interface BrowserPages {
  pages: { targetId: string; title: string; url: string }[];
  selectedTargetId: string;
  canGoBack: boolean;
  canGoForward: boolean;
}

export type ServerMsg =
  | { t: 'browser_pages'; sessionId: string; browserId?: string; data: BrowserPages; error?: string; corrId?: string }
  | { t: 'pong'; corrId?: string }
  | { t: 'snapshot_start' | 'snapshot_end'; sessionId: string; replayId: string }
  | { t: 'snapshot_chunk'; sessionId: string; replayId: string; data: string }
  | { t: 'snapshot'; sessionId: string; seq: number; transcript: { seq: number; ts?: number; event: WireEvent }[]; status: SessionStatus; controlMode: ControlMode; pendingApprovals: Approval[]; queuedPrompts: QueuedPrompt[]; annotations?: Annotation[]; audioReadySeqs?: number[]; audioReady?: { seq: number; durationMs: number }[]; audioPosition?: { seq: number; positionMs: number; updatedAt: number }; partial?: boolean }
  | { t: 'audio_position'; sessionId: string; seq: number; positionMs: number; updatedAt: number }
  | { t: 'prompt_queue'; sessionId: string; queuedPrompts: QueuedPrompt[] }
  | { t: 'annotations'; sessionId: string; annotations: Annotation[] }
  // ts is when the daemon recorded the event (Unix ms); older hosts omit it.
  | { t: 'event'; sessionId: string; seq: number; ts?: number; event: WireEvent }
  | { t: 'ack'; corrId?: string; ok?: boolean; sessionId?: string; ref?: string; error?: string; promptId?: string; disposition?: 'started' | 'queued' | 'steered'; position?: number; cleared?: number; state?: string }
  | { t: 'spawn_progress'; corrId?: string; phase: string }
  // A phase of the `@new-repo-session:` spawns a prompt asked for; resent
  // periodically while it lasts.
  | { t: 'prompt_progress'; corrId?: string; sessionId: string; phase: string }
  | { t: 'agent_closed'; sessionId: string }
  // A remote host reconnected and dropped these subscriptions; subscribe again.
  | { t: 'resubscribe'; hostId: string; sessionIds: string[] }
  | { t: 'agents'; corrId?: string; agents: SessionSummary[]; agentId?: string }
  | { t: 'agent_catalog'; corrId?: string; catalog: AgentCatalog; hostId?: string }
  | { t: 'hosts'; corrId?: string; hosts: FederationHost[] }
  | { t: 'host_metrics'; corrId?: string; hostId?: string; metrics: HostMetric[]; error?: string }
  | { t: 'embedding_status'; corrId?: string; status: EmbeddingStatus }
  | { t: 'inference_settings'; corrId?: string; settings: InferenceSettings }
  | { t: 'inference_usage'; corrId?: string; usage: InferenceUsageReport }
  | { t: 'artifacts'; corrId?: string; hostId?: string; artifacts?: GalleryArtifact[]; error?: string }
  | { t: 'artifact_revisions'; corrId?: string; hostId?: string; artifactId?: string; revisions?: ArtifactRevisionInfo[]; error?: string }
  | { t: 'attention_feed'; corrId?: string; items: AttentionItem[] }
  | { t: 'agent_distributions'; corrId?: string; adapters?: ManagedAdapter[]; rebaseProfile?: string; error?: string; hostId?: string }
  | { t: 'mcp_servers'; corrId?: string; servers?: McpServerStatus[]; error?: string }
  | { t: 'mcp_auth_url'; corrId?: string; url?: string; error?: string }
  | { t: 'dirs'; corrId?: string; dirs: RepoInfo[]; refreshing?: boolean; hostId?: string }
  | { t: 'workspace_entries'; corrId?: string; entries?: WorkspaceEntry[]; error?: string }
  | { t: 'git_refs'; corrId?: string; refs?: GitRefInfo[]; error?: string; hostId?: string }
  | { t: 'spawn_options'; corrId?: string; options?: SpawnOptions; error?: string; hostId?: string }
  | { t: 'snapshots'; corrId?: string; snapshots?: BrowserSnapshot[]; captured?: BrowserSnapshot; error?: string; hostId?: string }
  | { t: 'profiles'; corrId?: string; profiles?: Profile[]; recent?: string[]; recentByProject?: Record<string, string[]>; project?: string; error?: string; hostId?: string }
  | ({ t: 'new_repo_session_targets'; corrId?: string; error?: string; hostId?: string } & Partial<NewRepoSessionTargets>)
  | { t: 'close_preview'; corrId?: string; preview?: ClosePreview; error?: string }
  | { t: 'diff'; corrId?: string; diff?: WorkspaceDiff; error?: string }
  | { t: 'cleanup_list'; corrId?: string; report?: CleanupReport; error?: string }
  | { t: 'cleanup_disk_usage'; corrId?: string; path?: string; usage?: CleanupDiskUsage; error?: string }
  // A reply to list_paddlers (corrId) or a host's own change broadcast (none).
  | { t: 'paddlers'; corrId?: string; hostId?: string; paddlers: PaddlerView[]; available: AvailablePaddler[]; proposals: PaddlerProposal[] }
  // A reply to list_orchestration (corrId) or the daemon's change broadcast (none).
  | { t: 'orchestration'; corrId?: string; hostId?: string; triggers: TriggerView[]; timers: TimerView[]; intents: IntentView[]; schedules?: ScheduleView[] }
  // Quick-send target preferences of the daemon sending it; hostId set = a
  // federated host's, which this browser ignores.
  | { t: 'quick_send_prefs'; corrId?: string; hostId?: string; default?: string; recent?: Record<string, number> }
  // outcome: done | failed | retry | paused | discarded.
  | { t: 'quick_send_status'; hostId?: string; id: string; slug: string; outcome: string }
  // Inbox state per known id; ids the host has no item for are absent.
  | { t: 'quick_send_states'; corrId?: string; hostId?: string; states?: Record<string, string> }
  | { t: 'paddler_files'; corrId: string; hostId?: string; slug: string; paddlerMd: string; memoryMd: string }
  | { t: 'paddler_history'; corrId: string; hostId?: string; slug: string; commits: PaddlerCommit[] }
  | { t: 'paddler_details'; corrId: string; hostId?: string; slug: string; inbox: PaddlerInboxEntry[]; threads: PaddlerThread[]; fileGrants?: PaddlerFileGrant[]; lastMessages?: Record<string, string> }
  | ({ t: 'telegram_admin'; corrId: string; error?: string } & Partial<TelegramAdminResult>)
  | { t: 'people_admin'; corrId: string; people?: PersonInfo[] }
  | { t: 'dashboard_access'; corrId: string; access: DashboardAccess }
  | { t: 'session_lineage'; corrId: string; sessionId: string; lineage: SessionLineage }
  | { t: 'sessions_started'; corrId: string; started: StartedSession[] }
  | ({ t: 'collections'; corrId: string; slug: string; collection?: string } & CollectionsPage)
  | { t: 'dashboard_read_result'; corrId: string; result?: unknown; error?: string }
  | { t: 'dashboard_write_result'; corrId: string; result?: unknown; error?: string }
  | { t: 'dashboard_spawn_progress'; corrId: string; phase: DashboardSpawnPhase; elapsedMs: number; launch: 'cold' | 'warm' }
  | { t: 'dashboard_changed'; hostId?: string }
  | ({ t: 'invite_create'; corrId: string } & CreatedInvite)
  | { t: 'invite_check'; corrId: string; preview: InvitePreview }
  | { t: 'invite_redeem'; corrId: string; invite: InviteInfo }
  | { t: 'invite_list'; corrId: string; invites?: InviteInfo[] }
  | { t: 'invite_revoke'; corrId: string; invite: InviteInfo }
  | { t: 'hold_message' | 'held_resume'; corrId: string; held: HeldMessage }
  | { t: 'held_messages'; corrId: string; messages?: HeldMessage[] }
  | { t: 'held_remove'; corrId: string; ok: true }
  | ({ t: 'host_pair_create'; corrId: string } & CreatedPairing)
  | { t: 'host_pair_check'; corrId: string; preview: HostPreview }
  | { t: 'host_pair_redeem' | 'host_pair_confirm' | 'host_link_access' | 'host_link_unpair' | 'host_move'; corrId: string; link: HostLinkInfo }
  | { t: 'host_links'; corrId: string; links?: HostLinkInfo[]; treeLinks?: TreeLinkInfo[] }
  | { t: 'host_remove'; corrId: string; peerHost: string }
  | { t: 'relay_settings'; corrId: string; relays: RelayStatus }
  // A host's invites, links, their connections or the messages waiting for them
  // changed; an open view re-lists.
  | { t: 'invites_changed'; hostId?: string }
  // Something this browser's user should know now; not kept.
  | { t: 'notice'; text: string }
  | { t: 'sessions'; corrId?: string; catalog: ResumeCatalog; hostId?: string }
  // A host's history index changed (sessions imported or purged); an open
  // Resume palette re-lists. A parent relays a child host's with its hostId.
  | { t: 'history_updated'; agent: string; hostId?: string }
  | { t: 'automation'; corrId?: string; jobs?: AutomationJob[]; runs?: AutomationRun[]; error?: string }
  // semanticPending: a textOnly search left out a semantic one.
  | { t: 'session_search'; corrId?: string; query?: string; results?: SessionSearchResult[]; semanticPending?: boolean; error?: string }
  | { t: 'browser_frame'; sessionId: string; browserId?: string; surface?: BrowserSurface; dataB64: string; meta: { deviceWidth: number; deviceHeight: number; offsetTop: number; timestamp?: number } }
  | { t: 'browser_state'; sessionId: string; browserId?: string; active: boolean; controlOwner: 'agent' | 'user'; dialogs?: BrowserDialog[]; agentWaiting?: boolean; window?: BrowserWindowMode | ''; nativeAvailable?: boolean; displayAvailable?: boolean }
  // A relayed reply carries the parent-namespaced sessionId and the leaf hostId.
  | { t: 'agent_links'; corrId?: string; sessionId: string; hostId?: string; links: AgentLink[]; listed: boolean; card?: string }
  | { t: 'messaging_state'; corrId?: string; hostId?: string; paused: boolean };

// An HTTP MCP server's sign-in state, held by the daemon (docs/mcp-auth.md).
export type McpServerState = 'checking' | 'open' | 'needs_auth' | 'authorized' | 'static' | 'error';

export interface McpServerStatus {
  key: string;
  name: string;
  url: string;
  state: McpServerState;
  error?: string;
  scope?: string;
  authorizedAt?: string;
  expiresAt?: string;
  refreshable?: boolean;
  configured: boolean;
}

export interface AgentDistributions {
  adapters: ManagedAdapter[];
  /** Agent profile (ID or name) spawned to rebase a tracked fork; absent on older daemons. */
  rebaseProfile?: string;
}

export interface ManagedAdapter {
  agent: string;
  package: string;
  constraint: string;
  currentVersion: string;
  installedVersions: string[];
  /** Every published version, newest first — including ones beyond `constraint`. */
  availableVersions: string[];
  /**
   * Newest published release. Use this rather than `availableVersions[0]`, which
   * can be a prerelease (1.12.1-preview.1 outranks 1.12.0 in semver).
   */
  latestVersion?: string;
  /**
   * Set when this agent's ACP server runs from a tracked fork rather than the
   * published package. While it is set, `availableVersions` describes what the
   * agent would return to if the fork were retired, not what is running.
   */
  fork?: ForkTracking;
}

export interface ForkTracking {
  repo: string;
  ref: string;
  commit: string;
  shortCommit: string;
  clone: string;
  upstreamPackage: string;
  upstreamRepo?: string;
  /** Published release the fork is currently rebased onto. */
  upstreamVersion: string;
  /** Only present when a newer release exists: the fork is behind. */
  latestUpstreamVersion?: string;
  reason?: string;
  upstreamPrs?: number[];
  /** Package path inside a monorepo fork; absent means the repo root. */
  packageDir?: string;
  /** Script run before packing; absent means build, else prepare. */
  buildScript?: string;
  /** Policy for trees published on the fork branch: offer (absent), auto, or off. */
  follow?: 'offer' | 'auto' | 'off';
  /** False when the pinned commit has not been built yet. */
  installed: boolean;
}
