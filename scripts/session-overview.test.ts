import { expect, test } from "bun:test";
import { markAddressed, mergeDashboard, replyForInference, triageNeedsUser, updateRows } from "../.tandem/scripts/session-overview.ts";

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
});

test("strips common credentials before truncating the final reply", () => {
  const key = "-----BEGIN OPENSSH PRIVATE KEY-----\n" + "x".repeat(13_000) + "\n-----END OPENSSH PRIVATE KEY-----";
  expect(replyForInference(`The job failed.\n${key}\npassword: 'Never store this'\nBearer fake_token\nUse a fresh key.`))
    .toBe("The job failed.\n[redacted]\npassword=[redacted]\nBearer [redacted]\nUse a fresh key.");
});
