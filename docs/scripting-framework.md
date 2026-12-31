# Script automation framework proposal

## Goal

Give agents a durable TypeScript automation surface, inspired by Hermes, for
repository-owned scripts, scheduled checks, and intentional agent handoffs.
Scripts run on Bun, may use ordinary Node.js-compatible APIs, and may also call explicitly granted MCP
tools through Tandem. Tandem records each run and exposes its stdout, stderr,
exit code, reports, tool-call audit trail, and any agent it wakes.

Saved scripts live beneath the repository root at:

```text
.tandem/scripts/**/*.ts
```

Adding a file does not activate its schedule. An agent or user must explicitly
preapprove and register it.

## Trust and security model

Scripts are trusted repository code, comparable to a shell script, package
script, or build tool. A script runs as an ordinary program with the operating
system access of the Tandem process. It may use the filesystem, environment,
network, child processes, installed packages, and unrestricted local imports.
Tandem does not sandbox or hash the script or its dependency graph as a security
boundary.

MCP grants control only access to Tandem-brokered tools. They do not restrict
what a script can do through Node.js, a child process, or another locally
available interface. The approval UI must state this distinction explicitly.
Users who require host isolation should run Tandem, or the relevant workspace,
inside a container or virtual machine.

The daemon still resolves saved-script paths beneath `.tandem/scripts`, rejects
path traversal and symlink escapes, and avoids exposing reusable daemon
credentials to child processes. Those are integrity protections for Tandem's
script interface, not an OS sandbox.

## Principles

1. **Repository-owned automation.** Scripts, descriptions, requested MCP tools,
   schedules, browser selection, and default wake behavior are reviewable with
   the repository.
2. **Explicit repository-scoped MCP grants.** A user approves requested MCP
   capabilities for a repository. A script edit does not revoke existing
   grants, but a newly requested tool requires approval.
3. **Ordinary TypeScript.** Scripts have normal host access, imports, package
   resolution, arguments, stdout, stderr, and exit behavior.
4. **Explicit scheduling.** Committing frontmatter never silently creates or
   changes a durable job. Registration and synchronization are deliberate.
5. **Intentional wakeups.** A successful script can request an agent handoff
   using structured context. Script failure is represented separately.
6. **Daemon-owned history.** Jobs, runs, grants, tool calls, browser clones, and
   wake relationships survive UI reconnects and daemon restarts.

## Architecture

```text
Agent direct MCP calls ─┐
                       ├─ ToolRegistry ─ grants / schemas / audit / browser
TypeScript MCP calls ──┘
                              ▲
                              │ short-lived authenticated local RPC
                    ScriptRunner (ordinary Node process)
                       │       │             │
                 stdout/err  report()   process exit
                       └───────┴─────────────┘
                                  │
                     invoking agent or Scheduler
                                  │
                      optional agent wake / recovery
```

`ToolRegistry` is a Go daemon service. A tool declaration includes its name,
JSON schema, availability predicate, authorization rules, and invocation
handler. Direct MCP calls and script-originated MCP calls share the same
registry, validation, implementations, and audit path.

For every invocation, Tandem starts a short-lived Bun process, which runs the
TypeScript directly; a preload plugin resolves the `tandem:runtime` import. The child inherits the normal process environment,
uses the repository root as its working directory, and receives a per-run local
RPC endpoint plus a short-lived token restricted to that repository, run, and
approved MCP tool set. The token is not a reusable daemon credential.

## Script frontmatter

A saved script may begin with YAML in a leading `@tandem` documentation block:

```ts
/**
 * @tandem
 * name: gmail-reply-watcher
 * description: Check whether a reply of interest has arrived.
 * tools:
 *   - name: tandem-playwright.browser_find
 *     reason: Search the authenticated inbox for a matching reply.
 *   - name: tandem-playwright.browser_snapshot
 *     reason: Capture the matching message for the awakened agent.
 * browser:
 *   snapshot: gmail-authenticated
 * schedule:
 *   cron: "every 5m"
 *   timezone: America/New_York
 *   concurrency: skip
 * wake:
 *   agentProfile: inbox-triage
 *   prompt: Review the detected message and decide what to do next.
 *   suppression: until_closed
 */
```

The fields are:

- `name` and `description`: display metadata.
- `tools`: MCP tool names plus script-authored reasons shown during approval.
- `approval`: `source` makes the user approve every version of the script before it
  runs (see [Approving a script's source](#approving-a-scripts-source)). Left out, an
  edit takes effect on the next run.
- `browser.snapshot`: a named immutable browser-state snapshot to clone per run.
- `schedule`: an optional cron expression, timezone, and concurrency policy.
- `events`: the bus events that run the script, as a list of at most 10 matches (see
  [Events](#events)).
- `wake.agentProfile`: the default profile for intentional wakeups and failure
  recovery.
- `wake.prompt`: the base prompt supplied to a woken agent.
- `wake.suppression`: controls when a prior wake stops suppressing scheduled
  ticks. `until_closed` (the default) waits until the agent is explicitly
  closed; `while_active` preserves the older behavior and only suppresses while
  the agent is working or blocked. Either way a wake stops suppressing 12 hours
  after it happened.

Reasons are explanatory, untrusted script text. The approval UI separately
shows Tandem's normalized description of each capability. Frontmatter does not
describe or restrict general host permissions because the script already has
ordinary programmatic access.

## TypeScript runtime

The generated `tandem:runtime` module exposes typed MCP tools and `report()`:

```ts
import { tools, report } from "tandem:runtime";

const matches = await tools["tandem-playwright"].browser_find({
  text: "Polar Ice Air",
});

if (matches.length === 0) {
  report({ wakeAgent: false });
} else {
  report({
    wakeAgent: true,
    context: {
      matchCount: matches.length,
      summary: "A reply from Polar Ice Air was found.",
    },
  });
}
```

`report()` accepts either of these shapes:

```ts
type ScriptReport =
  | { wakeAgent: false; context?: JsonValue }
  | {
      wakeAgent: true;
      agentProfile?: string;
      context?: JsonValue;
      // One wake per named thread; paddler targets only.
      wakes?: { thread: string; context?: JsonValue }[];
    };
```

For `wakeAgent: true`, `agentProfile` overrides `wake.agentProfile` for that
report only. If it is omitted, Tandem uses the frontmatter default. Tandem
validates the selected profile before spawning. A wake request with neither an
override nor a frontmatter default fails as an invalid wake request; it does not
silently choose an arbitrary agent.

```ts
report({
  wakeAgent: true,
  agentProfile: "security-review",
  context: {
    finding: "Unexpected OAuth scope appeared",
    severity: "high",
  },
});
```

The last successfully emitted report is authoritative. If no report is
emitted, the default is `wakeAgent: false`. Ordinary stdout is never parsed as
the public report protocol, even if the internal transport uses a reserved
record format.

When an agent is awakened, it receives the configured prompt, structured report
context, repository and script path, run ID, stdout, stderr, and the run's live
browser clone when one exists.

## Run outcomes and wake semantics

Intentional handoff and process failure are distinct:

| Process result | Report | Meaning |
|---|---|---|
| Exit `0` | absent or `wakeAgent: false` | Successful quiet completion |
| Exit `0` | `wakeAgent: true` | Successful condition-of-interest handoff |
| Non-zero | any | Script failure and recovery path |

A non-zero exit never becomes an intentional report wake, even if the script
emitted `wakeAgent: true` first. If the script has `wake.agentProfile`, Tandem
starts that default profile in recovery mode with the exit code, stdout, stderr,
run metadata, and configured prompt. The per-report profile override does not
apply to a failed process because its report was not successfully completed. If
there is no default wake profile, Tandem records and surfaces the failure
without spawning an agent.

Runner startup failures, invalid reports, MCP authorization errors,
cancellation, and daemon shutdown are recorded separately from an intentional
non-zero script exit where possible. The proposal adds no configurable time,
memory, output, or tool-call limits in the first implementation. Explicit
cancellation and unambiguous terminal run states are still required.

## Repository-scoped MCP grants

An approval belongs to Tandem's stable repository record, not a worktree,
remote URL, individual script hash, or agent session. The canonical repository
identity should be backed by its Git common directory so worktrees share the
same grants and changing a remote does not silently change identity.

When a script requests tools the repository has not been granted, Tandem shows
one combined approval with:

- repository identity and script path;
- every newly requested MCP tool;
- each script-authored reason;
- Tandem's normalized capability description; and
- the requested browser snapshot, when applicable.

Approval adds those capabilities to the repository grant set. Any script in the
same repository may then use them. Editing code or removing tool declarations
does not invalidate existing grants. Adding a newly required tool blocks the
run until that capability is approved. Tandem may retain the source hash for
audit and display “changed since reviewed,” but the hash is not the permission
identity.

The runner token and generated tool bindings contain only the intersection of
the script's requested tools and the repository's grants. Undeclared or
ungranted MCP calls fail even when the repository has granted that capability
for a different requested context. Tool calls pass through `ToolRegistry` for
schema validation, availability checks, browser binding, audit records, and
tool-specific safeguards.

## Agent-facing API

Agents receive three script operations:

```ts
scripts.run({
  path: ".tandem/scripts/check-inbox.ts",
  args?: string[],
});

scripts.evaluate({
  source: string,
  args?: string[],
  requestedTools?: Array<{
    name: string;
    reason: string;
  }>,
  browserSnapshot?: string,
});

scripts.preapprove({
  path: ".tandem/scripts/check-inbox.ts",
  registerSchedule?: boolean,
});
```

`run` resolves a repository-relative saved script, validates its frontmatter,
checks grants, and executes it. Arguments are passed through `process.argv`.

`evaluate` executes ephemeral TypeScript with the same trusted host access. It
does not have saved frontmatter, so it declares requested MCP tools and browser
snapshot in the invocation. It returns its report to the calling agent but does
not register a schedule. A future extension may add explicit wake configuration
if ephemeral wakeups prove useful.

`preapprove` parses and validates a saved script, creates or returns one user
approval request for missing repository MCP grants, and optionally registers
the declared schedule and events after approval. New or changed events need
approval even when every tool is granted. The calling agent can request approval
but cannot grant it. The result distinguishes `approved`, `pending`, and
`rejected` and includes an approval ID when applicable. A pending request is
stored: its card outlives the call and a daemon restart, and the session gets
the decision as a prompt when no call is waiting for it.

If `run` needs approval, it creates or reuses a pending approval and returns
without starting the script. A scheduled occurrence needing approval is
recorded as `awaiting_approval`; it does not repeatedly create requests and does
not run retroactively when approved.

### Approving a script's source

A script that declares `approval: source` runs only in a version the user has
approved. Tandem stores that version. Scheduled, event and trigger runs use it, with
its own frontmatter, whatever the file holds in the meantime, even if the file no longer
parses. If the file is deleted, the script stops.

To change such a script, edit the file and call `preapprove`. The card shows the
change as a diff against the approved version, or the whole script the first time. If
the user allows it, the new version runs from then on. If they deny it, nothing
changes. The user can also review and approve a change in the Schedules tab, together with
the tools it newly asks for and the events it declares. An approval
applies only to the version that was shown: if another version was approved in the meantime,
it is refused, and the change has to be proposed again.

- `run` refuses a version that is not approved. Test it with `evaluate`.
- Approvals are per repository and path, not per worktree. An agent can propose a
  change from its worktree. Once allowed, it runs at once, before it is merged. Until
  the merge, the main checkout's older file shows up as a change to review.
- The user approves one file, so the script must hold all of its own code. `preapprove`
  refuses a script that imports a file by path. Packages and `tandem:runtime` are
  fine. A path computed at run time is not detected.
- Adding the declaration to a script that already runs stops it until the first
  approval; its scheduled runs are recorded as `awaiting_approval`. Get the approval
  before merging.
- Removing the declaration is a change to approve like any other. Once it is
  approved and in the file, edits take effect without asking.

This is a review step, not a security boundary. Scripts are trusted host programs, and
an agent with shell access can do what a script does. It ensures that what Tandem runs on
its own is what the user last agreed to.

### Scripts that come with Tandem

Tandem installs its [default notification policy](notification-policy.md#the-default-policy)
in the home base and turns it on. The version Tandem ships counts as approved, along with the
tools it asks for, which other scripts in the home base do not get. The user can pause or
unregister it in the Schedules tab, and it then stays off. A customized copy always needs
approval, even if it drops `approval: source`. [Updates](notification-policy.md#keeping-a-customized-copy-up-to-date)
merge into the user's copy.

### Keeping state between runs

A saved script gets its own directory in the environment variable `TANDEM_STATE_DIR`. It is
outside the repository, stays between runs, and is the same for every worktree. Scripts run
with `evaluate` don't get one. Use a paddler's collection instead for what agents or
dashboards should read.

## Scheduling

Schedules are explicit durable database records. `registerSchedule: true`
imports the frontmatter schedule and events after validation and approval. Merely creating,
editing, or committing a script never starts a job.

At each tick Tandem rereads the current script and frontmatter. Code changes
take effect on the next run, unless the script declares
[`approval: source`](#approving-a-scripts-source). Newly requested MCP tools require approval.
Schedule, event, browser snapshot, or wake-configuration changes are shown as pending
and require an explicit synchronization operation before the durable job
changes; the last registered job specification remains authoritative until
then.

`concurrency` controls overlapping script executions and initially supports:

- `skip` (default): record and skip a tick while the prior run is active.
- `queue`: retain one pending occurrence to run after the active run finishes.

After a successful wake or a failure recovery, later ticks follow the job's
durable `wake.suppression` policy. The default, `until_closed`, suppresses
ticks while the linked agent remains open—even after it becomes idle—so a
polling script does not create another agent for the same unresolved condition.
Set `while_active` when a new tick should be allowed as soon as the prior agent
is no longer working or blocked. A wake stops suppressing 12 hours after it
happened, so a forgotten session cannot stop a job for good. *Run now* (WS
`run_automation_job`) starts a manual run that ignores pause, schedule, and
suppression. The scheduler does not replay missed
occurrences after daemon downtime; it computes the next future cron occurrence.

## Events

A script can run on bus events, with or without a schedule:

```ts
/**
 * @tandem
 * name: turn-log
 * events:
 *   - kind: turn_ended
 *     scope: any
 *   - kind: collection_changed
 *     fields: { collection: queue, op: created }
 * wake:
 *   agentProfile: paddler:heimdall
 */
import { events } from "tandem:runtime";

for (const event of events) {
  console.log(event.kind, event.fields.sessionId, event.attempt);
}
```

Kinds, fields and match rules are those of triggers
([`orchestration.md`](orchestration.md#events)). Each element of `events` is
`{kind, id, at, fields, scope, text, attempt, host?, hostName?}`; `events` is empty
in a run started any other way. Batching, retries, the causation guard and pausing:
[`orchestration.md`](orchestration.md#script-subscriptions).

- Exit 0 means every event of the run was handled. Any other exit gets all of
  them delivered again, so handling an event twice must be harmless. `id` is the
  same each time.
- Runs that handle events do not wait for an open wake session
  (`wake.suppression` applies to scheduled runs), and end after 10 minutes.
- For a script with both, `concurrency` decides what a tick does while an event
  run is active, and events wait for a scheduled run to finish.

### Events of other hosts

A match can also have a `host`:

```ts
 * events:
 *   - kind: turn_ended
 *     host: any        # this host and all others it can read; or one host's name
```

- That host must give this one `view` access. Which kinds it shares and how delivery works:
  [`orchestration.md`](orchestration.md#subscribing-to-other-hosts).
- An event of another host has its ID in `host` and its name in `hostName`; a local one has
  neither. Pass `host` on to the tools below. Session IDs are only unique within a host, so
  key what you store on both.
- `events_missed` says that some of a host's events are gone, because the two were apart for
  longer than the host keeps them (7 days). It has no fields, and comes without subscribing to
  it. Catch up with `tandem-control.attention_list {host}`, whose open finished turns carry the
  session in `subject` and a `promptId`.

### Reading a turn

Events never contain transcript text. A script that needs it requests
`tandem-control.turn_read` and passes the `sessionId` and `promptId` of a
`turn_ended` event:

```ts
/**
 * @tandem
 * name: turn-check
 * tools:
 *   - name: tandem-control.turn_read
 *     reason: Reads each finished turn to judge it.
 * events:
 *   - kind: turn_ended
 *     scope: any
 */
import { events, tools } from "tandem:runtime";

for (const { fields } of events) {
  const { structuredContent: turn } = await tools["tandem-control"].turn_read({
    sessionId: fields.sessionId, promptId: fields.promptId,
  });
  const res = await fetch(`${process.env.TANDEM_INFERENCE_URL}/systemone`, {
    method: "POST",
    headers: { Authorization: `Bearer ${process.env.TANDEM_INFERENCE_KEY}` },
    body: JSON.stringify({
      model: "elephant-1",
      state: { reply: turn.finalReply },
      questions: { failed: { type: "noul", instructions: "Does reply say that something failed?" } },
    }),
  });
  if (!res.ok) throw new Error(`decision: ${res.status} ${await res.text()}`);
  console.log(turn.sessionName, (await res.json()).answers.failed.noul);
}
```

- `structuredContent` is `{sessionId, sessionName, promptId, startedAt, endedAt,
  ended, finalReply, entries, triage?, cardOpen}`. `finalReply` is the agent's text after its last
  tool call. `ended` is false while the turn runs.
- `triage` is Tandem's own [judgement of the turn](turn-triage.md), `{bin, score,
  needsUser}`, with the user's correction applied (`corrected: true`). It arrives some
  seconds after the turn ends, so a script that runs on `turn_ended` may not see it yet.
  Subscribe to `turn_ended` with `fields: {needsUser: "true"}` or `"false"` as well to run
  once it is in. A host that does not judge turns never has it.
- `cardOpen` is false once the user has read, answered or dismissed the session's latest
  turn-end card. It can also be false in the moment after a turn ends, before its card is
  raised.
- `entries` lists the turn's steps, oldest first, each with a `type` and the
  time `at`: `prompt` (`text`, plus `from` and `threadId` for a message from
  someone else, and `request: true` if it asked this session for work rather than
  answering it), `reply` (`text`), `tool_call` (`id`, `title`, `kind`, `status`,
  `input` as JSON text, `output`) and `error` (`text`). A message that arrived
  during the turn is another `prompt`.
- Thoughts, images and the steps of subagents are left out. Each tool input and
  output is at most `toolChars` bytes (2,000 by default, up to 20,000), and all of
  them together 1 MiB, spent from the end of the turn. What was cut is marked
  `truncated`.
- `host` reads a turn on another host that gives this one `view` access. The call fails if
  that host is not connected, so the events are delivered again.
- The tool reads any session on the host, closed ones included, whichever
  paddler the script acts for. Only scripts have it, not agent sessions.
  Automation history records the call and turn reference, not the returned transcript.

[Models](inference.md#http-api) need no grant: every run has a key for `/v1`.

### Posting a notification

Request `tandem-control.notification_post` to raise a non-blocking card with a link:

```ts
const { structuredContent: { id } } = await tools["tandem-control"].notification_post({
  key: "digest", title: "Nightly checks", message: "6 updates, 2 need you",
  link: { dashboard: "heimdall", params: new URLSearchParams({ view: "needs-you" }).toString() },
});
```

Reuse the key to replace this script's card in place, including across runs and daemon
restarts. Different scripts can use the same key without overwriting each other. Opening or
dismissing the card clears it; the next post raises it again. If it was replaced after the
user saw it, opening the old version leaves the new one in the rail.

`score`, from 0 to 1, says how much the card needs the user, on the
[scale of judged turns](turn-triage.md#sorting). The card then sorts among the turn-ends:
with 1 it comes before all of them, right after open requests. Each post sets it anew.
Without a score the card stays in *FYI* at the bottom.

The link must name a pinned dashboard (`dashboard` with optional query-string `params`) or
an open session (`sessionId`) on this host. External URLs aren't accepted. The key is a
lowercase slug of at most 40 characters; the title is at most 80 characters and the optional
message at most 200.

### Marking a turn handled

`tandem-control.turn_mark_handled` takes a turn's card out of the user's
notifications ([what that means](session-overview.md#handled-turn-ends)). It takes the
`sessionId` and `promptId` of a `turn_ended` event, a one-line `reason` of up to 200
characters, and optionally `coveredBy`: `{dashboard: <paddler slug>}`, or `{sessionId,
promptId}` of a turn in another session. The daemon records the script's name. It
returns `{handled, why}`; `handled` is false, without an error, when there is no card to
mark, so a redelivered event does not fail the run.

`host` marks a turn on another host, which must give this one `operate` access. `coveredBy`
always means something on this host unless it has a `host` of its own, even when the turn is
on another host. A dashboard must be on this host or the turn's; a session can be on any host
this one can read.

### Setting a turn's card

`tandem-control.turn_card_set` decides how one finished turn's card looks in the user's
notifications and [what clears it](notification-policy.md#clearing-rules). Only scripts have
it, and only for turns on this host. It takes the `sessionId` and `promptId` of a `turn_ended`
event and at least one of:

- `bin`: `blocked`, `needs_decision`, `next_steps`, `question_answered`, `task_done` or
  `waiting`
- `score`: the card's order from 0 to 1, on the scale of `turn_read`'s `triage.score`
- `folded`: whether it starts folded behind "N more"
- `summary`: one line of up to 240 characters shown on the card; an empty string removes it
- `detail`: a paragraph of up to 600 characters that the user can open under the summary; an
  empty string removes it
- `clearOn`: `read` (the default), `reply` or `dismiss`

Fields left out keep their value, so a script can call it again when the triage verdict
arrives. They outrank the verdict, but not a correction by the user. With `reply` or `dismiss`,
the card also leaves the Handled list and survives newer turns the user didn't start.

It returns `{updated, why}`. `updated` is false, without an error, when the turn has no open
card. That includes a turn the user read before the script ran.

### Following a turn's card

A script subscribed to `turn_card_changed` learns when the user reads, replies to or
dismisses a finished turn's card, and when a newer turn's card replaces it. `change` says
which, `cleared` whether the card is gone, and `sessionId` and `promptId` name the turn, as
in its `turn_ended` event. The details are in [`orchestration.md`](orchestration.md#events).

```yaml
events:
  - kind: turn_card_changed
    fields: { cleared: "true" }
    scope: any
```

## Immutable browser snapshots

`browser.snapshot` names a copied, immutable browser state. For each run:

1. Tandem creates a writable browser profile from the snapshot.
2. Approved browser MCP tools operate on that run-specific clone.
3. An awakened agent inherits the live clone when one exists.
4. A clone with no awakened agent is discarded after the run.
5. The source snapshot is never modified.

Concurrent runs never share a writable clone. Snapshot selection is part of the
registered job specification and the approval display, while MCP browser access
still requires the relevant repository tool grants.

## Persistence

Add these SQLite tables or equivalent store records:

- `repository_tool_grants`: repository, MCP tool capability, approval actor and
  timestamps, source approval request, and revocation state.
- `automation_event_queue`: events a subscribed job has yet to handle or was
  given up on, with the causation chain and failed attempts of each.
- `automation_jobs`: repository, script path, registered schedule, events, timezone,
  concurrency, browser snapshot, wake specification and suppression policy,
  enabled state, and parsed source metadata used to detect pending
  synchronization.
- `automation_runs`: job or direct invocation, scheduled/start/end timestamps,
  source hash for audit, process and runner outcomes, stdout, stderr, exit code,
  report payload, browser clone, and skip/approval reason.
- `automation_wakeups`: run-to-agent mapping, selected profile, intentional or
  failure reason, supplied context, and durable lifecycle state.
- `automation_tool_calls`: run-linked audit references for individual MCP calls.

Suggested run outcomes are `succeeded_quiet`, `succeeded_wake_requested`,
`failed`, `runner_failed`, `awaiting_approval`, `skipped_concurrency`,
`skipped_agent_active`, and `cancelled`. On daemon restart, runs whose child
process cannot be proven alive transition to an explicit interrupted/runner
failure state; existing wake-agent links are restored from durable agent state.

## Phased implementation

### Phase 1: Registry and repository grants

- Introduce the daemon-owned `ToolRegistry` abstraction and adapt the existing
  Tandem-control MCP tools first.
- Add repository identity resolution based on the Git common directory.
- Persist repository-scoped MCP grants and combined approval requests.
- Expose normalized capability descriptions and audit records.
- Verify direct MCP calls continue to use the same handlers and authorization.

Exit criteria: direct calls work through the registry, grants survive restart,
worktrees resolve to the same repository grants, and agents cannot approve
their own requests.

### Phase 2: Trusted TypeScript execution

- Add the short-lived Node/TypeScript runner with ordinary host access.
- Implement repository-safe saved-path resolution, frontmatter parsing,
  `tandem:runtime`, typed bindings, short-lived RPC authorization, and durable
  run/tool-call records.
- Add `scripts.evaluate`, `scripts.run`, and `scripts.preapprove` without
  scheduling.
- Implement `report()` parsing and the three-way run outcome model, initially
  returning intentional wake requests without spawning an agent.

Exit criteria: saved and ephemeral scripts can use Node APIs and granted MCP
tools; ungranted calls stop before execution; stdout, stderr, exits, reports,
and tool calls are auditable across restart.

### Phase 3: Intentional wakeups and failure recovery

- Spawn agents through the existing profile/workspace path.
- Resolve `report().agentProfile` before the frontmatter default for successful
  wake requests.
- Use only the frontmatter default profile for non-zero recovery.
- Pass structured context, prompt, output, run metadata, and repository identity
  to the spawned agent; persist and restore the run-to-agent relationship.

Exit criteria: quiet success, overridden-profile wake, default-profile wake,
non-zero recovery, missing-profile validation, and daemon restart all produce
unambiguous durable state.

### Phase 4: Durable scheduling

- Add cron parsing, timezone handling, registration/synchronization, enable and
  disable operations, skip/queue concurrency, and no-downtime-replay behavior.
- Record awaiting-approval and skipped occurrences.
- Suppress later ticks while a linked wake/recovery agent is nonterminal.
- Add job/run/approval/wakeup visibility to the UI. (Jobs and runs are visible: the Automation modal and the
  orchestration Schedules tab show each job's schedule, next run, wake target, last
  outcome, and recent runs. Approvals and wakeup links are not yet; see
  [`backlog.md`](backlog.md).)

Exit criteria: registered schedules survive restart, unregistered frontmatter
never executes, changes require sync, and every eligible or skipped tick is
explainable from persisted records.

### Phase 5: Immutable browser-state snapshots

- Add named immutable browser snapshots and per-run writable cloning.
- Bind browser MCP tools to the clone and transfer a live clone to a woken
  agent.
- Discard unused clones and guarantee the source snapshot is unchanged.
- Implement a browser-backed watcher as the first end-to-end example.

Exit criteria: concurrent runs are isolated, authenticated starting state is
repeatable, wake agents inherit the correct clone, and source snapshots remain
byte-for-byte/logically unchanged.

## Testing strategy

Each phase should include unit, integration, persistence, and negative tests:

- path traversal, symlink escape, malformed frontmatter, missing repository,
  and invalid or absent agent profiles;
- repository identity across worktrees, grant approval/rejection/revocation,
  new-tool approval, and attempts to call undeclared tools;
- normal Node filesystem/network/subprocess behavior to document the trusted
  execution contract;
- RPC token scoping, schema validation, child exit, cancellation, daemon
  restart, stdout/stderr capture, and tool-call audit linkage;
- no report, quiet report, default-profile wake, per-report profile override,
  multiple reports, invalid report, report followed by non-zero exit, and
  non-zero failure with and without a recovery profile;
- cron/timezone boundaries, downtime, concurrency skip/queue, pending approval,
  pending specification sync, and active-agent suppression;
- immutable snapshot cloning, concurrent isolation, discard behavior, and live
  clone transfer to the correct agent.

The end-to-end acceptance test should register a repository script, obtain its
MCP grant, run quietly once, detect a condition and override the default agent
profile on a later run, then exercise non-zero recovery using the frontmatter
default while proving the immutable browser snapshot was not mutated.
