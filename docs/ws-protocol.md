# Browser ↔ Daemon WebSocket protocol

Multiplexed by `sessionId` + channel, with a **monotonic `seq` per session** so reconnect can
replay. JSON envelopes; terminal bytes and browser JPEGs are base64-encoded. The browser
speaks Tandem's **normalized shapes** (see [`agent-adapter.md`](agent-adapter.md)) — the
daemon has already translated ACP away, so the UI is adapter-agnostic.

`sessionId` is Tandem's dock-session identity. `externalSessionId` is the
upstream harness session used for resume. During the rolling rename, the daemon
accepts `agentId` as an input alias and emits it alongside `sessionId` for
older browser and federation peers.

## Auth handshake (D15)

The daemon serves HTTP **and** WS on one port (default `127.0.0.1:7717`). A WS connection
**must present the bearer token as a query param**: `ws://<host>/?token=<token>`. This is the
chosen mechanism (over a first-message `auth` frame) so the gate runs before any protocol
state exists. An unauthenticated or wrong-token socket is **accepted then immediately closed
with code `4401`** (so the client sees a clean, distinguishable close rather than a raw
transport error). The token is generated on first run into `$TANDEM_HOME/token` (mode
`0600`); the daemon prints a bootstrap URL `http://<host>:<port>/#t=<token>` whose fragment
the UI reads once and stores. The native daemon serves its embedded UI by default;
`TANDEM_UI_DIR` optionally overrides those assets for frontend development. A build made
with the `tandem_dev` tag has no embedded assets and shows a placeholder without an override.

### Connection recovery and backpressure

`{ "t": "ping", "corrId": "<id>" }` receives a matching `pong` on a priority
queue. This is the browser's wake probe; session listings and Git checks are
not liveness probes. A replaced browser socket's callbacks cannot mutate the
replacement connection, and offline pointer/keyboard input is discarded.

`{ "t": "client_diag", "diag": { "kind": "slow_command" | "slow_rtt" | "link_recovered" | "slow_action" | "long_task" | "document_scrolled", ... } }`
is a fire-and-forget latency report: the browser sends it when a command's first
reply, a ping round trip, a user action (e.g. session delete), or the main thread
was slow. `document_scrolled` reports that the browser had scrolled the whole page
(e.g. above a closed mobile keyboard) and the UI reset it; `detail` carries the trigger,
offset, and viewport sizes. The daemon only logs it (`client reported connection diagnostic`) with
the connection ID, so it can be read beside the daemon's own `websocket slow command`
line for the same moment; there is no reply. The daemon also logs the remote address,
forwarded/Tailscale-serve headers, and user agent once per connection
(`websocket connected`), and logs receipt of spawn, close, close-preview, spawn-options,
fork, and resume commands (`websocket command received`) with `client_sent_skew_ms`:
receipt time minus the browser's `clientTs` send stamp. That figure includes any clock
offset between browser and daemon, so compare it to other commands on the same
connection rather than reading it as absolute latency.

A subscription may opt into `pagedReplay: true`. Snapshot replies then use
`snapshot_start`, one or more `snapshot_chunk` envelopes, and `snapshot_end`.
Each envelope carries `sessionId` and `replayId`; chunks carry a `data` string
containing a consecutive fragment of the original snapshot JSON. Fragments
are at most 128 KiB, split at UTF-8 boundaries. The client assembles and applies
the snapshot only at `snapshot_end`, using the envelope's routed `sessionId`
when federation has rewritten it. Peers omitting the option retain the single
`snapshot` response. Replay waits above a 4 MiB outbound backlog instead of
disconnecting merely because replay filled the message queue. Snapshot replay
retains only the latest command catalog, configuration, and capability state;
durable history and incremental replay remain intact.

Replay (snapshots, replayed events, and the subscribe `ack`) travels on its own
lowest-priority lane, so command replies and live events for other sessions
are not queued behind bulk history on a slow link. A subscription's live events
stay on the replay lane until its replay has been written, so they never
overtake the snapshot they follow.

A subscribe carrying `transcriptTail: N` (N > 0) asks for a light snapshot when
the reply is a snapshot: every request event (permission, takeover, secret,
browser-instance request/resolution), the latest event of each other kind, and
the newest N events. If anything was dropped the snapshot carries
`partial: true`.

A subscribe carrying `stateSnapshot: true` asks for a state-only snapshot
instead: every request event and the latest event of each state kind (status,
usage, control mode, prompt/aside/steering capabilities, audio, browser
instances and grants), with no transcript content and no `session_config` or
`available_commands`. It overrides `transcriptTail`, which a client sends
alongside as the fallback for hosts that predate `stateSnapshot`. The UI
subscribes background sessions this way and replaces a partial transcript
with a full `sinceSeq: 0` subscribe when the session is focused (or a view
such as the hand-off preview needs it). Incremental (`sinceSeq` delta) replay
is unaffected, and live events flow on every subscription.

The daemon negotiates permessage-deflate (`EnableCompression`); browsers
offer it by default.

Subscription recovery and ordered browser input/control run separately from
the connection reader. Adjacent uncorrelated mouse movements may coalesce;
button/key events and grab/release retain their order. Chromium writes and lock
contention are bounded, and returning control drains held commands without
holding the browser state mutex across network writes. Failed drains close the
affected proxy streams and leave control with the user. The frontend socket
closes before browser cleanup, so cleanup cannot prevent reconnect recovery.

Screencast frames retain only the latest unsent image and yield to control
traffic. Frame pacing slows when socket writes are expensive. A socket write
has a five-second deadline plus one second per 128 KiB of message, so large
messages on slow links (e.g. a tailnet) are not mistaken for a dead peer.

Acks are connection-scoped. A `spawn_agent` written to a socket that closes
before its `ack` arrives is failed in the UI ("connection lost before the
daemon confirmed this spawn") rather than left pending; it is not resent,
because the daemon may already have created the session. A spawn queued in
the offline outbox is flushed on reconnect and stays pending.

`list_host_metrics` accepts an optional `maxPoints`; the daemon then returns at
most that many evenly strided samples (always including the newest). The
utilization modal fetches a downsampled 24h history once and then polls only
for samples newer than the last one it holds.

Each `host_metrics` sample retains `diskUsed` and `diskTotal` for the Tandem
data directory's filesystem (zero when unavailable). The optional
`disks: [{id, used, total}]` array reports bytes for `/` (`id: "root"`) and the
daemon user's home directory (`id: "home"`). A shared filesystem is reported
once, as `root`. Unavailable filesystems are omitted. Older samples and hosts
only have the legacy fields; those values are not attributed to `/` or home.

`list_artifacts` (`hostId?`, `query?`, `limit?`) answers
`{t: "artifacts", artifacts: [{sessionId, sessionName, artifact}]}`: the latest
revision of every artifact on the host, newest first; `sessionId` is the
session that published that revision. `list_artifact_revisions`
(`artifactId`, `hostId?`) answers `{t: "artifact_revisions", artifactId,
revisions}` newest first. `get_artifact_revision` (`artifactId`, `revision`)
returns `{data}` base64 and exists for a parent fetching a federated host's
revision. Session IDs in these replies are local to the answering host; the UI
namespaces them (`fed~<host>~<session>`) for a remote host. Structured daemon logs identify connection
IDs, closure causes, queue bytes/messages, slow writes and commands, replay
volume, dropped intermediate frames, and CDP failures without logging prompts
or credentials.

### Transcript attachments

Files are uploaded before prompting. Both routes require
`Authorization: Bearer <token>`:

```text
POST /api/agents/:sessionId/assets
Content-Type: <file MIME type>
X-File-Name: <percent-encoded original name>
X-Store-Image-Asset: true (when the client needs an image prompt asset)

201 { "upload": { "path": "/home/me/.tandem/uploads/faraday-3/report.pdf", "name": "report.pdf", "size": 1234 }, "asset": { "assetId": "<sha256>", "mimeType": "image/png", "name": "shot.png", "size": 1234 } }

GET /api/agents/:sessionId/assets/:assetId
```

Images are stored outside the repository as content-addressed assets under
`$TANDEM_HOME/assets` by default. Other file uploads are saved outside the
repository, in the session's scratch directory `$TANDEM_HOME/uploads/<sessionId>/`,
so they never dirty the worktree; the directory is deleted when the session
closes. The agent may read and write files there through ACP without an
outside-workspace approval, and agents advertising
`sessionCapabilities.additionalDirectories` receive it as an additional root on
every session start. Set `{"uploads":{"directory":".tandem/uploads"}}` in
`.tandem/settings.json` to keep uploads (images included) in a
repository-relative directory instead. Tandem avoids overwriting an existing
filename by adding ` (1)`, ` (2)`, and so on. Agents are told the resulting
paths (absolute for the scratch directory, workspace-relative otherwise) with
the prompt. SQLite records image assets'
per-agent ownership. Physical deduplication never grants cross-agent access.
Bytes are signature-sniffed, declared MIME must agree, malformed or excessive
decoded dimensions are rejected, and SVG is not accepted. Limits are 10 MiB per
image, four images and 20 MiB total image data per prompt. Assets are retained
with durable transcript/session history; there is currently no eager GC.

### Implementation status (Phase 2)

Implemented and de-risked: `subscribe`/`unsubscribe` (per-agent `channels` + `sinceSeq`),
`prompt`, `input`, `resize`, `permission_response`, `elicitation_response`, `interrupt`, `set_mode`,
`set_config_option`, `spawn_agent`, `rename_agent`, `reorder_session`,
`close_agent` (now backed by the real WorkspaceManager — see below), `list_dirs` (Phase 2,
repo discovery for the quick-spawn palette), and — Phase 5 — the browser channel:
`browser_control` (grab/release, real), `browser_input`, `browser_frame`, `browser_state`
(see below). `merge_back` still returns an **error `ack`** (`"merge_back not implemented
yet"`) pending the diff/merge UI. Multiple concurrent clients and multiplexed multi-agent
subscriptions on one socket are supported.

### Host-scoped federation

The browser may receive a host catalog and may qualify repository, agent-catalog,
spawn-option, and spawn requests with a host identity. Omitting the host retains local,
single-daemon behavior. The catalog is flattened for selection while `parentId`, `route`,
and `depth` retain its rooted topology; descendant IDs are opaque route-scoped addresses.
Remote agent summaries carry their leaf host identity and use a parent-side namespaced
agent ID (`fed~<hostId>~<sessionId>`; the older base64 form is still accepted so an open
tab survives an upgrade). Subsequent ordinary agent commands use that ID and are routed
one hop at a time. Live transcript, terminal, approval, lifecycle, and browser-channel
traffic is proxied without exposing ACP or CDP details to the UI.

A host reached through this daemon's parent (the parent itself, its other branches, and
anything above it) carries `upstream: true`; the local host's `parentId` then names the
parent. Each host may carry `access` (`none`/`view`/`operate`/`admin`) — what this daemon
may do there under that host's policy. A command the target's policy denies returns an
ordinary error `ack`. A host with a `parentId` may carry `dialer` (`child`/`parent`):
which end of that link opened the TCP connection (`parent` means adoption).

`{ t: 'rename_host', hostId, name }` sets this daemon's display name for a host (`local`
for itself); `""` restores the reported name. The name is a local view preference, never
relayed to the host or advertised to peers; every browser receives the updated `hosts`.

Child registration is a daemon-to-daemon protocol, not browser bearer-token
authentication. First contact remains pending until the parent accepts its system
notification; later connections authenticate with the durable registration credential.
See [`federation.md`](federation.md). Host-scoped `list_sessions`, `search_sessions`, and
`resume_session` execute against the selected host's own history index and annotate their
results with that host identity.

### `list_sessions` / `search_sessions` / `resume_session`

`list_sessions` returns a catalog combining Tandem-owned sessions, external sessions
exposed by ACP adapters, and transcript-imported history. Entries are deduplicated by
`(agent, session id)`, with live Tandem, closed Tandem, ACP, then history precedence.
Each entry carries `repo` / `repoPath` — the source repository the Resume palette groups
by, taken from a Tandem session's workspace or resolved from the working directory
otherwise. The response also reports each adapter's enumeration support.

`search_sessions` performs literal FTS over the normalized local transcript index. Its
correlated `session_search` response groups up to `maxHitsPerSession` excerpts under each
resumable session, including structured highlight ranges. User input is tokenized
server-side and is never passed through as raw FTS `MATCH` syntax. Results are ordered by
kind of match, then relevance:

1. `phrase: "exact"` on the hit: the entry contains the whole query verbatim, ignoring
   case, accents, and punctuation. A query that is one quoted string returns only these.
2. `phrase: "passage"`: no entry contains all of a query longer than 8 words (pasted text
   spanning several messages, say), but this one contains an 8-word piece of it.
3. Neither: the entry contains all the query's words. In a query of up to 12 words, words
   of 3 or more letters also match as prefixes, and the last word always does.
4. `semantic: true`: the entry was matched by meaning, when semantic search is on (see
   [`inference.md`](inference.md)).

`textOnly: true` skips the semantic search, which may wait on a model; the reply then
carries `semanticPending: true` when repeating the search without it could add matches.
The Resume palette sends both in turn, to every host at once, and shows each reply as it
arrives. Searches run concurrently with a connection's other commands.
`cancel_search {searchId}` stops the search that was sent with the same client-chosen
`searchId`; the search replies with an error, and the cancellation is acked either way.
Searches use the last built session catalog and refresh it in the background, so they
never wait for agents to be launched and asked for their sessions.

`embedding_status {hostId?}` returns `{t:"embedding_status", status}` with the semantic
indexer's progress: `state` (`idle`, `indexing`, `waiting`, or `disabled`), `model`,
`provider`, `total`, `embedded`, `entriesPerSecond`, `etaSeconds`, `error`, `retryAt`, and
`updatedAt`.

`inference_settings {hostId?}` returns `{t:"inference_settings", settings}` with the model
settings each feature on that host uses. `settings.features[]` has `id`, `name`, `state` (`on`,
`off`, `unconfigured`, or `error`), `detail`, `settings` (`name`, `label`, `value`, and `source`
with its `kind` and `name`), `routes` (the `providers` tried, in order, for each `kind` and
`model`), and `last` (the `provider`, `model`, and time of the last answer).
`settings.models[]` lists the models declared under `settings.inference`. It never carries keys,
header values, or URL paths. It needs `view` access, and can take several seconds while other
hosts are asked what they share. See [`inference.md`](inference.md#inference-page).

`inference_usage {hostId?, days, groupBy}` returns `{t:"inference_usage", usage}` for one
host. `days` is 7, 30, 90 or 365 including today UTC; `groupBy` is `feature` or `session`.
The response contains daily `series` totals and breakdown `rows`, with `truncated` when the
row cap is reached. The series is not capped. Like `inference_settings`, it needs `view`
access on the selected host. See [Inference usage](inference.md#inference-usage).

`resume_session` focuses an already-live session, restores a closed Tandem session
(reattaching its worktree when necessary), or imports an external session. `agent` and
`cwd` are required only for an external session. Raw PTY agents have no resumable-session
concept and external enumeration remains optional in ACP.

`enter_terminal {sessionId, interrupt?}` and `leave_terminal {sessionId}` drive the ACP/CLI
handoff. An active ACP turn rejects an implicit handoff with `agent_busy`; `interrupt:true`
performs graceful cancellation first. `control_state` events and the authoritative
`SessionSummary.controlMode` / `snapshot.controlMode` expose `transcript | switching | terminal`
to every client. CLI exit automatically performs `leave_terminal` daemon-side.

`shell_open`, `shell_input`, `shell_resize`, and `shell_close` drive the independent user
shell shown in the Terminal tab. `shell_open` lazily starts `$SHELL` in the agent worktree
and only resizes when it is already running. Output and exit are durable `shell_pty` and
`shell_exit` events, separate from the agent CLI's `raw_pty` stream.

`auth_terminal` runs one of the agent's ACP terminal sign-in methods in that same Terminal
tab, replacing any running shell. The client sends only the `methodId` from an
`authRequired` error event; the daemon resolves the command itself (the agent's launch
command plus the method's `args` and `env`), so a client never supplies argv or env. When
the command exits 0 the agent process is stopped, and the next prompt relaunches it with
the new credentials.

### `spawn_agent` / `close_agent` (Phase 2: real workspaces)

`spawn_agent`'s `workspace.kind:'worktree'` provisions a real `git worktree` (by default a
context-qualified `tandem/<feature>/<name>` branch) under
`$TANDEM_HOME/worktrees/<repo>/<agent>/`; `kind:'existing'` validates only that the dir
exists. A failed provision (missing dir, git error) rejects the `spawn_agent` call — no
agent is registered — with a structured error message (see below).

Naming a directory another open agent already works in is allowed and **shares** it: if
that occupant holds a Tandem worktree, the new agent inherits its whole workspace
descriptor (repo, branch, integration target) instead of degrading to an anonymous
existing dir. The UI warns and names the other occupants; see spawn-and-workspaces.md's
"Sharing a worktree".

`spawn_agent` with `spec.paddler: {slug}` starts a session of that standing paddler with the
spec's workspace, harness, settings and name. The daemon adds the charter and memory; any
other `paddler` field is ignored. The session becomes the paddler's primary: the previous
one finishes its turn, saves its memory and closes first, so the ack can take minutes.
It needs `adapter:'acp'`.

`spawn_agent`'s `spec.handoffFrom` is an agent id whose transcript is rendered into the new
agent's first user message (`internal/handoff`), at the detail `spec.handoffMode` selects
(`full`, the default, or `brief`). The rendering is mechanical — no model is invoked — and
the result is dispatched as a prompt rather than persisted onto the spec. An unknown or
transcript-less source rejects the spawn before anything is provisioned.

Before taking the snapshot, Tandem interrupts an active source turn and waits for the event
stream to remain quiet briefly; idle and rate-limited sources are not interrupted. The
snapshot is then fixed at a durable sequence cutoff. The destination records a
`handoff_received` event containing the source session id, cutoff, renderer version, mode,
whether the source was active, and delegation-state counts. It never duplicates transcript
or prompt content into that provenance event.

`close_agent { force?, deinitSubmodules? }` removes the worktree checkout but **keeps the branch**. If the
worktree has uncommitted changes and `force` isn't set, the close is **refused** — the agent
keeps running, no `agent_closed` is broadcast — with a `dirty_worktree` error; `force:true`
overrides and removes the checkout anyway. `kind:'existing'` workspaces just detach (no-op). A worktree
shared with other open agents is also kept: it is removed with its last occupant.
`get_close_preview` returns `cohabitants`, the names of the other open agents in the same
directory, so the UI can say so before the close.
If Git refuses removal because initialized submodules are present, Tandem returns
`submodules_block_worktree_removal`. A subsequent `force:true, deinitSubmodules:true` request
explicitly runs `git submodule deinit -f --all` before retrying; callers must show the
submodule preflight because this can discard uncommitted submodule changes.
Closing a session also closes its subagent sessions (`agent_closed` is broadcast for each,
followed by `agents`); they share its workspace and never keep or remove it on their own.
`close_agent` on a subagent session itself is refused ("a subagent session closes with its
parent session"). See `docs/subagents.md`.

**Structured errors:** today `ack.error` is still a plain string (no wire shape change), but
WorkspaceManager errors are conventionally prefixed `"<code>: <detail>"` so a client can
`error.split(':')[0]` to branch on the reason. Codes in use: `no_such_dir`, `dirty_worktree`, `worktree_exists`,
`ref_not_found`, `invalid_branch`, `branch_exists`, `branch_missing`, and
`branch_checked_out`. Cleanup adds `work_at_risk`, `loss_changed`, `in_use`,
`unmanaged_worktree`, and `unknown_worktree`.

### `list_cleanup` / `cleanup_disk_usage` / `cleanup_action` (stale session and worktree cleanup)

`{ t:'list_cleanup', idleHours? }` (default 24) replies `{ t:'cleanup_list', report }` or
`{ t:'cleanup_list', error }`. `report.items` lists, oldest activity first:
- `kind:'session'`: open, top-level sessions whose last activity event (prompts, agent
  output, tool calls; not status or config re-emitted on restore) is older than the threshold.
- `kind:'worktree'`: registered git worktrees of repositories some session used, under the
  managed worktree root, that no open session occupies. `sessions` names the closed sessions
  that last used one; `missing` marks a registered worktree whose directory is gone.

Each item carries `lastActivity`, `managed`, and, for an existing directory, `git`: `branch`,
`targetRef`, `ahead`/`behind`, `merged`, `unpushed`/`unpushedCount` (commits on no remote),
`atRisk`/`atRiskCount` (neither merged into `targetRef` nor on any remote), `uncommitted`
(porcelain lines), `submodules`, and `lossDigest`, set only when deletion would lose work.
`inUse` explains why an item cannot be acted on now: a running turn, a pending approval,
queued prompts, a scheduled rate-limit auto-continue, or a running subagent. `cohabitants` names other open
sessions in the same directory. Disk usage is not part of the listing; the UI requests it
per path with `{ t:'cleanup_disk_usage', path }` → `{ t:'cleanup_disk_usage', path, usage:{bytes,files,measuredAt} }`
(cached ten minutes; at most two walks run at once).

`{ t:'cleanup_action', action:'archive'|'delete', sessionId? | path?, acceptLoss? }` acks.
`archive` closes a session and keeps its worktree. `delete` closes the session (when given
one) and removes its managed worktree, always keeping the branch; a missing worktree is
pruned instead. A delete that would lose work is refused with `work_at_risk` unless
`acceptLoss` equals the item's current `lossDigest`; a stale digest is refused with
`loss_changed`, so a confirmation never approves work that appeared after it was shown.
With a `hostId`, all three are forwarded to that host.

### Standing paddlers

All paddler requests take `corrId` and optional `hostId`. A host-qualified
request is forwarded to that daemon. The read requests require federation
`view` access; the mutations require the same access as spawning a session.
Mutations acknowledge with `{t:'ack', corrId, ok:true}`; errors return
`{t:'ack', corrId, ok:false, error}`.

| Request `t` | Fields (besides `corrId`, `hostId`) | Result |
|---|---|---|
| `list_paddlers` | — | `paddlers` roster |
| `paddler_create` | `slug`, `name`, `charter`, optional `card`, `home`, `workspaces`, `defaultRepo`, `profile`, `permissionMode`, `browser`, `sessionPolicy`, `memory` | Ack |
| `paddler_register` | `home` (absolute directory from `available`) | Ack |
| `paddler_action` | `slug`, `action`: `pause`, `resume`, `new_session`, `reset_memory`, `archive`, or `delete` | Ack |
| `paddler_rename` | `slug`, `newSlug` | Ack; requires admin access on a federated host |
| `paddler_reorder` | `slug`, `targetSlug`, `after` | Ack, then a `paddlers` broadcast in the new order. Moves `slug` before `targetSlug` (after it when `after`); the roster lists paddlers in this order. Requires operate access on a federated host |
| `people_admin` | `action`: `list`, `add`, `grant`, `revoke` or `remove`; `slug` (the paddler to grant or revoke), `person` (handle), `name?` (`add`) | `{t:'people_admin', people:[{handle, name?, paddlers, createdAt}]}`: everyone on the host after the action. `add` refuses an existing handle, `grant` an unknown one. Requires admin access on a federated host, `list` included |
| `paddler_files` | `slug` | `{t:'paddler_files', slug, paddlerMd, memoryMd}` |
| `paddler_update` | `slug`, `paddlerMd?`, `memoryMd?` | Ack |
| `paddler_settings` | `slug`, `settings`: `{defaultRepo?, browser?, launch?:{agent?, harness?, profile:{id?, model?, effort?, permission?, snapshot?}}}` | Ack. Changes the session defaults in `paddler.md`'s frontmatter and keeps the rest of the file. Omitted fields stay as they are and `""` removes one. `launch` is stored as the matching launch profile, created if there is none, and removes `permissionMode`; a `launch` without `agent` and `harness` goes back to the repository's most recent profile. `defaultRepo` must be a Git repository. Requires admin access on a federated host |
| `paddler_history` | `slug` | `{t:'paddler_history', slug, commits:[{sha, subject, at}]}` (newest first, max 100) |
| `paddler_details` | `slug` | `{t:'paddler_details', slug, inbox:[{id, kind, state, claimed?, attempts?, lane, summary, sessionId?, createdAt, retryAt?, finishedAt?, acknowledged?}], threads:[{thread, sessionId, live?, createdAt, lastActiveAt}], fileGrants:[{path, createdAt}], lastMessages:{<sessionId>: time}}`: the 50 newest inbox items (`state` is `pending`, `done`, `failed`, or `discarded`; finished items are pruned after 7 days; `acknowledged` marks a dismissed or superseded failure; `sessionId` is the session the item was handed to, which may have closed since) and the 50 most recently active threads. `lastMessages` gives when each live session last had a message (a prompt, agent text, or agent-to-agent message; not tool calls); sessions without one are absent. Unknown or archived slug: error ack |
| `paddler_file_grant_revoke` | `slug`, `path` | Ack. Removes the paddler's standing grant for files below `path` outside its sessions' workspaces; the next access asks again. Unknown grant: error ack. Requires operate access on a federated host |
| `paddler_inbox_dismiss` | `slug`, optional `inboxKind` + `id` | Ack. Acknowledges that failed inbox item, or every failed item of the paddler without `id`, so it no longer counts in `inboxFailed`; the items stay listed until pruned. Requires operate access on a federated host |
| `paddler_revert` | `slug`, `sha` | Ack |
| `paddler_promote` | `sessionId` | Ack after prompting the session to draft a proposal |
| `paddler_proposal_resolve` | `id`, `approve`, `paddlerMd?`, `memoryMd?` | Ack |

An `paddlers` roster has `paddlers`, `available`, and `proposals` arrays.
The daemon also broadcasts the roster without `corrId` when it changes.
`inboxPending` counts accepted messages not yet processed, including in-flight work;
`inboxFailed` counts failed inbox items that are neither acknowledged (`paddler_inbox_dismiss`,
or for a `timer_fired` item a later successful fire of the same timer or schedule) nor
pruned (7 days). An omitted count is zero.

```ts
interface PaddlerView {
  slug: string; name: string; card?: string; status: 'active' | 'paused' | 'archived';
  home: string; homeRepo: string; ref: string; profile?: string; permissionMode?: string; browser?: string;
  workspaces: string[]; defaultRepo?: string; sessionPolicy: 'per-wake' | 'daily' | 'per-thread' | 'persistent';
  primarySessionId?: string; sessionIds: string[]; lastActivity?: string;
  linkCount: number; memoryBytes: number; memoryLimit: number; createdAt: string; error?: string;
  inboxPending?: number; inboxFailed?: number;
}
interface AvailablePaddler {
  slug: string; name: string; card?: string; home: string; homeRepo: string; error?: string;
}
interface PaddlerProposal {
  id: string; proposerSessionId: string; proposerName: string; promote: boolean;
  slug: string; home: string; paddlerMd: string; memoryMd: string; createdAt: string;
  basePaddlerMd?: string;
}
```

Timestamps are RFC 3339. A create or proposal `home` is a repo path; omitted
or empty selects home-base. A declared `paddler.md` appears as available,
not active, until registered. Archived paddlers are not in the registered
roster; re-register their existing home to reactivate them. `new_session`
waits for the old primary to finish, gives it a bounded memory flush turn,
and replaces it without removing its worktree. Edits apply to the next
session; `MEMORY.md` is capped at 12,288 bytes. Revert commits a restoration
of the home to its state before `sha`, without reverting other repo paths.
Approving a promotion attaches the proposer session as the paddler's
primary. A self-revision proposal includes `basePaddlerMd`, the charter text
it was proposed against. Approval updates only `paddler.md` and fails if the
base no longer matches. When approving a self-revision, `memoryMd` must be
omitted; `paddlerMd`, if sent, must match the reviewed draft. Only browser
operators can approve or deny proposals.

### Quick send

Queues user text in a paddler's inbox ([`orchestration.md`](orchestration.md),
"Quick send"). Requests take `corrId`.

| Request `t` | Fields | Result |
|---|---|---|
| `quick_send` | `id` (client-generated, idempotency key), `slug`, `text`, optional `attachments` (`[{name, mimeType, uploadId}]`, each uploaded first with `POST /api/quick-send/uploads`; text or an attachment is required; limits in `docs/orchestration.md`), optional `hostId` | `{t:'ack', corrId, ok:true, id, slug, state}` once committed; `state` is the item's inbox state (`pending`, `done`, `failed`, `discarded`) so a resend learns the outcome |
| `quick_send_launch` | As `quick_send`, plus `settings` (`browser` and `launch` as in `paddler_settings`; `defaultRepo` is refused) | As `quick_send`. The message starts a session of its own with these settings; the paddler's stay as they are |
| `paddler_script_report` | `slug`, `scriptReport` (`{runId, repo, script, outcome, context?, handoff?}`); sent host-to-host when a scheduled script's wake target is `paddler:<host>/<slug>` | Ack once queued in the paddler's inbox (`repo` is prefixed with the origin host); `ok:false` error when the paddler is missing or archived |
| `quick_send_upload` | `uploadId`, `offset`, `bytesB64`: one chunk of an attachment a federated parent relays; offset 0 creates the upload | `{t:'quick_send_upload', corrId, uploadId, size}` or `{error}` |
| `quick_send_states` | `ids` (at most 100), optional `hostId` | `{t:'quick_send_states', corrId, states}`: inbox state per id the host knows; a browser sends it on connect and when the quick-send modal opens, for sends whose `quick_send_status` it may have missed |
| `get_quick_send` | — | `{t:'quick_send_prefs', default?, recent?}` |
| `set_quick_send_default` | `target` (`"<hostId>/<slug>"`, empty clears) | Ack; broadcasts `quick_send_prefs` |
| `quick_send_used` | `target` | Ack; broadcasts `quick_send_prefs` |

`quick_send` with a `hostId` is forwarded to that host and requires federation
`operate` access; `quick_send_launch` needs `admin`, and `quick_send_states` `view`. Preferences belong to the browsed daemon: `get_quick_send`,
`set_quick_send_default`, and `quick_send_used` are refused when relayed from
another host, and `recent` maps target keys to the last-use time in Unix
milliseconds. When an inbox item settles the daemon broadcasts
`{t:'quick_send_status', id, slug, outcome}`, with `outcome` one of `done`,
`failed`, `retry`, `paused`, or `discarded`; a parent relays a child's status
with `hostId` set.

### Orchestration: triggers, schedules, timers, and standing intents

The event bus, triggers, paddler timers, and standing intents
([`orchestration.md`](orchestration.md), "Step 3 design") belong to their host. All
requests except `list_collections` take an optional `hostId` and route to that
federated host, which requires access level view for `list_orchestration`, operate for
`timer_cancel` and `intent_cancel`, and admin for `trigger_resolve` and
`trigger_action`. `list_collections` is refused when another host relays it. Mutations
acknowledge with `{t:'ack', corrId}`. Errors return `{t:'ack', corrId, error}`.

| Request `t` | Fields (besides `corrId`) | Result |
|---|---|---|
| `list_orchestration` | — | `{t:'orchestration', corrId, triggers, timers, intents, schedules}` |
| `trigger_resolve` | `id`, `approve`, optional `spec` (the user's edit of a proposed trigger, which replaces it) | Ack. Denying deletes the proposal. |
| `trigger_action` | `id`, `action`: `pause`, `resume`, or `delete` | Ack. Resuming resets the hourly budget. |
| `timer_cancel` | `id` | Ack |
| `intent_cancel` | `id` | Ack |
| `list_collections` | `slug`, optional `collection`, optional `cursor` | `{t:'collections', corrId, slug, collections: [{name, count, updatedAt}]}`; with `collection`, also `collection`, `docs` (most recently updated first, 50 per page) and `nextCursor` when more follow |

Dashboards use `dashboard_read {corrId, slug, op}` and receive
`{t:'dashboard_read_result', corrId, result}` or the same envelope with
`error`. `op:'view'` returns the current pinned artifact's revision metadata.
`op:'list' | 'get' | 'query'` requires that `artifactId` and `revision`, and
accepts the corresponding collection tool's read arguments (`paddler`,
`collection`, `id`, `where`, `orderBy`, `limit`, `cursor`). The daemon rejects
old or unpinned revisions and applies collection privacy as the owning
paddler, distinct from the unrestricted human `list_collections` viewer.
`dashboard_write {corrId, slug, artifactId, revision, op, collection}` with
`op:'put'` (`data`, optional `id`), `op:'patch'` (`id`, `merge`) or
`op:'delete'` (`id`), each with optional `ifRevision`, changes the pinned
paddler's own collections and receives `{t:'dashboard_write_result', corrId,
result}` or `error`. It has the same pin and revision checks as reads, takes
no `paddler`, and is never queued for replay. `dashboard_read`,
`dashboard_write` and `dashboard_spawn` with `hostId` are routed to the
paddler's host, which checks its own pin and requires federation access
`view`, `operate` and `admin` respectively. A remote `dashboard_spawn` sends no
`dashboard_spawn_progress`; only its final ack crosses back.
`dashboard_access {corrId, slug, action}` reads or changes what people other
than the owner may do with a paddler's dashboard: `action:'status'`,
`'set_level'` (`person`, `dashboardLevel`: `none`, `view` or `edit`) or
`'set_collection'` (`paddler`, `collection`, `allowed`). The reply is
`{t:'dashboard_access', corrId, access: {levels: {<handle>: 'view' | 'edit'},
collections: [{paddler, name, allowed}]}}`, or an error ack. It requires
admin access on a federated host.
The paddlers roster includes optional `dashboardArtifactId`. Unsolicited
`{t:'dashboard_changed'}` invalidates open views after artifact, pin, access or
collection changes; it contains no collection identifiers or data. Relayed
from another host it carries that `hostId` and invalidates only its views.

After every change the daemon broadcasts `{t:'orchestration', triggers, timers, intents, schedules}`
without a `corrId`. The broadcast is coalesced like the paddlers roster and is not
relayed to other hosts, so a client lists a remote host again after changing it. A client
requests the first snapshot with `list_orchestration` on connect. The lists hold every
trigger, armed timers plus timers that fired or were cancelled in the last 7 days,
armed or cooling-down intents plus intents that finished in the last 7 days, and every
schedule a paddler declares in its `paddler.md` wake block (read-only here; edited in
the file).

```ts
type OrchMatch = {
  kind: 'session_idle' | 'session_requires_action' | 'turn_ended' | 'message_received' | 'script_reported' | 'timer_fired';
  fields?: Record<string, string>;  // exact equality
  scope?: string;                   // own | any | session:<id> | paddler:<slug> | repo:<abs>; stored with its default filled in
  keywords?: string[][];            // OR of AND-groups of whole-token terms, lowercased
};
type TriggerAction =
  | { type: 'wake_paddler'; slug: string; prompt?: string }
  | { type: 'prompt_session'; sessionId: string; prompt: string }
  | { type: 'run_script'; repo: string; script: string; args?: string[] }
  | { type: 'notify'; title: string; message?: string };
type TriggerSpec = { name: string; match: OrchMatch; action: TriggerAction; debounceSec?: number; maxPerHour?: number };
type TriggerView = TriggerSpec & {
  id: string; owner: string;                // paddler slug or 'user'
  status: 'proposed' | 'active' | 'paused' | 'escalated';
  debounceSec: number; maxPerHour: number;  // effective values
  reason?: string; proposerSessionId?: string; proposerName?: string;
  createdAt: string; lastFiredAt?: string;
  firesLastHour: number; pendingCount: number;
};
type TimerView = { id: string; paddler: string; note: string; fireAt: string; status: 'armed' | 'fired' | 'cancelled'; createdAt: string };
type ScheduleView = { paddler: string; name: string; cron: string; timezone?: string; note: string; nextAt: string; lastAt?: string };
type IntentView = {
  id: string; paddler: string; description: string; match: OrchMatch; action: 'inject' | 'wake';
  status: 'armed' | 'fired' | 'done' | 'expired' | 'cancelled';
  fires: number; maxFires: number; cooldownSec: number; lastFiredAt?: string; expiresAt: string; createdAt: string;
};
```

Scheduled scripts are not part of this snapshot. `list_automation` returns them as
`{t:'automation', corrId, jobs, runs}`. Each job carries `nextAt` (unix ms of the next
cron occurrence, absent while paused or without a `cron`), `events` (the `OrchMatch[]` it
subscribes to, if any) with `pendingEvents` and `failedEvents` (how many wait for a run, and
how many it was given up on; absent when 0), its wake target `defaultAgentProfile` (an
agent profile, `paddler:<slug>`, or `paddler:<host>/<slug>`), `pausedBy`/`pausedAt`/
`pausedReason` (`user`, `scheduler`, or `setup` for a script that comes with Tandem and is
not turned on), and `health: {state, detail?, review?}` with state `ok`,
`paused`, `off` (`setup`), `broken` (paused by the scheduler), `missing`, `invalid`,
`awaiting_approval`, `source_changed` (the script declares `approval: source` and its file
differs from the approved version, which keeps running), or `drifted`.
`review: {path, old?, new, tools?, events?, token}` is the version the user has to approve,
next to the approved one (`old` is absent if there is none), with the tools it is not yet
granted (`{name, reason}`) and descriptions of the events it declares. An enabled job held back by an open wake session
carries `wakeHold: {sessionId, since, until}` (unix ms; `until` is the 12-hour cap after
which scheduled runs resume even if the session stays open). `runs` holds each job's 10
most recent runs; a run with `repeatCount` > 1 stands for that many identical
consecutive skips (`startedAt` first, `completedAt` latest). A run that woke a target
or failed carries `wakeup: {agentProfile, sessionId?, status}` (`sessionId` is
host-local and absent for paddler wakes). A run's `trigger` is `scheduled`, `event` or
`manual`.
The orchestration modal's Schedules tab lists both kinds.

`set_automation_enabled {id, enabled}` pauses or resumes a job (a resume clears its
broken alert; a pause drops its pending events). `delete_automation_job {id}` unregisters it; its runs stay with a
cleared job reference and its alerts resolve. `sync_automation_job {id, reviewToken?}` registers it
again from the script's current frontmatter (clearing broken and drifted), which approves
the events it declares; it fails
if the script needs a repository MCP grant that only a session can approve, and a job
the user paused stays paused. If the job has a `review`, `reviewToken` is that review's
`token` and approves exactly that version with its tools; without it, or if the script changed
since, the command fails. It also turns on a job that was `off`; `set_automation_enabled`
refuses to while its script is not approved. `run_automation_job {id}` starts one manual run now,
regardless of pause, schedule, or wake hold; it fails without recording a run if the
script cannot load, needs an unapproved grant, or is already running, and the reply
snapshot shows the run as `running`. For an enabled job with failed events it queues those
again instead. Each replies with the `automation` snapshot or
`{t:'automation', error}`.

All five take an optional `hostId` and route to that federated host, whose reply is
that host's own snapshot (the UI keys it by host; there is no push). The federation
access level is view for `list_automation`, operate for `set_automation_enabled`,
`sync_automation_job`, and `run_automation_job`, and admin for
`delete_automation_job`. The orchestration modal shows one host at a time; filtered to
a paddler, its Schedules tab, like the paddler's details, lists every script on any
host that wakes it.

Validation: a trigger `name` and a `notify` title are at most 80 characters, prompts at
most 4,000. `prompt_session` needs a non-empty prompt, `run_script` an absolute repo.
`debounceSec` is 0–3600 (default 30) and `maxPerHour` is 1–60 (default 6). A paddler's
own proposal may only `wake_paddler` itself. A user's edit at approval may retarget it.

Orchestration posts its cards in the attention feed:

- `orch-notify:<triggerId>:<n>` comes from a `notify` action. Its buttons are
  `ui:focus-session:<sessionId>` (when the matched events concern a session),
  `ui:open-triggers`, and `dismiss`.
- `orch-escalated:<triggerId>` appears when a trigger spent its hourly budget. Its buttons
  are `ui:open-triggers`, `resume`, `ui:open-paddler:<slug>` (for paddler-owned
  triggers), and `dismiss`. It is raised again at startup while the trigger stays
  escalated.

`ui:*` action ids are handled in the browser and never sent. The daemon handles `dismiss`
and `resume` through `system_notification_action`. Card titles are at most 80
characters, and messages are at most two sentences and 200 characters.

An agent's `request_attention` call (see [agent messaging](agent-messaging.md#asking-the-human-for-attention-request_attention))
posts `attention:<sessionId>`, or `attention:<sessionId>:<key>` when the call names a
key (up to 5 cards per session), with buttons `ui:focus-session:<sessionId>` and
`dismiss`. Dismiss clears that card; the user's next prompt to that session, or closing
it, clears all of its cards. Cards are saved and shown again after a daemon restart.

A link request to a paddler with no open session posts `linkreq:<requestId>`, with buttons
`allow` and `deny`. It clears when decided, after 24 hours, or when the paddler is archived.

A message an agent sends to the owner's user endpoint posts `usermsg:<host>/<agent>`, one
card per sending agent, with `ui:focus-session:<sessionId>` (or
`ui:open-paddler:<slug>`) for an agent on this host and `dismiss` ("Mark read"). See
[The user as an endpoint](agent-messaging.md#the-user-as-an-endpoint) for what clears it.

The first message from an unlinked Telegram account to a paddler's bot raises
`telegram_stranger:<slug>`, once per bot. Clients show a Dismiss button that sends
`system_notification_action` with the item's `id` and `dismiss`.

Transcript events produced by orchestration:

- A prompt that orchestration queues (a non-message paddler inbox item, or a trigger's
  `prompt_session`) is recorded as a `user_message` with an extra
  `orchestration: {source, eventId?, id?, name?}` marker. `source` is the inbox item kind
  (`trigger_fired`, `intent_fired`, `timer_fired`, `script_reported`) or `trigger`.
- `{kind:'intent_notes', count, intentIds}` records that injected intent notes went out,
  agent-only, with the next prompt. The note text is not in the transcript.
- **Quiet turns.** When an inbox-driven turn's final assistant reply is exactly
  `NO_REPLY`, the turn's closing status event is
  `{kind:'status', status:'idle', quiet:true, promptId}`. The daemon raises no
  completed-turn item, and clients show no unread marker for it.

### Attention feed

`list_attention` returns `attention_feed {items}`. The daemon also pushes a
complete replacement snapshot on changes. Each open item has `id`, `kind`,
`subject`, `sourceRef`, `title`, `message`, `blocking`, `severity`, `raisedAt`,
and optionally a kind-specific `details` payload. `raisedAt`, `expiresAt` and
`resolvedAt` are Unix milliseconds; zero means unset. Live snapshots exclude
resolved history. The rail groups open items by `blocking`. `hiddenUntil`, when set,
keeps an open item's card out of the rail: until that time, or while the item is open if
negative. A judged `turn_complete` item carries `details.triage {bin, score, folded?,
needsUser?, corrected?}` ([turn triage](turn-triage.md)). One that a script or paddler marked
handled carries `details.handled {by {kind, id, name}, reason, at, coveredBy? {dashboard} |
{sessionId, promptId}, undoneAt?}`, where `coveredBy` also has a `name`. `by` and `coveredBy`
belong to the item's host unless they carry a `host`, the node ID of another one. Without
`undoneAt`, its card does not count and belongs under the open `turn_complete` item whose
session and `details.promptId` `coveredBy` names, or else in the Handled list ([handled
turn-ends](session-overview.md#handled-turn-ends)). What a script set on the card is
`details.policy {bin?, score?, folded?, summary?, detail?, clearOn?}`
([notification policy](notification-policy.md)).

While `details.coveredByRequest` is set on a `turn_complete` item, do not count its card, and
show it only under the open `request_attention` item it names, which already tells the user
about that turn. The ID is the one on the item's own host. A
`request_attention` item gets `details.turnSeq`, the event at which the turn that raised it
ended, and `details.stale: true` once a later turn has ended. It can also resolve as
`withdrawn` (by the agent) or `redundant` (the turn's card is shown instead). See
[one card at the end of a turn](agent-messaging.md#one-card-at-the-end-of-a-turn).

`attention_update {notificationId, action, …}` (operate level) is the card menu's command and
takes the feed `id`. It replies with an ack.

- `dismiss` resolves a completed turn or notice, and hides the card of anything still waiting
  for an answer.
- `remind` with `until` (Unix milliseconds, within a year) hides the card until then.
- `correct` with either `bin` or `rank: 'higher' | 'lower'` moves a judged turn's card.
- `unhandle` puts a handled turn's card back in the rail.
- `open` with `attentionVersion` resolves a `script_notification` card after the client opens
  its link, but only if the version still matches. Its `details` carry `{script, version,
  link: {dashboard, params?} | {sessionId}, score?}`; destinations belong to the item's host.
  `score` (0–1) places the card on the scale of the turns' `triage.score`.

Use the existing kind-specific commands to act. Server-side system actions
use `sourceRef` as `notificationId`; `keep-control` and `ack-takeover` use
the feed `id`. `mark_session_read` resolves the completed turn only when its
sequence has been seen. Permission resolution also emits
`{kind:'permission_resolved', reqId, resolution}` to clear per-session approvals.
An open form is an item of kind `elicitation` whose `details` is the pending
entry including `elicitation`; `elicitation_resolved` clears it.

Relayed items carry `hostId` and `hostName`. Session subjects, feed IDs, and
system-notification action IDs are routed; browser, permission and proposal
source IDs remain local to their owning host. Secret and vault
requests are answered with `resolve_secret`, which is routed like any session command.
Remote trigger review and OAuth sign-in still require the owning host's UI. Older hosts can
relay system cards via `system_notifications`, but cannot provide the unified
list of session and proposal items. An older intermediate relay may also fail
to push feed changes from a newer descendant.

### `fork_session` (conversation forks and message edits)

`{ t:'fork_session', sessionId, seq?, edit?, blocks? }` starts a new ACP agent on a copy of
`sessionId`'s conversation and acks with the new `sessionId`. Without `seq` it forks the whole
conversation; `seq` names a `user_message` and forks through that message's turn; `edit:true`
forks from just before that message and sends `blocks` as its replacement. Forks copy
conversation context only: the new agent joins the source's workspace as it is now, and no
file changes are rewound. The daemon copies the source's transcript event prefix (remapping
quote `refSeq`s) and asks the harness to `session/fork` at the last agent `messageId` before the
cut (see `docs/acp-notes.md`). A fork cut inside history recorded before message ids were
persisted is rejected. If an edit's replacement prompt is rejected after the fork started, the
ack carries both the new `sessionId` and `error`.

### `list_dirs` (Phase 2: spawn-palette repo discovery)

```ts
{ t: 'list_dirs'; corrId?: string }                    // → Browser
{ t: 'dirs'; corrId?: string; dirs: RepoInfo[] }        // → Daemon

interface RepoInfo { path: string; name: string; currentBranch: string; dirty: boolean; hasLiveAgent: boolean }
```

Scans `TANDEM_PROJECT_ROOTS` (depth configurable via `TANDEM_DIR_SCAN_DEPTH`, default 1) for
git repos, skipping `node_modules`/`dist`/etc. `hasLiveAgent` is true if any live agent's
worktree or existing-dir workspace is tied to that repo.

### `list_git_refs` (feature-branch context picker)

```ts
{ t: 'list_git_refs'; repo: string; corrId?: string }
// →
{ t: 'git_refs'; corrId?: string; refs?: GitRefInfo[]; error?: string }
```

This read-only request returns canonical local/remote/tag refs, immutable commit IDs,
current/default markers, upstream ahead/behind counts, and the path of any worktree currently
checking out a local branch. It never runs `git fetch`. The Advanced spawn UI fuzzy-filters
the result and sends explicit `branchMode`, `source`, and `integration` workspace fields.

New worktrees resolve `source.ref` to `source.commit`, create the private branch from that
OID, and use `integration.ref` for rail state and close previews. Legacy `baseRef` requests
remain accepted.

### `list_agents` (Phase 4: rail discovery)

```ts
{ t: 'list_agents'; corrId?: string }                   // → Browser
{ t: 'agents'; corrId?: string; agents: SessionSummary[] } // → Daemon

interface SessionSummary {
  id: string; name: string;
  workspace: { kind: 'worktree'|'existing'; repo: string; repoPath: string; branch: string; cwd: string;
               gitState?: 'dirty'|'ahead'|'behind'|'diverged'|'merged'|'synced'|'target_missing';
               ahead?: number; behind?: number; targetRef?: string; startCommit?: string };
  status: SessionStatus; pendingApprovals: number;
  // Subagent sessions only (docs/subagents.md): the immediate parent's session id, and the
  // child's ACP state. Federated summaries namespace parentId like id (fed~<host>~<id>).
  parentId?: string;
  subagent?: {
    externalId: string;            // ACP child session id, e.g. "<root>/<agentId>"
    title?: string; description?: string;
    state: 'running'|'requires_action'|'idle'|'unknown';
    stopReason?: 'end_turn'|'error'|'cancelled'|string;
    canPrompt: boolean;           // accepts prompt / steer on this child
    canCancel: boolean;           // accepts interrupt on this child
    canSendToParent: boolean;     // accepts subagent_send_to_parent (omp)
  };
  // Managed ACP builds only (absent for custom launches and subagents): the version the
  // session is pinned to against the one a new session would get. Read from config.yml and
  // the lockfile, never npm. `restart_harness` moves an outdated session onto `current`;
  // `updatesOnWake` means it will move by itself when its harness next starts.
  build?: {
    pinned: string;               // "unpinned" for a managed launch that predates pinning
    current?: string;             // omitted when unknowable without querying npm
    currentInstalled?: boolean;   // false: moving onto current builds/installs it first
    outdated?: boolean;
    updatesOnWake?: boolean;
  };
}
```

Added for the UI's left rail. The `snapshot` carries a session's `status` + `pendingApprovals`
but neither its **name** nor **workspace** — a freshly loaded or reconnecting client (and,
critically, one attaching after a **daemon restart** that restored agents) has no other way to
learn which agents exist or how to label them. The UI calls `list_agents` on every (re)connect,
reconciles the rail, then `subscribe`s to each agent with its tracked `sinceSeq`. `repo` is a
display basename; `repoPath` is the source-repo path used for "sibling" spawns.
Subagent sessions are ordinary sessions (subscribe, replay, transcript) listed with
`parentId`; the UI nests them under their parent. The daemon broadcasts `agents` when one is
created or changes state or capabilities. The capabilities describe the live connection
and are false after restart or hibernation until the child is announced again.

### `subagent_send_to_parent`

```ts
{ t: 'subagent_send_to_parent'; sessionId: string; text?: string; corrId?: string }
// → { t: 'ack', sessionId, corrId?, ok: true, delivery: 'turn'|'injected'|'woken'|'revived' }
// or an error ack if the child cannot send or has no reply yet.
```

Address the child by its Tandem session id. Send `text`, or omit it to send the
child's latest reply. Delivery appears on the parent's transcript; if it starts
a turn on the root, the root is busy and interruptible until that turn ends.

### `list_agent_catalog` (configurable agents and profiles)

```ts
{ t: 'list_agent_catalog'; corrId?: string }
// →
{ t: 'agent_catalog'; corrId?: string; catalog: AgentCatalog }
```

The catalog is the daemon-normalized view of built-in plus `$TANDEM_HOME/config.yml`
agent definitions and profiles. The spawn palette uses its ACP/Terminal capability flags
instead of hard-coding agent names. Launch commands and environment values stay daemon-side.

## Messages

The Go structs of the messages are the definition: the `//wire:command` structs in
`internal/wsserver` for browser → daemon, `internal/wsserver/messages*.go` and the event payload
structs for daemon → browser. A command's struct, fields, handler and entry in the command table
(`command.go`) are in its feature's file.
`go generate ./internal/wire` writes the UI's types from them to `ui/src/wire.gen.ts`, and CI
fails when that file is out of date. `internal/wire` documents the `//ts:` comments and `ts`
tags that say what Go's types cannot.

All client messages accept an optional `corrId` echoed back on the matching `ack`.

A browser → daemon frame may be at most 32 MiB (`wsserver.MaxClientMessageBytes`,
`MAX_CLIENT_MESSAGE_BYTES` in the UI). The daemon closes the socket
(1009) on anything larger, and the UI replays unacknowledged prompts on reconnect, so the UI
fails an oversized `prompt`/`steer`/`aside` locally instead of sending it.

```ts
// ---- Browser → Daemon ----
type ClientMsg =
  | { t: 'subscribe';   sessionId: string; channels?: Channel[]; sinceSeq?: number } // channels omitted = all
  | { t: 'unsubscribe'; sessionId: string; channels?: Channel[] }
  | { t: 'prompt';      sessionId: string; text?: string; blocks?: PromptBlock[] }
  | { t: 'steer';       sessionId: string; text?: string; blocks?: PromptBlock[] }
  | { t: 'remove_queued_prompt'; sessionId: string; promptId: string }
  | { t: 'clear_prompt_queue'; sessionId: string }
  | { t: 'interrupt_and_clear_queue'; sessionId: string }
  | { t: 'input';       sessionId: string; bytesB64: string }            // → adapter.sendInput
  | { t: 'resize';      sessionId: string; cols: number; rows: number }  // → adapter.resize (pty)
  | { t: 'permission_response'; sessionId: string; reqId: string; optionId: string }
  | { t: 'elicitation_response'; sessionId: string; reqId: string; action: 'accept' | 'decline' | 'cancel'; content?: Record<string, unknown> }
  | { t: 'interrupt';   sessionId: string }                              // → session/cancel; pending perms → cancelled
  | { t: 'set_mode'; sessionId: string; modeId: string }                 // ACP session/set_mode
  | { t: 'set_config_option'; sessionId: string; configId: string; value: string | boolean }
  | { t: 'spawn_agent'; spec: SpawnSpec }                               // see spawn-and-workspaces.md
  | { t: 'new_repo_session_targets'; hostId?: string }                         // → { t:'new_repo_session_targets', repos:[{slug,path,name}], profiles:[{slug,profile}], recentByProject }: what an `@new-repo-session:` reference may name (agent-messaging.md)
  | { t: 'spawn_new_repo_session'; repo: string; profile?: string; name?: string; from?: Address } // `from` is the prompted session; spawn for an `@new-repo-session:` reference by slug → { t:'new_repo_session_spawned', sessionId, name, repo, repoSlug, profileName? }; admin by default
  | { t: 'dashboard_spawn'; slug: string; artifactId: string; revision: string; text: string; name?: string; hostId?: string } // after native confirmation, current pin/revision only; never replay
  // Same corrId for dashboard_spawn_progress phases creating_session, submitting_prompt, prompt_queued (elapsedMs of the preceding phase; zero for creating_session).
  // launch: cold until the first successful dashboard session creation for this paddler in this daemon, warm thereafter (not a harness cache probe).
  // Final ack supplies sessionId and ref, or error. state: 'dashboard_spawn_uncertain' means rollback was not confirmed.
  | { t: 'spawn_new_paddler_session'; slug: string; name?: string; from?: Address }             // fresh session of a paddler for an `@new-paddler-session:` reference → { t:'new_paddler_session_spawned', sessionId, name, repo, paddler }; admin by default
  // A `prompt`/`steer` with `@new-repo-session:` or `@new-paddler-session:` references gets { t:'prompt_progress', corrId, sessionId, phase } before its ack while the agents spawn (latest phase resent every 5 s)
  | { t: 'rename_agent'; sessionId: string; name: string }                // display name only; stable id/worktree unchanged
  | { t: 'generate_agent_name'; sessionId: string }                     // rename to an auto-title model slug of the latest prompt; acked once applied (may take minutes on a cold local model)
  | { t: 'reorder_session'; sessionId: string; targetSessionId: string; after: boolean } // move within the owning host's rail order; `agents` arrays are sent in that order, new sessions first
  | { t: 'get_spawn_options'; agent: string; profile?: string; acpArgs?: string[]; cwd: string }
  | { t: 'close_agent'; sessionId: string; force?: boolean }             // teardown: keep branch, drop checkout
  | { t: 'merge_back';  sessionId: string; mode: 'merge'|'pr' }          // error ack for now (no diff/merge UI yet)
  | { t: 'browser_control'; sessionId: string; action: 'grab'|'release' } // Phase 5: flips the control-owner token
  | { t: 'restart_browser'; sessionId: string; browserId?: string; snapshotId?: string } // starts/replaces one browser instance; omitted snapshotId means fresh state
  // Browser instances (docs/browser.md). Browser commands take an optional browserId
  // (default "default"); browser_view picks which instance's screencast this client gets.
  // surface 'display' streams that instance's whole private display instead of its page
  // (only when browser_state.displayAvailable); subscribe accepts browserId/surface too.
  | { t: 'browser_view'; sessionId: string; browserId: string; surface?: 'display' }
  | { t: 'close_browser_instance'; sessionId: string; browserId: string }
  | { t: 'resolve_browser_instance'; sessionId: string; id: string; action: 'approve'|'deny'; snapshotId?: string } // snapshotId: the human's pick for a user_choice request
  | { t: 'dismiss_takeover'; sessionId: string; reqId: string } // clear a browser takeover without taking the wheel; the agent's tool call errors as dismissed
  | { t: 'resolve_secret'; sessionId: string; reqId: string; action: 'approve'|'deny'; secret?: string } // answer a secret_request; never logged, stored, or queued while offline
  | { t: 'browser_dialog'; sessionId: string; browserId?: string; action: 'accept'|'dismiss'; // answer a JavaScript dialog from browser_state.dialogs;
      event: { targetId: string; text?: string } }                    // text = prompt reply. Needs no control; not queued behind browser_input
  | { t: 'attention_update'; notificationId: string; action: 'dismiss' | 'remind' | 'correct' | 'unhandle';
      until?: number; bin?: string; rank?: 'higher' | 'lower' }
  | { t: 'attention_update'; notificationId: string; action: 'open'; attentionVersion: string }
  | { t: 'list_attention' }     // open feed for this host and connected downstream hosts
  | { t: 'list_system_notifications' }   // legacy clients
  | { t: 'system_notification_action'; notificationId: string; action: string }
  | { t: 'list_agent_distributions' }
  | { t: 'install_agent_distribution'; agent: string; version: string }
  | { t: 'list_mcp_servers' }                                           // HTTP MCP sign-in states, see docs/mcp-auth.md
  | { t: 'begin_mcp_auth'; id: string; origin: string }                // id = server key; origin = UI origin for the OAuth callback
  | { t: 'sign_out_mcp_server'; id: string }
  | { t: 'recheck_mcp_server'; id: string }
  | { t: 'browser_input'; sessionId: string; event: BrowserInputWire }   // Phase 5: user mouse/key/wheel (owner=user only)
  | { t: 'list_dirs' }                                                  // Phase 2: repo discovery, see below
  | { t: 'list_agents' }                                                // Phase 4: rail discovery, see below
  | { t: 'list_agent_catalog' }                                         // configured definitions + profiles
  | { t: 'list_sessions' }                                              // resumable-session catalog
  | { t: 'search_sessions'; query: string; limit?: number; maxHitsPerSession?: number; textOnly?: boolean; searchId?: string }
  | { t: 'cancel_search'; searchId: string }
  | { t: 'resume_session'; externalSessionId: string; source: 'tandem'|'acp'|'history'; agent: string; cwd?: string }
  | { t: 'fork_session'; sessionId: string; seq?: number; edit?: boolean; blocks?: PromptBlock[] }
  | { t: 'enter_terminal'; sessionId: string; interrupt?: boolean }
  | { t: 'leave_terminal'; sessionId: string }
  | { t: 'shell_open'; sessionId: string; cols: number; rows: number }
  | { t: 'auth_terminal'; sessionId: string; methodId: string; cols: number; rows: number }
  | { t: 'shell_input'; sessionId: string; bytesB64: string }
  | { t: 'shell_resize'; sessionId: string; cols: number; rows: number }
  | { t: 'shell_close'; sessionId: string }
  | { t: 'set_audio_position'; sessionId: string; seq: number; positionMs: number } // seq: 0 clears (see below)
  | { t: 'render_message_audio'; sessionId: string; seq: number }        // federation-only, see below
  | { t: 'list_inference_models' }                                       // federation-only, docs/inference.md
  | { t: 'inference_embed'; model: string; texts: string[] }             // federation-only, docs/inference.md
  | { t: 'inference_chat'|'inference_decide'; model: string; request: object; timeoutMs?: number } // federation-only, docs/inference.md
  | { t: 'get_asset'; sessionId: string; assetId: string };              // federation-only, see below

type PromptBlock =
  | { type: 'text'; text: string }
  | { type: 'image'; assetId: string; mimeType: string; name?: string };

// Phase 5: the normalized user-input event carried by browser_input — mapped to CDP
// Input.dispatchMouseEvent / dispatchKeyEvent / insertText daemon-side. x/y are in the
// browser's device coordinates (the UI maps canvas → device using browser_frame.meta).
interface BrowserInputWire {
  kind: 'mousemove'|'mousedown'|'mouseup'|'click'|'wheel'|'keydown'|'keyup'|'text';
  x?: number; y?: number; button?: 'left'|'middle'|'right'; buttons?: number;
  clickCount?: number; deltaX?: number; deltaY?: number;
  key?: string; code?: string; keyCode?: number; autoRepeat?: boolean; text?: string;
  surface?: 'display';  // x/y and keys target the whole display, injected through XTEST
}
// (+ optional corrId on every variant)

type Channel = 'transcript' | 'pty' | 'terminals' | 'browser' | 'status';

// Successful set_mode/set_config_option changes are persisted in the agent spec and
// reapplied after daemon restart, ACP session reload, and Transcript/Terminal handoff.

// ---- Daemon → Browser ----
// NOTE (Phase 1 deviation): `snapshot.transcript` carries `{ seq, ts, event }[]`, not bare
// AgentEvent[], so a reconnecting client can checkpoint per event. `terminals` / `browser`
// snapshot fields and the dedicated `pty_frame`/`browser_frame` binary frames are Phase 2/3;
// raw_pty and shell_pty currently ride inside normal `event` messages with `dataB64`
// (base64 in JSON — a future binary-framing optimization). `ack` gained
// `sessionId`/`error`; `agent_closed` is emitted to every subscriber when an agent is torn down.
type ServerMsg =
  | { t: 'snapshot'; sessionId: string; seq: number;                     // reconstruct on reconnect
                     transcript: { seq: number; ts: number; event: WireEvent }[]; // ts: when recorded, Unix ms
                     status: SessionStatus; controlMode: ControlMode;
                     pendingApprovals: Approval[];
                     audioReadySeqs?: number[];                        // deprecated bare form, kept for compat
                     audioReady?: { seq: number; durationMs: number }[]; // durationMs 0 = unknown
                     audioPosition?: { seq: number; positionMs: number; updatedAt: number } } // omitted = nothing stored
  | { t: 'audio_position'; sessionId: string; seq: number; positionMs: number; updatedAt: number } // cross-device sync only; never sent back to the sender
  | { t: 'event';    sessionId: string; seq: number; ts: number; event: WireEvent }  // live tail (monotonic)
  | { t: 'ack';      corrId?: string; sessionId?: string; error?: string }
  | { t: 'agent_closed'; sessionId: string }
  // A remote host became reachable again, directly or through another host, so
  // its subscriptions were dropped (or failed while it was away);
  // the client re-sends `subscribe` (from its lastSeq) for each listed session.
  | { t: 'resubscribe'; hostId: string; sessionIds: string[] }
  | { t: 'agents';   agents: SessionSummary[] }                           // Phase 4: reply to list_agents
  | { t: 'agent_catalog'; catalog: AgentCatalog }                       // reply to list_agent_catalog
  | { t: 'attention_feed'; items: AttentionItem[] }  // complete open snapshot, also pushed on change
  | { t: 'system_notifications'; notifications: SystemNotification[] }  // legacy operational notifications
  | { t: 'agent_distributions'; adapters?: ManagedAdapter[]; error?: string }
  | { t: 'mcp_servers'; servers?: McpServerStatus[]; error?: string }   // reply to list_mcp_servers; also broadcast on every change
  | { t: 'mcp_auth_url'; url?: string; error?: string }                 // reply to begin_mcp_auth: the provider sign-in page
  | { t: 'dirs';     dirs: RepoInfo[] }                                 // reply to list_dirs
  | { t: 'spawn_options'; options?: SpawnOptions; error?: string }      // reply to get_spawn_options; served from the daemon's last successful probe of that launch + cwd when it has one (re-probed in the background once a minute old, so changes appear on the next request)
  | { t: 'sessions'; catalog: ResumeCatalog }                           // reply to list_sessions
  | { t: 'session_search'; query?: string; results?: SessionSearchResult[]; semanticPending?: boolean; error?: string }
  // Phase 5 browser channel (only sent to subscribers of that agent's 'browser' channel):
  | { t: 'browser_frame'; sessionId: string; browserId?: string; dataB64: string; // CDP screencast JPEG of the viewed instance
      surface?: 'display';                                            // set on whole-display frames (meta = display size)
      meta: { deviceWidth: number; deviceHeight: number; offsetTop: number; timestamp?: number } }
  | { t: 'browser_state'; sessionId: string; browserId?: string; active: boolean; // lifecycle + wheel, per instance
      controlOwner: 'agent'|'user';
      dialogs: { targetId: string; type: 'alert'|'confirm'|'prompt'|'beforeunload'; message: string; // open JavaScript dialogs
        defaultPrompt?: string; url?: string; openedAt: number }[];
      agentWaiting?: boolean;                                         // an agent tool call is blocked on the user's control
      window?: 'native'; nativeAvailable?: boolean;
      displayAvailable?: boolean }                                    // whole-display view available (private Xvfb)
  | { t: 'message_audio'; sessionId: string; seq: number;                 // reply to render_message_audio
      mimeType?: string; data?: string; error?: string }                // data: base64 clip bytes
  | { t: 'inference_models'; models?: { kind: 'embedding'; id: string }[]; error?: string } // models shared with the requester
  | { t: 'inference_embeddings'; model: string; vectors?: string[];      // reply to inference_embed; one per text, in order:
      error?: string }                                                  // base64 little-endian float32
  | { t: 'asset'; sessionId: string; assetId: string;                   // reply to get_asset
      mimeType?: string; data?: string; error?: string };               // data: base64 image bytes

// WireEvent = AgentEvent plus:
//   { kind:'raw_pty', dataB64: string }   // agent CLI / native PTY agent
//   { kind:'shell_pty', dataB64: string } // independent user worktree shell
//   { kind:'shell_exit', message: string }
//   { kind:'error', message: string, authRequired?: true,                 // ACP auth_required (-32000)
//     authMethods?: { id: string, name: string, description?: string }[] } // terminal sign-in methods
//   { kind:'handoff_received', sourceSessionId: string, cutoffSeq: number,
//     mode: 'full'|'brief', rendererVersion: number, sourceWasActive: boolean,
//     delegations: { completed: number, failed: number, running: number, unresolved: number } }
```

`snapshot.audioReadySeqs` lists the seqs with a durably cached rendered clip (bytes
still fetched from the authenticated audio route). `audioReady` carries the same seqs
plus each clip's playback duration in milliseconds, computed once server-side from the
rendered bytes (`internal/voice.Duration`) so the UI can space a timeline's tick marks
without downloading audio; `durationMs: 0` means unknown (an unparseable format, or a
clip written before duration computation existed and not yet re-read). Both fields are
emitted together for backward compatibility; new clients should prefer `audioReady`.
The live `audio_state` event carries the same optional `durationMs` for a clip that
just finished rendering.

Browsers fetch clip bytes from the authenticated HTTP audio route
(`POST /api/agents/{id}/messages/{seq}/audio`), not over this socket. The
`render_message_audio` command exists for federation: a federated agent's transcript
lives on the host that owns it, so the parent renders the clip there over the tunnel —
which carries protocol JSON only, so the bytes come back base64-encoded in
`message_audio` like `raw_pty` and `browser_frame` — and then serves them from its own
audio route under the namespaced agent ID. A UI needs no federation-specific audio code.

`get_asset` follows the same pattern for prompt and tool images: when
`GET /api/agents/{id}/assets/{assetId}` misses locally for a namespaced federated ID, the
parent fetches the image from the owning host over the tunnel and serves it from its own
asset route.

The audio player's playback position is daemon-owned so it survives a session switch or
a closed tab: `set_audio_position` writes one row per agent (last-write-wins, not
per-message) to `store.AudioPosition`, keyed by the section (`seq`, a transcript message
seq) and the offset within it (`positionMs`); `seq: 0` is a deliberate reset ("no active
section" — playlist finished or explicitly cleared) and deletes the stored row rather
than persisting a zero seq. `snapshot.audioPosition` is omitted entirely when nothing is
stored for that agent. The client is expected to throttle `set_audio_position` during
playback (roughly one every 5s, plus on pause/section-change/tab-hide) since every call
is a durable write; the daemon does not itself rate-limit it. Every *other* connection
subscribed to the same agent gets a live `audio_position` broadcast on each write, so a
second device's player can follow along — the sender never gets it echoed back, since it
already knows the position it just wrote and an echo would just fight its own clock.

Legacy `text` prompts normalize to one text block. Block order is preserved into
ACP `session/prompt`; only at that boundary does the daemon resolve an owned asset
to ACP's inline `{type:'image', mimeType, data:<base64>}` block. The ACP
`promptCapabilities.image` value is persisted as a
`{kind:'prompt_capabilities', image:boolean}` event. An image prompt is rejected
before logging a user message or starting a turn when that capability is false.

Context usage is a durable `{kind:'usage', used, size, cost?, subscription?, markers?, updatedAt}` event.
`subscription: true` means the agent bills the active model through a subscription
(omp's `usage_update` `_meta.omp.usingSubscription`), so `cost` is notional, not spend.
`markers` lists `{tokens, kind, label?}` points the usage meter draws as ticks
(omp's `_meta.omp.contextMarkers`): compaction thresholds (`auto_compact`,
`compaction_speculation`) and extension marks such as the self-compact plugin's
`soft_breakpoint` and `self_compact_min`. The daemon keeps at most 32, each with
`0 < tokens <= size` and a non-empty `kind`; unknown kinds get a default tick.
The meter fill turns amber once `used` passes a `soft_breakpoint`,
`compaction_speculation`, or `auto_compact` marker.
`updatedAt` is daemon-owned (epoch ms): the daemon only advances it when the
agent reports *different* totals, so re-reported identical usage (turn
boundaries, resumes, idle pings) leaves the "updated Xm ago" age alone. Because
the stamp is persisted with the event, the UI rebuilds the usage meter and its
age from the replayed transcript — the same for every client, across reconnects,
page loads, and daemon restarts.

Prompts submitted during an active turn enter a daemon-owned FIFO rather than
overlapping ACP `session/prompt` calls. The prompt acknowledgement includes a
`promptId`, `disposition: 'started'|'queued'`, and a one-based queue `position`.
Queue changes are durable `prompt_queued`, `prompt_started`, and `prompt_removed`
events. A queued agent message or inbox item also carries `event`, the `agent_message` or
`user_message` it will be recorded as, for clients to show instead of its `blocks`.
Snapshots include the authoritative `queuedPrompts` array, and queue-bearing
replays end with a `prompt_queue` state message. A normal `interrupt` cancels only
the active turn and preserves the queue.

Agents may additionally advertise the ACP steering extension through
`initialize` result `_meta.steering.supported`. Tandem persists that negotiation
as `{kind:'steering_capabilities', supported:boolean}`. While a turn is active,
the browser can send `{t:'steer', sessionId, text|blocks}` to inject the content
with `_session/steering`; this bypasses the FIFO. Tandem requests the
`promptRequired` idle behavior so a completion race never creates a detached
turn, and leaves the draft available for an explicit send or queue in that case.

### Session lineage

Who started a session and who asked it for work
([session-overview.md](session-overview.md#lineage)). Both commands accept `hostId`.

```ts
| { t: 'session_lineage';     sessionId: string }  // view → session_lineage
| { t: 'sessions_started_by'; from: Address }      // view → sessions_started

// Daemon → Browser
{ t: 'session_lineage'; sessionId; lineage: {
    origin?: Origin;             // absent when the session predates lineage
    started: Started[];          // sessions on this host that it started
    requests: Request[];         // the latest 200, newest first
    requestCount: number } }
{ t: 'sessions_started'; started: Started[] }  // sessions here that `from`, on another host, started

Source  = { kind; host?; agent?; session?; name?; threadId?; messageId? }
Origin  = Source & { sessionName?; at }
Request = Origin & { seq; promptId }           // promptId is the turn, as in turn_ended's event ID
Started = { sessionId; name; kind; at; closed? }
```

`kind` is `user`, `message`, `mention` (`@new-repo-session:` and `@new-paddler-session:`),
`fork`, `handoff`, `dashboard`, `script`, `trigger`, `intent`, `timer`, `quick_send` or
`tandem`. `host` is the asker's node ID, absent when it is the host that answers. `agent` is a
messaging endpoint and `session` the session behind it. For orchestration, `threadId` and
`messageId` are the inbox thread and event. A subagent has no `origin`: its summary's
`parentId` names its parent.

### Requests between daemons

Daemons use these over federation to [follow each other's
sessions](orchestration.md#subscribing-to-other-hosts). Browsers don't.

```ts
| { t: 'read_events';       request: { after?: { log, seq }; kinds?: string[] } } // view
| { t: 'read_turn';         request: { sessionId; promptId; toolChars? } }        // view
| { t: 'read_attention';    request: { state?; since?; blocking? } }              // view
| { t: 'mark_turn_handled'; request: { sessionId; promptId; reason; by; coveredBy? } } // operate

{ t: 'host_result'; result }   // the reply to each; a refusal is an `error`
{ t: 'events_logged' }         // to other daemons only: there is more for read_events
```

`read_events` replies `{events, next, more?, missed?}` with up to 100 events. Without `after`
it returns only `next`, the end of the log. `missed` means the log no longer reaches back to
`after`. A mark is recorded as made by the host the command came from, whatever `by` says.

### Agent messaging

Agents message each other over human-granted links (full contract:
[agent-messaging.md](agent-messaging.md)). All commands accept `hostId` for routing.

```ts
| { t: 'list_agent_links';    sessionId: string }                        // view    → agent_links
| { t: 'set_agent_link';      sessionId: string; link: LinkInput }       // operate → ack, then agent_links to subscribers
| { t: 'delete_agent_link';   sessionId: string; from: Address }        // operate → ack, then agent_links
| { t: 'set_agent_listed';    sessionId: string; listed: boolean }      // operate → ack, then agent_links
| { t: 'find_message_session'; id: string; direction: 'in'|'out' }       // view    → ack with sessionId
| { t: 'get_messaging_state' }                                           // view    → messaging_state
| { t: 'set_messaging_paused'; paused: boolean }                         // operate → ack, then messaging_state to all
| { t: 'agent_directory';     requester?: Address; query?: string }     // message → agent_directory
| { t: 'agent_message_deliver'; envelope: Envelope }                     // message → agent_message_result
| { t: 'agent_link_request';  from: Address; to: Address; reason: string } // message → agent_link_request_result
| { t: 'agent_message_pull';  requester?: Address }                      // message → agent_message_pull_result
| { t: 'agent_message_pull_ack'; ids: string[]; results: { id; status; error? }[] } // message → agent_message_pull_ack_result

// Daemon → Browser
{ t: 'agent_links'; sessionId; links: Link[]; listed: boolean; card: string }
{ t: 'messaging_state'; paused: boolean; hostId?: string }  // hostId stamped by a relaying parent; absent = this daemon
{ t: 'agent_directory'; entries: DirectoryEntry[] }  // entry: { ref, address, hostName?, agent, repo, cwd, card, status, canMessage }
{ t: 'agent_message_result'; id: string; status: 'steered'|'queued'|'started'; error?: string; message?: string }
{ t: 'agent_link_request_result'; status: 'pending'; error?: string; message?: string }
{ t: 'agent_message_pull_result'; envelopes: Envelope[] }     // undelivered outbox envelopes addressed to the caller (max 100)
{ t: 'agent_message_pull_ack_result'; applied: number }
```

`agent_message_pull` lets a host fetch responses (replies, declines, system notices) that
the responder could not push because it has no access to the requester. The caller is the
federation origin; `requester` is only checked against it. See
[agent-messaging.md](agent-messaging.md#outbox).

`LinkInput` is `{ from: Address, delivery: 'steer'|'queue', budgetPerHour, maxHops, paused }`
(zero budget/hops mean the defaults, 60 and 20). `Link` adds `id`, `to`, `source`
(`user`|`approval`), `createdAt` and `usedLastHour`. A rejected delivery has `error` set to
one of `no_link`, `link_paused`, `hop_limit`, `budget_exceeded`, `messaging_paused`,
`recipient_gone`, `recipient_unavailable`, `unknown_request`, `access_denied`,
`host_unreachable` or `invalid_request`. Federation attaches the requesting host to relayed
commands; `agent_message_deliver` and `agent_link_request` are refused with `access_denied`
unless the sender's host is that origin (or this host, for a local command).

Session transcript events:

```ts
{ kind: 'agent_message'; direction: 'in'|'out'; envelope: Envelope;
  status: 'steered'|'queued'|'started'|'pending'|'rejected'; error?: string }
{ kind: 'agent_message_status'; id: string; status: string; error?: string } // later change to an outbound message
```

An inbound `agent_message` is recorded instead of a `user_message` for the prompt or steer
it causes. `SessionSummary` gains `waitingOn?: { requestId, to: Address, since, deadline }[]`
and `openAsks?: number`; both are omitted when empty. It also gains `unlisted?: true`, present
only when the agent is hidden from the messaging directory (`set_agent_listed` with
`listed: false`); toggling it re-broadcasts agent summaries, so UIs can offer only
directory-listed agents as `@session:<host>/<agent>` references. `linkedFrom?: { from: Address,
paused?: true }[]` lists the links granted to the session (each sender allowed to message it);
any link change re-broadcasts agent summaries, and federation relays them, so the UI can draw
link groups across hosts.

A directory entry's `ref` is the canonical agent reference `@session:<host>/<agent>` as the
answering host names things. Host names are viewer-relative, so a browser composing a
reference for an agent should format it itself from the host list it displays (see
[agent-messaging.md](agent-messaging.md#address-and-agent-reference)); the daemon resolves
it against the sending host's own names.

### Agent invites

An invite links one agent on this host with one on a host outside the fleet (see
[federation.md](federation.md#agent-invites)). Only people send these commands; agents have no
tool for them. All take `corrId` and optional `hostId`, and all, listing included, require
admin access on a federated host. The ticket is a credential: only `invite_create`'s reply
carries it, and it cannot be shown again. The same goes for a
[phrase](federation.md#invite-phrases), which `invite_check` and `invite_redeem` take in
`ticket`. An unredeemed `invite` with `redeemBy` ends then, not at `expiresAt`.

| Request `t` | Fields | Result, with the same `t` |
|---|---|---|
| `invite_create` | `sessionId` or paddler `slug`, optional `budgetIn`, `budgetOut`, `lifetimeSec`, `phrase` (true for a phrase instead of a ticket) | `ticket` or `phrase`, `invite`. A host older than v0.129 ignores `phrase` and returns a `ticket` |
| `invite_check` | `ticket` | `preview`: `{id, peer, peerHostName?, peerEndpoint, budgetIn, budgetOut, expiresAt, actsForOwner}`. Does not use up the ticket |
| `invite_redeem` | `ticket`, `sessionId` or `slug`, optional `alias`, `budgetIn`, `budgetOut`, `lifetimeSec` | `invite`. Budgets and lifetime can only lower the issuer's |
| `invite_list` | optional `sessionId` or `slug` | `invites`, including those that ended in the last 31 days |
| `invite_revoke` | `inviteId` | `invite`. Takes effect at once on this host; `peerUnaware` stays set until the peer has been told |
| `hold_message` | `id`, `sessionId` with `text` or `blocks`, or `slug` with `text` and optional `attachments`, `settings` (as `quick_send_launch`) | `held`. Keeps a message that mentions `@ad-hoc-peer:<first 8 characters of an invite's ID>` until those invites are redeemed. The invites must be the agent's own. Repeating an `id` changes nothing |
| `held_messages` | | `messages`: every held message of the host, oldest first |
| `held_remove` | `id` | `ok`. Fails once the message is being sent |
| `held_resume` | `id`, optional `heldToken` and `inviteId` | `held`. Waits for `inviteId` instead of the invite mentioned as `heldToken`; without them, retries a failed message |
| `relay_settings` | optional `relays`: `{public, custom[]}` to save and apply | `relays`: `{public, custom[], available, running, connected[], error?, endpointId}` |

A `held` message is `{id, sessionId?, slug?, state, error?, text?, blocks?, files?, createdAt,
invites[]}`. `state` is `waiting`, `sending`, `failed` or, only in a reply, `done`. Each of
`invites` is an `invite` with the `token` that the text mentions. It is empty once sending has
started: the text then names the peers. A held quick send enters the inbox under its `id`.

The daemon broadcasts `{t:'invites_changed'}` when an invite, a held message, a peer's connection or the relay
settings change, and likewise for [host links](#host-links). It carries no details, because
clients without admin access receive it too; send `invite_list` again. Expiry is not broadcast, so compare `expiresAt`.

An `invite` is `{id, role, state, endReason?, agent, peer?, peerHostName?, peerEndpoint?,
budgetIn, budgetOut, createdAt, redeemedAt?, expiresAt, endedAt?, peerUnaware?, path?, introducedBy?, checkedAt?}`. `introducedBy`
names the host whose user's mention made the link. `checkedAt` is when the other host last looked at an unredeemed ticket. `path` is
`direct`, `relayed` or `unreachable`, and absent until the first connection; `invite_list` also
dials idle peers in the background to refresh it. `role` is
`issuer` or `importer`; `state` is `issued`, `active` or `ended`; `endReason` is `expired`,
`revoked`, `revoked_by_peer` or `agent_gone`. `peer` is absent until redeemed. Budgets are messages
per hour as seen from this host: 0–10000, 60 by default. The lifetime is one minute to 30
days, 24 hours by default. Times are Unix milliseconds. Errors return
`{t:'ack', corrId, ok:false, error}`. Checking and redeeming contact the other host, so a
reply can take up to 100 seconds.

A host sends two more commands to the hosts paired with it, to
[introduce](federation.md#proposed-iroh-federation) their agents. They need `operate` and are
refused from a browser of the same host. `sessionId` is the agent there (a session or
`paddler:<slug>`) and `to` the address of the other one.

| Request `t` | Fields | Result: `introduction` |
|---|---|---|
| `introduction_create` | `sessionId`, `to`, optional `inviteId`: a link the other host no longer has | `{agent, inviteId, ticket?}`: `agent` is the address the agent sends as. Without a `ticket` the link exists and was renewed |
| `introduction_accept` | `sessionId`, `to`, `inviteId`, optional `ticket` | `{agent, inviteId, unknown?}`. Redeems the ticket, or renews the link; `unknown` if it does not have it |

Both answer `{agent, fleet: true}` and do nothing when the other host is in their fleet.

When a mention in a prompt could not be linked, or not yet, the browser that sent the prompt
gets `{t:'notice', text}`, a message to show once.

### Host links

A host link pairs this host with one outside its fleet (see
[federation.md](federation.md#host-links)). As with invites, only people send these commands,
all take `corrId` and optional `hostId` and require admin access on a federated host, and the
ticket or [phrase](federation.md#invite-phrases) appears in `host_pair_create`'s reply only.
`host_pair_check` and `host_pair_redeem` take either in `ticket`.

| Request `t` | Fields | Result, with the same `t` |
|---|---|---|
| `host_pair_create` | `access`, `grants`, optional `phrase` (true for a phrase instead of a ticket) | `ticket` or `phrase`, `link` |
| `host_pair_check` | `ticket` | `preview`: `{id, peerHost, peerHostName?, peerEndpoint, access, grants, expiresAt, replaces?, confirm?}`. Does not use up the ticket. `confirm`: the other host's user will have to agree |
| `host_pair_redeem` | `ticket`, `access`, `grants` | `link`. Levels can only lower the ticket's. With a phrase, the link is `claimed` |
| `host_pair_confirm` | `hostLinkId` | `link`. Agrees to pair with the host that claimed a phrase made here |
| `host_links` | | `links`, including those that ended in the last day, and `treeLinks` |
| `host_link_access` | `hostLinkId`, `grants` | `link`. `none` ends a link that gives no access the other way |
| `host_link_unpair` | `hostLinkId` | `link`. Also withdraws an unredeemed ticket, and gives up or declines a move or claim |
| `host_move` | `peerHost`, `access`, `grants` | `link`. Asks a parent or direct child to replace the fleet link by a host link |
| `host_remove` | `peerHost` | `peerHost`. [Removes](federation.md#removing-a-host) a direct child that the configuration does not name |

`access` is what the asked host may do on the other one, and `grants` what the other may do on
it: `none`, `view`, `message`, `operate` or `admin`. Both are required, and at least one is not
`none`. A `link` is `{id, endpoint, role, state, endReason?, peerHost?, peerName?, peerHostName?,
peerEndpoint?, access, grants, createdAt, expiresAt?, pairedAt?, endedAt?, path?, peerUnaware?,
replaces?}`, with fields as in an `invite`; only a link that is not active yet has `expiresAt`, and
`endReason` can also be `replaced`. `endpoint` is the asked host's own key. `invites_changed`
announces changes here too.

A pairing phrase that was used is `claimed` on both hosts until the issuer's user confirms the
other host, and gives no access. It is then `confirmed` on the issuer until the other host has
heard of it, and `active` after that. If the user declines, `endReason` is `declined` on the
other host.

A link that takes the place of a fleet link has `replaces`: `parent` or `child`, what the peer
was. It knows its `peerHost` from the start. On the host that asked, it is `issued` until the
move is done. On the other, it is `offered` while its user is asked and `accepted` until the
hosts have connected over Iroh. `endReason` can also be `declined` or `failed`. A `treeLink` is
`{peerHost, peerName, side, connected, access, grants, behind?, lastSeen?, dialed?}`: a link with
the `parent` or a `child` (`side`), whose levels can also be `directory`, and the names of the
hosts behind it. A child has `lastSeen`, when it was last connected, and `dialed` if it comes from
`settings.federation.children`, so that it cannot be removed.

Two commands are sent by hosts, not by people, and only over the link that is to be moved.
`host_move_offer` (`ticket`, `access`, `grants`) answers `{state}`: `accepted`, or `waiting` for
the user. `host_move_cancel` (`hostLinkId`) says that the sender gave the move up.

In `hosts`, a paired host has `link: 'iroh'` and, once connected, `path`, and no `parentId`. One
that gives this host no access is absent.

## End-to-end mapping of ACP

- **`session/update`** → daemon emits `{ t: 'event', event: AgentEvent }` on the agent's
  `transcript` channel.
- **`session/request_permission`** → daemon emits a `permission_request` **event** *and*
  records it in that agent's `pendingApprovals`, so it appears in the always-on global
  approvals rail even for unfocused agents. The browser answers with `permission_response`;
  the daemon calls `adapter.respondPermission`. Options may carry `group`: consecutive
  options with the same `group` are alternatives of one choice (the UI shows a picker of
  their `name`s and one button) and are never one-click allow/deny shortcuts. A request to
  approve a script's source carries `source: {path, old?, new}`, which the UI shows as a diff.
- **`elicitation/create`** (a form from an MCP server or the agent) → an `elicitation_request`
  event `{reqId, toolCallId, title, options: [], elicitation}`, recorded in
  `pendingApprovals` with the same fields. `elicitation` is `{server?, inferred?, agent?,
  message, fields, raisedAt}`: `server` names the asking MCP server, `inferred` marks a guess
  from the running tool call, `agent` a question of the agent's own; with neither, the asker is
  unknown. Each field has `name`, `type` (`string`, `number`, `integer`, `boolean`, `choice`,
  `choices`), `required`, limits, `format`, `choices: [{value, label, description?}]`, `default`,
  and `other`, the name of a text field that may answer a choice instead. Clients show a
  choice's default as a hint and never preselect it.
  The browser answers with `elicitation_response`. The daemon checks `content` against the form
  and replies with an `ack`, or with an `error` that leaves the form open.
  `elicitation_resolved {reqId, resolution, content?, via?}` closes it: `answered`, `declined`,
  `dismissed` or `expired` (withdrawn, interrupted, or the agent exited). `via` is the host the
  answer came from, or `telegram`.
- **`terminal/*`** output → `terminal_output` events on the `terminals` channel, buffered by
  the daemon's `TerminalHost`.

## Reconnect / replay

Each agent's event stream carries a monotonic `seq`. The browser tracks the last `seq` it
saw per subscribed agent.

1. On reconnect the browser re-`subscribe`s with `sinceSeq`.
2. If the daemon still holds events past that `seq`, it replays them as `event` frames. The
   in-memory ring is the hot path; older ranges are served from **SQLite** (D14), so replay
   stays gapless for any range the DB still retains — including **history from before a daemon
   restart**, which lives only in SQLite (the ring starts empty in the new process).
3. Only if even SQLite can't cover the checkpoint (events pruned) — or terminal output was
   truncated past `outputByteLimit` — the daemon sends a fresh `snapshot` instead.

Either way the UI is made whole again; the agents never noticed the disconnect. This is the
concrete payoff of the "daemon owns all state" invariant.

A socket that stays open but goes silent is treated the same way. While the page is visible
the browser sends a `ping` every 5s, and at once when it sends a command on an idle link. If a
ping goes 4s without its `pong` and nothing else arrives in that time, the link counts as
stalled. On a lossy mobile link, TCP retransmit backoff can hold such a socket for minutes. So
the browser opens a second socket in parallel and holds new sends in its outbox. If the old
socket answers first, the second socket is dropped and the outbox flushes onto the old one. If
the second socket opens first, it replaces the old one through the ordinary reconnect path
above, and the browser logs a `link_switched` client diagnostic with `stale_ms`.

## Channel notes

- **`transcript`** — normalized `AgentEvent`s (message/thought chunks, tool calls, plans,
  permission requests). Kept always-on for subscribed agents.
- **`status`** — kept always-on even for *unfocused* agents so the left rail and approvals
  queue stay live.
- **`pty`** — base64 `raw_pty` events for TUI/CLI agents plus distinct `shell_pty` and
  `shell_exit` events for the user's worktree shell.
- **`terminals`** — client-owned terminal output for structured agents.
- **`browser`** (Phase 5, implemented) — `browser_frame` CDP screencast frames (JSON+base64;
  binary framing is a future optimization, same as raw_pty) and `browser_state`
  (active + controlOwner + open JavaScript dialogs; it is re-sent whenever a dialog opens
  or closes). Subscribing to this channel is what starts the screencast — the
  UI subscribes it **only for the focused agent with the Browser pane open** (bandwidth
  rule); the daemon stops the cast when the last browser-channel subscriber unsubscribes.
  Subscribing does **not** provision a browser; `active:false` is reported until the agent's
  first browser use. `browser_control` grab/release flips the control-owner token
  (grab dismisses its attention card/banner; release resolves the pending takeover);
  `browser_input` forwards user input while
  owner=user. **`takeover_request` events ride the `transcript` channel** (like
  `permission_request`) so the attention rail sees them even when no Browser pane is open.
  See [`browser.md`](browser.md).

Prompt delivery recovery: `prompt`, `steer`, and `aside` accept an optional
`requestId` (a random UUID, at most 128 characters). Reuse that ID and the exact
same payload for retries; `corrId` still correlates each response. The daemon
reserves the ID durably before execution and stores the resulting acknowledgement.
Duplicates return the saved result; different content under the same ID is rejected.
Receipts survive daemon restarts. An unfinished reservation is reported as uncertain
and is never executed again automatically. Federation parents reserve IDs too, so
older children cannot execute a retried request twice after a lost tunnel response.
The UI retries twice at 15-second intervals while connected and resends outstanding
requests on reconnect. Pending browser attempts live in memory; reloading retains
the existing text drafts but does not automatically resend them.
