import { expect, test } from "bun:test";
import { coverScore, coverTurns, markAddressed, mergeDashboard, notifyAndHandle, replyForInference, requesterOf, triageNeedsUser, turnThreads, updateRows } from "../.tandem/scripts/session-overview.ts";

const row = (sessionId: string, promptId: string, endedAt: number) => ({
  sessionId, promptId, endedAt, name: sessionId, summary: "Build passed.", detail: "Two checks passed.", needsUser: false,
});

test("an older event cannot replace a newer turn; a late verdict can update the same turn", () => {
  const newest = row("work", "new", 2);
  const rows = [newest, row("another", "other", 1)];
  expect(updateRows(rows, row("work", "old", 1))).toBe(rows);
  expect(updateRows(rows, { ...newest })).toBe(rows);
  expect(updateRows(rows, { ...newest, needsUser: true })).toEqual([{ ...newest, needsUser: true }, rows[1]]);
  expect(updateRows(rows, { ...newest, bin: "task_done" })).toEqual([{ ...newest, bin: "task_done" }, rows[1]]);
});

test("a turn sorted as blocked or needing a decision waits on the user even with an unsure verdict", () => {
  expect(triageNeedsUser({ bin: "needs_decision", needsUser: false })).toBe(true);
  expect(triageNeedsUser({ bin: "next_steps", needsUser: true })).toBe(true);
  expect(triageNeedsUser({ bin: "question_answered", needsUser: false })).toBe(false);
  expect(triageNeedsUser(undefined)).toBeUndefined();
});

test("keeps the newest rows under the collection byte limit even with multibyte data", () => {
  let rows: Parameters<typeof updateRows>[0] = [];
  for (let i = 0; i < 60; ++i) {
    rows = updateRows(rows, { ...row(`session-${i}`, `prompt-${i}`, i), detail: "例".repeat(460) });
  }
  expect(rows.map(r => r.endedAt)).toEqual(Array.from({ length: 40 }, (_, i) => 59 - i));
  const newRow = { ...row("large", "large", 60), detail: "例".repeat(460), summary: "例".repeat(240), name: "例".repeat(160) };
  for (let i = 60; i < 120; ++i) rows = updateRows(rows, { ...newRow, sessionId: `session-${i}`, endedAt: i });
  expect(rows[0].endedAt).toBe(119);
  expect(rows.length).toBeLessThan(40);
  expect(Buffer.byteLength(JSON.stringify({ rows }))).toBeLessThanOrEqual(64_000);
});

test("revises only the overview and refuses broken or ambiguous dashboard anchors", () => {
  const board = '<main><div id="summary"></div><div id="board"></div></main>';
  const merged = mergeDashboard(board, "<section>one</section>");
  expect(mergeDashboard(merged, "<section>two</section>")).toBe(mergeDashboard(board, "<section>two</section>"));
  expect(merged).toContain('<div id="board"></div></main>');
  expect(() => mergeDashboard(board + board, "section")).toThrow();
  expect(() => mergeDashboard(merged.replace("<!-- tandem:session-overview:end -->", ""), "section")).toThrow();
});

test("notifies before handling only event turns still covered by the saved dashboard", async () => {
  const newest = row("work", "new", 2);
  const pending = { ...row("needs user", "action", 1), needsUser: true };
  const blocked = { ...row("stuck", "ask", 1), needsUser: true, bin: "blocked" };
  const refs = new Map([newest, pending, row("work", "old", 0), row("evicted", "one", 0)]
    .map(ref => [JSON.stringify([ref.sessionId, ref.promptId]), ref]));
  const snapshot = [newest, pending, { ...row("unrelated", "one", 0), needsUser: true }];
  const calls: Array<{ name: string; args: object }> = [];
  const record = async (name: string, args: object) => { calls.push({ name, args }); };
  await notifyAndHandle(record, [row("unrelated", "one", 0)], refs);
  expect(calls).toEqual([]);

  await expect(notifyAndHandle(async (name, args) => {
    await record(name, args);
    throw new Error("dashboard not pinned");
  }, snapshot, refs)).rejects.toThrow("dashboard not pinned");
  expect(calls.map(c => c.name)).toEqual(["tandem-control.notification_post"]);

  calls.length = 0;
  await notifyAndHandle(record, snapshot, refs);
  expect(calls.map(c => c.name)).toEqual([
    "tandem-control.notification_post", "tandem-control.turn_mark_handled", "tandem-control.turn_mark_handled",
  ]);
  expect(calls[0].args).toMatchObject({
    message: "2 updates · 2 waiting on you", link: { dashboard: "heimdall", params: "session=needs+user" }, score: 1,
  });
  expect(calls.slice(1).map(c => c.args)).toMatchObject([
    { sessionId: "work", promptId: "new", coveredBy: { dashboard: "heimdall" } },
    { sessionId: "needs user", promptId: "action", coveredBy: { dashboard: "heimdall" } },
  ]);

  // A blocked turn's own card waits for the reply instead.
  calls.length = 0;
  await notifyAndHandle(record, [blocked], new Map([[JSON.stringify(["stuck", "ask"]), blocked]]));
  expect(calls.slice(1)).toEqual([{ name: "tandem-control.turn_card_set",
    args: { sessionId: "stuck", promptId: "ask", summary: "Build passed.", folded: false, clearOn: "reply" } }]);

  calls.length = 0;
  await notifyAndHandle(record, [newest], refs);
  expect(calls[0].args).toMatchObject({ message: "1 update · 0 waiting on you", score: 0.5 });
});

test("a turn the user dealt with stops waiting, except one this run just got", async () => {
  const waiting = (id: string) => ({ ...row(id, id, 1), needsUser: true });
  const rows = [waiting("read"), waiting("unread"), waiting("new"), waiting("gone"), row("fine", "fine", 1)];
  const puts: object[] = [];
  await markAddressed(async (name, args) => {
    if (name.endsWith("collection_get")) return { doc: { revision: 3, data: { rows } } };
    if (name.endsWith("collection_put")) return puts.push(args);
    const { sessionId } = args as { sessionId: string };
    if (sessionId === "gone") throw new Error("turn not found");
    return { cardOpen: sessionId === "unread" };
  }, new Map([[JSON.stringify(["new", "new"]), rows[2]]]));
  const updated = [{ ...rows[0], addressed: true }, ...rows.slice(1)];
  expect(puts).toEqual([{ collection: "session-overview", id: "recent", ifRevision: 3, data: { rows: updated } }]);

  const calls: object[] = [];
  await notifyAndHandle(async (_, args) => { calls.push(args); }, updated, new Map([[JSON.stringify(["fine", "fine"]), rows[4]]]));
  expect(calls[0]).toMatchObject({ message: "1 update · 3 waiting on you" });
});

test("a turn's requests and answers are told apart, and a failed turn has neither", () => {
  const entries = [
    { type: "prompt" }, { type: "prompt", threadId: "job", request: true }, { type: "tool_call" },
    { type: "prompt", threadId: "helper" }, { type: "prompt", threadId: "job" }, { type: "prompt", threadId: "helper" },
  ];
  expect(turnThreads(entries)).toEqual({ asked: ["job"], heard: ["helper"] });
  expect(turnThreads([...entries, { type: "error" }])).toEqual({});
});

test("only a turn that got the answer can cover one, and never one that needs the user", () => {
  const worker = { ...row("worker", "w", 2), asked: ["t"] };
  const requester = { ...row("requester", "r", 1), heard: ["t"] };
  const other = { ...row("other", "o", 3), asked: ["t"], heard: ["else"] };
  expect(requesterOf([other, worker, requester], worker)).toBe(requester);
  expect(requesterOf([other, worker], worker)).toBeUndefined();
  expect(requesterOf([worker, requester], { ...worker, needsUser: true })).toBeUndefined();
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

test("a covered turn is saved, then marked, whichever turn ended first; an unsure one is left alone", async () => {
  const worker = { ...row("worker", "w", 2), asked: ["t"] };
  const requester = { ...row("requester", "r", 1), heard: ["t"] };
  const run = async (score: number, event: typeof worker | typeof requester | null) => {
    let doc: { revision: number; data: unknown } = { revision: 1, data: { rows: [worker, requester] } };
    const writes: Array<{ name: string; args: object }> = [];
    await coverTurns(async (name, args) => {
      if (name.endsWith("collection_get")) return { doc };
      if (name.endsWith("turn_read") && "sessionId" in args) return { finalReply: `reply of ${args.sessionId}` };
      writes.push({ name, args });
      if ("data" in args) doc = { revision: 2, data: args.data };
    }, async (w, r) => {
      expect([w, r]).toEqual(["reply of worker", "reply of requester"]);
      return score;
    }, new Map(event ? [[JSON.stringify([event.sessionId, event.promptId]), event]] : []));
    return writes;
  };
  for (const event of [worker, requester]) {
    const coveredBy = { sessionId: "requester", promptId: "r" };
    expect(await run(0.5, event)).toEqual([
      { name: "tandem-paddlers.collection_put", args: { collection: "session-overview", id: "recent", ifRevision: 1, data: { rows: [{ ...worker, coveredBy }, requester] } } },
      { name: "tandem-control.turn_mark_handled", args: { sessionId: "worker", promptId: "w", reason: "Already reported by requester", coveredBy } },
    ]);
    expect(await run(0.49, event)).toEqual([]);
  }
  expect(await run(1, null)).toEqual([]);
});

test("strips common credentials before truncating the final reply", () => {
  const key = "-----BEGIN OPENSSH PRIVATE KEY-----\n" + "x".repeat(13_000) + "\n-----END OPENSSH PRIVATE KEY-----";
  expect(replyForInference(`The job failed.\n${key}\npassword: 'Never store this'\nBearer fake_token\nUse a fresh key.`))
    .toBe("The job failed.\n[redacted]\npassword=[redacted]\nBearer [redacted]\nUse a fresh key.");
});
