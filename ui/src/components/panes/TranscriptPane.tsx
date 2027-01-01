import { useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { LOCAL_HOST_ID, isLocalHost, subagentActive, subagentPeer, useStore } from '../../store';
import { UnifiedDiff } from '../diff/UnifiedDiff';
import { createUnifiedPatch } from '../diff/textDiff';
import type { AckResult, DraftAttachment, PromptProgress, SessionView } from '../../store';
import type { AgentAddress, AgentEnvelope, Annotation, Approval, ApprovalOption, AttentionItem, AuthMethod, ContextMarker, Elicitation, ElicitationContent, ElicitationResolution, FederationHost, ImageAssetRef, PaddlerView, PromptBlock, QueuedPrompt, NewRepoSessionTargets, SlashCommand, SubagentInfo, ToolStatus, SessionEvent, WorkspaceEntry } from '../../wire';
import { storedToken } from '../../ws/client';
import { addressHost, addressHostLabel, addressRef, adminHosts, agentHostLabel, canAdminHost, sessionRef, sessionRoute, splitSessionId, findAgentByAddress, hostRefLabel, readableHosts } from '../../messaging';
import { parseNewRepoSessionQuery, profileSettings, NEW_REPO_SESSION_PREFIX } from '../../newRepoSession';
import { parseNewPaddlerSessionQuery, NEW_PADDLER_SESSION_PREFIX } from '../../newPaddlerSession';
import { renderMarkdown } from '../../markdown';
import { fuzzyFilter, fuzzyFilterFields } from '../../fuzzy';
import { CURRENT_SESSION_TOKEN, filterQuickSendTargets, orderQuickSendTargets, quickSendFilesError, quickSendTargets, uploadQuickSendFile } from '../../quickSend';
import type { QuickSendTarget } from '../../quickSend';
import type { QuickSendAttachment } from '../../wire';
import { usesSoftKeyboard } from '../../mobile';
import { PermissionActions, PermissionRequestDetails } from '../PermissionRequest';
import { ElicitationCard, ElicitationRecord } from '../ElicitationCard';
import { usePresence, useUpdateFlash } from '../../transitions';
import { AttachmentMenu } from '../AttachmentMenu';
import { HeldMessages, useHeldMessages } from '../HeldMessages';
import { AD_HOC_PEER_TOKEN, findBareAdHocPeer, inviteMention, waitsForInvite } from '../../adHocPeer';
import { CreateInviteDialog, pastedInviteTicket, RedeemInviteDialog, type InviteTarget } from '../Invites';
import { getRenderedSeqs, getState, play, prefetchClip, reconcileDaemonPosition, renderClip, restoreLocalPosition, seedDurations, setPlaylist, useEngineState } from '../../audio/engine';
import { GlobalAudioPlayer } from '../audio/GlobalAudioPlayer';
import { InlineAudioBar } from '../audio/InlineAudioBar';
import { ModelPicker, cycleSelectOnArrow } from '../ModelPicker';
import { ArtifactCard } from '../ArtifactView';
import type { ArtifactEvent } from '../../artifacts';

// The Transcript pane renders the normalized SessionEvent stream (docs/ui.md):
// merged prose, dimmed thoughts, collapsed tool cards with status chips, plans,
// per-terminal mini-terminals, inline permission cards, and error banners. A
// prompt input sends {t:'prompt'}; Esc/Interrupt sends {t:'interrupt'}.
//
// Rows also carry their representative `seq` (docs/transcript-annotations.md)
// so a DOM text selection inside an annotatable row (user/message/thought;
// tool rows are skipped for v1) can be anchored to it and turned into a
// durable Annotation. `permission` and `plan` rows are never annotatable.

type PlanEvent = Extract<SessionEvent, { kind: 'plan' }>;

// ts (Unix ms) is absent on events from hosts too old to send it. A message's
// is that of its last chunk, live and replayed alike.
type Item =
  | { kind: 'user'; key: string; seq: number; ts?: number; blocks: PromptBlock[] }
  | { kind: 'message'; key: string; seq: number; ts?: number; text: string; parentId?: string }
  | { kind: 'thought'; key: string; seq: number; text: string; parentId?: string }
  | { kind: 'tool'; key: string; id: string; title: string; status: ToolStatus; content?: unknown; rawInput?: unknown; toolKind?: string; intent?: string; terminalId?: string; terminalOutput?: string; terminalTruncated?: boolean; parentId?: string; subagents?: string[] }
  | { kind: 'compaction'; key: string; status: ToolStatus; summary: string; error?: string; trigger?: string; preTokens?: number; postTokens?: number; durationMs?: number }
  | (PlanEvent & { key: string })
  | { kind: 'terminal'; key: string; termId: string; text: string; truncated: boolean }
  | { kind: 'permission'; key: string; reqId: string; title: string; options: ApprovalOption[]; source?: Approval['source'] }
  | { kind: 'elicitation'; key: string; reqId: string; request: Elicitation; open: boolean; resolution?: ElicitationResolution; content?: ElicitationContent; via?: string }
  | { kind: 'error'; key: string; message: string; authMethods?: AuthMethod[] }
  | { kind: 'mcp-auth'; key: string; server: string; serverKey: string }
  | { kind: 'workspace-rebuilt'; key: string; branch: string; from: 'saved-tip' | 'integration' | 'source'; ref: string; commit: string }
  | { kind: 'agent-message'; key: string; ts?: number; id: string; direction: 'in' | 'out'; envelope: AgentEnvelope; status: string; error?: string }
  | { kind: 'session-message'; key: string; ts?: number; direction: 'in' | 'out'; peer: string; text: string }
  | { kind: 'spawn-prompt'; key: string; text: string }
  | { kind: 'artifact'; key: string; artifact: ArtifactEvent }
  | { kind: 'rate-limit'; key: string; id: string; harness: string; resetAt: number; enabled: boolean; state: 'pending' | 'sent' | 'failed' | 'superseded'; queuedMessage?: string; error?: string }
  | { kind: 'aside'; key: string; id: string; question: string; answer: string; thought: string; complete: boolean; error?: string };


// An agent refused a prompt for missing credentials (ACP auth_required): each
// of its terminal sign-in methods runs in the Terminal tab, and the next prompt
// relaunches the agent with the new credentials.
function AgentSignInNotice({ sessionId, message, methods }: { sessionId: string; message: string; methods: AuthMethod[] }) {
  const signIn = useStore((s) => s.signIn);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  return (
    <div className="mcp-auth-banner">
      <span>
        The agent needs you to sign in: {message}
        {methods.length === 0 && <> Run its login command in the Terminal tab, then send your prompt again.</>}
        {error && <> {error}</>}
      </span>
      {methods.map((m) => (
        <button
          key={m.id}
          type="button"
          title={m.description}
          disabled={busy !== null}
          onClick={() => {
            setBusy(m.id);
            setError(null);
            void signIn(sessionId, m.id)
              .then((r) => setError(r.error ?? null))
              .finally(() => setBusy(null));
          }}
        >
          {busy === m.id ? 'Starting…' : m.name}
        </button>
      ))}
    </div>
  );
}

// A session started while an HTTP MCP server awaited sign-in has none of its
// tools. Say so where the user is looking, with Tandem's own Authorize action
// instead of the harness's "/mcp" advice, which does not apply under Tandem.
function McpAuthNotice({ server, serverKey }: { server: string; serverKey: string }) {
  const servers = useStore((s) => s.mcpServers);
  const listMcpServers = useStore((s) => s.listMcpServers);
  const authorize = useStore((s) => s.authorizeMcpServer);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (servers === null) void listMcpServers().catch(() => undefined);
  }, [servers, listMcpServers]);
  const authorized = servers?.find((row) => row.key === serverKey)?.state === 'authorized';
  return (
    <div className="mcp-auth-banner">
      <span>
        {authorized
          ? <>The <b>{server}</b> MCP server is now authorized. Restart this session's harness to give it access.</>
          : <>This session has no <b>{server}</b> tools: the MCP server needs sign-in.{error && <> {error}</>}</>}
      </span>
      {!authorized && (
        <button
          type="button"
          disabled={busy}
          onClick={() => {
            setBusy(true);
            setError(null);
            authorize(serverKey)
              .catch((err) => setError(err instanceof Error ? err.message : String(err)))
              .finally(() => setBusy(false));
          }}
        >
          {busy ? 'Opening…' : 'Authorize'}
        </button>
      )}
    </div>
  );
}

// When a message was sent, under its row: the time, with the date once it is
// not from today. It sits outside the row so quoting never picks it up.
function MessageTime({ ts, kind }: { ts: number; kind: Item['kind'] }) {
  const at = new Date(ts);
  const time = at.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  const now = new Date();
  const label = at.toDateString() === now.toDateString()
    ? time
    : `${at.toLocaleDateString([], { month: 'short', day: 'numeric', year: at.getFullYear() === now.getFullYear() ? undefined : 'numeric' })}, ${time}`;
  return <time className={`message-time${kind === 'message' ? '' : ' boxed'}${kind === 'user' ? ' end' : ''}`} dateTime={at.toISOString()} title={at.toLocaleString([], { dateStyle: 'full', timeStyle: 'medium' })}>{label}</time>;
}

function build(events: { seq: number; ts?: number; event: SessionEvent }[], pending: Approval[]): Item[] {
  const items: Item[] = [];
  const tools = new Map<string, Extract<Item, { kind: 'tool' }>>();
  const terms = new Map<string, Extract<Item, { kind: 'terminal' }>>();
  const terminalTools = new Map<string, Extract<Item, { kind: 'tool' }>>();
  let plan: Extract<Item, { kind: 'plan' }> | undefined;
  const pendingIds = new Set(pending.map((p) => p.reqId));
  const asides = new Map<string, Extract<Item, { kind: 'aside' }>>();
  const compactions = new Map<string, Extract<Item, { kind: 'compaction' }>>();
  const rateLimits = new Map<string, Extract<Item, { kind: 'rate-limit' }>>();
  const agentMessages = new Map<string, Extract<Item, { kind: 'agent-message' }>>();
  const sessionMessages = new Map<string, Extract<Item, { kind: 'session-message' }>>();
  const mcpNotices = new Set<string>();
  let spawnPrompt: Extract<Item, { kind: 'spawn-prompt' }> | undefined;

  for (const { seq, ts, event: ev } of events) {
    switch (ev.kind) {
      case 'spawn_prompt':
        // omp resends it when a restarted harness reattaches a live child.
        spawnPrompt = { kind: 'spawn-prompt', key: 'spawn-prompt', text: ev.text };
        break;
      case 'user_message':
        items.push({
          kind: 'user',
          key: `u${seq}`,
          seq,
          ts,
          blocks: ev.blocks ?? (ev.text != null ? [{ type: 'text', text: ev.text }] : []),
        });
        break;
      case 'agent_message': {
        // A message from/to another agent: its own card, never a user prompt.
        // The daemon may re-emit an envelope (a retried delivery); keep one
        // card per envelope id, updated in place.
        const existing = agentMessages.get(ev.envelope.id);
        if (existing) {
          existing.status = ev.status;
          existing.error = ev.error;
          break;
        }
        const item: Extract<Item, { kind: 'agent-message' }> = { kind: 'agent-message', key: `am${seq}`, ts, id: ev.envelope.id, direction: ev.direction, envelope: ev.envelope, status: ev.status, error: ev.error };
        agentMessages.set(ev.envelope.id, item);
        items.push(item);
        break;
      }
      case 'artifact':
        items.push({ kind: 'artifact', key: `art${seq}`, artifact: ev });
        break;
      case 'agent_message_status': {
        const card = agentMessages.get(ev.id);
        if (card) {
          card.status = ev.status;
          card.error = ev.error;
        }
        break;
      }
      case 'session_message': {
        // An agent may report one message twice under its id (omp's IRC
        // record and its wake turn); keep one card.
        const id = ev.messageId ? `${ev.direction}:${ev.messageId}` : undefined;
        const existing = id ? sessionMessages.get(id) : undefined;
        if (existing) {
          existing.text = ev.text;
          break;
        }
        const item: Extract<Item, { kind: 'session-message' }> = { kind: 'session-message', key: `sm${seq}`, ts, direction: ev.direction, peer: ev.peer, text: ev.text };
        if (id) sessionMessages.set(id, item);
        items.push(item);
        break;
      }
      case 'message_chunk': {
        const last = items[items.length - 1];
        if (last && last.kind === 'message' && last.parentId === ev.parentId) {
          last.text += ev.text;
          last.ts = ts;
        } else items.push({ kind: 'message', key: `m${ev.startSeq ?? seq}`, seq: ev.startSeq ?? seq, ts, text: ev.text, parentId: ev.parentId });
        break;
      }
      case 'thought_chunk': {
        const last = items[items.length - 1];
        if (last && last.kind === 'thought' && last.parentId === ev.parentId) last.text += ev.text;
        else items.push({ kind: 'thought', key: `t${ev.startSeq ?? seq}`, seq: ev.startSeq ?? seq, text: ev.text, parentId: ev.parentId });
        break;
      }
      case 'tool_call': {
        // Real agents re-send tool_call for the SAME toolCallId as it progresses
        // (pending → running → done). Keep ONE card per id, updated in place —
        // pushing a fresh item each time gives every card the key `tc${id}`, and
        // duplicate React keys make the cards render as empty slivers on remount.
        const existing = tools.get(ev.id);
        if (existing) {
          existing.title = ev.title || existing.title;
          existing.status = ev.status;
          if (ev.content != null) existing.content = ev.content;
          if (ev.rawInput != null) existing.rawInput = ev.rawInput;
          if (ev.toolKind != null) existing.toolKind = ev.toolKind;
          if (ev.intent != null) existing.intent = ev.intent;
          if (ev.parentId != null) existing.parentId = ev.parentId;
          // Linked subagents accumulate (omp reports workers in progress snapshots).
          if (ev.subagents != null) existing.subagents = [...new Set([...(existing.subagents ?? []), ...ev.subagents])];
          if (ev.terminalId != null) associateTerminal(existing, ev.terminalId);
        } else {
          const item: Extract<Item, { kind: 'tool' }> = { kind: 'tool', key: `tc${ev.id}`, id: ev.id, title: ev.title, status: ev.status, content: ev.content, rawInput: ev.rawInput, toolKind: ev.toolKind, intent: ev.intent, parentId: ev.parentId, subagents: ev.subagents };
          tools.set(ev.id, item);
          items.push(item);
          if (ev.terminalId != null) associateTerminal(item, ev.terminalId);
        }
        break;
      }
      case 'tool_call_update': {
        // Some agents (Claude) send an initial tool_call before a Bash
        // command's input has finished streaming, then refine title/rawInput
        // here once the real command is known — pick those up too, not just
        // status/content, or the card gets stuck on its placeholder title.
        const t = tools.get(ev.id);
        if (t) {
          if (ev.status) t.status = ev.status;
          if (ev.content != null) t.content = ev.content;
          if (ev.title) t.title = ev.title;
          if (ev.rawInput != null) t.rawInput = ev.rawInput;
          if (ev.toolKind != null) t.toolKind = ev.toolKind;
          if (ev.intent != null) t.intent = ev.intent;
          if (ev.parentId != null) t.parentId = ev.parentId;
          if (ev.subagents != null) t.subagents = [...new Set([...(t.subagents ?? []), ...ev.subagents])];
          if (ev.terminalId != null) associateTerminal(t, ev.terminalId);
        }
        break;
      }
      case 'compaction': {
        // An upsert: the first update fixes the card's timeline position and
        // later ones patch it in place.
        let item = compactions.get(ev.id);
        if (!item) {
          item = { kind: 'compaction', key: `compact${ev.id}`, status: ev.status, summary: '' };
          compactions.set(ev.id, item);
          items.push(item);
        }
        item.status = ev.status;
        if (ev.summary != null) item.summary = ev.summary;
        if (ev.error != null) item.error = ev.error || undefined;
        if (ev.trigger != null) item.trigger = ev.trigger;
        if (ev.preTokens != null) item.preTokens = ev.preTokens;
        if (ev.postTokens != null) item.postTokens = ev.postTokens;
        if (ev.durationMs != null) item.durationMs = ev.durationMs;
        break;
      }
      case 'compaction_summary_chunk': {
        const item = compactions.get(ev.id);
        if (item) item.summary += ev.text;
        break;
      }
      case 'plan': {
        // omp follows the structured snapshot with its flat ACP equivalent.
        // A matching nonempty refresh must not discard the phase names.
        const previous = plan?.phases ? plan.entries : undefined;
        if (!ev.phases && previous && ev.entries.length && ev.entries.length === previous.length &&
            ev.entries.every((entry, i) => entry.label === previous[i].label && entry.status === previous[i].status)) {
          break;
        }
        plan = ev.entries.length ? { ...ev, key: 'plan' } : undefined;
        break;
      }
      case 'terminal_output': {
        const tool = terminalTools.get(ev.termId);
        if (tool) {
          tool.terminalOutput = (tool.terminalOutput ?? '') + ev.chunk;
          tool.terminalTruncated = tool.terminalTruncated || ev.truncated;
          break;
        }
        let term = terms.get(ev.termId);
        if (!term) {
          term = { kind: 'terminal', key: `term${ev.termId}`, termId: ev.termId, text: '', truncated: false };
          terms.set(ev.termId, term);
          items.push(term);
        }
        term.text += ev.chunk;
        term.truncated = term.truncated || ev.truncated;
        break;
      }
      case 'permission_request':
        items.push({ kind: 'permission', key: `perm${ev.reqId}`, reqId: ev.reqId, title: ev.title, options: ev.options, source: ev.source });
        break;
      case 'elicitation_request':
        items.push({ kind: 'elicitation', key: `elicit${ev.reqId}`, reqId: ev.reqId, request: ev.elicitation, open: pendingIds.has(ev.reqId) });
        break;
      case 'elicitation_resolved': {
        const item = items.find((it): it is Extract<Item, { kind: 'elicitation' }> => it.kind === 'elicitation' && it.reqId === ev.reqId);
        if (item) Object.assign(item, { open: false, resolution: ev.resolution, content: ev.content, via: ev.via });
        break;
      }
      case 'error':
        items.push({ kind: 'error', key: `err${seq}`, message: ev.message, authMethods: ev.authRequired ? ev.authMethods ?? [] : undefined });
        break;
      case 'mcp_auth_required':
        // Every harness (re)start repeats the notice while the server is
        // unauthorized; one per server says it.
        if (!mcpNotices.has(ev.serverKey)) {
          mcpNotices.add(ev.serverKey);
          items.push({ kind: 'mcp-auth', key: `mcp${seq}`, server: ev.server, serverKey: ev.serverKey });
        }
        break;
      case 'workspace_rebuilt':
        items.push({ kind: 'workspace-rebuilt', key: `wsrb${seq}`, branch: ev.branch, from: ev.from, ref: ev.ref, commit: ev.commit });
        break;
      case 'rate_limit': {
        const existing = rateLimits.get(ev.id);
        if (existing) {
          existing.resetAt = ev.resetAt;
          existing.enabled = ev.enabled;
          existing.state = ev.state;
          existing.queuedMessage = ev.queuedMessage;
          existing.error = ev.error;
        } else {
          const item: Extract<Item, { kind: 'rate-limit' }> = { kind: 'rate-limit', key: `limit-${ev.id}`, id: ev.id, harness: ev.harness, resetAt: ev.resetAt, enabled: ev.enabled, state: ev.state, queuedMessage: ev.queuedMessage, error: ev.error };
          rateLimits.set(ev.id, item);
          items.push(item);
        }
        break;
      }
      case 'aside_started': {
        const item: Extract<Item, { kind: 'aside' }> = { kind: 'aside', key: `aside-${ev.asideId}`, id: ev.asideId, question: ev.question, answer: '', thought: '', complete: false };
        asides.set(ev.asideId, item);
        items.push(item);
        break;
      }
      case 'aside_event': {
        const aside = asides.get(ev.asideId);
        if (!aside) break;
        if (ev.event.kind === 'message_chunk') aside.answer += ev.event.text;
        if (ev.event.kind === 'thought_chunk') aside.thought += ev.event.text;
        break;
      }
      case 'aside_completed': {
        const aside = asides.get(ev.asideId);
        if (aside) { aside.complete = true; aside.error = ev.error; }
        break;
      }
    }
  }
  // ACP can report a tool call after a fast terminal has begun producing
  // output. Fold the buffered standalone terminal row into that tool card.
  function associateTerminal(tool: Extract<Item, { kind: 'tool' }>, terminalId: string) {
    tool.terminalId = terminalId;
    terminalTools.set(terminalId, tool);
    const terminal = terms.get(terminalId);
    if (!terminal) return;
    tool.terminalOutput = terminal.text;
    tool.terminalTruncated = terminal.truncated;
    terms.delete(terminalId);
    const index = items.indexOf(terminal);
    if (index >= 0) items.splice(index, 1);
  }
  // Keep only still-pending permission cards inline (answered ones fall away).
  const visible = items.filter((it) => (it.kind !== 'permission' || pendingIds.has(it.reqId)) && (it.kind !== 'rate-limit' || it.state !== 'superseded'));
  // The current task list is session state rather than transcript history.
  // Append it here so callers can split it into the pane's fixed bottom slot.
  if (plan) visible.push(plan);
  // What the subagent was spawned with heads its transcript, whenever it arrived.
  if (spawnPrompt) visible.unshift(spawnPrompt);
  return visible;
}

interface TranscriptNode {
  item: Item;
  children: TranscriptNode[];
}

// ACP identifies sub-agent output with the id of the tool call that spawned
// it. Project that flat, replayable event stream into a display tree without
// changing the underlying ordering or hiding events whose parent is missing.
// The ancestry check also keeps malformed/cyclic input visible at the root.
export function groupTranscriptItems(items: Item[]): TranscriptNode[] {
  const tools = new Map<string, Extract<Item, { kind: 'tool' }>>();
  for (const item of items) if (item.kind === 'tool') tools.set(item.id, item);

  const validParent = (item: Item): string | undefined => {
    if (item.kind !== 'message' && item.kind !== 'thought' && item.kind !== 'tool') return undefined;
    const parentId = item.parentId;
    if (!parentId || !tools.has(parentId) || (item.kind === 'tool' && item.id === parentId)) return undefined;
    const seen = new Set<string>();
    let cursor: string | undefined = parentId;
    while (cursor) {
      if (seen.has(cursor) || (item.kind === 'tool' && cursor === item.id)) return undefined;
      seen.add(cursor);
      const parent = tools.get(cursor);
      cursor = parent?.parentId;
    }
    return parentId;
  };

  const children = new Map<string, TranscriptNode[]>();
  const roots: TranscriptNode[] = [];
  for (const item of items) {
    const node = { item, children: [] };
    const parentId = validParent(item);
    if (parentId) children.set(parentId, [...(children.get(parentId) ?? []), node]);
    else roots.push(node);
  }
  const attach = (node: TranscriptNode): TranscriptNode => {
    if (node.item.kind === 'tool') node.children = (children.get(node.item.id) ?? []).map(attach);
    return node;
  };
  return roots.map(attach);
}

// A captured, in-progress selection: the anchor row it resolved to plus the
// selection's client rect (for positioning the floating Comment button /
// popover). docs/transcript-annotations.md "Selection capture".
interface SelectionAnchor {
  seq: number;
  role: string;
  quote: string;
  rect: { top: number; left: number; width: number; height: number };
  // Offsets in the annotatable transcript row. These make the selection
  // independently recoverable from the popup, rather than relying on a quote
  // search that could choose the wrong repeated text after a refresh.
  range?: { start: number; end: number };
}

interface CommentDraft {
  id: string;
  anchor: SelectionAnchor;
  position: { top: number; left: number };
  text: string;
}

const COMMENT_DRAFTS_STORAGE_KEY = 'tandem.annotationCommentDrafts';

function draftID(anchor: SelectionAnchor) {
  const range = anchor.range;
  return `${anchor.seq}:${anchor.role}:${range?.start ?? -1}:${range?.end ?? -1}:${anchor.quote}`;
}

function parseCommentDraft(value: unknown): CommentDraft | null {
  if (!value || typeof value !== 'object') return null;
  const { anchor, position, text } = value as Record<string, unknown>;
  if (!anchor || typeof anchor !== 'object' || !position || typeof position !== 'object' || typeof text !== 'string') return null;
  const selection = anchor as Record<string, unknown>;
  const box = position as Record<string, unknown>;
  if (
    typeof selection.seq !== 'number' || typeof selection.role !== 'string' || typeof selection.quote !== 'string' ||
    !selection.rect || typeof selection.rect !== 'object' || typeof box.top !== 'number' || typeof box.left !== 'number'
  ) return null;
  const rect = selection.rect as Record<string, unknown>;
  if (typeof rect.top !== 'number' || typeof rect.left !== 'number' || typeof rect.width !== 'number' || typeof rect.height !== 'number') return null;
  const range = selection.range;
  const validRange = range && typeof range === 'object' && typeof (range as Record<string, unknown>).start === 'number' && typeof (range as Record<string, unknown>).end === 'number'
    ? { start: (range as Record<string, number>).start, end: (range as Record<string, number>).end }
    : undefined;
  const parsedAnchor = { seq: selection.seq, role: selection.role, quote: selection.quote, rect: { top: rect.top, left: rect.left, width: rect.width, height: rect.height }, range: validRange };
  return { id: typeof (value as Record<string, unknown>).id === 'string' ? (value as Record<string, string>).id : draftID(parsedAnchor), anchor: parsedAnchor, position: { top: box.top, left: box.left }, text };
}

function readCommentDrafts(sessionId: string): CommentDraft[] {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(COMMENT_DRAFTS_STORAGE_KEY) ?? '{}');
    if (!saved || typeof saved !== 'object') return [];
    const drafts = (saved as Record<string, unknown>)[sessionId];
    // v0.9.11 stored one object. Read it as a one-item list so existing local
    // drafts continue to work when upgrading to independently editable boxes.
    const candidates = Array.isArray(drafts) ? drafts : [drafts];
    return candidates.map(parseCommentDraft).filter((draft): draft is CommentDraft => draft !== null);
  } catch {
    return [];
  }
}

function writeCommentDrafts(sessionId: string, commentDrafts: CommentDraft[]) {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(COMMENT_DRAFTS_STORAGE_KEY) ?? '{}');
    const savedDrafts = saved && typeof saved === 'object' ? saved as Record<string, unknown> : {};
    if (commentDrafts.length) savedDrafts[sessionId] = commentDrafts;
    else delete savedDrafts[sessionId];
    localStorage.setItem(COMMENT_DRAFTS_STORAGE_KEY, JSON.stringify(savedDrafts));
  } catch {
    // Draft persistence is best effort: private-mode or quota failures must
    // never prevent someone from adding an annotation.
  }
}

// A quote can point to either a pending annotation in the review tray or a
// citation chip in an already-sent user message.  Keeping the target as a DOM
// id lets the source highlight work for both without giving persisted prompt
// blocks a UI-only identifier.
interface QuoteLink {
  quote: string;
  targetId: string;
}

function annotationTargetId(id: string) {
  return `annotation-${id}`;
}

function citationTargetId(seq: number, index: number) {
  return `citation-${seq}-${index}`;
}

// Markdown is rendered as HTML, so a quote may span several text nodes. Split
// those nodes at every quoted-range boundary and attach all links that cover
// each resulting fragment. This preserves the existing markdown DOM while
// making the exact source text clickable. Re-run from the pristine React DOM
// whenever the row's text or links change.
function applyQuoteHighlights(container: HTMLElement, links: QuoteLink[]) {
  // Only re-merge text where a previous pass split it. Normalizing the whole
  // container would also merge adjacent React-owned text nodes (e.g. `Loading
  // {name}…`), and React then crashes with a removeChild NotFoundError the next
  // time it updates them.
  const unwrappedParents = new Set<Node>();
  for (const mark of Array.from(container.querySelectorAll('.annotation-quote-highlight'))) {
    if (mark.parentNode) unwrappedParents.add(mark.parentNode);
    mark.replaceWith(...Array.from(mark.childNodes));
  }
  for (const parent of unwrappedParents) parent.normalize();
  if (links.length === 0) return;

  const walker = document.createTreeWalker(container, NodeFilter.SHOW_TEXT, {
    acceptNode: (candidate) =>
      candidate.parentElement?.closest('[data-quote-ignore]') ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  const nodes: { node: Text; start: number; end: number }[] = [];
  let text = '';
  let node: Text | null;
  while ((node = walker.nextNode() as Text | null)) {
    const start = text.length;
    text += node.data;
    nodes.push({ node, start, end: text.length });
  }

  const ranges = links.flatMap((link) => {
    const start = text.indexOf(link.quote);
    return start < 0 ? [] : [{ start, end: start + link.quote.length, targetId: link.targetId }];
  });
  if (ranges.length === 0) return;

  for (const { node: textNode, start, end } of nodes) {
    const overlapping = ranges.filter((range) => range.start < end && range.end > start);
    if (overlapping.length === 0) continue;
    const cuts = new Set<number>([0, textNode.data.length]);
    for (const range of overlapping) {
      cuts.add(Math.max(0, range.start - start));
      cuts.add(Math.min(textNode.data.length, range.end - start));
    }
    const boundaries = [...cuts].sort((a, b) => a - b);
    const fragment = document.createDocumentFragment();
    for (let i = 0; i < boundaries.length - 1; i++) {
      const from = boundaries[i];
      const to = boundaries[i + 1];
      const part = textNode.data.slice(from, to);
      const targets = overlapping
        .filter((range) => range.start < start + to && range.end > start + from)
        .map((range) => range.targetId);
      if (targets.length === 0) {
        fragment.append(part);
      } else {
        const mark = document.createElement('span');
        mark.className = 'annotation-quote-highlight';
        mark.dataset.annotationTargets = targets.join('|');
        mark.textContent = part;
        fragment.append(mark);
      }
    }
    textNode.replaceWith(fragment);
  }
}

// Whether the document's (non-empty) selection touches `el`.
function selectionWithin(el: Element | null): boolean {
  const sel = window.getSelection();
  if (!el || !sel || sel.isCollapsed || sel.rangeCount === 0) return false;
  return sel.getRangeAt(0).intersectsNode(el);
}

// Walks up from a Selection's anchorNode to the nearest annotatable row
// (stamped with data-seq by Row, above). Text nodes aren't Elements, so start
// from the parent when needed.
function closestRow(node: Node | null): HTMLElement | null {
  if (!node) return null;
  const el = node.nodeType === Node.ELEMENT_NODE ? (node as Element) : node.parentElement;
  return (el?.closest('[data-seq]') as HTMLElement | null) ?? null;
}

const ANNOTATION_QUOTE_MAX = 2048;

function visibleViewport() {
  const viewport = window.visualViewport;
  return {
    top: viewport?.offsetTop ?? 0,
    left: viewport?.offsetLeft ?? 0,
    width: viewport?.width ?? window.innerWidth,
    height: viewport?.height ?? window.innerHeight,
  };
}

function mobilePopoverPosition() {
  const viewport = visibleViewport();
  const width = Math.min(360, viewport.width - 24);
  return { top: viewport.top + 8, left: viewport.left + (viewport.width - width) / 2 };
}

function CommentPopover({ sessionId, draft, autoFocus, onChange, onCancel, onAdd }: {
  sessionId: string;
  draft: CommentDraft;
  autoFocus: boolean;
  onChange: (change: Partial<Pick<CommentDraft, 'position' | 'text'>>) => void;
  onCancel: () => void;
  onAdd: () => void;
}) {
  const dragOffset = useRef<{ x: number; y: number } | null>(null);
  return (
    <div className="annotation-popover" style={draft.position}>
      <div
        className="annotation-popover-quote annotation-popover-drag-handle"
        title="Drag to move comment"
        onPointerDown={(e) => {
          dragOffset.current = { x: e.clientX - draft.position.left, y: e.clientY - draft.position.top };
          e.currentTarget.setPointerCapture(e.pointerId);
          e.preventDefault();
        }}
        onPointerMove={(e) => {
          const offset = dragOffset.current;
          if (!offset) return;
          const popover = e.currentTarget.parentElement;
          const viewport = visibleViewport();
          const width = popover?.offsetWidth ?? 260;
          const height = popover?.offsetHeight ?? 160;
          const gutter = 8;
          onChange({ position: {
            top: Math.min(Math.max(e.clientY - offset.y, viewport.top + gutter), Math.max(viewport.top + gutter, viewport.top + viewport.height - height - gutter)),
            left: Math.min(Math.max(e.clientX - offset.x, viewport.left + gutter), Math.max(viewport.left + gutter, viewport.left + viewport.width - width - gutter)),
          } });
        }}
        onPointerUp={(e) => {
          dragOffset.current = null;
          if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
        }}
        onPointerCancel={() => { dragOffset.current = null; }}
      >
        &ldquo;{previewText(draft.anchor.quote, 160)}&rdquo;
      </div>
      <MentionTextarea
        sessionId={sessionId}
        autoFocus={autoFocus}
        rows={2}
        placeholder="Add a comment…"
        value={draft.text}
        onValueChange={(text) => onChange({ text })}
        onKeyDown={(e) => {
          if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing && !usesSoftKeyboard()) {
            e.preventDefault();
            onAdd();
          }
        }}
      />
      <div className="annotation-popover-actions">
        <button type="button" onClick={onCancel}>Cancel</button>
        <button type="button" className="btn primary" onClick={onAdd}>Add</button>
      </div>
    </div>
  );
}

export function TranscriptPane() {
  const agent = useStore((s) => (s.focusedId ? s.sessions[s.focusedId] : undefined)) as SessionView | undefined;
  const respond = useStore((s) => s.respond);
  const setRateLimitAutoContinue = useStore((s) => s.setRateLimitAutoContinue);
  const forkSession = useStore((s) => s.forkSession);
  const annotations = useStore((s) => (agent ? s.annotations[agent.id] : undefined)) ?? [];
  const attentionItems = useStore((s) => s.attentionItems);
  const attentionRequests = useMemo(
    () => (agent ? attentionItems.filter((item) => item.kind === 'request_attention' && item.subject === agent.id && !item.resolvedAt) : []),
    [attentionItems, agent?.id],
  );
  const addAnnotation = useStore((s) => s.addAnnotation);
  const updateAnnotation = useStore((s) => s.updateAnnotation);
  const removeAnnotation = useStore((s) => s.removeAnnotation);
  const scrollRef = useRef<HTMLDivElement>(null);
  // `stick` follows the tail as new items arrive; it flips off the moment the
  // user scrolls up and back on when they return (or hit the button). Kept in a
  // ref so the scroll handler and the items effect share it without re-rendering.
  const stick = useRef(true);
  const [atBottom, setAtBottom] = useState(true);
  const [selAnchor, setSelAnchor] = useState<SelectionAnchor | null>(null);
  const [commentDrafts, setCommentDrafts] = useState<CommentDraft[]>([]);
  const [draftsSessionId, setDraftsSessionId] = useState<string | null>(null);
  const [focusedDraftId, setFocusedDraftId] = useState<string | null>(null);
  const captureSelectionRef = useRef<() => void>(() => {});

  const items = useMemo(() => (agent ? build(agent.events, agent.pendingApprovals) : []), [agent?.events, agent?.pendingApprovals]);
  const taskList = items.find((item): item is Extract<Item, { kind: 'plan' }> => item.kind === 'plan');
  const transcriptItems = useMemo(() => items.filter((item) => item.kind !== 'plan'), [items]);
  const transcriptTree = useMemo(() => groupTranscriptItems(transcriptItems), [transcriptItems]);
  const lastMessageItem = useMemo(
    () => [...transcriptItems].reverse().find((it): it is Extract<Item, { kind: 'message' }> => it.kind === 'message'),
    [transcriptItems],
  );
  // Rows animate in only when they arrive while the transcript is already on
  // screen; the first render for an agent (initial load, replay, or switching
  // agents) seeds the set silently so history does not stampede in.
  const seenRows = useRef<{ sessionId: string; keys: Set<string> }>({ sessionId: '', keys: new Set() });
  const seededForAgent = seenRows.current.sessionId === (agent?.id ?? '');
  const isNewRow = (key: string) => seededForAgent && !seenRows.current.keys.has(key);
  useLayoutEffect(() => {
    const seen = seenRows.current;
    const id = agent?.id ?? '';
    if (seen.sessionId !== id) {
      seen.sessionId = id;
      seen.keys = new Set();
    }
    for (const it of transcriptItems) seen.keys.add(it.key);
  });

  // The playlist is every message row with audio, in transcript order: rows
  // the daemon has confirmed cached/ready, plus ones rendered locally this
  // session via "Listen" (engine.renderClip) that the daemon snapshot hasn't
  // caught up to yet. Subscribing to the engine here (rather than just
  // reading it once) lets a fresh "Listen" render extend the playlist without
  // a page reload.
  const engineAudio = useEngineState();
  const audioPlaylist = useMemo(() => {
    if (!agent) return [];
    const renderedSet = new Set(engineAudio.sessionId === agent.id ? engineAudio.renderedSeqs : getRenderedSeqs(agent.id));
    const seqs: number[] = [];
    for (const it of items) {
      if (it.kind !== 'message') continue;
      const hasAudio = agent.audioReadySeqs.includes(it.seq) || (agent.audioState === 'ready' && agent.audioSeq === it.seq) || renderedSet.has(it.seq);
      if (hasAudio) seqs.push(it.seq);
    }
    return seqs;
  }, [agent, items, engineAudio]);
  useEffect(() => {
    if (agent) {
      setPlaylist(agent.id, audioPlaylist);
      seedDurations(
        agent.id,
        Object.fromEntries(
          Object.entries(agent.audioDurations)
            .filter(([, durationMs]) => Number.isFinite(durationMs) && durationMs > 0)
            .map(([seq, durationMs]) => [Number(seq), durationMs / 1000]),
        ),
      );
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, agent?.audioDurations, audioPlaylist]);
  // Position restore: paint instantly from localStorage on focus (declared
  // after the setPlaylist effect above so the engine already has this
  // chat's playlist active — see engine.ts's applyRestoredPosition), then
  // reconcile against the daemon-durable value once the snapshot has it.
  // Depends on the playlist's *length*, not its identity: audioPlaylist is a
  // fresh array every time the engine's own state changes (useEngineState
  // above), and restoring calls back into the engine — depending on the
  // array itself would re-run this effect on every engine tick and loop.
  const audioPlaylistLength = audioPlaylist.length;
  useEffect(() => {
    if (agent && audioPlaylistLength > 0) restoreLocalPosition(agent.id);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, audioPlaylistLength]);
  useEffect(() => {
    if (agent) reconcileDaemonPosition(agent.id, agent.audioPosition);
  }, [agent?.id, agent?.audioPosition]);
  useLiveAudioAutoplay(agent?.id ?? '', agent?.audioOnTurnEnd ?? false, agent?.audioSeq ?? null, agent?.audioReadyRevision ?? 0);
  // Which annotation anchors still resolve to a rendered row (vs. "context
  // unavailable" — compaction, etc.).
  const knownSeqs = useMemo(() => {
    const set = new Set<number>();
    for (const it of transcriptItems) {
      if (it.kind === 'user' || it.kind === 'message' || it.kind === 'thought') set.add(it.seq);
    }
    return set;
  }, [transcriptItems]);
  const quoteLinksBySeq = useMemo(() => {
    const links = new Map<number, QuoteLink[]>();
    const add = (seq: number, link: QuoteLink) => links.set(seq, [...(links.get(seq) ?? []), link]);
    for (const annotation of annotations) add(annotation.seq, { quote: annotation.quote, targetId: annotationTargetId(annotation.id) });
    for (const item of transcriptItems) {
      if (item.kind !== 'user') continue;
      item.blocks.forEach((block, index) => {
        if (block.type === 'quote') add(block.refSeq, { quote: block.quote, targetId: citationTargetId(item.seq, index) });
      });
    }
    return links;
  }, [annotations, transcriptItems]);

  const scrollToBottom = (smooth = false) => {
    const el = scrollRef.current;
    if (!el) return;
    const reducedMotion = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches ?? false;
    if (smooth && !reducedMotion && typeof el.scrollTo === 'function') el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    else el.scrollTop = el.scrollHeight;
    stick.current = true;
    setAtBottom(true);
  };

  // On mount and whenever the focused agent changes, open to the latest message.
  const sessionId = agent?.id;
  const contentRef = useRef<HTMLDivElement>(null);
  const lastScrollTop = useRef(0);
  useLayoutEffect(() => {
    stick.current = true;
    scrollToBottom();
    lastScrollTop.current = scrollRef.current?.scrollTop ?? 0;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId]);

  // Keep the tail pinned while sticking, driven by the content's actual size
  // rather than by item changes: replayed history, markdown, code blocks, and
  // images keep growing after React commits, and a smooth scroll aimed at a
  // stale scrollHeight would otherwise stop short of the bottom. Large jumps
  // (history replay, switching agents) snap instantly; small live growth
  // slides smoothly so existing rows ease upward as a new row arrives.
  const historyLoaded = agent?.historyLoaded ?? false;
  useLayoutEffect(() => {
    const el = scrollRef.current;
    const content = contentRef.current;
    if (!el || !content) return;
    const pin = () => {
      if (!stick.current) return;
      const gap = el.scrollHeight - el.scrollTop - el.clientHeight;
      if (gap <= 1) return;
      scrollToBottom(historyLoaded && gap < el.clientHeight / 2);
    };
    pin();
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(pin);
    ro.observe(content);
    ro.observe(el);
    return () => ro.disconnect();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId, historyLoaded]);

  // Only an upward scroll (user intent) releases the pin. Programmatic smooth
  // scrolls pass through "not near bottom" positions on their way down, and
  // content growth momentarily widens the gap; neither should unstick.
  const onScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const top = el.scrollTop;
    const nearBottom = el.scrollHeight - top - el.clientHeight < 120;
    if (nearBottom) stick.current = true;
    else if (top < lastScrollTop.current - 2) stick.current = false;
    lastScrollTop.current = top;
    setAtBottom(nearBottom || stick.current);
  };

  // Clicking the peer on an agent-message card focuses that agent, reveals it
  // in the sessions rail, and scrolls its transcript to the card carrying the
  // same envelope id. The target transcript may not be on screen yet, so the
  // id waits here until the pane shows that agent's loaded history.
  const pendingEnvelope = useRef<string | null>(null);
  const [scrollTick, setScrollTick] = useState(0);
  const focusAgent = useStore((s) => s.focus);
  const lastPeerOpen = useRef(0);
  // A paddler's address does not say which of its sessions took part, so its
  // host looks the message up in its transcripts.
  const openPeer = async (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => {
    let state = useStore.getState();
    const open = ++lastPeerOpen.current;
    let address = peer;
    if (peer.agent.startsWith('paddler:')) {
      const host = addressHost(state.hosts, peer);
      if (!host) {
        state.showToast(`${addressHostLabel(state.hosts, peer)} can’t be reached from here`);
        return;
      }
      const from = state.focusedId;
      const found = await state.findMessageSession(host.id, envelopeId, direction === 'in' ? 'out' : 'in');
      state = useStore.getState();
      // The user has moved on while the host was looking.
      if (open !== lastPeerOpen.current || state.focusedId !== from) return;
      if (found.error || !found.sessionId) {
        state.showToast(`Couldn’t find the session: ${found.error ?? 'no answer'}`);
        return;
      }
      address = { ...peer, agent: splitSessionId(found.sessionId).sessionId };
    }
    const target = findAgentByAddress(state.sessions, state.hosts, address);
    if (!target) {
      if (address.agent.includes(':')) return; // a person or a script, not a session
      state.showToast('That session isn’t open. If it was closed, you can resume it here.');
      state.openResume(address.agent);
      return;
    }
    pendingEnvelope.current = envelopeId;
    if (target.id === agent?.id) setScrollTick((n) => n + 1);
    else focusAgent(target.id);
    state.revealInRail(target.id);
  };
  useEffect(() => {
    const id = pendingEnvelope.current;
    if (!id || !agent?.historyLoaded) return;
    const el = Array.from(scrollRef.current?.querySelectorAll<HTMLElement>('[data-envelope-id]') ?? []).find((node) => node.dataset.envelopeId === id);
    pendingEnvelope.current = null;
    if (!el) return;
    stick.current = false;
    setAtBottom(false);
    centerInTranscript(el);
    flash(el, 'annotation-flash', 2550);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, agent?.historyLoaded, transcriptItems, scrollTick]);

  const clearPendingSelection = () => {
    setSelAnchor(null);
  };

  const saveCommentDrafts = (drafts: CommentDraft[]) => {
    setCommentDrafts(drafts);
    if (agent) writeCommentDrafts(agent.id, drafts);
  };

  useLayoutEffect(() => {
    if (!agent) return;
    setSelAnchor(null);
    setCommentDrafts(readCommentDrafts(agent.id));
    setDraftsSessionId(agent.id);
    setFocusedDraftId(null);
  }, [agent?.id]);

  // scrollIntoView also scrolls every ancestor, including the document, which
  // mobile browsers leave shifted (see documentScrollGuard.ts). Keep jumps
  // inside the transcript scroller.
  const centerInTranscript = (el: HTMLElement) => {
    const scroller = scrollRef.current;
    if (!scroller?.contains(el)) {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' });
      return;
    }
    const box = scroller.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    scroller.scrollTo({ top: scroller.scrollTop + rect.top - box.top - (scroller.clientHeight - rect.height) / 2, behavior: 'smooth' });
  };

  const flash = (el: HTMLElement, className: string, duration = 2550) => {
    el.classList.remove(className);
    // Restart the animation when a user revisits the same link before its
    // previous pulse has finished.
    void el.offsetWidth;
    el.classList.add(className);
    window.setTimeout(() => el.classList.remove(className), duration);
  };

  // Scroll to the precise quoted region where it is available. Older saved
  // annotations and unusual rendered markdown can lack an exact DOM match; in
  // that case retain the useful row-level fallback.
  const jumpToQuote = (seq: number, targetId: string): boolean => {
    const el = scrollRef.current?.querySelector(`[data-seq="${seq}"]`) as HTMLElement | null;
    if (!el) return false;
    const highlight = Array.from(el.querySelectorAll<HTMLElement>('.annotation-quote-highlight'))
      .find((mark) => mark.dataset.annotationTargets?.split('|').includes(targetId));
    const destination = highlight ?? el;
    centerInTranscript(destination);
    flash(destination, highlight ? 'annotation-quote-flash' : 'annotation-flash', 2550);
    return true;
  };

  const jumpToLinkedBlock = (targetId: string) => {
    const target = document.getElementById(targetId);
    if (!target) return;
    centerInTranscript(target);
    flash(target, 'annotation-link-flash', 2550);
  };

  // Native long-press selection is not tied reliably to a touchend event. iOS
  // may omit it while its edit menu owns the gesture, and both iOS and Android
  // can update the selection after touchend as the handles move. The document
  // selectionchange listener below is therefore the primary mobile path;
  // mouseup/touchend remain useful fast-paths and compatibility fallbacks.
  const captureSelection = () => {
    const sel = window.getSelection();
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) {
      clearPendingSelection();
      return;
    }
    const text = sel.toString().trim();
    if (!text) {
      clearPendingSelection();
      return;
    }
    // A drag that starts in row padding or between rows anchors outside any
    // row; fall back to the other end of the selection.
    const rowEl = closestRow(sel.anchorNode) ?? closestRow(sel.focusNode);
    if (!rowEl || !rowEl.dataset.seq || !scrollRef.current?.contains(rowEl)) {
      clearPendingSelection();
      return;
    }
    const seq = Number(rowEl.dataset.seq);
    const role = rowEl.dataset.role ?? 'assistant';
    // A still-streaming message row is commentable too: Row holds its rendered
    // markdown while the selection is inside it (see `selectionWithin`).
    const rect = sel.getRangeAt(0).getBoundingClientRect();
    if (rect.width === 0 && rect.height === 0) {
      clearPendingSelection();
      return;
    }
    const range = sel.getRangeAt(0);
    let offsets: { start: number; end: number } | undefined;
    try {
      // A Range's endpoints can be element boundaries as well as text nodes;
      // clone the row prefix instead of assuming either form. The offsets are
      // retained with the draft so its exact source range is recoverable.
      const beforeStart = document.createRange();
      beforeStart.selectNodeContents(rowEl);
      beforeStart.setEnd(range.startContainer, range.startOffset);
      const beforeEnd = document.createRange();
      beforeEnd.selectNodeContents(rowEl);
      beforeEnd.setEnd(range.endContainer, range.endOffset);
      offsets = { start: beforeStart.toString().length, end: beforeEnd.toString().length };
    } catch {
      // The quote remains a valid annotation anchor when a browser supplies a
      // selection endpoint it will not let us serialize.
    }
    setSelAnchor({
      seq,
      role,
      quote: text.length > ANNOTATION_QUOTE_MAX ? text.slice(0, ANNOTATION_QUOTE_MAX) : text,
      rect: { top: rect.top, left: rect.left, width: rect.width, height: rect.height },
      range: offsets,
    });
  };
  captureSelectionRef.current = captureSelection;

  useEffect(() => {
    let timer: number | undefined;
    const onSelectionChange = () => {
      window.clearTimeout(timer);
      // Let WebKit/Chromium finish laying out the native selection before
      // asking its Range for geometry.
      timer = window.setTimeout(() => captureSelectionRef.current(), 40);
    };
    document.addEventListener('selectionchange', onSelectionChange);
    return () => {
      window.clearTimeout(timer);
      document.removeEventListener('selectionchange', onSelectionChange);
    };
  }, []);

  if (!agent) return null;

  const renderTranscriptNode = (node: TranscriptNode): React.ReactNode => {
    const it = node.item;
    const row = (
      <Row
        item={it}
        entering={isNewRow(it.key)}
        commands={agent.commands}
        quoteLinks={it.kind === 'user' || it.kind === 'message' || it.kind === 'thought' ? quoteLinksBySeq.get(it.seq) ?? [] : []}
        onRespond={(opt) => it.kind === 'permission' && respond(agent.id, it.reqId, opt)}
        onRateLimitToggle={(enabled) => setRateLimitAutoContinue(agent.id, enabled, it.kind === 'rate-limit' ? it.queuedMessage : undefined)}
        onJumpToQuote={jumpToQuote}
        onJumpToLinkedBlock={jumpToLinkedBlock}
        onOpenPeer={openPeer}
        onFork={it.kind === 'user' && agent.adapter === 'acp' && agent.asideSupport === true
          ? (edit) => forkSession(agent.id, { seq: it.seq, edit })
          : undefined}
        onSendTo={it.kind === 'user' ? (targetId) => sendMessageTo(agent.id, targetId, it.blocks) : undefined}
        onSendToPaddler={it.kind === 'user' ? (target) => sendMessageToPaddler(agent.id, target, it.blocks) : undefined}
        sessionId={agent.id}
        canRenderAudio={it.kind === 'message' && !(agent.status === 'working' && it.key === lastMessageItem?.key)}
        cachedAudio={it.kind === 'message' && (agent.audioReadySeqs.includes(it.seq) || (agent.audioState === 'ready' && agent.audioSeq === it.seq))}
        renderingAudio={it.kind === 'message' && agent.audioState === 'rendering' && agent.audioSeq === it.seq}
        subagentActivity={it.kind === 'tool' && node.children.length > 0 ? (
          <div className="subagent-children" role="group" aria-label="Sub-agent activity">
            <div className="subagent-label" aria-hidden="true">Sub-agent activity</div>
            {node.children.map(renderTranscriptNode)}
          </div>
        ) : undefined}
      />
    );
    if (node.children.length === 0 || it.kind !== 'tool') {
      return (
        <div key={`${agent.id}:${it.key}`} className="transcript-node">
          {row}
          {'ts' in it && it.ts != null && <MessageTime ts={it.ts} kind={it.kind} />}
        </div>
      );
    }
    // The delegate's own calls live inside its tool card's collapsible body, so
    // collapsing the spawning call folds its whole sub-agent run away.
    return (
      <section key={`${agent.id}:${it.key}`} className="transcript-node subagent-group" aria-label={`Delegated activity for ${it.title}`} data-parent-tool-id={it.id}>
        {row}
      </section>
    );
  };

  return (
    <div className="pane">
      <div className="transcript-wrap">
        <div className="transcript-history">
          <div
            className="transcript"
            ref={scrollRef}
            onScroll={onScroll}
            onMouseUp={captureSelection}
            onTouchEnd={() => window.setTimeout(() => captureSelectionRef.current(), 80)}
          >
            <div className="transcript-content" ref={contentRef}>
              {transcriptItems.length === 0 && (agent.historyLoaded
                ? <div className="empty">No activity yet. Send a prompt below to start a turn.</div>
                : <div className="loading-state" role="status"><span className="spinner" aria-hidden="true" />Loading conversation…</div>)}
              {transcriptTree.map(renderTranscriptNode)}
            </div>
          </div>
          {!atBottom && (
            <button className="scroll-latest" onClick={() => scrollToBottom(true)} title="Scroll to latest">
              ↓ Latest
            </button>
          )}
          {selAnchor && (
            <button
              type="button"
              className="annotation-comment-btn"
              style={{
                top: usesSoftKeyboard() ? selAnchor.rect.top + selAnchor.rect.height + 10 : selAnchor.rect.top - 34,
                left: selAnchor.rect.left + selAnchor.rect.width / 2,
              }}
              onClick={() => {
                const position = usesSoftKeyboard()
                  ? mobilePopoverPosition()
                  : { top: selAnchor.rect.top - 34, left: selAnchor.rect.left };
                const draft: CommentDraft = { id: draftID(selAnchor), anchor: selAnchor, position, text: '' };
                // Reopening an existing selection focuses its box instead of
                // duplicating it; different selections stay open together.
                const existing = commentDrafts.find((item) => item.id === draft.id);
                saveCommentDrafts(existing ? commentDrafts : [...commentDrafts, draft]);
                setFocusedDraftId(draft.id);
                clearPendingSelection();
              }}
            >
              💬 Comment
            </button>
          )}
          {draftsSessionId === agent.id && commentDrafts.map((draft) => (
            <CommentPopover
              key={draft.id}
              sessionId={agent.id}
              draft={draft}
              autoFocus={focusedDraftId === draft.id}
              onChange={(change) => saveCommentDrafts(commentDrafts.map((item) => item.id === draft.id ? { ...item, ...change } : item))}
              onCancel={() => saveCommentDrafts(commentDrafts.filter((item) => item.id !== draft.id))}
              onAdd={() => {
                void addAnnotation(agent.id, { seq: draft.anchor.seq, role: draft.anchor.role, quote: draft.anchor.quote }, draft.text.trim());
                window.getSelection()?.removeAllRanges();
                saveCommentDrafts(commentDrafts.filter((item) => item.id !== draft.id));
              }}
            />
          ))}
        </div>
        {attentionRequests.length > 0 && <AttentionPanel sessionId={agent.id} requests={attentionRequests} />}
        {annotations.length > 0 && (
          <AnnotationTray
            sessionId={agent.id}
            annotations={annotations}
            knownSeqs={knownSeqs}
            onJump={jumpToQuote}
            onUpdate={updateAnnotation}
            onRemove={removeAnnotation}
          />
        )}
        {taskList && <TaskList key={agent.id} item={taskList} sessionId={agent.id} />}
      </div>
      {audioPlaylist.length > 0 && <GlobalAudioPlayer sessionId={agent.id} />}
      {agent.subagent?.canSendToParent && <SubagentParentBar sessionId={agent.id} canSendText={agent.subagent.canPrompt} />}
      {agent.subagent && !agent.subagent.canPrompt ? (
        // A child the agent won't take prompts for stays readable; its
        // model/mode belong to the parent's run.
        <div className="prompt-bar prompt-readonly">
          <div className="prompt-main">
            <div className="prompt-text-wrap" title={agent.agent === 'claude'
              ? "Claude doesn't accept messages for its subagents."
              : 'Its agent process no longer runs this subagent (e.g. after a restart), so it can only be read.'}>
              <textarea disabled rows={1} aria-label="Message" placeholder={agent.agent === 'claude' ? "Claude subagents can't be messaged" : 'This subagent is no longer live'} />
            </div>
          </div>
        </div>
      ) : (
        <>
          <PromptBar sessionId={agent.id} working={agent.status === 'working' || agent.status === 'blocked'} subagent={agent.subagent} />
          {!agent.subagent && <SessionConfigBar sessionId={agent.id} sessionConfig={agent.sessionConfig} usage={agent.usage} />}
        </>
      )}
    </div>
  );
}

const SEND_TO_PARENT_HINT = 'Ordinary messages to a subagent only leave a quiet note for its parent; this delivers to the parent and wakes it.';

// Send-to-parent actions above a subagent child's composer: the child's latest
// reply, or (when the child takes prompts) the composer text instead — also
// Alt+Enter in the composer.
function SubagentParentBar({ sessionId, canSendText }: { sessionId: string; canSendText: boolean }) {
  const sendToParent = useStore((s) => s.subagentSendToParent);
  const draft = useStore((s) => s.drafts[sessionId] ?? '');
  const setDraft = useStore((s) => s.setDraft);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const text = canSendText ? draft.trim() : '';
  const send = async (withText: boolean) => {
    setSending(true);
    setError(null);
    try {
      const result = await sendToParent(sessionId, withText ? text : undefined);
      if (result.error) setError(result.error);
      else if (withText) setDraft(sessionId, '');
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : 'Could not send to the parent.');
    } finally {
      setSending(false);
    }
  };
  return (
    <div className="subagent-parent-bar">
      <button type="button" className="btn" disabled={sending} title={`Send this subagent's latest reply to its parent. ${SEND_TO_PARENT_HINT}`} onClick={() => void send(false)}>
        Send result to parent
      </button>
      {text && (
        <button type="button" className="btn" disabled={sending} title={`Send the composer text to the parent instead of this subagent (Alt+Enter). ${SEND_TO_PARENT_HINT}`} onClick={() => void send(true)}>
          Send text to parent
        </button>
      )}
      {error && <div className="prompt-attachment-error" role="alert">{error}</div>}
    </div>
  );
}

// A focused chat receives live ready events in message order. The engine's
// playlist already advances through completed clips sequentially on `ended`
// (see setPlaylist/activateSection in ui/src/audio/engine.ts), so this only
// needs to kick off playback for a freshly-arrived clip when nothing is
// already mid-playback — anything already playing will reach the new clip on
// its own once it's appended to the playlist.
//
// `revision` only advances on a live audio_state ready event (store.ts), not
// on snapshot replay/backfill — that's what keeps a reconnect or chat switch
// from re-triggering autoplay for old history. `seen` additionally guards
// against a duplicate revision bump for the same seq. A clip that finishes
// rendering after live audio was turned off stays silent.
function useLiveAudioAutoplay(sessionId: string, enabled: boolean, seq: number | null, revision: number) {
  const baseline = useRef({ sessionId, revision });
  const seen = useRef(new Set<number>());

  useEffect(() => {
    if (baseline.current.sessionId !== sessionId) {
      baseline.current = { sessionId, revision };
      seen.current = new Set();
      return;
    }
    if (baseline.current.revision === revision) return;
    baseline.current.revision = revision;
    if (!enabled || seq === null || seen.current.has(seq)) return;
    seen.current.add(seq);
    if (getState().status === 'playing') return;
    play(sessionId, seq);
  }, [sessionId, enabled, revision, seq]);
}

// The pending-annotation review tray, rendered above PromptBar (visual
// precedent: the queued-prompts tray in PromptBar below). Annotations are
// daemon-owned; edits/removes just send the WS message and wait for the
// `annotations` broadcast to update this list. The tray collapses like the
// task list and caps its height at a draggable fraction of the transcript
// area (half by default) so a long review never covers the conversation.
const ANNOTATION_TRAY_FRACTION_KEY = 'tandem.annotationTrayMaxFraction';
const ANNOTATION_TRAY_DEFAULT_FRACTION = 0.5;
const ANNOTATION_TRAY_MIN_FRACTION = 0.1;
const ANNOTATION_TRAY_MAX_FRACTION = 0.9;
const annotationTrayExpanded = new Map<string, boolean>();

// Whole percents keep the stored value and the inline style readable.
function clampTrayFraction(value: number) {
  return Math.round(Math.min(ANNOTATION_TRAY_MAX_FRACTION, Math.max(ANNOTATION_TRAY_MIN_FRACTION, value)) * 100) / 100;
}

function loadTrayFraction() {
  const saved = Number(localStorage.getItem(ANNOTATION_TRAY_FRACTION_KEY));
  return saved > 0 ? clampTrayFraction(saved) : ANNOTATION_TRAY_DEFAULT_FRACTION;
}

function saveTrayFraction(value: number) {
  if (value === ANNOTATION_TRAY_DEFAULT_FRACTION) localStorage.removeItem(ANNOTATION_TRAY_FRACTION_KEY);
  else localStorage.setItem(ANNOTATION_TRAY_FRACTION_KEY, String(value));
}

function AnnotationTray({
  sessionId,
  annotations,
  knownSeqs,
  onJump,
  onUpdate,
  onRemove,
}: {
  sessionId: string;
  annotations: Annotation[];
  knownSeqs: Set<number>;
  onJump: (seq: number, targetId: string) => boolean;
  onUpdate: (sessionId: string, id: string, comment: string) => Promise<AckResult>;
  onRemove: (sessionId: string, id: string) => Promise<AckResult>;
}) {
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editText, setEditText] = useState('');
  const [expanded, setExpanded] = useState(() => annotationTrayExpanded.get(sessionId) ?? true);
  const [fraction, setFraction] = useState(loadTrayFraction);
  const trayRef = useRef<HTMLDivElement>(null);

  const toggle = () => {
    annotationTrayExpanded.set(sessionId, !expanded);
    setExpanded(!expanded);
  };
  const commitFraction = (value: number) => {
    const next = clampTrayFraction(value);
    setFraction(next);
    saveTrayFraction(next);
  };
  // Dragging the top edge up grows the cap; measured against the transcript
  // area (the tray's parent) so the cap tracks window resizes.
  const startResize = (event: React.PointerEvent<HTMLDivElement>) => {
    const tray = trayRef.current;
    const area = tray?.parentElement?.getBoundingClientRect().height;
    if (!tray || !area) return;
    event.preventDefault();
    const handle = event.currentTarget;
    handle.setPointerCapture(event.pointerId);
    const startY = event.clientY;
    const startHeight = tray.getBoundingClientRect().height;
    let next = fraction;
    const move = (e: PointerEvent) => {
      next = clampTrayFraction((startHeight + startY - e.clientY) / area);
      setFraction(next);
    };
    const end = () => {
      handle.removeEventListener('pointermove', move);
      handle.removeEventListener('pointerup', end);
      handle.removeEventListener('pointercancel', end);
      saveTrayFraction(next);
    };
    handle.addEventListener('pointermove', move);
    handle.addEventListener('pointerup', end);
    handle.addEventListener('pointercancel', end);
  };

  const startEdit = (a: Annotation) => {
    setEditingId(a.id);
    setEditText(a.comment);
  };
  const saveEdit = async () => {
    if (!editingId) return;
    await onUpdate(sessionId, editingId, editText.trim());
    setEditingId(null);
    setEditText('');
  };

  return (
    <div
      ref={trayRef}
      className={`annotation-tray${expanded ? ' open' : ''}`}
      style={expanded ? { maxHeight: `${Math.round(fraction * 100)}%` } : undefined}
    >
      {expanded && (
        <div
          className="annotation-tray-resize"
          role="separator"
          aria-label="Resize annotations panel"
          aria-orientation="horizontal"
          aria-valuemin={ANNOTATION_TRAY_MIN_FRACTION * 100}
          aria-valuemax={ANNOTATION_TRAY_MAX_FRACTION * 100}
          aria-valuenow={Math.round(fraction * 100)}
          tabIndex={0}
          title="Drag to resize; double-click to reset"
          onPointerDown={startResize}
          onDoubleClick={() => commitFraction(ANNOTATION_TRAY_DEFAULT_FRACTION)}
          onKeyDown={(event) => {
            if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return;
            event.preventDefault();
            commitFraction(fraction + (event.key === 'ArrowUp' ? 0.05 : -0.05));
          }}
        />
      )}
      <button type="button" className="annotation-tray-header" aria-expanded={expanded} onClick={toggle}>
        <span className="task-list-chevron" aria-hidden="true">›</span>
        <span>Annotations ({annotations.length})</span>
      </button>
      {expanded && <div className="annotation-tray-body">
      {annotations.map((a) => {
        const available = knownSeqs.has(a.seq);
        const editing = editingId === a.id;
        return (
          <div className={`annotation-row${editing ? ' editing' : ''}`} id={annotationTargetId(a.id)} key={a.id}>
            <div
              className={`annotation-snippet${available ? '' : ' unavailable'}`}
              onClick={() => available && onJump(a.seq, annotationTargetId(a.id))}
              title={available ? 'Jump to source' : 'Context unavailable'}
            >
              <span className={`annotation-quote${available ? '' : ' unavailable'}`}>
                {available ? <>&ldquo;{previewText(a.quote, 90)}&rdquo;</> : 'context unavailable'}
              </span>
              {!editing && a.comment && <span className="annotation-comment">{a.comment}</span>}
            </div>
            {editing ? (
              <div className="annotation-edit">
                <MentionTextarea
                  sessionId={sessionId}
                  rows={2}
                  autoFocus
                  value={editText}
                  onValueChange={setEditText}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing && !usesSoftKeyboard()) {
                      e.preventDefault();
                      void saveEdit();
                    }
                  }}
                />
                <div className="annotation-edit-actions">
                  <button type="button" onClick={() => void saveEdit()}>Save</button>
                  <button type="button" onClick={() => setEditingId(null)}>Cancel</button>
                </div>
              </div>
            ) : (
              <div className="annotation-actions">
                <button type="button" onClick={() => startEdit(a)} title="Edit comment" aria-label="Edit annotation">Edit</button>
                <button type="button" onClick={() => void onRemove(sessionId, a.id)} title="Remove annotation" aria-label="Remove annotation">×</button>
              </div>
            )}
          </div>
        );
      })}
      </div>}
    </div>
  );
}

// The session's open request_attention items, docked at the bottom of the
// transcript. The rail card shows only a title and a short summary; this panel
// shows the agent's full markdown message, then Tandem's note on how the
// request clears. Collapsible like the annotation tray, expanded by default.
// A request that a later turn has outlived shrinks to one line.
const attentionPanelExpanded = new Map<string, boolean>();

function AttentionPanel({ sessionId, requests }: { sessionId: string; requests: AttentionItem[] }) {
  const [expanded, setExpanded] = useState(() => attentionPanelExpanded.get(sessionId) ?? true);
  const toggle = () => {
    attentionPanelExpanded.set(sessionId, !expanded);
    setExpanded(!expanded);
  };
  const [opened, setOpened] = useState<Record<string, boolean>>({});
  const detailsOf = (request: AttentionItem) => request.details as { body?: string; stale?: boolean } | undefined;
  const isShrunk = (request: AttentionItem) => !!detailsOf(request)?.stale && !opened[request.id];
  // Stale requests are one line each, so they need no header to fold them.
  const allStale = requests.every((request) => detailsOf(request)?.stale);
  const label = requests.length === 1 ? 'Attention requested' : `Attention requested (${requests.length})`;
  return (
    <div className={`attention-panel${expanded ? ' open' : ''}`}>
      {!allStale && (
        <button type="button" className="attention-panel-header" aria-expanded={expanded} onClick={toggle}>
          <span className="task-list-chevron" aria-hidden="true">›</span>
          <span>{label}</span>
        </button>
      )}
      {(expanded || allStale) && (
        <div className="attention-panel-body">
          {requests.map((request) => {
            const details = detailsOf(request);
            const body = details?.body || request.message || '';
            const shrunk = isShrunk(request);
            return (
              <div className="attention-request" key={request.id}>
                <AttentionRequestHead
                  id={request.id}
                  title={request.title}
                  stale={details?.stale ? { open: !shrunk, toggle: () => setOpened((prev) => ({ ...prev, [request.id]: shrunk })) } : undefined}
                />
                <div hidden={shrunk}>
                  {body && <div className="attention-request-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(body) }} onClick={handleCodeCopyClick} />}
                </div>
              </div>
            );
          })}
          {requests.some((request) => !isShrunk(request)) && (
            <div className="attention-panel-note">
              Tandem: your next message to this session (prompt, steer, or aside) clears {requests.length === 1 ? 'this request' : 'these requests'}. Reply below; a queued reply reaches the agent after its current turn.
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function AttentionRequestHead({ id, title, stale }: { id: string; title: string; stale?: { open: boolean; toggle: () => void } }) {
  const act = useStore((s) => s.actOnSystemNotification);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const dismiss = async () => {
    setBusy(true);
    setError('');
    const result = await act(id, 'dismiss');
    // On success the feed drops the request and this unmounts.
    if (result.error) {
      setError(result.error);
      setBusy(false);
    }
  };
  return (
    <>
      <div className="attention-request-head">
        {stale ? (
          <button type="button" className="attention-request-stale" aria-expanded={stale.open} title={title} onClick={stale.toggle}>Still waiting: {title}</button>
        ) : (
          <div className="attention-request-title">{title}</div>
        )}
        <button type="button" className="btn ghost" disabled={busy} title="Clear this request without answering" aria-label={`Dismiss: ${title}`} onClick={() => void dismiss()}>Dismiss</button>
      </div>
      {error && <div className="attention-request-error" role="alert">{error}</div>}
    </>
  );
}

// renderMarkdown wraps fenced code blocks with a `[data-copy-btn]` button;
// since that HTML is injected via innerHTML we can't attach a React handler
// to the button itself, so we delegate from the containing message div.
function handleCodeCopyClick(e: React.MouseEvent<HTMLDivElement>) {
  const target = e.target as HTMLElement;
  const btn = target.closest('[data-copy-btn]') as HTMLButtonElement | null;
  if (!btn) return;
  const code = btn.parentElement?.querySelector('pre code');
  const text = code?.textContent ?? '';
  navigator.clipboard.writeText(text).then(() => {
    const prevLabel = btn.textContent;
    btn.textContent = 'Copied!';
    btn.classList.add('copied');
    window.setTimeout(() => {
      btn.textContent = prevLabel;
      btn.classList.remove('copied');
    }, 1500);
  });
}

// Truncates for compact display (citation chips, tray snippets) — the full
// text is still sent/stored; this is purely a rendering affordance.
function previewText(text: string, max: number): string {
  return text.length > max ? `${text.slice(0, max - 1)}…` : text;
}

// A `quote` prompt block rendered as a citation chip in a sent user message —
// click to scroll to (and flash) the row it references.
function QuoteChip({
  block,
  targetId,
  onJump,
}: {
  block: Extract<PromptBlock, { type: 'quote' }>;
  targetId: string;
  onJump: (seq: number, targetId: string) => boolean;
}) {
  return (
    <div id={targetId} className={`citation-chip${block.refSeq > 0 ? ' citation-chip-linked' : ''}`} onClick={block.refSeq > 0 ? () => onJump(block.refSeq, targetId) : undefined} title={block.refSeq > 0 ? `Jump to the referenced ${block.role} quote` : `${block.role} quote`}>
      <div className="citation-chip-quote">&ldquo;{previewText(block.quote, 160)}&rdquo;</div>
      {block.comment && <div className="citation-chip-comment">{block.comment}</div>}
    </div>
  );
}

function Row({
  item,
  entering,
  commands,
  sessionId,
  canRenderAudio,
  cachedAudio,
  renderingAudio,
  quoteLinks,
  onRespond,
  onRateLimitToggle,
  onJumpToQuote,
  onJumpToLinkedBlock,
  onOpenPeer,
  onFork,
  onSendTo,
  onSendToPaddler,
  subagentActivity,
}: {
  item: Item;
  entering: boolean;
  commands: SlashCommand[];
  sessionId: string;
  canRenderAudio: boolean;
  cachedAudio: boolean;
  renderingAudio: boolean;
  quoteLinks: QuoteLink[];
  onRespond: (optionId: string) => void;
  onRateLimitToggle: (enabled: boolean) => Promise<AckResult>;
  onJumpToQuote: (seq: number, targetId: string) => boolean;
  onJumpToLinkedBlock: (targetId: string) => void;
  onOpenPeer: (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => void;
  // Offered on user messages when the agent can fork: with no argument it
  // forks after this message's turn; with blocks it forks before the message
  // and sends them in its place.
  onFork?: (edit?: PromptBlock[]) => Promise<AckResult>;
  onSendTo?: (targetId: string) => Promise<AckResult>;
  onSendToPaddler?: (target: QuickSendTarget) => Promise<AckResult>;
  // Rendered transcript nodes attributed to this tool call's sub-agent.
  subagentActivity?: React.ReactNode;
}) {
  const sourceRef = useRef<HTMLElement>(null);
  const [userMenu, setUserMenu] = useState<{ x: number; y: number; image?: MenuImage } | null>(null);
  const [editingUser, setEditingUser] = useState(false);
  // Latched at mount so re-renders while the row streams cannot restart (or cut
  // short) the entrance animation, then dropped once it has played -- leaving it
  // on would collide with the update-flash animation on the same element.
  const [enterClass, setEnterClass] = useState(entering ? ' ev-enter' : '');
  useEffect(() => {
    if (!enterClass) return;
    const timer = window.setTimeout(() => setEnterClass(''), 255);
    return () => window.clearTimeout(timer);
  }, [enterClass]);
  // A user prompt can change after it is first rendered (an image attachment
  // finishing upload, a quote resolving); flash so the edit is noticeable.
  const userFlash = useUpdateFlash(
    item.kind === 'user' ? item.blocks.map((b) => (b.type === 'text' ? b.text : b.type)).join('\u0000') : null,
  );
  // A streaming message re-renders its markdown on every chunk, which replaces
  // the row's DOM and collapses any selection in it. Hold the last rendered
  // HTML while the pointer is pressed in the row or a selection touches it, so
  // an in-progress reply can be selected and commented on; the row catches up
  // as soon as the selection clears.
  const messageText = item.kind === 'message' ? item.text : null;
  const messageHtml = useMemo(() => (messageText == null ? '' : renderMarkdown(messageText)), [messageText]);
  const shownHtml = useRef(messageHtml);
  const pressed = useRef(false);
  const [, refresh] = useReducer((n: number) => n + 1, 0);
  if (shownHtml.current !== messageHtml && !pressed.current && !selectionWithin(sourceRef.current)) shownHtml.current = messageHtml;
  const held = shownHtml.current !== messageHtml;
  useEffect(() => {
    if (!held) return;
    document.addEventListener('selectionchange', refresh);
    return () => document.removeEventListener('selectionchange', refresh);
  }, [held]);
  const holdWhilePressed = () => {
    pressed.current = true;
    const release = () => {
      pressed.current = false;
      window.removeEventListener('pointerup', release);
      window.removeEventListener('pointercancel', release);
      refresh();
    };
    window.addEventListener('pointerup', release);
    window.addEventListener('pointercancel', release);
  };
  // Re-highlighting unwraps and rebuilds the text nodes under the row, which
  // would yank an in-progress native selection anchored inside them. Every
  // transcript event rebuilds every item object, so key the pass on the links'
  // and the row's rendered content rather than on object identity.
  const quoteLinksKey = quoteLinks.map((link) => `${link.targetId}\u0000${link.quote}`).join('\u0001');
  const highlightSource = item.kind === 'message'
    ? shownHtml.current
    : item.kind === 'thought'
      ? item.text
      : item.kind === 'user'
        ? JSON.stringify(item.blocks)
        : '';
  useLayoutEffect(() => {
    if (sourceRef.current) applyQuoteHighlights(sourceRef.current, quoteLinks);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [quoteLinksKey, highlightSource, commands]);

  const onSourceClick = (event: React.MouseEvent<HTMLElement>) => {
    const highlight = (event.target as HTMLElement).closest<HTMLElement>('.annotation-quote-highlight');
    const targetId = highlight?.dataset.annotationTargets?.split('|')[0];
    if (!targetId) return;
    event.preventDefault();
    event.stopPropagation();
    onJumpToLinkedBlock(targetId);
  };

  // Native <details> only toggles from its summary. On a phone the expanded
  // thought body is otherwise a large dead tap target, so make a normal tap in
  // it dismiss the thought as well. Keep summary taps native (and desktop text
  // selection/click behavior unchanged).
  const onThoughtClick = (event: React.MouseEvent<HTMLDetailsElement>) => {
    onSourceClick(event);
    if (
      usesSoftKeyboard()
      && event.currentTarget.open
      && !(event.target as HTMLElement).closest('summary')
    ) event.currentTarget.open = false;
  };

  switch (item.kind) {
    case 'user':
      if (editingUser && onFork) {
        return <UserMessageEditor blocks={item.blocks} onSubmit={(blocks) => onFork(blocks)} onCancel={() => setEditingUser(false)} />;
      }
      return (
        <div
          ref={sourceRef as React.RefObject<HTMLDivElement>}
          className={`ev user${enterClass}${userFlash ? ` ${userFlash}` : ''}`}
          data-seq={item.seq}
          data-role="user"
          data-key={item.key}
          onClick={onSourceClick}
          onContextMenu={onFork || onSendTo ? (event) => {
            // Leave the native menu for copying a text selection.
            if (window.getSelection()?.toString()) return;
            event.preventDefault();
            const img = (event.target as HTMLElement).closest<HTMLImageElement>('img.transcript-image');
            const image = img ? { src: img.currentSrc || img.src, name: img.alt } : undefined;
            setUserMenu({ x: Math.min(event.clientX, window.innerWidth - 200), y: Math.min(event.clientY, window.innerHeight - (image ? 240 : 170)), image });
          } : undefined}
        >
          {item.blocks.map((block, i) => {
            if (block.type === 'text') return <UserMarkdown key={i} text={block.text} commands={commands} />;
            if (block.type === 'image') return <TranscriptImage key={`${block.assetId}-${i}`} block={block} />;
            return <QuoteChip key={i} block={block} targetId={citationTargetId(item.seq, i)} onJump={onJumpToQuote} />;
          })}
          {userMenu && (
            <UserMessageMenu
              position={userMenu}
              image={userMenu.image}
              sessionId={sessionId}
              onClose={() => setUserMenu(null)}
              onEdit={onFork ? () => { setUserMenu(null); setEditingUser(true); } : undefined}
              onFork={onFork}
              onSendTo={onSendTo}
              onSendToPaddler={onSendToPaddler}
            />
          )}
        </div>
      );
    case 'message':
      return (
        <div
          className="ev msg"
          ref={sourceRef as React.RefObject<HTMLDivElement>}
          data-seq={item.seq}
          data-role="assistant"
          data-key={item.key}
          onPointerDown={holdWhilePressed}
          onClick={(event) => {
            if ((event.target as HTMLElement).closest('.annotation-quote-highlight')) onSourceClick(event);
            else handleCodeCopyClick(event);
          }}
        >
          <div className="message-content markdown" dangerouslySetInnerHTML={{ __html: shownHtml.current }} />
          <MessageAudio sessionId={sessionId} seq={item.seq} enabled={canRenderAudio} cachedAudio={cachedAudio} renderingAudio={renderingAudio} />
        </div>
      );
    case 'thought':
      return (
        <details ref={sourceRef as React.RefObject<HTMLDetailsElement>} className="ev thought" data-seq={item.seq} data-role="thought" data-key={item.key} onClick={onThoughtClick}>
          <summary>thinking…</summary>
          {item.text}
        </details>
      );
    case 'tool':
      return <ToolCard item={item} sessionId={sessionId} enterClass={enterClass} subagentActivity={subagentActivity} />;
    case 'compaction':
      return <CompactionCard item={item} enterClass={enterClass} />;
    case 'plan':
      return <TaskList item={item} sessionId={sessionId} />;
    case 'terminal':
      return (
        <div className="mini-term">
          <div className="th">▌ terminal {item.termId}{item.truncated ? ' (truncated)' : ''}</div>
          {item.text}
        </div>
      );
    case 'permission':
      return (
        <div className="inline-approval">
          <div className="permission-request-label">Permission request</div>
          <PermissionRequestDetails title={item.title} source={item.source} />
          <PermissionActions options={item.options} onRespond={onRespond} />
        </div>
      );
    case 'elicitation':
      return item.open
        ? <div className="inline-approval"><ElicitationCard sessionId={sessionId} reqId={item.reqId} request={item.request} /></div>
        : <ElicitationRecord request={item.request} resolution={item.resolution} content={item.content} via={item.via} />;
    case 'error':
      if (item.authMethods) return <AgentSignInNotice sessionId={sessionId} message={item.message} methods={item.authMethods} />;
      return <div className="err-banner">⛔ {item.message}</div>;
    case 'mcp-auth':
      return <McpAuthNotice server={item.server} serverKey={item.serverKey} />;
    case 'workspace-rebuilt': {
      const at = item.commit.slice(0, 10);
      return (
        <div className="warn-banner">
          {item.from === 'saved-tip'
            ? <>Branch <code>{item.branch}</code> had been deleted. Recreated it at its last commit <code>{at}</code>, so nothing was lost.</>
            : <>Branch <code>{item.branch}</code> had been deleted and its last commit was not recorded. Recreated it from{' '}
                {item.from === 'integration' ? <code>{item.ref.replace(/^refs\/(heads|remotes)\//, '')}</code> : 'the commit this session started from'}{' '}
                (<code>{at}</code>). Commits that were not merged there are missing from this checkout.</>}
        </div>
      );
    }
    case 'agent-message':
      return <AgentMessageCard item={item} enterClass={enterClass} onOpenPeer={onOpenPeer} />;
    case 'session-message':
      return <SessionMessageCard item={item} sessionId={sessionId} enterClass={enterClass} />;
    case 'spawn-prompt':
      return (
        <details className="spawn-prompt" aria-label="Spawn context">
          <summary>Spawn context</summary>
          <div className="markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.text) }} onClick={handleCodeCopyClick} />
        </details>
      );
    case 'artifact':
      return <ArtifactCard sessionId={sessionId} artifact={item.artifact} />;
    case 'rate-limit':
      return <RateLimitWidget item={item} onToggle={onRateLimitToggle} />;
    case 'aside':
      return (
        <section className="aside-card" aria-label="Context-isolated aside">
          <div className="aside-label">Aside · excluded from future turns</div>
          <div className="aside-question"><SkillText text={item.question} commands={commands} /></div>
          {item.thought && <details className="aside-thought"><summary>thinking…</summary>{item.thought}</details>}
          {item.answer && <div className="aside-answer markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.answer) }} onClick={handleCodeCopyClick} />}
          {!item.complete && !item.answer && <div className="aside-pending">Asking in existing context…</div>}
          {item.error && <div className="aside-error">{item.error}</div>}
        </section>
      );
  }
}

function agentPeerRef(sessions: Record<string, SessionView>, hosts: FederationHost[], peer: AgentAddress): string {
  const session = findAgentByAddress(sessions, hosts, peer);
  return session ? sessionRef(session, hosts) : addressRef(hosts, peer);
}

function agentMessageKind(envelope: AgentEnvelope): string {
  return envelope.kind === 'system' && envelope.system?.event ? `system · ${envelope.system.event}` : envelope.progress ? 'progress' : envelope.kind;
}

const INBOX_SOURCE_LABEL: Record<string, string> = {
  timer_fired: 'timer', trigger_fired: 'trigger', intent_fired: 'standing intent', script_reported: 'script', quick_send: 'quick send',
};

function blocksText(blocks: PromptBlock[], separator: string): string {
  return blocks.filter((block): block is Extract<PromptBlock, { type: 'text' }> => block.type === 'text').map((block) => block.text).join(separator).trim();
}

// The blocks the user wrote for a queued prompt, without the notes Tandem
// appends for the agent; null when someone or something else wrote it.
function queuedUserBlocks({ blocks, event }: QueuedPrompt): PromptBlock[] | null {
  if (!event) return blocks;
  if (event.kind === 'user_message' && event.orchestration?.source === 'quick_send') return event.blocks ?? [{ type: 'text', text: event.text ?? '' }];
  return null;
}

function QueuedPromptPreview({ queued }: { queued: QueuedPrompt }) {
  const { event } = queued;
  const envelope = event?.kind === 'agent_message' ? event.envelope : null;
  const peerRef = useStore((s) => (envelope ? agentPeerRef(s.sessions, s.hosts, envelope.from) : ''));
  if (envelope) {
    return <>
      <span className="prompt-queue-peer" title={`Message from ${peerRef}`}>✉ {peerRef}</span>
      <span className="agent-msg-kind">{agentMessageKind(envelope)}</span>
      <span className="prompt-queue-preview" title={envelope.body}>{envelope.body || envelope.attachments?.map((file) => file.name).join(', ')}</span>
    </>;
  }
  const blocks = queuedUserBlocks(queued) ?? queued.blocks;
  const source = event?.kind === 'user_message' ? event.orchestration?.source : undefined;
  const images = blocks.filter((block) => block.type === 'image').length;
  const preview = blocksText(blocks, ' ') || `${images} image${images === 1 ? '' : 's'}`;
  return <>
    {source && <span className="agent-msg-kind">{INBOX_SOURCE_LABEL[source] ?? source.replace(/_/g, ' ')}</span>}
    <span className="prompt-queue-preview" title={preview}>{preview}</span>
  </>;
}

// A message to or from another agent (docs/agent-messaging.md). The peer name
// opens that agent; data-envelope-id lets the peer's transcript be scrolled to
// the card for the same envelope.
function AgentMessageCard({ item, enterClass, onOpenPeer }: { item: Extract<Item, { kind: 'agent-message' }>; enterClass: string; onOpenPeer: (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => void }) {
  const hosts = useStore((s) => s.hosts);
  const sessions = useStore((s) => s.sessions);
  const { envelope, direction } = item;
  const peer = direction === 'in' ? envelope.from : envelope.to;
  const peerRef = agentPeerRef(sessions, hosts, peer);
  const kind = agentMessageKind(envelope);
  return (
    <section
      className={`agent-msg ${direction} kind-${envelope.kind}${item.error ? ' failed' : ''}${enterClass}`}
      data-envelope-id={envelope.id}
      aria-label={direction === 'in' ? 'Message from another agent' : 'Message to another agent'}
    >
      <header className="agent-msg-head">
        <span className="agent-msg-dir">{direction === 'in' ? '✉ from' : '→'}</span>
        <button type="button" className="agent-msg-peer" title={`Open ${peerRef}`} onClick={() => onOpenPeer(peer, envelope.id, direction)}>
          {peerRef}
        </button>
        <span className="agent-msg-kind">{kind}</span>
        <span className={`agent-msg-status ${item.status}`}>{item.status}{item.error ? ` · ${item.error}` : ''}</span>
      </header>
      {envelope.body && <div className="agent-msg-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(envelope.body) }} onClick={handleCodeCopyClick} />}
      {envelope.attachments?.map((file, i) => file.assetId
        ? <TranscriptImage key={i} block={{ type: 'image', assetId: file.assetId, mimeType: file.mimeType ?? 'image/jpeg', name: file.name }} />
        : <div key={i} className="agent-msg-body">📎 {file.name}</div>)}
    </section>
  );
}

// A message between this session and another session of its ACP subagent
// tree (docs/subagents.md): Claude's delegation to a subagent and its reply,
// which stand in for the Agent/Task tool call, or omp's agent messaging. The
// peer opens that session.
function SessionMessageCard({ item, sessionId, enterClass }: { item: Extract<Item, { kind: 'session-message' }>; sessionId: string; enterClass: string }) {
  const sessions = useStore((s) => s.sessions);
  const focus = useStore((s) => s.focus);
  const from = sessions[sessionId];
  const peer = from ? subagentPeer(sessions, from, item.peer) : undefined;
  const label = peer?.subagent?.title || peer?.name || item.peer;
  return (
    <section className={`agent-msg session-msg ${item.direction}${enterClass}`} aria-label={item.direction === 'in' ? 'Message from a subagent session' : 'Message to a subagent session'}>
      <header className="agent-msg-head">
        <span className="agent-msg-dir">{item.direction === 'in' ? '✉ from' : '→'}</span>
        {peer ? (
          <button type="button" className="agent-msg-peer" title={`Open ${label}`} onClick={() => { focus(peer.id); useStore.getState().revealInRail(peer.id); }}>{label}</button>
        ) : (
          <span className="agent-msg-peer">{label}</span>
        )}
        {peer?.subagent && <span className="agent-msg-kind">{peer.subagent.description || 'subagent'}</span>}
      </header>
      <div className="agent-msg-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.text) }} onClick={handleCodeCopyClick} />
    </section>
  );
}

// Buttons on a tool call that launched or operates on subagent sessions,
// each focusing that session. Ids without a known session render nothing.
function SubagentLinks({ sessionId, externalIds }: { sessionId: string; externalIds: string[] }) {
  const sessions = useStore((s) => s.sessions);
  const focus = useStore((s) => s.focus);
  const from = sessions[sessionId];
  const targets = from ? externalIds.flatMap((id) => {
    const target = subagentPeer(sessions, from, id);
    return target?.subagent?.externalId === id ? [target] : [];
  }) : [];
  if (targets.length === 0) return null;
  return (
    <span className="subagent-links">
      {targets.map((target) => (
        <button
          key={target.id}
          type="button"
          className="subagent-link"
          title={`Open subagent session ${target.subagent?.title || target.name}`}
          onClick={(event) => { event.stopPropagation(); focus(target.id); useStore.getState().revealInRail(target.id); }}
        >
          Open {target.subagent?.title || target.name} ↗
        </button>
      ))}
    </span>
  );
}

function RateLimitWidget({ item, onToggle }: { item: Extract<Item, { kind: 'rate-limit' }>; onToggle: (enabled: boolean) => Promise<AckResult> }) {
  const [now, setNow] = useState(Date.now());
  const [enabled, setEnabled] = useState(item.enabled);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => setEnabled(item.enabled), [item.enabled]);
  useEffect(() => {
    if (item.state !== 'pending') return;
    const timer = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, [item.state]);
  const remaining = Math.max(0, item.resetAt - now);
  const minutes = Math.ceil(remaining / 60_000);
  const resetLabel = new Intl.DateTimeFormat(undefined, { weekday: 'short', hour: 'numeric', minute: '2-digit', timeZoneName: 'short' }).format(new Date(item.resetAt));
  return (
    <section className={`rate-limit-card ${item.state}`} aria-label="Usage limit">
      <div className="rate-limit-icon" aria-hidden="true">◷</div>
      <div className="rate-limit-copy">
        <strong>{item.state === 'sent' ? 'Continuation sent' : item.state === 'failed' ? 'Could not continue automatically' : item.enabled ? 'Wake-up scheduled' : 'Usage limit reached'}</strong>
        <span>{item.state === 'pending' ? `${item.enabled ? 'Will wake' : 'Resets'} ${resetLabel}${minutes > 0 ? ` · in about ${minutes} min` : ''}` : item.error ?? (item.state === 'sent' ? 'Sent the scheduled message to the agent.' : '')}</span>
      </div>
      {item.state === 'pending' && (
        <label className="rate-limit-toggle">
          <span>Wake after reset</span>
          <input
            type="checkbox"
            role="switch"
            checked={enabled}
            onChange={(event) => {
              const next = event.target.checked;
              setEnabled(next);
              setError(null);
              void onToggle(next).then((result) => {
                if (result.error) {
                  setEnabled(item.enabled);
                  setError(result.error);
                }
              });
            }}
          />
        </label>
      )}
      {error && <span role="alert">{error}</span>}
    </section>
  );
}

// Rows are pure presentation: no media element, no local playback state.
// `cachedAudio`/`renderingAudio` come from the daemon-owned audio state
// (store.ts); this component's own state is just "have I fetched/kicked off
// a clip for this seq" bookkeeping, delegated to the shared engine
// (ui/src/audio/engine.ts) for everything about actually playing it.
function MessageAudio({ sessionId, seq, enabled, cachedAudio, renderingAudio }: { sessionId: string; seq: number; enabled: boolean; cachedAudio: boolean; renderingAudio: boolean }) {
  const [prefetching, setPrefetching] = useState(false);
  const [prefetched, setPrefetched] = useState(false);
  const [pending, setPending] = useState(false);
  const [manuallyRendered, setManuallyRendered] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // A cached clip is daemon-confirmed ready; prefetch its bytes eagerly
  // (batched newest-first by the engine) so the InlineAudioBar it renders can
  // start playback without a fetch delay the first time it's tapped.
  useEffect(() => {
    if (!cachedAudio || prefetched || prefetching || error) return;
    setPrefetching(true);
    void prefetchClip(sessionId, seq)
      .then(() => setPrefetched(true))
      .catch((cause: unknown) => setError(cause instanceof Error ? cause.message : String(cause)))
      .finally(() => setPrefetching(false));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cachedAudio]);

  const onListen = async () => {
    setPending(true);
    setError(null);
    try {
      await renderClip(sessionId, seq);
      setManuallyRendered(true);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setPending(false);
    }
  };

  const ready = prefetched || manuallyRendered;
  // A cached clip is known to become a player, so render its full in-flow
  // placeholder immediately. This keeps its row at the final player height
  // while the browser fetches the retained daemon bytes.
  const playerPending = renderingAudio || pending || prefetching || (cachedAudio && !ready && !error);

  return (
    <div className={`message-audio${ready || playerPending ? '' : ' message-listen'}`}>
      {ready ? <InlineAudioBar sessionId={sessionId} seq={seq} /> : playerPending ? (
        <div className="message-audio-placeholder" role="status">{renderingAudio || pending ? 'Rendering speech…' : 'Loading speech…'}</div>
      ) : (
        <button type="button" onClick={() => void onListen()} disabled={!enabled || pending} title={enabled ? 'Render this response as speech' : 'Available when the response is complete'}>
          Listen
        </button>
      )}
      {error && <span className="message-audio-error" role="alert">{error}</span>}
    </div>
  );
}

// Task list expansion per session, kept across focus switches (the pane
// remounts the card for each session) for the lifetime of the page.
const taskListExpanded = new Map<string, boolean>();
// A finished task list the user dismissed, per session, keyed by the plan's
// contents so a new or changed plan shows again.
const taskListDismissed = new Map<string, string>();

function TaskList({ item, sessionId }: { item: Extract<Item, { kind: 'plan' }>; sessionId: string }) {
  const [expanded, setExpanded] = useState(() => taskListExpanded.get(sessionId) ?? true);
  const planKey = useMemo(() => JSON.stringify([item.entries, item.phases]), [item.entries, item.phases]);
  const [dismissed, setDismissed] = useState(() => taskListDismissed.get(sessionId));
  const done = item.phases
    ? item.phases.reduce((count, phase) => count + closedTasks(phase), 0)
    : item.entries.filter((entry) => entry.status === 'done').length;
  const total = item.phases
    ? item.phases.reduce((count, phase) => count + phase.tasks.length, 0)
    : item.entries.length;
  if (dismissed === planKey) return null;
  const finished = total > 0 && done === total;
  return (
    <details
      className="task-list card"
      open={expanded}
      onToggle={(event) => {
        const open = event.currentTarget.open;
        taskListExpanded.set(sessionId, open);
        setExpanded(open);
      }}
    >
      <summary className="card-head">
        <span className="task-list-chevron" aria-hidden="true">›</span>
        <span className="title">Task list</span>
        <span className="task-list-progress">{done}/{item.entries.length}</span>
        {finished && (
          <button
            type="button"
            className="task-list-dismiss"
            title="Hide the finished task list"
            aria-label="Hide task list"
            onClick={(event) => {
              event.preventDefault();
              event.stopPropagation();
              taskListDismissed.set(sessionId, planKey);
              setDismissed(planKey);
            }}
          >
            ×
          </button>
        )}
      </summary>
      {item.phases ? (
        <div className="plan plan-phases">
          {item.phases.map((phase) => (
            <section key={phase.name} aria-label={phase.name}>
              <h3 className="plan-phase-heading">
                {phase.name} <span className="task-list-progress">{closedTasks(phase)}/{phase.tasks.length}</span>
              </h3>
              <ul className="plan-tasks">
                {phase.tasks.map((task) => (
                  <PlanTask key={task.content} label={task.content} status={task.status === 'completed' ? 'done' : task.status} />
                ))}
              </ul>
            </section>
          ))}
        </div>
      ) : (
        <ul className="plan">
          {item.entries.map((entry, index) => <PlanTask key={index} {...entry} />)}
        </ul>
      )}
    </details>
  );
}

function closedTasks(phase: NonNullable<PlanEvent['phases']>[number]) {
  let closed = 0;
  for (const task of phase.tasks) if (task.status === 'completed' || task.status === 'abandoned') closed++;
  return closed;
}

function PlanTask({ label, status }: PlanEvent['entries'][number] | { label: string; status: 'abandoned' }) {
  const [mark, description] = planStatusDisplay[status];
  return (
    <li className={status}>
      <span className="mark" role="img" aria-label={description} title={description}>{mark}</span>
      <span>{label}</span>
    </li>
  );
}

const planStatusDisplay = {
  done: ['✓', 'Completed'],
  in_progress: ['▸', 'In progress'],
  abandoned: ['–', 'Abandoned'],
  pending: ['○', 'Pending'],
};

function assetUrl(sessionId: string, assetId: string): string {
  return `/api/agents/${encodeURIComponent(sessionId)}/assets/${encodeURIComponent(assetId)}`;
}

function TranscriptImage({ block }: { block: Extract<PromptBlock, { type: 'image' }> }) {
  const sessionId = useStore((s) => s.focusedId);
  const [src, setSrc] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    if (!sessionId) return;
    const controller = new AbortController();
    let objectUrl: string | null = null;
    void fetch(assetUrl(sessionId, block.assetId), {
      headers: storedToken() ? { Authorization: `Bearer ${storedToken()}` } : {},
      signal: controller.signal,
    })
      .then((response) => {
        if (!response.ok) throw new Error(`asset fetch failed (${response.status})`);
        return response.blob();
      })
      .then((blob) => {
        objectUrl = URL.createObjectURL(blob);
        setSrc(objectUrl);
      })
      .catch((error: unknown) => {
        if (!(error instanceof DOMException && error.name === 'AbortError')) setFailed(true);
      });
    return () => {
      controller.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [sessionId, block.assetId]);

  if (failed) return <div className="transcript-image-failed" data-quote-ignore>{`Image unavailable: ${block.name ?? 'attachment'}`}</div>;
  if (!src) return <div className="transcript-image-loading" data-quote-ignore>{`Loading ${block.name ?? 'image'}…`}</div>;
  return <img className="transcript-image" src={src} alt={block.name ?? 'Uploaded image'} />;
}

// ACP tool_call content is an array of ToolCallContent blocks — most are
// `{ type: 'content', content: { type: 'text', text } }`, some are
// `{ type: 'diff', path, oldText, newText }`. Flatten to plain text for
// display rather than dumping the raw JSON envelope.
type ToolImage =
  | ({ type: 'image' } & ImageAssetRef)
  | { type: 'image'; data: string; mimeType: string; name?: string };

type ToolDiff = { path: string; oldText: string; newText: string };

function parseToolContent(content: unknown): { text: string | null; images: ToolImage[]; diffs: ToolDiff[] } {
  if (content == null) return { text: null, images: [], diffs: [] };
  if (typeof content === 'string') return { text: content || null, images: [], diffs: [] };
  if (Array.isArray(content)) {
    const images: ToolImage[] = [];
    const diffs: ToolDiff[] = [];
    const parts = content
      .map((block: any) => {
        if (block?.type === 'content' && block.content?.type === 'text') return block.content.text ?? '';
        if (block?.type === 'content' && block.content?.type === 'image' && block.content.assetId && block.content.mimeType) {
          images.push({ type: 'image', assetId: block.content.assetId, mimeType: block.content.mimeType, name: block.content.name });
          return null;
        }
        // Inline data only exists in transcripts written before tool images
        // were asset-backed. Render it for replay compatibility; new events
        // are normalized by the daemon before persistence.
        if (block?.type === 'content' && block.content?.type === 'image' && block.content.data && block.content.mimeType) {
          images.push({ type: 'image', data: block.content.data, mimeType: block.content.mimeType, name: block.content.name });
          return null;
        }
        // Older events may still contain uncaptured local resource links. Keep
        // them legible even though browsers cannot load local paths directly.
        if (block?.type === 'content' && block.content?.type === 'resource_link') return block.content.name ?? block.content.uri ?? null;
        if (block?.type === 'diff' && typeof block.path === 'string') {
          diffs.push({ path: block.path, oldText: typeof block.oldText === 'string' ? block.oldText : '', newText: typeof block.newText === 'string' ? block.newText : '' });
        }
        return null;
      })
      .filter((s): s is string => !!s);
    return { text: parts.length ? parts.join('\n') : null, images, diffs };
  }
  return { text: JSON.stringify(content, null, 2), images: [], diffs: [] };
}

// ACP diff content holds the complete before/after text instead of a unified
// patch. Synthesize one so tool results use the same readable renderer as the
// workspace Diff tab.
function toolDiffPatch({ path, oldText, newText }: ToolDiff): string {
  return createUnifiedPatch(path, oldText, newText);
}

// rawInput is the ACP tool_call's arguments (e.g. { path, content } for a
// write) — kept separate from `content`, which is the tool's *output*. Shown
// as pretty-printed JSON since it's a structured params object, not prose.
function formatArgs(rawInput: unknown): string | null {
  if (rawInput == null) return null;
  if (typeof rawInput === 'string') return rawInput || null;
  try {
    const s = JSON.stringify(rawInput, null, 2);
    return s === '{}' ? null : s;
  } catch {
    return null;
  }
}

// A shell command run via the 'execute' tool kind carries its command text in
// rawInput.command (structured) — MCP-routed calls nest their params one level
// down under `arguments`. Fall back to the title, which agents that skip
// rawInput (e.g. a generic tool name) or a bare literal title don't give us
// a struct for; `fromInput` records whether the command text actually came
// from rawInput, since a title fallback leaves the real arguments unshown.
function terminalCommand(item: Extract<Item, { kind: 'tool' }>): { text: string; fromInput: boolean } | null {
  for (const source of [item.rawInput, (item.rawInput as { arguments?: unknown } | null)?.arguments]) {
    if (source && typeof source === 'object' && 'command' in source) {
      const cmd = (source as { command?: unknown }).command;
      if (typeof cmd === 'string' && cmd) return { text: cmd, fromInput: true };
    }
  }
  if (item.title && item.title !== 'Terminal') return { text: item.title, fromInput: false };
  return null;
}

// A human-readable statement of what a tool call is for: Claude's Bash tool
// carries it as rawInput.description, omp as the call's `_meta.intent` (the
// daemon's `intent`). Claude's ACP bridge also reports the description as the
// call's text content until real output arrives, so it would otherwise
// masquerade as the command's output while pending.
function toolDescription(item: Extract<Item, { kind: 'tool' }>): string | null {
  for (const source of [item.rawInput, (item.rawInput as { arguments?: unknown } | null)?.arguments]) {
    if (source && typeof source === 'object' && 'description' in source) {
      const desc = (source as { description?: unknown }).description;
      if (typeof desc === 'string' && desc.trim()) return desc.trim();
    }
  }
  return item.intent?.trim() || null;
}

// Terminal output is already displayed in a preformatted block. Some ACP
// agents additionally wrap it in a Markdown code fence (usually ```console),
// which would otherwise be shown as literal, redundant text. Strip only that
// outer wrapper; fences within the command's actual output remain intact.
function terminalOutput(text: string): string {
  const withoutOpeningFence = text.replace(/^```[^\r\n]*\r?\n/, '');
  return withoutOpeningFence.replace(/\r?\n```[ \t]*$/, '');
}

// A tool call spawns a sub-agent when output is attributed to it, or — before
// any arrives — when its input names a subagent type (Claude's Agent/Task tool).
function isSubagentTool(item: Extract<Item, { kind: 'tool' }>, hasActivity: boolean): boolean {
  if (hasActivity) return true;
  const input = item.rawInput;
  return input != null && typeof input === 'object' && typeof (input as Record<string, unknown>).subagent_type === 'string';
}

function ToolCard({ item, sessionId, enterClass, subagentActivity }: { item: Extract<Item, { kind: 'tool' }>; sessionId: string; enterClass: string; subagentActivity?: React.ReactNode }) {
  const [open, setOpen] = useState(false);
  // Keep the body mounted slightly beyond its 225ms collapse keyframe so the
  // final frame has time to paint before React removes it.
  const { mounted: bodyMounted, closing: bodyClosing } = usePresence(open, 255);
  // Flash on status transitions (pending -> in_progress -> completed/failed)
  // rather than on every streamed output chunk, which would strobe.
  const statusFlash = useUpdateFlash(item.status);
  const { text: contentBody, images, diffs } = parseToolContent(item.content);
  // Terminal chunks are delivered independently of tool-call updates. Prefer
  // that live buffer whenever present; the completion event still contains a
  // durable terminal snapshot for transcript replay.
  const args = formatArgs(item.rawInput);
  const isExecute = item.toolKind === 'execute';
  const command = isExecute ? terminalCommand(item) : null;
  // A non-command card's title is often the intent itself (omp titles tools by
  // it), so only show a description that adds something.
  const toolDesc = toolDescription(item);
  const description = command != null || toolDesc !== item.title.trim() ? toolDesc : null;
  const rawBody = item.terminalOutput ?? contentBody;
  const body = description != null && rawBody?.trim() === description ? null : rawBody;
  // For a plain execute call, the command *is* the args — showing it again as
  // a raw JSON "Arguments" blob under a terminal prompt line is noise. But when
  // the prompt line is only the tool's title (an MCP `execute` tool whose
  // params aren't a `command` string, say a script body), the args are the only
  // place the executed code appears, so they must stay visible.
  const showArgs = args != null && !(isExecute && command?.fromInput);
  const subagent = isSubagentTool(item, subagentActivity != null) || (item.subagents?.length ?? 0) > 0;
  const hasBody = body != null || showArgs || images.length > 0 || diffs.length > 0 || command != null || subagentActivity != null;
  useEffect(() => {
    if (images.length > 0) setOpen(true);
  }, [images.length]);
  return (
    <div className={`card${subagent ? ' subagent-card' : ''}${enterClass}${statusFlash ? ` ${statusFlash}` : ''}`}>
      <div className={`card-head${open ? ' open' : ''}`} onClick={() => hasBody && setOpen((o) => !o)}>
        <span>{hasBody ? (open ? '▾' : '▸') : '⚙'}</span>
        {subagent && (
          <svg className="subagent-icon" viewBox="0 0 24 24" role="img" aria-label="Sub-agent">
            <rect x="7" y="3" width="10" height="7" rx="2" />
            <path d="M12 10v4M6 21v-2a3 3 0 0 1 3-3h6a3 3 0 0 1 3 3v2M9.5 6.5h.01M14.5 6.5h.01" />
          </svg>
        )}
        {command != null ? (
          <span className="title tool-cmd-title">
            {description != null && <span className="tool-cmd-desc">{description}</span>}
            <span className="tool-cmd-line"><span className="tool-prompt">$</span> {command.text}</span>
          </span>
        ) : description != null ? (
          <span className="title tool-cmd-title">
            <span className="tool-cmd-desc">{description}</span>
            <span className="tool-cmd-line">{item.title}</span>
          </span>
        ) : (
          <span className="title">{item.title}</span>
        )}
        {item.subagents && item.subagents.length > 0 && <SubagentLinks sessionId={sessionId} externalIds={item.subagents} />}
        <span className={`chip ${item.status}`}>{item.status}</span>
      </div>
      {bodyMounted && hasBody && (
        <div className={`card-body-wrap${bodyClosing ? ' collapsing' : ' open entering'}`} aria-hidden={bodyClosing}>
          <div className="card-body-inner">
            <div className="card-body">
          {command != null ? (
            <>
              {command.fromInput ? (
                <ToolText label="Command" className="tool-terminal-command">{command.text}</ToolText>
              ) : showArgs && (
                <div className="tool-args">
                  <div className="tool-args-label">Arguments</div>
                  <pre>{args}</pre>
                </div>
              )}
              {body != null ? (
                <ToolText label="Output" className="tool-terminal-output">{terminalOutput(body)}</ToolText>
              ) : (
                <div className="tool-terminal-empty">(no output)</div>
              )}
              {item.terminalTruncated && <div className="tool-terminal-truncated">(output truncated)</div>}
            </>
          ) : (
            <>
              <ToolText label="Tool" className="tool-call-title">{item.title}</ToolText>
              {showArgs && (
                <div className="tool-args">
                  <div className="tool-args-label">Arguments</div>
                  <pre>{args}</pre>
                </div>
              )}
              {diffs.map((diff, index) => <UnifiedDiff key={`${diff.path}-${index}`} patch={toolDiffPatch(diff)} />)}
              {subagentActivity}
              {body != null && <ToolText label="Output" className="tool-output">{body}</ToolText>}
            </>
          )}
          {command != null && subagentActivity}
          {images.map((image, index) => <ToolResultImage key={`${'assetId' in image ? image.assetId : index}-${index}`} image={image} />)}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function CompactionCard({ item, enterClass }: { item: Extract<Item, { kind: 'compaction' }>; enterClass: string }) {
  const [open, setOpen] = useState(false);
  const { mounted: bodyMounted, closing: bodyClosing } = usePresence(open, 255);
  const statusFlash = useUpdateFlash(item.status);
  const hasBody = item.summary !== '' || item.error != null;
  const title = item.status === 'running' ? 'Compacting conversation…' : item.status === 'done' ? 'Compacted conversation' : 'Compact conversation';
  const details = [
    item.trigger === 'automatic' ? 'auto' : undefined,
    item.preTokens != null && item.postTokens != null ? `${compactTokens(item.preTokens)} → ${compactTokens(item.postTokens)} tokens` : item.preTokens != null ? `${compactTokens(item.preTokens)} tokens` : undefined,
    item.durationMs != null ? `${(item.durationMs / 1000).toFixed(1)}s` : undefined,
  ].filter(Boolean).join(' · ');
  return (
    <div className={`card compaction-card${enterClass}${statusFlash ? ` ${statusFlash}` : ''}`}>
      <div className={`card-head${open ? ' open' : ''}`} onClick={() => hasBody && setOpen((o) => !o)}>
        <span>{hasBody ? (open ? '▾' : '▸') : '⚙'}</span>
        <span className="title">{title}{details && <span className="compaction-details"> · {details}</span>}</span>
        <span className={`chip ${item.status}`}>{item.status}</span>
      </div>
      {bodyMounted && hasBody && (
        <div className={`card-body-wrap${bodyClosing ? ' collapsing' : ' open entering'}`} aria-hidden={bodyClosing}>
          <div className="card-body-inner">
            <div className="card-body">
              {item.error != null && <div className="aside-error">{item.error}</div>}
              {item.summary !== '' && (
                <div className="tool-text-section">
                  <div className="tool-args-label">Retained summary</div>
                  <div className="compaction-summary markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.summary) }} onClick={handleCodeCopyClick} />
                </div>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

// Headers stay compact; opening a tool call exposes every byte of its command,
// input, and output in the body without relying on a hover tooltip or a
// fixed-height inner scroller.
function ToolText({ label, className, children }: { label: string; className: string; children: string }) {
  return (
    <div className="tool-text-section">
      <div className="tool-args-label">{label}</div>
      <pre className={className}>{children}</pre>
    </div>
  );
}

function ToolResultImage({ image }: { image: ToolImage }) {
  if ('assetId' in image) return <TranscriptImage block={image} />;
  return <img className="transcript-image" src={`data:${image.mimeType};base64,${image.data}`} alt={image.name ?? 'Tool result'} />;
}

// Model + Permission Mode pickers (ACP session-modes / session-config-options,
// docs/acp-notes.md). `sessionConfig` is null until the agent reports it (or
// always, for pty agents) — the bar renders nothing in that case rather than an
// empty shell.
function compactTokens(value: number): string {
  const units = [
    { value: 1_000_000_000, suffix: 'B' },
    { value: 1_000_000, suffix: 'M' },
    { value: 1_000, suffix: 'k' },
  ];
  const unit = units.find((candidate) => value >= candidate.value);
  if (!unit) return Math.round(value).toString();
  const scaled = value / unit.value;
  return `${scaled >= 100 || Number.isInteger(scaled) ? scaled.toFixed(0) : scaled.toFixed(1)}${unit.suffix}`;
}

// Marker kinds with their own tick style and tooltip wording; other kinds get
// the default tick and their reported label (or kind).
const MARKER_KINDS: Record<string, string> = {
  auto_compact: 'Auto-compact',
  compaction_speculation: 'Compaction summary starts',
  soft_breakpoint: 'Soft breakpoint',
  self_compact_min: 'self_compact allowed',
};
// Crossing any of these means the context is due for compaction soon; the
// fill turns amber.
const WARN_MARKER_KINDS: Record<string, true> = { soft_breakpoint: true, compaction_speculation: true, auto_compact: true };

// Marks the fill has passed are drawn in the track colour so they stay visible
// against a fill of their own colour.
function markerClass(marker: ContextMarker, used: number): string {
  const kind = Object.hasOwn(MARKER_KINDS, marker.kind) ? `usage-meter-mark usage-meter-mark-${marker.kind}` : 'usage-meter-mark';
  return marker.tokens <= used ? `${kind} usage-meter-mark-covered` : kind;
}

function markerLabel(marker: ContextMarker): string {
  return marker.label || (Object.hasOwn(MARKER_KINDS, marker.kind) ? MARKER_KINDS[marker.kind] : marker.kind);
}

function UsageMeter({ usage }: { usage: NonNullable<SessionView['usage']> }) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1_000);
    return () => window.clearInterval(timer);
  }, []);
  const percentage = Math.round((usage.used / usage.size) * 100);
  const fill = Math.max(0, Math.min(100, (usage.used / usage.size) * 100));
  const ageSeconds = Math.max(0, Math.floor((now - usage.updatedAt) / 1_000));
  const relativeTime = ageSeconds < 60
    ? `${ageSeconds}s ago`
    : ageSeconds < 3_600
      ? `${Math.floor(ageSeconds / 60)}m ago`
      : ageSeconds < 86_400
        ? `${Math.floor(ageSeconds / 3_600)}h ago`
        : `${Math.floor(ageSeconds / 86_400)}d ago`;
  const cost = usage.cost ? formatCost(usage.cost) : null;
  const costNote = cost
    ? usage.subscription
      ? ` · ${cost} at API prices, not billed (subscription)`
      : ` · ${cost} spent`
    : usage.subscription
      ? ' · billed by subscription'
      : '';
  const markers = [...usage.markers].sort((a, b) => a.tokens - b.tokens);
  const warn = markers.some((marker) => Object.hasOwn(WARN_MARKER_KINDS, marker.kind) && usage.used >= marker.tokens);
  const title = `${usage.used.toLocaleString()} of ${usage.size.toLocaleString()} tokens · updated ${relativeTime}${costNote}`
    + markers.map((marker) => `\n${compactTokens(marker.tokens)} · ${markerLabel(marker)}`).join('');
  // The label is drawn twice (over the empty and the filled track), so it is
  // built once as nodes. A subscription strikes the amount through: the agent
  // priced the tokens, but nothing is billed per token. One
  // wrapping span keeps the flex label from trimming the separators' spaces.
  const label = (
    <span>
      {compactTokens(usage.used)}/{compactTokens(usage.size)} ({percentage}%)
      {cost && (
        <>
          {' · '}
          <span className={usage.subscription ? 'usage-meter-cost usage-meter-cost-notional' : 'usage-meter-cost'}>{cost}</span>
        </>
      )}
      {' · '}{relativeTime}
    </span>
  );

  // The meter shares the config bar's row at a fixed width; when it would not
  // fit after the last control it wraps and spans its own row. Measured from
  // the preceding control (not the meter's own position) so the full-row width
  // cannot keep it wrapped once space frees up.
  const meterRef = useRef<HTMLDivElement>(null);
  const [ownRow, setOwnRow] = useState(false);
  useLayoutEffect(() => {
    const meter = meterRef.current;
    const bar = meter?.parentElement;
    if (!meter || !bar || typeof ResizeObserver === 'undefined') return;
    const measure = () => {
      const previous = meter.previousElementSibling;
      if (!previous) {
        setOwnRow(true);
        return;
      }
      const style = getComputedStyle(bar);
      const contentRight = bar.getBoundingClientRect().right - parseFloat(style.paddingRight) - parseFloat(style.borderRightWidth);
      const gap = parseFloat(style.columnGap) || 0;
      setOwnRow(previous.getBoundingClientRect().right + gap + USAGE_METER_WIDTH > contentRight);
    };
    const resize = new ResizeObserver(measure);
    const observeBar = () => {
      resize.disconnect();
      resize.observe(bar);
      for (const child of bar.children) if (child !== meter) resize.observe(child);
    };
    const mutation = new MutationObserver(observeBar);
    mutation.observe(bar, { childList: true });
    observeBar();
    return () => {
      mutation.disconnect();
      resize.disconnect();
    };
  }, []);

  return (
    <div
      ref={meterRef}
      className={ownRow ? 'usage-meter usage-meter-own-row' : 'usage-meter'}
      role="meter"
      aria-label="Context window usage"
      aria-valuemin={0}
      aria-valuemax={usage.size}
      aria-valuenow={usage.used}
      title={title}
    >
      <div className={warn ? 'usage-meter-fill usage-meter-fill-warn' : 'usage-meter-fill'} style={{ width: `${fill}%` }} />
      {markers.map((marker, index) => (
        <span
          key={`${marker.kind}-${marker.tokens}-${index}`}
          className={markerClass(marker, usage.used)}
          data-kind={marker.kind}
          style={{ left: `${(marker.tokens / usage.size) * 100}%` }}
        />
      ))}
      <span className="usage-meter-label usage-meter-label-empty">{label}</span>
      <span className="usage-meter-label usage-meter-label-filled" style={{ clipPath: `inset(0 ${100 - fill}% 0 0)` }}>{label}</span>
    </div>
  );
}

// Matches `.usage-meter { width }` in styles.css.
const USAGE_METER_WIDTH = 347;

// ACP names the currency as free text; Intl rejects anything but an ISO 4217 code.
function formatCost(cost: { amount: number; currency: string }): string {
  try {
    return new Intl.NumberFormat(undefined, { style: 'currency', currency: cost.currency, minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(cost.amount);
  } catch {
    return `${cost.amount.toFixed(2)} ${cost.currency}`;
  }
}

function SessionConfigBar({ sessionId, sessionConfig, usage }: { sessionId: string; sessionConfig: SessionView['sessionConfig']; usage: SessionView['usage'] }) {
  const setMode = useStore((s) => s.setMode);
  const setConfigOption = useStore((s) => s.setConfigOption);
  if (!sessionConfig && !usage) return null;

  const { modes, configOptions } = sessionConfig ?? { modes: null, configOptions: [] };
  // The model selector is a config option with category 'model' (pinned id
  // "model" on the real agent, but category is the spec-sanctioned way to find
  // it). 'thought_level' is the spec's thinking-effort selector. Newer ACP
  // agents expose permission mode as a config option too; prefer that because
  // it is authoritative when the legacy parallel `modes` state is stale.
  const modelOpt = configOptions.find((o) => o.category === 'model' && o.type === 'select');
  const thoughtLevelOpt = configOptions.find((o) => o.category === 'thought_level' && o.type === 'select');
  const permissionOpt = configOptions.find((o) => o.category === 'mode' && o.type === 'select');
  const hasModes = !!modes && modes.availableModes.length > 0;
  if (!permissionOpt && !hasModes && !modelOpt && !thoughtLevelOpt && !usage) return null;

  return (
    <div className="session-config-bar">
      {modelOpt && (
        <label>
          Model
          <ModelPicker value={String(modelOpt.currentValue)} options={modelOpt.options ?? []} onChange={(value) => setConfigOption(sessionId, modelOpt.id, value)} />
        </label>
      )}
      {thoughtLevelOpt && (
        <label>
          Thinking
          <select
            value={String(thoughtLevelOpt.currentValue)}
            onChange={(e) => setConfigOption(sessionId, thoughtLevelOpt.id, e.target.value)}
            onKeyDown={(e) => cycleSelectOnArrow(e, (value) => setConfigOption(sessionId, thoughtLevelOpt.id, value))}
          >
            {(thoughtLevelOpt.options ?? []).map((o) => (
              <option key={o.value} value={o.value}>
                {o.name}
              </option>
            ))}
          </select>
        </label>
      )}
      {permissionOpt ? (
        <label>
          Permission Mode
          <select value={String(permissionOpt.currentValue)} onChange={(e) => setConfigOption(sessionId, permissionOpt.id, e.target.value)}>
            {(permissionOpt.options ?? []).map((o) => (
              <option key={o.value} value={o.value} title={o.description}>
                {o.name}
              </option>
            ))}
          </select>
        </label>
      ) : hasModes && modes ? (
        <label>
          Permission Mode
          <select value={modes.currentModeId} onChange={(e) => setMode(sessionId, e.target.value)}>
            {modes.availableModes.map((m) => (
              <option key={m.id} value={m.id} title={m.description}>
                {m.name}
              </option>
            ))}
          </select>
        </label>
      ) : null}
      {usage && <UsageMeter usage={usage} />}
    </div>
  );
}

type CompletionToken = { start: number; end: number; query: string };

function isMentionBoundary(text: string, index: number): boolean {
  return index === 0 || /\s/.test(text[index - 1]);
}

// Finds a slash command only at the beginning of a message or after
// whitespace. This prevents ordinary paths such as src/foo from opening the
// command picker while still allowing slash commands on later lines. Names may
// be namespaced with ':' (omp advertises skills as `/skill:<name>`).
export function findSlashToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9_:-]/.test(text[i - 1])) i--;
  if (i === 0 || text[i - 1] !== '/' || !isMentionBoundary(text, i - 1)) return null;
  const query = text.slice(i, caret);
  if (!query) return null;
  return { start: i - 1, end: caret, query };
}

// File mentions are relative to the workspace, with ../ for its immediate
// parent and ~/ for the user's home directory. A token may be empty so typing
// "@" opens the root picker, and a trailing slash lists that directory.
export function findFileToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  // A completed path that needs quoting is written as @"path with spaces".
  // Keep it as one token so the completion UI does not get confused while the
  // user is editing the path.
  if (text[caret - 1] === '"') {
    const quote = text.lastIndexOf('"', caret - 2);
    if (quote > 0 && text[quote - 1] === '@' && isMentionBoundary(text, quote - 1)) {
      return { start: quote - 1, end: caret, query: text.slice(quote + 1, caret - 1) };
    }
  }
  let i = caret;
  while (i > 0 && /[A-Za-z0-9_./~ -]/.test(text[i - 1])) i--;
  if (i === 0 || text[i - 1] !== '@' || !isMentionBoundary(text, i - 1)) return null;
  return { start: i - 1, end: caret, query: text.slice(i, caret) };
}

// A `<prefix><host>/<segment>…` reference whose prefix ends in ':'; the token
// is whatever has been typed after the prefix so far. Its characters exclude
// ':' so it never overlaps a file token.
function findPrefixedToken(text: string, caret: number, prefix: string): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9._/-]/.test(text[i - 1])) i--;
  const start = i - prefix.length;
  if (start < 0 || text.slice(start, i) !== prefix || !isMentionBoundary(text, start)) return null;
  return { start, end: caret, query: text.slice(i, caret) };
}

// An agent mention is `@session:<host>/<agent>`.
export function findSessionToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, SESSION_MENTION_PREFIX);
}

// A standing paddler's mention is `@paddler:<host>/<slug>`.
export function findPaddlerToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, PADDLER_MENTION_PREFIX);
}

// A new paddler session reference is `@new-paddler-session:<host>/<slug>[/<name>]`.
export function findNewPaddlerSessionToken(text: string, caret: number): CompletionToken | null {
  return findPrefixedToken(text, caret, NEW_PADDLER_SESSION_PREFIX);
}

const SESSION_MENTION_PREFIX = '@session:';
const PADDLER_MENTION_PREFIX = '@paddler:';

// A new-repo-session reference is `@new-repo-session:<host>/<repo>[:<profile>][/<name>]`;
// the token is whatever has been typed after the prefix so far.
export function findNewRepoSessionToken(text: string, caret: number): CompletionToken | null {
  if (caret <= 0 || caret > text.length) return null;
  let i = caret;
  while (i > 0 && /[A-Za-z0-9._/:-]/.test(text[i - 1])) i--;
  // The scan crosses the prefix's own ':'; find the prefix inside it.
  const run = text.slice(i, caret);
  const prefix = NEW_REPO_SESSION_PREFIX.slice(1);
  if (!run.startsWith(prefix) || i === 0 || text[i - 1] !== '@' || !isMentionBoundary(text, i - 1)) return null;
  return { start: i - 1, end: caret, query: run.slice(prefix.length) };
}

function fileCompletionRequest(query: string): { dir: string; filter: string } | null {
  if (query.startsWith('/') || (query.startsWith('~') && query !== '~' && !query.startsWith('~/')) || (!query.startsWith('~/') && query !== '~' && (query.startsWith('../../') || query === '../..' || query.split('/').slice(1).some((segment) => segment === '..')))) return null;
  const slash = query.lastIndexOf('/');
  return slash < 0
    ? { dir: '', filter: query }
    : { dir: query.slice(0, slash) || '.', filter: query.slice(slash + 1) };
}

// A highlighted token and the class that styles its kind.
type MentionSegment = string | { token: string; className: string };

// Splits text into plain runs and the kinds of composer tokens: known slash
// commands, agent and paddler references and workspace file mentions.
function mentionSegments(text: string, names: Set<string>, asideSupport: boolean | null = false): MentionSegment[] {
  const parts: MentionSegment[] = [];
  const pattern = /\/[A-Za-z0-9_-]+(?::[A-Za-z0-9_-]+)*|@(?:new-repo-session:(?:[A-Za-z0-9._/:-]*[A-Za-z0-9_/-])?|(?:new-paddler-session|session|paddler):(?:[A-Za-z0-9._/-]*[A-Za-z0-9_/-])?|"[^"\n]*"|[A-Za-z0-9_./~-]+)/g;
  let previous = 0;
  for (let match = pattern.exec(text); match; match = pattern.exec(text)) {
    const start = match.index;
    const token = match[0];
    const isCommand = token[0] === '/';
    const isKnownCommand = isCommand && names.has(token.slice(1));
    // `/btw` is a transport-level aside, rather than an session-provided slash
    // command. It is only special at the start of a prompt (apart from leading
    // whitespace), matching the send path below exactly.
    const isAside = asideSupport === true
      && text.slice(0, start).trim() === ''
      && /^\/btw$/i.test(token)
      && (start + token.length === text.length || /\s/.test(text[start + token.length]));
    const isFileMention = token[0] === '@';
    if (!isMentionBoundary(text, start) || (!isKnownCommand && !isAside && !isFileMention)) continue;
    if (start > previous) parts.push(text.slice(previous, start));
    const className = isAside ? 'aside-mention'
      : token.startsWith(NEW_REPO_SESSION_PREFIX) ? 'mention-new-repo-session'
        : token.startsWith(NEW_PADDLER_SESSION_PREFIX) ? 'mention-new-paddler-session'
          : token.startsWith(SESSION_MENTION_PREFIX) ? 'mention-agent'
            : token.startsWith(PADDLER_MENTION_PREFIX) ? 'mention-paddler'
              : 'skill-mention';
    parts.push({ token, className });
    previous = start + token.length;
  }
  if (previous < text.length) parts.push(text.slice(previous));
  return parts;
}

function SkillText({ text, commands, asideSupport = false }: { text: string; commands: SlashCommand[]; asideSupport?: boolean | null }) {
  // Keep the highlight layer in sync with the send path's token rules.
  const names = new Set(commands.map((command) => command.name));
  let offset = 0;
  const parts = mentionSegments(text, names, asideSupport).map((part) => {
    const start = offset;
    if (typeof part === 'string') {
      offset += part.length;
      return part;
    }
    offset += part.token.length;
    return <span className={part.className} key={start}>{part.token}</span>;
  });
  return <>{parts}</>;
}

// A sent user prompt rendered as markdown, with slash commands and file
// mentions still highlighted. Mentions are wrapped in the rendered HTML's text
// nodes (never inside code), so markdown syntax and mentions don't interfere.
function renderUserMarkdown(text: string, commands: SlashCommand[]): string {
  const names = new Set(commands.map((command) => command.name));
  const template = document.createElement('template');
  template.innerHTML = renderMarkdown(text);
  const walker = document.createTreeWalker(template.content, NodeFilter.SHOW_TEXT, {
    acceptNode: (candidate) =>
      candidate.parentElement?.closest('code, pre, .katex') ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  const nodes: Text[] = [];
  for (let node = walker.nextNode(); node; node = walker.nextNode()) nodes.push(node as Text);
  for (const node of nodes) {
    const parts = mentionSegments(node.data, names);
    if (parts.length === 1 && typeof parts[0] === 'string') continue;
    node.replaceWith(...parts.map((part) => {
      if (typeof part === 'string') return part;
      const span = document.createElement('span');
      span.className = part.className;
      span.textContent = part.token;
      return span;
    }));
  }
  return template.innerHTML;
}

// The daemon prefixes a session's first prompt with Tandem guidance; editing
// shows only what the user typed (the daemon re-adds the framing).
const SESSION_PREAMBLE = /^## Tandem session\n\n[\s\S]*?\n\n## User task\n\n/;

function editableText(blocks: PromptBlock[]): string {
  return blocks.filter((b) => b.type === 'text').map((b) => (b.type === 'text' ? b.text : '')).join('\n\n').replace(SESSION_PREAMBLE, '');
}

// Replace a message's text while keeping its images and quote citations.
function withEditedText(blocks: PromptBlock[], text: string): PromptBlock[] {
  const out: PromptBlock[] = [];
  let placed = false;
  for (const block of blocks) {
    if (block.type !== 'text') out.push(block);
    else if (!placed) {
      placed = true;
      if (text) out.push({ type: 'text', text });
    }
  }
  if (!placed && text) out.push({ type: 'text', text });
  return out;
}

type MenuImage = { src: string; name: string };

// Sends a sent user message on to another session as a new prompt. Images are
// authorized per session, so each one is copied into the target's assets
// (content-addressed, so no second copy on disk). Quote citations point at
// this session's transcript, so they go as the text the agent saw.
async function sendMessageTo(sourceId: string, targetId: string, blocks: PromptBlock[]): Promise<AckResult> {
  const token = storedToken();
  const auth: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {};
  let copied: PromptBlock[];
  try {
    copied = await Promise.all(blocks.map(async (block): Promise<PromptBlock> => {
      if (block.type !== 'image') return { type: 'text', text: forwardedText(block) };
      const source = await fetch(assetUrl(sourceId, block.assetId), { headers: auth });
      if (!source.ok) throw new Error(`Could not read ${block.name ?? 'image'} (${source.status}).`);
      const upload = await fetch(`/api/agents/${encodeURIComponent(targetId)}/assets`, {
        method: 'POST',
        headers: {
          ...auth,
          'Content-Type': block.mimeType,
          'X-File-Name': encodeURIComponent(block.name ?? 'image'),
          'X-Store-Image-Asset': 'true',
        },
        body: await source.blob(),
      });
      const body = await upload.json().catch(() => null) as { asset?: ImageAssetRef; error?: string } | null;
      if (!upload.ok || !body?.asset) throw new Error(body?.error ?? `Image upload failed (${upload.status}).`);
      return { type: 'image', assetId: body.asset.assetId, mimeType: body.asset.mimeType, name: block.name };
    }));
  } catch (err) {
    console.warn('Copying message to another session failed', { sourceId, targetId, err });
    return { error: err instanceof Error ? err.message : 'Could not copy the message.' };
  }
  copied = copied.filter((block) => block.type !== 'text' || block.text);
  if (copied.length === 0) return { error: 'This message has nothing to send.' };
  return useStore.getState().prompt(targetId, copied, { keepDraft: true });
}

// A forwarded message's text: the session preamble dropped, a quote spelled out.
function forwardedText(block: Exclude<PromptBlock, { type: 'image' }>): string {
  if (block.type === 'text') return block.text.replace(SESSION_PREAMBLE, '');
  return `> [${block.role}] "${block.quote}"\n  ${block.comment}`;
}

// Queues a copy of a user message in a paddler's inbox as a quick send
// (delivered to its primary session; held while the paddler is paused). Text
// blocks are joined in order; images become attachments.
async function sendMessageToPaddler(sourceId: string, target: QuickSendTarget, blocks: PromptBlock[]): Promise<AckResult> {
  const text = blocks.flatMap((block) => (block.type === 'image' ? [] : [forwardedText(block).trim()])).filter(Boolean).join('\n\n');
  const images = blocks.filter((block): block is Extract<PromptBlock, { type: 'image' }> => block.type === 'image');
  if (!text && images.length === 0) return { error: 'This message has nothing to send.' };
  const token = storedToken();
  const auth: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {};
  const hostId = isLocalHost(target.hostId) ? undefined : target.hostId;
  const attachments: QuickSendAttachment[] = [];
  try {
    const files = await Promise.all(images.map(async (block) => {
      const source = await fetch(assetUrl(sourceId, block.assetId), { headers: auth });
      if (!source.ok) throw new Error(`Could not read ${block.name ?? 'image'} (${source.status}).`);
      return new File([await source.blob()], block.name ?? 'image', { type: block.mimeType });
    }));
    const problem = quickSendFilesError(files);
    if (problem) return { error: problem };
    for (const file of files) attachments.push(await uploadQuickSendFile(file, hostId, () => {}));
  } catch (err) {
    console.warn('Copying message to a paddler failed', { sourceId, target: target.key, err });
    return { error: err instanceof Error ? err.message : 'Could not copy the message.' };
  }
  const result = await useStore.getState().quickSend(target, text, attachments);
  if (!result.error) useStore.getState().showToast(`Queued for ${target.name}`);
  return result;
}

function downloadImage(image: MenuImage) {
  const link = document.createElement('a');
  link.href = image.src;
  link.download = image.name || 'image';
  document.body.appendChild(link);
  link.click();
  link.remove();
}

// The async Clipboard API reliably accepts only image/png, so re-encode other
// formats through a canvas first.
async function copyImage(image: MenuImage) {
  if (!navigator.clipboard?.write || typeof ClipboardItem === 'undefined') throw new Error('Clipboard unavailable (needs a secure context).');
  const blob = await fetch(image.src).then((response) => response.blob());
  const png = blob.type === 'image/png' ? blob : await toPng(blob);
  await navigator.clipboard.write([new ClipboardItem({ 'image/png': png })]);
}

async function toPng(blob: Blob): Promise<Blob> {
  const bitmap = await createImageBitmap(blob);
  const canvas = document.createElement('canvas');
  canvas.width = bitmap.width;
  canvas.height = bitmap.height;
  canvas.getContext('2d')?.drawImage(bitmap, 0, 0);
  bitmap.close();
  return new Promise((resolve, reject) => canvas.toBlob((out) => (out ? resolve(out) : reject(new Error('Image conversion failed.'))), 'image/png'));
}

function UserMessageMenu({ position, image, sessionId, onClose, onEdit, onFork, onSendTo, onSendToPaddler }: {
  position: { x: number; y: number };
  image?: MenuImage;
  sessionId: string;
  onClose: () => void;
  onEdit?: () => void;
  onFork?: () => Promise<AckResult>;
  onSendTo?: (targetId: string) => Promise<AckResult>;
  onSendToPaddler?: (target: QuickSendTarget) => Promise<AckResult>;
}) {
  const [forking, setForking] = useState(false);
  const [error, setError] = useState('');
  const [picking, setPicking] = useState<'session' | 'paddler' | null>(null);
  const [query, setQuery] = useState('');
  const [sending, setSending] = useState<string | null>(null);
  const sessions = useStore((s) => s.sessions);
  const order = useStore((s) => s.order);
  const hosts = useStore((s) => s.hosts);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const recent = useStore((s) => s.quickSendPrefs?.recent);
  const targets = useMemo(() => {
    const live = order.map((id) => sessions[id]).filter((s): s is SessionView => !!s && s.id !== sessionId && s.adapter === 'acp');
    return fuzzyFilterFields(query, live, (s) => [[s.name, 3], [s.workspace.repo, 1], [s.hostName ?? '', 1]]);
  }, [order, sessions, sessionId, query]);
  const paddlerTargets = useMemo(
    () => (picking === 'paddler' ? filterQuickSendTargets(query, orderQuickSendTargets(quickSendTargets(hosts, paddlersByHost), recent)) : []),
    [picking, query, hosts, paddlersByHost, recent],
  );
  useEffect(() => {
    if (picking !== 'paddler') return;
    // The local list arrives on connect; federated hosts' are read on open.
    const st = useStore.getState();
    for (const host of readableHosts(st.hosts)) {
      if (!host.local && !isLocalHost(host.id)) st.refreshPaddlers(host.id);
    }
  }, [picking]);
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onClose();
    };
    window.addEventListener('pointerdown', onClose);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', onClose);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [onClose]);
  const send = (targetId: string) => {
    if (!onSendTo || sending) return;
    setSending(targetId);
    setError('');
    void onSendTo(targetId).then((result) => {
      if (result.error) setError(result.error);
      else onClose();
    }).finally(() => setSending(null));
  };
  const sendToPaddler = (target: QuickSendTarget) => {
    if (!onSendToPaddler || sending) return;
    setSending(target.key);
    setError('');
    void onSendToPaddler(target).then((result) => {
      if (result.error) setError(result.error);
      else onClose();
    }).finally(() => setSending(null));
  };
  if (picking === 'paddler') {
    return createPortal(
      <div
        className="session-context-menu send-to-menu"
        style={{ left: Math.min(position.x, window.innerWidth - 280), top: Math.max(8, Math.min(position.y, window.innerHeight - 380)) }}
        role="menu"
        aria-label="Send to paddler"
        onPointerDown={(event) => event.stopPropagation()}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && paddlerTargets[0]) {
            event.preventDefault();
            sendToPaddler(paddlerTargets[0]);
          }
        }}
      >
        <input
          className="send-to-filter"
          autoFocus={!usesSoftKeyboard()}
          placeholder="Send to paddler…"
          aria-label="Filter paddlers"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        <div className="send-to-list">
          {paddlerTargets.length === 0 && <div className="send-to-empty">No paddlers.</div>}
          {paddlerTargets.map((target) => (
            <button key={target.key} type="button" role="menuitem" disabled={sending !== null} onClick={() => sendToPaddler(target)}>
              <span className="send-to-name">{sending === target.key ? `Sending to ${target.name}…` : target.name}{target.paused ? ' (paused)' : ''}</span>
              <span className="send-to-host">{target.hostLabel}</span>
            </button>
          ))}
        </div>
        {error && <div className="session-rename-error">{error}</div>}
      </div>,
      document.body,
    );
  }
  if (picking === 'session') {
    return createPortal(
      <div
        className="session-context-menu send-to-menu"
        style={{ left: Math.min(position.x, window.innerWidth - 280), top: Math.max(8, Math.min(position.y, window.innerHeight - 380)) }}
        role="menu"
        aria-label="Send to session"
        onPointerDown={(event) => event.stopPropagation()}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && targets[0]) {
            event.preventDefault();
            send(targets[0].id);
          }
        }}
      >
        <input
          className="send-to-filter"
          autoFocus={!usesSoftKeyboard()}
          placeholder="Send to session…"
          aria-label="Filter sessions"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        <div className="send-to-list">
          {targets.length === 0 && <div className="send-to-empty">No other sessions.</div>}
          {targets.map((target) => (
            <button key={target.id} type="button" role="menuitem" disabled={sending !== null} onClick={() => send(target.id)}>
              <span className={`dot ${target.status}`} aria-hidden="true" />
              <span className="send-to-name">{sending === target.id ? `Sending to ${target.name}…` : target.name}</span>
              {target.hostName && <span className="send-to-host">{target.hostName}</span>}
            </button>
          ))}
        </div>
        {error && <div className="session-rename-error">{error}</div>}
      </div>,
      document.body,
    );
  }
  return createPortal(
    <div
      className="session-context-menu"
      style={{ left: position.x, top: position.y }}
      role="menu"
      aria-label="Message actions"
      onPointerDown={(event) => event.stopPropagation()}
      onClick={(event) => event.stopPropagation()}
    >
      {image && (
        <>
          <button type="button" role="menuitem" onClick={() => { downloadImage(image); onClose(); }}>
            Download image
          </button>
          <button type="button" role="menuitem" onClick={() => {
            setError('');
            void copyImage(image).then(onClose, (err: unknown) => setError(err instanceof Error ? err.message : 'Copy failed.'));
          }}>
            Copy image
          </button>
        </>
      )}
      {onEdit && (
        <button type="button" role="menuitem" title="Rewrite this message in a new session forked from just before it" onClick={onEdit}>
          Edit…
        </button>
      )}
      {onFork && (
        <button type="button" role="menuitem" disabled={forking} title="New session with the conversation through this message's turn" onClick={() => {
          setForking(true);
          setError('');
          void onFork().then((result) => {
            if (result.error) setError(result.error);
            else onClose();
          }).finally(() => setForking(false));
        }}>
          {forking ? 'Forking…' : 'Fork from here'}
        </button>
      )}
      {onSendTo && (
        <button type="button" role="menuitem" title="Send this exact message as a new prompt to another session" onClick={() => { setError(''); setPicking('session'); }}>
          Send to session…
        </button>
      )}
      {onSendToPaddler && (
        <button type="button" role="menuitem" title="Queue this message in a paddler's inbox for its primary session" onClick={() => { setError(''); setPicking('paddler'); }}>
          Send to paddler…
        </button>
      )}
      {error && <div className="session-rename-error">{error}</div>}
    </div>,
    document.body,
  );
}

function UserMessageEditor({ blocks, onSubmit, onCancel }: {
  blocks: PromptBlock[];
  onSubmit: (blocks: PromptBlock[]) => Promise<AckResult>;
  onCancel: () => void;
}) {
  const [text, setText] = useState(() => editableText(blocks));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const edited = withEditedText(blocks, text.trim() ? text : '');
  const submit = () => {
    if (sending || edited.length === 0) return;
    setSending(true);
    setError('');
    void onSubmit(edited).then((result) => {
      if (result.error) setError(result.error);
      else onCancel();
    }).finally(() => setSending(false));
  };
  return (
    <div className="ev user user-edit">
      <textarea
        autoFocus
        value={text}
        rows={Math.min(12, Math.max(3, text.split('\n').length))}
        onChange={(event) => setText(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'Escape') onCancel();
          else if (event.key === 'Enter' && (event.metaKey || event.ctrlKey)) submit();
        }}
      />
      <div className="user-edit-foot">
        <span>Sends in a new forked session. Files are not rewound.</span>
        <button type="button" className="btn ghost" onClick={onCancel} disabled={sending}>Cancel</button>
        <button type="button" className="btn primary" onClick={submit} disabled={sending || edited.length === 0}>
          {sending ? 'Forking…' : 'Send'}
        </button>
      </div>
      {error && <div className="session-rename-error">{error}</div>}
    </div>
  );
}

// Opens the paddler a clicked `@paddler:<host>/<slug>` mention names, matching
// its host label the way references name hosts.
function openPaddlerMention(token: string) {
  const [label, slug] = token.slice(PADDLER_MENTION_PREFIX.length).split('/');
  if (!label || !slug) return;
  const { hosts, openPaddlerModal } = useStore.getState();
  const host = hosts.find((candidate) => hostRefLabel(hosts, candidate).toLowerCase() === label.toLowerCase());
  if (!host) return;
  openPaddlerModal('paddler-files', { hostId: host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id, slug });
}

function UserMarkdown({ text, commands }: { text: string; commands: SlashCommand[] }) {
  const html = useMemo(() => renderUserMarkdown(text, commands), [text, commands]);
  return (
    <div
      className="user-content markdown"
      dangerouslySetInnerHTML={{ __html: html }}
      onClick={(event) => {
        const mention = (event.target as HTMLElement).closest('.mention-paddler');
        if (mention) openPaddlerMention(mention.textContent ?? '');
        else handleCodeCopyClick(event);
      }}
    />
  );
}

const ACCEPTED_IMAGE_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);
const MAX_IMAGE_BYTES = 10 * 1024 * 1024;
const MAX_TURN_IMAGE_BYTES = 20 * 1024 * 1024;
const MAX_IMAGES = 4;
// Pastes longer than this are attached as a text file rather than inlined.
const LARGE_PASTE_CHARS = 2048;

const attachmentUploads = new Map<string, AbortController>();
const attachmentUploadKey = (sessionId: string, localId: string) => `${sessionId}\0${localId}`;

// A paddler completion row's details: its display name, card and pause state.
function paddlerDetail(paddler: PaddlerView): string {
  return [paddler.name !== paddler.slug ? paddler.name : '', paddler.card ?? '', paddler.status === 'paused' ? 'paused' : ''].filter(Boolean).join(' · ');
}

// Completion for a text field's `/command`, `@file`, `@session:`, `@paddler:`,
// `@new-repo-session:` and `@new-paddler-session:` tokens. Choosing
// `@ad-hoc-peer` opens a dialog instead: one creates an invite to the agent the
// text is for and leaves a mention tied to it, the other redeems one and puts
// the linked agent's mention in the text. Pasting an invite ticket also opens
// the latter. The prompt composer and
// annotation comments share it; comments omit `commands`, since a slash
// command only runs from the prompt. The quick-send composer (`quickSend`) has
// no session of its own: it completes `@file`s against the selected paddler's
// workspace on that paddler's host, and adds an `@current-session` row naming
// the focused session.
export function useMentionCompletion({ sessionId, text, setText, inputRef, commands, popupClassName = 'slash-popup', quickSend }: {
  sessionId: string;
  text: string;
  setText: (text: string) => void;
  inputRef: React.RefObject<HTMLTextAreaElement | null>;
  commands?: SlashCommand[];
  popupClassName?: string;
  quickSend?: { currentSession: { ref: string; name: string } | null; target: { hostId: string; slug: string } | null };
}) {
  const restricted = quickSend !== undefined;
  const quickSendTarget = quickSend?.target ?? null;
  const listWorkspaceEntries = useStore((s) => s.listWorkspaceEntries);
  const listPaddlerEntries = useStore((s) => s.listPaddlerEntries);
  const listNewRepoSessionTargets = useStore((s) => s.listNewRepoSessionTargets);
  const refreshPaddlers = useStore((s) => s.refreshPaddlers);
  const [caret, setCaret] = useState(0);
  const [sel, setSel] = useState(0);
  const [dismissed, setDismissed] = useState(false);
  const [fileEntries, setFileEntries] = useState<WorkspaceEntry[]>([]);
  const [fileEntriesDir, setFileEntriesDir] = useState<string | null>(null);
  const slashEnabled = commands !== undefined;
  const slash = useMemo(() => (slashEnabled ? findSlashToken(text, caret) : null), [slashEnabled, text, caret]);
  const file = useMemo(() => findFileToken(text, caret), [text, caret]);
  // Quick send has no session: its files are relative to the target paddler's workspace.
  const fileRequest = useMemo(() => file && (!restricted || quickSendTarget) ? fileCompletionRequest(file.query) : null, [file, restricted, quickSendTarget]);
  const fileTargetHost = quickSendTarget?.hostId;
  const fileTargetSlug = quickSendTarget?.slug;
  const commandMatches = useMemo(() => (slash && commands ? fuzzyFilter(slash.query, commands, (c) => c.name).slice(0, 8) : []), [slash, commands]);
  const fileMatches = useMemo(() => (fileRequest && fileEntriesDir === fileRequest.dir
    ? fuzzyFilter(fileRequest.filter, fileEntries, (entry) => entry.path).slice(0, 8)
    : []), [fileEntries, fileEntriesDir, fileRequest]);
  const agentToken = useMemo(() => findSessionToken(text, caret), [text, caret]);
  const newRepoSessionToken = useMemo(() => findNewRepoSessionToken(text, caret), [text, caret]);
  const paddlerToken = useMemo(() => findPaddlerToken(text, caret), [text, caret]);
  const newPaddlerSessionToken = useMemo(() => findNewPaddlerSessionToken(text, caret), [text, caret]);
  // `@`, `@a`, `@ag`, `@r`… also offers the reference prefixes, so each is
  // discoverable from the file picker.
  const agentHint = !!file && !agentToken && SESSION_MENTION_PREFIX.slice(1).startsWith(file.query);
  const newRepoSessionHint = !!file && NEW_REPO_SESSION_PREFIX.slice(1).startsWith(file.query);
  const paddlerHint = !!file && PADDLER_MENTION_PREFIX.slice(1).startsWith(file.query);
  const newPaddlerSessionHint = !!file && NEW_PADDLER_SESSION_PREFIX.slice(1).startsWith(file.query);
  // `resume` continues a send that the dialog interrupted, with the new text.
  const [inviteDialog, setInviteDialog] = useState<{ kind: 'create' | 'redeem'; target: InviteTarget; token: { start: number; end: number }; ticket?: string; resume?: (text: string) => void } | null>(null);
  // Who an invite created or redeemed from here would link: the agent the text
  // is for, on a host this browser may administer.
  const inviteTarget = (): InviteTarget | null => {
    const { sessions, hosts } = useStore.getState();
    if (quickSend) {
      if (!quickSendTarget || !canAdminHost(hosts, quickSendTarget.hostId)) return null;
      const { hostId, slug } = quickSendTarget;
      return { ...(isLocalHost(hostId) ? {} : { hostId }), agent: { slug }, name: slug };
    }
    const session = sessions[sessionId];
    if (!session) return null;
    const route = sessionRoute(session);
    return canAdminHost(hosts, route.hostId) ? { hostId: route.hostId, agent: { sessionId: route.sessionId }, name: session.name || route.sessionId } : null;
  };
  const adHocPeerTarget = file && AD_HOC_PEER_TOKEN.slice(1).startsWith(file.query) ? inviteTarget() : null;
  const currentSession = quickSend?.currentSession;
  const currentSessionMatch = !!file && !!currentSession && CURRENT_SESSION_TOKEN.slice(1).startsWith(file.query)
    ? [{ kind: 'reference' as const, key: 'current-session', insertion: `${currentSession.ref} `, name: `${CURRENT_SESSION_TOKEN} — ${currentSession.name}`, hint: '', desc: 'the focused session' }]
    : [];
  // Read straight from the store (like the peer-card navigation) so the
  // field does not re-render on every other agent's events.
  const agentCandidates = useMemo(() => {
    if (!agentToken && !agentHint) return [];
    const { sessions, hosts } = useStore.getState();
    return Object.values(sessions)
      .filter((candidate) => candidate.id !== sessionId && !candidate.unlisted)
      .map((candidate) => ({ session: candidate, ref: sessionRef(candidate, hosts), host: agentHostLabel(candidate, hosts) }));
  }, [agentToken, agentHint, sessionId]);
  const agentMatches = useMemo(() => (agentToken
    ? fuzzyFilterFields(agentToken.query, agentCandidates, (c) => [
      [c.session.name, 3],
      [`${c.host}/${c.session.name}`, 3],
      [c.host, 2],
      [c.session.workspace.repo, 1],
    ]).slice(0, 8)
    : []), [agentToken, agentCandidates]);
  const newRepoSessionQuery = useMemo(() => (newRepoSessionToken ? parseNewRepoSessionQuery(newRepoSessionToken.query) : null), [newRepoSessionToken]);
  const spawnToken = newRepoSessionToken ?? newPaddlerSessionToken;
  // Hosts a reference may spawn on: reachable, with admin access (absent
  // access is a daemon predating access control: full access).
  const spawnHosts = useMemo(() => {
    if (!spawnToken) return [];
    const { hosts } = useStore.getState();
    return adminHosts(hosts)
      .map((host) => ({ host, label: hostRefLabel(hosts, host) }));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [spawnToken?.start]);
  const newRepoSessionHost = newRepoSessionQuery?.repo !== undefined && newRepoSessionQuery.name === undefined
    ? spawnHosts.find((candidate) => candidate.label.toLowerCase() === newRepoSessionQuery.host.toLowerCase())
    : undefined;
  const newRepoSessionHostRoute = newRepoSessionHost ? (newRepoSessionHost.host.local ? '' : newRepoSessionHost.host.id) : undefined;
  const [repoTargets, setRepoTargets] = useState<{ host: string; targets: NewRepoSessionTargets } | null>(null);
  const [loadingRepoTargetsHost, setLoadingRepoTargetsHost] = useState<string | null>(null);
  useEffect(() => {
    if (newRepoSessionHostRoute === undefined || repoTargets?.host === newRepoSessionHostRoute) return;
    let current = true;
    setLoadingRepoTargetsHost(newRepoSessionHostRoute);
    void listNewRepoSessionTargets(newRepoSessionHostRoute || undefined).then(
      (targets) => { if (current) setRepoTargets({ host: newRepoSessionHostRoute, targets }); },
      () => { /* the reference still resolves on send; it just has no completion */ },
    ).finally(() => { if (current) setLoadingRepoTargetsHost(null); });
    return () => {
      current = false;
      setLoadingRepoTargetsHost(null);
    };
  }, [newRepoSessionHostRoute, repoTargets?.host, listNewRepoSessionTargets]);
  const newRepoSessionMatches = useMemo(() => {
    if (!newRepoSessionToken || !newRepoSessionQuery) return [];
    const prefix = `${NEW_REPO_SESSION_PREFIX}${newRepoSessionQuery.host}/`;
    if (newRepoSessionQuery.repo === undefined) {
      return fuzzyFilter(newRepoSessionQuery.host, spawnHosts, (c) => c.label).slice(0, 8)
        .map((c) => ({ kind: 'reference' as const, key: `host:${c.host.id}`, insertion: `${NEW_REPO_SESSION_PREFIX}${c.label}/`, name: c.label, hint: c.host.local ? 'this host' : '', desc: 'host to spawn on' }));
    }
    const targets = repoTargets && repoTargets.host === newRepoSessionHostRoute ? repoTargets.targets : null;
    if (!targets || newRepoSessionQuery.name !== undefined) return [];
    if (newRepoSessionQuery.profile === undefined) {
      return fuzzyFilter(newRepoSessionQuery.repo, targets.repos, (repo) => repo.slug).slice(0, 8)
        .map((repo) => ({ kind: 'reference' as const, key: `repo:${repo.path}`, insertion: `${prefix}${repo.slug}:`, name: repo.slug, hint: '', desc: repo.path }));
    }
    const repo = targets.repos.find((candidate) => candidate.slug === newRepoSessionQuery.repo);
    if (!repo) return [];
    const recent = targets.recentByProject[repo.path] ?? [];
    const rank = (id: string) => { const i = recent.indexOf(id); return i < 0 ? recent.length : i; };
    const ordered = [...targets.profiles].sort((a, b) => rank(a.profile.id) - rank(b.profile.id));
    const profiles = fuzzyFilterFields(newRepoSessionQuery.profile, ordered, (p) => [[p.slug, 3], [p.profile.name, 2]])
      .map((p) => ({ kind: 'reference' as const, key: `profile:${p.profile.id}`, insertion: `${prefix}${repo.slug}:${p.slug} `, name: p.slug, hint: recent.includes(p.profile.id) ? 'recent' : '', desc: [p.profile.name !== p.slug ? p.profile.name : '', profileSettings(p.profile)].filter(Boolean).join(' · ') }));
    const fallback = recent.length > 0 ? 'most recent profile for this repo' : 'default agent settings';
    return [
      ...(newRepoSessionQuery.profile === '' ? [{ kind: 'reference' as const, key: 'profile:', insertion: `${prefix}${repo.slug} `, name: '(no profile)', hint: '', desc: fallback }] : []),
      ...profiles,
    ].slice(0, 8);
  }, [newRepoSessionToken, newRepoSessionQuery, spawnHosts, repoTargets, newRepoSessionHostRoute]);
  // Paddler lists: the local host's arrives on connect; a remote host's is
  // listed once per field, the first time a paddler reference is completed.
  const paddlerCompleting = !!paddlerToken || !!newPaddlerSessionToken;
  const refreshedPaddlerHosts = useRef(new Set<string>());
  useEffect(() => {
    if (!paddlerCompleting) return;
    for (const host of readableHosts(useStore.getState().hosts)) {
      if (host.local || isLocalHost(host.id) || refreshedPaddlerHosts.current.has(host.id)) continue;
      refreshedPaddlerHosts.current.add(host.id);
      refreshPaddlers(host.id);
    }
  }, [paddlerCompleting, refreshPaddlers]);
  // Subscribed only while completing, so other edits do not re-render on
  // paddler broadcasts.
  const paddlersByHost = useStore((s) => (paddlerCompleting ? s.paddlersByHost : null));
  // Paddlers a reference may name, on every readable host: listed, valid and
  // not archived. `own` marks the paddler this session belongs to.
  const paddlerCandidates = useMemo(() => {
    if (!paddlersByHost) return [];
    const { hosts, sessions } = useStore.getState();
    const self = sessions[sessionId];
    const selfRoute = self ? sessionRoute(self) : null;
    return readableHosts(hosts).flatMap((host) => {
      const hostId = host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id;
      const label = hostRefLabel(hosts, host);
      const selfId = selfRoute && (selfRoute.hostId ?? LOCAL_HOST_ID) === hostId ? selfRoute.sessionId : undefined;
      return (paddlersByHost[hostId]?.paddlers ?? [])
        .filter((paddler) => !paddler.error && paddler.status !== 'archived')
        .map((paddler) => ({ paddler, hostId, label, own: !!selfId && (paddler.primarySessionId === selfId || paddler.sessionIds.includes(selfId)) }));
    });
  }, [paddlersByHost, sessionId]);
  const paddlerMatches = useMemo(() => (paddlerToken
    ? fuzzyFilterFields(paddlerToken.query, paddlerCandidates.filter((c) => !c.own), (c) => [
      [c.paddler.slug, 3],
      [`${c.label}/${c.paddler.slug}`, 3],
      [c.paddler.name, 2],
      [c.label, 2],
      [c.paddler.card ?? '', 1],
    ]).slice(0, 8)
      .map((c) => ({ kind: 'reference' as const, key: `${c.hostId}/${c.paddler.slug}`, insertion: `${c.paddler.ref} `, name: `@${c.paddler.slug}`, hint: c.label, desc: paddlerDetail(c.paddler) }))
    : []), [paddlerToken, paddlerCandidates]);
  const newPaddlerSessionMatches = useMemo(() => {
    if (!newPaddlerSessionToken) return [];
    const query = parseNewPaddlerSessionQuery(newPaddlerSessionToken.query);
    if (query.slug === undefined) {
      return fuzzyFilter(query.host, spawnHosts, (c) => c.label).slice(0, 8)
        .map((c) => ({ kind: 'reference' as const, key: `host:${c.host.id}`, insertion: `${NEW_PADDLER_SESSION_PREFIX}${c.label}/`, name: c.label, hint: c.host.local ? 'this host' : '', desc: 'host to spawn on' }));
    }
    const host = query.name === undefined
      ? spawnHosts.find((candidate) => candidate.label.toLowerCase() === query.host.toLowerCase())
      : undefined;
    if (!host) return [];
    const hostId = host.host.local || isLocalHost(host.host.id) ? LOCAL_HOST_ID : host.host.id;
    return fuzzyFilterFields(query.slug, paddlerCandidates.filter((c) => c.hostId === hostId), (c) => [
      [c.paddler.slug, 3],
      [c.paddler.name, 2],
      [c.paddler.card ?? '', 1],
    ]).slice(0, 8)
      .map((c) => ({ kind: 'reference' as const, key: `paddler:${c.paddler.slug}`, insertion: `${NEW_PADDLER_SESSION_PREFIX}${query.host}/${c.paddler.slug} `, name: c.paddler.slug, hint: '', desc: paddlerDetail(c.paddler) }));
  }, [newPaddlerSessionToken, spawnHosts, paddlerCandidates]);
  const mentionHints = [
    ...(agentHint && agentCandidates.length > 0 ? [{ kind: 'agent-hint' as const, prefix: SESSION_MENTION_PREFIX, desc: 'mention another agent' }] : []),
    ...(paddlerHint ? [{ kind: 'agent-hint' as const, prefix: PADDLER_MENTION_PREFIX, desc: 'message a standing paddler' }] : []),
    ...(newRepoSessionHint ? [{ kind: 'agent-hint' as const, prefix: NEW_REPO_SESSION_PREFIX, desc: 'spawn a new agent in a repo and mention it' }] : []),
    ...(newPaddlerSessionHint ? [{ kind: 'agent-hint' as const, prefix: NEW_PADDLER_SESSION_PREFIX, desc: 'start a fresh session of a paddler and mention it' }] : []),
    ...(adHocPeerTarget ? [
      { kind: 'invite' as const, action: 'create' as const, target: adHocPeerTarget, hint: 'create invite', desc: `get a ticket that links @${adHocPeerTarget.name} with an agent outside your fleet` },
      { kind: 'invite' as const, action: 'redeem' as const, target: adHocPeerTarget, hint: 'redeem invite', desc: `use a ticket you were given to link @${adHocPeerTarget.name}` },
    ] : []),
  ];
  const completionMatches = slash
    ? commandMatches.map((command) => ({ kind: 'command' as const, command }))
    : newRepoSessionToken
      ? newRepoSessionMatches
      : newPaddlerSessionToken
        ? newPaddlerSessionMatches
        : paddlerToken
          ? paddlerMatches
          : agentToken
            ? agentMatches.map((candidate) => ({ kind: 'agent' as const, candidate }))
            : file
              ? [
                ...currentSessionMatch,
                ...mentionHints,
                ...fileMatches.map((entry) => ({ kind: 'file' as const, entry })),
              ]
              : [];
  const showMatches = completionMatches.length > 0 && !dismissed;
  const loadingHost = !dismissed && loadingRepoTargetsHost === newRepoSessionHostRoute ? newRepoSessionHost : undefined;

  useEffect(() => {
    if (!file || !fileRequest) {
      setFileEntries([]);
      setFileEntriesDir(null);
      return;
    }
    let current = true;
    setFileEntries([]);
    setFileEntriesDir(fileRequest.dir);
    const timer = window.setTimeout(() => {
      const listing = fileTargetSlug !== undefined && fileTargetHost !== undefined
        ? listPaddlerEntries(fileTargetHost, fileTargetSlug, fileRequest.dir)
        : listWorkspaceEntries(sessionId, fileRequest.dir);
      void listing.then(
        (entries) => { if (current) setFileEntries(entries); },
        () => { if (current) setFileEntries([]); },
      );
    }, 75);
    return () => {
      current = false;
      window.clearTimeout(timer);
    };
  }, [sessionId, file?.start, fileRequest?.dir, listWorkspaceEntries, listPaddlerEntries, fileTargetHost, fileTargetSlug]);

  // Re-arm the popup (and reset the highlighted row) whenever the token itself
  // changes — a fresh "/" or continued typing should reopen it even if the
  // previous token was dismissed with Escape.
  useEffect(() => {
    setSel(0);
    setDismissed(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [slash?.start, slash?.query, file?.start, file?.query, agentToken?.start, agentToken?.query, newRepoSessionToken?.start, newRepoSessionToken?.query, paddlerToken?.start, paddlerToken?.query, newPaddlerSessionToken?.start, newPaddlerSessionToken?.query]);

  const updateCaret = (el: HTMLTextAreaElement) => setCaret(el.selectionStart ?? 0);

  // Replaces token with insertion and puts the caret after it. Returns the new text.
  const replaceToken = (token: { start: number; end: number }, insertion: string): string => {
    const next = text.slice(0, token.start) + insertion + text.slice(token.end);
    setText(next);
    const pos = token.start + insertion.length;
    setCaret(pos);
    requestAnimationFrame(() => {
      const el = inputRef.current;
      if (el) {
        el.focus();
        el.setSelectionRange(pos, pos);
      }
    });
    return next;
  };

  const applyCompletion = (completion: typeof completionMatches[number] | undefined) => {
    if (!completion) return;
    if (completion.kind === 'command') {
      if (slash) replaceToken(slash, `/${completion.command.name} `);
      return;
    }
    if (completion.kind === 'file') {
      if (!file) return;
      const { entry } = completion;
      const path = `${entry.path}${entry.isDir ? '/' : ''}`;
      // Quotes make the path unambiguous to the agent when it contains a space.
      // Escape the two characters meaningful inside a double-quoted path too,
      // since POSIX filenames may legally contain either one.
      const mentionPath = /\s/.test(path) ? `"${path.replace(/([\\"])/g, '\\$1')}"` : path;
      replaceToken(file, `@${mentionPath}${entry.isDir ? '' : ' '}`);
      return;
    }
    if (completion.kind === 'invite') {
      if (file) setInviteDialog({ kind: completion.action, target: completion.target, token: file });
      return;
    }
    // An agent reference, or a bare mention prefix (keeping the popup open on
    // the next completion stage).
    const token = newRepoSessionToken ?? newPaddlerSessionToken ?? paddlerToken ?? agentToken ?? file;
    if (!token) return;
    replaceToken(token, completion.kind === 'agent' ? `${completion.candidate.ref} ` : completion.kind === 'agent-hint' ? completion.prefix : completion.insertion);
  };

  // Before sending draft: true when it still names an `@ad-hoc-peer` without an
  // invite, which means nothing to the agent. Opens the redeem dialog, and
  // calls resume with the new text once an invite is redeemed or created.
  const redeemPending = (draft: string, resume: (text: string) => void): boolean => {
    const token = findBareAdHocPeer(draft);
    const target = token && inviteTarget();
    if (!token || !target) return false;
    setInviteDialog({ kind: 'redeem', target, token, resume });
    return true;
  };

  // Takes a pasted invite ticket to the redeem dialog, keeping its secret out
  // of the text; true when the paste was consumed. The linked agent's mention
  // goes where `@ad-hoc-peer` stands, else where the ticket was pasted.
  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>): boolean => {
    const ticket = pastedInviteTicket(e.clipboardData.getData('text/plain'));
    const target = ticket && inviteTarget();
    if (!ticket || !target) return false;
    e.preventDefault();
    const { selectionStart: start, selectionEnd: end } = e.currentTarget;
    setInviteDialog({ kind: 'redeem', target, token: findBareAdHocPeer(text) ?? { start, end }, ticket });
    return true;
  };

  // Handles the popup's navigation keys; true when the key was consumed.
  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>): boolean => {
    if (e.key === 'Escape' && (showMatches || loadingHost)) {
      e.preventDefault();
      e.stopPropagation();
      setDismissed(true);
      return true;
    }
    if (!showMatches) return false;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setSel((i) => Math.min(completionMatches.length - 1, i + 1));
      return true;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      setSel((i) => Math.max(0, i - 1));
      return true;
    }
    if (e.key === 'Enter' || e.key === 'Tab') {
      e.preventDefault();
      applyCompletion(completionMatches[sel]);
      return true;
    }
    return false;
  };

  const matches = showMatches || loadingHost ? (
    <div className={popupClassName}>
      {loadingHost && (
        <div className="slash-status" role="status">
          <span className="spinner small" aria-hidden="true" />
          Loading {newRepoSessionQuery?.profile === undefined ? 'repositories' : 'profiles'} from {loadingHost.label}…
        </div>
      )}
      {showMatches && completionMatches.map((completion, i) => (
        <div
          key={completion.kind === 'command' ? completion.command.name : completion.kind === 'agent' ? completion.candidate.session.id : completion.kind === 'agent-hint' ? completion.prefix : completion.kind === 'invite' ? `invite:${completion.action}` : completion.kind === 'reference' ? completion.key : completion.entry.path}
          className={`slash-row${i === sel ? ' sel' : ''}`}
          onMouseEnter={() => setSel(i)}
          onMouseDown={(e) => {
            e.preventDefault();
            applyCompletion(completion);
          }}
        >
          {completion.kind === 'command' ? <>
            <span className="name">/{completion.command.name}</span>
            {completion.command.input && <span className="hint">{completion.command.input}</span>}
            {completion.command.description && <span className="desc">{completion.command.description}</span>}
          </> : completion.kind === 'agent' ? <>
            <span className="name">@{completion.candidate.session.name || completion.candidate.session.id}</span>
            <span className="hint">{completion.candidate.host}</span>
            <span className="desc">{[completion.candidate.session.workspace.repo, completion.candidate.session.status].filter(Boolean).join(' · ')}</span>
          </> : completion.kind === 'agent-hint' ? <>
            <span className="name">{completion.prefix.slice(1)}</span>
            <span className="desc">{completion.desc}</span>
          </> : completion.kind === 'invite' ? <>
            <span className="name">{AD_HOC_PEER_TOKEN.slice(1)}</span>
            <span className="hint">{completion.hint}</span>
            <span className="desc" title={completion.desc}>{completion.desc}</span>
          </> : completion.kind === 'reference' ? <>
            <span className="name">{completion.name}</span>
            {completion.hint && <span className="hint">{completion.hint}</span>}
            {completion.desc && <span className="desc" title={completion.desc}>{completion.desc}</span>}
          </> : <>
            <span className="name">@{completion.entry.path}{completion.entry.isDir ? '/' : ''}</span>
            <span className="desc">{completion.entry.isDir ? 'folder' : 'file'}</span>
          </>}
        </div>
      ))}
    </div>
  ) : null;

  // Puts insertion where an invite dialog was opened from. The dialog covers
  // the field, so the text is as it was on opening. Takes in a following
  // space, to leave the caret past a mention rather than completing it.
  const replaceInviteToken = ({ start, end }: { start: number; end: number }, insertion: string) =>
    replaceToken({ start, end: text[end] === ' ' ? end + 1 : end }, insertion);
  const closeInviteDialog = () => {
    setInviteDialog(null);
    setDismissed(true);
  };
  // After this dialog is gone: the text may name another peer, which opens it again.
  const resumeSend = (next: string) => {
    const resume = inviteDialog?.resume;
    if (resume) setTimeout(() => resume(next));
  };
  const popup = <>
    {matches}
    {inviteDialog?.kind === 'create' && <CreateInviteDialog
      target={inviteDialog.target}
      note={inviteDialog.resume
        ? 'Your message goes out when the ticket is redeemed.'
        : `${AD_HOC_PEER_TOKEN} in your text stands for their agent. Send the text whenever you like: it goes out when the ticket is redeemed.`}
      onClose={(created) => {
        // The mention gets the agent's name when the ticket is redeemed.
        if (created) resumeSend(replaceInviteToken(inviteDialog.token, `${inviteMention(created.id)} `));
        closeInviteDialog();
      }}
    />}
    {inviteDialog?.kind === 'redeem' && <RedeemInviteDialog
      target={inviteDialog.target}
      initialTicket={inviteDialog.ticket}
      onRedeemed={(invite) => {
        const { token } = inviteDialog;
        // A ticket may be pasted right after a word; a mention needs a space.
        const gap = token.start > 0 && !/\s/.test(text[token.start - 1]) ? ' ' : '';
        if (invite.peer?.ref) resumeSend(replaceInviteToken(token, `${gap}${invite.peer.ref} `));
      }}
      onCreateInstead={inviteDialog.resume && (() => setInviteDialog({ ...inviteDialog, kind: 'create' }))}
      onClose={closeInviteDialog}
    />}
  </>;

  return { popup, handleKeyDown, handlePaste, updateCaret, setCaret, dismiss: () => setDismissed(true), redeemPending };
}

// A plain textarea with `@` file and agent completion, for annotation
// comments (they reach the agent as prompt text, so the same mentions apply).
function MentionTextarea({ sessionId, value, onValueChange, onKeyDown, ...props }: {
  sessionId: string;
  value: string;
  onValueChange: (value: string) => void;
} & Omit<React.TextareaHTMLAttributes<HTMLTextAreaElement>, 'value' | 'onChange'>) {
  const ref = useRef<HTMLTextAreaElement>(null);
  const mention = useMentionCompletion({ sessionId, text: value, setText: onValueChange, inputRef: ref, popupClassName: 'slash-popup mention-popup' });
  return (
    <div className="mention-textarea">
      <textarea
        {...props}
        ref={ref}
        value={value}
        onChange={(e) => {
          onValueChange(e.target.value);
          mention.updateCaret(e.target);
        }}
        onClick={(e) => mention.updateCaret(e.currentTarget)}
        onKeyUp={(e) => mention.updateCaret(e.currentTarget)}
        onPaste={mention.handlePaste}
        onKeyDown={(e) => {
          if (!mention.handleKeyDown(e)) onKeyDown?.(e);
        }}
      />
      {mention.popup}
    </div>
  );
}

// Fit the composer to its content (or placeholder), up to its CSS max-height.
function fitPromptTextarea(el: HTMLTextAreaElement, highlight: HTMLElement | null) {
  // Ignore the button-alignment minimum while measuring. Otherwise 100%
  // retains the previous row height and a cleared draft cannot shrink.
  el.style.minHeight = '0';
  el.style.height = '0';
  const style = getComputedStyle(el);
  const maxHeight = Number.parseFloat(style.maxHeight);
  const contentHeight = el.scrollHeight + Number.parseFloat(style.borderTopWidth) + Number.parseFloat(style.borderBottomWidth);
  el.style.height = `${Math.min(contentHeight, maxHeight)}px`;
  el.style.minHeight = '';
  el.style.overflowY = contentHeight > maxHeight ? 'auto' : 'hidden';
  if (highlight) {
    highlight.scrollTop = el.scrollTop;
    highlight.scrollLeft = el.scrollLeft;
  }
}

// A sent prompt whose `@new-repo-session:` or `@new-paddler-session:` agents
// the daemon is still spawning, with its latest phase and a once-a-second
// elapsed time so a slow spawn does not look frozen.
function PromptSpawnProgress({ progress }: { progress: PromptProgress }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);
  const seconds = Math.max(0, Math.floor((now - progress.startedAt) / 1000));
  return (
    <div className="prompt-spawn-progress" role="status">
      <span className="spinner" aria-hidden="true" />
      <span className="prompt-spawn-progress-phase" title={progress.phase}>{progress.phase}</span>
      <span className="prompt-spawn-progress-elapsed">{seconds} s</span>
    </div>
  );
}

function PromptBar({ sessionId, working, subagent }: { sessionId: string; working: boolean; subagent?: SubagentInfo }) {
  const prompt = useStore((s) => s.prompt);
  const steer = useStore((s) => s.steer);
  const holdPrompt = useStore((s) => s.holdPrompt);
  const aside = useStore((s) => s.aside);
  const setRateLimitAutoContinue = useStore((s) => s.setRateLimitAutoContinue);
  const interrupt = useStore((s) => s.interrupt);
  const removeQueuedPrompt = useStore((s) => s.removeQueuedPrompt);
  const clearPromptQueue = useStore((s) => s.clearPromptQueue);
  // Pending annotations (review tray) consumed into quote blocks on send.
  const annotations = useStore((s) => s.annotations[sessionId] ?? []);
  const clearAnnotations = useStore((s) => s.clearAnnotations);
  // Draft lives in the store (keyed by agent) so it survives the remounts that a
  // tab switch or agent switch cause.
  const text = useStore((s) => s.drafts[sessionId] ?? '');
  const setDraft = useStore((s) => s.setDraft);
  // The most recent rate-limit event is authoritative. While it is pending,
  // the ordinary composer becomes the multiline message for its wake-up.
  const scheduledRateLimitEvent = useStore((s) => {
    const events = s.sessions[sessionId]?.events ?? [];
    for (let i = events.length - 1; i >= 0; i--) {
      const event = events[i].event;
      // A prompt sent after the limit was detected (e.g. via "Send now") ends the wake-up flow.
      if (event.kind === 'user_message') return null;
      if (event.kind === 'rate_limit') return event.state === 'pending' ? event : null;
    }
    return null;
  });
  // Escape hatch: the limit may have been lifted early (e.g. a raised spend
  // cap), so let the user abandon the wake-up and prompt the agent directly.
  const [bypassedLimitId, setBypassedLimitId] = useState<string | null>(null);
  const scheduledRateLimit = scheduledRateLimitEvent && scheduledRateLimitEvent.id !== bypassedLimitId ? scheduledRateLimitEvent : null;
  const commands = useStore((s) => s.sessions[sessionId]?.commands ?? []);
  const imageSupport = useStore((s) => s.sessions[sessionId]?.imagePromptSupport ?? null);
  const asideSupport = useStore((s) => s.sessions[sessionId]?.asideSupport ?? null);
  const steeringSupport = useStore((s) => s.sessions[sessionId]?.steeringSupport ?? null);
  const turnQueuedPrompts = useStore((s) => s.sessions[sessionId]?.queuedPrompts ?? []);
  const wakePromptId = scheduledRateLimit ? `wake-${scheduledRateLimit.id}` : null;
  const queuedPrompts: QueuedPrompt[] = [
    ...(scheduledRateLimit?.enabled && scheduledRateLimit.queuedMessage ? [{
      id: wakePromptId!, blocks: [{ type: 'text' as const, text: scheduledRateLimit.queuedMessage }],
      queuedAt: new Date(scheduledRateLimit.detectedAt).toISOString(),
    }] : []),
    ...turnQueuedPrompts,
  ];
  // A federated agent's ID is namespaced by its owning host, which reads as
  // noise in a placeholder; its name is what the rail shows.
  const agentLabel = useStore((s) => subagent?.title || s.sessions[sessionId]?.name || sessionId);
  // A prompt to a running subagent child steers its current run (no queue).
  const steersChild = subagent != null && (working || subagentActive(subagent));
  const placeholder = steersChild
    ? (usesSoftKeyboard() ? `Steer the running subagent ${agentLabel}…  (use the button to steer)` : `Steer the running subagent ${agentLabel}…  (Enter to steer, Shift+Enter for newline)`)
    : scheduledRateLimit
    ? (usesSoftKeyboard() ? 'Message for the scheduled wake-up…  (use the button to schedule)' : 'Message for the scheduled wake-up…  (Enter to schedule, Shift+Enter for newline)')
    : (usesSoftKeyboard()
      ? (working ? 'Queue a follow-up…  (use the button to queue)' : `Prompt ${agentLabel}…  (use the button to send)`)
      : (working ? 'Queue a follow-up…  (Enter to queue, Shift+Enter for newline)' : `Prompt ${agentLabel}…  (Enter to send, Shift+Enter for newline)`));
  const sendToParent = useStore((s) => s.subagentSendToParent);
  const textRef = useRef<HTMLTextAreaElement>(null);
  const highlightRef = useRef<HTMLDivElement>(null);
  // The draft is shared Zustand state so it survives pane remounts. Preserve
  // the native selection across that controlled-value update; otherwise some
  // browsers collapse it to the end while the user is typing mid-prompt.
  const pendingSelectionRef = useRef<{ value: string; start: number; end: number } | null>(null);
  const attachments = useStore((s) => s.draftAttachments[sessionId] ?? []);
  const setAttachments = (update: DraftAttachment[] | ((current: DraftAttachment[]) => DraftAttachment[])) => {
    useStore.setState((state) => {
      const current = state.draftAttachments[sessionId] ?? [];
      const next = typeof update === 'function' ? update(current) : update;
      return { draftAttachments: { ...state.draftAttachments, [sessionId]: next } };
    });
  };
  const [attachmentError, setAttachmentError] = useState<string | null>(null);
  const [promptRecoveryId, setPromptRecoveryId] = useState<string>();
  const promptUnconfirmed = useStore(st => promptRecoveryId ? st.promptTimeouts[promptRecoveryId] : undefined);
  useEffect(() => {
    if (promptRecoveryId && promptUnconfirmed === false) {
      setAttachmentError(null);
      setPromptRecoveryId(undefined);
    }
  }, [promptRecoveryId, promptUnconfirmed]);

  const [dragging, setDragging] = useState(false);
  const [sending, setSending] = useState(false);
  const sendingRef = useRef(false);
  const [queuedPosition, setQueuedPosition] = useState<number | null>(null);
  const promptProgress = useStore(st => st.promptProgress[sessionId]);
  const commandsWithBtw = useMemo(() => asideSupport ? [{ name: 'btw', description: 'Ask without adding to future context', input: 'question' }, ...commands.filter((c) => c.name !== 'btw')] : commands, [asideSupport, commands]);
  const mention = useMentionCompletion({ sessionId, text, setText: (next) => setDraft(sessionId, next), inputRef: textRef, commands: commandsWithBtw });
  const { setCaret, updateCaret } = mention;
  // Prompts for this agent that wait for an invite to be redeemed.
  const hostId = useStore((s) => (s.sessions[sessionId] ? sessionRoute(s.sessions[sessionId]).hostId : undefined));
  const ownSessionId = splitSessionId(sessionId).sessionId;
  const held = useHeldMessages(hostId, useStore((s) => canAdminHost(s.hosts, hostId)));

  useLayoutEffect(() => {
    const el = textRef.current;
    if (!el) return;
    fitPromptTextarea(el, highlightRef.current);
    const pendingSelection = pendingSelectionRef.current;
    if (pendingSelection?.value === text && document.activeElement === el) {
      el.setSelectionRange(pendingSelection.start, pendingSelection.end);
      pendingSelectionRef.current = null;
    }
  }, [text, placeholder]);

  // The fitted height depends on the wrap width (the placeholder counts too):
  // measured while the pane is narrow or mid-layout, an empty composer would
  // otherwise keep a multi-line height until the next keystroke.
  useEffect(() => {
    const el = textRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    let width = el.clientWidth;
    const observer = new ResizeObserver(() => {
      if (el.clientWidth === width) return;
      width = el.clientWidth;
      fitPromptTextarea(el, highlightRef.current);
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  const upload = async (attachment: DraftAttachment) => {
    const controller = new AbortController();
    const uploadKey = attachmentUploadKey(sessionId, attachment.localId);
    attachmentUploads.set(uploadKey, controller);
    try {
      const token = storedToken();
      const { status, body } = await new Promise<{ status: number; body: unknown }>((resolve, reject) => {
        const request = new XMLHttpRequest();
        request.open('POST', `/api/agents/${encodeURIComponent(sessionId)}/assets`);
        request.setRequestHeader('Content-Type', attachment.file.type);
        request.setRequestHeader('X-File-Name', encodeURIComponent(attachment.file.name));
        if (attachment.file.type.startsWith('image/') && imageSupport === true) request.setRequestHeader('X-Store-Image-Asset', 'true');
        if (token) request.setRequestHeader('Authorization', `Bearer ${token}`);
        request.upload.onprogress = (event) => {
          if (!event.lengthComputable) return;
          const uploadProgress = Math.min(100, Math.round((event.loaded / event.total) * 100));
          setAttachments((current) => current.map((item) => item.localId === attachment.localId
            ? { ...item, uploadProgress }
            : item));
        };
        request.onload = () => {
          let responseBody: unknown = null;
          try { responseBody = JSON.parse(request.responseText); } catch { /* response error handled below */ }
          resolve({ status: request.status, body: responseBody });
        };
        request.onerror = () => reject(new Error('Upload failed: network error'));
        request.onabort = () => reject(new DOMException('Upload cancelled', 'AbortError'));
        controller.signal.addEventListener('abort', () => request.abort(), { once: true });
        request.send(attachment.file);
      });
      const response = { ok: status >= 200 && status < 300, status };
      const parsedBody = body as
        | { asset?: { assetId: string; mimeType: string; name?: string }; upload?: { path: string }; error?: string }
        | null;
      if (!response.ok || (!parsedBody?.upload && !parsedBody?.asset)) throw new Error(parsedBody?.error ?? `Upload failed (${response.status})`);
      const asset = parsedBody.asset && imageSupport === true ? { type: 'image' as const, ...parsedBody.asset } : undefined;
      setAttachments((current) => current.map((item) => item.localId === attachment.localId
        ? { ...item, status: 'ready', uploadProgress: 100, asset, uploadPath: parsedBody.upload?.path, error: undefined }
        : item));
    } catch (error) {
      if (error instanceof DOMException && error.name === 'AbortError') return;
      const message = error instanceof Error ? error.message : 'Upload failed';
      setAttachments((current) => current.map((item) => item.localId === attachment.localId
        ? { ...item, status: 'error', error: message }
        : item));
    } finally {
      attachmentUploads.delete(uploadKey);
    }
  };

  const addFiles = (files: File[]) => {
    setAttachmentError(null);
    if (!files.length) return;
    const images = files.filter((file) => file.type.startsWith('image/') && imageSupport === true);
    const invalid = images.find((file) => !ACCEPTED_IMAGE_TYPES.has(file.type));
    if (invalid) {
      setAttachmentError(`${invalid.name}: use PNG, JPEG, GIF, or WebP.`);
      return;
    }
    const oversized = images.find((file) => file.size > MAX_IMAGE_BYTES);
    if (oversized) {
      setAttachmentError(`${oversized.name} exceeds the 10 MiB per-image limit.`);
      return;
    }
    if (attachments.filter((attachment) => attachment.asset || (attachment.file.type.startsWith('image/') && imageSupport === true)).length + images.length > MAX_IMAGES) {
      setAttachmentError(`A prompt can contain at most ${MAX_IMAGES} images.`);
      return;
    }
    const total = attachments.filter((item) => item.file.type.startsWith('image/') && imageSupport === true).reduce((sum, item) => sum + item.file.size, 0) + images.reduce((sum, file) => sum + file.size, 0);
    if (total > MAX_TURN_IMAGE_BYTES) {
      setAttachmentError('Images exceed the 20 MiB per-prompt limit.');
      return;
    }
    const added: DraftAttachment[] = files.map((file) => ({
      localId: crypto.randomUUID(),
      file,
      previewUrl: file.type.startsWith('image/') ? URL.createObjectURL(file) : undefined,
      status: 'uploading',
      uploadProgress: 0,
    }));
    setAttachments((current) => [...current, ...added]);
    for (const attachment of added) void upload(attachment);
  };

  const removeAttachment = (localId: string) => {
    const attachment = attachments.find((item) => item.localId === localId);
    attachmentUploads.get(attachmentUploadKey(sessionId, localId))?.abort();
    if (attachment?.previewUrl) URL.revokeObjectURL(attachment.previewUrl);
    setAttachments((current) => current.filter((item) => item.localId !== localId));
    setAttachmentError(null);
  };

  const retryAttachment = (attachment: DraftAttachment) => {
    setAttachments((current) => current.map((item) => item.localId === attachment.localId
      ? { ...item, status: 'uploading', uploadProgress: 0, error: undefined }
      : item));
    void upload(attachment);
  };

  const send = async (steering = false, draft = text) => {
    if (sendingRef.current) return;
    const t = draft.trim();
    if (mention.redeemPending(draft, (next) => void sendRef.current(steering, next))) return;
    if (annotations.some((a) => findBareAdHocPeer(a.comment)) && canAdminHost(useStore.getState().hosts, hostId)) {
      setAttachmentError(`A comment names ${AD_HOC_PEER_TOKEN} without an invite. Edit the comment and choose to create or redeem one.`);
      return;
    }
    // The daemon keeps the message until the invites it mentions are redeemed,
    // then sends it as an ordinary prompt.
    const waits = waitsForInvite(t) || annotations.some((a) => waitsForInvite(a.comment));
    if (waits && /^\/btw(?:\s|$)/i.test(t)) {
      setAttachmentError('A /btw question cannot wait for an invite to be redeemed.');
      return;
    }
    const deliver = waits ? holdPrompt : steering ? steer : prompt;
    const hasAnnotations = annotations.length > 0;
    // Steering with nothing typed injects what is already waiting: the queued
    // prompts (moved out of the queue by the daemon) behind any annotations.
    const steerQueue = steering && !t && attachments.length === 0 && turnQueuedPrompts.length > 0;
    if (!t && attachments.length === 0 && !hasAnnotations && !steerQueue) return;
    if (scheduledRateLimit && !waits) {
      if (steering || attachments.length > 0 || hasAnnotations) {
        setAttachmentError('The scheduled wake-up accepts text from the prompt box only.');
        return;
      }
      sendingRef.current = true;
      setSending(true);
      try {
        const result = await setRateLimitAutoContinue(sessionId, true, t);
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else {
          setDraft(sessionId, '');
          setAttachmentError(null);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not schedule wake-up.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    if (steerQueue) {
      const quotes: PromptBlock[] = [...annotations]
        .sort((a, b) => a.seq - b.seq)
        .map((a) => ({ type: 'quote', refSeq: a.seq, role: a.role, quote: a.quote, comment: a.comment }));
      sendingRef.current = true;
      setSending(true);
      try {
        const result = await steer(sessionId, quotes, { includeQueue: true });
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else {
          setAttachmentError(null);
          if (hasAnnotations) void clearAnnotations(sessionId);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not steer queued prompts.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    if (attachments.some((attachment) => attachment.status === 'uploading')) {
      setAttachmentError('Wait for image uploads to finish.');
      return;
    }
    if (attachments.some((attachment) => attachment.status === 'error' || (!attachment.uploadPath && !attachment.asset) || (attachment.file.type.startsWith('image/') && imageSupport === true && !attachment.asset))) {
      setAttachmentError('Remove or retry failed uploads before sending.');
      return;
    }
    if (attachments.length === 0 && !hasAnnotations) {
      sendingRef.current = true;
      setSending(true);
      try {
        const btw = t.match(/^\/btw(?:\s+|$)([\s\S]*)$/i);
        const result = !steering && btw ? await aside(sessionId, btw[1].trim()) : await deliver(sessionId, t);
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else if (waits) setAttachmentError(null);
        if (result.disposition === 'queued') {
          setQueuedPosition(result.position ?? 1);
          window.setTimeout(() => setQueuedPosition(null), 2000);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    // Consumed annotations become one `quote` block each, in transcript/seq
    // order, ahead of any trailing free-text block (docs/transcript-annotations.md
    // "Sending flow"). Quote blocks alone (no text, no attachments) are valid.
    const blocks: PromptBlock[] = [...annotations]
      .sort((a, b) => a.seq - b.seq)
      .map((a) => ({ type: 'quote', refSeq: a.seq, role: a.role, quote: a.quote, comment: a.comment }));
    if (t) blocks.push({ type: 'text', text: t });
    blocks.push(...attachments.flatMap((attachment) => attachment.asset ? [attachment.asset] : []));
    const uploaded = attachments.flatMap((attachment) => attachment.uploadPath ? [attachment.uploadPath] : []);
    if (uploaded.length > 0) blocks.push({ type: 'text', text: `Tandem saved these uploaded files: ${uploaded.join(', ')}. Read or use them as needed.` });
    sendingRef.current = true;
    setSending(true);
    let result: AckResult;
    try {
      result = await deliver(sessionId, blocks);
    } catch (error) {
      setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
      return;
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
    if (result.error) {
      setAttachmentError(result.error);
      setPromptRecoveryId(result.recoveryId);
      return;
    }
    for (const attachment of attachments) if (attachment.previewUrl) URL.revokeObjectURL(attachment.previewUrl);
    setAttachments([]);
    setAttachmentError(null);
    if (hasAnnotations) void clearAnnotations(sessionId);
    if (result.disposition === 'queued') {
      setQueuedPosition(result.position ?? 1);
      window.setTimeout(() => setQueuedPosition(null), 2000);
    }
  };

  // A send that an invite dialog interrupted continues with the current state.
  const sendRef = useRef(send);
  sendRef.current = send;

  // Alt+Enter on a subagent child: the text goes to the parent instead,
  // waking it (SubagentParentBar's "Send text to parent").
  const sendTextToParent = async () => {
    const t = text.trim();
    if (sendingRef.current || !t) return;
    if (waitsForInvite(t) || findBareAdHocPeer(t)) {
      setAttachmentError(`Text for the parent cannot name ${AD_HOC_PEER_TOKEN}. Prompt the parent directly instead.`);
      return;
    }
    sendingRef.current = true;
    setSending(true);
    try {
      const result = await sendToParent(sessionId, t);
      if (result.error) setAttachmentError(result.error);
      else {
        setDraft(sessionId, '');
        setAttachmentError(null);
      }
    } catch (error) {
      setAttachmentError(error instanceof Error ? error.message : 'Could not send to the parent.');
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
  };

  const canSubmit = !!text.trim() || attachments.length > 0 || annotations.length > 0;
  const uploadsPending = attachments.some((item) => item.status === 'uploading');

  const editQueuedPrompt = async (queued: QueuedPrompt, blocks: PromptBlock[]) => {
    if (text.trim() || attachments.length > 0) {
      setAttachmentError('Send or clear the current draft before editing a queued prompt.');
      return;
    }
    if (blocks.some((block) => block.type === 'image')) {
      setAttachmentError('Queued prompts with images cannot be edited yet.');
      return;
    }
    const result = queued.id === wakePromptId ? {} : await removeQueuedPrompt(sessionId, queued.id);
    if (result.error) {
      setAttachmentError(result.error);
      setPromptRecoveryId(result.recoveryId);
      return;
    }
    fillDraft(blocksText(blocks, '\n\n'));
  };

  const fillDraft = (draft: string) => {
    setDraft(sessionId, draft);
    setAttachmentError(null);
    requestAnimationFrame(() => {
      const el = textRef.current;
      if (!el) return;
      el.focus();
      el.setSelectionRange(draft.length, draft.length);
      setCaret(draft.length);
    });
  };

  return (
    <div
      className={`prompt-bar${dragging ? ' dragging' : ''}`}
      onDragEnter={(e) => { if (e.dataTransfer.types.includes('Files')) { e.preventDefault(); setDragging(true); } }}
      onDragOver={(e) => { if (e.dataTransfer.types.includes('Files')) e.preventDefault(); }}
      onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
      onDrop={(e) => {
        e.preventDefault();
        setDragging(false);
        addFiles(Array.from(e.dataTransfer.files));
      }}
    >
      {mention.popup}
      {attachments.length > 0 && (
        <div className="prompt-attachments">
          {attachments.map((attachment) => (
            <div className={`prompt-attachment ${attachment.status}`} key={attachment.localId}>
              {attachment.previewUrl ? <img src={attachment.previewUrl} alt="" /> : <span className="attachment-file-icon" aria-hidden="true">▤</span>}
              <div className="attachment-meta">
                <span title={attachment.file.name}>{attachment.file.name}</span>
                {attachment.status === 'uploading' ? <>
                  <small>Uploading… {attachment.uploadProgress ?? 0}%</small>
                  <progress value={attachment.uploadProgress ?? 0} max="100" aria-label={`Uploading ${attachment.file.name}: ${attachment.uploadProgress ?? 0}%`} />
                </> : <small>{attachment.status === 'error' ? attachment.error : 'Ready'}</small>}
              </div>
              {attachment.status === 'error' && <button type="button" onClick={() => retryAttachment(attachment)} title="Retry upload">↻</button>}
              <button type="button" onClick={() => removeAttachment(attachment.localId)} title={`Remove ${attachment.file.name}`}>×</button>
            </div>
          ))}
        </div>
      )}
      {attachmentError && <div className="prompt-attachment-error">{attachmentError}</div>}
      {promptProgress && <PromptSpawnProgress progress={promptProgress} />}
      <HeldMessages
        hostId={hostId}
        messages={held.messages.filter((message) => message.sessionId === ownSessionId)}
        now={held.now}
        reload={held.reload}
        targetOf={() => ({ hostId, agent: { sessionId: ownSessionId }, name: agentLabel })}
        editing={{
          blocked: () => (text.trim() || attachments.length > 0 ? 'Send or clear the current draft before editing a waiting message.' : null),
          fill: fillDraft,
        }}
      />
      {queuedPrompts.length > 0 && (
        <div className="prompt-queue">
          <div className="prompt-queue-header">
            <span>{scheduledRateLimit ? `Wake message (${queuedPrompts.length})` : `Next up (${queuedPrompts.length})`}</span>
            {scheduledRateLimit && <small>Sent when the agent wakes.</small>}
            <span className="prompt-queue-actions">
              <button type="button" onClick={() => {
                if (scheduledRateLimit?.queuedMessage) void setRateLimitAutoContinue(sessionId, scheduledRateLimit.enabled, '');
                void clearPromptQueue(sessionId);
              }}>Clear queue</button>
            </span>
          </div>
          {queuedPrompts.map((queued, index) => {
            const editable = queuedUserBlocks(queued);
            return (
              <div className={`prompt-queue-row${queued.event?.kind === 'agent_message' ? ' agent' : ''}`} key={queued.id}>
                <span className="prompt-queue-position">{queued.id === wakePromptId ? '◷' : `${index + 1}.`}</span>
                <QueuedPromptPreview queued={queued} />
                {editable && <button type="button" onClick={() => void editQueuedPrompt(queued, editable)} title="Edit queued prompt" aria-label={`Edit queued prompt ${index + 1}`}>Edit</button>}
                <button type="button" onClick={() => {
                  if (queued.id === wakePromptId && scheduledRateLimit) void setRateLimitAutoContinue(sessionId, scheduledRateLimit.enabled, '');
                  else void removeQueuedPrompt(sessionId, queued.id);
                }} title="Remove queued prompt" aria-label={`Remove queued prompt ${index + 1}`}>×</button>
              </div>
            );
          })}
        </div>
      )}
      <div className="prompt-main">
        <div className="prompt-text-wrap">
          <div className="prompt-text-highlight" ref={highlightRef} aria-hidden="true"><SkillText text={text} commands={commands} asideSupport={asideSupport} />{/* A trailing newline renders no line box in pre-wrap, leaving this layer a line shorter than the textarea so it can't follow its scroll. */}{text.endsWith('\n') ? '\u200b' : null}</div>
          <textarea
            ref={textRef}
            data-prompt-agent={sessionId}
            placeholder={placeholder}
            value={text}
            onPaste={(e) => {
              const images = Array.from(e.clipboardData.files).filter((file) => file.type.startsWith('image/'));
              if (images.length) {
                e.preventDefault();
                addFiles(images);
                return;
              }
              if (mention.handlePaste(e)) return;
              // Long pastes (logs, HAR captures, dumps) become a text file
              // attachment instead of flooding the prompt and transcript.
              const pasted = e.clipboardData.getData('text/plain');
              if (pasted.length > LARGE_PASTE_CHARS) {
                e.preventDefault();
                const stamp = new Date().toISOString().replace(/[:.]/g, '-');
                addFiles([new File([pasted], `pasted-${stamp}.txt`, { type: 'text/plain' })]);
              }
            }}
            onChange={(e) => {
              pendingSelectionRef.current = {
                value: e.target.value,
                start: e.target.selectionStart ?? e.target.value.length,
                end: e.target.selectionEnd ?? e.target.value.length,
              };
              setDraft(sessionId, e.target.value);
              updateCaret(e.target);
            }}
            onClick={(e) => updateCaret(e.currentTarget)}
            onKeyUp={(e) => updateCaret(e.currentTarget)}
            onScroll={(e) => {
              if (highlightRef.current) {
                highlightRef.current.scrollTop = e.currentTarget.scrollTop;
                highlightRef.current.scrollLeft = e.currentTarget.scrollLeft;
              }
            }}
            onKeyDown={(e) => {
              if (e.key === 'Escape') {
                e.preventDefault();
                mention.dismiss();
                e.currentTarget.blur();
                return;
              }
              if (mention.handleKeyDown(e)) return;
              if (e.key === 'Enter' && e.altKey && subagent?.canSendToParent) {
                e.preventDefault();
                void sendTextToParent();
                return;
              }
              if (e.key === 'Enter' && !e.shiftKey && !usesSoftKeyboard()) {
                e.preventDefault();
                void send();
              }
            }}
            rows={1}
          />
        </div>
        <div className={`prompt-actions${working ? ' working' : ''}${working && !subagent && steeringSupport === true ? ' has-steering' : ''}`}>
          <AttachmentMenu onFiles={addFiles} disabled={imageSupport !== true} />
          {working && (!subagent || subagent.canCancel) && (
              <button className="btn stop-btn" onClick={() => interrupt(sessionId)} title={subagent ? "Stop this subagent's current run" : 'Stop current turn; queued prompts will continue'} aria-label={subagent ? 'Stop subagent' : 'Stop current turn'}>
              <span className="stop-btn-icon" aria-hidden="true" />
            </button>
          )}
          {working && !subagent && steeringSupport === true && (
            <button
              className="btn steer-btn"
              onClick={() => void send(true)}
              disabled={sending || uploadsPending || !(canSubmit || turnQueuedPrompts.length > 0)}
              title={canSubmit || turnQueuedPrompts.length === 0 ? 'Inject this message into the current turn' : 'Inject the queued prompts into the current turn'}
              aria-label="Steer current turn"
            >
              <svg viewBox="0 0 24 24" aria-hidden="true">
                <circle cx="12" cy="12" r="8" />
                <circle cx="12" cy="12" r="2" />
                <path d="M6.3 6.3 10.6 10.6M17.7 6.3l-4.3 4.3M12 14v6" />
              </svg>
            </button>
          )}
          {scheduledRateLimit && (
            <button
              className="btn"
              title="Cancel the scheduled wake-up and send the prompt (or 'continue') to the agent now, e.g. after raising your spend limit"
              disabled={sending}
              onClick={() => {
                if (waitsForInvite(text) || findBareAdHocPeer(text)) return void send();
                const message = text.trim() || scheduledRateLimit.queuedMessage?.trim() || 'continue';
                setBypassedLimitId(scheduledRateLimit.id);
                setSending(true);
                void (async () => {
                  try {
                    if (scheduledRateLimit.enabled) await setRateLimitAutoContinue(sessionId, false, '');
                    const result = await prompt(sessionId, message);
                    if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
                    else setAttachmentError(null);
                  } catch (error) {
                    setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
                  } finally {
                    setSending(false);
                  }
                })();
              }}
            >
              Send now
            </button>
          )}
          <button
            className="btn primary"
            onClick={() => void send()}
            disabled={sending || uploadsPending || !canSubmit}
            title={steersChild ? 'Send to the running subagent; it steers its current run without interrupting' : scheduledRateLimit ? 'Send this multiline message when the rate limit resets' : working ? 'Send after the current turn finishes' : 'Send prompt'}
          >
            {sending ? (scheduledRateLimit ? 'Scheduling…' : promptProgress ? 'Spawning…' : 'Sending…') : scheduledRateLimit ? 'Schedule wake-up' : queuedPosition != null ? `Queued #${queuedPosition} ✓` : steersChild ? 'Steer' : working ? 'Queue' : 'Send'}
          </button>
        </div>
      </div>
      {dragging && <div className="prompt-drop-hint">Drop files to attach</div>}
    </div>
  );
}
