# Notification policy scripts

**Status: built.** Agreed 2026-12-31. History:
[`roadmap.md` § 7](roadmap.md#7-notification-policy-scripts).

The notifications rail is the [overview of all sessions](session-overview.md). A TypeScript
script decides how its cards are sorted, summarized and cleared, through an API any approved
script can use. An expanded, full-page view may come later.

It replaces an overview on Heimdall's dashboard, which copied what the rail already had:
triage bins, folding, open requests and card state. Keeping the copy in step caused stale and
duplicate rows.

## Who does what

**Scripts decide**, per turn-end card:

- its bin, summary, longer detail, order and whether it starts folded
- which card covers it, so it nests under that one
- what clears it

**The rail** shows the summary on the card and the detail behind **Details**. A covered turn is
behind "1 covered turn" under the card that covers it: the turn of the session that reported
it, or the open request its own session raised. A turn covered by a covered turn goes under
the outermost card. When that card is gone, a turn that was marked handled is in the
**Handled** list. Covered turns do not count in the badge.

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
  value. It needs the user's approval, like the other card tools.
- **Nest a card** under the turn that covers it (built):
  [`turn_mark_handled`](scripting-framework.md#marking-a-turn-handled) with that turn as
  `coveredBy`.
- **Card events:** a card was read, replied to, dismissed or replaced
  ([`turn_card_changed`](orchestration.md#events)). They follow the rules
  of [script subscriptions](orchestration.md#script-subscriptions) and carry no transcript
  text.

Reading turns, listing open cards, posting cards and marking turns handled already exist
([`scripting-framework.md`](scripting-framework.md)).

## The default policy

Tandem puts one policy script in the home base, as
`$TANDEM_HOME/home-base/.tandem/scripts/notification-policy.ts`.

It is on from the start (decided by the user, 2026-12-31). As shipped, it is as trusted as
Tandem itself, and it sends nothing to a model that was not named for it. Pausing or
unregistering it under **Orchestration > Schedules** turns it off, also for later versions.
Cards then keep the presentation and rule they have, and new ones get Tandem's own.

For each finished turn it:

- **Summarizes** the reply in one or two sentences on the card, with a short paragraph of
  context behind **Details**. This needs a
  [chat model](inference.md) that Tandem serves under the ID `turn-summary`. Without one,
  cards have no summary; replies never go to a model that was not named for this.
- **Sorts** the card once [triage](turn-triage.md) has judged the turn, with the rules above.
- **Marks it handled** as "Already reported by …" when the session that asked for the work has
  since told the user everything in it, which puts it under that session's card. This needs the
  decision model `elephant-1`, and never applies to a turn that needs the user.

It remembers names, IDs and what it did for the latest turn of up to 40 sessions, but no reply
text. The bins' rules, the summary instructions and the model names are at the top of the file.

**Changes need approval.** An edited script normally takes effect on its next run, and only new
tools, events or schedules ask the user. The policy decides what the user gets to see, so it
declares [`approval: source`](scripting-framework.md#approving-a-scripts-source): an agent
proposes a change, the user sees the diff, and the approved version keeps running until they
accept.

### Keeping a customized copy up to date

The home base (`$TANDEM_HOME/home-base`) is a git repository. When Tandem starts with a new
version of a shipped script, it commits it to the branch `tandem/shipped` there and merges that
into the branch that is checked out. An update is an ordinary three-way merge with the user's
changes. If the script has uncommitted edits, Tandem commits those first. Other uncommitted
work in the home base is left alone, and a merge with conflicts leaves everything as it was.

| The user's copy | On an update |
|---|---|
| Not customized | The new version applies. New tools, events, schedules or wake settings still ask. |
| Customized, merges cleanly | Their copy keeps running until they accept the diff. It never applies by itself: a merge without conflicts can still behave wrongly. |
| Customized, conflicts | Their copy keeps running. An agent can merge `tandem/shipped` in the home base and propose the result. |

An update that waits for the user raises an "Update for a Tandem script" alert, if the script
is on. The [upgrade review](upgrade-review.md) is to offer an agent for conflicts itself.

A script the user deleted is not put back. Without git on the host, no scripts are installed,
because scripts only run in git repositories.

## Documentation for agents

The Tandem skill covers the API, the clearing rules, the default policy and how to propose a
change. When the user says they want notifications to behave differently, an agent should be
able to find this and propose the edit.

## Cards from other hosts

Each host's policy handles that host's cards, as triage does, and a parent shows the result.
