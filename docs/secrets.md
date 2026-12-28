# Secret broker

Tandem agents can ask a user for an API credential through the daemon-provided
`tandem-control` MCP server without placing the credential in model context.
`secret_request` records and displays only the service, reason, exact HTTPS
origin, and credential-header name. The notification rail collects the value in
a password field and submits it over the authenticated WebSocket (`resolve_secret`),
which never queues it for a later reconnect. A request from a session on another
host can be answered from any UI with `operate` access to that host: the value
crosses each federation link on the way and is held only by the owning host. Links
to an `http://` parent are not encrypted (see [`federation.md`](federation.md)). Values and grants are memory-only and disappear on restart.

An approved request returns an opaque, session-bound grant ID. For network use,
the agent uses that ID with `secret_http_request`; the daemon verifies the exact
origin, rejects local/private destinations and redirects, injects the credential
header, limits response bodies, and redacts reflected secret bytes before
returning the response. Secret values are never included in MCP results, transcript events,
SQLite, structured logs, or browser snapshots. Request and resolution metadata
are durable so the UI can reconstruct pending requests after reconnect, but a
daemon restart invalidates any previously entered value.

This feature guarantees that the model need not see the credential. Tandem's
current agents still run as the daemon's host user without an OS sandbox, so it
does not claim that a malicious same-user process cannot inspect daemon memory
or credentials. That stronger guarantee requires separate users, containers, or
VMs with restricted process/filesystem access and controlled egress.

## Agent tools

- `secret_request(service, reason, origin, headerName?, prefix?)` blocks until
  the user grants or denies access and returns only a grant ID.
- `secret_http_request(grantId, url, method?, headers?, body?)` performs a
  request against the approved origin with daemon-side credential injection.
- `secret_file_request(service, reason, path)` asks for a credential scoped to
  one workspace-relative file and returns an opaque grant ID.
- `secret_file_read(path)` returns a revision and file content with active,
  file-scoped secrets replaced by `{{TANDEM_SECRET:grantId}}` markers. A missing
  file has revision `missing`.
- `secret_file_write(path, revision, content)` verifies that the file has not
  changed, materializes approved markers inside the daemon, and atomically
  writes the complete file with mode `0600`. It returns no file content.

This redacted read/edit/write loop lets a cooperative agent create and later
edit files such as `.env` without copying a secret into its prompt or tool
results. File approvals are exact-path and session scoped; traversal and
symlink targets are rejected. Grants and the broker's ability to recognize
existing secret bytes remain memory-only, so after a daemon restart the user
must grant the secret again before Tandem can redact that existing value.

Only HTTPS origins without credentials, paths, queries, or fragments are
accepted. Credential headers, `Host`, and `Cookie` cannot be supplied or
overridden by agent-authored headers.

## Bitwarden vault

Agents can sign in to websites with logins from the user's Bitwarden vault, or
sign up with a new one, without ever seeing the password. The only edit Tandem
makes to an existing item is adding a hidden field; it never changes or deletes
existing values. The Bitwarden CLI replaces a whole item when saving, so Tandem
syncs and re-reads it first, but a change made elsewhere at the same moment
could be lost. Tandem drives the official `bw` CLI (found on
`PATH`, else `~/.local/bin/bw`) against its own data directory,
`$TANDEM_HOME/bitwarden`, so it never locks or unlocks the user's terminal `bw`
session. Log that directory in once from a terminal on the Tandem host:

```bash
BITWARDENCLI_APPDATA_DIR=~/.tandem/bitwarden bw config server <url>   # self-hosted or EU only
BITWARDENCLI_APPDATA_DIR=~/.tandem/bitwarden bw login
```

Tools:

- `vault_list(origin)` (tandem-control) returns the Logins that Bitwarden
  matches to `origin` under each item's own URI match rules: item ID, name,
  username, hostnames, `hasTotp`, and fillable field names. There is no
  unscoped listing.
- `vault_request(origin, itemId, reason)` (tandem-control) shows the user an
  approval card with the login, its saved hostnames, and the agent's reason.
  Approval grants this session that whole Login on that origin and returns a
  grant ID. The login must match the origin.
- `vault_create(origin, name, username, reason, passwordLength?, passwordSymbols?)`
  (tandem-control) asks to create a Login for a new account. The approval card
  shows those details, the password rules, and the logins the vault already has
  for that site. On approval the daemon generates the password, saves the Login
  with `origin` as its URI, reads it back, and only then returns a grant ID like
  `vault_request` does. If saving fails, the card shows the error and stays
  open. Passwords default to 24 characters with letters, digits, and
  `!@#$%^*-_`; `passwordLength` may be 8 to 128, and an empty
  `passwordSymbols` means letters and digits only.
- `vault_capture(origin, itemId, field, selector, copy?, browserId?, reason)`
  (tandem-control) asks to save a secret shown on a page into a Login as a new
  hidden field. The CSS selector must match exactly one element on `origin`.
  Tandem reads that element or, with `copy`, clicks it and takes the text the
  page copies; the real clipboard is not touched. The agent learns only the
  length. Values shorter than 8 bytes and masks such as `••••` are refused. An
  approval covers retries of the same capture until it is saved, and a value
  that could not be saved stays in daemon memory for the retry.
- `vault_file_request(origin, itemId, field, path, reason)` (tandem-control)
  works like `secret_file_request`, but the value comes from a Login field
  instead of being pasted. 2FA codes are refused.
- `secret_browser_fill(browserId, grantId, field)` (tandem-browser) types
  `username`, `password`, `totp`, or a text/hidden custom field into the input
  focused in the session's browser.

When the vault is locked, `vault_list`, `vault_request`, `vault_create`, `vault_capture`, and `vault_file_request` raise an unlock card
and block. The user types the master password into Tandem's UI; the daemon hands
it to `bw unlock` and keeps only the resulting session key, in memory. The vault
locks after 30 minutes without use (`TANDEM_VAULT_IDLE_LOCK`, a Go duration or
`off`), when the daemon stops, and when `POST /internal/vault/lock` is called.
Locking revokes every fill grant. Values already
approved for a workspace file, and an unfinished capture, stay in daemon memory.

The daemon performs the fill over its own CDP connection in an isolated world,
so page scripts cannot fake the focused element. It refuses unless the focused
element is an enabled text-like `<input>` (`type=password` for `password`)
whose frame has exactly the granted origin, reached through same-origin frames
only; fields inside cross-origin iframes are not filled. It also refuses while
the human holds browser control. Passwords, TOTP codes, and hidden fields are
fill-only: every Playwright tool result and linked snapshot file is passed
through the daemon, which replaces each value filled into or captured from that
session's browsers (plain, URL-, JSON-, and base64-encoded) with `[REDACTED SECRET]`,
also after the grant ends. Values shorter than 4 bytes are not redacted.
Screenshots cannot be redacted, so a TOTP code or hidden field typed into a
visible text box may appear in one; the approval card warns about this. Notes,
attachments, and password history are never read. The same-user caveat above
applies: an agent that bypasses Tandem's tools can reach the token and the page.
