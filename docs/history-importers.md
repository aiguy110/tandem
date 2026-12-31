# Transcript history importers

Tandem's history importer boundary lets an agent definition normalize an
external tool's transcripts without giving that code access to Tandem's
database. The TypeScript process reads one request from stdin and emits a
versioned NDJSON stream on stdout. Tandem validates and commits each complete
session, updates its opaque source checkpoint in the same transaction, and
maintains the full-text index.

History import is deliberately separate from resume. An importer emits an
opaque session ID and a `resumable` flag, never a command. The agent's
`history.resume` setting (`auto`, `acp`, or `terminal`) records the policy that
the resume catalog will use.

## Configuration

```yaml
agents:
  acme:
    name: Acme
    terminal:
      command: acme
      resumeArgs: [resume, "{sessionId}"]
    history:
      parser: "{home}/importers/acme.ts"
      args: [--include-tool-output]
      env:
        ACME_HISTORY_ROOT: "{userHome}/.acme/history"
      resume: terminal
      enabled: true
      watch: ["{userHome}/.acme/history"]
```

`parser` must resolve to an absolute path. It and every argument/environment
value support `{home}` (`TANDEM_HOME`), `{userHome}` (the OS user's home),
`{runtimeRoot}`, `{tandemRoot}`, and `{bun}` (alias `{node}`) substitutions.
`enabled` defaults to true and `resume` defaults to `auto`.

`watch` lists the directories the importer reads; entries take the same
substitutions and must resolve to absolute paths. The daemon watches them
recursively (directories only, four levels deep, at most 2048 directories in
total, added breadth-first; four levels reach the shipped stores' subagent
directories, omp's `<cwd>/<session>/` and Claude's `<project>/<session>/subagents/`)
and re-runs the importer once a changed store has
been quiet for three seconds — no later than thirty seconds after the first
change, and at most once per fifteen seconds per agent. A change during a
running scan queues one more scan. Missing directories are retried every
minute, so a store created after the daemon starts is picked up. The shipped
agents watch their default stores; override `watch` if you relocate one
(`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_SESSION_DIR`,
`XDG_DATA_HOME`). Without `watch`, an agent's index refreshes only on the
periodic and Resume-triggered scans described below.

The process is launched directly, never through a shell. It receives a small
allowlist of discovery-related environment variables (`HOME`, `PATH`,
platform temporary-directory variables, and XDG config/data/state roots) plus
the configured `history.env` overlay. `TANDEM_ENV_NAMES` lists which variables
that switch a Claude account or endpoint (such as `ANTHROPIC_API_KEY`) are set
in the daemon's environment, by name only. Environment values are redacted from
Tandem's configuration diagnostics.

An importer is trusted local extension code, not a security sandbox: it runs
with the daemon user's filesystem permissions. Only configure parser scripts
you trust. The restricted inherited environment, protocol validation, and
resource limits reduce accidental exposure and contain failures, but do not
prevent a malicious parser from reading local files.

## Importer API

Importers run directly on Tandem's Bun runtime, which executes TypeScript
without a transpiler package. The runtime supplies the
`@tandem/history-importer` module:

```ts
import { defineHistoryImporter } from "@tandem/history-importer";

export default defineHistoryImporter({
  id: "acme",
  version: 1,

  async scan(ctx) {
    for await (const source of discoverSessions(ctx.args)) {
      // Report every discovered source, including checkpoint-unchanged ones.
      // This lets Tandem distinguish an unchanged transcript from a deletion.
      ctx.source(source.path);
      const previous = ctx.checkpoints.get(source.path);
      if (source.isUnchanged(previous)) continue;

      await ctx.session({
        sourceKey: source.path,
        session: {
          id: source.sessionId,
          cwd: source.cwd,
          title: source.title,
          createdAt: source.createdAt,
          updatedAt: source.updatedAt,
          resumable: true,
          sourceMeta: { formatVersion: source.version },
        },
        entries: source.entries(),
        checkpoint: source.nextCheckpoint(),
      });
    }
  },
});
```

Importer IDs are non-empty stable strings. Versions are positive integers.
Changing the version hides checkpoints written by older versions from the
importer's `ctx.checkpoints` map, providing explicit and safe re-index
invalidation. Checkpoints are arbitrary JSON values interpreted only by the
importer.

Session and entry IDs are opaque vendor IDs. Entry text must be non-empty.
Timestamps are Unix milliseconds. `sourceKey` identifies the physical source
for incremental import and need not equal the resumable session ID.

An entry's `role` and `kind` are the vendor's own labels. Its `class` says what
it holds: `user`, `assistant`, `summary` (a compaction or branch summary),
`reasoning`, `tool_call`, `tool_result`, `system` (instructions or context the
harness injected), or `meta` (anything else). Only `user`, `assistant` and
`summary` entries, and entries with no `class`, are searchable; the rest are
stored for transcript replay. Classify every entry, and split a message whose
content mixes prose with tool calls or results into one entry per class, so
tool output never matches a search. An unknown `class` fails the import.

### Subagent transcripts

A transcript a subagent wrote is emitted as its own session with `parentId`
set to the ID of the session that spawned it (same importer, any depth):

```ts
session: {
  id: "01a2…/Explore",        // the agent's own child-session ID, if it has one
  parentId: "01a2…",
  title: "Explore",
  resumable: false,
  sourceMeta: { agentId: "Explore", description: "Map the parser" },
}
```

Tandem stores the link (`history_sessions.parentExternalId`) and treats the
child as part of its root session's tree:

- the Resume catalog never lists it;
- a full-text hit in it is grouped under the root session, labelled
  "in subagent `<title>`";
- resuming it resumes the root;
- resuming the root from history brings the indexed tree back as idle,
  read-only subagent sessions under it (see
  [subagents.md](subagents.md#history)), titled by `title` and described by
  `sourceMeta.description` when it is a string.

A child's `id` becomes its subagent session's external ID, so use the ID the
agent announces the child under live, where it has one: a later live
announcement of the same child then reuses the session. A child whose parent
is not indexed is searchable only by its own (unlisted) ID.

### Model calls

A session can also list the model calls its transcript records, for the
host's [call records](inference.md#agent-sessions):

```ts
await ctx.session({
  // ...as above
  calls: [{
    key: response.id,            // the same in every copy of this record
    startedAt: 1735689600000,
    provider: "anthropic",
    model: "claude-opus-5-5",
    billing: "subscription",     // local | subscription | extraUsage | payPerUse
    responseId: response.id,
    inputTokens: 12, cacheReadTokens: 9000, cacheWriteTokens: 300, outputTokens: 450,
    costUsd: 0.02, costSource: "estimated",
  }],
});
```

`key`, `startedAt`, `provider` and `model` are required. Leave out anything the
transcript doesn't say: a missing count is unknown, not zero, and a call
without `billing` is unclassified. `inputTokens` excludes cached tokens and
`outputTokens` includes reasoning. `outcome` is `ok` (the default), `error` or
`canceled`. Tandem counts a key once per agent and keeps its first copy, so
emit every call each time a transcript is imported.

Calls belong to the session's ID unless `callerId` names another caller. For a
source that has calls but isn't a session to index, use
`ctx.calls({ callerId, sourceKey, calls, checkpoint })`.

## Wire protocol

The SDK handles framing, but the protocol is intentionally small and
documented for diagnostics:

```json
{"type":"hello","protocolVersion":1,"importer":{"id":"acme","version":1}}
{"type":"begin_session","mode":"replace","sourceKey":"...","session":{"id":"..."}}
{"type":"entry","entry":{"id":"...","ordinal":1,"role":"user","kind":"message","class":"user","text":"..."}}
{"type":"call","call":{"key":"...","startedAt":1735689600000,"provider":"...","model":"..."}}
{"type":"end_session","sourceKey":"...","checkpoint":{"offset":1234}}
{"type":"begin_calls","sourceKey":"...","callerId":"..."}
{"type":"call","call":{"key":"...","startedAt":1735689600000,"provider":"...","model":"..."}}
{"type":"end_calls","sourceKey":"...","checkpoint":{"offset":99}}
{"type":"complete","sourceKeys":["..."]}
```

Only replacement mode is supported initially. Tandem buffers one framed
session and commits it only after a valid matching `end_session`; malformed or
interrupted output leaves the last indexed version and checkpoint untouched.
The final source inventory is applied only after a successful process exit.
Missing sources are marked and retained for a seven-day grace period before
purge; failed scans never perform deletion reconciliation. An importer version
change suppresses old checkpoints and safely rebuilds the current generation.
Different agents' importer failures are isolated and recorded in
`history_import_runs`, while per-source checkpoints and their latest errors
live in `history_import_state`.

The runner enforces a two-minute default timeout, a 2 MiB NDJSON-line limit,
a 256 MiB total-output limit, 100,000 entries per session, 100,000 calls per source, and a bounded stderr
diagnostic. The daemon schedules a nonblocking startup scan, refreshes stale
indexes when the Resume surface is opened, rescans soon after a `watch`
directory changes, and runs a low-frequency periodic scan. Per-agent
singleflight prevents overlap; `refresh_history` supports explicit refresh or
checkpoint-free reindex, and `history_status` reports the latest run.
Search/list requests always return the existing index without waiting for this
work. After a scan that imported or purged at least one session, the daemon
broadcasts `{"t":"history_updated","agent":"<id>"}` to every WebSocket client
(a parent relays a child host's with its `hostId`), and an open Resume palette
re-lists. Callers invoke `historyimport.Runner.Import` or `ImportAll`;
standalone deployments first call `runtimeinstall.EnsureHistory` to stage the
embedded version-matched SDK/runner/importers (and the managed Bun runtime).
