# Roadmap

Work the user has agreed to, in the order to do it. The Tandem Dev paddler works through
this file one item per session, started by a script (see [Working through it](#working-through-it)).

Work that is understood but not agreed belongs in [`backlog.md`](backlog.md). An item moves
here only when the user says so.

This file holds the content: items in order of priority, and three columns the script reads.

- **Needs**: item IDs that must be done first, and `gate:<name>` for a condition the script
  checks itself (`gates` in [`roadmap.ts`](../.tandem/scripts/roadmap.ts)).
- **Touches**: areas the item changes. Two items that share one don't run at the same time.
- **Done**: empty until it lands, then the version that shipped it.

Progress and completion details live in Tandem Dev's `roadmap` collection, keyed by item ID.
The dashboard keeps completed items visible after the dispatcher archives their details.
For older items without a recorded completion time, it shows the release timestamp where available.

## 1. Telegram group chat

Design: [`channels.md` § Group chats](channels.md#group-chats).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 1.1 Group invites: `startgroup` links from the UI and CLI that authorize one group, with unlink. Messages from linked people in an authorized group reach the paddler; everyone else is ignored. | | telegram | v0.70.0 |
| 1.2 Replies go to the group and topic their thread started in, and new threads open their own topic. Private chats keep working as they do now. | 1.1 | telegram | v0.70.0 |
| 1.3 Several paddler bots in one group: topic ownership, @mentions and reply-to, and an optional default paddler for the main chat. | 1.2 | telegram | v0.70.0 |

Done when the owner and Tien can both talk to a paddler in one group, and a message from
an unlinked member goes nowhere. The user confirmed it in a real group on 2026-12-29.

## 2. Paddler dashboards in Telegram

Design: [`channels.md` § Dashboards](channels.md#dashboards).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 2.1 Per-person dashboard access (none, view, edit) and each dashboard's allowed collections, set in Paddler Details and enforced by the daemon. | | dashboards | v0.73.0 |
| 2.2 A separate listener that serves only pinned dashboards, with Telegram login. | 2.1 | dashboards | v0.73.0 |
| 2.3 A **Dashboard** button in each linked person's private chat. | 2.2 | telegram, dashboards | v0.79.0 |
| 2.4 Open to Tien over the tailnet. The user invites her, applies the tailnet policy rule, and picks the first paddler. | 2.3 | dashboards | 2026-12-29, no release |
| 2.5 Dashboard links in groups. Each bot needs a one-time app setup in BotFather by the user. | 1.2, 2.3 | telegram, dashboards | v0.81.0 |

Done when Tien can open a dashboard from Telegram and sees only the collections shared
with it.

## 3. Turn-end triage

Design, rules and offline result: [`turn-triage.md`](turn-triage.md).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 3.1 A right-click (long-press on touch) menu on every notification card: **Dismiss**, **Remind again**, and **Wrong call** on judged ones. | | attention | v0.77.0 |
| 3.2 Judge finished turns with Elephant-1, sort them into six bins by score, and fold the low scorers. Off by default. The user chose to skip shadow mode. | 3.1 | attention | v0.77.0 |
| 3.4 Use the verdict elsewhere: Telegram pushes, `attention_list` briefings, and a field on the `turn_ended` event so a trigger can wake only on turns that need the user. | 3.2 | attention, telegram | v0.80.0 |
| 3.5 Send the requests to turnstile, which picks a local or hosted model. Turnstile needs a decision endpoint first (asked turnstile-dev on 2026-12-26). | 3.2 | attention | v0.88.1 |

3.3, tuning from about 30 corrections, was dropped on 2026-12-29: the user is happy with the
sorting and makes too few corrections to tune from.

## 4. Session overview

Design: [`session-overview.md`](session-overview.md).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 4.1 Session URLs that open Tandem with that session focused, on any visible host. Telegram messages link to the session that sent them. | | links, telegram | v0.88.0 |
| 4.2 URL parameters on dashboard links, passed to the dashboard so it can highlight what changed. | 4.1 | links, dashboards | v0.89.0 |
| 4.3 Record lineage: who started each session, and every later request it took, with its thread and turn. Show both as links in the session's details. | | lineage | v0.90.0 |
| 4.4 Script subscriptions: approved scripts receive matching events themselves, with retries. | | events | v0.92.0 |
| 4.5 Scripts can read the turn an event refers to, and call decision models through `/v1`. | 4.4 | events, inference | v0.93.0 |
| 4.6 Mark a turn-end handled, with a reason and what covers it. Includes the **Handled** list and undo. | | attention | v0.95.0 |
| 4.7 Notification cards with a fixed key and a link, posted by scripts and replaced in place. Opening one clears it. | 4.2 | attention | v0.97.0 |
| 4.8 The summarizer script and the overview, merged into Heimdall's dashboard on bifrost, for that host's sessions. Show the user the layout and some sample summaries before any turn-ends are marked handled. | 4.3, 4.5, 4.6, 4.7 | overview | v0.98.0 |
| 4.9 Dashboard actions: open a session, answer a `request_attention` form, and respond to a permission through Tandem's own confirmation. Then use them in the overview. | 4.8 | dashboards, attention, overview | v0.100.0 |
| 4.10 Cross-host event subscriptions and catch-up, reading turns, and marking them handled, each under an explicit permission on the host link. Agent invites never grant these. | 4.8, 6.4 | events, attention, federation | |
| 4.11 Mark a turn handled when the session that asked for the work has already told the user everything in it. Check the decision model on past turns first, and show the user the results before turning it on. | 4.8 | overview | |
| 4.12 A tree view of lineage. | 4.3 | lineage | v0.94.0 |

Done when the user can follow every session from one dashboard, turn-ends it covers no longer
fill the rail, and nothing that needs them is lost.

## 5. Tandem inference dashboard

Planning only; keep this out of the dispatcher tables until implementation is approved.
See [Shared inference](inference.md) for the current routing and access rules.

1. **Read-only effective settings.** For each Tandem inference consumer, show the
   effective provider and model, routing and fallback policy, and the source of each
   setting (config file, environment, or built-in default as applicable). Distinguish
   configured policy from the provider that actually answered. Expose only allowlisted
   fields; omit credentials, raw headers, and secret-bearing URL components.
2. **Call counts and spend over time.** Instrument Tandem's serving boundary so a
   federated request is not counted again on the calling host. For Turnstile,
   classify by `X-Turnstile-Served-By` (`cluster` or named upstream) and record
   `X-Turnstile-Served-Model` when present. Missing route metadata is **unknown**,
   not cluster; show known direct providers separately from Turnstile upstreams.
   Cover buffered and streamed replies without buffering streams for telemetry.
   Capture provider-reported spend when present, show estimates separately, and
   count calls with unknown cost. Missing usage is not zero, and cluster compute
   is not assumed free. Show which consumers and time ranges are covered.

Turnstile owns the response metadata; Tandem owns collection and display.
The dashboard must not change routing or widen who can receive transcript text;
telemetry contains no request or response content. Settings editing remains an
open design question. Recommendation: one authoritative writer per setting,
with no implicit database override of file configuration.

## 6. Iroh federation

Design: [`federation.md` § Proposed Iroh federation](federation.md#proposed-iroh-federation).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 6.1 Transport spike: an embedded Rust Iroh helper driven by the Go daemon, compared briefly with the Go binding. Test direct and forced-relay connections on public and custom relays, the same endpoint ID after a restart, address changes, no relay traffic before a ticket is used, and linux amd64/arm64 release builds. Show the user the results and get their go-ahead before marking this done. | | federation | |
| 6.2 Host identity, the grant store and the invite protocol: check, redeem, deliver, expire and revoke, including messages acting for the peer's owner. Tested between two unfederated daemons. | 6.1 | federation, messaging | |
| 6.3 Invite UI: **Create invite**, `@ad-hoc-peer`, **Redeem invite**, the list of invites and links with revoke, and relay settings. | 6.2 | federation, messaging | |
| 6.4 Host pairing in Fleet View with an access level for each direction, link status and revoke. Existing links keep working. | 6.2 | federation | |
| 6.5 Introductions: a mention links agents on two paired hosts that have no link to each other. | 6.3, 6.4 | federation, messaging | |
| 6.6 Move an existing link to Iroh from Fleet View, one at a time and with approval, without falling back to the old link. | 6.4, 6.5 | federation | |

Done when agents on two unfederated hosts can hold a conversation from one pasted ticket, and
the user's own hosts are paired, managed and revoked in Fleet View.

## Working through it

[`.tandem/scripts/roadmap.ts`](../.tandem/scripts/roadmap.ts) runs every 30 minutes. It uses no model. It marks each item that can be
worked on as `doing` and wakes Tandem Dev once per item, each in its own session. Nothing to
do means no session. At most two items run at once, and new ones wait while three are blocked
on the user.

Each run starts at most one new item, so new items start about 30 minutes apart at the
soonest. No session is woken while the Claude 5-hour limit is at 50% or more, the weekly
limit is more than 10 points ahead of an even pace, or usage can't be read. Items already
begun skip the spacing, not the usage limits.

A session that takes an item without being woken for it, because the user asked, first creates
the document as `{source, state: "doing", session: "<host>/<agent>"}`, with the values from its
`address` in `messages_directory`. The script then watches that session instead of starting one.

In a session woken for an item (the wake's context has `item` and `reason`):

1. Read the item here on current `master`, and its document in the `roadmap` collection.
   Work only on that item.
2. Build, verify and land it, following `AGENTS.md` and the release policy. When you mark it
   **Done**, first patch its `roadmap` document with
   `{completion: {at: "<ISO 8601 timestamp>", sessionId: "<agent>"}}`, using your own
   `address.agent` from `messages_directory`. Fill in its **Done** column in this file.
   Leave the document for the dispatcher to archive; do not delete it yourself.
3. Can't go on? Before ending the turn, replace the document with
   `{source, state: "blocked", blockedOn: {who: "user" | "external", what, checkAfter?}}`.
   Ask the user once with `request_attention`. Use `external` with a `checkAfter` time for
   anything else you are waiting on, including a release. `checkAfter` wakes this session then.
4. When the answer arrives here, set the document's `state` back to `doing` and continue.
   Anyone can also set it to `ready`, and the script wakes this session.

`reason` is one of:

- `ready`: first start.
- `unblocked` or `check`: the item was blocked, on what `was` says. Check whether it has
  cleared. If not, block it again with a later `checkAfter`.
- `stopped`: the session ended its turn with the item still `doing`. Finish it or block it.
- `stalled`: that happened three times. The document is now blocked on the user; tell them
  what is wrong with `request_attention` and stop.
