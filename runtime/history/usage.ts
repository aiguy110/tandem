// The model calls a transcript records: how each was billed and what it cost.
import { readFileSync } from "node:fs";
import { stableId } from "./importers/common.ts";
import type { HistoryCall, HistoryCallBilling } from "./sdk.ts";

const BILLINGS: ReadonlySet<string> = new Set(["local", "subscription", "extraUsage", "payPerUse"]);

/**
 * How the user says a provider bills, for calls whose transcript doesn't:
 * `--billing llama.cpp=local,anthropic=subscription`.
 */
export function billingArg(args: string[]): Map<string, HistoryCallBilling> {
  const out = new Map<string, HistoryCallBilling>();
  const at = args.indexOf("--billing");
  if (at < 0) return out;
  for (const pair of (args[at + 1] ?? "").split(",")) {
    const eq = pair.lastIndexOf("=");
    const provider = pair.slice(0, eq).trim();
    const billing = pair.slice(eq + 1).trim();
    if (eq < 1 || !provider || !BILLINGS.has(billing)) {
      throw new Error(`--billing: ${JSON.stringify(pair)} is not <provider>=local|subscription|extraUsage|payPerUse`);
    }
    out.set(provider, billing as HistoryCallBilling);
  }
  return out;
}

/** A billing value a transcript carries, or undefined when it isn't one Tandem knows. */
export function knownBilling(value: unknown): HistoryCallBilling | undefined {
  return typeof value === "string" && BILLINGS.has(value) ? value as HistoryCallBilling : undefined;
}

export function tokens(value: unknown): number | undefined {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : undefined;
}

/**
 * Identifies a call wherever its record is copied: forks and resumed sessions
 * repeat earlier calls, so it must not depend on the file or the session.
 */
export function callKey(...values: Array<string | number | undefined>): string {
  return stableId(...values.map((value) => `${value ?? ""}`));
}

interface Rates { input: number; output: number; cacheRead: number; cacheWrite: number }
interface TieredRates extends Rates {
  longContext?: Rates & { inputThreshold: number; inputThresholdInclusive?: boolean };
}
interface PeakWindow { weekdays: number[]; startMinute: number; endMinute: number }
interface Price extends TieredRates {
  timeBased?: {
    offPeakMultiplier: number;
    peakWindows: PeakWindow[];
    effectiveRates?: Array<TieredRates & { effectiveFrom: number }>;
  };
}

let prices: { providers: Record<string, Record<string, Price>> } | undefined;

/** A model's list price. Transcripts may name a dated snapshot of a listed model. */
function listPrice(provider: string, model: string): Price | undefined {
  prices ??= JSON.parse(readFileSync(new URL("./prices.json", import.meta.url), "utf8")) as NonNullable<typeof prices>;
  const models = prices.providers[provider] ?? {};
  for (const id of [model, model.replace(/-\d{8}$/, "")]) {
    if (Object.hasOwn(models, id)) return models[id];
  }
  return undefined;
}

function isPeak(windows: PeakWindow[], at: Date): boolean {
  const minute = at.getUTCHours() * 60 + at.getUTCMinutes();
  return windows.some((window) => window.weekdays.includes(at.getUTCDay()) &&
    minute >= window.startMinute && minute < window.endMinute);
}

/**
 * What a call costs at `provider`'s pay-per-use list price (prices.json), in
 * US dollars; undefined when the price or the token counts aren't known.
 * Follows oh-my-pi's calculateUsageCost. `cacheWrite1h` is the part of
 * `cacheWriteTokens` kept for an hour, which Anthropic bills at twice input.
 */
export function listCost(
  provider: string, model: string,
  call: Pick<HistoryCall, "startedAt" | "inputTokens" | "cacheReadTokens" | "cacheWriteTokens" | "outputTokens">,
  cacheWrite1h = 0,
): number | undefined {
  const price = listPrice(provider, model);
  if (!price || call.inputTokens === undefined || call.outputTokens === undefined) return undefined;
  const cacheRead = call.cacheReadTokens ?? 0;
  const cacheWrite = call.cacheWriteTokens ?? 0;
  const long = Math.min(cacheWrite1h, cacheWrite);
  let rates: TieredRates = price;
  let due = Number.NEGATIVE_INFINITY;
  for (const dated of price.timeBased?.effectiveRates ?? []) {
    if (dated.effectiveFrom <= call.startedAt && dated.effectiveFrom > due) {
      rates = dated;
      due = dated.effectiveFrom;
    }
  }
  const tier = rates.longContext;
  const prompt = call.inputTokens + cacheRead + cacheWrite;
  const { input, output, cacheRead: read, cacheWrite: write } =
    tier && (prompt > tier.inputThreshold || (tier.inputThresholdInclusive && prompt === tier.inputThreshold)) ? tier : rates;
  const schedule = price.timeBased;
  const multiplier = schedule && !isPeak(schedule.peakWindows, new Date(call.startedAt)) ? schedule.offPeakMultiplier : 1;
  return (input * call.inputTokens + output * call.outputTokens + read * cacheRead +
    write * (cacheWrite - long) + input * 2 * long) / 1_000_000 * multiplier;
}
