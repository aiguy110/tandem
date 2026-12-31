import assert from "node:assert/strict";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { spawn } from "node:child_process";
import { cleanText, MAX_ENTRY_TEXT } from "./common.ts";

const historyRoot = fileURLToPath(new URL("..", import.meta.url));
const runner = join(historyRoot, "runner.ts");

type RecordValue = Record<string, unknown>;

async function run(parser: string, args: string[] = [], checkpoints: unknown[] = []): Promise<RecordValue[]> {
  const child = spawn(process.execPath, [
    "--import", "tsx", runner, join(historyRoot, "importers", parser), ...args,
  ], { cwd: join(historyRoot, ".."), stdio: ["pipe", "pipe", "pipe"] });
  child.stdin.end(`${JSON.stringify({
    protocolVersion: 1, agent: parser.replace(".ts", ""), checkpoints,
  })}\n`);
  let stdout = "";
  let stderr = "";
  child.stdout.setEncoding("utf8").on("data", (v) => { stdout += v; });
  child.stderr.setEncoding("utf8").on("data", (v) => { stderr += v; });
  const code = await new Promise<number | null>((resolve) => child.on("close", resolve));
  assert.equal(code, 0, stderr);
  return stdout.trim().split("\n").filter(Boolean).map((v) => JSON.parse(v));
}

async function fixture(name: string): Promise<string> {
  const root = await import("node:fs/promises").then(({ mkdtemp }) =>
    mkdtemp(join(tmpdir(), `tandem-${name}-`)));
  return root;
}

test("normalization rejects encoded payloads and marks text truncation", () => {
  assert.equal(cleanText("data:image/png;base64,aGVsbG8="), undefined);
  assert.equal(cleanText("QUJD".repeat(200)), undefined);
  const long = cleanText("searchable ".repeat(MAX_ENTRY_TEXT));
  assert.equal(long?.text.length, MAX_ENTRY_TEXT);
  assert.equal(long?.truncated, true);
});

test("Pi imports all branch nodes, summaries, and ignores corrupt/base64 records", async () => {
  const root = await fixture("pi");
  const path = join(root, "project", "session.jsonl");
  await mkdir(join(root, "project"), { recursive: true });
  await writeFile(path, [
    JSON.stringify({ type: "session", version: 3, id: "pi-session", cwd: "/work", timestamp: "2025-01-01T00:00:00Z" }),
    JSON.stringify({ type: "message", id: "u1", parentId: null, timestamp: "2025-01-01T00:00:01Z", message: { role: "user", content: "fix the parser" } }),
    "{broken",
    JSON.stringify({ type: "message", id: "a1", parentId: "u1", message: { role: "assistant", content: "branch one" } }),
    JSON.stringify({ type: "message", id: "a2", parentId: "u1", message: { role: "assistant", content: "branch two" } }),
    JSON.stringify({ type: "message", id: "a3", parentId: "a2", message: { role: "assistant", content: [
      { type: "text", text: "writing it" }, { type: "toolCall", name: "write", arguments: { content: "file body" } },
    ] } }),
    JSON.stringify({ type: "message", id: "r1", parentId: "a3", message: { role: "toolResult", content: [{ type: "text", text: "wrote file" }] } }),
    JSON.stringify({ type: "custom_message", id: "x1", content: "<system-reminder>injected</system-reminder>" }),
    JSON.stringify({ type: "compaction", id: "c1", summary: "earlier work summarized" }),
    JSON.stringify({ type: "message", id: "binary", message: { role: "user", content: "A".repeat(1024) } }),
  ].join("\n"));

  const records = await run("pi.ts", ["--root", root]);
  const begin = records.find((v) => v.type === "begin_session")!;
  assert.deepEqual(begin.session, {
    id: "pi-session", cwd: "/work", title: "fix the parser",
    createdAt: 1735689600000, updatedAt: 1735689601000, resumable: true,
    sourceMeta: { path: "project/session.jsonl", branches: "all" },
  });
  const entries = records.filter((v) => v.type === "entry").map((v) => v.entry as RecordValue);
  assert.deepEqual(entries.map((v) => [v.id, v.class, v.text]), [
    ["u1", "user", "fix the parser"],
    ["a1", "assistant", "branch one"],
    ["a2", "assistant", "branch two"],
    ["a3", "assistant", "writing it"],
    ["a3#tool_call", "tool_call", "file body"],
    ["r1", "tool_result", "wrote file"],
    ["x1", "system", "<system-reminder>injected</system-reminder>"],
    ["c1", "summary", "earlier work summarized"],
  ]);
  assert.equal(entries.at(-1)?.kind, "compaction");

  const end = records.find((v) => v.type === "end_session")!;
  const unchanged = await run("pi.ts", ["--root", root], [{
    importerId: "pi", importerVersion: 3, sourceKey: end.sourceKey, checkpoint: end.checkpoint,
  }]);
  assert.deepEqual(unchanged.map((v) => v.type), ["hello", "complete"]);
  assert.deepEqual((unchanged[1].sourceKeys as string[]), [path]);
});

test("oh-my-pi uses Pi's session format, its header title, and links nested subagent sessions", async () => {
  const root = await fixture("omp");
  const project = join(root, "-work");
  const artifacts = join(project, "2026-05-06_omp-session");
  await mkdir(artifacts, { recursive: true });
  await writeFile(`${artifacts}.jsonl`, [
    JSON.stringify({ type: "title", v: 1, title: "" }),
    JSON.stringify({ type: "session", version: 3, id: "omp-session", cwd: "/work", timestamp: "2026-05-06T14:44:36Z", title: "Interpret Slash Command" }),
    JSON.stringify({ type: "model_change", id: "m1", parentId: null, model: "anthropic/claude-opus-5-5" }),
    JSON.stringify({ type: "message", id: "u1", parentId: "m1", timestamp: "2026-05-06T14:44:46Z", message: { role: "user", content: [{ type: "text", text: "explain the command" }] } }),
  ].join("\n"));
  const child = (id: string, text: string) => [
    JSON.stringify({ type: "session", version: 3, id, cwd: "/work", timestamp: "2026-05-06T14:45:00Z", parentSession: `${artifacts}.jsonl` }),
    JSON.stringify({ type: "message", id: "s1", timestamp: "2026-05-06T14:45:01Z", message: { role: "user", content: text } }),
  ].join("\n");
  await writeFile(join(artifacts, "Explore.jsonl"), child("child-uuid", "subagent task"));
  // A subagent's own subagent shares the root's artifacts directory.
  await writeFile(join(artifacts, "Explore.Deep.jsonl"), child("grandchild-uuid", "nested task"));
  await writeFile(join(artifacts, "__advisor.jsonl"), child("advisor-uuid", "advisor notes"));
  await writeFile(join(artifacts, "changes.jsonl"), JSON.stringify({ type: "change", tool: "write" }));

  const records = await run("omp.ts", ["--root", root]);
  const sessions = records.filter((v) => v.type === "begin_session").map((v) => v.session as RecordValue);
  assert.deepEqual(sessions.map((v) => [v.id, v.parentId, v.title, v.resumable]), [
    ["omp-session/Explore.Deep", "omp-session/Explore", "Explore.Deep", false],
    ["omp-session/Explore", "omp-session", "Explore", false],
    ["omp-session", undefined, "Interpret Slash Command", true],
  ]);
  assert.deepEqual(sessions[1].sourceMeta, {
    path: "-work/2026-05-06_omp-session/Explore.jsonl", branches: "all", agentId: "Explore",
  });
  const entries = records.filter((v) => v.type === "entry").map((v) => (v.entry as RecordValue).text);
  assert.deepEqual(entries, ["nested task", "subagent task", "explain the command"]);
});

test("Pi indexes a nested transcript as a session of its own", async () => {
  const root = await fixture("pi-nested");
  const artifacts = join(root, "-work", "root");
  await mkdir(artifacts, { recursive: true });
  await writeFile(`${artifacts}.jsonl`, JSON.stringify({ type: "session", id: "root", cwd: "/work" }));
  await writeFile(join(artifacts, "other.jsonl"), [
    JSON.stringify({ type: "session", id: "other", cwd: "/work" }),
    JSON.stringify({ type: "message", id: "m", message: { role: "user", content: "hello" } }),
  ].join("\n"));
  const records = await run("pi.ts", ["--root", root]);
  const sessions = records.filter((v) => v.type === "begin_session").map((v) => v.session as RecordValue);
  assert.deepEqual(sessions.map((v) => [v.id, v.parentId]), [["other", undefined], ["root", undefined]]);
});

test("Claude normalizes messages and reads only session-local spilled tool results", async () => {
  const root = await fixture("claude");
  const transcript = join(root, "projects", "-work", "claude-id.jsonl");
  const spillDir = join(root, "projects", "-work", "claude-id", "tool-results");
  await mkdir(spillDir, { recursive: true });
  await writeFile(join(spillDir, "tool.txt"), "safe local tool output");
  await writeFile(transcript, [
    JSON.stringify({ type: "user", uuid: "u", sessionId: "claude-id", cwd: "/work", timestamp: "2025-02-01", message: { role: "user", content: "find this phrase" } }),
    JSON.stringify({ type: "assistant", uuid: "a", timestamp: "2025-02-02", message: { role: "assistant", content: [{ type: "text", text: "done" }, { type: "image", data: "ignored" }] } }),
    JSON.stringify({ type: "assistant", uuid: "mix", message: { role: "assistant", content: [
      { type: "thinking", thinking: "private" }, { type: "text", text: "let me look" },
      { type: "tool_use", id: "tu", name: "Write", input: { content: "file body" } },
    ] } }),
    JSON.stringify({ type: "user", uuid: "tr", message: { role: "user", content: [{ type: "tool_result", tool_use_id: "tu", content: "tool says hi" }] } }),
    JSON.stringify({ type: "user", uuid: "meta", isMeta: true, message: { role: "user", content: "<command-name>/clear</command-name>" } }),
    JSON.stringify({ type: "api-request-blob", uuid: "blob", message: { role: "system", content: [{ type: "text", text: "system prompt copy" }] } }),
    JSON.stringify({ type: "tool_result", uuid: "t", toolResultFile: "tool.txt" }),
    JSON.stringify({ type: "tool_result", uuid: "evil", toolResultFile: "../secret" }),
    // A resumed session re-appends an earlier record verbatim.
    JSON.stringify({ type: "user", uuid: "u", timestamp: "2025-02-01", message: { role: "user", content: "find this phrase" } }),
    "{\"partial\":",
  ].join("\n"));
  const records = await run("claude.ts", ["--root", root]);
  assert.equal((records.find((v) => v.type === "begin_session")!.session as RecordValue).id, "claude-id");
  const entries = records.filter((v) => v.type === "entry").map((v) => v.entry as RecordValue);
  assert.deepEqual(entries.map((v) => [v.id, v.class, v.text]), [
    ["u", "user", "find this phrase"],
    ["a", "assistant", "done"],
    ["mix", "assistant", "let me look"],
    ["mix#tool_call", "tool_call", "file body"],
    ["tr#tool_result", "tool_result", "tool says hi"],
    ["meta", "system", "<command-name>/clear</command-name>"],
    ["blob", "meta", "system prompt copy"],
    ["t", "tool_result", "safe local tool output"],
  ]);
});

test("Claude indexes subagent sidechains as child sessions of their parent", async () => {
  const root = await fixture("claude-subagents");
  const project = join(root, "projects", "-work");
  const subagents = join(project, "parent-id", "subagents");
  await mkdir(subagents, { recursive: true });
  await mkdir(join(project, "parent-id", "tool-results"), { recursive: true });
  await writeFile(join(project, "parent-id", "tool-results", "big.txt"), "spilled subagent output");
  await writeFile(join(project, "parent-id.jsonl"), [
    JSON.stringify({ type: "user", uuid: "p", sessionId: "parent-id", cwd: "/work", timestamp: "2025-02-01", message: { role: "user", content: "parent prompt" } }),
  ].join("\n"));
  await writeFile(join(subagents, "agent-a1b2.jsonl"), [
    JSON.stringify({ type: "user", uuid: "s", sessionId: "parent-id", agentId: "a1b2", isSidechain: true, cwd: "/work", timestamp: "2025-02-02", message: { role: "user", content: "subagent prompt" } }),
    JSON.stringify({ type: "tool_result", uuid: "t", sessionId: "parent-id", toolResultFile: "big.txt" }),
  ].join("\n"));
  await writeFile(join(subagents, "agent-a1b2.meta.json"), JSON.stringify({ agentType: "Explore", description: "Map the parser" }));

  const records = await run("claude.ts", ["--root", root]);
  const sessions = records.filter((v) => v.type === "begin_session").map((v) => v.session as RecordValue);
  assert.deepEqual(sessions.map((v) => [v.id, v.parentId, v.title, v.resumable]), [
    ["parent-id/a1b2", "parent-id", "Map the parser", false],
    ["parent-id", undefined, "parent prompt", true],
  ]);
  assert.deepEqual(sessions[0].sourceMeta, {
    path: "projects/-work/parent-id/subagents/agent-a1b2.jsonl", agentId: "a1b2",
    description: "Map the parser", agentType: "Explore",
  });
  const entries = records.filter((v) => v.type === "entry").map((v) => (v.entry as RecordValue).text);
  assert.deepEqual(entries, ["subagent prompt", "spilled subagent output", "parent prompt"]);
});

test("Codex scans active and archived rollouts and handles response/event variants", async () => {
  const root = await fixture("codex");
  const active = join(root, "sessions", "2025", "01", "rollout-a.jsonl");
  const archived = join(root, "archived_sessions", "rollout-b.jsonl");
  await mkdir(join(root, "sessions", "2025", "01"), { recursive: true });
  await mkdir(join(root, "archived_sessions"), { recursive: true });
  const content = (id: string) => [
    JSON.stringify({ timestamp: "2025-03-01T00:00:00Z", type: "session_meta", payload: { id, cwd: "/repo" } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:01Z", type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "<environment_context>\n<cwd>/repo</cwd>" }] } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:01Z", type: "response_item", payload: { type: "message", role: "user", content: [{ type: "input_text", text: "needle" }] } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:02Z", type: "response_item", payload: { type: "function_call", name: "shell", arguments: "ls -la" } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:02Z", type: "response_item", payload: { type: "function_call_output", output: "files" } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:02Z", type: "event_msg", payload: { type: "agent_message", message: "answer" } }),
    JSON.stringify({ timestamp: "2025-03-01T00:00:03Z", type: "compacted", payload: { summary: "summary" } }),
  ].join("\n");
  await writeFile(active, content("codex-active"));
  await writeFile(archived, content("codex-archived"));
  const records = await run("codex.ts", ["--root", root]);
  const sessions = records.filter((v) => v.type === "begin_session").map((v) => v.session as RecordValue);
  assert.deepEqual(sessions.map((v) => v.id), ["codex-archived", "codex-active"]);
  assert.equal((sessions[0].sourceMeta as RecordValue).archived, true);
  assert.equal(sessions[0].title, "needle");
  assert.deepEqual(records.filter((v) => v.type === "entry").slice(0, 6).map((v) =>
    [(v.entry as RecordValue).class, (v.entry as RecordValue).text]), [
    ["system", "<environment_context>\n<cwd>/repo</cwd>"],
    ["user", "needle"],
    ["tool_call", "ls -la"],
    ["tool_result", "files"],
    ["assistant", "answer"],
    ["summary", "summary"],
  ]);
});

test("OpenCode reads SQLite in read-only mode and normalizes JSON data", async (t) => {
  const root = await fixture("opencode");
  const dbPath = join(root, "opencode.db");
  const moduleName = "node:sqlite";
  const { DatabaseSync } = await import(moduleName).catch(() => ({ DatabaseSync: undefined })) as {
    DatabaseSync?: new (path: string) => {
      exec(sql: string): void;
      prepare(sql: string): { run(...args: unknown[]): void };
      close(): void;
    };
  };
  if (!DatabaseSync) return t.skip("node:sqlite unavailable");
  const db = new DatabaseSync(dbPath);
  db.exec("CREATE TABLE session (id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER)");
  db.exec("CREATE TABLE message (id TEXT, session_id TEXT, data TEXT, created_at INTEGER)");
  db.exec("CREATE TABLE part (id TEXT, message_id TEXT, session_id TEXT, data TEXT, created_at INTEGER)");
  db.prepare("INSERT INTO session VALUES (?, ?, ?, ?, ?)").run("oc-1", "/repo", "OpenCode fixture", 1000, 2000);
  db.prepare("INSERT INTO message VALUES (?, ?, ?, ?)").run("m1", "oc-1", JSON.stringify({ role: "user", content: "database needle" }), 1000);
  db.prepare("INSERT INTO message VALUES (?, ?, ?, ?)").run("m2", "oc-1", JSON.stringify({ role: "assistant" }), 1500);
  db.prepare("INSERT INTO part VALUES (?, ?, ?, ?, ?)").run("p1", "m2", "oc-1", JSON.stringify({ type: "text", text: "assistant detail" }), 2000);
  db.prepare("INSERT INTO part VALUES (?, ?, ?, ?, ?)").run("p2", "m2", "oc-1", JSON.stringify({ type: "reasoning", text: "thinking aloud" }), 2100);
  db.close();
  const records = await run("opencode.ts", ["--database", dbPath]);
  const begin = records.find((v) => v.type === "begin_session")!;
  assert.deepEqual(begin.session, {
    id: "oc-1", cwd: "/repo", title: "OpenCode fixture",
    createdAt: 1000000, updatedAt: 2000000, resumable: true,
    sourceMeta: { database: dbPath },
  });
  assert.deepEqual(records.filter((v) => v.type === "entry").map((v) =>
    [(v.entry as RecordValue).class, (v.entry as RecordValue).text]), [
    ["user", "database needle"],
    ["assistant", "assistant detail"],
    ["reasoning", "thinking aloud"],
  ]);
  const end = records.find((v) => v.type === "end_session")!;
  assert.deepEqual(Object.keys(end.checkpoint as RecordValue).sort(), ["database", "wal"]);
  const unchanged = await run("opencode.ts", ["--database", dbPath], [{
    importerId: "opencode", importerVersion: 2,
    sourceKey: end.sourceKey, checkpoint: end.checkpoint,
  }]);
  assert.deepEqual(unchanged.map((v) => v.type), ["hello", "complete"]);
  assert.deepEqual((unchanged[1].sourceKeys as string[]), [end.sourceKey]);
});

test("OpenCode conservatively imports legacy session-shaped JSON", async () => {
  const root = await fixture("opencode-legacy");
  const storage = join(root, "opencode", "storage", "session");
  await mkdir(storage, { recursive: true });
  await writeFile(join(storage, "legacy.json"), JSON.stringify({
    id: "legacy-1", directory: "/old-repo", title: "Legacy",
    messages: [{ id: "old-message", role: "user", content: "legacy needle" }],
  }));
  await writeFile(join(root, "opencode", "storage", "settings.json"), JSON.stringify({
    id: "not-a-session", theme: "dark",
  }));
  const records = await run("opencode.ts", ["--root", root]);
  assert.equal((records.find((v) => v.type === "begin_session")!.session as RecordValue).id, "legacy-1");
  assert.deepEqual(records.filter((v) => v.type === "entry").map((v) =>
    ((v.entry as RecordValue).text)), ["legacy needle"]);
});

/** Each imported call with who made it, in the order written. */
function callsOf(records: RecordValue[]): RecordValue[] {
  const calls: RecordValue[] = [];
  let callerId: unknown;
  for (const record of records) {
    if (record.type === "begin_session") callerId = record.callerId ?? (record.session as RecordValue).id;
    if (record.type === "begin_calls") callerId = record.callerId;
    if (record.type === "call") calls.push({ callerId, ...record.call as RecordValue });
  }
  return calls;
}

const lines = (...rows: unknown[]) => rows.map((row) => JSON.stringify(row)).join("\n");

test("oh-my-pi records calls with their billing, from advisors too", async () => {
  const root = await fixture("omp-calls");
  const artifacts = join(root, "-work", "root");
  await mkdir(artifacts, { recursive: true });
  const at = Date.parse("2026-12-01T10:00:00Z");
  const usage = { input: 10, output: 5, cacheRead: 100, cacheWrite: 0, cost: { total: 0.5 } };
  const reply = (id: string, provider: string, extra: RecordValue = {}) => ({
    type: "message", id, message: {
      role: "assistant", content: "ok", provider, model: "m", responseId: `resp-${id}`, usage,
      stopReason: "stop", timestamp: at, duration: 1200.4, ...extra,
    },
  });
  const header = (id: string) => ({ type: "session", id, cwd: "/work", timestamp: "2026-12-01T10:00:00Z" });
  await writeFile(`${artifacts}.jsonl`, lines(
    header("root"),
    { type: "credential_pin", provider: "pinned", id: "p" },
    reply("own", "pinned", { billing: "extraUsage" }),
    reply("pin", "pinned"),
    reply("arg", "llama.cpp"),
    reply("open", "somewhere"),
    reply("failed", "somewhere", { stopReason: "error", usage: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, cost: { total: 0 } } }),
    reply("fleet", "tandem"),
    { type: "model_usage", id: "title", timestamp: "2026-12-01T10:00:01Z", provider: "somewhere", model: "small", usage, billing: "payPerUse" },
  ));
  await writeFile(join(artifacts, "__advisor.jsonl"), lines(header("advisor"), reply("advice", "pinned", { billing: "subscription" })));

  const records = await run("omp.ts", ["--root", root, "--billing", "llama.cpp=local,other=payPerUse"]);
  const calls = callsOf(records);
  assert.deepEqual(calls.map((v) => [v.callerId, v.responseId, v.model, v.billing, v.outcome, v.inputTokens, v.costUsd]), [
    ["root/__advisor", "resp-advice", "m", "subscription", "ok", 10, 0.5],
    ["root", "resp-own", "m", "extraUsage", "ok", 10, 0.5],
    ["root", "resp-pin", "m", "subscription", "ok", 10, 0.5],
    ["root", "resp-arg", "m", "local", "ok", 10, 0.5],
    ["root", "resp-open", "m", undefined, "ok", 10, 0.5],
    ["root", "resp-failed", "m", undefined, "error", undefined, undefined],
    ["root", undefined, "small", "payPerUse", "ok", 10, 0.5],
  ]);
  assert.equal(calls[0].durationMs, 1200);

  // The advisor's transcript is no session, but isn't read again unchanged.
  const checkpoints = records.filter((v) => v.type === "end_session" || v.type === "end_calls").map((v) => ({
    importerId: "omp", importerVersion: 3, sourceKey: v.sourceKey, checkpoint: v.checkpoint,
  }));
  assert.equal(checkpoints.length, 2);
  assert.deepEqual((await run("omp.ts", ["--root", root], checkpoints)).map((v) => v.type), ["hello", "complete"]);
});

test("Claude records each reply once, billed as its evidence allows", async () => {
  const root = await fixture("claude-calls");
  await mkdir(join(root, "projects", "-work"), { recursive: true });
  const usage = (output: number) => ({
    input_tokens: 1000, output_tokens: output, cache_read_input_tokens: 0, cache_creation_input_tokens: 1000,
    cache_creation: { ephemeral_1h_input_tokens: 1000, ephemeral_5m_input_tokens: 0 },
  });
  const reply = (id: string, time: string, output: number, stop: string | null = "end_turn") => ({
    type: "assistant", uuid: `${id}-${output}`, sessionId: "c", timestamp: time,
    message: { id, role: "assistant", model: "claude-opus-5-5", content: [{ type: "text", text: "hi" }], stop_reason: stop, usage: usage(output) },
  });
  const recent = new Date(Date.now() - 60_000).toISOString();
  await writeFile(join(root, "projects", "-work", "c.jsonl"), lines(
    { type: "user", uuid: "u", sessionId: "c", timestamp: "2026-11-01T00:00:00Z", message: { role: "user", content: "go" } },
    reply("msg_1", "2026-11-01T00:00:01Z", 1, null),
    reply("msg_1", "2026-11-01T00:00:03Z", 1000),
    { type: "assistant", uuid: "limit", timestamp: "2026-11-01T00:01:00Z", apiErrorParams: { rate_limit_info: { isUsingOverage: false } },
      message: { id: "err", role: "assistant", model: "<synthetic>", content: [{ type: "text", text: "limit reached" }] } },
    reply("msg_2", "2026-11-02T00:00:00Z", 1000),
    reply("msg_3", recent, 1000),
    reply("msg_4", recent, 1, null),
  ));
  const billing = async (args: string[] = []) =>
    callsOf(await run("claude.ts", ["--root", root, ...args])).map((v) => [v.responseId, v.billing]);

  const calls = callsOf(await run("claude.ts", ["--root", root]));
  assert.deepEqual(calls.map((v) => [v.responseId, v.startedAt, v.outputTokens]), [
    ["msg_1", Date.parse("2026-11-01T00:00:01Z"), 1000],
    ["msg_2", Date.parse("2026-11-02T00:00:00Z"), 1000],
    ["msg_3", Date.parse(recent), 1000],
  ]);
  // An hour's cache write costs twice the input price.
  const { providers } = JSON.parse(await readFile(join(historyRoot, "prices.json"), "utf8"));
  const price = providers.anthropic["claude-opus-5-5"];
  assert.ok(Math.abs(calls[0].costUsd as number - (price.input * 3 + price.output) / 1000) < 1e-9);
  assert.equal(calls[0].costSource, "estimated");

  assert.deepEqual(await billing(), [["msg_1", "subscription"], ["msg_2", undefined], ["msg_3", undefined]]);
  assert.deepEqual(await billing(["--billing", "anthropic=payPerUse"]),
    [["msg_1", "subscription"], ["msg_2", "payPerUse"], ["msg_3", "payPerUse"]]);
  const login = (extra: boolean) => writeFile(join(root, ".claude.json"), JSON.stringify({
    oauthAccount: { organizationType: "claude_max", hasExtraUsageEnabled: extra },
  }));
  await login(false);
  assert.deepEqual(await billing(), [["msg_1", "subscription"], ["msg_2", undefined], ["msg_3", "subscription"]]);
  await writeFile(join(root, "settings.json"), JSON.stringify({ env: { ANTHROPIC_API_KEY: "x" } }));
  assert.equal((await billing())[2][1], undefined);
  await writeFile(join(root, "settings.json"), "{}");
  await login(true);
  assert.equal((await billing())[2][1], undefined);
});

test("Codex records each call once across repeats and forks", async () => {
  const root = await fixture("codex-calls");
  await mkdir(join(root, "sessions"), { recursive: true });
  const count = (time: string, total: number, limits: unknown) => ({
    timestamp: time, type: "event_msg", payload: {
      type: "token_count", rate_limits: limits, info: {
        total_token_usage: { total_tokens: total },
        last_token_usage: { input_tokens: 100, cached_input_tokens: 60, output_tokens: 20, reasoning_output_tokens: 8 },
      },
    },
  });
  const plan = (used: number, credits: boolean) => ({ plan_type: "plus", credits: { has_credits: credits }, primary: { used_percent: used } });
  const turn = { timestamp: "2026-11-01T00:00:00Z", type: "turn_context", payload: { turn_id: "t1", model: "gpt-6.1-sol" } };
  await writeFile(join(root, "sessions", "rollout-a.jsonl"), lines(
    { timestamp: "2026-11-01T00:00:00Z", type: "session_meta", payload: { id: "a", session_id: "a", cwd: "/repo" } },
    turn,
    count("2026-11-01T00:00:01Z", 120, plan(100, false)),
    count("2026-11-01T00:00:02Z", 120, plan(100, false)),
    count("2026-11-01T00:00:03Z", 240, plan(40, true)),
    count("2026-11-01T00:00:04Z", 360, plan(100, true)),
    count("2026-11-01T00:00:05Z", 480, null),
  ));
  await writeFile(join(root, "sessions", "rollout-b.jsonl"), lines(
    { timestamp: "2026-11-02T00:00:00Z", type: "session_meta", payload: { id: "b", session_id: "a", parent_thread_id: "a", cwd: "/repo" } },
    { ...turn, timestamp: "2026-11-02T00:00:00Z" },
    count("2026-11-02T00:00:00Z", 120, plan(100, false)),
    { timestamp: "2026-11-02T00:00:01Z", type: "turn_context", payload: { turn_id: "t2", model: "gpt-6.1-sol" } },
    count("2026-11-02T00:00:02Z", 240, plan(1, false)),
  ));
  const calls = callsOf(await run("codex.ts", ["--root", root]));
  assert.deepEqual(calls.map((v) => [v.callerId, v.billing]), [
    ["a", "subscription"], ["a", "subscription"], ["a", undefined], ["a", undefined],
    ["a/b", "subscription"], ["a/b", "subscription"],
  ]);
  assert.deepEqual([calls[0].inputTokens, calls[0].cacheReadTokens, calls[0].outputTokens, calls[0].reasoningTokens], [40, 60, 20, 8]);
  assert.equal(calls[0].costSource, "estimated");
  assert.equal(calls[4].key, calls[0].key);
  assert.equal(new Set(calls.map((v) => v.key)).size, 5);
});
