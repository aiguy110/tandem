# Session overview

**Status: built.** History: [`roadmap.md` § 4](roadmap.md#4-session-overview). The overview is
to move from Heimdall's dashboard into the notifications rail:
[`notification-policy.md`](notification-policy.md). The
[default policy](notification-policy.md#the-default-policy) that ships with Tandem already
does the summaries and the marking of turn-ends covered elsewhere, once the user turns it on.

When agents work for each other, one piece of work reaches the user several times: the
session that did it ends its turn, and so does every session it reported to. Each turn-end
gets its own card. The goal is one dashboard that says where every session stands, links to
it, and lets the user answer it, with the turn-ends it covers gone from the notifications
rail.

Tandem supplies facts and safety rules. Scripts decide what to summarize, what to show and
which cards are covered. The overview is a paddler's dashboard like any other: Tandem has no
global dashboard and gives its owner no special treatment.

## The flow

1. A turn ends. Subscribed scripts get the event, with a reference to the turn.
2. The summarizer reads the turn, asks a decision model and a small language model for a one-
   or two-sentence status, and saves it in a collection. A longer summary is another field.
3. It adds or updates the dashboard's notification card.
4. It marks the turn-end card handled.

The steps run in that order, so a script that fails partway leaves a duplicate instead of
hiding something. No agent session starts. The collection write already publishes
`collection_changed`, so custom event kinds are not needed for now.

## Script subscriptions

Built: [`orchestration.md`](orchestration.md#script-subscriptions).

A trigger's `run_script` action passes fixed arguments, waits 30 seconds by default, and
fires at most 60 times an hour. That suits occasional reactions, not a script that handles
every turn. A subscribed script instead:

- declares the events it wants, with the same match rules as triggers. The user approves the
  subscription.
- receives the events themselves, several per run when they arrive together.
- gets an event again if its run fails, up to a limit, after which the failure is reported.
  A script must therefore cope with seeing an event twice.
- is covered by the causation guard, so it can't trigger itself in a loop.

**Turn access.** `turn_ended` carries a turn reference. With an approved tool, a script can
read that turn: the prompt, the replies and the tool calls
([`scripting-framework.md`](scripting-framework.md#reading-a-turn)). Events still never
contain transcript text.

**Models.** Scripts can use chat and decision models through `/v1`
([`inference.md`](inference.md#http-api)).

## Handled turn-ends

Built: `turn_mark_handled` on the `tandem-control` MCP server
([`scripting-framework.md`](scripting-framework.md#marking-a-turn-handled)).

An approved script or paddler marks one turn handled, giving a reason and optionally what
covers it: a dashboard, or a turn in another session. A script needs the user's approval of
the tool. Any standing paddler may use it, since the user approved the paddler. Other
sessions are refused.

- The card leaves the rail and its count. A **Handled** list shows who handled it and why,
  with an undo. Marking the turn again does not override the undo, and neither does it
  override a reminder the user set.
- It is not a dismissal. The session stays unread and triage still finishes.
- Turns that need the user can be handled too. The dashboard and its card must show them. The
  overview script leaves turns sorted as Blocked or Needs decision in the rail instead, with
  their summary, until the user replies or dismisses them
  ([clearing rules](notification-policy.md#clearing-rules)).
- Telegram pushes still go out, except for a turn already covered by another session's turn.
  A push usually goes out within seconds, so it can beat that decision.
- The mark names one turn. The session's next turn raises a new card. A turn that says
  nothing, such as a memory flush, keeps the mark of the one before it.
- Only turn-ends can be handled. Permissions and `request_attention` cards stay in the rail
  as well as appearing on the dashboard.

**The dashboard's card** is a separate, non-blocking notification that a script posts with
a fixed key through [`notification_post`](scripting-framework.md#posting-a-notification).
Posting the same key again replaces the card. The script writes its text and link, such as
"6 updates, 2 need you". Opening it clears that version, and the next update raises it again
with a fresh count. Links open Tandem dashboards or sessions, not external pages.

The script also sets the card's `score`, which places it among the turn-ends. The overview
script uses 1, above all of them, while any row waits on the user, and 0.5 otherwise. A row
waits on the user if [triage](turn-triage.md) says so or sorted the turn as Blocked or Needs
decision. The script asks a decision model itself only when there is no verdict yet, and
corrects the row if a later verdict differs. Rows are colored and labelled by the bin triage
sorted the turn into; a turn that was not judged has no label.

**When a row stops waiting.** Once the user reads, answers or dismisses a turn, its row moves
from **Needs you** to **Recent updates**, like its card leaves the rail. The page does this at
once; the card's count follows at the next turn-end. While a session has an open
request, only the request is listed, with the session's latest update folded inside it.

## Lineage

Built. Protocol: [`ws-protocol.md`](ws-protocol.md#session-lineage).
Each session records:

- **Who started it:** the session, paddler, script or user, and the message if there was one.
  This never changes.
- **Every later request it took:** who asked, on which thread, and which turn handled it.

Senders can be on other hosts, so references include the host. Message receipts and threads
are pruned today, so lineage needs its own record, kept as long as the session.

A request is an ask or message from an agent, a message from a person, or a wake from a
script, trigger, intent, timer or quick send. Two things are not recorded:

- What the user types in the session. A turn with no request is theirs.
- Answers: replies, and later messages from an agent on a thread the session's side opened.
  An agent that asks for something new there is only recorded if it uses an ask.

A message steered into a running turn is recorded with that turn. Sessions started before
v0.90.0 have no origin, and requests are recorded from then on.

The inspector shows "Started by", "Started" and "Requests from" as links. **Show tree** opens
which session started which, across hosts, from the first session in the chain. The tree
leaves out later requests, because they can come from anywhere.

## Turns another session already reported

Built, in the overview script (`.tandem/scripts/session-overview.ts`).

When a session that took a request ends its turn, the script looks for the turn in which the
requester got the answer. Either of the two can end first. A decision model then judges
whether the requester's turn told the user everything in the first one that they must know or
act on. If it is confident, the first turn is marked handled, covered by the second, and
folds under the requester's row on the dashboard.

- The comparison follows the request's message thread, not who started the session. `turn_read`
  marks each prompt that is a request, so a message without the mark is an answer.
- If the requester never reports, or the model is unsure, the turn keeps its own row.
- A turn that needs the user is never covered. Neither is one that failed, and a failed or
  silent requester covers nothing.
- This changes only notifications and dashboard rows, never the sessions rail.

**How good it is.** Tested on 50 real pairs from December 2026, before it was turned on. The
model spotted 15 to 18 of the 39 turns the requester had fully reported. It was wrong about 1
of the 11 with something missing: a request to approve a scope. That is why turns that need
the user are left out (decided by the user, 2026-12-30). Only 6 of the 11 did not need the
user, so watch for mistakes there. Its score for the same pair can move by up to 0.36 between
runs.

## Links

- **Sessions** (built: [`ui.md`](ui.md#session-links)): a URL that opens Tandem with that session
  focused, on this host or another. Telegram messages link to the session that sent them, for
  people who can open Tandem ([setup](channels.md#link-messages-to-their-sessions)).
- **Dashboards** (built: [`artifacts.md`](artifacts.md#dashboards)): the URL can carry
  parameters, which Tandem passes to the dashboard. The card uses them to say what changed, so
  the page can highlight it.

## Actions on the dashboard

Built: [`artifacts.md`](artifacts.md#dashboards).

A dashboard can open a session and answer a `request_attention` form directly. For a tool
permission, Tandem shows its own confirmation outside the dashboard's HTML, so a bug in the
page can't approve a tool call. Revisit this if it proves too slow to use.

Both apply only to a pinned dashboard viewed in Tandem by the user. The Telegram dashboard
page gets neither.

## Other hosts

Built: [`orchestration.md`](orchestration.md#subscribing-to-other-hosts). The overview script
does not use it yet, so it still covers one host.

A script can subscribe to events on another host and read the turns and open cards behind
them, if that host's [federation access policy](federation.md#controlling-hosts-above-and-beside-you) gives this one
`view`. Marking those turns handled changes the other host, so it needs `operate`. Agent
invites grant neither.

Each host keeps a short log of events, and a subscribed host continues from the last one it
took. If it was away longer than the log covers, the script is told so and can list the open
cards instead.

The Handled list on the turn's host names the host the mark came from. What covers the turn
may be a dashboard on either host, or a session on any host the marking one can read.

## The overview

It goes on Heimdall's dashboard on bifrost, because that is one place to look. A paddler can
pin only one dashboard, so this is merged into the existing one. Moving it to its own paddler
stays possible.
