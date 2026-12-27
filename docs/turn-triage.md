# Turn-end triage

Most notification cards are turn-ends, and most of those only report finished work. With
triage on, a decision model reads each finished turn and the notifications rail sorts the
cards by how much they need the user.

## Turning it on

Triage is off by default because it sends the user's last message and the agent's final
reply of every finished turn to the configured endpoint.

```yaml
settings:
  turnTriage:
    enabled: true
    endpoint: https://openrouter.ai/api/v1/decisions  # default
    model: baseten/elephant-1                         # default
    apiKey: ""   # empty: settings.languageModel's key, if both use the same host
```

It takes effect at the next daemon start. Each host judges its own sessions, so a federated
host needs its own setting. A parent shows whatever verdicts its hosts send.

## What happens at the end of a turn

1. `completeTurn` raises the card at once, exactly as without triage.
2. In the background, `internal/turntriage` reads the final reply (the text after the last
   tool call) and the message that led to it. Both are clipped to fit the model.
3. One request asks three questions: which bin fits, whether the reply needs a response
   (`needs`), and whether it is information the user is waiting to read (`awaited`).
4. The verdict is stored in `turn_verdicts` and put on the card as `details.triage`.

A turn that said nothing, such as a paddler's memory flush, replaces the card of the turn
before it. In that case the last unread reply is judged instead.

The card stays as raised if there is no unread reply to judge or the turn failed. A verdict is
dropped if its card has been read, dismissed or replaced. Permissions, `request_attention` and
other cards never go to the model.

Open turn-end cards without a verdict are scored later (`triageBacklog`). The daemon looks for
them when it starts and every 5 minutes after, so turning triage on scores the cards already in
the rail, and an endpoint that was down catches up once it is back. It goes newest first, one
card at a time, and stops at the first failure until the next round.

## Sorting

`score = needs + (1 − needs) × 0.3 × awaited`

The second term lifts an answer the user is waiting for above routine completions, without
letting it outrank something they must act on.

- **Bins:** Blocked, Needs decision, Next steps available, Question answered, Task done,
  Waiting. Turn-ends without a verdict go in *Turn ended*.
- **Order:** cards sort by score within a bin, and bins sort by their highest score. An item
  in the wrong bin therefore still lands near the top of it. Requests stay above the bins
  and other notices below.
- **Folding:** cards scoring below 0.2 start folded behind "N more" and do not count in the
  badge.
- **Holding still:** while the pointer moves, the user scrolls, or a menu is open, nothing in
  the rail moves. New cards wait in a *New* group at the bottom. The rail catches up when
  the mouse leaves it, or after 5 seconds without movement.
- **By need | By time** in the rail header picks between this order and plain newest first, with
  the current one highlighted. The choice is kept per browser.

## The card menu

Right-click a card, or long-press it on touch.

- **Dismiss** clears a turn-end or a notice. A request that something is waiting on, such as
  a permission, only has its card hidden: it stays open and unanswered in its session.
- **Remind again** hides the card for 15 minutes, 1 hour, 3 hours or until 9:00 tomorrow. It
  comes back within 15 seconds of that time. A turn-end's reminder survives reading the
  session, but replying to the session or a newer turn-end cancels it.
- **Wrong call…** (judged cards only) moves the card to another bin, or to the top or bottom.
  It stays there until it is read or replaced.

## Tuning

The model does not learn from corrections. `turn_verdicts` keeps each verdict's
probabilities, scores, model, backend and question version, the user's correction, and when
the user next replied. It points at the turn's events instead of copying the text, and rows
go with their session.

The question wording, the 0.3 weight and the 0.2 fold cutoff are constants in
`internal/turntriage`. They belong to one model and backend, so changing either means
calibrating again. Corrections only cover mistakes the user noticed, and a wrongly folded
card is the easiest to miss, so a review also needs replies to folded cards and a random
sample of folded ones.

Offline result (2026-12-26), on past turn-ends that Tandem Dev labelled:

- The fold cutoff hid 1 of 94 turns that needed the user and 44 of 82 others. It was chosen on
  this same data, so expect it to do somewhat worse on new turns.
- `needs` ranks the turns with an AUC of 0.98. Looking for a question mark near the end of the
  reply gets 0.69.
- With 15 random cards, the user passes about 1.6 that don't need them before reaching the
  last one that does, against 6 in random order.
