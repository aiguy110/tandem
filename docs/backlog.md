# Backlog

Work that is understood well enough to describe but deliberately not built. Each entry
records what the feature is, why it was deferred, and what it would cost — so a future
reader can re-decide rather than re-derive.

Subsystem-local deferrals stay with their subsystem (`## Deferred` in
[`browser.md`](browser.md), [`spawn-and-workspaces.md`](spawn-and-workspaces.md)); this file
is for work that spans subsystems or was cut from a shipped feature. Work that has been
agreed and scheduled is in [`roadmap.md`](roadmap.md).

## Native (OS-level) notifications while the page is suspended

**What.** Post system-level notifications — "agent-3 finished its turn", "approval needed" —
that reach the phone when the Tandem tab is not merely backgrounded but fully suspended by
the OS.

**Status: deferred, and not currently recommended.**

**Why it came up.** Scoped alongside the chat audio player (Phases 1–3), whose requirement
was "keep the frontend connected to the daemon with the phone screen off." Playing audio
keeps the page alive, so the connection holds while a clip is playing; a silence keepalive
stretches that through idle gaps. Neither is indefinite — a fully frozen page has no live
WebSocket.

**Why it was dropped.** Web Push delivers a *notification*, not a *connection*. It cannot
carry transcript events or keep the client store in sync, so it does not satisfy the
requirement that motivated it. The most it achieves is prompting the user to unlock the
phone, at which point the existing reconnect-and-replay path does the real work. It is also
partly redundant with the in-app turn notifications Tandem already has
(`turnNotifications` in `ui/src/store.ts`, surfaced in the approvals rail).

**What it would cost.**

- A service worker (Tandem currently ships none) and a push subscription endpoint on the daemon.
- A VAPID keypair generated and persisted under `$TANDEM_HOME`.
- **Outbound traffic to a third-party push relay.** Web Push is daemon → Google/Mozilla/Apple →
  device; there is no direct path. For a daemon that otherwise binds `127.0.0.1` and talks
  only to the LAN, that is a genuine change in posture and the main open question.
- On iOS, Web Push requires the site be installed to the Home Screen as a PWA; it does not
  work in a plain Safari tab.

**Cheaper alternative worth trying first.** While the page *is* alive — foreground, or
backgrounded with audio playing — the Notifications API alone can post OS-level
notifications with no service worker, no VAPID keys, and no external relay. That covers most
of the practical value and stays entirely self-hosted. Only the truly-suspended case needs
the full Web Push stack.

**Decide before building:** is routing notification metadata through Google/Apple
infrastructure acceptable for a self-hosted tool?

## Shared browser: JavaScript dialogs are invisible to the user and block the agent

**Status: mostly done (2026-10-24); the remainder below is deferred.** See *JavaScript
dialogs* and *Bounded tool calls* in `docs/browser.md`.

**What.** When a page raises a JavaScript dialog (`beforeunload`, `alert`, `confirm`,
`prompt`) in a shared browser instance, the page stalls until something answers it. The
screencast does not show native dialogs, so the user saw a frozen page. Agent tool calls
hung.

**Seen.** Repeatedly on ceac.state.gov (DS-160). Clicking a radio button or changing a select
causes an ASP.NET postback, which fires a `beforeunload` dialog with an empty message.
Navigating away from a page with typed input does the same. On 2026-10-24 a
`browser_navigate` away from such a page hit the dialog and timed out after 60 s. The next
`browser_tabs` hung, most likely on a page-title evaluation that the blocked page never
answered and that Playwright MCP does not time out. The router's per-browser call lock then
queued every later call for that browser behind it indefinitely. The human viewer's CDP calls to the
page (`Page.enable`, screencast, input) timed out at the same time.

**Done.**

- The daemon watches every page for dialogs from the moment the page appears, shows them
  in the Browser pane with the page's own Accept/Dismiss choices, and lets the human answer
  without taking control.
- Agent browser tools fail fast while a dialog is open, saying which dialog and how to
  answer it. A call that opens a dialog returns as soon as the dialog appears.
  `browser_handle_dialog` answers through the daemon even when Playwright missed the
  dialog.
- Router calls are bounded (2 min of agent-held time). A wedged Playwright MCP child is
  restarted instead of blocking the browser forever.

**Deferred.**

- **Auto-accepting `beforeunload` for agent-initiated actions.** Not adopted: it can
  discard unsaved form input the user typed in the shared view. Revisit only as an explicit
  per-instance opt-in.
- **Dialogs that predate the watcher.** A dialog already open when the daemon attaches (for
  example after a daemon restart) cannot be seen or answered over CDP. The human must close
  the tab or restart the browser.
- **Attention rail.** A pending dialog is shown only in the Browser pane, not as an
  attention item.

## Automatic secret redaction in transcripts

**Status: proposed, not started.**

**What.** Find credentials that turn up in agent tool output and redact them before they
are stored in the event log or shown in the UI. Examples: a `docker inspect` that dumps
`TS_AUTHKEY=…` and `TANDEM_JOIN_TOKEN=…`, an `env` listing, a `.env` that was `cat`ed, a
bearer token echoed by `curl -v`. Redact both values that match known shapes (`hskey-auth-…`,
`ghp_…`, `sk-…`, AWS keys, JWTs, PEM blocks) and values of high-entropy
`*_TOKEN`/`*_KEY`/`*_SECRET`/`*PASSWORD*` assignments.

**Seen.** 2026-11-10: diagnosing a federated child running in a container, an agent ran
`docker inspect … {{json .Config.Env}}`. That put the container's Tailscale auth key and
federation join token into the transcript in plain text.

**Why it is not covered today.** The secret broker ([`secrets.md`](secrets.md)) keeps
*brokered* secrets out of transcripts, but it only recognizes values a user granted through
it during the current daemon lifetime. It does nothing for credentials an agent finds on
its own through ordinary shell tools.

**Decided: redact at ingest.** The raw value is never written to SQLite, so replay,
federation relays, history export, and backups never carry it. Debugging gives up the
ability to see the original value; that is the intended trade.

**Limits to state up front.**

- **Daemon redaction alone would not stop the model from seeing the secret.** ACP agents
  run their own tools and pass the results to their model before the daemon sees a
  `tool_call_update`. Daemon redaction protects what is persisted and displayed: SQLite,
  replay, the UI, federation relays, and exported or imported history. Keeping a secret
  out of model context needs redaction inside the harness. See *omp as Tandem's native
  agent* below, which would get both halves in one change for that harness.
- **False positives hide useful output.** Hashes, commit SHAs, and checksums look
  high-entropy. Matching on the variable name *and* the value's shape, plus a per-host
  allowlist, keeps this manageable.

**Open decisions.**

- Whether a detected secret should also raise a notification suggesting rotation.
- Whether to retroactively scrub existing event logs.

## omp as Tandem's native agent, with its transcript storage format

**Status: proposed, not started.**

**What.** Ship Oh My Pi (`omp`) as Tandem's default, first-party agent instead of one
catalog entry among several, and move Tandem's transcript storage toward omp's own
session format. Then the daemon and the harness would read and write one record of a
conversation, rather than Tandem keeping a parallel event log that it rebuilds from ACP
updates. Today that log is why restore loads the session through `session/load` and then
discards the replay ([`omp-acp-plan.md`](omp-acp-plan.md) §3.3).

**Why it came up.** Secret redaction (above). A redaction step inside omp's tool-result
path, writing to storage both sides share, would keep a detected secret out of the
model's context *and* out of Tandem's stored transcript in one implementation. With a
separate harness and daemon, those are two independent features. This is the only path
found so far that covers the model-context half for any harness.

**Relationship to existing work.** The ACP integration plan
([`omp-acp-plan.md`](omp-acp-plan.md)) and the `aiguy110/oh-my-pi` fork already carry
Tandem-specific omp changes, so the delivery mechanism exists. That plan assumes ACP
remains the boundary and Tandem keeps its own log. This item is the larger step past it.

**Costs and open questions.**

- Claude, Codex, and other ACP agents still need Tandem's own event log. Either two
  storage paths coexist, or omp's format becomes the general one and other agents'
  updates are written into it. Invariant 1 in `CLAUDE.md` (the daemon owns all state)
  has to survive either way.
- How much of the storage change can go upstream, versus living permanently on the fork.
  Upstream rules ([`omp-acp-plan.md`](omp-acp-plan.md), *Upstream contribution rules*)
  require a Discord discussion before architectural changes.
- omp's session format, its stability guarantees across releases, and how it handles
  forks, compaction, and subagents all need to be checked before committing to it. This
  entry has not verified any of them.
- Federation, history import, and full-text search all read Tandem's current schema.

## Codex paddler context as an appended system prompt

**What.** Give Codex paddler sessions their charter and memory snapshot as an appended
system prompt, as Claude and omp already receive them. Codex today gets a note with its
first turn instead, which a compaction the bridge doesn't report can drop.

**Status: deferred (2026-12-09).** The user mostly runs omp.

**Cost.** codex-acp 2.3 and later accept an append-mode ACP top-level `systemPrompt`
(not `_meta.systemPrompt`) and map it onto Codex's per-thread `developerInstructions`,
which survive compaction. No fork patch is needed. The work:
- Raise the `@agentclientprotocol/codex-acp` pin from `^1.8.0` to 2.x in
  `internal/runtimeinstall/runtime.go`, `runtime/package.json` and the lockfile.
- Send `systemPrompt: {mode: "append", content: [{type: "text", text}]}` for Codex on
  `session/new`, `session/load` and `session/fork`. Send it only when initialize
  advertises `systemPrompt`.
- Add `codex` to `acceptsSystemPromptAppend` (`internal/agentadapter/adapter.go`).

First check what else 2.x changes for Tandem's Codex handling; 2.0 changed the tool-call
contract. See also openai/codex#19045: after a cold resume with *changed* instructions,
the first turn can still use the old text.

## Paddlers and orchestration: loose ends from declared wake (v0.46.0)

**Status: deferred (2026-12-10).** Cut from the declared-wake, `request_attention`, and
Schedules-tab work so it could ship. Each item is small and independent.

### A proposal revised while its review modal is open is silently discarded

**What.** `PaddlerProposalModal` copies the draft into local state when it opens, and
Approve always sends that copy as `paddlerMd`/`memoryMd`. A revision the agent makes
with `paddlers_propose {proposalId}` while the modal is open updates the rail card,
but not the open editor, and approval overwrites the revision. The user approves what
they saw, but neither side learns that the revision was lost.

**Cost.** Give proposals a revision counter (or compare `updatedAt`). The modal shows
"the agent revised this draft" with *Load revision* when the store copy changes under it.
`paddler_proposal_resolve` carries the revision it was based on, and the daemon rejects
a stale one unless the user chose to keep their own edits.

### Attention queue and briefings need a design pass

**What.** `docs/orchestration.md`, "Attention queue and briefings", describes one ranked
"needs you" list plus morning and end-of-day digests. It is step 4 of that document's order. The
user wants to brainstorm its shape (what is ranked, how items expire, which channel each
kind of item uses, whether `request_attention` becomes one item type in it) before any
of it is built.

**Cost.** A design session first. The building blocks exist: the notification center,
approvals, escalated triggers, and attention cards.

### `quietHours` is parsed but not enforced

**What.** `paddler.md` accepts `quietHours` (`Manifest.QuietHours`, a free-form string),
but nothing reads it. Schedules, triggers, and inbox wakes fire at any hour.

**Cost.** Define the format (for example `22:00-07:00` plus an optional timezone) and
validate it at parse time like `wake:`. Decide what a wake during quiet hours does:
defer to the end of the window (as paused schedules already hold), or queue to the inbox
without starting a turn. Escalations and `request_attention` probably stay exempt.

### Automation UI does not show pending grant approvals

**What.** The Schedules tab shows each scheduled script's schedule, next run, wake
target, wake hold, recent runs with their output, and the session each wake spawned. It
does not show the pending tool-grant approval behind `awaiting_approval` skips. This is
the remainder of Phase 4 in [`scripting-framework.md`](scripting-framework.md).

**Cost.** Render a *Review grant* action on `awaiting_approval` runs. Optionally
broadcast automation changes the way the
orchestration snapshot is broadcast, so the tab updates live.

## Streaming chat completions across federated hosts

**What.** When a chat model runs on another host, stream its tokens back to the caller as
they are generated, the way a model on the caller's own host already streams.

**Status: deferred.** Federation commands (`federation.Service.Call`) are request/reply
only, so `inference_chat` generates the whole completion on the serving host and sends it
back in one reply (`docs/inference.md`). A caller that asked to stream receives that
reply as a single chunk followed by `[DONE]`.

**What it would cost.** The tunnel needs stream frames: a reply that arrives in several
correlated parts, with a final frame, and cancellation that reaches the serving host when
the caller disconnects. Hosts in between have to forward each part without buffering it.
Agent sessions would benefit first, since a long completion currently shows nothing until
it is done.
