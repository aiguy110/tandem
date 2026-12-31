# Tandem

A browser-based **orchestration layer for terminal coding agents** — a "true copilot"
that lets you use the agents you already know (Claude Code, Gemini CLI, …) but wraps them
in a UI-driven, human-as-conductor control surface. Not an IDE, and not necessarily
coding-focused.

![Tandem mission control interface](docs/assets/screenshots/tandem-mission-control.png)

The name *Tandem* captures the product's soul: **human and agent driving together** —
most visibly in the shared, jointly-controlled browser, but throughout the whole
experience.

## Install

Linux standalone releases can be installed with:

```sh
curl -fsSL https://raw.githubusercontent.com/aiguy110/tandem/master/scripts/install.sh | sh
```

The installer verifies the release checksum, installs `tandem` at `~/.local/bin/tandem`,
and adds that directory to `.bashrc` or `.zshrc` when needed. It prints the required
`source ~/.bashrc` or `source ~/.zshrc` command after making that change. On first daemon
start, the standalone binary uses `npm ci` to provision its locked ACP and browser runtime
under `$TANDEM_HOME/runtime` (normally `~/.tandem/runtime`).

Run `tandem setup` to configure Tandem, then run `tandem` to start it. The setup wizard
can also install and enable Tandem as a systemd user service.

To attach another host as an agent runner, start Tandem there with
`tandem --parent https://parent.example.net`; accept its registration notification in
the parent's UI. See [parent and child deployments](docs/federation.md) for trust,
security, reconnect, and remote session-history behavior.

## What it is

- **Orchestrate multiple agents** from one browser UI, each in its own isolated workspace.
- **Stay in control**: a legible, always-visible approvals queue puts the human in the
  conductor's seat.
- **Joint browser control**: agent (via Playwright/CDP) and user (via a live view) share
  one browser session, with an explicit control-owner token for turn-taking.
- **Survives disconnects by design**: a long-lived daemon owns all state; the browser is a
  pure view that can drop and reconnect without disturbing the agents.
- **Scale across hosts**: one parent UI can spawn and fully control agents, terminals,
  approvals, and shared browsers on many approved child instances.

## Federation

Tandem instances link into a tree of hosts. A child either dials its parent
(`tandem --parent https://…`) or is adopted by it, and a human approves each link once.
The root's UI then works as a **fleet-wide management console**. It lists the agents on
every reachable host in one rail, collects their approvals in one queue, and offers
every host in the spawn and resume palettes. **Fleet View** (in the command palette)
draws the whole hierarchy with each host's connection state, version, and your access
level. Any host can also be driven from below or beside, but only when its own access
policy allows it.

Agents can message and ask questions of agents on any host. Delivery is default-deny:
each message needs `message` access on the recipient's host and a directed link that a
human approved there.

![Federation, agent messaging, and cross-host permissions](docs/assets/federation-overview.svg)

See [parent and child deployments](docs/federation.md) and
[agent messaging](docs/agent-messaging.md) for the details.

## Quick start

Source prerequisites: **Node 22+** for the UI and Node-based agent adapters, **Go 1.24+**
for the native daemon, and `git` on `PATH`. Standalone releases require Node 22+ with
`npm`; they provision the Node adapter packages automatically. An authenticated agent CLI
is required to drive its corresponding real agent. Linking agents across unfederated hosts
by invite also needs Rust (`cargo`) and `musl-tools` when building from source; without them
the daemon builds and runs, but invites are unavailable.

```bash
./start-dev-server.sh
```

This builds the UI, embeds it in the Go executable, installs external agent and browser
runtime dependencies, and starts the native daemon on `127.0.0.1:7717`. Equivalent manual
steps:

```bash
./scripts/stage-go-ui.sh
(cd runtime && npm install)                   # external ACP bridges + Playwright MCP
go build -o tandem ./cmd/tandem
./tandem                                     # → 127.0.0.1:7717
```

The daemon prints a **bootstrap URL** with an embedded token on first run, e.g.
`http://127.0.0.1:7717/#t=<token>` — open it. The browser reads the token from the URL
fragment once and stores it; later visits to `http://127.0.0.1:7717/` just work. Press `c`
to quick-spawn an agent into a repo under your project roots.

Common configuration:

| Env var | Default | Purpose |
|---|---|---|
| `TANDEM_UI_DIR` | embedded UI | Optional filesystem UI override for frontend development |
| `TANDEM_PROJECT_ROOTS` | `~/Projects` | Directories scanned for repos in the spawn palette |
| `TANDEM_HOME` | `~/.tandem` | Root for `tandem.db`, `token`, and `worktrees/` |
| `TANDEM_PORT` / `TANDEM_BIND` | `7717` / `127.0.0.1` | HTTP + WS listen address |
| `TANDEM_DASHBOARD_PORT` | off | Loopback port that serves paddler dashboards to Telegram, and nothing else; publish it over HTTPS (see `docs/channels.md`) |
| `TANDEM_DASHBOARD_URL` | none | HTTPS address of that port as phones reach it; adds Dashboard buttons to Telegram chats |
| `TANDEM_PUBLIC_URL` | none | HTTPS address of Tandem itself as your devices reach it; adds links to the sending session to your Telegram messages |
| `TANDEM_BUN_CMD` | managed Bun under `$TANDEM_HOME/bun` | Bun executable that runs and installs ACP adapters, Playwright MCP, history importers, and scripts (forces system mode) |
| `TANDEM_BROWSER_DRIVER` | `local` | `local` (installed Chrome/Chromium, headful under Xvfb) or `steel` (needs `STEEL_BASE_URL`; see below) |
| `TANDEM_LANGUAGE_MODEL_ENDPOINT` / `_API_KEY` / `_MODEL` | unset | Shared OpenAI-compatible Chat Completions configuration for voice preparation and future summaries/titles |
| `TANDEM_VOICE_ENABLED` | `off` | Enables per-message spoken responses; `TANDEM_VOICE_TTS_*` selects the compatible Speech endpoint |

**Self-hosting Steel (optional):** the default local driver already runs installed Chrome
headful under a private Xvfb with anti-detection launch flags, so Steel is rarely needed.
Self-hosted Steel does not include Steel Cloud's CAPTCHA solving or residential proxies
(see [`docs/browser.md`](docs/browser.md) › **Steel Cloud vs. self-hosted Steel**). You can
still back agents with [Steel](https://github.com/steel-dev/steel-browser) instead of local
Chrome. Run it with
Docker and point Tandem at it. The interactive setup wizard can detect Docker, create this
container as `tandem-steel`, verify it, and persist the URL automatically:

```bash
docker run -d --name tandem-steel --restart unless-stopped --shm-size=2g -p 3000:3000 -p 9223:9223 \
  -e CHROME_HEADLESS=false -e DISPLAY=:10 \
  --entrypoint /bin/sh ghcr.io/steel-dev/steel-browser:latest \
  -c 'Xvfb :10 -screen 0 1920x1080x24 -nolisten tcp & exec /app/api/entrypoint.sh'
TANDEM_BROWSER_DRIVER=steel STEEL_BASE_URL=http://localhost:3000 ./start-dev-server.sh
```

Setup notes and troubleshooting (Steel Chromium launch crashes, `CHROME_EXECUTABLE_PATH`)
are in [`docs/browser.md`](docs/browser.md) › **Self-hosting Steel**.

**Spoken responses (optional):** run `tandem setup` to configure a daemon-side
shared OpenAI-compatible language model and Speech endpoint. Completed agent messages expose a
**Listen** control in the transcript; the per-thread speaker control can also have Tandem pre-render
and retain completed replies so their normal players are ready when you open the chat. Paid and local/open-weight provider options, request
shapes, environment overrides, and privacy notes are in [`docs/voice.md`](docs/voice.md).

**Remote access:** the daemon binds localhost by default; front it with `tailscale serve`
(TLS + network identity) rather than exposing the port. The bearer token is a second layer.

**Validate the build:** `go test ./...` runs the backend test suite. Build the UI with
`npm run build` from `ui/`.

Deployment and deferred restart are documented in [`docs/deployment.md`](docs/deployment.md).

## Architecture at a glance

```
Browser (React app)
   │  durable WebSocket (reconnect + replay)
   ▼
Self-hosted Daemon  ───────────────────────────────┐
   ├── Session/Agent registry (source of truth)     │
   ├── Agent Supervisor                              │
   │     └── per-agent AgentAdapter                  │
   │           ├── AcpAdapter (structured, primary)  │
   │           └── PtyAdapter (raw pty / user shell) │
   ├── Workspace mgr (git worktree per agent)        │
   ├── Approvals / Interrupt bus                      │
   └── Browser broker                                │
         └── Steel session (CDP) ───────────────────┘
               ├── agent = Playwright/CDP client
               └── user  = CDP screencast + input
                     └── control-owner token
```

## Design invariants

1. **The daemon owns all state.** Everything the browser shows is reconstructable from
   daemon state on reconnect (transcripts, terminal scrollback, browser frames).
2. **Every agent is an `AgentAdapter`** implementing one interface. Structured-first
   (ACP) where available; raw pty as the fallback. The daemon separately owns the user's
   independent worktree shell.
3. **One CDP browser, two clients, one control token.** Agent and human are peers on the
   same browser session; the token arbitrates who is driving.
4. **Workspace isolation by default** — a git worktree (or dir) per agent so parallel
   agents don't clobber each other.

## Locked decisions

| Decision | Choice |
|---|---|
| Deployment topology | Self-hosted daemon (v1) |
| Agent integration | Hybrid, structured-first (ACP primary, pty fallback) |
| Shared browser stack | CDP screencast, Steel-based |
| Browser control | Per-agent Steel; agent via Playwright MCP (lazy); hard-pause token; MCP takeover |
| Orchestration model | Human-as-conductor |
| Home-view layout | Docked rails + focus |
| Shared browser in UI | Pane inside focus mode |
| Terminal engine | ghostty-web (xterm.js fallback) |
| Workspaces | Git worktree + branch per agent (host dirs, no sandbox yet) |
| Spawn UX | Dir-first quick-spawn + command palette |
| Hotkeys | Single-key + chords, rebindable |
| Persistence | SQLite (`~/.tandem/tandem.db`) — registry + event logs |
| WS auth | Localhost bind + bearer token, URL-fragment bootstrap (Tailscale for remote) |

## Docs

- [`docs/architecture.md`](docs/architecture.md) — full architecture and subsystems
- [`docs/decisions.md`](docs/decisions.md) — the design decisions and their rationale
- [`docs/orchestration.md`](docs/orchestration.md) — proactive orchestration design: paddlers, triggers, collections, and the broker as a recipe
- [`docs/channels.md`](docs/channels.md) — planning notes for reaching Tandem from outside: Gemini, Telegram, ntfy
- [`docs/agent-adapter.md`](docs/agent-adapter.md) — the `AgentAdapter` interface + ACP/pty impls
- [`docs/ws-protocol.md`](docs/ws-protocol.md) — browser ↔ daemon WebSocket protocol
- [`docs/ui.md`](docs/ui.md) — UI structure and state model
- [`docs/spawn-and-workspaces.md`](docs/spawn-and-workspaces.md) — spawn mechanics, keymap, worktrees
- [`docs/terminal.md`](docs/terminal.md) — terminal pane (ghostty-web) + spike findings
- [`docs/browser.md`](docs/browser.md) — shared browser (Playwright MCP + Steel, control token)
- [`docs/acp-notes.md`](docs/acp-notes.md) — pinned ACP protocol facts

## Status

**The full v1 build slice is implemented and validated.** All five build-slice steps are
built end-to-end, each proven by an automated de-risk suite. What exists:

- **`docs/`** — the architecture and locked decisions (below).
- **`design/`** — an interactive wireframe of the docked-rails UI.
- **`cmd/` + `internal/`** — the production native daemon: multi-agent registry, **SQLite
  persistence** (`~/.tandem/tandem.db`) with restore-on-restart, the full browser↔daemon
  **WS protocol** with **bearer-token auth**, **git-worktree workspaces**, ACP
  **fs/terminal servicing**, and the **shared-browser broker**. `go test ./...` covers its
  packages and native integration tests cover the full backend.
- **`runtime/`** — locked external ACP bridge and Playwright MCP dependencies. It contains
  no Tandem backend implementation.
- **`ui/`** — the React "mission control" front-end: durable WS client (reconnect + replay),
  docked rails + focus, streaming transcript, always-on approvals rail, quick-spawn +
  command palettes with a rebindable keymap, ghostty-web terminal, and the shared-browser
  pane (screencast + grab/release wheel). `scripts/stage-go-ui.sh` builds it and the Go
  daemon embeds the resulting assets; `TANDEM_UI_DIR` can override them during development.
- **`spike/`** — the original de-risk spikes (terminal + shared browser) the production code
  was ported from.

**Validation.** Go package and integration tests cover durability, multi-agent lifecycle,
restart restore, authentication, worktrees, ACP services, browser control, and WebSocket
replay. The UI is typechecked and built independently.

### Deviations from the specs (recorded during the build)

- **Persistence + auth** were unspecified and are now decided: SQLite (D14) and a
  localhost-bind + bearer-token with URL-fragment bootstrap (D15), fronted by `tailscale
  serve` for remote. See [`docs/decisions.md`](docs/decisions.md).
- **`BrowserDriver` interface** with `SteelDriver` (self-hosted Steel over its REST + CDP API)
  and `LocalChromiumDriver` (Playwright-launched, the
  default). Steel is the intended production driver per D4/D13; the local driver is a drop-in
  behind one interface. See D13's amendment.
- **`takeover_request`** rides the always-on `transcript` channel, not the `browser` channel,
  so the attention rail surfaces it even when the Browser pane is closed.
- The **real `claude-agent-acp`** accepts our advertised `fs`/`terminal` capabilities and MCP
  registrations, but does its own file/command I/O and did not delegate to the client during
  spot checks — so the fs/terminal *servicing* path is exercised by the mock agent in
  `internal/acpadapter/testdata/`.

See [`docs/architecture.md`](docs/architecture.md#v1-build-slice) for the build slice.
