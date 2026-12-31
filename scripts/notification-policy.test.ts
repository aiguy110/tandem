import { expect, test } from "bun:test";
import { coverScore, coverTurns, handleTurn, parseSummary, replyForInference, requesterOf, turnThreads, updateRows, type Row } from "../internal/homebase/scripts/notification-policy.ts";

const row = (sessionId: string, promptId: string, endedAt: number): Row => ({ sessionId, promptId, endedAt, name: sessionId });
const ref = { sessionId: "work", promptId: "p" };

// One turn as Tandem reports it, with the cards calls made on it.
function host(turn: object, updated = true) {
  const cards: object[] = [];
  let saved: Row[] = [];
  return {
    cards,
    turn: { sessionName: "work", ended: true, endedAt: 1, finalReply: "Done.", entries: [], cardOpen: true, ...turn },
    get saved() { return saved; },
    save: async (rows: Row[]) => { saved = rows; },
    async call(name: string, args: object) {
      if (name.endsWith("turn_read")) return this.turn;
      cards.push(args);
      return { updated };
    },
    handle(rows: Row[], summarize?: (reply: string) => Promise<{ summary: string; detail: string }>) {
      return handleTurn(this.call.bind(this), rows, ref, summarize, this.save, 0);
    },
  };
}

test("a turn gets its summary at once and its rule with the verdict, each only once", async () => {
  const h = host({});
  let rows = await h.handle([], async () => ({ summary: "All good.", detail: "Two files." }));
  expect(h.cards).toEqual([{ ...ref, summary: "All good.", detail: "Two files." }]);
  h.turn = { ...h.turn, triage: { bin: "needs_decision", needsUser: false } } as typeof h.turn;
  rows = await h.handle(rows, async () => { throw new Error("summarized twice"); });
  expect(h.cards.slice(1)).toEqual([{ ...ref, folded: false, clearOn: "reply" }]);
  expect(rows[0]).toMatchObject({ needsUser: true, bin: "needs_decision", summarized: true });
  await h.handle(rows, async () => { throw new Error("summarized twice"); });
  expect(h.cards).toHaveLength(2);
  h.turn = { ...h.turn, triage: { bin: "task_done", needsUser: false } } as typeof h.turn;
  await h.handle(rows);
  expect(h.cards.at(-1)).toEqual({ ...ref, folded: true, clearOn: "read" });
});

test("a failed summary keeps the rule that was set and is tried again", async () => {
  const h = host({ triage: { bin: "blocked", needsUser: true } });
  await expect(h.handle([], async () => { throw new Error("model down"); })).rejects.toThrow("model down");
  expect(h.cards).toEqual([{ ...ref, folded: false, clearOn: "reply" }]);
  await h.handle(h.saved, async () => ({ summary: "Waiting.", detail: "" }));
  expect(h.cards.slice(1)).toEqual([{ ...ref, summary: "Waiting.", detail: "" }]);
});

test("a summary that no card took is not counted as given", async () => {
  const h = host({}, false);
  const rows = await h.handle([], async () => ({ summary: "All good.", detail: "" }));
  expect(rows[0].summarized).toBe(false);
});

test("a silent turn and one whose card is gone are left alone", async () => {
  const silent = host({ finalReply: " NO_REPLY\n" });
  expect(await silent.handle([], async () => ({ summary: "x", detail: "" }))).toEqual([]);
  const gone = host({ cardOpen: false });
  await gone.handle([], async () => { throw new Error("summarized"); });
  expect([...silent.cards, ...gone.cards]).toEqual([]);
  await expect(host({ ended: false }).handle([])).rejects.toThrow("not yet readable");
});

test("an older turn does not replace a newer one", () => {
  const rows = [row("work", "new", 2)];
  expect(updateRows(rows, row("work", "old", 1))).toBe(rows);
  let many: Row[] = [];
  for (let i = 0; i < 60; ++i) many = updateRows(many, row(`s${i}`, "p", i));
  expect(many.map(r => r.endedAt)).toEqual(Array.from({ length: 40 }, (_, i) => 59 - i));
});

test("a turn's requests and answers are told apart, and a failed turn has neither", () => {
  const entries = [
    { type: "prompt" }, { type: "prompt", threadId: "job", request: true }, { type: "tool_call" },
    { type: "prompt", threadId: "helper" }, { type: "prompt", threadId: "job" }, { type: "prompt", threadId: "helper" },
  ];
  expect(turnThreads(entries)).toEqual({ asked: ["job"], heard: ["helper"] });
  expect(turnThreads([...entries, { type: "error" }])).toEqual({});
});

test("only a judged turn that does not need the user can be covered, by one that got its answer", () => {
  const worker = { ...row("worker", "w", 2), asked: ["t"], needsUser: false };
  const requester = { ...row("requester", "r", 1), heard: ["t"] };
  expect(requesterOf([worker, requester], worker)).toBe(requester);
  expect(requesterOf([worker, requester], { ...worker, needsUser: true })).toBeUndefined();
  expect(requesterOf([worker, requester], { ...worker, needsUser: undefined })).toBeUndefined();
  expect(requesterOf([worker], worker)).toBeUndefined();
  const both = { ...requester, asked: ["u"], coveredBy: { sessionId: "worker", promptId: "w" } };
  expect(requesterOf([worker, both], worker)).toBeUndefined();
});

test("coverage takes the least sure of the three answers", () => {
  const answers = (covers: number, missing: number, covered: number) =>
    ({ covers: { noul: covers }, missing: { noul: missing }, relation: { probabilities: { covered } } });
  expect(coverScore(answers(0.9, 0.7, 0.8))).toBeCloseTo(0.3);
  expect(coverScore(answers(0.6, 0.1, 0.8))).toBeCloseTo(0.6);
  expect(() => coverScore({ covers: { noul: 1 } })).toThrow();
});

test("a covered turn is marked whichever turn ended last; an unsure, unrelated or cleared one is not", async () => {
  const worker = { ...row("worker", "w", 2), asked: ["t"], needsUser: false };
  const requester = { ...row("requester", "r", 1), heard: ["t"] };
  const run = async (score: number, event: Row, cardOpen = true) => {
    const marks: object[] = [];
    await coverTurns(async (name, args: any) => {
      if (name.endsWith("turn_read")) return { finalReply: `reply of ${args.sessionId}`, cardOpen };
      marks.push(args);
    }, [{ ...worker }, { ...requester }], new Map([[JSON.stringify([event.sessionId, event.promptId]), event]]), async (w, r) => {
      expect([w, r]).toEqual(["reply of worker", "reply of requester"]);
      return score;
    }, async () => {});
    return marks;
  };
  const mark = { sessionId: "worker", promptId: "w", reason: "Already reported by requester", coveredBy: { sessionId: "requester", promptId: "r" } };
  expect(await run(0.5, worker)).toEqual([mark]);
  expect(await run(0.9, requester)).toEqual([mark]);
  expect(await run(0.49, worker)).toEqual([]);
  expect(await run(0.9, row("else", "e", 3))).toEqual([]);
  expect(await run(0.9, worker, false)).toEqual([]);
});

test("the summary model's answer is cut to what a card takes, and may lack a detail", () => {
  const long = parseSummary("```json\n" + JSON.stringify({ summary: `a\nb ${"x".repeat(300)}`, detail: "y".repeat(700) }) + "\n```");
  expect(long.summary).toStartWith("a b x");
  expect([long.summary.length, long.detail.length]).toEqual([240, 600]);
  expect(parseSummary('{"summary":"Done."}')).toEqual({ summary: "Done.", detail: "" });
  expect(() => parseSummary('{"summary":" ","detail":"y"}')).toThrow("Summary model");
  expect(() => parseSummary("null")).toThrow("Summary model");
});

test("credentials do not reach the summary model", () => {
  const text = replyForInference("Set API_KEY=abc123 and Authorization: Bearer xyz.987, then ghp_0123456789abcdef.");
  for (const secret of ["abc123", "xyz.987", "0123456789abcdef"]) expect(text).not.toContain(secret);
});
