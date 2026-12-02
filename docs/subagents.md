# Subagent sessions

An agent's subagents (omp `task` workers today) appear in Tandem as real
sessions nested under the session that spawned them. Release 1 shows them
read-only; Release 2 adds prompting and cancelling them.

This is Tandem's client side of the unstable ACP **Subagent Sessions** RFD
(agentclientprotocol/agent-client-protocol#1992, omp PR #15043). Claude's
`_meta` parent tool ids (`acp.meta.parentToolCallIdPath`) are a different,
older mechanism: they group subagent output inside the parent transcript and
are unchanged.

## Wire protocol

Tandem advertises `clientCapabilities.subagents: {}` at `initialize` whenever
the adapter can host children (every daemon-launched ACP session; omp checks
`subagents != null`). The agent then:

- announces each child on its **immediate parent's** stream:
  `session/update { sessionId: <parent>, update: { sessionUpdate: "subagent_update",
  sessionId: <child>, title?, description?, state? } }`, where `state` is
  `{ state: "running" }` or `{ state: "idle", stopReason: "end_turn" | "error" |
  "cancelled" }`. Fields are patches: absent means unchanged. omp child ids are
  `<root protocol id>/<agentId>`; a grandchild is announced on its parent
  child's stream.
- streams the child's own `session/update`s (`agent_message_chunk`,
  `tool_call`, …) with the outer `sessionId` set to the child id. omp opens each
  child run with a `session_message` from the parent to the child carrying the
  delegated work; Tandem records it as the child's `user_message`.
- re-announces live children (title/description, then state) on
  `session/load`/`session/resume` of the parent within the same process. A new
  process (daemon restart, idle hibernation, hand-off) knows no children.

omp rejects `session/prompt` and `session/cancel` for child ids, which is why
Release 1 is read-only.

## Model: a child is a real session

Each child is an ordinary Tandem session with its own id (`<parent id>-<agentId>`,
deduplicated like any spawn name), store row, event log, status, pending
approvals, and read marker. Subscribe, replay, and transcripts work unchanged.
It inherits the parent's agent, harness, profile, and workspace (the parent's
cwd: ACP does not report a child's own cwd). Status follows the announced state:
`running` → `working`, `idle` → `idle`; the idle `stopReason` (including
`error`) is kept on the summary.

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
child's tool calls are not cancelled by interrupting the parent's turn.

`subagent_update` goes to `agentadapter.SubagentRouter`, passed to the adapter
as `StartRequest.Subagents`. The registry creates a router per adapter launch,
but its state is registry-level and keyed by the child's ACP id, so it outlives
any one adapter instance (`SwapAdapter` on hand-off, restart, or wake). On first
sight of an id the registry hosts a session; a known id (live, or a closed row)
reuses its session and log, so one ACP child never gets two sessions. When a
connection ends, children it announced that are still running go idle with
stop reason `cancelled`. A parent with a running child is not hibernated.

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
  hits in a child resolve to its root session, and resuming a child id resumes
  its root. Resuming a closed parent reopens its subagent tree.
- **Close** of a parent closes its children (deepest first) after any worktree
  teardown succeeded; children never tear down the worktree and do not count as
  its cohabitants. Closing a child directly is an error.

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

Children have no rail rank of their own; the UI nests them under `parentId`.
The registry's `OnSubagentsChanged` hook broadcasts `agents` when a child is
created, reopened, or changes title or state. `close_agent` on a parent also
sends `agent_closed` for each child. Federation namespaces `parentId` exactly
like `id` (`fed~<host>~<id>`).

## Release 2

- Prompt a child: route `session/prompt` and `session/cancel` to child ids once
  omp accepts them, and flip `canPrompt`.
- Interrupt a child on its own, with omp's individual-cancel semantics.
- Close a child individually.
