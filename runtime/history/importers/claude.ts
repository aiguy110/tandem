import { readFile } from "node:fs/promises";
import { basename, dirname, join, relative } from "node:path";
import { defineHistoryImporter, type HistoryCall, type HistoryCallBilling, type HistoryEntry, type HistoryEntryClass, type JSONValue } from "../sdk.ts";
import { billingArg, callKey, listCost, tokens } from "../usage.ts";
import {
  argValue, entries as normalize, filenameSessionId, homePath, object, readJSONLines,
  readTextFileSafely, sameCheckpoint, sourceCheckpoint, string,
  timestamp, walk,
} from "./common.ts";

// Only conversation records are prose. Everything else Claude logs (raw API
// request copies, queue operations, attachments, status records) is metadata.
function recordClass(type: string, row: Record<string, unknown>, toolResultFile: string | undefined): HistoryEntryClass {
  if (type === "tool_result" || toolResultFile) return "tool_result";
  if (type === "summary" || row.isCompactSummary === true) return "summary";
  if (type === "user") return row.isMeta === true ? "system" : "user";
  if (type === "assistant") return "assistant";
  return "meta";
}

// A transcript doesn't say which account answered, so today's login speaks
// only for calls this recent.
const LOGIN_SPEAKS_FOR_MS = 24 * 60 * 60 * 1000;

// What makes Claude Code call another account or endpoint than its login's.
const OTHER_ACCOUNT = [
  "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
  "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
];

async function readJSON(path: string): Promise<Record<string, unknown> | undefined> {
  try { return object(JSON.parse(await readFile(path, "utf8"))); } catch { return undefined; }
}

/**
 * Whether Claude Code can only be using its login's plan now: a personal or
 * team subscription without extra usage, and nothing configured that would
 * take calls elsewhere. Reads the account's kind, never its credentials.
 */
async function onSubscription(configRoot: string): Promise<boolean> {
  const state = await readJSON(join(configRoot, ".claude.json")) ?? await readJSON(`${configRoot}.json`);
  const account = object(state?.oauthAccount);
  if (!/^claude_(pro|max|team)$/.test(string(account?.organizationType) ?? "")) return false;
  if (account?.hasExtraUsageEnabled !== false) return false;
  const approved = object(state?.customApiKeyResponses)?.approved;
  if (Array.isArray(approved) && approved.length > 0) return false;
  const settings = await readJSON(join(configRoot, "settings.json"));
  const env = object(settings?.env) ?? {};
  // Tandem names, without values, the variables its own environment has.
  const daemonEnv = (process.env.TANDEM_ENV_NAMES ?? "").split(",");
  return !settings?.apiKeyHelper && !OTHER_ACCOUNT.some((name) => name in env || daemonEnv.includes(name));
}

/**
 * A transcript's model calls. A reply is logged as one record per content
 * block, all with its message ID; the last has the final usage. A reply
 * still being written when the file was read is left for the next scan.
 */
function modelCalls(
  rows: Array<Record<string, unknown>>, subscribed: boolean, configured: Map<string, HistoryCallBilling>,
): HistoryCall[] {
  const replies = new Map<string, { message: Record<string, unknown>; startedAt: number; at: number }>();
  // A plan's usage-limit error shows which account the calls before it used.
  let planUntil = -1;
  let last: string | undefined;
  rows.forEach((row, at) => {
    const message = object(row.message);
    const limit = object(object(row.apiErrorParams)?.rate_limit_info);
    if (limit?.isUsingOverage === false) planUntil = at;
    if (row.type === "user") last = undefined;
    const id = string(message?.id);
    const startedAt = timestamp(row.timestamp);
    if (row.type !== "assistant" || !message || !id || startedAt === undefined || message.model === "<synthetic>") return;
    replies.set(id, { message, startedAt: replies.get(id)?.startedAt ?? startedAt, at });
    last = id;
  });
  const calls: HistoryCall[] = [];
  for (const [id, { message, startedAt, at }] of replies) {
    if (id === last && !message.stop_reason) continue;
    const model = string(message.model);
    const usage = object(message.usage);
    if (!model || !usage) continue;
    const provider = id.startsWith("msg_bdrk_") ? "amazon-bedrock" : id.startsWith("msg_vrtx_") ? "google-vertex" : "anthropic";
    const plan = provider === "anthropic" &&
      (at < planUntil || (subscribed && startedAt > Date.now() - LOGIN_SPEAKS_FOR_MS));
    const call: HistoryCall = {
      key: callKey("anthropic", id), startedAt, provider, model, responseId: id,
      billing: plan ? "subscription" : configured.get(provider),
      inputTokens: tokens(usage.input_tokens), outputTokens: tokens(usage.output_tokens),
      cacheReadTokens: tokens(usage.cache_read_input_tokens), cacheWriteTokens: tokens(usage.cache_creation_input_tokens),
    };
    // Fast mode has its own price, which the list doesn't have.
    const cost = usage.speed === "fast" ? undefined
      : listCost(provider, model, call, tokens(object(usage.cache_creation)?.ephemeral_1h_input_tokens));
    if (cost !== undefined) Object.assign(call, { costUsd: cost, costSource: "estimated" });
    calls.push(call);
  }
  return calls;
}

export default defineHistoryImporter({
  id: "claude",
  // 2: subagent transcripts became child sessions; version 1 had indexed
  // them under their parent's ID, replacing the parent's transcript.
  // 3: entries carry a class; tool blocks are split from message prose.
  // 4: model calls.
  version: 4,
  async scan(ctx) {
    const configRoot = argValue(ctx.args, "--root") ??
      process.env.CLAUDE_CONFIG_DIR ?? homePath(".claude");
    const root = join(configRoot, "projects");
    const configured = billingArg(ctx.args);
    const subscribed = await onSubscription(configRoot);
    for await (const path of walk(root, [".jsonl"])) {
      // Spilled tool results are .txt and therefore never mistaken for sessions.
      const transcriptCheckpoint = await sourceCheckpoint(path);
      const sourceKey = path;
      if (!transcriptCheckpoint) continue;
      ctx.source(sourceKey);
      // A subagent (Task) transcript lives at
      // `<project>/<session>/subagents/agent-<agentId>.jsonl`, beside its
      // `.meta.json`; its records carry the parent's sessionId.
      const subagentDir = basename(dirname(path)) === "subagents";
      const sessionDir = subagentDir ? dirname(dirname(path)) : join(dirname(path), filenameSessionId(path));
      const metaPath = subagentDir ? path.replace(/\.jsonl$/, ".meta.json") : undefined;
      const spills: Record<string, JSONValue> = {};
      const spillRoot = join(sessionDir, "tool-results");
      for await (const spill of walk(spillRoot, [".txt"])) {
        spills[basename(spill)] = await sourceCheckpoint(spill) ?? null;
      }
      const checkpoint: JSONValue = metaPath
        ? { transcript: transcriptCheckpoint, spills, meta: await sourceCheckpoint(metaPath) ?? null }
        : { transcript: transcriptCheckpoint, spills };
      if (sameCheckpoint(ctx.checkpoints.get(sourceKey), checkpoint)) continue;
      const records = await readJSONLines(path);
      const entries: HistoryEntry[] = [];
      let cwd: string | undefined;
      let sessionId: string | undefined;
      let agentId: string | undefined;
      // Resuming or rewinding a session can re-append records Claude already
      // wrote, with their original uuid. The first copy is kept.
      const seen = new Set<string>();
      for (const { value, line } of records) {
        const row = object(value);
        if (!row) continue;
        const id = string(row.uuid) ?? string(row.id) ?? `${line}`;
        if (seen.has(id)) continue;
        seen.add(id);
        cwd ??= string(row.cwd);
        sessionId ??= string(row.sessionId) ?? string(row.session_id);
        agentId ??= string(row.agentId);
        const message = object(row.message);
        const type = string(row.type) ?? "message";
        const role = string(message?.role) ?? (type === "user" || type === "assistant" ? type : "");
        let content: unknown = message?.content ?? row.content ?? row.summary;
        // Claude may replace a large tool result with a file reference. Only
        // follow a basename inside this session's own tool-results directory.
        const ref = string(row.toolResultFile) ?? string(row.tool_result_file);
        if (!content && ref && basename(ref) === ref) {
          content = await readTextFileSafely(join(spillRoot, ref));
        }
        entries.push(...normalize(
          id, line, role, type, recordClass(type, row, ref),
          content, row.timestamp ?? message?.timestamp,
        ));
      }
      if (!entries.length) continue;
      const calls = modelCalls(records.map(({ value }) => object(value)).filter((row) => row !== undefined), subscribed, configured);
      const times = entries.map((v) => v.timestamp).filter((v): v is number => v !== undefined);
      if (metaPath) {
        const parentId = sessionId ?? basename(sessionDir);
        agentId ??= filenameSessionId(path).replace(/^agent-/, "");
        let meta: Record<string, unknown> | undefined;
        try { meta = object(JSON.parse(await readTextFileSafely(metaPath) ?? "null")); } catch { /* titled by agent ID */ }
        const description = string(meta?.description);
        const agentType = string(meta?.agentType);
        await ctx.session({
          session: {
            id: `${parentId}/${agentId}`, parentId, cwd,
            title: description ?? agentType ?? agentId,
            createdAt: times[0], updatedAt: times.at(-1),
            // A subagent resumes only as part of its parent session.
            resumable: false,
            sourceMeta: {
              path: relative(configRoot, path), agentId,
              ...(description ? { description } : {}),
              ...(agentType ? { agentType } : {}),
            },
          },
          sourceKey, entries, calls, checkpoint,
        });
        continue;
      }
      await ctx.session({
        session: {
          id: sessionId ?? filenameSessionId(path),
          cwd,
          title: entries.find((v) => v.class === "user")?.text.slice(0, 120),
          createdAt: times[0], updatedAt: times.at(-1), resumable: true,
          sourceMeta: { path: relative(configRoot, path) },
        },
        sourceKey, entries, calls, checkpoint,
      });
    }
  },
});
