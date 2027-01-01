import type { AgentEnvelope, Approval, ApprovalOption, AuthMethod, Elicitation, ElicitationContent, ElicitationResolution, PromptBlock, ToolStatus, SessionEvent } from '../../wire';
import type { ArtifactEvent } from '../../artifacts';

export type PlanEvent = Extract<SessionEvent, { kind: 'plan' }>;

// ts (Unix ms) is absent on events from hosts too old to send it. A message's
// is that of its last chunk, live and replayed alike.
export type TranscriptItem =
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

export function projectTranscriptItems(events: { seq: number; ts?: number; event: SessionEvent }[], pending: Approval[]): TranscriptItem[] {
  const items: TranscriptItem[] = [];
  const tools = new Map<string, Extract<TranscriptItem, { kind: 'tool' }>>();
  const terms = new Map<string, Extract<TranscriptItem, { kind: 'terminal' }>>();
  const terminalTools = new Map<string, Extract<TranscriptItem, { kind: 'tool' }>>();
  let plan: Extract<TranscriptItem, { kind: 'plan' }> | undefined;
  const pendingIds = new Set(pending.map((p) => p.reqId));
  const asides = new Map<string, Extract<TranscriptItem, { kind: 'aside' }>>();
  const compactions = new Map<string, Extract<TranscriptItem, { kind: 'compaction' }>>();
  const rateLimits = new Map<string, Extract<TranscriptItem, { kind: 'rate-limit' }>>();
  const agentMessages = new Map<string, Extract<TranscriptItem, { kind: 'agent-message' }>>();
  const sessionMessages = new Map<string, Extract<TranscriptItem, { kind: 'session-message' }>>();
  const mcpNotices = new Set<string>();
  let spawnPrompt: Extract<TranscriptItem, { kind: 'spawn-prompt' }> | undefined;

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
        const item: Extract<TranscriptItem, { kind: 'agent-message' }> = { kind: 'agent-message', key: `am${seq}`, ts, id: ev.envelope.id, direction: ev.direction, envelope: ev.envelope, status: ev.status, error: ev.error };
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
        const item: Extract<TranscriptItem, { kind: 'session-message' }> = { kind: 'session-message', key: `sm${seq}`, ts, direction: ev.direction, peer: ev.peer, text: ev.text };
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
          const item: Extract<TranscriptItem, { kind: 'tool' }> = { kind: 'tool', key: `tc${ev.id}`, id: ev.id, title: ev.title, status: ev.status, content: ev.content, rawInput: ev.rawInput, toolKind: ev.toolKind, intent: ev.intent, parentId: ev.parentId, subagents: ev.subagents };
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
        const item = items.find((it): it is Extract<TranscriptItem, { kind: 'elicitation' }> => it.kind === 'elicitation' && it.reqId === ev.reqId);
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
          const item: Extract<TranscriptItem, { kind: 'rate-limit' }> = { kind: 'rate-limit', key: `limit-${ev.id}`, id: ev.id, harness: ev.harness, resetAt: ev.resetAt, enabled: ev.enabled, state: ev.state, queuedMessage: ev.queuedMessage, error: ev.error };
          rateLimits.set(ev.id, item);
          items.push(item);
        }
        break;
      }
      case 'aside_started': {
        const item: Extract<TranscriptItem, { kind: 'aside' }> = { kind: 'aside', key: `aside-${ev.asideId}`, id: ev.asideId, question: ev.question, answer: '', thought: '', complete: false };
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
  function associateTerminal(tool: Extract<TranscriptItem, { kind: 'tool' }>, terminalId: string) {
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

export interface TranscriptNode {
  item: TranscriptItem;
  children: TranscriptNode[];
}

// ACP identifies sub-agent output with the id of the tool call that spawned
// it. Project that flat, replayable event stream into a display tree without
// changing the underlying ordering or hiding events whose parent is missing.
// The ancestry check also keeps malformed/cyclic input visible at the root.
export function groupTranscriptItems(items: TranscriptItem[]): TranscriptNode[] {
  const tools = new Map<string, Extract<TranscriptItem, { kind: 'tool' }>>();
  for (const item of items) if (item.kind === 'tool') tools.set(item.id, item);

  const validParent = (item: TranscriptItem): string | undefined => {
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
