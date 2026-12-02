# Subagent sessions

An agent's subagents (omp `task` workers and Claude Agent/Task subagents)
appear in Tandem as real sessions nested under the session that spawned them.
Release 1 shows them read-only; Release 2 adds prompting and cancelling them.

This is Tandem's client side of the unstable ACP **Subagent Sessions** RFD
(agentclientprotocol/agent-client-protocol#1992, omp PR #15043), which both
omp and claude-agent-acp implement. Claude's `_meta` parent tool ids
(`acp.meta.parentToolCallIdPath`) are the older mechanism that grouped
subagent output inside the parent transcript; it still applies to the main
stream of a run without the RFD and to old event logs (see Claude below).

## Wire protocol

Tandem advertises `clientCapabilities.subagents: {}` at `initialize` whenever
the adapter can host children (every daemon-launched ACP session; omp checks
`subagents != null`). The agent then:

- announces each child on its **immediate parent's** stream:
  `session/update { sessionId: <parent>, update: { sessionUpdate: "subagent_update",
  sessionId: <child>, title?, description?, state?, capabilities?, cwd? } }`,
  where `state` is `{ state: "running" }`, `{ state: "requires_action" }`
  (waiting on a permission or question), `{ state: "idle", stopReason?:
  "end_turn" | "error" | "cancelled" }`, or `{ state: "unknown" }` (the agent
  can no longer observe the child). Fields are patches: absent means
  unchanged; Tandem ignores an unrecognized state. A grandchild is announced
  on its parent child's stream.
- streams the child's own `session/update`s (`agent_message_chunk`,
  `tool_call`, …) with the outer `sessionId` set to the child id. Each child
  run opens with a `session_message` from the parent to the child carrying the
  delegated work; Tandem records it as the child's `user_message`.
- re-announces live children (title/description, then state) on
  `session/load`/`session/resume` of the parent within the same process. A new
  process (daemon restart, idle hibernation, hand-off) knows no children.

omp rejects `session/prompt` and `session/cancel` for child ids, which is why
Release 1 is read-only. Tandem ignores `capabilities` and `cwd` for now.

### omp

Child ids are `<root protocol id>/<agentId>`, titled by the agent id. The
parent keeps its `task` tool call; that call's `rawOutput.details`
(`progress[]` while running, `results[]` when done) lists each worker's agent
`id`, from which the adapter derives the child ids it links to (below).

### Claude

claude-agent-acp (0.114.0 installed; `subagentForm` `"rfd"`) uses the RFD as
soon as the client advertises `subagents`, so Tandem's generic routing covers
Claude with no Claude-specific path:

- The child id is the Claude agent id, so the Tandem child is
  `<parent id>-<agentId>`. Its title is the Agent call's `name`, else its
  `description`, else its `subagent_type`; its description is the
  `subagent_type` when that is not the title.
- The Agent/Task tool call is hidden from the parent. The bridge sends the
  parent its delegation (`session_message` parent → child, `messageId` = the
  tool use id) and, when a foreground run completes, the child's reply
  (child → parent, `<tool use id>:reply`); the child gets the delegation as
  its incoming message. SendMessage and SubagentHandback calls are replaced the
  same way. A launch that a permission request already showed, and other calls
  that operate on a child (TaskStop, SendMessage, a forked skill's Skill call),
  stay visible with an RFD `{ type: "session", sessionId }` content reference.
- A child's updates keep `_meta.claudeCode.parentToolUseId`; inside the child
  it names the child's own launch, so the adapter ignores it there.
- A permission request of a child tool call is addressed to the child id, so
  it shows on the child; while it is open the child is `requires_action`.
- State: `running` from the announcement, `requires_action` while waiting,
  then `idle` with `end_turn`, `error`, or `cancelled` (a cancelled parent
  turn stops its children), plain `idle` for an unexplained end, or `unknown`.
  A nested Agent call is announced on its launching child's stream.
- Children announced before a `session/load` are re-announced in its replay;
  an agent resumed by SendMessage after a restart is re-announced with its
  ancestors from the session history.

## Model: a child is a real session

Each child is an ordinary Tandem session with its own id (`<parent id>-<agentId>`,
deduplicated like any spawn name), store row, event log, status, pending
approvals, and read marker. Subscribe, replay, and transcripts work unchanged.
It inherits the parent's agent, harness, profile, and workspace (the parent's
cwd: Tandem ignores an announced `cwd`). Status follows the announced state:
`running` → `working`, `requires_action` → `blocked`, `idle`/`unknown` →
`idle`; the idle `stopReason` (including `error`) is kept on the summary.

A child has no process. Its adapter (`registry.subagentAdapter`) is fed by the
router; `Prompt`, `Steer`, `ValidatePrompt`, and `Interrupt` return "not
supported yet" errors (a prompt is rejected before anything is recorded),
capabilities are transcript-only, and `RespondPermission` forwards to the
parent session, whose ACP connection holds the pending request. Children are
left out of the messaging directory, never hibernate, cannot hand off to a CLI,
restart a harness, or be forked.

## Routing

`acpadapter.Adapter` demuxes every `session/update` and
`session/request_permission` by ACP session id:

| session id | goes to |
|---|---|
| the adapter's own session (or the session a load in flight adopts, or any id before `session/new` answers) | the session, as before |
| the active `/btw` fork | `aside_event` wrappers, as before |
| a child announced on this connection | that child's Tandem session |
| anything else | dropped with an `slog.Warn` (an unknown permission request is answered `cancelled`) |

Child mode/config updates are ignored (they are not the parent's state), and a
child's tool calls are not cancelled by interrupting the parent's turn. The
`_meta` parent tool id nests events only on the main stream.

A `session_message` addressed to a child on its own stream is that child's
`user_message`. Any other message a stream's session sent or received becomes
a `session_message` event `{ direction: "out" | "in", peer, text, messageId? }`
in that session, `peer` being the other session's ACP id: the parent's view of
a Claude delegation and reply, a child's hand-back report, omp agent messaging.

A `tool_call`/`tool_call_update` carries `subagents: [<child ACP id>…]` for
each announced child it references: RFD `session` content blocks, and omp
task `rawOutput.details` agent ids as `<root ACP id>/<id>`.

`subagent_update` goes to `agentadapter.SubagentRouter`, passed to the adapter
as `StartRequest.Subagents`. The registry creates a router per adapter launch,
but its state is registry-level and keyed by the child's ACP id, so it outlives
any one adapter instance (`SwapAdapter` on hand-off, restart, or wake). On first
sight of an id the registry hosts a session; a known id (live, or a closed row)
reuses its session and log, so one ACP child never gets two sessions. When a
connection ends, children it announced that are not idle go idle with stop
reason `cancelled`. A parent with a running or waiting child is not hibernated.

## Persistence and restore

The parent link lives in the session's spec JSON:

```json
"subagent": {
  "parentId": "feynman-804",
  "externalId": "01a2…/Alpha",
  "title": "Alpha",
  "description": "…",
  "stopReason": "end_turn"
}
```

The row's `externalSessionId` is the child ACP id. `Spec.Subagent` set means
"subagent session" everywhere:

- **Restore** brings a child back idle, without launching anything, attached to
  its restored parent; its transcript replays from the store. A child whose
  parent row is closed is closed instead.
- **Resume** never lists a child: the catalog skips child rows, history-search
  hits in a child resolve to its root session (labelled with the child's
  title), and resuming a child id resumes its root. Resuming a closed parent
  reopens its subagent tree.
- **Close** of a parent closes its children (deepest first) after any worktree
  teardown succeeded; children never tear down the worktree and do not count as
  its cohabitants. Closing a child directly is an error.

## History

Imported transcripts carry subagents too (docs/history-importers.md,
"Subagent transcripts"): the omp importer indexes
`<session>/<agentId>.jsonl` as a child of its root session with the live child
id `<root id>/<agentId>` (grandchildren `<root id>/<parent>.<child>`, parented
to `<root id>/<parent>`), the Claude importer indexes
`<session>/subagents/agent-<id>.jsonl` as `<session id>/<id>`. The link is the
history row's `parentExternalId`; such rows are part of their root's catalog
entry exactly like Tandem child rows.

Resuming an imported session from history (`registry.resumeHistory`) starts
the root as usual, then materialises its indexed subagent tree under it
(`registry/history_subagents.go`), parents first: each child becomes an
ordinary idle subagent session, created through the same path as a live
announcement, titled by the transcript's title and described by
`sourceMeta.description`. Its event log is filled from the index: user text
as `user_message`, assistant text as `message_chunk`s (consecutive messages
joined by a blank line), tool output as a completed `tool_call` titled "Tool
output". The index holds normalized text only, so images and model/custom
records are not shown, and tool inputs appear only as far as the importer
folded them into message text. Its external id is the history id, so when
omp later re-announces the same child (e.g. reviving a persisted subagent) the
router reuses the materialised session instead of creating a second one.
Nothing is materialised when the session already has subagents or a child's
id is already hosted. A later resume of the Tandem row reopens the materialised
children like any other subagent tree.

## Wire to the UI

Session summaries (`agents` / `list_agents`) of a child carry:

```json
"parentId": "feynman-804",
"subagent": {
  "externalId": "01a2…/Alpha",
  "title": "Alpha",
  "description": "…",
  "state": "running",
  "stopReason": "end_turn",
  "canPrompt": false
}
```

`state` is the last announced RFD state (`running`, `requires_action`,
`idle`, `unknown`). Children have no rail rank of their own; the UI nests them
under `parentId`.
The registry's `OnSubagentsChanged` hook broadcasts `agents` when a child is
created, reopened, or changes title or state. `close_agent` on a parent also
sends `agent_closed` for each child. Federation namespaces `parentId` exactly
like `id` (`fed~<host>~<id>`).

### Transcript links

The transcript resolves an ACP id to a session by `subagent.externalId` on the
same host, falling back (from inside a tree) to the tree's root, whose ACP id
summaries do not carry. A `session_message` card names its peer and opens
that session; a tool card with `subagents` shows an "Open <title>" button per
known child (omp's `task` call, Claude's shown launch/SendMessage/TaskStop
calls). Old logs with `parentId`-nested Claude output still render nested
under their Task call.

## Release 2

- Prompt a child: route `session/prompt` to child ids once agents accept it,
  and flip `canPrompt`. Neither does today: claude-agent-acp answers any
  request naming an announced child except `session/cancel` with `-32602`.
- Interrupt a child on its own. claude-agent-acp grants it: children are
  announced with `capabilities: { cancel: {} }`, and `session/cancel` on a
  child id stops that task (`query.stopTask`) without cancelling the parent.
  omp has no individual cancel yet.
- Close a child individually.
- Honor an announced child `cwd` (Claude's `isolation: "worktree"` agents).
