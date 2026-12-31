# ACP notes — pinned facts

Reference for wiring the [`AcpAdapter`](../internal/acpadapter/adapter.go). Pinned against:

- **`@agentclientprotocol/sdk` 1.4.0** (protocol version **`1`**) — the schema is at
  `node_modules/@agentclientprotocol/sdk/schema/schema.json`.
- **`@agentclientprotocol/claude-agent-acp` 0.70.0** — the real Claude agent used for the
  Claude ACP bridge. Bin: `claude-agent-acp` → `dist/index.js`.

> Note: this is **not** `@zed-industries/claude-code-acp` (a different, older adapter on
> SDK 0.14). The `@agentclientprotocol/*` packages are the ones to target.

## Wire transport

- **JSON-RPC 2.0** over the agent subprocess's **stdio**.
- **Framing: newline-delimited JSON** — each message is `JSON.stringify(msg) + "\n"`, and
  the reader splits on `\n`. (Confirmed in the SDK's `stream.js`. There is a separate HTTP
  adapter that uses `Content-Length`, but stdio agents use ndjson.)

## Handshake

1. Client → `initialize` `{ protocolVersion: 1, clientCapabilities: { fs: { readTextFile,
   writeTextFile }, terminal } }`. Agent → `{ protocolVersion, agentCapabilities:
   { loadSession, promptCapabilities, mcpCapabilities, … }, authMethods }`.
2. Client → `session/new` `{ cwd, mcpServers: [], additionalDirectories? }` → `{ sessionId }`.
   (`session/load` resumes, gated by `agentCapabilities.loadSession`.)
3. Client → `session/prompt` `{ sessionId, prompt: ContentBlock[] }` → `{ stopReason }`.

As of **Phase 3** we advertise **`fs: { readTextFile: true, writeTextFile: true }, terminal:
true`** and service `fs/*` + `terminal/*` ourselves (WorkspaceFs + TerminalHost). `terminal`
is a **plain boolean** in `ClientCapabilities` (not an object) — "the Client supports all
`terminal/*` methods". See the fs/terminal sections below for the pinned request/response
shapes.

An agent's `acp.fs` block in `config.yml` can withhold either fs capability
(`readTextFile: false` / `writeTextFile: false`). The shipped omp entry withholds
`readTextFile`. omp's `read` uses `fs/read_text_file` when it is offered, so every
read outside the workspace raised Tandem's approval, while omp's grep and bash read the
same files directly. Writes stay routed, so omp `write`/`edit` outside the
workspace still ask for approval, except writes below `/tmp`, which never ask. Those go
through an `os.Root` on `/tmp`, so a symlink under `/tmp` that points elsewhere falls
back to the approval.

The outside-workspace approval offers Allow once, Allow for this directory and Allow all
(both kept for the session while the daemon runs), and Deny. A paddler's session also gets
"Always allow for paddler <slug> under" with a picker of the file's directory and its
ancestors, excluding `/`. That grant is stored per paddler (`paddler_file_grants`), covers
reads and writes below the directory in every current and future session of the paddler,
follows renames, is removed when the paddler is deleted, and is listed and revoked under
File access in the paddler's details. These options carry `group` and come after Deny.

> **Historical real-agent note:** `@agentclientprotocol/claude-agent-acp` 0.59.0 issued **no**
> `fs/*` or `terminal/*` client requests at all — its dist contains no `terminal/create` or
> `fs/read_text_file` call sites; it does its own file I/O and runs shell commands with an
> internal tool. It *accepts* our advertised fs/terminal capabilities (initialize succeeds,
> turns complete, output is correct) but never delegates to the client. So the fs/terminal
> servicing path is exercised end-to-end by the **mock agent** (`derisk:services`), while
> `acp:live` only proves the capability handshake holds against the real agent.

## Client methods we service (fs + terminals) — Phase 3

The daemon is a real ACP **client**: the agent sends these as JSON-RPC **requests** and we
answer. All carry `sessionId`. Pinned against the SDK schema
(`x-side: client`); shapes below are exactly what `AcpAdapter.serviceRequest` speaks.

### fs

| method | request | response |
|---|---|---|
| `fs/read_text_file` | `{ sessionId, path, line?, limit? }` — `path` **absolute**; `line` 1-based start, `limit` max lines (both optional, nullable) | `{ content: string }` |
| `fs/write_text_file` | `{ sessionId, path, content }` — `path` **absolute** | `{}` (empty; `_meta?` only) |

Both are the **sandbox choke point**: `WorkspaceFs` resolves the path against the agent's
workspace cwd and catches any escape (`../` or symlink) before touching disk. An escaping
request is held while Tandem raises an approval in the session: **Allow once**, **Allow
for this directory** (the file's parent directory tree), **Allow all**, or **Deny**.
Directory and all grants last for the Tandem session until the daemon restarts (they
survive agent relaunches). A denial answers JSON-RPC **`-32602`** (invalid params); an
interrupt abandons the approval.

### terminals

| method | request | response |
|---|---|---|
| `terminal/create` | `{ sessionId, command, args?, env?: {name,value}[], cwd?, outputByteLimit? }` | `{ terminalId }` |
| `terminal/output` | `{ sessionId, terminalId }` | `{ output, truncated, exitStatus: {exitCode,signal}\|null }` |
| `terminal/wait_for_exit` | `{ sessionId, terminalId }` | `{ exitCode: number\|null, signal: string\|null }` |
| `terminal/kill` | `{ sessionId, terminalId }` | `{}` |
| `terminal/release` | `{ sessionId, terminalId }` | `{}` |

**Shape gotchas (pinned, differ subtly):**

- `terminal/output` nests exit under **`exitStatus`** (a `TerminalExitStatus` object, `null`
  while running); `terminal/wait_for_exit` returns **flat** `exitCode`/`signal`. Don't
  conflate them.
- `outputByteLimit` truncates **from the beginning** at a **UTF-8 char boundary**, and the
  agent cannot re-fetch what was dropped (`truncated: true`). The daemon keeps a **separate,
  larger scrollback** independent of this limit (docs/architecture.md caveat), so our
  reconnect/UI view is richer than the agent's.
- The kill schema type is **`KillTerminalRequest`/`KillTerminalResponse`** (method
  `terminal/kill`) — not `KillTerminalCommand*`.
- `terminal/release` frees the **process** but the daemon **keeps the buffer**, so output
  stays retrievable after release (native reconnect re-capture).

## session/update notifications (the transcript stream)

`{ sessionId, update: <SessionUpdate> }`. **Each variant FLATTENS its payload next to the
`sessionUpdate` discriminator** (the schema uses `allOf: [$ref: <Type>]`), so fields sit
directly on the `update` object — they are *not* nested under a `toolCall`/`plan` key.

| `sessionUpdate` | flattened type | key fields |
|---|---|---|
| `agent_message_chunk` | ContentChunk | `content` (ContentBlock), `messageId?` |
| `agent_thought_chunk` | ContentChunk | `content` |
| `user_message_chunk` | ContentChunk | `content` |
| `tool_call` | ToolCall | `toolCallId`, `title`, `kind?`, `status?`, `content?`, `locations?` |
| `tool_call_update` | ToolCallUpdate | `toolCallId` (only required), any of the above |
| `plan` | Plan | `entries: PlanEntry[]` |
| `plan_update` / `plan_removed` | (1.2.x) | incremental plan changes |
| `usage_update` | UsageUpdate | `used`, `size`, `cost?`; omp adds `_meta.omp.usingSubscription` |
| `compaction_update` | CompactionUpdate (unstable) | `compactionId`, `status`, `summary?`, `error?`, `_meta.contextCompaction?` |
| `compaction_summary_chunk` | CompactionSummaryChunk (unstable) | `compactionId`, `content` |
| `subagent_update` | SubagentUpdate (unstable) | `sessionId` (the child), `title?`, `description?`, `state?`, `capabilities?`, `cwd?` |
| `session_message` | SessionMessage (unstable) | `messageId`, `senderSessionId?`, `recipientSessionId?`, `content`, `senderMessageId?`/`recipientMessageId?` |
| `current_mode_update`, `available_commands_update`, `config_option_update`, `session_info_update` | — | ignored for now |

- **ContentBlock (text):** `{ type: "text", text }` (other types: image, audio,
  resource_link, resource).
- **ToolCallStatus:** `pending | in_progress | completed | failed`.
- **PlanEntry:** `{ content, priority, status }` — `priority ∈ high|medium|low`,
  `status ∈ pending|in_progress|completed` (all three required).

### Normalized mapping (in `AcpAdapter`)

| ACP | Tandem `AgentEvent` |
|---|---|
| ToolCallStatus `in_progress / completed / failed / pending` | `running / done / error / pending` |
| PlanEntryStatus `completed` | plan entry `done` (others pass through) |
| `compaction_update` | `compaction` upsert; status `in_progress / completed / failed / cancelled` → `running / done / error / cancelled`; `summary` blocks flattened to text |
| `compaction_summary_chunk` | `compaction_summary_chunk` (text appended to that compaction's summary) |
| `subagent_update` | creates/updates a subagent session (no event in the parent; see below); `state` `running / requires_action / idle / unknown` → child status `working / blocked / idle / idle` |
| `subagent_update` with `_meta.omp.spawnPrompt` (Tandem omp fork) | also a `spawn_prompt` `{ text }` on the child's stream |
| `session_message` to a subagent, on its own stream | that child's `user_message` (the delegation its run opens with) |
| any other `session_message` the stream's session sent or received | `session_message` `{ direction: out / in, peer: <other ACP session id>, text, messageId? }` |
| tool call `content` `{ type: "session", sessionId }` (RFD reference), or omp task `rawOutput.details.results/progress[].id` | `subagents: [<child ACP id>…]` on the `tool_call`/`tool_call_update`, announced children only |
| tool call `_meta.intent` (string; omp with intent tracing, `PI_INTENT_TRACING=1`) | `intent` (trimmed) on the `tool_call`/`tool_call_update`; the transcript shows it as the card's description line like Claude's Bash `rawInput.description` |

### Context compaction

Tandem advertises `clientCapabilities.session.compaction: {}`. Bridges that
support it (claude-agent-acp ≥0.79, codex-acp) then report compaction through
`compaction_update` instead of a synthetic "Compact conversation" `tool_call`
(`kind: "think"`, `_meta.claudeCode.toolName: "compact"`), which is their
fallback for clients without the capability and never carries the summary.
`summary`, `error`, and `_meta` are patches: absent leaves the value unchanged,
`null` clears it.

### Subagent sessions

Tandem advertises `clientCapabilities.subagents: {}` (unstable Subagent
Sessions RFD; omp ≥ the #15043 carry). Each child is announced by a
`subagent_update` on its immediate parent's stream and then streams its own
updates under the child `sessionId`. The adapter demuxes every
`session/update` and `session/request_permission` by session id: its own
session, the `/btw` fork, a known child (routed to that child's Tandem
session), or unknown (logged and dropped; an unknown permission request is
answered `cancelled`). See `docs/subagents.md`.

claude-agent-acp (0.114.0 installed) implements the same RFD whenever the
client advertises `subagents`, so Claude's Agent/Task subagents arrive as
children too (id = the Claude agent id). Its routed child updates keep
`_meta.claudeCode.parentToolUseId`, which then names the child's own launch;
the adapter applies `acp.meta.parentToolCallIdPath` only on the main stream.
The legacy in-transcript nesting by that id remains for runs without the
RFD and for old event logs.

The Tandem omp fork takes `session/prompt` and `session/cancel` with a child
id when the child's `subagent_update._meta.omp.canPrompt` or `canCancel`
permits it. Claude only advertises RFD `capabilities.cancel` on children.
Child prompt responses and updates belong to that child, independently of
any root turn. These capabilities expire when the connection ends.

With `initialize._meta.omp.subagentSendToParent`, Tandem can call
`_omp/subagent/send_to_parent {sessionId: <child>, text?}`. An idle root
treats this as a client turn: it streams normally and returns
`{delivery: "turn", stopReason}` when it ends, and can be cancelled with
`session/cancel` on the root. Otherwise omp reports `"injected"`, `"woken"`,
or `"revived"` as the delivery. See [`subagents.md`](subagents.md).

## Permissions

- Agent → **request** `session/request_permission` `{ sessionId, toolCall: ToolCallUpdate,
  options: PermissionOption[] }`. `PermissionOption = { optionId, name, kind }`,
  `kind ∈ allow_once | allow_always | reject_once | reject_always`.
- Client → **response** `{ outcome: { outcome: "selected", optionId } }` or
  `{ outcome: { outcome: "cancelled" } }`.

This maps 1:1 to Tandem's `permission_request` event → approvals queue → `respondPermission`.

## Elicitation (forms)

Tandem advertises `clientCapabilities.elicitation: {form: {}}` to every agent. Without it
agents answer an MCP server's `elicitation/create` themselves, and omp also drops its own
`ask` tool and plan approvals.

- Agent → **request** `elicitation/create` `{ sessionId, toolCallId?, mode: "form", message,
  requestedSchema }`. The schema is one flat object: text, number, integer, boolean, single
  choice (`enum`, `oneOf`) and list of choices (`items.enum`, `items.anyOf`).
- Client → **response** `{ action: "accept", content }`, `{ action: "decline" }` or
  `{ action: "cancel" }`. An unreadable schema or `mode: "url"` gets error `-32602`.
- Agent → **notification** `$/cancel_request` `{ requestId }` withdraws a form or a permission
  request (the server timed out, or the turn ended). Tandem closes the card and answers
  `-32800`.

What each harness sends about the asker (`internal/acpadapter/elicitation.go`):

| Harness | Asker |
|---|---|
| Claude, Codex | The `toolCallId` names the MCP tool call, when it is present; otherwise Tandem infers the server from the only MCP call running. Their own questions carry the id of a tool call that is not an MCP one. |
| Codex | A form without fields arrives as `session/request_permission`. |
| omp | Extension and server prompts start with `NAME asks:`, which Tandem moves out of the message. |

## Cancellation

`session/cancel` is a **notification** `{ sessionId }` (no id). The agent halts and answers
the outstanding `session/prompt` with `stopReason: "cancelled"`; the client must resolve any
pending permission requests as `cancelled` and mark unfinished tool calls cancelled.

## Context-isolated asides (`session/fork`, unstable)

Agents advertise the draft method with `agentCapabilities.sessionCapabilities.fork: {}`.
Tandem uses it for `/btw`: call `session/fork` with the parent `sessionId`, `cwd`, and MCP
servers; send one `session/prompt` to the returned session; then best-effort `session/close`.
Fork updates are persisted as `aside_event` wrappers in the parent Tandem event log, but are
never sent back through the parent's ACP session, so the question and answer do not enter
future parent turns. Claude ACP 0.70.0 and Codex ACP 1.8.0 advertise the capability; the UI
hides `/btw` for agents that do not.

## Session forks at a message (`fork_session`)

Tandem's Fork / Edit actions also use `session/fork`, but in a **new** adapter process: it calls
`session/fork` for the source's external session id, then `session/load`s the fork with replay
suppressed (the daemon seeds the fork's event log from the source's own log instead). To cut
history, the request carries the AIR fork-point extension that Claude ACP ≥0.84 and Codex ACP
≥2.0 honor:

```json
{ "_meta": { "jetbrains": { "air": { "fork": { "version": 1, "messageId": "<agent messageId>" } } } } }
```

The fork keeps everything through that agent message (Claude: SDK `forkSession` `upToMessageId`;
Codex: `thread/fork` `lastTurnId` of the containing turn). Both bridges resolve it from disk, so
the source session need not be live. Tandem persists each chunk's ACP `messageId` on
`message_chunk`/`thought_chunk` events for this. Forks never touch the workspace filesystem.

## stopReason values

`end_turn | max_tokens | max_turn_requests | refusal | cancelled`.

## Account quota (draft)

ACP's [Quotas and Limits RFD](https://agentclientprotocol.com/rfds/quotas-and-limits) is an
unstable draft. An agent advertises `agentCapabilities.quota: {}`, answers `quota/status`
without a session, and may push `quota/status_update` (Tandem ignores the push).

- Tandem asks up to three running sessions, then starts an agent process for the read,
  and reuses an answer for a minute. Scripts and sessions get it from `quota_status`
  on `tandem-control`.
  Use `quota_status {paddler: "<slug>"}` for the harness and effective model of a
  paddler's fresh session launch; the returned pools still describe the agent's
  accounts, not a model-specific limit.
- Pools and meters are passed on as sent. A missing value is unknown, never zero, and pool IDs
  are each agent's own.
- claude-agent-acp 0.120.1 returns no pools until a session is live. codex-acp 2.18.0 and
  Tandem's omp fork answer without one. omp uses one pool per account, `<provider>:<hash>`.
- `-32003` (Quota exceeded) is not handled specially yet; `rate_limit.go` still reads the
  limit message.
