# Asking the user for attention

`request_attention {title, message?}` (server `tandem-control`) raises a
notification card with an **Open session** button, then returns at once. It does
not wait for the user.

- Use it when you are blocked on the human and they may not be watching: an
  expired SSO token, a login only they can do, a decision you cannot make.
- `title`: at most 80 characters, what you need ("AWS SSO token expired").
  `message`: optional, at most two sentences (which command to run).
- One card per session. Calling it again replaces your card.
- The card clears when the user sends this session a prompt, dismisses it, or
  the session closes. It is not persisted: a daemon restart drops it.
- After calling it, end your turn or keep working on what you can. Do not poll.

Not for routine progress or "done" messages: Tandem already notifies on
completed turns. An identity whose run found nothing to do should reply exactly
`NO_REPLY` so the turn stays quiet.

For a step in the shared browser, use `browser_request_takeover` instead (it
blocks until the user hands control back). For credentials, use
`secret_request` / `secret_file_request`; never ask the user to paste secrets
into the chat.
