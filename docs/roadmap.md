# Roadmap

Work the user has agreed to, in the order to do it. The Tandem Dev paddler works through
this file on a six-hourly timer (see [Working through it](#working-through-it)).

Work that is understood but not agreed belongs in [`backlog.md`](backlog.md). An item moves
here only when the user says so.

**Status** is one of `ready`, `doing`, `blocked` (say on what), or `done` (say which
version shipped it).

## 1. Telegram group chat

Design: [`channels.md` § Group chats](channels.md#group-chats).

| Item | Status |
|---|---|
| 1.1 Group invites: `startgroup` links from the UI and CLI that authorize one group, with unlink. Messages from linked people in an authorized group reach the paddler; everyone else is ignored. | done: v0.70.0 |
| 1.2 Replies go to the group and topic their thread started in, and new threads open their own topic. Private chats keep working as they do now. | done: v0.70.0 |
| 1.3 Several paddler bots in one group: topic ownership, @mentions and reply-to, and an optional default paddler for the main chat. | done: v0.70.0 |

Done when the owner and Tien can both talk to a paddler in one group, and a message from
an unlinked member goes nowhere. Covered by tests; still to be confirmed by the user in a
real group.

## 2. Paddler dashboards in Telegram

Design: [`channels.md` § Dashboards](channels.md#dashboards).

| Item | Status |
|---|---|
| 2.1 Per-person dashboard access (none, view, edit) and each dashboard's allowed collections, set in Paddler Details and enforced by the daemon. | done: on master, not yet released |
| 2.2 A separate listener that serves only pinned dashboards, with Telegram login. | done: on master, not yet released |
| 2.3 A **Dashboard** button in each linked person's private chat. | ready |
| 2.4 Open to Tien over the tailnet. | blocked: the user invites her and applies the tailnet policy rule, and picks the first paddler |
| 2.5 Dashboard links in groups. | blocked: needs 1.2 and a one-time app setup in BotFather for each bot |

Done when Tien can open a dashboard from Telegram and sees only the collections shared
with it.

## 3. Turn-end triage

Design, rules and offline result: [`turn-triage.md`](turn-triage.md).

| Item | Status |
|---|---|
| 3.1 A right-click (long-press on touch) menu on every notification card: **Dismiss**, **Remind again**, and **Wrong call** on judged ones. | done |
| 3.2 Judge finished turns with Elephant-1, sort them into six bins by score, and fold the low scorers. Off by default. The user chose to skip shadow mode. | done |
| 3.3 Tune from corrections. Once `SELECT count(*) FROM turn_verdicts WHERE correctedAt != 0` on bifrost reaches about 30, rerun them with the labelled sample. Include replies to folded cards and a few random folded ones for the user to check. Bring the user before-and-after numbers; change nothing without their OK. | blocked: needs about 30 corrections |
| 3.4 Use the verdict elsewhere: Telegram pushes, `attention_list` briefings, and a field on the `turn_ended` event so a trigger can wake only on turns that need the user. | ready |
| 3.5 Send the requests to turnstile, which picks a local or hosted model. | blocked: turnstile needs a decision endpoint (asked turnstile-dev on 2026-12-26) |

## Working through it

Wakes are at 03:00, 09:00, 15:00 and 21:00 America/New_York. On each one:

1. Set the timer for the next slot before anything else, so a failed turn doesn't end the chain.
   Pass `session: "fresh"`: this file and the timer's note hold all the state a wake needs.
   Check `timer_list` first: there should be only one roadmap timer.
2. Read this file on current `master`. Continue the `doing` item if there is one; otherwise
   take the first `ready` item and mark it `doing`. If an earlier wake's session is still
   working on the `doing` item (`messages_directory` lists sessions), leave it to finish and
   reply `NO_REPLY`.
3. Finish one item per wake: build, verify, land, and update its status here. Follow
   `AGENTS.md` and the release policy.
4. If an item needs the user, mark it `blocked`, ask once with `request_attention`, and move
   on to the next `ready` item.
5. If nothing is `ready` or `doing` but something is `blocked`, check whether it has cleared.
   If not, reply `NO_REPLY` and leave the timer set.
6. When every item is `done`, cancel the timer and tell the user the roadmap is clear.
