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

### Using a local GPU

With `backend: inference`, triage asks for a decision model declared under
`settings.inference.decisions` ([shared inference](inference.md)), on this host or on
another one that shares it. Only the host with the endpoint holds its URL and key:

```yaml
# The host that reaches the GPU
settings:
  inference:
    decisions:
      - model: elephant-1
        endpoint: http://gpu-box:8080/v1/systemone  # llama.cpp or vLLM, or a proxy such as turnstile
        apiKey: ""
        shareWith: ["laptop-*"]                     # IDs of the hosts that may use it
  turnTriage: {enabled: true, backend: inference, model: elephant-1}

# Every other host
settings:
  turnTriage: {enabled: true, backend: inference, model: elephant-1}
```

- `timeout` is how long to wait for one verdict, including the wait for a busy GPU and for the
  model to load: 5 minutes by default, 10 at most. A turn that runs out of time is tried
  again by the backlog.
- A direct `endpoint` gets 20 seconds and three attempts. Setting `timeout` replaces the
  20 seconds, and a request that used it up is not repeated.
- Tandem doesn't fall back to an endpoint that isn't configured. While the model is
  unreachable, cards wait unscored.
- The cutoffs below were chosen with the hosted model, so expect a quantized one to place
  some cards differently.

### Letting turnstile pick a local or hosted model

turnstile can send a request to a hosted provider when its own GPUs don't have the model, or
can't start it soon enough. It does this only if the request allows it, because the provider
then sees the text:

```yaml
settings:
  inference:
    decisions:
      - model: elephant-1
        endpoint: http://localhost:8080/v1/systemone
        apiKey: <turnstile key>          # requests without a known key never leave the cluster
        headers:
          X-Turnstile-Upstream: allow    # leave out to stay on local GPUs
          Prefer: wait=1                 # seconds the cluster gets to start; optional
  turnTriage: {enabled: true, backend: inference, model: elephant-1}
```

- The permission covers every host the model is shared with.
- Without the permission, a model that turnstile has only from a provider answers 403, and
  cards wait unscored.
- With a `wait` shorter than the model's cold start, the provider judges the first turn while
  the local model loads.
- turnstile doesn't send a request to the provider when the local model answers it with an
  error, so set the model up to read at least 10,240 tokens. Tandem trims every turn to fit
  that.
- `turn_verdicts` records which one judged each turn: a local model has a `backend` ending in
  `/cluster`; a hosted one has the provider's name.
- turnstile keeps the text in its activity history, and hosted requests count against the
  spending limit of its own provider key.

## What happens at the end of a turn

1. `completeTurn` raises the card at once, exactly as without triage.
2. In the background, `internal/turntriage` reads the final reply (the text after the last
   tool call) and the message that led to it. Both are clipped to fit the model.
3. One request asks three questions: which bin fits, whether the reply needs a response
   (`needs`), and whether it is information the user is waiting to read (`awaited`). A turn
   that raised a request gets a fourth question ([below](#turns-that-raised-a-request)).
4. The verdict is stored in `turn_verdicts` and put on the card as `details.triage`.

A turn that said nothing, such as a paddler's memory flush, replaces the card of the turn
before it. In that case the last unread reply is judged instead. A script can
[keep a card](notification-policy.md#clearing-rules) until the user replies or dismisses it;
then newer turns get cards of their own, and a turn that said nothing gets none.

The card stays as raised if there is no unread reply to judge or the turn failed. A verdict is
dropped if its card has been read, dismissed or replaced. Permissions and other cards never go
to the model. A `request_attention` card goes only along with the turn that raised it.

Open turn-end cards without a verdict are scored later (`triageBacklog`). The daemon looks for
them when it starts and every 5 minutes after, so turning triage on scores the cards already in
the rail, and an endpoint that was down catches up once it is back. It goes newest first, one
card at a time, and stops at the first failure until the next round.

## Turns that raised a request

If the agent called `request_attention` during the turn, the request's card is shown and the
turn's card is hidden ([one card](agent-messaging.md#one-card-at-the-end-of-a-turn)). The
model also gets the request's title and message, and is asked whether the final reply already
says everything in it (`redundant`).

- If `redundant` is at least 0.8 and the turn needs the user, the request is cleared and the
  turn's card shown.
- Otherwise the request stays. The same goes for a verdict that fails or never comes, and
  without triage.
- With several requests from one turn, the question is not asked and they all stay.

The 0.8 cutoff has not been measured on labelled turns. It is high because losing a request
is worse than showing one too many. The log line `turn triaged` has the value of each turn.

## Sorting

`score = needs + (1 − needs) × 0.3 × awaited`

The second term lifts an answer the user is waiting for above routine completions, without
letting it outrank something they must act on.

- **Bins:** Blocked, Needs decision, Next steps available, Question answered, Task done,
  Waiting. Turn-ends without a verdict go in *Turn ended*.
- **Order:** cards sort by score within a bin, and bins sort by their highest score. An item
  in the wrong bin therefore still lands near the top of it. Requests stay above the bins
  and other notices below.
- **Updates:** a script can give its card a
  [`score`](scripting-framework.md#posting-a-notification) on the same scale. Those cards
  sort among the bins, and come first at the same score.
- **Folding:** cards scoring below 0.2 start folded behind "N more" and do not count in the
  badge.
- **Scripts:** a script can set a card's bin, score, folding, summary and details
  ([`turn_card_set`](scripting-framework.md#setting-a-turns-card)). That outranks the verdict,
  but not the user's own correction. The verdict still decides on pushes and events.
- **Holding still:** while the pointer moves, the user scrolls, or a menu is open, nothing in
  the rail moves. New cards wait in a *New* group at the bottom. The rail catches up when
  the mouse leaves it, or after 5 seconds without movement.
- **By need | By time** in the rail header picks between this order and plain newest first, with
  the current one highlighted. The choice is kept per browser.

## Turns that need the user

A turn *needs the user* when `needs` is at least 0.7. The cutoff favors missing a turn over
a false alarm: on the labelled sample it caught 79 of the 101 turns that needed the user and
none of the 86 others. It was chosen on that same sample, so expect somewhat worse on new
turns. The verdict is used in four places besides the rail:

- **Telegram.** If the session belongs to a paddler with a connected bot, the final reply is
  sent to the owner's private chat, in the topic the session already has or a new one. What
  they write back goes to that session. A turn is not sent if the agent messaged a person
  during it, if the session has an open `request_attention` card, if its card was already
  read, if it was marked handled by a turn in another session, or if the verdict came more
  than an hour late. If a request was sent there and then cleared as redundant, its message
  stands for the turn: it is not closed or sent again, and a reply to it answers the turn.
- **`attention_list`.** A judged turn carries `triage {bin, score, needsUser}`, so a briefing
  can rank turns and skip the rest. A correction by the user changes these values.
- **`turn_read`.** Scripts get the same `triage` with the turn they read.
- **Triggers and intents.** `turn_ended` has a `needsUser` field, `true` or `false`. The event
  is first published without it when the turn ends, and again with it once the verdict
  is in. Only a match that names `needsUser` sees the second one, so other triggers fire
  as before, and once. A turn without a verdict never matches, and neither does one that
  ended before the daemon last started. Correcting a card publishes nothing.

## The card menu

Right-click a card, or long-press it on touch.

- **Dismiss** clears a turn-end or a notice. A request that something is waiting on, such as
  a permission, only has its card hidden: it stays open and unanswered in its session.
- **Remind again** hides the card for 15 minutes, 1 hour, 3 hours or until 9:00 tomorrow. It
  comes back within 15 seconds of that time. A turn-end's reminder survives reading the
  session, but replying to the session or a newer turn-end cancels it.
- **Wrong call…** (judged cards only) moves the card to another bin, or to the top or bottom.
  It stays there until it is read or replaced.

A turn that a script or paddler [marked handled](session-overview.md#handled-turn-ends) is
under the card that covers it, or else in the **Handled** list at the bottom of the rail. It
does not count in the badge. **Undo** there puts it back, and so does setting a reminder.

## Tuning

The model does not learn from corrections. `turn_verdicts` keeps each verdict's
probabilities, scores, model, backend (the provider the server names, or else where the model
was reached) and question version, the user's correction, and when
the user next replied. It points at the turn's events instead of copying the text, and rows
go with their session.

The question wording, the 0.3 weight, and the 0.2, 0.7 and 0.8 cutoffs are constants in
`internal/turntriage`. They belong to one model and backend, so changing either means
calibrating again. Corrections only cover mistakes the user noticed, and a wrongly folded
card is the easiest to miss, so a review also needs replies to folded cards and a random
sample of folded ones.

Local quant (2026-12-29): elephant-1 Q4_K_M in llama.cpp against the hosted model, on 175 of
the labelled turns below. The cutoffs suit both, so a rail can mix their verdicts.

| | Hosted | Local Q4_K_M |
|---|---|---|
| AUC of `needs` | 0.967 | 0.965 |
| Folded, of 94 that needed the user | 1 | 0 |
| Folded, of 81 others | 44 | 37 |
| *Needs the user*, of 94 that did | 75 | 76 |
| *Needs the user*, of 81 others | 2 | 1 |

They chose the same bin for 150 of the 175 turns.

Offline result (2026-12-26), on past turn-ends that Tandem Dev labelled:

- The fold cutoff hid 1 of 94 turns that needed the user and 44 of 82 others. It was chosen on
  this same data, so expect it to do somewhat worse on new turns.
- `needs` ranks the turns with an AUC of 0.98. Looking for a question mark near the end of the
  reply gets 0.69.
- With 15 random cards, the user passes about 1.6 that don't need them before reaching the
  last one that does, against 6 in random order.
