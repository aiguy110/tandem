# Roadmap

Work the user has agreed to, in the order to do it. The Tandem Dev paddler works through
this file on a daily timer (see [Working through it](#working-through-it)).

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

Most notification cards are turn-ends, and most of those only report finished work. A
decision model (Elephant-1, hosted on OpenRouter) reads the user's last message and the
agent's final reply, and sorts the card into *needs you*, *finished* or *waiting*.

| Item | Status |
|---|---|
| 3.1 A right-click (long-press on touch) menu on every notification card, opening at the pointer: **Dismiss** and **Remind again** with a choice of delays. | ready |
| 3.2 Offline test on 200 past turn-ends. | doing: scored; the user is reviewing the borderline cases |
| 3.3 Shadow mode: classify live turn-ends and store the verdict, probabilities, model and backend, without changing any card. | blocked: the user decides after 3.2 |
| 3.4 Sort the cards: yellow *Needs you* first, then collapsed *Finished* and *Waiting* groups left out of the badge count. Adds **Wrong call** to the 3.1 menu, stored for tuning. Off by default on other installs. | blocked: needs 3.3 |
| 3.5 Use the verdict elsewhere: Telegram pushes, `attention_list` briefings, and a field on the `turn_ended` event so a trigger can wake only on *needs you*. | blocked: needs 3.4 |
| 3.6 Send the requests to turnstile, which picks a local or hosted model. | blocked: turnstile needs a decision endpoint (asked turnstile-dev on 2026-12-26) |

Rules:

- The card appears at once, as today, and is updated when the verdict arrives. A verdict
  for a turn that has been read or replaced is dropped.
- Failed turns, permissions and `request_attention` never go to the model. A turn with no
  final text keeps today's card, and so does a model error or timeout.
- Cutoffs come from labelled data, not from a preference for one kind of mistake. They
  belong to one model and backend, so changing either means calibrating again.
- **Dismiss** hides a card. It does not answer a pending permission or question.

Offline result (2026-12-26): 187 turn-ends scored, after leaving out 13 that need no model
(a bare `NO_REPLY`, `/compact`). Tandem Dev labelled them, 101 as needing the user. The
model's probability of *needs you* ranks them with an AUC of 0.99; looking for a question
mark near the end of the reply gets 0.69. With the cutoff picked on half the sessions and
tested on the other half, it hid about 2% of the turns that needed the user and collapsed
about 80% of the rest. It is weak at telling *waiting* from *finished*.

## Working through it

On each daily wake:

1. Set the next day's timer before anything else, so a failed turn doesn't end the chain.
   Pass `session: "fresh"`: this file and the timer's note hold all the state a wake needs.
   Check `timer_list` first: there should be only one roadmap timer.
2. Read this file on current `master`. Continue the `doing` item if there is one; otherwise
   take the first `ready` item and mark it `doing`.
3. Finish one item per wake: build, verify, land, and update its status here. Follow
   `AGENTS.md` and the release policy.
4. If an item needs the user, mark it `blocked`, ask once with `request_attention`, and move
   on to the next `ready` item.
5. If nothing is `ready` or `doing` but something is `blocked`, check whether it has cleared.
   If not, reply `NO_REPLY` and leave the timer set.
6. When every item is `done`, cancel the timer and tell the user the roadmap is clear.
