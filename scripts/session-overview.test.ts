import { expect, test } from "bun:test";
import { mergeDashboard, notifyAndHandle, replyForInference, updateRows } from "../.tandem/scripts/session-overview.ts";

const row = (sessionId: string, promptId: string, endedAt: number) => ({
  sessionId, promptId, endedAt, name: sessionId, summary: "Build passed.", detail: "Two checks passed.", needsUser: false,
});

test("an older event cannot replace a newer turn; a late verdict can update the same turn", () => {
  const newest = row("work", "new", 2);
  const rows = [newest, row("another", "other", 1)];
  expect(updateRows(rows, row("work", "old", 1))).toBe(rows);
  expect(updateRows(rows, { ...newest })).toBe(rows);
  expect(updateRows(rows, { ...newest, needsUser: true })).toEqual([{ ...newest, needsUser: true }, rows[1]]);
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
    message: "2 updates · 2 waiting on you", link: { dashboard: "heimdall", params: "session=needs+user" },
  });
  expect(calls.slice(1).map(c => c.args)).toMatchObject([
    { sessionId: "work", promptId: "new", coveredBy: { dashboard: "heimdall" } },
    { sessionId: "needs user", promptId: "action", coveredBy: { dashboard: "heimdall" } },
  ]);
});

test("strips common credentials before truncating the final reply", () => {
  const key = "-----BEGIN OPENSSH PRIVATE KEY-----\n" + "x".repeat(13_000) + "\n-----END OPENSSH PRIVATE KEY-----";
  expect(replyForInference(`The job failed.\n${key}\npassword: 'Never store this'\nBearer fake_token\nUse a fresh key.`))
    .toBe("The job failed.\n[redacted]\npassword=[redacted]\nBearer [redacted]\nUse a fresh key.");
});
