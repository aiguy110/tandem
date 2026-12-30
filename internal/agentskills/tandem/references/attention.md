# Asking the user for attention

`request_attention {title, message?, key?}` (server `tandem-control`) raises a
notification card with an **Open session** button. It returns at once and does not
wait for the user.

Use it when:

- your work continues, but the user should know or do something now: an expired SSO
  token, a login only they can do;
- you end your turn blocked, not finished, on something only they can do or decide.
  Without a request, the end of a turn reads as "done".

Do not use it:

- to ask a question you need answered before you go on. Use your own question tool
  (such as `AskUserQuestion` or `ask`) if you have one: Tandem shows its questions to
  the user as a card and returns the answers;
- for progress or finished work. Tandem already notifies on completed turns;
- to repeat your final reply. The user gets one card for a turn, not both.

Details:

- `title`: at most 80 characters, what you need ("AWS SSO token expired").
  `message`: optional markdown, at most 4000 characters. Put the actual
  question in it, with what the user needs to answer it (who asked, the
  options). The card shows only its first two sentences; the full message
  is shown in a panel at the bottom of your session.
- `key`: optional short slug (`aws-sso`, `deploy-approval`; lowercase letters,
  digits, `-`, `_`, at most 40 characters). Calling again with the same key, or
  again without one, replaces that card; different keys show separate cards.
  A session can have at most 5 cards: a sixth new key is rejected, so reuse a
  key to update a need instead of adding one.
- Dismissing (on the card or in that panel) clears one card. The user sending
  this session a prompt, or the session closing, clears all of its cards. Cards
  survive a daemon restart.
- After calling it, end your turn or keep working on what you can. Do not poll.
- Withdraw a request as soon as it is no longer needed:
  `request_attention {withdraw: true, key: "aws-sso"}`, without `key` for the card
  that has none. When a turn starts with requests still open, a note at the top of
  the prompt lists them.

## Questions without a question tool

If your harness has no question tool, add `questions` to show a form with a Submit button:
up to 10 of `{id?, type?, prompt, options?, multiple?}`, where `type` is
`choice` (2-20 `options`; `multiple: true` allows several picks) or `text`.

```json
{"key": "deploy", "title": "Where should I deploy?", "questions": [
  {"id": "env", "prompt": "Environment", "options": ["staging", "prod"]},
  {"id": "notes", "type": "text", "prompt": "Anything I should know?"}]}
```

- The call blocks until the user submits, then returns their answers.
- If they have not answered within a few minutes (under a minute on Codex), it
  returns "User didn't answer yet. You will be notified when they do." End your
  turn or continue independent work: a later Submit arrives as a user message
  quoting your questions and their answers. Do not ask again.
- Dismissing the card, replacing it with the same key, or the session closing
  also ends the wait. The user's other prompts do not clear a question card.

A paddler whose run found nothing to do should reply exactly `NO_REPLY` so the
turn stays quiet.

For a step in the shared browser, use `browser_request_takeover` instead (it
blocks until the user hands control back). For credentials, use
`secret_request` / `secret_file_request`; never ask the user to paste secrets
into the chat. To sign in to a website with the user's Bitwarden login, call
`vault_list(origin)`, then `vault_request`, click the input, and fill it with
`secret_browser_fill` (see `docs/secrets.md`). To sign up for a new account, call
`vault_create(origin, name, username, reason)`: once the user approves, Tandem
generates and saves the password, and returns a grant to fill the same way.
When a page shows a new API key or client secret, leave it masked and call
`vault_capture` with a selector for the value or its Copy button (`copy: true`);
Tandem saves it to a Bitwarden login without showing it to you. To use a
Bitwarden value in `.env` or a similar file, call `vault_file_request`, then
write the returned marker with `secret_file_write`.

## Reading the attention feed

`attention_list {state?, since?, blocking?}` (server `tandem-control`) returns
`{items: [...]}` for the current daemon. Omit all arguments for open items,
set `state: "resolved"` for history, or use `state: "all"` for both.
`since` is an inclusive Unix timestamp in milliseconds: it filters by
when an open item was raised or a resolved item was resolved. Set `blocking`
to `true` for blockers or `false` for non-blocking items; omit it for both.

Use the list for briefings and follow-ups, not to poll a card after raising
it. It does not dismiss, resolve, or approve items. It returns summaries,
not source payloads. Permission requests, secret requests, and private
messages to the user show only generic titles, not their original title
or message. History and listing are host-local even when the parent rail
shows live attention from federated hosts.

If the host has turn triage on, a finished turn (`kind: "turn_complete"`) carries
`triage {bin, score, needsUser}`: a decision model's verdict on the agent's final
reply. Rank turns by `score` (0 to 1), and treat `needsUser: true` as waiting on the
user. `bin` is `blocked`, `needs_decision`, `next_steps`, `question_answered`,
`task_done` or `waiting`. A turn without `triage` was not judged; don't read that
as "nothing needed". `coveredByRequest` on a finished turn is the ID of an open request
from the same turn: report the request, not both.

To react without polling, match `attention_raised` or `attention_resolved`
in a [trigger or standing intent](paddlers.md#event-kinds-for-match).
