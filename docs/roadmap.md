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
| 4.9 Dashboard actions: open a session, answer a form from an agent or MCP server, and respond to a permission through Tandem's own confirmation. Then use them in the overview. | 4.8 | dashboards, attention, overview | v0.100.0 |
| 4.10 Cross-host event subscriptions and catch-up, reading turns, and marking them handled, each under an explicit permission on the host link. Agent invites never grant these. | 4.8, 5.4 | events, attention, federation | v0.107.0 |
| 4.11 Mark a turn handled when the session that asked for the work has already told the user everything in it. Check the decision model on past turns first, and show the user the results before turning it on. | 4.8 | overview | v0.102.0 |
| 4.12 A tree view of lineage. | 4.3 | lineage | v0.94.0 |

Done when the user can follow every session from one dashboard, turn-ends it covers no longer
fill the rail, and nothing that needs them is lost.

## 5. Iroh federation

Design: [`federation.md` § Proposed Iroh federation](federation.md#proposed-iroh-federation).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 5.1 Transport spike: an embedded Rust Iroh helper driven by the Go daemon, compared briefly with the Go binding. Test direct and forced-relay connections on public and custom relays, the same endpoint ID after a restart, address changes, no relay traffic before a ticket is used, and linux amd64/arm64 release builds. Show the user the results and get their go-ahead before marking this done. | | federation | 2026-12-30, no release |
| 5.2 Host identity, the grant store and the invite protocol: check, redeem, deliver, expire and revoke, including messages acting for the peer's owner. Tested between two unfederated daemons. | 5.1 | federation, messaging | 2026-12-30, no release |
| 5.3 Invite UI: **Create invite**, `@ad-hoc-peer`, **Redeem invite**, the list of invites and links with revoke, and relay settings. | 5.2 | federation, messaging | v0.104.0 |
| 5.4 Host pairing in Fleet View with an access level for each direction, link status and revoke. Existing links keep working. | 5.2 | federation | v0.106.0 |
| 5.5 Introductions: a mention links agents on two paired hosts that have no link to each other. | 5.3, 5.4 | federation, messaging | v0.108.0 |
| 5.6 Move an existing link to Iroh from Fleet View, one at a time and with approval, without falling back to the old link. | 5.4, 5.5 | federation | v0.109.0 |

Done when agents on two unfederated hosts can hold a conversation from one pasted ticket, and
the user's own hosts are paired, managed and revoked in Fleet View.

## 6. Tandem inference dashboard

Design: [`inference.md` § Inference usage](inference.md#inference-usage).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 6.1 An **Inference** page, per host, showing the settings each feature uses: provider, model, fallbacks, sharing, and where each value comes from. Read-only, with no secrets. | 5.6 | inference, ui | v0.112.0 |
| 6.2 Record every model call Tandem makes, once, on the host that calls the endpoint. Include title, voice and triage calls that don't go through the shared router, and streamed replies. | 6.1 | inference | v0.113.0 |
| 6.3 Record every model call agent sessions make, subagents included, from the harness's own records, with how it was billed: local, subscription or pay-per-use. Import past calls where the records allow. | 6.2 | inference, history | v0.115.0 |
| 6.4 Usage over time on the page in three sections: **Local**, **Subscription** (what it would have cost) and **Pay-per-use** (what it did cost). Break down by feature or session, model and provider, for one host or all visible hosts. Show the user the layout with real data before marking this done. | 6.3 | inference, ui | v0.118.0 |

Done when the user can see which model each feature uses and why, and what all inference,
agent sessions included, cost or would have cost, with anything unknown shown as unknown.

## 7. Notification policy scripts

Design: [`notification-policy.md`](notification-policy.md).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 7.1 A call that lets an approved script set a turn card's bin, summary, order, folding and clearing rule, enforced by the daemon. Use it so Blocked and Needs decision cards stay in the rail until the user replies or dismisses them, even when a newer turn they didn't start ends. | | attention, overview | v0.120.0 |
| 7.2 Events for when a card is read, replied to, dismissed or replaced. | 7.1 | attention, events | v0.122.0 |
| 7.3 Approval of a script's source: an agent proposes a change, the user sees the diff, and the approved version runs until then. | 7.1 | automation | v0.123.0 |
| 7.4 A default policy script shipped with Tandem, which the user can customize. Shipped versions get their own branch in the home base's git repository, so updates merge into the user's copy; they accept the diff, and on a conflict their copy keeps running. It takes over the overview script's summaries and its check for work already reported. | 7.2, 7.3 | attention, overview | v0.125.0 |
| 7.5 The rail shows summaries, details and covered cards, with the bins folded as the policy says. The overview and its card leave Heimdall's dashboard. | 7.4 | attention, overview, ui | v0.126.0 |

Done when the rail alone shows everything waiting on the user until they deal with it, and an
agent asked to change how notifications behave can find the policy in the Tandem skill and
propose the edit.

## 8. Invite phrases

Design: [`federation.md` § Invite phrases](federation.md#invite-phrases).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 8.1 Lookup spike: publish and find an encrypted record through the Mainline DHT and through HTTPS pkarr relays, between two real networks and with UDP blocked. Measure how long it takes, how reliable it is, whether the record fits in 1,000 bytes, and what it adds to the helper's size. Find out which public relays accept such records. Record the results in the design. If they are good, mark this done and tell the user briefly. Ask for their go-ahead only if something is unfavorable, such as slow or unreliable lookups, no usable public relay, a record that doesn't fit, a much larger helper, or a needed change to the design. | 5.3, 5.4 | federation | 2026-12-31, no release |
| 8.2 Phrases for agent invites: derive the keys, publish, republish and stop, and look up. **Create invite** offers a phrase as an option, and **Redeem invite** takes one. | 8.1 | federation, messaging | v0.129.0 |
| 8.3 Phrases for host pairing in Fleet View, where the issuer confirms the other host before it gets any access. | 8.2 | federation | v0.130.0 |

Done when the user can link two agents, or pair two hosts, by typing four words on the second
host, also on a network that blocks the DHT.

## 9. Release notes and upgrade review

Design: [`upgrade-review.md`](upgrade-review.md).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 9.1 Written notes for each release, shipped in the binary and used for the GitHub release, with a flag for whether to suggest a review and what the release affects. Add writing them to the release procedure in `AGENTS.md`. | | release, updater | v0.127.0 |
| 9.2 One upgrade review in place of the configuration-only one. Its card lists the reasons: a configuration change, a shipped script that conflicts with the user's changes, or release notes since the host's last version that affect something it uses. One agent handles them all, started only by the user. | 7.4, 9.1 | updater, attention | v0.128.0 |

Done when an upgrade that affects the user's setup offers one review covering everything since
their last version, and any other upgrade asks nothing.

## 10. Simplify the core

Agreed on 2027-01-01, instead of a rewrite in Rust. The debt sits in a few places: one function
of about 1,240 lines handles browser messages (`connection.handle` in `internal/wsserver`), one
of about 1,480 starts the daemon (`ServeWithOptions` in `internal/daemon`), `ui/src/wire.ts`
copies the Go types by hand, and the session registry guards unrelated state with several locks
whose order only comments record.

These items change structure, not behavior: the protocol, the database and what the user sees
stay the same. Land each in small steps, and keep the existing tests passing without loosening
them. Report bugs found on the way separately instead of fixing them silently.

| Item | Needs | Touches | Done |
|---|---|---|---|
| 10.1 Generate the UI's protocol types from the Go types, so `wire.ts` no longer copies them by hand. CI fails when the generated file is out of date. Where the two disagree today, match what the daemon really sends. | | protocol, ui | v0.130.1 |
| 10.2 Split the browser message handler and daemon startup by feature, so that adding a message or a service means changing that feature's code and one registration. Keep the order in which services start and stop. | 10.1 | protocol, daemon | v0.130.2 |
| 10.3 Break up the session registry: each part, such as subagents, browser instances, quotas and caches, owns its state and its lock, and no caller has to know a lock order. Run the affected tests with the race detector. | 10.2 | registry, daemon | v0.130.3 |
| 10.4 Split `TranscriptPane.tsx` and `store.ts` by feature. Check the transcript, reconnecting and replay in a browser, and that long transcripts render no slower. | 10.3 | ui | v0.131.0 |

Done when the UI's types can't drift from the daemon's, and a typical feature no longer has to
edit the same few large files.

## 11. Minions

Design: [`minions.md`](minions.md).

| Item | Needs | Touches | Done |
|---|---|---|---|
| 11.1 Inference for a linked host over its own Iroh protocol: omp's auth gateway and broker run by the home's daemon, a grant limited to chosen models, streaming, cancellation, the delta tunnel, and usage recorded at home. Measure the delay before the first token on a direct and on a relayed connection with a long conversation, and record it in the design. Ask the user only if the relayed case is too slow to use or the gateway doesn't fit. | | inference, federation | v0.132.0 |
| 11.2 Prebuilt, compressed binaries of Tandem's omp fork for amd64 and arm64, glibc and musl, with checksums, published where the minion script can download the version that matches its Tandem. | | release, omp-fork | v0.133.0 |
| 11.3 `tandem minion` and `scripts/minion.sh`: install into a private directory, join by phrase with or without confirmation, run one session, and clean up when dismissed, stopped or expired. Includes the home's side of the protocol, reconnecting, the root warning and `--stay`. Test on a machine without Tandem, omp or Bun, and on Alpine. | 11.1, 11.2 | federation, daemon | v0.134.0 |
| 11.4 `@minion` in the composer and quick send: the options, the phrase, the waiting message, the confirmation or the notice that one joined, and **Dismiss minion**. | 11.3 | federation, messaging, ui | |
| 11.5 The viewer on the machine: a loopback collab relay in the daemon, and `omp join` from the script, view-only. | 11.3 | daemon, omp-fork | |
| 11.6 The option to accept prompts on the minion: the omp fork hands a guest's prompts and interrupts to Tandem, which checks the option and marks them in the transcript. | 11.4, 11.5 | daemon, omp-fork, ui | |

Done when one command and four words on a machine without Tandem give a session an agent
there, which the user can watch from both ends and which leaves nothing of its own behind.

## Working through it

[`.tandem/scripts/roadmap.ts`](../.tandem/scripts/roadmap.ts) runs every 30 minutes. It uses no model. It marks each item that can be
worked on as `doing` and wakes Tandem Dev once per item, each in its own session. Nothing to
do means no session. At most two items run at once, and new ones wait while three are blocked
on the user.

Each run starts at most one new item, so new items start about 30 minutes apart at the
soonest. No session is woken while the Claude 5-hour limit is at 50% or more, the weekly
limit is more than 10 points ahead of an even pace, or usage can't be read. Items already
begun skip the spacing, not the usage limits.

On the Tandem Dev dashboard, **Refresh usage** checks the subscription for the
current launch settings without waking work. **Start now** wakes only the selected
item and skips the subscription check, not the spacing, dependency or concurrency
rules. Completed and in-progress items link to their session when it was recorded.

A session that takes an item without being woken for it, because the user asked, first creates
the document as `{source, state: "doing", session: "<host>/<agent>"}`, with the values from its
`address` in `messages_directory`. The script then watches that session instead of starting one.

In a session woken for an item (the wake's context has `item` and `reason`):

1. Read the item here on current `master`, and its document in the `roadmap` collection.
   Work only on that item. Patch `session: "<host>/<agent>"` into the live
   document so the dashboard can link to this session before the next sweep.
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
