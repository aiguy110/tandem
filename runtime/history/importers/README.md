# Bundled history importers

These importers are first-party examples of Tandem's vendor-neutral history
protocol. They only discover and normalize transcript data. Tandem owns the
database, FTS index, ranking, and resume policy.

All importers:

- isolate malformed JSONL records and ignore an incomplete writer tail;
- exclude images, data URLs, likely base64/binary payloads;
- cap each normalized text entry at 64 KiB;
- classify every entry, splitting a message's tool-call, tool-result and
  reasoning blocks from its prose into entries of their own (`${id}#${class}`);
- use source size/mtime checkpoints to skip unchanged files;
- emit vendor session IDs unchanged where available; and
- never emit a command to execute.

Supported roots and overrides:

| Importer | Default | Environment override | Test/operator argument |
| --- | --- | --- | --- |
| Claude | `~/.claude/projects` | `CLAUDE_CONFIG_DIR` | `--root` (config root) |
| Codex | `~/.codex` | `CODEX_HOME` | `--root` |
| Pi | `~/.pi/agent/sessions` | `PI_CODING_AGENT_SESSION_DIR` | `--root` |
| oh-my-pi | `~/.omp/agent/sessions` | — | `--root` |
| OpenCode | platform data root | `OPENCODE_DB`, `XDG_DATA_HOME` | `--database`, `--root` |

Pi is not a shipped agent; its importer serves a custom `pi` entry in
`config.yml` (`history.parser`) and supplies the JSONL parser oh-my-pi reuses.

Pi's JSONL is a tree rather than a single linear chat. The importer indexes all
nodes, including nodes on abandoned branches, because an old branch can contain
the only occurrence of a useful search term. The normalized entry keeps Pi's
stable node ID, and `sourceMeta.branches` advertises this policy. A later UI can
label branch-only hits; selecting a hit still resumes the vendor session, not an
individual node.

Codex uses `state_5.sqlite` as a discovery aid and scans active and archived
rollout directories as a fallback. Codex sends environment, AGENTS.md and
plugin context to the model as user messages; a user message that opens with
an XML-style tag or `# AGENTS.md` is classified `system`. OpenCode opens its database read-only and
includes both the database and WAL file in its checkpoint; pre-SQLite
session-shaped JSON files have a conservative fallback. Claude only follows a
spilled tool-result basename inside the matching session's `tool-results`
directory.

Subagent transcripts are emitted as child sessions (`parentId`, see
`docs/history-importers.md`). oh-my-pi writes them beside their root session,
`<root>/<agentId>.jsonl` (a nested subagent as `<parent>.<child>.jsonl`), and
they get the ID omp announces live, `<root id>/<agentId>`, titled by agent ID;
advisor transcripts (`__advisor*.jsonl`) are read only for their model calls,
and other artifacts are skipped.
Claude writes `<session>/subagents/agent-<agentId>.jsonl` with a `.meta.json`;
they get the ID `<session id>/<agentId>`, titled by the Task description, and
follow spilled tool results into the parent session's `tool-results`. Pi has no
subagents; a transcript nested under a Pi session is indexed on its own.

Claude, Codex, Pi and oh-my-pi also emit the model calls each transcript
records (`usage.ts`; rules in `docs/inference.md`, Agent sessions). Their
`--billing <provider>=<billing>,...` argument says how a provider bills, for
calls whose transcript doesn't. Claude and Codex costs come from `prices.json`;
refresh it with `scripts/export-model-prices.ts <omp checkout>`. Raise the
importer's version when it should read past transcripts again.
