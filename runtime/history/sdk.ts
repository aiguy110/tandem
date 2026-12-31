import { createInterface } from "node:readline";

export const HISTORY_PROTOCOL_VERSION = 1 as const;

export type JSONValue =
  | null
  | boolean
  | number
  | string
  | JSONValue[]
  | { [key: string]: JSONValue };

export interface ImportCheckpoint {
  importerId: string;
  importerVersion: number;
  sourceKey: string;
  checkpoint: JSONValue;
}

export interface HistoryImportRequest {
  protocolVersion: typeof HISTORY_PROTOCOL_VERSION;
  agent: string;
  checkpoints: ImportCheckpoint[];
}

export interface HistorySession {
  id: string;
  cwd?: string;
  title?: string;
  createdAt?: number;
  updatedAt?: number;
  resumable?: boolean;
  /**
   * ID of the session that spawned this one, for a subagent transcript.
   * A child is searchable but never listed or resumed on its own: it is
   * shown, read-only, under its parent when that session's tree is resumed.
   * Its `id` becomes the subagent session's external ID, so use the agent's
   * own child-session ID where it has one (oh-my-pi: `<root id>/<agentId>`).
   */
  parentId?: string;
  sourceMeta?: { [key: string]: JSONValue };
}

/**
 * What an entry holds, independent of the vendor's `role`/`kind` labels.
 * Search indexes only `user`, `assistant` and `summary` entries (and
 * unclassified ones); the rest are kept for transcript replay but never match.
 */
export type HistoryEntryClass =
  | "user" | "assistant" | "summary" | "reasoning"
  | "tool_call" | "tool_result" | "system" | "meta";

export interface HistoryEntry {
  id: string;
  ordinal: number;
  role?: string;
  kind?: string;
  class?: HistoryEntryClass;
  timestamp?: number;
  text: string;
  truncated?: boolean;
}

/** `extraUsage` is use past a subscription's allowance, charged by the token. */
export type HistoryCallBilling = "local" | "subscription" | "extraUsage" | "payPerUse";

/**
 * One model call the harness made. Leave out whatever the transcript doesn't
 * say: a missing token count is unknown, not zero, and a call without
 * `billing` is unclassified, so never guess it.
 */
export interface HistoryCall {
  /**
   * Identifies the call in every copy of its record, so that a fork or a
   * resumed session doesn't count it again. The first copy imported is kept,
   * with its billing.
   */
  key: string;
  startedAt: number;
  provider: string;
  model: string;
  billing?: HistoryCallBilling;
  /** Defaults to `ok`. */
  outcome?: "ok" | "error" | "canceled";
  durationMs?: number;
  /** The provider's ID, which also finds a call Tandem's own `/v1` recorded. */
  responseId?: string;
  /** Leaves out cached tokens. */
  inputTokens?: number;
  cacheReadTokens?: number;
  cacheWriteTokens?: number;
  /** Includes reasoning. */
  outputTokens?: number;
  reasoningTokens?: number;
  costUsd?: number;
  /** `reported` by the provider, or `estimated` from a list price. Required with `costUsd`. */
  costSource?: "reported" | "estimated";
}

export interface CallsImport {
  /** The external ID of the session that made the calls. */
  callerId: string;
  sourceKey: string;
  calls: Iterable<HistoryCall>;
  checkpoint: JSONValue;
}

export interface SessionImport {
  session: HistorySession;
  sourceKey: string;
  entries: AsyncIterable<HistoryEntry> | Iterable<HistoryEntry>;
  /** The model calls the transcript records. */
  calls?: Iterable<HistoryCall>;
  /** Who made `calls`, when that isn't the session's own ID. */
  callerId?: string;
  checkpoint: JSONValue;
}

export interface HistoryImportContext {
  agent: string;
  args: string[];
  checkpoints: ReadonlyMap<string, JSONValue>;
  /** Reports a discovered source even when its checkpoint is unchanged. */
  source(sourceKey: string): void;
  session(value: SessionImport): Promise<void>;
  /** Records a source's model calls without indexing it as a session. */
  calls(value: CallsImport): Promise<void>;
}

export interface HistoryImporter {
  id: string;
  version: number;
  scan(ctx: HistoryImportContext): Promise<void>;
}

export function defineHistoryImporter(importer: HistoryImporter): HistoryImporter {
  return importer;
}

function write(record: unknown): Promise<void> {
  return new Promise((resolve, reject) => {
    const line = `${JSON.stringify(record)}\n`;
    process.stdout.write(line, (error) => error ? reject(error) : resolve());
  });
}

async function readRequest(): Promise<HistoryImportRequest> {
  const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
  for await (const line of lines) {
    const request = JSON.parse(line) as HistoryImportRequest;
    if (request.protocolVersion !== HISTORY_PROTOCOL_VERSION ||
        typeof request.agent !== "string" ||
        !Array.isArray(request.checkpoints)) {
      throw new Error("invalid history import request");
    }
    lines.close();
    return request;
  }
  throw new Error("history import request was not provided");
}

/** @internal Used by Tandem's runner, not by importer modules directly. */
export async function runHistoryImporter(
  importer: HistoryImporter,
  args: string[],
): Promise<void> {
  const request = await readRequest();
  if (!importer || typeof importer.id !== "string" || !importer.id ||
      !Number.isSafeInteger(importer.version) || importer.version < 1 ||
      typeof importer.scan !== "function") {
    throw new Error("invalid history importer export");
  }
  await write({
    type: "hello",
    protocolVersion: HISTORY_PROTOCOL_VERSION,
    importer: { id: importer.id, version: importer.version },
  });
  const checkpoints = new Map(
    request.checkpoints
      .filter(({ importerId, importerVersion }) =>
        importerId === importer.id && importerVersion === importer.version)
      .map(({ sourceKey, checkpoint }) => [sourceKey, checkpoint]),
  );
  const sources = new Set<string>();
  await importer.scan({
    agent: request.agent,
    args,
    checkpoints,
    source(sourceKey) {
      if (!sourceKey) throw new Error("history source key is required");
      sources.add(sourceKey);
    },
    async session(value) {
      sources.add(value.sourceKey);
      await write({
        type: "begin_session",
        mode: "replace",
        sourceKey: value.sourceKey,
        session: value.session,
        callerId: value.callerId,
      });
      for await (const entry of value.entries) {
        await write({ type: "entry", entry });
      }
      for (const call of value.calls ?? []) await write({ type: "call", call });
      await write({
        type: "end_session",
        sourceKey: value.sourceKey,
        checkpoint: value.checkpoint,
      });
    },
    async calls(value) {
      sources.add(value.sourceKey);
      await write({ type: "begin_calls", sourceKey: value.sourceKey, callerId: value.callerId });
      for (const call of value.calls) await write({ type: "call", call });
      await write({ type: "end_calls", sourceKey: value.sourceKey, checkpoint: value.checkpoint });
    },
  });
  await write({ type: "complete", sourceKeys: [...sources].sort() });
}
