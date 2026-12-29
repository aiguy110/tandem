# Automation scripts and polling

Repository-owned TypeScript automations live in `.tandem/scripts/**/*.ts` (in a
product repo, or in `$TANDEM_HOME/home-base` for personal ones). Each run is a
short-lived Bun process with the repository root as its working directory and
ordinary host access: it can run `gh`, `twg`, `curl`, read files. It reaches
Tandem's MCP tools (browser and so on) only through grants the user approved.

- `scripts_run {path, args?}`: run a saved script now.
- `scripts_evaluate {source, args?, requestedTools?}`: run throwaway source.
- `scripts_preapprove {path, registerSchedule?}`: ask the user to approve the
  script's requested tools and, with `registerSchedule: true`, its schedule.
  Adding a file never activates anything.
- `scripts_unregister {path}`: remove a script's registered schedule (the file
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

The schedule and wake target are copied when the job is registered. After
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
clears once a wake gets through. The user can also
*Run now* from the Schedules tab, which ignores pause and suppression. Each
alert is a bus event (fields `repo`,
`script`, `jobId`) and an attention card. Repeated identical skips are kept as
one run row with a count, and runs older than 30 days that woke nobody are
pruned.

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
