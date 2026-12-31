import { existsSync } from "node:fs";
import { basename, dirname, relative } from "node:path";
import { defineHistoryImporter, type HistoryCall, type HistoryCallBilling, type HistoryEntry, type HistoryEntryClass, type HistorySession } from "../sdk.ts";
import { billingArg, callKey, knownBilling, tokens } from "../usage.ts";
import {
  argValue, entries as normalize, homePath, object, readJSONLines, readLeadingRecord,
  roleClass, sameCheckpoint, sourceCheckpoint, stableId, string, timestamp, walk,
} from "./common.ts";

export interface PiSessionImporterOptions {
  id: string;
  // Environment variable that relocates the session store, if the harness has one.
  rootEnv?: string;
  defaultRoot: string;
  // oh-my-pi writes each subagent's transcript into the artifacts directory
  // beside its root session: `<root>/<agentId>.jsonl`, a nested subagent as
  // `<root>/<parentAgentId>.<agentId>.jsonl`. Index those as child sessions
  // of the root instead of as sessions of their own.
  nestedSubagents?: boolean;
}

// oh-my-pi's advisor transcripts share the artifacts directory but are not
// subagents (omp: advisor/transcript-names.ts).
const ADVISOR_STEM = "__advisor";

// Messages are classified by role. Summaries are prose; harness-injected
// custom messages are instructions; other record types are metadata.
function recordClass(kind: string, role: string): HistoryEntryClass {
  if (kind === "message") return roleClass(role);
  if (kind === "compaction" || kind.includes("summary")) return "summary";
  return kind === "custom_message" ? "system" : "meta";
}

// The provider omp sessions reach the fleet's models under. Those calls go
// through Tandem's own /v1, which records them.
const TANDEM_PROVIDER = "tandem";

/**
 * The model calls in a transcript: assistant turns, and the `model_usage`
 * records oh-my-pi writes for calls outside the conversation (titles,
 * compaction, judgments). A record without its own billing was made with a
 * subscription when the file pins an account for the provider, because only
 * accounts signed in with OAuth are pinned.
 */
function modelCalls(records: Array<Record<string, unknown>>, configured: Map<string, HistoryCallBilling>): HistoryCall[] {
  const pinned = new Set(records.filter((row) => row.type === "credential_pin").map((row) => string(row.provider)));
  const calls: HistoryCall[] = [];
  for (const row of records) {
    const message = object(row.message);
    const call = row.type === "model_usage" ? row
      : row.type === "message" && message?.role === "assistant" ? message : undefined;
    const provider = string(call?.provider);
    const model = string(call?.model);
    const startedAt = timestamp(message?.timestamp ?? row.timestamp);
    const usage = object(call?.usage);
    if (!call || !provider || !model || startedAt === undefined || !usage || provider === TANDEM_PROVIDER) continue;
    const input = tokens(usage.input);
    const output = tokens(usage.output);
    const cacheRead = tokens(usage.cacheRead);
    const cacheWrite = tokens(usage.cacheWrite);
    // Usage starts at zero and stays there when the reply never reported any.
    const reported = Boolean(input || output || cacheRead || cacheWrite);
    // Zero is what a model without a price costs.
    const cost = object(usage.cost)?.total;
    const priced = reported && typeof cost === "number" && Number.isFinite(cost) && cost > 0;
    const responseId = string(call.responseId);
    calls.push({
      key: responseId ? callKey(provider, responseId, startedAt)
        : callKey(provider, model, string(row.id), startedAt, input, output, cacheRead, cacheWrite),
      startedAt, provider, model, responseId,
      billing: knownBilling(call.billing) ?? (pinned.has(provider) ? "subscription" : configured.get(provider)),
      outcome: call.stopReason === "error" ? "error" : call.stopReason === "aborted" ? "canceled" : "ok",
      durationMs: typeof call.duration === "number" && call.duration > 0 ? Math.round(call.duration) : undefined,
      ...(reported ? {
        inputTokens: input, outputTokens: output, cacheReadTokens: cacheRead, cacheWriteTokens: cacheWrite,
        reasoningTokens: tokens(usage.reasoningTokens),
      } : {}),
      ...(priced ? { costUsd: cost, costSource: "estimated" as const } : {}),
    });
  }
  return calls;
}

// Pi's JSONL session tree is shared by harnesses built on its runtime
// (oh-my-pi), so the scanner is parameterized by store location.
export function piSessionImporter(options: PiSessionImporterOptions) {
  return defineHistoryImporter({
    id: options.id,
    // 2: entries carry a class; tool calls are split from assistant prose.
    // 3: model calls, from advisor transcripts too.
    version: 3,
    async scan(ctx) {
      const configured = billingArg(ctx.args);
      const root = argValue(ctx.args, "--root") ??
        (options.rootEnv ? process.env[options.rootEnv] : undefined) ?? options.defaultRoot;
      // Root session IDs by root transcript path, read once per scan.
      const rootIds = new Map<string, string | undefined>();
      for await (const path of walk(root, [".jsonl"])) {
        const rootPath = `${dirname(path)}.jsonl`;
        const nested = options.nestedSubagents && existsSync(rootPath);
        const agentId = basename(path, ".jsonl");
        const advisor = nested && (agentId === ADVISOR_STEM || agentId.startsWith(`${ADVISOR_STEM}.`));
        const checkpoint = await sourceCheckpoint(path);
        const sourceKey = path;
        ctx.source(sourceKey);
        if (!checkpoint || sameCheckpoint(ctx.checkpoints.get(sourceKey), checkpoint)) continue;
        const records = await readJSONLines(path);
        const header = records.map(({ value }) => object(value))
          .find((v) => v?.type === "session");
        if (!header) continue;
        let subagent: { id: string; parentId: string } | undefined;
        if (nested) {
          if (!rootIds.has(rootPath)) {
            const rootHeader = await readLeadingRecord(rootPath, (v) => v.type === "session");
            rootIds.set(rootPath, string(rootHeader?.id));
          }
          const rootId = rootIds.get(rootPath);
          // Without its root's ID a subagent cannot be linked or addressed.
          if (!rootId) continue;
          const dot = agentId.lastIndexOf(".");
          subagent = {
            id: `${rootId}/${agentId}`,
            parentId: dot > 0 ? `${rootId}/${agentId.slice(0, dot)}` : rootId,
          };
        }
        const rows = records.map(({ value }) => object(value)).filter((row) => row !== undefined);
        const calls = modelCalls(rows, configured);
        if (advisor && subagent) {
          await ctx.calls({ callerId: subagent.id, sourceKey, calls, checkpoint });
          continue;
        }
        const sessionId = subagent?.id ?? string(header.id) ?? stableId(path);
        const entries: HistoryEntry[] = [];
        for (const { value, line } of records) {
          const row = object(value);
          if (!row || row.type === "session") continue;
          const kind = string(row.type) ?? "message";
          const message = object(row.message);
          const role = string(message?.role) ?? (kind.includes("summary") || kind === "compaction" ? "system" : "");
          entries.push(...normalize(
            string(row.id) ?? `${line}`, line, role, kind, recordClass(kind, role),
            message?.content ?? row.summary ?? row.content ?? row,
            row.timestamp ?? message?.timestamp,
          ));
        }
        const times = entries.map((v) => v.timestamp).filter((v): v is number => v !== undefined);
        const session: HistorySession = {
          id: sessionId,
          cwd: string(header.cwd),
          // A subagent is titled by its agent ID, as omp announces it live.
          title: subagent ? agentId : string(header.name) ?? string(header.title) ??
            entries.find((v) => v.class === "user")?.text.slice(0, 120),
          createdAt: timestamp(header.timestamp) ?? times[0],
          updatedAt: times.at(-1) ?? timestamp(header.timestamp),
          // A subagent resumes only as part of its root session.
          resumable: !subagent,
          ...(subagent ? { parentId: subagent.parentId } : {}),
          // Pi stores a tree in one JSONL. All branches are searchable; parent IDs
          // remain in the vendor source, while entry IDs preserve stable nodes.
          sourceMeta: { path: relative(root, path), branches: "all", ...(subagent ? { agentId } : {}) },
        };
        await ctx.session({ session, sourceKey, entries, calls, checkpoint });
      }
    },
  });
}

export default piSessionImporter({
  id: "pi",
  rootEnv: "PI_CODING_AGENT_SESSION_DIR",
  defaultRoot: homePath(".pi", "agent", "sessions"),
});
