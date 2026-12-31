# Notification policy scripts

**Status: agreed 2026-12-31, in progress.** Built: the call that sets a turn's card,
[`turn_card_set`](scripting-framework.md#setting-a-turns-card), the clearing rules below,
the [card events](scripting-framework.md#following-a-turns-card), and
[approval of a script's source](scripting-framework.md#approving-a-scripts-source).
Order and progress: [`roadmap.md` § 7](roadmap.md#7-notification-policy-scripts).

The [session overview](session-overview.md) copies what the notifications rail already has:
triage bins, folding, open requests and card state. Keeping the copy in step has caused stale
and duplicate rows. Its card also leaves the rail when opened, while items still wait on the
user.

The rail becomes the overview. A TypeScript script decides how cards are sorted, summarized
and cleared, through an API any approved script can use. The overview then leaves Heimdall's
dashboard. An expanded, full-page view may come later.

## Who does what

**Scripts decide**, per turn-end card:

- its bin, summary, longer detail, order and whether it starts folded
- which card covers it, so it nests under that one
- what clears it

**Tandem enforces:**

- It stores and draws the cards, and applies the clearing rule a script set. No script runs
  when the user clicks, so a slow or crashed script can't leave a card stuck.
- Permissions, forms and `request_attention` cards stay visible. A script can group or
  annotate them, but not hide, clear or answer them.
- The user's own actions win: dismissing, a reminder, a corrected bin, and undoing a mark.
- A card appears as soon as the turn ends, before any script runs. If the script fails, the
  card stays, unsorted, with today's clearing rule.

## Clearing rules

| Rule | The card clears when the user |
|---|---|
| `read` (the default) | reads the turn, replies or dismisses the card |
| `reply` | replies to the session or dismisses the card |
| `dismiss` | dismisses the card |

Closing the session clears its cards under every rule.

**Newer turns.** By default a session's newer turn replaces its card. A card with the `reply`
or `dismiss` rule instead survives a newer turn that the user's own message didn't start, such
as one from a timer or another agent. Otherwise a decision still waiting on the user would drop
out of the rail. A message they typed in the session or sent through a channel such as Telegram
counts as their own, also when it joined a turn already running. That turn's end replaces all
the session's cards.

A session can therefore have several cards. One reply clears all those with the `reply` rule.
A card can go stale; that is accepted until it proves a problem in practice.

In the default policy, Blocked and Needs decision use `reply` and start open. The other bins
use `read` and start folded.

## API

- **Set a card's presentation and rule** (built):
  [`turn_card_set`](scripting-framework.md#setting-a-turns-card) on `tandem-control`, naming
  the turn by `sessionId` and `promptId` like `turn_mark_handled`. Fields left out keep their
  value. It needs the user's approval, like the other card tools. The longer detail and nesting
  under a covering card come with the rail changes that show them.
- **Card events:** a card was read, replied to, dismissed or replaced
  ([`turn_card_changed`](orchestration.md#events)). They follow the rules
  of [script subscriptions](orchestration.md#script-subscriptions) and carry no transcript
  text.

Reading turns, listing open cards, posting cards and marking turns handled already exist
([`scripting-framework.md`](scripting-framework.md)).

## The default policy

Tandem ships one policy script. It takes over summaries and spotting work another session
already reported from `.tandem/scripts/session-overview.ts`. The user can customize it.

**Changes need approval.** An edited script normally takes effect on its next run, and only new
tools, events or schedules ask the user. The policy decides what the user gets to see, so it
declares [`approval: source`](scripting-framework.md#approving-a-scripts-source): an agent
proposes a change, the user sees the diff, and the approved version keeps running until they
accept.

### Keeping a customized copy up to date

Shipped scripts live in the home base (`$TANDEM_HOME/home-base`), which is already a git
repository. Tandem commits each version it ships to a branch of its own there, and the user's
changes are on the main branch, so an update is an ordinary three-way merge. Merges happen in a
separate worktree, because paddler memory is committed to the home base all the time.

| The user's copy | On an update |
|---|---|
| Not customized | The new version applies. New tools, events or schedules still ask. |
| Customized, merges cleanly | Their copy keeps running until they accept the diff. It never applies by itself: a merge without conflicts can still behave wrongly. |
| Customized, conflicts | Their copy keeps running, and the [upgrade review](upgrade-review.md) offers an agent to resolve it. |

Without git, the shipped scripts run but can't be customized.

## Documentation for agents

The Tandem skill covers the API, the clearing rules, the default policy and how to propose a
change. When the user says they want notifications to behave differently, an agent should be
able to find this and propose the edit. Each step below updates the skill with what it adds.

## Open questions

- **Cards from other hosts.** Proposed: each host's policy handles that host's cards, as triage
  does today, and a parent shows the result.
