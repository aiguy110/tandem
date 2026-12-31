# Proactive orchestration for Tandem

**Status: accepted (2026-12-08); cleanup, paddlers, and the event bus implemented.** This
supersedes decision D5 ("human-as-conductor") in [`decisions.md`](decisions.md); see D18. D5 deferred a
supervisor agent because it "adds magic and failure modes". This design adds one, but only
as a paddler built on explicit, inspectable substrates: paddlers, links, inboxes,
triggers, timers, and collections. Those substrates are useful without the broker, and
the broker needs no daemon code of its own.

Paddlers (the user's partners in the tandem) were called identities before v0.47.0. On
its first start, a daemon upgrading from before then renames the database tables and
moves each registered home from `identities/<slug>/identity.md` to
`paddlers/<slug>/paddler.md` with a git commit. No alias for the old names remains in
references, wake profiles, trigger actions, scopes, event fields, WebSocket requests or
MCP tools, so hosts on both sides of a federation link must run v0.47.1 or later.

The goal is for Tandem to help organize the user's work, not just display it. That covers
coding sessions and non-code work alike: life admin, research, property analysis.

## Prior art

| System | What we take | What we avoid |
|---|---|---|
| OpenClaw ([docs](https://docs.openclaw.ai/concepts/architecture)) | Durable input that is saved before it is acknowledged. Queue modes for a message that arrives while a turn is running (steer, followup, collect, interrupt). A `NO_REPLY` token so a run with nothing to say stays quiet. Standing intents. A memory flush before compaction. | A public skill marketplace, which became a supply-chain problem. One DM session shared by everyone by default. Letting the model pick the outbound channel. Delegation that is only a prompt instruction. |
| Hermes Agent ([docs](https://hermesagent.com/docs/)) | Memory snapshots that stay fixed for a session, with a cap on their size. Kanban circuit breakers. Pre-flight checks on cron jobs. | A background learner that writes skills and memory without a scope, a metering, or a disclosure. One endless chat used as the session. |
| OpenAI dots ([intro](https://openai.com/index/introducing-dots/)) | A persistent paddler that owns memory, schedule, channels, and an activity log. An approval checker that runs outside the agent's sandbox. Proactive research limited to read-only tools. | — |
| Claude Tag ([intro](https://www.anthropic.com/news/introducing-claude-tag)) | Separate paddlers whose memory is scoped to them. Spend limits. An audit log of who requested what. | — |
| Anthropic, [Building always-on agents](https://claude.com/resources/articles/building-always-on-agents) | Five primitives: inbox, timers, memory, permissions, outbox. Start quiet and earn the user's attention. | — |

All of these products are hub-and-spoke, and none ships direct peer-to-peer coordination
between agents. Tandem's human-granted links ([`agent-messaging.md`](agent-messaging.md)) already support both
shapes. The broker uses hub-and-spoke on top of them.

## Sessions and paddlers

A **session** is a conversation in a harness. It is short-lived by design: it can be
compacted, handed off, or replaced.

An **paddler** is a long-lived role that owns a scope, a memory, permissions, an inbox,
timers, standing intents, and an audit trail. It starts sessions to do its work. Every
product above treats contexts as disposable and keeps continuity in what the paddler
owns. The persona (name, avatar) is optional decoration.

Paddlers are opt-in. An ordinary spawned session stays exactly what it is today.

### References

| Reference | Names | Replaces |
|---|---|---|
| `@session:<host>/<session>` | A specific session. Links to it die with the session. | `@agent:` |
| `@paddler:<host>/<slug>` | A paddler. Links to it survive new sessions and handoffs. | — |
| `@new-repo-session:<host>/<repo>[:<profile>][/<name>]` | Spawns a fresh worktree session, then is rewritten to its `@session:` reference. | `@repo-agent:` |

The scope of a link follows the endpoint it names. A paddler can hold a link to a
session. For example, the broker supervising a one-off worker holds a link that dies
with the worker. The renames are a clean cutover with no aliases. The resolver,
`Service.Ref`, the `repo_agent_*` WS messages, tool descriptions, and the docs all move
together.

### What a paddler is made of

| Part | Lives in | Why |
|---|---|---|
| Slug, status, grants, inbox, timers, standing intents, current session, audit log | daemon SQLite | Runtime state that changes often and is noisy. |
| `paddler.md` (frontmatter + charter), `MEMORY.md`, `notes/` | **Home directory in git**: `home-base/paddlers/<slug>/` by default, or `<repo>/.tandem/paddlers/<slug>/` for a role scoped to one project | Changes can be reviewed and reverted. |
| Workspaces | The repos it may start sessions in: zero or more, plus a default | The paddler works *in* repos but is not one. |

`paddler.md` frontmatter is declarative, in the same style as the `@tandem` block on
scripts ([`scripting-framework.md`](scripting-framework.md)): display name, directory card, launch profile,
permission mode, workspaces, default repo, session policy, [sandbox](sandboxes.md), quiet hours (parsed, not yet
enforced), and the `wake:` block below. Adding the file activates nothing. Registration
is explicit.

### Declared wake

`wake:` lists what wakes the paddler, so the schedule and triggers are reviewed with the
charter instead of proposed one by one:

```yaml
wake:
  schedules:
    - name: morning-sweep          # slug-style, unique
      cron: "0 9 * * 1-5"          # or "every 2h"; at least 5 minutes apart
      timezone: America/New_York   # optional, defaults to the daemon's local time
      note: Sweep NAC migration blockers and update MEMORY.md.
  triggers:
    - name: cloudnac-blocked       # a trigger spec without owner/id/status
      match: {kind: session_requires_action, scope: "repo:/home/me/Projects/cloudnac"}
      # action omitted: wake_paddler on this paddler
```

- **Goes live on a human path only:** approving a proposal, creating or registering an
  paddler, saving `paddler.md` from the UI, or reverting it. The daemon never activates
  a `wake:` block it merely finds on disk, so an agent that edits the file cannot arm it.
- **Reconciled by name.** Each save replaces the declared set. A declared trigger keeps its
  id (`decl-<slug>-<hash>`), status, and fire history across saves; removing it from the
  file deletes it. It can be paused in the UI, but not deleted there.
- **Schedules** put a `timer_fired` item ("your paddler.md wake schedule … is due") in the
  inbox. Runs missed while the daemon was down collapse into one fire. A paused paddler's
  schedules hold. `timer_list` shows them next to one-off timers, and the UI lists them
  (with scheduled scripts and what each wakes) on the Schedules tab of "Triggers,
  schedules, timers & intents". Archive clears both
  schedules and declared triggers.
- Invalid `wake:` (unknown field, bad cron, duplicate name, invalid trigger) rejects the
  proposal or save.

The **permission mode** is the harness permission mode the paddler's sessions run with
(it overrides the launch profile's). It is unrelated to the broker's *observe*, *steer*,
and *approve* levels below.

### Working directory

**The paddler's own context comes from Tandem. The repo's context comes from the cwd.**
The two arrive separately, so neither depends on the other.

- One session works in one repo, and its cwd is a worktree of that repo. The repo is
  fixed when the session is spawned, because ACP sets the cwd at `session/new`.
- The repo is picked from whatever caused the spawn: the repo of the script that woke the
  paddler, or the message's context. If none applies, the paddler's
  default repo is used, then its first workspace, then its home repo (home-base, or the
  repo that declares it).
- Tandem injects the charter and memory snapshot. Claude and omp receive them as an
  appended system prompt (`_meta.systemPrompt.append` at
  `session/new`, re-sent on resume; omp through Tandem's fork). Other adapters (e.g. codex)
  get an agent-only preamble on the first turn, re-sent on the first turn after a
  compaction the adapter reports. A compaction that the adapter does not report can drop
  the preamble until the next session.
- Work that spans repos uses worker sessions, one per repo, each spawned in its own worktree.
  A session never changes directory.
- Skills that should follow a paddler everywhere live in the user-global skills
  directory, not in a repo the session isn't running in.

### Memory

A session never edits memory files in its worktree. Two concurrent sessions of one
paddler would otherwise diverge on separate branches. Instead, a daemon-run memory tool
(`memory_add`, `memory_patch`, `memory_remove`) does the work:
1. It serializes writes to the home repo's main checkout.
2. It commits each change, with the session and the reason.
3. It enforces a size cap. Hermes-style: a write that exceeds the cap is rejected along
   with the current contents, and the agent must consolidate.

Each session loads a snapshot of the memory once at start, and the snapshot stays fixed
for the session's lifetime. That keeps the prompt cache stable. On rotation,
the primary gets a turn to save durable notes through the memory tool. A pre-compaction
flush is not part of the paddler rollout. Learning loops propose changes only: they are
scoped, logged, and approved by the user.

### Sessions of a paddler

A paddler has one **primary** session that consumes its inbox: one active worker per
inbox. It can also have any number of worker sessions. The primary sends and receives as
`@paddler:`, so links held by or granted to the paddler survive rotation; worker sessions
keep their own `@session:` references.

Sending to a paddler enqueues a durable inbox item. Its consumer starts a primary when
none is live. Spawns are single-flight, every sender remains bound by its link's budget,
and a paused paddler collects authorized messages without waking.

The `session` policy in the charter controls rotation. A wake is any inbox item (message,
timer, trigger, intent, or script report) arriving for the paddler:
- `per-wake`: a fresh session for each wake. A wake that arrives while the primary is
  busy goes to the current primary instead.
- `daily`: rotate at the first wake after local midnight, judged by when the primary
  session was created.
- `persistent` (the default): never rotate automatically. Only the Paddlers panel's
  **New session** action rotates it.
- `per-thread`: one session per conversation thread. Every inbox item carries a lane:
  a message's thread, the thread an intent or a `same`-session timer was created on, or its own event
  for a schedule, trigger, or script report. Each lane runs in its own session, up to
  3 lanes of one paddler at a time; further items wait. A message reply goes back to
  the session that sent the original, and an intent set inside a thread wakes that
  thread's session. A timer does so too when it fires within an hour, and starts a fresh
  session after that, unless `timer_set` says otherwise (see [Timers](#timers)). Items
  without a thread start a fresh session. The primary
  remains the session the Paddlers panel opens and that `inject` intent notes reach;
  those notes are paddler-wide, not per-thread.

  A thread session idle for 24 hours gets the memory flush and is closed. A later item
  on its thread resumes it when its harness can resume the conversation; otherwise a
  replacement starts seeded with the old session's last compaction summary, the tail
  of its transcript after that summary (at most 64 KiB), and the old session's ID.
  Thread mappings are pruned with agent-message retention.

Any paddler, whatever its policy, can also be given a fresh session from a prompt with
`@new-paddler-session:` (see `agent-messaging.md`). That session holds its own thread:
replies to the messages it sends come back to it rather than to the primary, and it is
closed by the same 24-hour idle sweep. The primary is never closed by the sweep.

Rotation first waits until the primary is idle (no running turn, no pending approval,
nothing queued), then runs the memory flush with a 5-minute cap. A flush that times out or
fails is recorded in the paddler's audit log; the old session is closed anyway, and the
rotation is never blocked on it. Closing archives the old session: its transcript and
worktree stay, and it can be resumed as an ordinary session. The new primary starts in
the default repo (then the first workspace, then the home repo) with the charter and a
`MEMORY.md` snapshot injected. `MEMORY.md` is capped at 12 KiB (12288 bytes), including
the initial memory in a proposal.

### Renaming

A human can rename a paddler from its rail menu or details dialog when none of its
sessions are working. Tandem moves the home directory to the new slug, records the
move in Git, and rewrites the registration, inbox, timers, standing intents,
schedules, triggers, collections, and messaging endpoint. Its idle live sessions are
closed because their system prompt contains the old slug, so its next wake starts a
fresh session.

The old slug remains a former slug of that registration. Messaging references,
automation `wake.agentProfile` targets, and collection reads still resolve it unless a
new paddler later registers that slug. Federated peers receive an
`endpoint_renamed` notice from the owning host and update their stored links and
requests for that endpoint.

### Creating and managing paddlers

Every creation path ends in the same human approval, as with script grants. Agents can
propose; only humans approve.

1. **From scratch.** "New paddler" in the spawn palette opens a form: name, charter,
   home location, workspaces, profile, permission mode. The form writes the home files
   in a commit and registers the paddler.
2. **Promote a session.** A context-menu action on any session: "Make standing paddler…".
   The session drafts its own `paddler.md` and `MEMORY.md` from what it has learned. The
   user edits the draft and approves it, and the session becomes the paddler's first
   primary session. This is expected to be the common path, because roles are usually
   discovered while working rather than designed in advance.

   The promoted session keeps its own transcript and working directory. It does not
   receive the approved charter or memory, because Tandem injects those only when it
   starts a session. Its next rotation follows the `session` policy:
   - `per-wake`: the first wake that finds it idle closes it and starts a fresh primary.
   - `daily`: if it was created before today, the first wake after approval closes it.
     Otherwise it is closed at the first wake of the next day.
   - `persistent`: it stays the primary, with its accumulated context, until the user
     rotates it from the Paddlers panel.
   - `per-thread`: it stays the primary; each thread gets its own session.

   To keep the working session but start the role clean, choose `per-wake` or `daily`,
   or approve and then use **New session**. Either way, the promoted session is archived
   and stays resumable.
3. **Agent proposal.** An `paddlers_propose` MCP tool. The broker, or any agent, submits
   a draft that appears in the approvals rail. Approval registers the paddler.
   The proposer cannot approve it. To change a pending draft, the proposer calls the tool
   again with `proposalId`; the card updates in place. Only the session that proposed it
   can revise it, and only while it is pending. The user asks the agent for changes
   instead of editing long markdown in the approval card.
   A paddler session can also propose a replacement `paddler.md` for its own
   slug. The operator reviews a diff; approval updates only the charter and its
   frontmatter, without touching `MEMORY.md`. If the charter changed after the
   proposal was made, the proposer must submit a new draft against the new charter.
4. **Declared in a repo.** `<repo>/.tandem/paddlers/<slug>/paddler.md` is discovered and
   shown as "available", but stays inactive until the user registers it.

The **Paddlers panel** is a section under each host's header in the sessions rail (under
the rail head when the rail does not group by host). Each row is one line: a status dot,
the name, and the inbox depth, with the actions below in a ⋯ menu. Clicking a row opens
the paddler's details, in tabs: overview (facts, sessions, threads), settings (default
repo, harness and settings, browser, charter and memory), inbox, automation, access (files
and messaging links) and people (who may message it, dashboard access, Telegram). Actions:

- **Pause / resume.** While paused, wakes are suppressed, the inbox keeps collecting, and
  timers hold.
- **New session….** Opens the spawn modal on the paddler's default repo with its default
  harness and settings, all editable for this session. Launching rotates the primary, with a
  flush.
- **Edit charter.** Opens the file. The change takes effect at the next session.
- **Memory history.** Shows the git log of the home directory, with revert.
- **Reset memory.** Clears memory in a commit, so it can be undone.
- **Archive.** Stops sessions, revokes links stored on the paddler's host, and keeps its
  files. Remote grants remain with their recipient hosts; see
  [`agent-messaging.md`](agent-messaging.md). When standing intents are available, archiving
  also disarms them.
- **Delete.** Archives, then removes the home directory in a commit.

A paddler is owned by one host. Other hosts address it as `@paddler:<host>/<slug>`.

**Migration example.** The `mil-visa-2027` skill is already a paddler in all but name:
its scope is the visa case, `STATUS.md` is its memory, and its dates are timers. It is a
good first case to convert.

## Inbox, events, and triggers

**Implemented:** authenticated paddler messages are recorded in a local event journal
and acknowledged as `queued` only after the inbox entry is committed. Each paddler
processes its own inbox in order. Interrupted work can replay after restart if Tandem
cannot confirm that the turn completed. A failure known to precede the turn (no session,
a harness that does not start) is retried with doubling delays from 1 s, capped at 5
minutes, for about 33 minutes; a turn that started and then failed is not retried, since
it may have had effects. The rail shows pending and failed counts. A failure counts until
the user dismisses it (per item, or "Clear failures" in the paddler's details), a later
successful fire of the same schedule or timer supersedes it, or it is pruned after 7
days. Archiving discards unfinished inbox work. Direct session messages retain their
existing delivery modes.

**Quick send.** The user can queue a message for any registered paddler without
opening a session: `q`, the ConductorBar's "Quick Send" button, or the
"Quick send to a paddler…" palette command opens a composer. The text is committed to
the paddler's inbox as a `quick_send` item, keyed by a browser-generated ID so a resend
is idempotent, and acknowledged as `queued`. When the inbox reaches it, it is delivered
to the session the paddler's `session` policy selects, as a user message (shown in the
transcript as the user's, not as an agent message). Paused paddlers keep it queued until
resumed; archiving discards it. The composer shows the last 20 sends with their status
(queued, delivered, failed), updated from inbox settlement.

No session is attached by default. `@session:`, `@paddler:`, `@new-repo-session:` and
`@new-paddler-session:` completion works in the composer, and an "@current-session" row
inserts the focused session's reference; a literal `@current-session` is expanded by the
browser at send time to the session focused then. `@file` mentions complete on the
selected paddler's host, against the repository its new sessions start in (`defaultRepo`,
else its first workspace, else its home's repository), plus `../` and `~/` as in a
session composer. Spawn references resolve when the
item is delivered: the paddler's host spawns the agents, links them to the receiving
session, and rewrites each reference to the new agent's `@session:` reference, as for a
typed prompt (docs/agent-messaging.md). A spawn that fails fails the send; a send
relayed from another host may contain spawn references only when that host has `admin`
access. The composer shows only the selected target (initially the default); Tab or a
click on it drops down the target picker, which takes typed keys as its filter until
Enter picks the highlighted paddler, Escape or a click elsewhere closes it. The picker
lists paddlers across readable federated hosts from most to least recently used,
followed by unused paddlers in alphabetical order. The default stays preselected
without changing the list order. The default and recent-use order are stored on
the daemon the browser is connected to. Quick sends to another
host require `operate` access.

The `⋯` button in the composer's header sets the harness, model, effort,
permissions and browser profile for one message, starting from the paddler's own
settings. Such a message always starts a session of its own, whatever the paddler's
`session` policy: a running session keeps the settings it started with. That session
holds the message's thread, like one started by `@new-paddler-session:`. Neither
`paddler.md` nor the repository's most recently used profile changes. The choice is kept
with the unsent draft, for the paddler it was made for. On another host it needs `admin`
access, since it includes the permission mode.

Files can be attached (picker, paste, or drop; at most 10 files of up to 1000 MiB
each, of which at most 4 PNG/JPEG/GIF/WebP images of 10 MiB each). The browser
uploads each one to `POST /api/quick-send/uploads` (with `?hostId=` for a
federated paddler, which the browsed daemon relays to that host in 8 MiB
`quick_send_upload` chunks), then names them by `uploadId` in `quick_send`. They
are staged under `$TANDEM_HOME/quick-send/<id>/` until the item settles, since
the session that receives them is only known at delivery. A session that takes images then gets them as image blocks (kept as
workspace files as well when its workspace configures an upload directory);
other files, and images for sessions without image support, are saved as
uploads (in the session's scratch directory outside its repository, unless the
workspace configures an upload directory) and named in a note, as the prompt
bar does. Staging no
pending item owns is swept when the daemon starts.

A user message's context menu in a transcript offers "Send to paddler…", which queues
a copy of that message the same way: its text (quotes spelled out) as the quick send's
text and its images as attachments, to a paddler picked from the same list.

The full bus design includes these producers:
- a session goes idle or reaches `requires_action`
- a turn ends
- a message is received
- a script reports
- a timer fires
- an attention item is raised or resolved
- an inbound webhook arrives
- CI/PR status changes, via scripts

**Triggers** route events either to a paddler's inbox or to a direct action:
- wake or prompt a session
- run a script
- notify the user

Script `wakeAgent` becomes one trigger action. `wake.agentProfile` may name a paddler.
Delivery is durable before it is acknowledged, and is deduplicated by event ID.

**Loop guards.** Debouncing and coalescing, plus per-trigger fire budgets that reuse the
link budget concept. A trigger that keeps firing escalates to the user instead of looping.

**Timers** are stored separately from user-defined schedules. They are follow-ups an
paddler sets for itself ("check the embassy portal Friday").

**Inbound webhooks** stay off by default. When enabled, they use a dedicated token, an
idempotency key, and an allowlist of paddlers. They are reached over Tailscale or
federation, not an open port, because the daemon binds to localhost.

**Quiet by default.** A paddler's run that ends in `NO_REPLY`, or in a structured
"no change" result, produces nothing user-visible.

### Standing intents

An event-conditioned reminder, modeled on
[OpenClaw](https://docs.openclaw.ai/concepts/standing-intents):

- **Owner and creation.** Owned by a paddler. Created through an `intent` tool by an
  authenticated owner, either the user or the paddler acting for the user.
- **Match.** Event kind, field predicates, scope, and keyword groups. A group matches when
  all of its terms appear as whole tokens. Matching makes **no model call**.
- **Lifecycle.**
  `pending → armed → fired (cooldown) → armed … → done | expired | cancelled`. Defaults
  are a 24 h cooldown, 3 fires, and a 90-day expiry. Cancellation is explicit only, never
  inferred from conversation.
- **Actions.** `inject` (the default) adds a bounded hidden note to the paddler's next
  turn. `wake` (opt-in) puts an event in the paddler's inbox. Remembering something is
  kept separate from acting on it.

The first version uses keywords only.

**Semantic matching (later).** Add a non-generative "System One" judgment model as a
second stage behind the keyword and scope prefilter: P(event satisfies intent) for each
candidate, with a threshold. Keep the fire budgets, and store the probability with each
fire so the threshold can be tuned. Jev (TypeSafe AI) is hosted only, so event content
would leave the host. Open-weight options were researched on 2026-12-08; rankings move
weekly, and every score below is self-reported or from aggregators:

- Elephant-1 9B (MIT, abstain option) and GLiDE 9B (revenue-capped license). Both
  are rated at or above Jev. At Q4 they need about 6 GB (GLiDE 9B Q4_K_M GGUF is
  5.84 GB). Stock llama.cpp serves GLiDE as a text generator, and the probability
  head needs custom code. Elephant-1 now has a community Q4_K_M GGUF (5.6 GB) that
  llama.cpp serves on `/v1/systemone`; its author reports 28 of 32 answers matching the
  full model, and we have not tested it. The hosted model did well at sorting turn-ends
  ([roadmap § 3](roadmap.md#3-turn-end-triage)).
- Liquid d1-3B, for a CPU/edge tier. It has the best published small-model score, and
  it is the only candidate confirmed to serve calibrated probabilities from an official
  GGUF (`llama-server` exposes `/v1/systemone`), at about 2–3 GB. The license is not
  fully open.
- Encoder-sized ONNX models (Laya, Anarkali). These are usable only after fine-tuning on
  labelled Tandem events.

Run any candidate against labelled real events and record its decisions without acting on
them, before it is allowed to gate a wake. The same model could also rank the attention
queue.

## Patterns, not features

Work tracking, briefings, and the broker are **patterns** that paddlers
build from the shipped substrates, not daemon features. Tandem has no ticket model, no
broker toggle, and no broker panel, and none are planned. A new need gets a new recipe
before it gets new daemon code; daemon code is added only when a recipe cannot be built
or cannot be made safe from the substrates.

The building blocks:

| Substrate | What a pattern uses it for |
|---|---|
| Paddler (charter, memory, per-thread sessions) | The role: who owns the work and how it behaves. |
| Collections | Durable, queryable records: work items, delegations, routing tables. |
| Links and asks with `expectsReply` | Delegating to another paddler or session and getting the answer back. |
| Triggers, timers, standing intents | Waking up on events, deadlines, and follow-ups. |
| Attention feed (`request_attention`, `attention_list`) | Asking the user for a decision and reading local attention for a briefing. |
| Automation scripts | Polling outside systems (Jira, CI, mail) and waking a paddler. |
| Dashboards | Showing a paddler's collections to the user. |

**Cookbook.** The recipes live as skill markdown, so any agent can learn them without
reading daemon code. The cookbook ships with Tandem's bundled `tandem` skill
(`internal/agentskills/tandem/references/cookbook.md`, installed under
`~/.agents/skills/tandem/`). Each
recipe names the substrates, the collection shapes, the charter text, and the failure
modes. The first recipes:

- **Work tracking.** A paddler keeps open commitments in a collection, one record per item,
  with a status (for example inbox, next, doing, waiting, done), an owner, a typed waiting
  reason (*on user*, *on external party*, *until date*), and links to sessions, artifacts,
  URLs, and PRs. "Until date" items set timers. Boards are queries over the collection.
  The record shape belongs to the paddler, so each area can track work differently.
- **Attention briefings.** A paddler combines `attention_list` with its own work
  and delegation records to post a morning briefing and an end-of-day digest.
  Decisions that need the user now go to the rail as attention cards.
- **Delegation ledger.** One record per delegated request: who asked, who it went to, the
  thread, and its state. A timer chases replies that do not arrive.
- **Broker.** Below.

**Attention feed.** The daemon tracks requests that need the user, including session
attention cards, permissions, browser takeover, secret requests, and proposals. The
notifications rail is the live view and still routes each action to its source.
`attention_list` on `tandem-control` reads summaries of open items or resolved history
on the current daemon, or on another host that gives this one `view`; it cannot act on
them. Permission and secret requests have generic titles and no messages in the list, as do
private messages to the user. Source payloads are never returned, except the
[verdict](turn-triage.md) on a finished turn. Each host keeps its own history, and one listing covers one host. The parent-connected rail
shows readable remote attention live.

**Dashboards.** Each local paddler can pin one [artifact](artifacts.md#dashboards).
The **Dashboard** action opens its latest revision without needing a running
session. An approved automation script acting for that paddler can publish and
pin it without a model turn or chat card. The pinned view can read its paddler's
collections and other paddlers' shared collections through a read-only bridge;
collection changes invalidate the view's data without republishing. The
dashboard owns the layout, not the records. Ordinary artifact views, old
revisions, and downloads have no bridge.

## Broker

The broker is a paddler whose home is home-base and whose workspaces are all repos. It is
a charter, not a feature: everything it does goes through links, collections, timers,
and the MCP tools every paddler has.

- **Routing.** A request belongs to an existing paddler when one owns the area. The broker
  finds it in `messages_directory`, asks for a link with `messages_request_link` if it has
  none, and sends the request with `expectsReply`. Paddler-to-paddler links persist, so the
  user approves each pairing once.
- **Repos with no paddler.** The broker offers to create one. If the user agrees, it
  proposes a paddler stored in that repo (`home` set to the repo), parks the request in its
  delegation ledger, and checks the directory on a timer until the user approves the
  proposal. If the user declines, it handles the request itself or says which repo needs a
  session.
- **Supervision.** The control the broker has over another agent is the link the user
  grants. A link lets the broker message an agent; it cannot answer that agent's
  permission requests, which still come to the user. Which agents the broker watches, and
  what it last did for each, are records in its collections.
- **Summaries.** The broker reads the state agents report back over their links, not
  their transcripts.
- **Audit.** Every message the broker sends is in the message log, its reasoning is in its
  session transcripts, and charter and memory edits are git commits in its home.
- **Quota.** Tandem detects per-session rate limits, publishes `rate_limited`, and can
  auto-continue a session after the reset (`internal/session/rate_limit.go`). Holding or
  queuing work across an account is a broker recipe, not daemon logic.

## Stale session and worktree cleanup

This is independent of the broker and should ship first. It is a list of idle sessions
and worktrees showing:
- last activity
- whether the branch is merged
- unpushed commits
- disk usage

Actions are archive (optionally removing the worktree) and remove. The broker later uses
it to *suggest* cleanups.

**Status: shipped** as the "Clean up sessions & worktrees…" command. Archive closes a
session and keeps its transcript, so it can be resumed. A "Remove worktrees" toggle (on by
default) also removes an archived session's worktree; worktrees no open session uses are
removed directly. Removal always keeps the branch, and resuming recreates the worktree
from it. Commits count as safe when merged into the target branch or present on any
remote. Removing uncommitted files, commits that are neither, or submodule work requires a
confirmation listing exactly that work. Busy sessions and shared worktrees cannot be
removed. Protocol: [`ws-protocol.md`](ws-protocol.md).

## Channels and voice (later)

- **Channels.** The user becomes an addressable endpoint on the same message envelope
  ("human endpoints such as Telegram" in [`agent-messaging.md`](agent-messaging.md)). Replies route back by fixed
  rules; the model does not choose the channel. Unknown senders go through a pairing flow.
  Planning notes, including Gemini, Telegram, and ntfy: [`channels.md`](channels.md).
- **Voice.** A full-duplex voice model sits *in front of* the broker as a receptionist,
  not *as* the broker. Its tools: read the user's open work, add a work item, relay to the
  broker, read out and answer pending approvals. Realtime models trade reasoning depth
  for latency.

## Step 3 design

Decided 2026-12-09. The first cut covers the bus, four producers (session idle and
`requires_action`, turn end, message received, script report), triggers, timers, keyword
standing intents, and script wake moving onto the bus. Inbound webhooks and a CI/PR
producer come later.

### Events

An event is `{kind, id, at, fields, text, scope}`. `fields` holds flat string values that
predicates match exactly. `text` is what keywords match. Event IDs are deterministic, so
publishing the same event twice is a no-op.

| Kind | ID | Fields | Keyword text |
|---|---|---|---|
| `session_idle` | `<session>:<log seq>` | `sessionId`, `sessionName`, `repo`, `paddler` | session name |
| `session_requires_action` | `<session>:<reqId>` | same, plus `title` | session name, request title |
| `turn_ended` | `<session>:<promptId>` | same, plus `promptId`, `stopReason`, and `needsUser` (`true` or `false`) when published again with the [turn's verdict](turn-triage.md#turns-that-need-the-user) as `<session>:<promptId>:judged` | session name, stop reason |
| `message_received` | envelope ID | `to`, `from`, `messageKind`, `threadId` | message body (see scope) |
| `script_reported` | run ID, plus `/<thread>` for a named wake | `repo`, `script`, `outcome`, `wake`, `thread` (named wakes only) | script name, report context (first 4 KiB) |
| `timer_fired` | timer ID | `paddler`, `timerId` | timer note |
| `collection_changed` | `col:<paddler>:<collection>:<doc>:<revision>:<ms>:<op>` | `paddler`, `collection`, `docId`, `op` | collection name, document ID |
| `proposal_decided` | `proposal:<proposalId>` | `proposal` (`paddler` or `trigger`), `proposalId`, `name`, `outcome` (`approved` or `denied`), `proposerSession`, `proposerPaddler` | paddler slug or trigger name, outcome |
| `rate_limited` | `<session>:ratelimit:<limitId>` | session fields, plus `harness`, `resetAt` (RFC 3339 UTC, empty if unknown), `autoContinue` | session name, harness |
| `automation_job_broken` | `<jobId>:<runId>` | `repo`, `script`, `jobId` | detail (paused after repeated script load failures) |
| `automation_job_drifted` | `<jobId>:<frontmatter hash>` | same | detail |
| `automation_job_suppressed` | `<jobId>:<runId>` | same | detail (skip count, since when) |
| `automation_job_wake_failed` | `<jobId>:<runId>` | same | detail (who could not be woken, and why); once per distinct error until a wake gets through |
| `automation_job_events_failed` | `<jobId>:<seq>:<ms>` | same | detail (how many events its script gave up on, and the last error) |
| `automation_job_update` | opaque | same | detail (a new version of a [script that comes with Tandem](notification-policy.md#keeping-a-customized-copy-up-to-date) waits for the user, or conflicts with their changes) |
| `source_update_diverged` | `update:<repo>:<release>:<ns>` | `repo` (the source checkout), `release` | why it cannot fast-forward |
| `attention_raised` | opaque | `kind`, `subject`, `itemId`, `sourceRef`, `blocking` | none |
| `attention_resolved` | opaque | `kind`, `subject`, `itemId`, `sourceRef`, `blocking`, `resolution` | none |
| `turn_card_changed` | opaque | session fields, plus `promptId`, `change` (`read`, `replied`, `dismissed`, `replaced`), `cleared` (`true` or `false`) | session name |

`proposal_decided` is published once the user's approval or denial of a paddler or
trigger proposal is recorded; it is about the proposing session and its paddler, so a
paddler's `own` scope matches its own proposals. `rate_limited` is published once per
rate-limit incident Tandem detects in a session; turning auto-continue on or off, the
reset prompt and a manual prompt do not publish it again.

Attention events describe a local item's lifecycle. `blocking` is the string `true`
or `false`; the other fields are strings as well. Neither event contains a title,
message, or source payload. Session items carry session scope, while proposals about
a paddler can carry paddler scope. Federated attention does not replay remote events
into the parent's local history.

`turn_card_changed` says what happened to the card of a finished turn. `promptId` names the
turn whose reply the card showed, and is empty when no prompt started it. `cleared` is
`false` when the card stays, because its
[clearing rule](notification-policy.md#clearing-rules) asks for something else or the user
set a reminder on it. While a card stays, its first read and first reply are published, and
not later ones. `replied` includes answering the turn's request. `replaced` means a newer
turn's card took its place; a turn that says nothing keeps the earlier turn's card and
publishes nothing. Closing the session is only an `attention_resolved`, with `resolution`
`expired`. A turn the user watched end has no card, and so none of these events.

An event is journaled in `orchestration_events` only when some trigger, intent or script
subscription matches it, and its deliveries are written in the same transaction. An event
nothing matches is kept only in the log [other hosts read](#subscribing-to-other-hosts).

### Matching

Triggers, intents and [script subscriptions](#script-subscriptions) share one matcher, and
no model call is involved:

```yaml
kind: turn_ended                 # one kind, required
fields: { stopReason: end_turn } # exact equality; all must hold
scope: own                       # own | any | session:<id> | paddler:<slug> | repo:<abs path>
keywords: [[embassy, appointment], [visa]]  # OR of groups; a group is an AND of whole tokens, case-insensitive
```

For a paddler owner, `own` means events about the paddler itself or its sessions.
Message bodies count as keyword text only when the owner is the recipient or the user.

**Causation guard.** When a trigger or intent starts a turn, the events that turn
produces carry the chain of triggers and intents that led to it. A trigger never matches
an event whose chain contains itself, and an event with a chain longer than 3 is dropped.
Budgets are the backstop when the chain is lost, for example after a restart. A subscribed
script job is a link in the chain like a trigger: its runs pass the chain on to their
report, the collection documents they write, the messages they send, and the first turn of
a session they start.

### Triggers

A trigger is `{id, owner, name, match, action, debounceSec, maxPerHour, status}`. The owner
is a paddler slug or `user`.

- **Actions:**
  - `wake_paddler {slug, prompt}`: adds a `trigger_fired` inbox item.
  - `prompt_session {sessionId, prompt}`: queues a prompt on a live session; skipped if
    the session is gone.
  - `run_script {repo, script, args}`: runs through automation, with the script's own
    approval checks.
  - `notify {title, message}`: posts a notification card.
- **Proposal.** Agents propose triggers with the `triggers_propose` tool, which returns
  at once with status `proposed`. The proposal appears in the notifications rail. The user
  can review it, edit the spec, and approve or deny it. Statuses are
  `proposed → active ⇄ paused`, plus `escalated`. Denied proposals are deleted. Nothing
  fires until a human approves. Either decision publishes `proposal_decided`.
- **Replacement.** A proposal with `replaces: <triggerId>` changes one of the proposer's
  own approved triggers (not one declared in `paddler.md`). Approval updates that trigger
  in place in one transaction: it keeps its ID, status, fire history and pending window,
  and the proposal row is deleted. A target has at most one pending replacement; a newer
  proposal deletes the older one. Denial leaves the target alone. If the target was
  deleted before approval, approval fails and the proposal stays pending until denied.
  `proposal_decided` carries `replaces`.
- **Debounce.** Uses a trailing window, 30 s by default. Matches inside the window
  coalesce into one fire that lists up to 20 event summaries and a total count. Pending
  fires are durable.
- **Budget.** 6 fires an hour by default. A fire past the budget is not sent: the trigger
  becomes `escalated`, and the user gets a card with *Review triggers* and *Resume*.

### Script subscriptions

A `run_script` trigger passes fixed arguments, waits out a debounce window and has an
hourly budget, which suits occasional reactions. A script that handles every event of a
kind subscribes instead: its frontmatter lists matches under `events`, and each run
receives the events themselves. How to write one:
[`scripting-framework.md`](scripting-framework.md#events).

- **Approval.** The user approves the matches when the script is registered, and again
  when they, or the paddler the script acts for, change.
- **Owner.** A script whose `wake.agentProfile` is `paddler:<slug>` subscribes as that
  paddler: `own` means events about it, and it receives only the message bodies that
  paddler may read. Any other script subscribes as the user.
- **Queue.** Publishing an event writes it to `automation_event_queue` for each subscribed
  job, in the transaction that journals it. The scheduler starts a run about 2 seconds
  after the first event, with up to 50 events. A job has one run at a time, so events that
  arrive meanwhile go to the next one. Events with different causation chains go to
  separate runs. The queue survives restarts.
- **Retries.** A run that fails, cannot start, or takes longer than 10 minutes gets its
  events again after 30 seconds, 2 minutes, 10 minutes and 1 hour. The fifth and last
  attempt gives the script one event at a time, so one bad event does not take the others
  with it. Earlier failures wake no one; the last one wakes the script's agent.
- **Giving up.** Events that failed five times stay in the queue as failed, and the job
  raises `automation_job_events_failed`. *Run now* and registering the script again
  deliver them again. They are deleted after 30 days.
- **At least once.** An event is removed when its run succeeds, so a script can see one
  twice: after a failed run, or one cut off by a restart.
- **Pausing** a job drops its waiting events, and events published while it is paused do
  not reach it.

### Subscribing to other hosts

A script's match can name a `host`: another host's name or node ID, or `any` for this host
and every other one it can read. Without it, a match covers this host only. Triggers and
intents can't name a host.

- **Permission.** The other host decides: its [access policy](federation.md#controlling-hosts-above-and-beside-you)
  must give this host `view`. An agent invite never does.
- **Kinds.** Only what sessions, cards, scripts and jobs do: `session_idle`,
  `session_requires_action`, `turn_ended`, `rate_limited`, `attention_*`,
  `turn_card_changed`, `script_reported`, `automation_job_*` and `source_update_diverged`. A
  paddler's messages, timers, collections and proposals stay on their host.
- **Matching** happens on the subscribing host. `scope` defaults to `any`, and `own` is
  refused, because it means this host's paddler. `session:`, `paddler:` and `repo:` scopes
  refer to the other host.
- **Log.** Every host writes these events to `event_log`, matched or not, and keeps them for 7
  days, at most 10,000.
- **Delivery.** The other host only signals that its log has grown, and the subscribing one
  then reads from where it stopped. It also reads on connecting and every 5 minutes, in case
  a signal was lost. Its position is stored with the events it queued, so a dropped
  connection or a restart on either side loses nothing the log still has. From there the
  queue, retries and causation guard are the same as for local events.
- **Start.** The first subscription to a host starts at the end of its log. The position is
  shared by all scripts and dropped when none wants that host any more.
- **Gaps.** If the log no longer reaches back to that position, or the other host has a new
  database, each script subscribed to the host gets one `events_missed` event and reading
  goes on with what is left.

### Notification cards

Cards stay short: a title of at most 80 characters and at most two sentences, about 200
characters. Anything longer stays at its source. Each card has buttons that focus the
relevant UI: the source session, the paddler, or the triggers list. They are handled in
the browser, the same way as *Open adapters*.

### Timers

Paddlers set timers on themselves with `timer_set {at | in, note, session?}`, and manage them
with `timer_list` and `timer_cancel`. These tools are available only to the paddler's
sessions.

- **Limits.** At most 50 armed timers per paddler. A timer fires between 1 minute and
  1 year from now.
- **Firing.** A timer publishes `timer_fired` and always puts a `timer_fired` item in its
  owner's inbox. Fires due while the daemon was down happen at startup.
- **Session.** For a `per-thread` paddler, `session: "same"` wakes the session that set
  the timer and `"fresh"` starts a new one, which is told who set it. The default is
  `same` up to one hour ahead and `fresh` beyond that: by then the prompt cache has
  expired, and re-reading a long context costs several times a fresh start. Under the
  other policies the session policy decides.

### Standing intents

Paddlers create intents with `intent_create {description, match, action, cooldown?,
maxFires?, expiresIn?}`, and manage them with `intent_list` and `intent_cancel`. The user
can cancel any intent from the UI.

- **Lifecycle.** An intent is created `armed`:
  `armed → fired (cooldown) → armed … → done | expired | cancelled`. Defaults are a 24 h
  cooldown, 3 fires, and a 90-day expiry.
- **`inject`** queues a note of at most 500 characters. The paddler's primary receives it
  with its next prompt, whatever that prompt is, as an agent-only note like the paddler
  preamble. At most 10 notes are kept per paddler; when a new one would exceed that, the
  oldest is dropped.
- **`wake`** adds an `intent_fired` inbox item.

### Inbox and quiet runs

The paddler inbox now carries `message_received`, `trigger_fired`, `intent_fired`,
`timer_fired`, and `script_reported` items. A non-message item becomes one prompt to the
primary. The prompt is a short header naming the kind and the source, then the event
summaries, then "Reply NO_REPLY if nothing needs doing." If the turn's final reply is
exactly `NO_REPLY`, the turn is marked quiet: it raises no completed-turn notification
or unread marker.

### Script wake

Every finished automation run publishes `script_reported`. A wake profile written as
`paddler:<slug>` (`@tandem wake.agentProfile`, or `agentProfile` in `report()`) puts a
`script_reported` item in that paddler's inbox instead of spawning a profile session.
Any other value keeps today's spawn.

A report with `wakes: [{thread, context?}]` queues one item per entry, each on its own
thread of that script (`ScriptThread` with the name), so a per-thread paddler works each
in its own session and later reports naming the thread continue there. A failed run always
uses the script's own thread.

**Polling external systems.** Tandem has no Jira, GitHub, or mail producer. Poll with a
scheduled script that shells out to the CLI the user already authenticates (`twg`, `gh`),
compares against the state it saved last run, and calls `report({ wakeAgent: false })`
when nothing changed. Only a change wakes `paddler:<slug>`, with the diff as `context`.
The tandem skill (`~/.agents/skills/tandem`) has a worked example.

### Collections

A paddler keeps structured state in **collections**: named sets of JSON-object documents
in the daemon's store (`collection_docs`, keyed by paddler, collection, and document ID).
The `tandem-paddlers` MCP serves `collection_put`, `collection_patch` (shallow merge,
`null` removes a field), `collection_get`, `collection_delete`, `collection_list`, and
`collection_query` (field predicates via SQLite `json_extract`, ordering, offset
cursor). Every document carries a revision; `ifRevision` makes a write conditional, so
two writers cannot silently overwrite each other. There is no schema. Limits: 64 KB per
document, 10000 documents per paddler. Each write publishes `collection_changed`, so a
trigger or intent can react to it.

The tools act for the caller's paddler and refuse a session that belongs to none. Reads
(`collection_get`, `collection_list`, `collection_query`) take an optional `paddler` to
read another registered paddler's collections; writes only ever touch the caller's own,
and each cross-paddler read is logged. `collection_configure {collection, private}` lets
the owner hide a collection from other paddlers (stored in `collection_settings`, kept
while the collection is empty). Deleting a paddler deletes its collections and
settings; archiving keeps them readable. A
running automation script whose `wake.agentProfile` is `paddler:<slug>` acts for that
paddler; it reaches the tools through the ordinary repository tool grants. Collections
are local to their host and are deleted with the paddler. The UI has a read-only viewer
in the paddler's menu.

## Order

1. Stale session and worktree cleanup — shipped in v0.39.0.
2. Paddlers, with references renamed (`@session:`, `@paddler:`, `@new-repo-session:`) — shipped in v0.41.0.
3. Event bus, inboxes, timers, keyword standing intents, and collections. Script wake moves
   onto the bus — shipped.
4. The cookbook: work tracking, attention briefings, delegation ledger, broker.
   The broker paddler is the first user of these recipes.
5. Dashboards over paddler collections — shipped.
6. Channels ([`channels.md`](channels.md)): the user as a message endpoint, then a Gemini spike,
   then Telegram. Current work is in [`roadmap.md`](roadmap.md).
7. Voice. Semantic intent matching follows when there is data.

## Settled

- **No first-class tickets (2026-12-13).** Ticket systems are built from paddler
  collections (the work-tracking recipe), so the daemon has no ticket model and no ticket
  events.
- **The broker is a recipe (2026-12-13).** The daemon has no managed toggle, permission
  levels, broker panel, broker audit log, or account-level quota hold. Gaps are filled by
  recipes first, and by daemon code only when a recipe cannot work.
- **Work-tracking sync (2026-12-09).** Work tracking is in Jira, not GitHub issues. The
  first version has no sync in either direction; a Jira bridge via `twg` may follow.
- **Intent matching (2026-12-09).** The first version uses keyword matching only. A
  semantic matcher, and whether it may use a hosted model, is deferred.
- **Codex system prompt (2026-12-09).** Codex is the only other harness that matters.
  codex-acp 2.3+ accepts an append-mode prompt, so the fix is an upgrade rather than a
  fork. It is deferred because the user mostly runs omp; see
  [`backlog.md`](backlog.md#codex-paddler-context-as-an-appended-system-prompt).
