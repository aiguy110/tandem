# Asking the user for attention

`request_attention {title, message?, key?}` (server `tandem-control`) raises a
notification card with an **Open session** button, then returns at once. It does
not wait for the user.

- Use it when you are blocked on the human and they may not be watching: an
  expired SSO token, a login only they can do, a decision you cannot make.
- `title`: at most 80 characters, what you need ("AWS SSO token expired").
  `message`: optional, at most two sentences (which command to run).
- `key`: optional short slug (`aws-sso`, `deploy-approval`; lowercase letters,
  digits, `-`, `_`, at most 40 characters). Calling again with the same key, or
  again without one, replaces that card; different keys show separate cards.
  A session can have at most 5 cards: a sixth new key is rejected, so reuse a
  key to update a need instead of adding one.
- Dismissing clears one card. The user sending this session a prompt, or the
  session closing, clears all of its cards. Cards survive a daemon restart.
- After calling it, end your turn or keep working on what you can. Do not poll.

Not for routine progress or "done" messages: Tandem already notifies on
completed turns. A paddler whose run found nothing to do should reply exactly
`NO_REPLY` so the turn stays quiet.

For a step in the shared browser, use `browser_request_takeover` instead (it
blocks until the user hands control back). For credentials, use
`secret_request` / `secret_file_request`; never ask the user to paste secrets
into the chat.
