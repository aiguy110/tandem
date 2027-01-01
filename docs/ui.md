# UI structure

Tandem is explicitly **not** an IDE. The metaphor is **mission control**: the user conducts
a set of semi-autonomous sessions, and the UI's job is legibility + intervention. Layout is
**docked rails + focus** (D6), with the shared browser as a **pane inside focus mode** (D7).

## Regions

```
┌───────────────────────────────────────────────────────┐
│ Conductor bar:  [+ Agent] [Assign…]   ⌘K palette   ◐   │
├──────────┬───────────────────────────────┬────────────┤
│ Agents   │  FOCUS: <agent name>          │ Approvals  │
│ ──────   │  [Chat][Terminal][Diff][Web]  │ ────────   │
│ ● web-1  │                               │ ⚠ web-1    │
│ ● api-2  │   (selected pane)             │  run `rm…` │
│ ○ docs-3 │                               │  [✓] [✗]   │
│ ⚠ ui-4   │                               │ ⚠ ui-4     │
│          │                               │  edit x.ts │
├──────────┴───────────────────────────────┴────────────┤
│ Inspector (contextual): workspace files · task · logs  │
└───────────────────────────────────────────────────────┘
```

- **Left rail — Agents.** The orchestra; one row per agent with a status dot
  (`idle · working · ⚠ blocked · error`), name, and workspace. The order stays user-arranged,
  even for blocked and error sessions. Click = focus; drag a row to reorder (holding it near the top or bottom scrolls the rail); the pencil edits the display name without renaming the
  stable agent id, worktree, or branch. Always visible.
- **Linked sessions.** Top-level sessions joined by direct session-to-session messaging links
  (either direction, transitively) form a group; subagents never count and stay under their
  parent. Paddler links appear in the paddler's details (click its row in the host's
  Paddlers list) and never dock its sessions. A group's
  members on one host dock into one tinted card at the highest member's position, joined by a
  gutter line in the group's color through their status dots; the docking is persisted to the
  local daemon's order (remote hosts' order is theirs, so their groups dock at render time
  only), so unlinking leaves members where they are. Dragging any member moves the whole card,
  and nothing drops inside a card. Hovering a member (on touch: selecting it) marks each direct
  peer with an arrow chip showing which ways the pair may message, relative to the hovered
  session (`⇢`, `⇠`, `⇄`; dashed and marked when paused), and dims the rest. Peers on other
  hosts appear as a `⇄N` chip; hovering or tapping it opens a viewport-clamped list whose
  entries focus that peer and reveal its row (below). The row's context menu (right-click or
  long-press) has **Unlink**,
  which removes the direct links drawn for that row without touching paddler grants.
  A live message pulses the link it crossed
  (the chip for a cross-host peer); replayed history does not. See `src/linkGroups.ts`.
- **Paddler sessions.** A session speaking for a standing paddler has a ring around its status
  dot (solid on the paddler's primary session, dashed on per-thread sessions); the tooltip
  names the paddler. Each paddler gets its own ring color (`paddlerColors`), shared by its
  dot in the Paddlers list and all its sessions; that dot pulses like a working session while
  any of its sessions is working. Membership comes from each host's paddler roster
  (`sessionIds`), so it needs no extra width on the row.
- **Center — Focus.** The selected agent, with pane tabs:
  - **Chat** (default) — structured ACP transcript or the agent's resumable CLI, selected
    whose selected tab becomes an ACP/CLI switch, with guarded confirmations around
    active-process interruption.
    The Task list groups omp TODOs by phase and shows progress per phase; once every task is
    closed it can be hidden entirely (×) until the agent posts a different plan. Pending
    annotations sit above it in a collapsible tray capped at half the transcript area by
    default; drag its top edge (or ArrowUp/ArrowDown on it) to change the cap, double-click
    to reset.
  - **Terminal** — the user's independent default shell in the agent worktree, lazily
    started and preserved across pane switches and reconnects.
  - **Diff** — the workspace's uncommitted diff, reviewable/stageable.
  - **Browser** — the shared Steel screencast + a visible **control-owner indicator** and a
    "grab/release wheel" button (grabbing pauses the agent). Shown only when a browser is
    attached.
  The pane header shows the session name, with the paddler it belongs to (click for its
  details) and its repo and branch underneath. When the header is narrow, as on a phone, the
  tabs and the reply-audio toggle fold into a menu behind one button that names the current view.
- **Right rail — Approvals.** The conductor's inbox: every `blocked-on-approval` across
  *all* sessions, most-urgent first, with inline approve / deny / edit. Clicking an item
  focuses that agent and the relevant pane. The single most important element in a
  human-as-conductor model.
  When a host judges finished turns, their cards are grouped and sorted by how much they need
  the user. Right-click or long-press any card to dismiss it or be reminded later
  ([turn triage](turn-triage.md)).
  Opening a session from a notification card (turn complete, needs input, permission), a
  `ui:focus-session:` notification action, or a cross-host link chip also reveals its rail row
  (`revealInRail` in `src/store.ts`): the row's host and Sessions sections and any folded
  subagent parents open, the rail smooth-scrolls the row clear of the sticky headers, and the
  row pulses once in view. Notification cards and the session name in the pane header also open
  a collapsed sessions rail; on a phone-width screen that folds the notifications rail, so the
  focused session stays visible. The other links leave a collapsed rail shut.
- **Top — Conductor bar.** `+ Agent` (dir-first quick-spawn), `Assign task`, `⌘K` command
  palette (jump / spawn / run commands, with keybindings shown inline), and `Aa` for the
  Appearance modal — theme plus the app-wide and terminal font sizes, which can be locked to
  one ratio or adjusted separately (`src/appearance.ts`; the app size drives `--ui-scale`,
  which every `--fs-*` token in `styles.css` is expressed against). Spawn
  mechanics and the rebindable single-key + chord keymap live in
  [`spawn-and-workspaces.md`](spawn-and-workspaces.md). **Inference…** opens the read-only
  [Inference page](inference.md#inference-page) (`src/components/InferenceModal.tsx`).
- **Bottom — Inspector.** Contextual to focus: workspace and git state, lineage (who started the
  session, what it started, who asked it for work, each a link), and messaging links.
  Collapsible. **Show tree**, or **Show lineage tree** in the command palette, opens the whole
  lineage: up to the first session in the chain, and down to every session that led to
  (`src/components/LineageTreeModal.tsx`).

## Front-end state model

The browser holds **no authoritative state** — everything is a projection of daemon state
over the WebSocket.

```ts
type AgentStatus = 'idle' | 'working' | 'blocked' | 'error';

interface AgentView {
  id: string;
  name: string;
  workspace: { repo: string; branch: string; dirty: boolean };
  status: AgentStatus;
  transcript: AgentEvent[];   // structured events, appended
  cliBuffer: RingBuffer;      // agent CLI raw_pty scrollback
  shellBuffer: RingBuffer;    // user shell shell_pty scrollback
  browser?: { sessionId: string; controlOwner: 'agent' | 'user' };
  pendingApprovals: Approval[];
}
```

## Key client behaviors

- **One WS, multiplexed** by `agentId` + channel. Subscribe on focus; keep `status` and
  approvals streams **always-on** so the rails stay live for unfocused sessions.
- **Reconnect = resnapshot + replay.** On reopen, request each subscribed agent's snapshot
  (last N events, scrollback tail, current browser frame), then resume the live tail. See
  [`ws-protocol.md`](ws-protocol.md#reconnect--replay).
- **Optimistic control token.** On "grab wheel," immediately reflect `controlOwner: 'user'`
  and disable agent input; confirm/rollback on daemon ack.
- **Animated popups and transcript arrivals.** `src/transitions.ts` holds `usePresence` /
  `useValuePresence`, which keep a dismissed popup mounted for the length of its exit
  animation (React would otherwise unmount it before the keyframes paint) and hand back a
  `closing` flag; `useUpdateFlash` re-triggers a flash whenever a value changes. Modals and
  palettes, pick boxes, context menus, the details popover, and the annotation popover all
  animate in and out; user prompts and tool cards fade up as they arrive and flash on
  change. Durations live in the `--motion-*` custom properties in `styles.css`, and
  `--motion-out` must stay in sync with `EXIT_MS`.

## Session links

`#/session/<id>` opens Tandem with that session focused. **Copy link** in a session's menu, or
**Copy link to session** in the command palette, gives the full URL. The ID is the one this
Tandem uses, so a link to another host's session (`fed~<host>~<id>`) works only here and on
hosts that see that host under the same ID.

The route is dropped once followed, so a reload keeps whatever was focused since. A session
that isn't listed gets a few seconds to appear, because other hosts can connect late. Then
the Resume palette opens, searching for it. Code: `ui/src/sessionLinks.ts` and
`ui/src/useSessionRoute.ts`.

## Implementation status (Phase 4)

The React UI in [`ui/`](../ui/) (Vite + TypeScript strict) implements this doc for real: the
docked-rails layout (D6), a zustand store that is a pure projection of daemon messages, the
durable token-auth WS client with backoff reconnect + `sinceSeq` replay (D15), the transcript
renderer (merged prose/markdown, dimmed thoughts, collapsed tool cards with status chips,
plans, per-terminal mini-terminals, inline permission cards, error banners), the always-on
global approvals rail, the Chat ACP/CLI switch and independent Terminal shell
(`ghostty-web` default via WASM, `@xterm/xterm` fallback — D12), the dir-first quick-spawn
palette (D9), and the scope-aware rebindable
command palette + keymap (D10). See [`ui/README.md`](../ui/README.md).

Small deviations from the sketch above, all driven by what the wire actually carries:

- **`AgentView.transcript`** is stored as the raw seq-tagged `WireEvent[]`; the rendered
  message/tool/plan/terminal items are derived per render (the store stays a thin projection).
- **PTY buffers** live outside the reactive store: `ptyHub` holds the agent CLI and
  `shellHub` holds the user's Terminal shell, so byte streams never trigger React renders
  and cannot mix during replay.
- The rail needs each agent's **name + workspace**, which no `snapshot` carries, so the client
  discovers sessions via a **`list_agents`** message (see `ws-protocol.md`) on every
  (re)connect — this is what makes the rail correct after a daemon restart.
- **Diff** and **Browser** panes are placeholders (their daemon verbs still return error acks).

## Later (deferred)

- A **canvas/grid overview** mode as a second lens over the docked rails.
- **Detachable, first-class browser surfaces** (pop-out, shared across agents,
  side-by-side with a transcript).
