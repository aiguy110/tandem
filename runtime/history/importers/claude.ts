import { basename, dirname, join, relative } from "node:path";
import { defineHistoryImporter, type HistoryEntry, type HistoryEntryClass, type JSONValue } from "../sdk.ts";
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

export default defineHistoryImporter({
  id: "claude",
  // 2: subagent transcripts became child sessions; version 1 had indexed
  // them under their parent's ID, replacing the parent's transcript.
  // 3: entries carry a class; tool blocks are split from message prose.
  version: 3,
  async scan(ctx) {
    const configRoot = argValue(ctx.args, "--root") ??
      process.env.CLAUDE_CONFIG_DIR ?? homePath(".claude");
    const root = join(configRoot, "projects");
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
          sourceKey, entries, checkpoint,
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
        sourceKey, entries, checkpoint,
      });
    }
  },
});
