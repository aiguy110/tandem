# Automation scripts and polling

Repository-owned TypeScript automations live in `.tandem/scripts/**/*.ts` (in a
product repo, or in `$TANDEM_HOME/home-base` for personal ones). Each run is a
short-lived Bun process with the repository root as its working directory and
ordinary host access: it can run `gh`, `twg`, `curl`, read files. It reaches
Tandem's MCP tools (browser and so on) only through grants the user approved.

- `scripts_run {path, args?}`: run a saved script now.
- `scripts_evaluate {source, args?, requestedTools?}`: run throwaway source.
- `scripts_preapprove {path, registerSchedule?}`: ask the user to approve the
  script's requested tools and, with `registerSchedule: true`, its schedule
  and events. Adding a file never activates anything. If the user has not
  decided after a few minutes it returns `status: "pending"`. The card stays
  open, also across a Tandem restart, and the decision arrives as a prompt:
  carry on or end your turn, and don't ask again.
- `scripts_unregister {path}`: remove a script's registered schedule and events (the file
  may already be deleted; past runs stay in history). Unregister before
  deleting or renaming a scheduled script.

## Frontmatter

```ts
/**
 * @tandem
 * name: jira-blockers
 * description: Wake the NAC shepherd when a migration blocker changes.
 * schedule:
 *   cron: "every 15m"
 *   timezone: Europe/Berlin
 *   concurrency: skip
 * wake:
 *   agentProfile: paddler:nac-migration-shepherd
 *   prompt: Jira blockers changed since the last poll. Triage the changes in context.
 */
```

`wake.agentProfile` is either a saved launch profile (each wake spawns a new
session) or `paddler:<slug>` (the run lands in that paddler's inbox as a
`script_reported` item; nothing is spawned). A paddler on another federated
host is `paddler:<host>/<slug>`, with `<host>` as in an `@paddler:<host>/<slug>`
reference; that host must grant this one the operate level. A failed run also
goes to the wake target, so the paddler hears when its poller breaks. A
scheduled run that fails exactly as the run that last woke the target (same
exit code and stderr, numbers and IDs aside) does not wake it again for 6
hours; a different error wakes it at once. Every report of one script reaches
a per-thread paddler on the same thread, so its runs share one session, unless
the report names its wakes (see [Reporting](#reporting)).

A script acting for a local paddler (`wake.agentProfile: paddler:<slug>`) may
request `tandem-messages.messages_directory` and
`tandem-messages.messages_send`. It sees the directory as that paddler and
sends plain messages from it, over the paddler's own links, to paddlers only
(`@paddler:<host>/<slug>`, not sessions, not its own paddler). It cannot
request links or ask; replies go to the paddler. A script with no paddler can
only read the directory.

Edits to a script take effect on its next run, unless it declares `approval: source`.
Then every version needs the user's approval, and the last approved one keeps running
until they allow the next:

- Test a change with `scripts_evaluate`; `scripts_run` refuses a version that is not
  approved. Then call `scripts_preapprove`, with `registerSchedule: true` if the script
  has a schedule or events. The user sees the diff. Denied means nothing changed.
- You can propose from your worktree. Once allowed, the version runs at once, before you
  merge. Merge the same text, or the main checkout's file shows up as a change to review.
- The script must be one self-contained file: imports by path are refused, packages are
  fine.
- Adding the declaration to a script that already runs stops it until the first
  approval, so get the approval before merging. Removing it needs approval too.
- Use it when the user wants to agree to what a script does, for example because it
  decides what they get to see. Don't add or remove it on your own.

A saved script can keep files between runs in the directory `TANDEM_STATE_DIR`
(environment variable; one per script, not set by `scripts_evaluate`).

The schedule, events and wake target are copied when the job is registered. After
editing them in the frontmatter, register again with `scripts_preapprove
{path, registerSchedule: true}`; until then the old values apply, and the
job shows as *out of date* and raises an `automation_job_drifted` alert.

If the script or its repository cannot be loaded (deleted, renamed, or
frontmatter that no longer validates) on 3 scheduled occurrences in a row, the
scheduler pauses the job and raises `automation_job_broken`. If a wake session
stays open and keeps suppressing runs for 6 hours, it raises
`automation_job_suppressed`; after 12 hours the wake stops suppressing and
scheduled runs resume even if the session is still open. If a run cannot reach
the agent it wakes (its paddler was deleted, its host is offline), the job
raises `automation_job_wake_failed` and later failing runs try again; the alert
clears once a wake gets through. `automation_job_events_failed` is covered under
[Running on events](#running-on-events), and `automation_job_update` means an update to a
script that comes with Tandem [waits for the user](#changing-how-notifications-behave).
The user can also
*Run now* from the Schedules tab, which ignores pause and suppression. Each
alert is a bus event (fields `repo`,
`script`, `jobId`) and an attention card. Repeated identical skips are kept as
one run row with a count, and runs older than 30 days that woke nobody are
pruned.

## Changing how notifications behave

`notification-policy.ts` in the home base (`$TANDEM_HOME/home-base/.tandem/scripts/`)
comes with Tandem. It decides how the cards of finished turns are sorted, summarized and
cleared. When the user wants that to work differently, change this script rather than
writing another one:

1. It is on unless the user paused or unregistered it. They turn it on again under
   **Orchestration > Schedules > notification-policy**.
2. Work in a session in the home base repository. The bins' rules, the summary
   instructions and the model names are at the top of the file.
3. Test with `scripts_evaluate`, then propose with `scripts_preapprove {path,
   registerSchedule: true}`. The approved version keeps running until the user allows
   yours. Commit it.

Tandem merges its own updates to the script into the user's copy and asks before a merged
version runs. If they conflict, the user's copy keeps running and a card offers an
agent to review the upgrade. To resolve a conflict, merge
the branch `tandem/shipped` in the home base, resolve the conflict in favor of the user's
changes, and propose the result the same way.

## Running on events

A script can run when something happens in Tandem, instead of or as well as on
a schedule:

```ts
/**
 * @tandem
 * name: turn-log
 * tools:
 *   - name: tandem-paddlers.collection_put
 *     reason: Records each finished turn.
 * events:
 *   - kind: turn_ended
 *     scope: any
 * wake:
 *   agentProfile: paddler:heimdall
 */
import { events, tools } from "tandem:runtime";

for (const e of events) {
  await tools["tandem-paddlers"].collection_put({
    collection: "turns", id: `${e.fields.sessionId}.${e.fields.promptId}`,
    data: { session: e.fields.sessionName, at: e.at },
  });
}
```

- `events` lists at most 10 matches, each `{kind, fields?, scope?, keywords?, host?}`,
  all but `host` as for a trigger ([paddlers](paddlers.md)). With `wake.agentProfile:
  paddler:<slug>` the script subscribes as that paddler: `own` (the default
  scope) is that paddler's events, and other paddlers' message bodies arrive
  as an empty `text`. Otherwise it subscribes as the user.
- Register with `scripts_preapprove {path, registerSchedule: true}`. The user
  approves the events, and again whenever they or the paddler change.
- Each run gets an array of `{kind, id, at, fields, scope, text, attempt}`: up
  to 50 events, gathered for about 2 seconds. One run at a time. In a run
  started another way `events` is empty.
- Exit 0 means all of them were handled. If the run fails, they are delivered
  again after 30 s, 2 min, 10 min and 1 h. So make handling an event twice
  harmless, for example by keying what you write on `id`. Catch what is
  pointless to retry.
- After five attempts Tandem gives up on the event, wakes the script's agent
  and raises `automation_job_events_failed`. *Run now*, or registering the
  script again, delivers the given-up events again.
- A run ends after 10 minutes. An open wake session does not hold event runs
  back.
- Events the script itself caused do not come back to it: its report, the
  documents it writes, the messages it sends, and the first turn of a session
  it wakes.
- A paused job loses its waiting events and those published meanwhile.

**Other hosts.** `host` in a match is another host's name, or `any` for this
host and every other one it can read. That host must give this one `view`
access. It shares what sessions, cards, scripts and jobs do, not messages,
timers, collections or proposals. Scope defaults to `any` there, and `own` is
refused.

- An event of another host has `host` (its ID) and `hostName`; a local one has
  neither. Pass `host` on to `turn_read`, `turn_mark_handled` and
  `attention_list`, and key stored rows on host and session ID together.
- Events wait on their host while it is disconnected and arrive afterwards, for
  up to 7 days. Beyond that you get an `events_missed` event, with no fields and
  without asking for it: read `attention_list {host}`, where an open finished
  turn has its session in `subject` and a `promptId`.
- A new subscription starts now; it does not receive earlier events.

Use a trigger with `run_script` for an occasional reaction that needs no event
data; subscribe when the script must see every event.

### Reading the turn behind an event

Events carry no transcript text. Request `tandem-control.turn_read` in `tools`
to read a turn on this host, or on another with `host`. Only scripts have this tool:

```ts
const { structuredContent: turn } = await tools["tandem-control"].turn_read({
  sessionId: e.fields.sessionId, promptId: e.fields.promptId,
});
```

`turn` is `{sessionName, startedAt, endedAt, ended, finalReply, entries, triage?}`.
`triage` is Tandem's own judgement, `{bin, score, needsUser}` with `bin` one of
`blocked`, `needs_decision`, `next_steps`, `question_answered`, `task_done` or
`waiting`. It comes some seconds after the turn ends: also subscribe to
`turn_ended` with `fields: {needsUser: "true"}` and `"false"` to run once it is in.
Entries are in order, with `type` `prompt` (`text`, `from`, `threadId`), `reply`
(`text`), `tool_call` (`title`, `kind`, `status`, `input`, `output`) or `error`
(`text`). `toolChars` limits each tool input and output (default 2000, 0 to leave
them out, at most 20000); `truncated` marks what was cut. The automation audit
keeps the call and turn reference, not the returned transcript.

### Posting a notification

Request `tandem-control.notification_post` in `tools`:

```ts
await tools["tandem-control"].notification_post({
  key: "digest", title: "Nightly checks", message: "6 updates, 2 need you",
  link: { dashboard: "heimdall", params: "view=needs-you" }, score: 1,
});
```

`score` (0–1, optional) is how much the card needs the user, on the scale of
`triage.score`. With 1 it sorts above every finished turn; without it the card
sits at the bottom. Reserve high scores for posts the user must act on.

The same key replaces this script's card in place, across runs and daemon restarts.
Opening or dismissing clears it until the next post. Use a pinned `dashboard` with
optional query-string `params`, or `{sessionId}` for an open session on this host.
External URLs aren't accepted. Post before marking covered turns handled.

### Marking a turn handled

`tandem-control.turn_mark_handled` moves a finished turn's card from the user's
notifications to a **Handled** list, which shows your script's name and the
reason, with an undo. Use it only once the user can find what the turn said
elsewhere, or does not need it. Do it last, so a run that fails partway leaves a
duplicate instead of hiding something:

```ts
const { structuredContent: mark } = await tools["tandem-control"].turn_mark_handled({
  sessionId: e.fields.sessionId, promptId: e.fields.promptId,
  reason: "Summarized on the dashboard", coveredBy: { dashboard: "my-paddler" },
});
```

`coveredBy` is optional: a paddler's pinned dashboard, or `{sessionId, promptId}`
of a turn in another session. While that turn has a card, the covered one is
shown folded under it instead of in the Handled list. `mark` is `{handled, why}`.
`handled` is false, with no error, when there is nothing to mark: the user read
the turn or undid an earlier mark, or a newer turn replaced it. A paddler's
sessions have the tool too.

For a turn on another host add `host`; that host must give this one `operate`
access. `coveredBy` still means something here unless it has its own `host`.

### Setting a turn's card

`tandem-control.turn_card_set` decides how a finished turn's card looks in the
user's notifications, and what clears it. Only scripts have it, for turns on
this host. Use it when the user wants turns sorted, summarized or kept
differently:

```ts
const { structuredContent: card } = await tools["tandem-control"].turn_card_set({
  sessionId: e.fields.sessionId, promptId: e.fields.promptId,
  bin: "needs_decision", summary: "Pick a region for the backup", clearOn: "reply",
});
```

Give at least one of `bin` (a `triage.bin` value), `score` (0 to 1, higher comes
first), `folded`, `summary` (240 characters), `detail` (600 characters, which the
user opens under the summary) and `clearOn`. Fields left out keep their value.
The user's own corrections win over yours.

`clearOn` is `read` by default: the card goes once the user reads the turn. With
`reply` it stays until they reply to the session, with `dismiss` until they
dismiss it. Those cards also survive newer turns the user didn't start, so use
them only for something the user has to answer. `card` is `{updated, why}`;
`updated` is false, with no error, when the turn has no open card any more.

To learn when the user reads, replies to or dismisses the card, or a newer turn
replaces it, subscribe to
[`turn_card_changed`](paddlers.md#event-kinds-for-match).

### Calling models

Every run has `TANDEM_INFERENCE_URL` and `TANDEM_INFERENCE_KEY`, with no grant
needed. `GET /models` lists what is available, with its `kind`. Chat models are at
`/chat/completions`. A decision model answers questions about a text with
probabilities, which is cheaper and steadier than asking a chat model to
classify:

```ts
const res = await fetch(`${process.env.TANDEM_INFERENCE_URL}/systemone`, {
  method: "POST",
  headers: { Authorization: `Bearer ${process.env.TANDEM_INFERENCE_KEY}` },
  body: JSON.stringify({
    model: "elephant-1", // an ID of kind "decision"
    state: { reply: turn.finalReply },
    questions: {
      failed: { type: "noul", instructions: "Does reply say that something failed?" },
      topic: { type: "choice", instructions: "What is reply about?",
        criteria: { build: "Building or testing.", other: "Anything else." } },
    },
  }),
});
if (!res.ok) throw new Error(`decision: ${res.status} ${await res.text()}`);
const { answers } = await res.json();
// answers.failed.noul: probability of yes. answers.topic.choice, .probabilities
```

## Reporting

```ts
import { report } from "tandem:runtime";

report({ wakeAgent: false });                         // nothing to do: quiet
report({ wakeAgent: true, context: { changed } });    // wake, with JSON context
```

The last `report()` wins; no report means `wakeAgent: false`. Keep `context`
small: it lands in the woken agent's prompt, and trigger keyword matching sees only
its first 4 KiB.

### Several wakes from one run

```ts
report({ wakeAgent: true, wakes: [
  { thread: "2.3", context: { item: "2.3", why: "ready" } },
  { thread: "3.4", context: { item: "3.4", why: "ready" } },
] });
```

Each entry is a separate inbox item on its own thread, so a per-thread paddler
works each in its own session, at the same time (up to its inbox limit of three).
A later report that names the same thread continues in that session. Use it when
one script hands out independent pieces of work.

- `wakes` needs a `paddler:` wake target. At most 8 entries. `thread` is unique
  in the report: 1-64 letters, digits, `.`, `_`, `/`, `-`.
- `context` defaults to the report's `context`.
- A failed run ignores `wakes` and goes to the script's own thread.
- `messages_directory`, called by the paddler's script or sessions, lists the
  threads each of the paddler's sessions holds as `threads`. A named wake's
  thread ends in `<script path>:<name>`, so a script can see whether an
  item's session is `working` or `idle`.

## Polling an external system

Tandem has no Jira, GitHub or mail producer. Poll with a scheduled script:

1. Query with the CLI the user already authenticates (`twg`, `gh`).
2. Reduce the result to the fields that matter, and compare it with the snapshot
   saved by the previous run.
3. Save the new snapshot. If nothing changed, `report({ wakeAgent: false })`.
   Otherwise wake the paddler with just the diff.

The paddler then wakes only on change, and polling every few minutes costs no
model turns. Prefer this to a paddler `wake.schedules` entry that asks the
agent to go and look, which spends a turn every time.

Keep snapshots outside the repository so they never show up as changes, e.g.
under `~/.cache/tandem-polls/`.

### Jira (twg)

```ts
/**
 * @tandem
 * name: jira-blockers
 * description: Wake the NAC shepherd when a migration blocker changes.
 * schedule:
 *   cron: "every 15m"
 *   concurrency: skip
 * wake:
 *   agentProfile: paddler:nac-migration-shepherd
 *   prompt: Jira blockers changed since the last poll. Triage them.
 */
import { report } from "tandem:runtime";
import { $ } from "bun";
import { mkdir } from "node:fs/promises";
import { homedir } from "node:os";

const jql = 'project = NAC AND labels = migration-blocker AND statusCategory != Done';
const out = await $`twg jira workitem query --jql ${jql} --fields summary,status,updated --limit 100 -o json --output-summary none`.json();
const now: Record<string, string> = {};
for (const i of out.data.issues) now[i.key] = `${i.status.name} | ${i.updated} | ${i.summary}`;

const dir = `${homedir()}/.cache/tandem-polls`;
const file = Bun.file(`${dir}/jira-blockers.json`);
const before: Record<string, string> = (await file.exists()) ? await file.json() : {};
await mkdir(dir, { recursive: true });
await Bun.write(file, JSON.stringify(now));

const changed = Object.keys(now).filter((k) => before[k] !== now[k]).map((k) => `${k}: ${now[k]}`);
const gone = Object.keys(before).filter((k) => !(k in now));
if (changed.length === 0 && gone.length === 0) {
  report({ wakeAgent: false });
} else {
  report({ wakeAgent: true, context: { changed, resolvedOrRemoved: gone } });
}
```

### GitHub deployments (gh)

```ts
const runs = await $`gh run list --repo acme/app --workflow deploy.yml --limit 10 --json databaseId,status,conclusion,headBranch,url`.json();
const failed = runs.filter((r: any) => r.status === "completed" && r.conclusion === "failure");
// Compare failed[].databaseId with the saved snapshot as above; wake only on new failures.
```

### Notes

- A run that exits non-zero, or whose CLI is no longer logged in, is a failed
  run. It reaches the paddler, which can call `request_attention` to ask the
  user to log in again.
- The first run has no snapshot, so it reports everything once. To avoid that,
  write the snapshot and report quietly when `before` is empty.
- Runs at most every 5 minutes are plenty for tickets; use `concurrency: skip`
  so a slow CLI call does not pile up runs.
- A script whose `wake.agentProfile` is `paddler:<slug>` may keep its state in
  that paddler's collections instead of a snapshot file: declare the tools
  (`tandem-paddlers.collection_query`, `tandem-paddlers.collection_put`, …) in
  `tools` like any MCP tool, and they act on that paddler's documents. The
  paddler then sees the same documents, and a trigger or intent on
  `collection_changed` can react to the script's writes.
