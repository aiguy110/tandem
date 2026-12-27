// Run with: bun test scripts/roadmap.test.ts
import { expect, test } from "bun:test";
import { decide, IDLE_GRACE_MS, type Live, parseRoadmap } from "../.tandem/scripts/roadmap.ts";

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
const run = (live: Record<string, Partial<Live>> = {}, sessions: Record<string, string> = {}, gate = "", graph = items) => {
  const docs = new Map(Object.entries(live).map(([id, l]) => [id, { revision: 1, ...l } as Live]));
  const plan = decide(graph, docs, new Map(Object.entries(sessions)), () => gate, now);
  return { ...plan, woken: plan.wakes.map((w) => `${w.item.id} ${w.reason}`), why: Object.fromEntries(plan.view.map((v) => [v.id, v.why])) };
};
const asks = { state: "blocked", blockedOn: { who: "user", what: "a choice" } } as const;

test("starts independent items in order, up to the limit", () => {
  const plan = run();
  expect(plan.woken).toEqual(["1.2 ready", "1.5 ready"]);
  expect(plan.why).toMatchObject({ "1.4": "needs 1.2", "1.6": "2 items are already in progress" });
});

test("a shared area and a closed gate hold only their own items", () => {
  const plan = run({}, {}, "no quota left");
  expect(plan.woken).toEqual(["1.2 ready", "1.6 ready"]);
  expect(plan.why["1.5"]).toBe("no quota left");
  expect(run({ "1.2": { state: "doing" } }, { "1.2": "working" }, "x", items.slice(0, 3)).why["1.3"]).toBe("1.2 is changing ui");
});

test("nothing is started twice, and an item at work is left alone", () => {
  const plan = run({ "1.2": { state: "doing" }, "1.5": { state: "doing" } }, { "1.2": "working", "1.5": "blocked" });
  expect(plan.wakes).toEqual([]);
  expect(plan.patches).toEqual([]);
});

test("an item blocked on the user holds only what depends on it", () => {
  expect(run({ "1.2": asks }).woken).toEqual(["1.3 ready", "1.5 ready"]);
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

test("finished and removed items lose their live state", () => {
  expect(run({ "1.1": { state: "doing" }, "9.9": asks }).drops).toEqual(["1.1", "9.9"]);
});

test("a finished roadmap wakes no one", () => {
  const plan = run({}, {}, "", items.slice(0, 1));
  expect([plan.wakes, plan.view]).toEqual([[], []]);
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
