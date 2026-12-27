/**
 * @tandem
 * name: roadmap-dispatch
 * description: Starts a Tandem Dev session for each roadmap item that can be worked on now, and none otherwise.
 * tools:
 *   - name: tandem-paddlers.collection_query
 *     reason: Read which roadmap items are in progress or blocked.
 *   - name: tandem-paddlers.collection_put
 *     reason: Mark an item as in progress before waking its session, and refresh the dashboard's view.
 *   - name: tandem-paddlers.collection_patch
 *     reason: Record that an item's session stopped or was woken again.
 *   - name: tandem-paddlers.collection_delete
 *     reason: Drop the live state of items the roadmap marks done.
 *   - name: tandem-messages.messages_directory
 *     reason: See whether an item's session is still working.
 * schedule:
 *   cron: "every 30m"
 *   concurrency: skip
 * wake:
 *   agentProfile: paddler:tandem-dev
 *   prompt: |
 *     Roadmap dispatch. If context names an item, follow "Working through it" in
 *     docs/roadmap.md on current master for that one item; reason says why you were woken.
 *     If there is no item, the dispatcher itself failed: fix it (.tandem/scripts/roadmap.ts).
 */
import { $ } from "bun";
import { Database } from "bun:sqlite";
import { homedir } from "node:os";

// The roadmap's text, order and dependencies live in docs/roadmap.md. The
// `roadmap` collection holds only the live state of items being worked on or
// waiting, keyed by item ID; an item with no document is untouched.

export const ROADMAP = "docs/roadmap.md";
export const MAX_DOING = 2;
/** New items wait while this many are blocked on the user. */
export const MAX_ASKING = 3;
/** How long a session may sit idle on a `doing` item before it is woken again. */
export const IDLE_GRACE_MS = 30 * 60_000;
export const MAX_NUDGES = 2;

export interface Item {
  id: string;
  title: string;
  needs: string[];
  gates: string[];
  touches: string[];
  done: string;
}

export interface Live {
  state: "doing" | "blocked" | "ready";
  /** What a blocked item waits for. */
  blockedOn?: { who: "user" | "external"; what: string; checkAfter?: string };
  /** When its session was first seen stopped, in Unix ms. */
  idleSince?: number;
  nudges?: number;
  revision: number;
}

export type Reason = "ready" | "unblocked" | "check" | "stopped" | "stalled";

export interface Decision {
  wakes: { item: Item; reason: Reason }[];
  /** Live fields to change on items that are not woken; null removes one. */
  patches: { id: string; merge: Record<string, unknown> }[];
  /** Documents of finished or removed items. */
  drops: string[];
  /** Every open item, with what it is doing or waiting for. */
  view: { id: string; title: string; needs: string[]; touches: string[]; state: string; why: string }[];
}

const list = (cell: string) => cell.split(",").map((s) => s.trim()).filter((s) => s && s !== "-");

/** Reads every `| Item | Needs | Touches | Done |` table; throws on a broken graph. */
export function parseRoadmap(markdown: string): Item[] {
  const items: Item[] = [];
  let inTable = false;
  for (const line of markdown.split("\n")) {
    if (!line.startsWith("|")) {
      inTable = false;
      continue;
    }
    const cells = line.split(/(?<!\\)\|/).slice(1, -1).map((c) => c.trim());
    if (cells.join("|") === "Item|Needs|Touches|Done") {
      inTable = true;
      continue;
    }
    if (!inTable || /^:?-+:?$/.test(cells[0] ?? "")) continue;
    const match = /^(\d+(?:\.\d+)+)\s+(.+)$/.exec(cells[0]);
    if (!match || cells.length !== 4) throw new Error(`${ROADMAP}: unreadable item row: ${line.slice(0, 120)}`);
    const needs = list(cells[1]);
    items.push({
      id: match[1],
      title: match[2],
      needs: needs.filter((n) => !n.startsWith("gate:")),
      gates: needs.filter((n) => n.startsWith("gate:")).map((n) => n.slice(5)),
      touches: list(cells[2]),
      done: cells[3],
    });
  }
  if (items.length === 0) throw new Error(`${ROADMAP}: no item tables found`);
  const byId = new Map(items.map((i) => [i.id, i]));
  if (byId.size !== items.length) throw new Error(`${ROADMAP}: an item ID is used twice`);
  const visited = new Map<string, "open" | "closed">();
  const visit = (item: Item) => {
    if (visited.get(item.id) === "closed") return;
    if (visited.get(item.id) === "open") throw new Error(`${ROADMAP}: item ${item.id} depends on itself`);
    visited.set(item.id, "open");
    for (const need of item.needs) {
      const target = byId.get(need);
      if (!target) throw new Error(`${ROADMAP}: item ${item.id} needs unknown item ${need}`);
      visit(target);
    }
    visited.set(item.id, "closed");
  };
  items.forEach(visit);
  return items;
}

/**
 * Picks what to wake. `sessions` maps an item ID to its session's status, and
 * `gate` returns "" when a named gate is open, or why it is closed.
 */
export function decide(
  items: Item[],
  live: Map<string, Live>,
  sessions: Map<string, string>,
  gate: (name: string) => string,
  now: number,
): Decision {
  const out: Decision = { wakes: [], patches: [], drops: [], view: [] };
  const done = new Set(items.filter((i) => i.done).map((i) => i.id));
  const open = items.filter((i) => !i.done);
  const openIds = new Set(open.map((i) => i.id));
  for (const id of live.keys()) if (!openIds.has(id)) out.drops.push(id);

  const doing = open.filter((i) => live.get(i.id)?.state === "doing");
  const asking = open.filter((i) => live.get(i.id)?.state === "blocked" && live.get(i.id)?.blockedOn?.who === "user").length;
  // Why an item cannot start or resume beside the ones in progress.
  const held = (item: Item) => {
    if (doing.length >= MAX_DOING) return `${MAX_DOING} items are already in progress`;
    for (const other of doing) {
      const shared = item.touches.find((t) => other.touches.includes(t));
      if (shared) return `${other.id} is changing ${shared}`;
    }
    return "";
  };

  const states = new Map<string, [state: string, why: string]>();
  for (const item of doing) {
    const l = live.get(item.id)!;
    const status = sessions.get(item.id);
    states.set(item.id, ["doing", ""]);
    if (status === "working" || status === "blocked") {
      if (status === "blocked") states.set(item.id, ["doing", "its session is waiting for an approval"]);
      if (l.idleSince) out.patches.push({ id: item.id, merge: { idleSince: null, nudges: null } });
    } else if (!l.idleSince) {
      out.patches.push({ id: item.id, merge: { idleSince: now } });
    } else if (now - l.idleSince >= IDLE_GRACE_MS) {
      out.wakes.push({ item, reason: (l.nudges ?? 0) < MAX_NUDGES ? "stopped" : "stalled" });
    }
  }

  // Items already begun resume before new ones start.
  const waiting = open.filter((i) => live.get(i.id)?.state !== "doing");
  const begun = waiting.filter((i) => live.has(i.id));
  for (const item of [...begun, ...waiting.filter((i) => !live.has(i.id))]) {
    const l = live.get(item.id);
    let reason: Reason = l ? "unblocked" : "ready";
    if (l?.state === "blocked") {
      const due = Date.parse(l.blockedOn?.checkAfter ?? "");
      if (!(due <= now)) {
        states.set(item.id, ["blocked", `${l.blockedOn?.who ?? "?"}: ${l.blockedOn?.what ?? "no reason recorded"}`]);
        continue;
      }
      reason = "check";
    }
    const missing = item.needs.filter((n) => !done.has(n));
    let why = missing.length ? `needs ${missing.join(", ")}` : "";
    for (const name of item.gates) why ||= gate(name);
    if (!l && asking >= MAX_ASKING) why ||= `${asking} items are waiting for the user`;
    why ||= held(item);
    if (why) {
      states.set(item.id, ["waiting", why]);
      continue;
    }
    out.wakes.push({ item, reason });
    doing.push(item);
    states.set(item.id, ["doing", ""]);
  }
  out.view = open.map((i) => {
    const [state, why] = states.get(i.id)!;
    return { id: i.id, title: i.title, needs: i.needs, touches: i.touches, state, why };
  });
  return out;
}

/** Named conditions an item can list in Needs as `gate:<name>`. */
const gates: Record<string, () => Promise<string>> = {
  "turn-corrections": async () => {
    const db = new Database(`${process.env.TANDEM_HOME ?? `${homedir()}/.tandem`}/tandem.db`, { readonly: true });
    try {
      const { n } = db.query("SELECT count(*) AS n FROM turn_verdicts WHERE correctedAt != 0").get() as { n: number };
      return n >= 30 ? "" : `${n} of 30 corrections collected`;
    } finally {
      db.close();
    }
  },
};

async function main() {
  // Tandem provides this module only while it runs the script, so a static
  // import would keep the tests from loading the file.
  const { report, tools } = await import("tandem:runtime" as string);
  const call = async (name: string, args: Record<string, unknown>) => {
    const res = await tools.call(name, args);
    const text = res?.content?.find((c: { type: string }) => c.type === "text")?.text ?? "";
    if (res?.isError) throw new Error(`${name}: ${text}`);
    return res?.structuredContent ?? JSON.parse(text);
  };

  const commit = (await $`git rev-parse --short master`.text()).trim();
  const items = parseRoadmap(await $`git show ${`${commit}:${ROADMAP}`}`.text());

  const live = new Map<string, Live>();
  for (let cursor: string | undefined; ; ) {
    const page = await call("tandem-paddlers.collection_query", { collection: "roadmap", limit: 200, ...(cursor && { cursor }) });
    for (const doc of page.docs) live.set(doc.id, { ...doc.data, revision: doc.revision });
    if (!(cursor = page.nextCursor)) break;
  }

  // A named wake's session holds the thread script:<repo>:<path>:<item ID>.
  const sessions = new Map<string, string>();
  const { agents } = await call("tandem-messages.messages_directory", {});
  for (const agent of agents) {
    for (const thread of agent.threads ?? []) {
      const match = /:\.tandem\/scripts\/roadmap\.ts:(.+)$/.exec(thread);
      if (match) sessions.set(match[1], agent.status);
    }
  }

  const closed = new Map<string, string>();
  for (const name of new Set(items.filter((i) => !i.done).flatMap((i) => i.gates))) {
    if (!gates[name]) throw new Error(`${ROADMAP}: unknown gate ${name}`);
    closed.set(name, await gates[name]());
  }

  const now = Date.now();
  const plan = decide(items, live, sessions, (name) => closed.get(name)!, now);

  // Another run or a session may have changed a document since it was read;
  // the write then fails and the next run decides again.
  const write = async (id: string, name: string, args: Record<string, unknown>) => {
    try {
      await call(`tandem-paddlers.${name}`, { collection: "roadmap", id, ifRevision: live.get(id)?.revision ?? 0, ...args });
      return true;
    } catch (error) {
      console.error(`${id}: ${name} skipped: ${error}`);
      return false;
    }
  };
  for (const id of plan.drops) await write(id, "collection_delete", {});
  for (const { id, merge } of plan.patches) await write(id, "collection_patch", { merge });

  const wakes = [];
  for (const { item, reason } of plan.wakes) {
    const before = live.get(item.id);
    const again = reason === "stopped" || reason === "stalled";
    // Marked before the wake: if the wake is lost, the item shows as stopped
    // and is woken again.
    const data =
      reason === "stalled"
        ? { source: `${ROADMAP}#${item.id}`, state: "blocked", blockedOn: { who: "user", what: `stopped ${MAX_NUDGES + 1} times without finishing` } }
        : {
            source: `${ROADMAP}#${item.id}`,
            state: "doing",
            ...(again && { idleSince: now, nudges: (before?.nudges ?? 0) + 1 }),
            ...(before?.blockedOn && { was: before.blockedOn }),
          };
    if (await write(item.id, "collection_put", { data })) {
      wakes.push({ thread: item.id, context: { item: item.id, title: item.title, reason, ...(before?.blockedOn && { was: before.blockedOn }) } });
    }
  }

  // The dashboard's copy of the graph: generated here, never edited.
  const view = JSON.stringify(plan.view);
  const shown = await call("tandem-paddlers.collection_query", { collection: "roadmap-view", limit: 1 });
  if (shown.docs[0]?.data.items === undefined || JSON.stringify(shown.docs[0].data.items) !== view) {
    await call("tandem-paddlers.collection_put", { collection: "roadmap-view", id: "current", data: { source: ROADMAP, commit, items: plan.view } });
  }

  console.log(plan.view.map((i) => `${i.id} ${i.state}${i.why && `: ${i.why}`}`).join("\n"));
  report(wakes.length ? { wakeAgent: true, wakes } : { wakeAgent: false });
}

if (import.meta.main) await main();
