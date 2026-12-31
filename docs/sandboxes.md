# Sandboxes

A sandbox runs a session's agent in a container instead of on the host. The agent can use only
what the sandbox's definition gives it: a few HTTPS hosts, chosen tools of chosen MCP servers,
and SSH targets a person approved for that session.

Use one for a paddler that reads untrusted input (tickets, customer logs) or holds access that
must not mix between tasks.

Sandboxes need [Podman](https://podman.io) on the host, working rootless
(`podman run --rm docker.io/library/debian:stable-slim true`). Targets also need the
`tailscale` and `tailscaled` programs; the host does not have to be on a tailnet itself.

## Define one

Sandboxes are defined under `sandboxes` in `$TANDEM_HOME/config.yml`, never in a project file,
because sandboxed agents may be able to write to projects. Unknown fields are errors.

```yaml
sandboxes:
  support:
    image: localhost/tandem-sandbox
    env: {TZ: America/New_York}          # plain variables
    secretEnv:                           # read from host files; the agent CAN read these
      ANTHROPIC_API_KEY: ~/.tandem/secrets/model-key
    shared: [.omp/agent]                 # home directories all its sessions share (a login)
    private: [.omp/agent/sessions]       # parts of those that stay per session (transcripts)
    readOnly:                            # host directories sessions can read but not change
      - {from: ~/.tandem/sandbox-data/product-src, to: /opt/src/product}
    artifacts: true                      # may publish documents for you; default false
    network:
      allow: [api.anthropic.com, "*.example.com", "git.example.com:8443"]   # default port 443
    mcp:
      tickets:
        url: https://tickets.example.com/mcp
        secretHeaders:                   # added on the host; the agent never sees them
          Authorization: {file: ~/.tandem/secrets/tickets-token, prefix: "Bearer "}
        tools: [search_tickets, read_ticket]     # nothing else is visible or callable
    tailscale:
      loginServer: https://headscale.example.com # omit for tailscale.com
      authKeyFile: ~/.tandem/secrets/tailscale-authkey   # omit to sign in from a card
      hostname: support-agent
      # tags: ["tag:support"]           # only without a tagged auth key; Headscale rejects both
    ssh: {user: agent}
    access:                              # groups of targets, approved per session
      acme: {label: Acme Corp, targets: {acme-1: "acme-1:22", acme-2: "100.64.0.7:22"}}
      globex: {label: Globex, targets: {globex-1: "globex-1:22"}}
```

Secret files hold one line and must have mode 600.

Edits apply the next time a session's agent starts (restart its harness to apply them now),
except `tailscale`, which needs a daemon restart.

Build an image from [`docs/examples/sandbox/Containerfile`](examples/sandbox/Containerfile). It
needs glibc and the tools the agent should use. Tandem mounts the harness runtimes it manages
and its own helper read-only, so the image needs no harness; the `omp` command is provided too.
Other agents' CLIs (for the Terminal switch) must be in the image.

### Read-only directories

`readOnly` shows host directories in every container of the sandbox: the agent's, the Terminal
tab's, the CLI switch's and `tandem sandbox shell`'s. Use it for reference material that changes
more often than the image.

- `from` is an absolute or `~/` directory. If it is missing, the session does not start.
- `to` must not overlap another `readOnly` target or a path Tandem uses: `/home/agent`, `/tandem`,
  `/etc/ssh/ssh_config`, `$TANDEM_HOME` or a harness runtime.
- The agent can read everything in the directory, including a clone's `.git/config` and any token
  in it. Export the files, or check for credentials first.
- Symlinks inside the directory are resolved in the container, so they cannot expose other host
  files. Another filesystem mounted below `from` is not included; the container may refuse to
  start instead.

Each container gets the directory as it is when the container starts. Files edited in place change
under running sessions too, possibly halfway through their work. To avoid that, write each version
to a new directory and swap it in, by rename or by pointing a symlink used as `from` at it.
Running containers keep the old version; keep it on disk until they end. New ones get the new
version, including those of an existing session: its Terminal tab, or its agent when it starts
again after being idle.

### Artifacts

With `artifacts: true` the paddler's sessions get the [artifact](artifacts.md) tools, with limits:

- They can publish HTML only, not PDF.
- They list, read and revise only artifacts their own paddler owns. One published on its behalf by
  another agent belongs to that agent; the paddler has to publish its own.
- What they publish is private: agents outside the paddler cannot list, read or revise it with the
  artifact tools. This is not a barrier to an unsandboxed agent that reads Tandem's files directly.
- People see it like any artifact: in the chat, the gallery, and from other hosts with `view`
  access, which also shows the session's transcript.
- Documents are static. You open them in your own browser, where a script could send their content
  past the sandbox's allowlist. So `<script>`, `<link>` and `http-equiv` are refused, and a policy
  in the document blocks everything loaded from the network, including in downloads. CSS in
  `<style>`, `data:` images and inline SVG work. So do links: check where one goes before clicking.
- `path` arguments are read and written inside the container.
- The paddler cannot pin a dashboard, and a static document cannot use the dashboard bridge.

### Skills

Global and project skills are not passed on. Offer selected ones to omp from a read-only directory
that also holds the settings pointing at them:

```
~/.tandem/sandbox-data/omp/config.yml          skills: {customDirectories: [/opt/omp/skills]}
~/.tandem/sandbox-data/omp/skills/<name>/SKILL.md
```

```yaml
    env: {PI_CONFIG_FILES: /opt/omp/config.yml}
    readOnly:
      - {from: ~/.tandem/sandbox-data/omp, to: /opt/omp}
```

These settings win over those in `.omp/agent`, and no session can change them or the skills. If
`.omp/agent` is shared, a session can still add skills of its own there, which the next ones load.

## Use it

In a paddler's `paddler.md`:

```yaml
sandbox: support
```

Every session of the paddler then runs there, however it is started: by a message, a schedule, a
host script's report, or by hand. A session that started outside the sandbox is replaced at the
next wake. Host scripts stay on the host and wake a sandboxed paddler like any other.

Sessions start in an empty directory, not a checkout. Files are kept per session in
`$TANDEM_HOME/sandboxes/<name>/sessions/<id>/`; deleting a session offers to delete them.

To sign the harness in once for all sessions, share its login directory and run
`tandem sandbox shell support` on the host (then, for omp, `omp` and `/login`), or do the same in
a session's Terminal tab. The login is stored in the shared directory on the host,
`$TANDEM_HOME/sandboxes/<name>/shared/`, so it outlives containers and restarts. The provider's
sign-in and token hosts must be on the allowlist. The container has no browser and your browser
cannot reach its loopback: open the printed link yourself, and if the final redirect to
`localhost` fails to load, paste that address back (omp: `/login <address>`).
`tandem sandbox list` checks the configuration.

## What the agent can reach

The container has no network interface but loopback. A helper inside forwards loopback to a Unix
socket that belongs to this session alone, and the daemon answers there. The socket a request
arrives on identifies the session; nothing the agent sends can claim to be another.

| Request | Answer |
|---|---|
| HTTPS through the proxy (`HTTPS_PROXY` is set) | Allowed hosts only, and only if they resolve to public addresses. |
| Remote MCP servers | Those under `mcp`, listed tools only. Their [questions](#questions-from-mcp-servers) go to you, not to the agent. Global and project MCP servers are not passed on. |
| Tandem tools | `request_attention`, messages, and the paddler's own memory, notes, timers and collections. |
| Models (`TANDEM_INFERENCE_URL`) | The fleet's models, as in any session. |
| Access targets | Those of the group granted to this session. |
| Anything else | Refused, and logged as `sandbox request refused` with the session and destination. |

Not available: scripts, the shared browser, secrets and the vault, dashboards, paddler proposals,
and triggers and intents (these can act on other sessions). [Artifacts](#artifacts) are off by
default.

The container runs rootless as your user with no capabilities, a read-only image, and none of the
daemon's environment. Harness runtimes, the session's uploads and `readOnly` directories are
mounted read-only. Tandem gives the agent no file or terminal service on the host, and never runs
Git on the host in a sandbox's directory. The session's Terminal tab, the CLI switch and sign-in terminals run in
containers with the same mounts. If a container cannot start, the session does not start; there
is no fallback to the host.

## Questions from MCP servers

An MCP server can ask you something in the middle of a tool call, such as whether to really delete
a ticket (MCP calls this elicitation). In a sandbox, Tandem answers the server itself:

- You get the question as a card in the session. It names the server as it is called under `mcp`.
- Your answer goes from Tandem straight to the server. The agent sees neither the question nor the
  answer, only the tool's result. It cannot answer for you: its attempts are refused and logged.
  A server can still repeat your answer in its result.
- The call waits until you answer. Dismissing the card tells the server `cancel`. If the agent
  stops the call or the session closes, the card goes away and the call ends.

This works with servers of MCP 2025-06-18 and 2025-11-25, which ask during the call, and
2026-07-28, which end the call with questions and get it again with the answers (at most 8 times).

Limits:

- Only forms work. Questions that open a web page (`url` mode), or whose form Tandem cannot show,
  are refused, and so are the server's requests for model output or directories.
- Tandem sets no time limit, but the server and the agent's harness may. While you are asked,
  Tandem sends the harness a sign of life every 15 seconds, and a progress message if the harness
  asked for progress. Oh My Pi then waits up to an hour. A harness that ignores progress stops at
  its own tool timeout.
- If the server closes the connection before it sends a result, the call fails. Tandem does not
  resume it.

## Access groups

The agent lists groups with `access_list` and asks for one with `access_request`, giving a
reason. You get a card in Notifications, on this host and its parents, naming the group and its
targets. The reason is the agent's own text: treat it as untrusted.

- **One group per session, for its whole life.** The grant survives restarts and cannot be
  exchanged. Work on another group needs a new session, so nothing learned from one group's
  machines is carried to another's.
- After approval the agent uses the target's alias: `ssh acme-1`, `scp file acme-1:`. The alias
  works only from that session, and each connection is logged.
- An unanswered request is dropped if the daemon restarts; the agent has to ask again.

Tandem runs a separate Tailscale client for the sandbox, with its own identity and state in
`$TANDEM_HOME/sandboxes/<name>/tailscale`. It accepts no incoming connections. Without a usable
auth key, a card shows the sign-in link. On Headscale without OIDC that page only shows a
command for an admin to run on the server, so an auth key is simpler. The key is needed only for the
first join. Limit that identity in the tailnet's policy as well:
Tandem decides which session reaches which target, and the policy caps what all of them could.

## What it does not protect against

- Data can still leave through anything allowed: a permitted host, an MCP tool that writes, or a
  target machine's own internet connection.
- Tandem does not see or filter commands inside an SSH connection. The account's rights on the
  target are the limit there.
- `MEMORY.md`, notes, collections and artifacts are shared by all sessions of a paddler, whichever
  access group each one holds.
- `shared` directories are writable by every session of the sandbox. One session could change
  the harness's settings for the next. Share as little as possible; an API key in `secretEnv`
  needs no shared directory.
- `messages_directory` shows the names of other sessions, including the paddler's own.
- A container shares the host's kernel.
