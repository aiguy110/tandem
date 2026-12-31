# Standing paddlers

A paddler is a long-lived role: a charter, a memory, an inbox, and whatever
wakes it. Sessions come and go; the paddler persists. Its files live in git:
`$TANDEM_HOME/home-base/paddlers/<slug>/` by default, or
`<repo>/.tandem/paddlers/<slug>/` for a role scoped to one project.

- `paddler.md`: YAML frontmatter, then the charter (markdown).
- `MEMORY.md`: durable notes, at most 12 KiB. Injected into each new session.
- `notes/`: longer durable detail (designs, histories, procedures), at most
  64 KiB per file. Sessions see only the note names; they read a note when the
  work needs it.

## Proposing one

`paddlers_propose {slug, paddlerMd, memoryMd?, home?, promote?, proposalId?}`
returns `{proposalId, status: "pending"}` at once. The draft appears in the
user's approvals rail. You cannot approve it.

- `slug`: lowercase letters, digits and hyphens, at most 48, stable.
- `home`: omit for home-base; an absolute repository path for a project role.
- `promote: true`: this session becomes the paddler's first primary on approval.
  It keeps its own transcript and context; it does not receive the charter.
- `proposalId`: revise your own pending draft. Pass the complete new texts. The
  card updates in place. Only the proposing session can revise, and only until
  the user approves or denies it. When the user asks for changes, do this rather
  than asking them to edit the draft in the card.

To revise your own charter from a paddler session, pass your current `slug` and
the complete replacement `paddlerMd`. Omit `home`, `memoryMd`, and `promote`.
Other paddlers' charters cannot be revised this way. The human reviews the diff
and approval updates `paddler.md` without changing `MEMORY.md`. Use the same
slug and `proposalId` to revise your pending draft. If `paddler.md` has changed
since you proposed it, read the new version and submit a new proposal instead.

To hear the decision, `intent_create` on `proposal_decided` with
`fields: {proposalId: "<id>"}`; it fires once the user approves or denies.

Do not write the files yourself, and do not ask for approval through other tools.

## paddler.md

```markdown
---
name: NAC migration shepherd
card: Tracks the Heidelberg v8 to v10 migration and chases blockers.
profile: claude-opus          # saved launch profile id or unique name; omit for the repo's most recent
permissionMode: acceptEdits   # the harness's permission mode id; omit for the profile's
workspaces: [/home/me/Projects/cloudnac, /home/me/Projects/nac-replica]
defaultRepo: /home/me/Projects/cloudnac
session: daily                # per-wake | daily | per-thread | persistent (default)
wake:
  schedules:
    - name: morning-sweep
      cron: "0 9 * * 1-5"     # five-field cron, or "every 2h"
      timezone: Europe/Berlin # optional; default is the daemon's local time
      note: Sweep open migration blockers; update MEMORY.md.
  triggers:
    - name: cloudnac-blocked
      match: {kind: session_requires_action, scope: "repo:/home/me/Projects/cloudnac"}
      # no action: wakes this paddler
---
# Charter

What the role is for, what "done" looks like, what it must never do,
and who to ask.
```

`sandbox: <name>` runs every session of the paddler in a container the user has
defined; see [sandboxes](sandboxes.md).

`quietHours` is accepted but not enforced yet.

### session policy

A wake is any inbox item (message, timer, schedule, trigger, intent, script
report).

- `persistent`: one primary forever; the user rotates it from the Paddlers panel.
- `daily`: a fresh primary at the first wake after local midnight.
- `per-wake`: a fresh primary per wake (a wake arriving while it is busy goes to
  the current primary).
- `per-thread`: one session per message thread, up to 3 running at once. A reply
  returns to the session that sent the original; an intent set inside a thread
  wakes that thread's session, and so does a timer due within an hour (later
  timers start a fresh session by default). Thread sessions close after 24 h idle and
  resume (or restart seeded with their history) when the thread continues.

Before rotating, the old primary gets one turn to save notes with the memory
tools.

### wake

`wake` declares what wakes the paddler. It goes live only when a human approves
the proposal, creates or registers the paddler, saves `paddler.md` in the UI,
or reverts it. Editing the file on disk does nothing until then.

**schedules**: at most 20. Each `{name, cron, timezone?, note}`.

- `name`: lowercase slug, unique.
- `cron`: five-field cron (`0 9 * * 1-5`) or `every <duration>` (`every 30m`).
  Runs must be at least 5 minutes apart.
- A due schedule puts a `timer_fired` item in the inbox whose prompt names the
  schedule and its note. Runs missed while the daemon was down collapse into
  one. A paused paddler's schedules hold.

**triggers**: at most 20. Each is a trigger spec as in `triggers_propose`
(`{name, match, action?, debounceSec?, maxPerHour?}`). An omitted action is
`wake_paddler` on this paddler. Declared triggers keep their status and
history across saves, can be paused in the UI, and are removed by deleting them
from the file.

A schedule is for "every morning look at X". Use a trigger for "when X happens
inside Tandem". For changes outside Tandem (Jira, GitHub, CI), see
[automation](automation.md).

## Event kinds for `match`

| kind | fields |
|---|---|
| `session_idle` | `sessionId`, `sessionName`, `repo`, `paddler` |
| `session_requires_action` | `sessionId`, `sessionName`, `repo`, `paddler`, `title` |
| `turn_ended` | `sessionId`, `sessionName`, `repo`, `paddler`, `promptId`, `stopReason`, `needsUser` (`true`, `false`; only with turn triage) |
| `message_received` | `to`, `from`, `messageKind`, `threadId` |
| `script_reported` | `repo`, `script`, `outcome`, `wake`, `thread` (named wakes only) |
| `timer_fired` | `paddler`, `timerId` |
| `collection_changed` | `paddler`, `collection`, `docId`, `op` (`created`, `updated`, `deleted`) |
| `proposal_decided` | `proposal` (`paddler`, `trigger`), `proposalId`, `name`, `outcome` (`approved`, `denied`), `proposerSession`, `proposerPaddler` |
| `rate_limited` | `sessionId`, `sessionName`, `repo`, `paddler`, `harness`, `resetAt` (RFC 3339 UTC or empty), `autoContinue` (`true`, `false`) |
| `automation_job_broken`, `automation_job_drifted`, `automation_job_suppressed`, `automation_job_wake_failed`, `automation_job_events_failed`, `automation_job_update` | `repo`, `script`, `jobId` |
| `source_update_diverged` | `repo` (Tandem's source checkout), `release` |
| `attention_raised` | `kind`, `subject`, `itemId`, `sourceRef`, `blocking` (`true`, `false`) |
| `attention_resolved` | `kind`, `subject`, `itemId`, `sourceRef`, `blocking` (`true`, `false`), `resolution` |
| `turn_card_changed` | `sessionId`, `sessionName`, `repo`, `paddler`, `promptId`, `change` (`read`, `replied`, `dismissed`, `replaced`), `cleared` (`true`, `false`) |

`fields` match exactly. `keywords` is a list of groups: any group matches when
all of its terms appear as whole words. `scope` is `own` (the default for an
paddler: events about itself and its sessions), `any`, `session:<id>`,
`paddler:<slug>` or `repo:<abs path>`. `script_reported.outcome` is one of
`succeeded_quiet`, `succeeded_wake_requested`, `failed`, `runner_failed`.

To wake only on turns that need the user, match `turn_ended` with
`fields: {needsUser: "true"}`. A decision model judges the agent's final reply, so
the match fires a few seconds after the turn ends. It never fires on a host
without turn triage, or for a turn that could not be judged.

`turn_card_changed` says what happened to a finished turn's card. `cleared` is
`false` when the card stays, because a script had it wait for a reply or
dismissal, or the user set a reminder on it. `replaced` means a newer turn's
card took its place. A turn the user watched end has no card, so don't rely on
this event to learn that they saw a turn.

Attention events carry only string metadata, not titles, messages, or
request payloads. Use `attention_list` to read local summaries. Session
attention has session scope; proposals about a paddler can carry paddler
scope. Use `scope: any` to include host-level attention.

A trigger fires at most 6 times an hour by default; past that it is escalated to
the user. Matches inside the debounce window (30 s) coalesce into one wake.

## While running as a paddler

- **Memory.** Never edit `MEMORY.md` or notes in your worktree. Use `memory_add`,
  `memory_patch` and `memory_remove`; each is a commit with your reason. Your
  session sees the memory snapshot from when it started. Keep entries short and
  point to a note for detail: `note_write {path, content, reason}` replaces a
  whole note (empty content deletes it), `note_read {path?}` reads one or lists
  them. A memory write that would exceed 12 KiB is rejected with the current
  contents. Make room by moving still-useful detail into a note and leaving a
  one-line pointer; remove only what no longer matters.
- **Timers.** `timer_set {at | in, note, session?}` for a one-off reminder (1 minute to
  1 year, at most 50). `timer_list` also shows the declared schedules. For a
  per-thread paddler, `session` is `same` (this session, with its context and
  message thread) or `fresh`; the default is `same` within an hour, else `fresh`.
  Pass `same` when a later follow-up belongs in this conversation. Write the note
  for a fresh session so that it stands on its own.
- **Standing intents.** `intent_create {description, match, action, cooldown?,
  maxFires?, expiresIn?}`. `inject` adds a short note to your next prompt;
  `wake` starts a turn.
- **More triggers.** `triggers_propose` adds a trigger outside `paddler.md`;
  the user approves it separately. To change one of these triggers, propose
  the complete new definition with `replaces: <triggerId>` (from
  `triggers_list`). Approval updates that trigger in place, keeping its ID,
  status and fire history, so the user does not have to delete the old one.
  Proposing again for the same trigger cancels your earlier pending
  replacement. If the old trigger was deleted meanwhile, approval fails; find
  out why before proposing a new trigger.
- **Collections.** Durable JSON documents for state that outgrows memory: a work
  queue, tracked tickets, a dedupe set. `collection_put {collection, id?, data,
  ifRevision?}` creates or replaces a document; `collection_patch {collection,
  id, merge}` sets top-level fields (`null` removes one); `collection_get`,
  `collection_delete`, `collection_list`. `collection_query {collection, where?,
  orderBy?, limit?, cursor?}` filters by field: `{"status": "open", "priority":
  {"gte": 2}}` with `eq`, `ne`, `lt`, `lte`, `gt`, `gte`, `in`, `exists`,
  `contains`; dotted names reach nested fields; `orderBy: "-priority"` sorts
  descending (`_id`, `_createdAt`, `_updatedAt` sort by metadata). Pass
  `ifRevision` to write only if nobody changed the document since you read it
  (`0`: only if it does not exist). Each write publishes `collection_changed`.
  Limits: 64 KB per document, 10000 documents per paddler. To read another
  paddler's collections, pass its slug as `paddler` to `collection_get`,
  `collection_list` or `collection_query`; only the owner can write.
  `collection_configure {collection, private: true}` hides one of your
  collections from other paddlers (they can neither list nor read it); the
  setting survives while the collection is empty. The user can browse
  them read-only from the paddler's menu (Collections…).
- **Nothing to do?** If a wake needs no action, reply exactly `NO_REPLY`. The
  turn is then quiet: no notification, no unread marker.
