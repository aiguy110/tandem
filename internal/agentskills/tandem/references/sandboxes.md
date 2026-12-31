# Sandboxes

A sandbox runs a paddler's sessions in rootless Podman containers with no
network of their own. The agent reaches only what the sandbox's definition
allows. Use one for a paddler that reads untrusted input (tickets, customer
logs) or holds access that must not mix between tasks.

Full reference:
<https://github.com/aiguy110/tandem/blob/master/docs/sandboxes.md>.

## Set one up

The host needs Podman; SSH targets also need `tailscale` and `tailscaled`. The
user defines sandboxes in `$TANDEM_HOME/config.yml` (not a project file).
Unknown fields are errors; `tandem sandbox list` checks the file.

```yaml
sandboxes:
  support:
    image: localhost/tandem-sandbox   # glibc plus the tools the agent uses
    env: {TZ: America/New_York}
    secretEnv: {ANTHROPIC_API_KEY: ~/.tandem/secrets/model-key}  # the agent can read these
    shared: [.omp/agent]              # home directories all its sessions share, e.g. a login
    private: [.omp/agent/sessions]    # parts of those kept per session
    readOnly:                         # host directories sessions can read but not change
      - {from: ~/.tandem/sandbox-data/product-src, to: /opt/src/product}
    artifacts: true                   # may publish static documents; default false
    network: {allow: [api.anthropic.com, "*.example.com"]}
    mcp:                              # the only remote MCP servers offered
      tickets:
        url: https://tickets.example.com/mcp
        secretHeaders:                # added on the host; the agent never sees them
          Authorization: {file: ~/.tandem/secrets/tickets-token, prefix: "Bearer "}
        tools: [search_tickets, read_ticket]
    tailscale:
      loginServer: https://headscale.example.com   # omit for tailscale.com
      authKeyFile: ~/.tandem/secrets/tailscale-authkey
    ssh: {user: agent}
    access:                           # approved per session, one group for its life
      acme: {label: Acme Corp, targets: {acme-1: "acme-1:22"}}
```

Secret files hold one line and need mode 600. Never print them or ask the user
to paste one into a session. Changes apply when a session's agent next starts;
changes to `tailscale` need a daemon restart.

Use `readOnly` for reference material that changes more often than the image.
Refresh it by swapping in a new directory: edits in place show up in running
sessions. It can also offer skills to the harness, as the full documentation
describes; the host's own skills are not passed on.

Create the Tailscale auth key with its tag and leave `tailscale.tags` unset:
Headscale rejects a tagged key combined with requested tags. The key is needed
only for the first join. Without one the user gets a card with a link; on
Headscale without OIDC that page shows a command for an admin to run instead.

Then put `sandbox: support` in the paddler's `paddler.md`. Its sessions start in
an empty directory, not a checkout. If the container cannot start, the session
does not start.

## Harness login

Either give the sandbox an API key through `secretEnv`, or share the harness's
login directory and have the user sign in once with
`tandem sandbox shell support` (for omp: run `omp`, then `/login`). The login is
kept in `$TANDEM_HOME/sandboxes/support/shared/` on the host. Every session can
write to a shared directory, so an API key separates sessions better.

## Inside a sandbox

- `access_list` shows the target groups; `access_request {group, reason}` asks
  the user for one. After approval, use the alias: `ssh acme-1`. Another group
  needs a new session.
- If the user has not answered, end your turn; you are sent the decision.
- Available: `request_attention`, messages, and your memory, notes, timers and
  collections. Not available: scripts, the shared browser, secrets, dashboards,
  proposals, triggers and intents.
- With `artifacts: true`: publish static HTML and revise your paddler's own
  artifacts. Agents outside the paddler cannot see them. Call `artifact_docs`.
- An MCP server's questions during a tool call go straight to the user. You only
  see the tool's result, possibly after a long wait. You cannot answer them.
- A refused host is not on the allowlist. Tell the user its name; do not look
  for a way around it.
