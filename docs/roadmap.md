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
| 1.1 Group invites: `startgroup` links from the UI and CLI that authorize one group, with unlink. Messages from linked people in an authorized group reach the paddler; everyone else is ignored. | done: on master, not yet released |
| 1.2 Replies go to the group and topic their thread started in, and new threads open their own topic. Private chats keep working as they do now. | done: on master, not yet released |
| 1.3 Several paddler bots in one group: topic ownership, @mentions and reply-to, and an optional default paddler for the main chat. | done: on master, not yet released |

Done when the owner and Tien can both talk to a paddler in one group, and a message from
an unlinked member goes nowhere. Covered by tests; still to be confirmed by the user in a
real group.

## 2. Paddler dashboards in Telegram

Design: [`channels.md` § Dashboards](channels.md#dashboards).

| Item | Status |
|---|---|
| 2.1 Per-person dashboard access (none, view, edit) and each dashboard's allowed collections, set in Paddler Details and enforced by the daemon. | ready |
| 2.2 A separate listener that serves only pinned dashboards, with Telegram login. | ready |
| 2.3 A **Dashboard** button in each linked person's private chat. | ready |
| 2.4 Open to Tien over the tailnet. | blocked: the user invites her and applies the tailnet policy rule, and picks the first paddler |
| 2.5 Dashboard links in groups. | blocked: needs 1.2 and a one-time app setup in BotFather for each bot |

Done when Tien can open a dashboard from Telegram and sees only the collections shared
with it.

## Working through it

On each daily wake:

1. Set the next day's timer before anything else, so a failed turn doesn't end the chain.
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
