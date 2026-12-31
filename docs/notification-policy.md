# Notification policy scripts

**Status: agreed 2026-12-31, not started.** Order and progress:
[`roadmap.md` § 7](roadmap.md#7-notification-policy-scripts).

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
| `read` (today's behavior) | reads the turn, replies or dismisses the card |
| `reply` | replies to the session or dismisses the card |
| `dismiss` | dismisses the card |

Closing the session clears its cards under every rule.

In the default policy, Blocked and Needs decision use `reply` and start open. The other bins
use `read` and start folded.

## API

- **Set a card's presentation and rule.** One call on `tandem-control`, naming the turn by
  `sessionId` and `promptId` like `turn_mark_handled`. Fields left out keep their value. It
  needs the user's approval, like the other card tools.
- **Card events:** a card was read, replied to, dismissed or replaced. They follow the rules
  of [script subscriptions](orchestration.md#script-subscriptions) and carry no transcript
  text.

Reading turns, listing open cards, posting cards and marking turns handled already exist
([`scripting-framework.md`](scripting-framework.md)).

## The default policy

Tandem ships one policy script. It takes over summaries and spotting work another session
already reported from `.tandem/scripts/session-overview.ts`. The user can replace it with
their own copy. A copy doesn't pick up later changes to the default, so Tandem says when the
default has changed since the copy was made.

**Changes need approval.** Today an edited script takes effect on its next run, and only new
tools, events or schedules ask the user. The policy decides what the user gets to see, so its
source needs approval too: an agent proposes a change, the user sees the diff, and the
approved version keeps running until they accept.

## Documentation for agents

The Tandem skill covers the API, the clearing rules, the default policy and how to propose a
change. When the user says they want notifications to behave differently, an agent should be
able to find this and propose the edit. Each step below updates the skill with what it adds.

## Open questions

- **A newer turn replaces a session's card.** If a timer or another agent wakes a session that
  still waits on a decision, the new turn's card replaces the old one and the decision drops
  out of the rail. Proposed: a card with the `reply` rule survives a newer turn the user did
  not start, unless the policy says otherwise.
- **Cards from other hosts.** Proposed: each host's policy handles that host's cards, as triage
  does today, and a parent shows the result.
