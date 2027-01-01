// Run with: bun test scripts/roadmap.test.ts
import { expect, test } from "bun:test";
import { decide, IDLE_GRACE_MS, type Live, type Pool, parseRoadmap, quotaUsage, SPACING_MS } from "../.tandem/scripts/roadmap.ts";

const now = Date.parse("2026-12-27T12:00:00Z");
const table = (...rows: string[]) => parseRoadmap(["| Item | Needs | Touches | Done |", "|---|---|---|---|", ...rows].join("\n"));
const items = table(
  "| 1.1 Base | | db | v1 |",
  "| 1.2 Button | 1.1 | ui | |",
  "| 1.3 Polish | | ui, docs | |",
  "| 1.4 Report | 1.2 | | |",
  "| 1.5 Bot | gate:quota | bot | |",
  "| 1.6 Search | | search | |",
);
const run = (live: Record<string, Partial<Live>> = {}, sessions: Record<string, string> = {}, gate = "", graph = items, pace = { usage: "", lastStart: 0 }, action?: Parameters<typeof decide>[5]) => {
  const docs = new Map(Object.entries(live).map(([id, l]) => [id, { revision: 1, ...l } as Live]));
  const plan = decide(graph, docs, new Map(Object.entries(sessions)), () => gate, now, pace, action);
  return { ...plan, woken: plan.wakes.map((w) => `${w.item.id} ${w.reason}`), why: Object.fromEntries(plan.view.map((v) => [v.id, v.why])) };
};
const asks = { state: "blocked", blockedOn: { who: "user", what: "a choice" } } as const;

test("starts one item at a time, spaced apart and up to the limit", () => {
  const plan = run();
  expect(plan.woken).toEqual(["1.2 ready"]);
  expect(plan.why).toMatchObject({ "1.4": "needs 1.2", "1.6": "a new item started recently; next after 2026-12-27T12:25Z" });
  const after = (ago: number, live = {}) => run(live, { "1.2": "working", "1.5": "working" }, "", items, { usage: "", lastStart: now - ago }).woken;
  expect(after(SPACING_MS - 1, { "1.2": { state: "doing" } })).toEqual([]);
  expect(after(SPACING_MS, { "1.2": { state: "doing" } })).toEqual(["1.5 ready"]);
  expect(after(SPACING_MS, { "1.2": { state: "doing" }, "1.5": { state: "doing" } })).toEqual([]);
});

test("spacing does not delay begun items, but usage holds everything", () => {
  const live = { "1.2": { state: "doing", idleSince: 1 }, "1.6": { state: "ready" } } as const;
  expect(run(live, {}, "", items, { usage: "", lastStart: now }).woken).toEqual(["1.2 stopped", "1.6 unblocked"]);
  const held = run(live, {}, "", items, { usage: "used up", lastStart: 0 });
  expect(held.woken).toEqual([]);
  expect(held.why).toMatchObject({ "1.2": "its session stopped; used up", "1.6": "used up" });
});

test("refresh is read-only even when automatic work could start or be retried", () => {
  const plan = run({ "1.2": { state: "doing", idleSince: 1 }, "1.6": { state: "ready" } }, {}, "", items, { usage: "", lastStart: 0 }, { kind: "refresh" });
  expect(plan.woken).toEqual([]);
  expect(plan.patches).toEqual([]);
  expect(plan.view.find((row) => row.id === "1.6")?.canStart).toBe(true);
});

test("Start now selects only the requested item, without quota but with normal eligibility checks", () => {
  const request = (item: string, live: Record<string, Partial<Live>> = {}, gate = "", lastStart = 0, sessions = {}) =>
    run(live, sessions, gate, items, { usage: "used up", lastStart }, { kind: "start", item });
  const due = { state: "blocked", blockedOn: { who: "external", what: "review", checkAfter: "2026-12-26" } } as const;
  const doing = { state: "doing", idleSince: 1 } as const;
  const ready = { state: "ready" } as const;
  expect(request("1.6", { "1.2": doing }).woken).toEqual(["1.6 ready"]);
  expect(request("1.6", { "1.6": ready }, "", now).woken).toEqual(["1.6 unblocked"]);
  expect(request("1.6", { "1.6": ready }, "", now, { "1.6": "working" }).woken).toEqual([]);
  expect(request("1.6", {}, "", now - SPACING_MS + 1).woken).toEqual([]);
  expect(request("1.6", {}, "", now - SPACING_MS).woken).toEqual(["1.6 ready"]);
  expect(request("1.6", { "1.6": due }).woken).toEqual([]);
  expect(request("1.4").woken).toEqual([]);
  expect(request("1.5", {}, "gate closed").woken).toEqual([]);
  expect(request("1.3", { "1.2": doing }).woken).toEqual([]);
  expect(request("1.6", { "1.2": doing, "1.5": doing }).woken).toEqual([]);
  expect(request("1.1").woken).toEqual([]);
});

const DAY = 86_400_000;
const pool = (short: number | undefined, weekly: number | undefined, daysLeft = 3.5, extra: Partial<Pool> = {}): Pool => ({
  poolId: "anthropic:1a2b",
  meters: [
    { meterId: "5h", label: "5-hour", usedPercent: short, window: "PT5H", resetsAt: new Date(now + 3_600_000).toISOString() },
    { meterId: "7d", label: "Weekly", usedPercent: weekly, window: "P7D", resetsAt: new Date(now + daysLeft * DAY).toISOString() },
  ],
  ...extra,
});

const usage = (pools: Pool[], model = "anthropic/opus") => quotaUsage({ agent: "omp", model, pools, readAt: now }, now);

test("usage switches pools with the selected model and ignores the old provider's exhaustion", () => {
  const pools = [pool(100, 100, 3.5, { state: "exhausted" }), pool(20, 35, 3.5, { poolId: "openai-codex:1" })];
  expect(usage(pools).hold).toContain("50%");
  expect(usage(pools, "openai-codex/gpt-6.2-sol")).toMatchObject({
    hold: "",
    meters: [{ hours: 5, used: 20, limit: 50, paused: false }, { hours: 168, used: 35, limit: 60, paused: false }],
  });
  expect(usage(pools, "unqualified").hold).toContain("Cannot determine");
  expect(quotaUsage({ agent: "claude", pools: [pool(50, 0, 3.5, { poolId: "plan" })], readAt: now }, now).hold)
    .toContain("below 50%");
  expect(quotaUsage({ agent: "codex", pools: [pool(0, 61, 3.5, { poolId: "codex" })], readAt: now }, now).hold)
    .toContain("at most 60%");
});

test("usage holds at half the 5-hour limit and 10 points ahead of an even week", () => {
  expect(usage([pool(49, 60)]).hold).toBe("");
  expect(usage([pool(50, 0)])).toMatchObject({
    hold: "5-hour is 50% used; work waits until it is below 50%",
    meters: [{ used: 50, limit: 50, paused: true }, { used: 0, limit: 60, paused: false }],
  });
  expect(usage([pool(0, 61)])).toMatchObject({
    hold: "Weekly is 61% used; work waits until it is at most 60%",
    meters: [{ paused: false }, { used: 61, limit: 60, paused: true }],
  });
  expect(usage([pool(0, 11, 7)]).hold).toContain("at most 10%");
  expect(usage([pool(0, 99, 0.1)]).hold).toBe("");
});

test("unknown usage holds, and a window that has reset does not", () => {
  expect(usage([]).hold).toContain("no anthropic usage limits");
  expect(usage([{ ...pool(0, 0), poolId: "openai-codex:1" }]).hold).toContain("no anthropic");
  expect(usage([pool(undefined, 0)])).toMatchObject({
    hold: "5-hour: usage is unknown",
    meters: [{ used: undefined, paused: true }, { used: 0, paused: false }],
  });
  expect(usage([{ poolId: "anthropic", meters: [{ meterId: "balance" }] }]).hold).toContain("no anthropic");
  const reset = pool(100, 0, 3.5, { state: "exhausted" });
  reset.meters[0].resetsAt = new Date(now - 1).toISOString();
  expect(usage([reset])).toMatchObject({ hold: "", meters: [{ used: undefined, paused: false }, { used: 0 }] });
  expect(usage([pool(0, 0, 3.5, { state: "exhausted", label: "Claude" })]).hold).toBe("Claude is used up");
});

test("a shared area and a closed gate hold only their own items", () => {
  const plan = run({}, {}, "no quota left");
  expect(plan.woken).toEqual(["1.2 ready"]);
  expect(plan.why["1.5"]).toBe("no quota left");
  expect(run({ "1.2": { state: "doing" } }, { "1.2": "working" }, "x", items.slice(0, 3)).why["1.3"]).toBe("1.2 is changing ui");
});

test("nothing is started twice, and an item at work is left alone", () => {
  const plan = run({ "1.2": { state: "doing" }, "1.5": { state: "doing" } }, { "1.2": "working", "1.5": "blocked" });
  expect(plan.wakes).toEqual([]);
  expect(plan.patches).toEqual([]);
});

test("an item blocked on the user holds only what depends on it", () => {
  expect(run({ "1.2": asks }).woken).toEqual(["1.3 ready"]);
});

test("three open questions pause new items but not begun ones", () => {
  const plan = run({ "1.2": asks, "1.3": asks, "1.5": asks });
  expect(plan.wakes).toEqual([]);
  expect(plan.why["1.6"]).toBe("3 items are waiting for the user");
  const graph = [...items, ...table("| 1.7 More | | more | |")];
  expect(run({ "1.2": asks, "1.3": asks, "1.5": asks, "1.7": { state: "ready" } }, {}, "", graph).woken).toEqual(["1.7 unblocked"]);
});

test("a cleared or due item resumes before new ones", () => {
  const due = { state: "blocked", blockedOn: { who: "external", what: "vendor", checkAfter: "2026-12-27" } } as const;
  const later = { state: "blocked", blockedOn: { who: "external", what: "vendor", checkAfter: "2026-12-28" } } as const;
  expect(run({ "1.6": { state: "ready" }, "1.5": due }).woken).toEqual(["1.5 check", "1.6 unblocked"]);
  expect(run({ "1.6": later }).why["1.6"]).toBe("external: vendor");
});

test("a stopped session is woken again after the grace period, then given up", () => {
  const session = { "1.2": "idle" };
  expect(run({ "1.2": { state: "doing" } }, session).patches).toEqual([{ id: "1.2", merge: { idleSince: now } }]);
  const stopped = (nudges: number, ago: number) => run({ "1.2": { state: "doing", idleSince: now - ago, nudges } }, session).woken[0];
  expect(stopped(0, IDLE_GRACE_MS - 1)).toBe("1.5 ready");
  expect(stopped(0, IDLE_GRACE_MS)).toBe("1.2 stopped");
  expect(stopped(2, IDLE_GRACE_MS)).toBe("1.2 stalled");
  // Working again clears the record; a closed session counts as stopped.
  expect(run({ "1.2": { state: "doing", idleSince: 1, nudges: 1 } }, { "1.2": "working" }).patches[0].merge).toEqual({ idleSince: null, nudges: null });
  expect(run({ "1.2": { state: "doing", idleSince: 1 } }).woken).toContain("1.2 stopped");
});

test("an open approval in the session is shown on a blocked item", () => {
  const row = (status?: string) => run({ "1.2": asks }, status ? { "1.2": status } : {}).view.find((v) => v.id === "1.2");
  expect(row("blocked")).toMatchObject({ state: "blocked", approval: true });
  expect(row("idle")).not.toHaveProperty("approval");
  expect(row()).not.toHaveProperty("approval");
});

test("finished and removed items lose their live state", () => {
  expect(run({ "1.1": { state: "doing" }, "9.9": asks }).drops).toEqual(["1.1", "9.9"]);
});

test("a finished roadmap wakes no one and keeps completion evidence on the board", () => {
  const completion = { at: "2026-12-27T11:54:00Z", sessionId: "tandem-dev-42" };
  const plan = run({ "1.1": { state: "doing", completion } }, {}, "", items.slice(0, 1));
  expect(plan.wakes).toEqual([]);
  expect(plan.view).toEqual([{
    id: "1.1", title: "Base", needs: [], touches: ["db"], state: "done", why: "",
    done: "v1", completedAt: completion.at, sessionId: completion.sessionId,
  }]);
  expect(run().view[0]).toMatchObject({ id: "1.1", state: "done", done: "v1" });
});

test("a broken graph is refused", () => {
  expect(() => table("| 1.1 A | 1.2 | | |", "| 1.2 B | 1.1 | | |")).toThrow("depends on itself");
  expect(() => table("| 1.1 A | 7.7 | | |")).toThrow("unknown item 7.7");
  expect(() => table("| 1.1 A | | | |", "| 1.1 B | | | |")).toThrow("used twice");
  expect(() => table("| 1.1 A | ready |")).toThrow("unreadable");
  expect(() => parseRoadmap("# Nothing")).toThrow("no item tables");
});

test("the real roadmap parses", async () => {
  expect(parseRoadmap(await Bun.file(`${import.meta.dir}/../docs/roadmap.md`).text()).length).toBeGreaterThan(5);
});
