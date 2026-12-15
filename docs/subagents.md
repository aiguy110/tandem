# Subagent sessions

An agent's subagents (omp `task` workers and Claude Agent/Task subagents)
appear in Tandem as real sessions nested under the session that spawned them.
Where the running agent supports it, you can message or stop a child and
send its reply to its parent.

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

Tandem ignores an announced `cwd`. Interaction depends on live capabilities,
not on whether a child transcript is available.

### omp

Child ids are `<root protocol id>/<agentId>`, titled by the agent id. The
parent keeps its `task` tool call; that call's `rawOutput.details`
(`progress[]` while running, `results[]` when done) lists each worker's agent
`id`, from which the adapter derives the child ids it links to (below).

Interactive child prompts, steering and handoff require the Tandem omp fork
with interactive subagent support. If you already track the fork, run
`tandem acp sync omp` to build and pin its published branch tip. If you do not,
see [`config.yml.example`](../config.yml.example) for setting up `acpForks`.
The new pin applies to new harness processes, not to those already running.

The Tandem omp fork advertises `canPrompt` and `canCancel` in
`subagent_update._meta.omp`. `session/prompt` with the child's id steers a
running child or revives an idle one for a new turn. Its result stays in the
child transcript. The parent gets a hidden context note, not a new turn.
When omp replays such notes on `session/load`, they arrive as
`user_message_chunk`, which Tandem does not record.

`session/cancel` on the child stops its run, not its parent's. If omp can no
longer revive a child, Tandem reports the failure on the child's transcript
and disables prompting until omp re-advertises it.

The fork also sends a child's per-spawn system prompt block once, as
`subagent_update._meta.omp.spawnPrompt`: its role and the parent `task`
call's shared `context`, plan and completion rules, which the child's
assignment message does not include. Tandem records it as a `spawn_prompt`
event `{ text }` on the child's transcript, which shows the latest one as a
collapsed "Spawn context" card at the top. Children spawned before the fork
sent it have no card.

The connection advertises explicit handoff via
`initialize._meta.omp.subagentSendToParent`. Sending a child's reply (or
your own text) to its parent adds an incoming message to the parent's
conversation. It starts a turn if the root is idle; if the parent is
already busy, it takes the message in its current turn. A subagent parent
can also be woken or revived.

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
- A child announcing `capabilities: { cancel: {} }` can be stopped
  individually. Claude does not accept direct prompts to children or the
  send-to-parent command.

## Model: a child is a real session

Each child is an ordinary Tandem session with its own id (`<parent id>-<agentId>`,
deduplicated like any spawn name), store row, event log, status, pending
approvals, and read marker. Subscribe, replay, and transcripts work unchanged.
It inherits the parent's agent, harness, profile, and workspace (the parent's
cwd: Tandem ignores an announced `cwd`). Status follows the announced state:
`running` → `working`, `requires_action` → `blocked`, `idle`/`unknown` →
`idle`; the idle `stopReason` (including `error`) is kept on the summary.

A child shares the ACP connection that announced it. Its prompts and
permission responses travel over that connection, but are addressed to the
child. User prompts are recorded in the child's transcript like ordinary
prompts. The child can work alongside its parent's own turn. Children aren't
listed in the messaging directory, cannot hand off to a CLI, restart their
own harness, or be forked.

## Routing

`acpadapter.Adapter` demuxes every `session/update` and
`session/request_permission` by ACP session id:

| session id | goes to |
|---|---|
| the adapter's own session (or the session a load in flight adopts, or any id before `session/new` answers) | the session, as before |
| the active `/btw` fork | `aside_event` wrappers, as before |
| a child announced on this connection | that child's Tandem session |
| anything else | dropped with an `slog.Warn` (an unknown permission request is answered `cancelled`) |

Child mode/config updates are ignored (they are not the parent's state).
Interrupting the parent does not cancel a separately prompted child turn.
The `_meta` parent tool id nests events only on the main stream.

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
connection ends, its child capabilities are cleared. Children still working
go idle with stop reason `cancelled`. A parent with a running or waiting
child (including a turn in flight) does not hibernate. A parent with only
idle children may hibernate; omp cannot address those children from a new
process, so their existing transcripts remain readable but not interactive.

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
  its restored parent; its transcript replays from the store. Its capabilities
  are false until a live agent announces them again. A child whose parent
  row is closed is closed instead.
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
  "canPrompt": true,
  "canCancel": true,
  "canSendToParent": true
}
```

`state` is the last announced RFD state (`running`, `requires_action`,
`idle`, `unknown`). Children have no rail rank of their own; the UI nests them
under `parentId`.
The registry's `OnSubagentsChanged` hook broadcasts `agents` when a child is
created, reopened, or changes title, state, or capabilities. `close_agent` on
a parent also sends `agent_closed` for each child. Federation namespaces
`parentId` exactly like `id` (`fed~<host>~<id>`). See
[`ws-protocol.md`](ws-protocol.md) for the send-to-parent command.

### Transcript links

The transcript resolves an ACP id to a session by `subagent.externalId` on the
same host, falling back (from inside a tree) to the tree's root, whose ACP id
summaries do not carry. A `session_message` card names its peer and opens
that session; a tool card with `subagents` shows an "Open <title>" button per
known child (omp's `task` call, Claude's shown launch/SendMessage/TaskStop
calls). Old logs with `parentId`-nested Claude output still render nested
under their Task call.

## Not supported

- Close a child individually.
- Honor an announced child `cwd` (Claude's `isolation: "worktree"` agents).
