# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Workflow

- **Logging is currently insufficient for diagnosing production failures**, especially remote-agent/federation failures that leave sessions apparently idle or stuck. Progressively add structured logging at meaningful lifecycle, state-transition, network-boundary, queue, timeout, retry, and error paths whenever working nearby. Prefer enough context to reconstruct what happened (without logging secrets or full user prompts), and err toward too much operational logging rather than too little. The Go daemon uses the standard library's structured `log/slog`; continue using it consistently instead of ad-hoc prints.
- After implementing a feature or bug fix, verify it works (run tests, typecheck, or exercise the change). Once verified, commit the changes with git automatically — do not wait for the user to ask separately. Only skip the auto-commit if the user has said otherwise for that specific change.
- Before merging any change into `master`, run `test -z "$(gofmt -l $(git ls-files '*.go'))"` and fix any reported files. The running app is a `systemd --user` service (`tandem.service`) built from `/home/josiah/Projects/tandem` on branch `master` — not from whatever worktree/branch you happen to be working in. A commit on a feature branch/worktree is invisible to the live app, and a browser refresh will keep showing the old build no matter what, until master itself has the change *and* the service has rebuilt. So: once a change is committed and verified, automatically (a) merge it into `master` in `/home/josiah/Projects/tandem`, and (b) run `./redeploy.sh` from there to rebuild + restart `tandem.service`. Do this without waiting to be asked, the same way you auto-commit — treat "merged to master and redeployed" as part of "done," not a separate follow-up step. Only skip it if the user says otherwise for that specific change, or the merge has conflicts you can't resolve confidently (then stop and ask).
- Several agents land on master in parallel, so run everything that touches `/home/josiah/Projects/tandem` (fetch, merge, gofmt, tests there, push, tag, `./redeploy.sh`) as one `scripts/land.sh '<commands>'` call. It holds a lock shared with every worktree and with the daemon's update action, and runs the commands in that checkout. If it had to wait, another agent has just landed, so the commands must check the current state instead of assuming it: start with `git fetch` and look at `git log master..origin/master`.
- Every release needs written notes. Before tagging, commit `docs/releases/vX.Y.Z.md` to master, covering every commit since the last tag (`git log <last tag>..HEAD`), other agents' included. The notes ship in the binary and become the GitHub release text; the release build fails without them. Say what changed for the user and what they can do about it, leave out internal work, and keep each paragraph or list item on one line, because GitHub shows line breaks in release text. The file starts with a header:

  ```yaml
  ---
  review: none        # or: suggested
  affects: []         # with suggested, at least one of: configuration, scripts, paddlers
  ---
  ```

  Use `suggested` only when an agent should check whether the user's own configuration, scripts or paddlers ought to change, e.g. a feature they build on now works differently. New features alone are `none`.
- Cutting a release: only push the tag (`git tag vX.Y.Z && git push origin vX.Y.Z`) and let `.github/workflows/release.yml` build the binaries and run `gh release create`. Do not run `gh release create` yourself first — the workflow's own `gh release create` fails with "a release with the same tag name already exists" if a release already exists for that tag, so a manual release blocks CI from ever attaching the binary artifacts. After pushing a release tag, monitor both the release workflow and the normal CI workflow through completion; report and investigate any failure before calling the release done.

## Commands

```bash
./start-dev-server.sh          # builds UI + native Go daemon, starts at 127.0.0.1:7717
./redeploy.sh                  # requests a deferred rebuild/restart of tandem.service
```

The backend is exclusively the native Go daemon (`cmd/tandem` + `internal/`). The app runs under a `systemd --user` unit (`deploy/tandem.service`, installed via `deploy/install.sh`) whose `ExecStart` is `start-dev-server.sh`; a restart builds the React UI, installs external agent runtime dependencies, embeds the UI in the Go binary, and starts that binary. Logs: `journalctl --user -u tandem -f`. A wedged daemon: `kill -USR1 $(systemctl --user show -p MainPID --value tandem)` writes all goroutine stacks to `$TANDEM_HOME/diagnostics/goroutines-*.txt` without stopping it (prefer this to SIGQUIT, whose dump journald truncates and which kills the daemon).

Manual equivalent:

```bash
# Native daemon and UI
go test ./...                       # primary native test suite
./scripts/stage-go-ui.sh            # typecheck/build UI and stage embedded assets
go build -o tandem ./cmd/tandem
./tandem

# UI development
cd ui && npm install && npm run build   # tsc --noEmit && vite build
cd ui && npm run typecheck              # tsc --noEmit only
cd ui && npm run dev                    # vite dev server

# External ACP bridges and Playwright MCP for source checkouts (no Tandem backend code).
# Release installs provision these on demand with Tandem's managed Bun.
cd runtime && npm install
```

For Go changes, run the relevant package tests or `go test ./...`.

After changing a browser message, an event payload or a type they contain, run `go generate ./internal/wire` and commit `ui/src/wire.gen.ts`; CI fails when it is out of date. `internal/wire/wire.go` documents the `//ts:` directives.

### Config (env)

| Env | Default | Meaning |
|---|---|---|
| `TANDEM_HOME` | `~/.tandem` | Root for `tandem.db`, `token`, `worktrees/` |
| `TANDEM_PORT` / `TANDEM_BIND` | `7717` / `127.0.0.1` | HTTP + WS listen address |
|`TANDEM_DASHBOARD_PORT`|—|Loopback port serving only paddler dashboards, for Telegram (see `docs/channels.md`)|
|`TANDEM_DASHBOARD_URL`|—|HTTPS address of that port as phones reach it; adds Dashboard buttons to Telegram chats|
|`TANDEM_PUBLIC_URL`|—|HTTPS address of Tandem as the user's devices reach it; adds session links to their Telegram messages|
|`TANDEM_UI_DIR`|—| Static UI dist to serve (else a placeholder page) |
| `TANDEM_PARENT_PROXY` | — | SOCKS5 URL for a child's outbound dials to its `--parent` (e.g. `socks5://127.0.0.1:1080`) |
| `TANDEM_JOIN_TOKEN` | — | Lets a parent presenting this token adopt this host (see `docs/federation.md`) |
| `TANDEM_PROJECT_ROOTS` | `~/Projects` | Directories scanned for repos in the spawn palette |
| `TANDEM_BUN_CMD` | managed Bun under `$TANDEM_HOME/bun` | Bun executable for ACP bridges, Playwright MCP, history importers, and automation scripts (forces system mode) |
| `TANDEM_ACP_CMD` | — | JSON array overriding how **every** ACP agent launches (primarily compatibility tests) |
| `TANDEM_ACP_CMD_<AGENT>` (e.g. `_CLAUDE`, `_CODEX`, `_OMP`) | the agent's `acp` entry in the catalog | Per-agent launch override, selected by `SpawnSpec.agent` |
| `TANDEM_RESUME_CMD_<AGENT>` | agent-specific CLI command | JSON array or command template for Terminal handoff; `{sessionId}` is substituted |
| `TANDEM_BROWSER_DRIVER` | `local` | `local` (bundled Chromium) or `steel` (needs `STEEL_BASE_URL`) |
| `TANDEM_BROWSER_MCP` | `on` | `off` skips registering Playwright + Tandem-control MCP at `session/new` |
| `TANDEM_SHELL_ENV` | `on` | `off` skips importing the login shell's environment at daemon startup; `force` imports even when started from a terminal |
| `TANDEM_SHELL_ENV_TIMEOUT` | `10s` | How long the login shell may take to report its environment |
| `TANDEM_AGENT_IDLE_TIMEOUT` | `30m` | Stop an idle ACP agent's harness process after this long (relaunched on next prompt); `off` disables |
| `TANDEM_AUTO_TITLE` | `on` (`local`) | Automatic session titles: `off` disables; `local` or `languageModel` picks the backend |
| `TANDEM_SEMANTIC_SEARCH` | `on` | `off` disables the semantic session-search index and the builtin CPU embedder |
| `TANDEM_VAULT_IDLE_LOCK` | `30m` | Lock the Bitwarden vault (and revoke vault grants) after this long without use; `off` disables |

Agent launches are declared by the shipped `config.yml.example`, overlaid by optional
`$TANDEM_HOME/config.yml` definitions and reusable profiles. Claude, Codex, Oh My Pi, and
OpenCode are ordinary YAML entries rather than daemon-code special cases; see `docs/spawn-and-workspaces.md`.

## Architecture

Tandem is a browser-based orchestration layer for terminal coding agents (Claude Code, Gemini CLI, …), run as a self-hosted daemon with a React UI as a thin, reconnectable view.

```
Browser (React app)
   │  durable WebSocket (reconnect + replay)
   ▼
Self-hosted Daemon
	├── Session registry (source of truth)
   ├── Agent Supervisor
   │     └── per-agent AgentAdapter
   │           ├── AcpAdapter (structured, primary)
   │           └── PtyAdapter (raw pty / user shell)
   ├── Workspace mgr (git worktree per agent)
   ├── Approvals / Interrupt bus
   └── Browser broker
         └── Steel session (CDP)
               ├── agent = Playwright/CDP client
               └── user  = CDP screencast + input
                     └── control-owner token
```

**Design invariants** (see `docs/decisions.md` for full rationale):

1. **The daemon owns all state.** Everything the browser shows must be reconstructable from daemon state on reconnect — transcripts, terminal scrollback, browser frames all replay from the event log.
2. **Every agent is an `AgentAdapter`** implementing the interface in `internal/agentadapter/adapter.go`. Structured-first via ACP where available; raw pty is the fallback and the user's escape-hatch shell.
3. **One CDP browser, two clients, one control token.** Agent (via Playwright/CDP) and human (via a live view) are peers on the same browser session; a control-owner token arbitrates who is driving.
4. **Workspace isolation by default** — a git worktree (or existing dir) per agent so parallel agents don't clobber each other.

### Native daemon (`cmd/`, `internal/`)

- `internal/daemon/` — startup and shutdown. `startup` in `daemon.go` lists the steps in order; each step is in its feature's file, and there it also registers its HTTP routes, browser-protocol and HTTP options, notification actions, and what ends it (`onStop`; services stop in reverse order).
- `internal/registry/` + `internal/session/` — agent lifecycle, restore, handoff, and durable session state.
- `internal/wsserver/` + `internal/httpserver/` — browser protocol, auth, subscriptions, and static UI serving. A browser command lives in its feature's file, with its entry in that feature's `commands`; `command.go` says what an entry can set. Its access level for other hosts is in `internal/federation/access.go`.
- `internal/acpadapter/` + `internal/ptyadapter/` — structured ACP and raw terminal adapters.
- `internal/store/` + `internal/eventlog/` — SQLite persistence and replay.
- `internal/workspace/` + `internal/workspacefs/` — isolated worktrees and ACP filesystem sandboxing.
- `internal/sandbox/` — containers for sandboxed sessions and the per-session gateway for all they may reach.
- `internal/terminalhost/` + `internal/browser/` — daemon-owned terminals and shared browser control.

There is no TypeScript backend or rollback daemon in the repository. Backend behavior must be implemented and tested in Go.

### UI (`ui/src/`)

React "mission control" front-end: a durable WS client with reconnect + replay, docked rails (sessions, approvals) + a focus pane, streaming transcript, quick-spawn, command, and resume palettes with a rebindable keymap, a ghostty-web terminal, and the shared-browser pane (screencast + grab/release).

- `store.ts` — client-side state, projected from daemon WS events (zustand).
- `ws/` — the WebSocket client: connection, auth, subscribe/replay handling.
- `wire.gen.ts` — protocol types, generated from the Go structs; never edit it by hand. `wire.ts` re-exports it with the few types the UI derives.
- `components/` — rail, transcript, approvals, terminal, browser-pane, and modal components.
- `commands/` — command palette + spawn palette definitions.
- `useGlobalKeys.ts` — the rebindable single-key/chord hotkey system.

The daemon serves the built UI (`ui/dist`) via `TANDEM_UI_DIR`; there is no separate UI server in production.

## Docs

- `docs/architecture.md` — full architecture and subsystems
- `docs/decisions.md` — design decisions and rationale
- `docs/orchestration.md` — proactive orchestration design (paddlers, triggers, tickets, broker; accepted, not started)
- `docs/agent-adapter.md` — the `AgentAdapter` interface + ACP/pty implementations
- `docs/ws-protocol.md` — browser ↔ daemon WebSocket protocol
- `docs/ui.md` — UI structure and state model
- `docs/spawn-and-workspaces.md` — spawn mechanics, keymap, worktrees
- `docs/minions.md` — temporary agents on machines without Tandem, started with a phrase (agreed, not built)
- `docs/sandboxes.md` — running a paddler's sessions in containers: config, access groups, limits
- `docs/terminal.md` — terminal pane (ghostty-web) + spike findings
- `docs/browser.md` — shared browser (Playwright MCP + Steel, control token)
- `docs/turn-triage.md` — sorting turn-end notifications with a decision model; the card menu
- `docs/session-overview.md` — what the overview of all sessions is built from: script subscriptions, handled turn-ends, lineage, links
- `docs/notification-policy.md` — scripts decide how notification cards are sorted, summarized and cleared; the rail is the overview of all sessions
- `docs/upgrade-review.md` — release notes shipped with each version; one agent review per upgrade for config, scripts and notes (agreed, not built)
- `docs/artifacts.md` — agent-published rendered artifacts (HTML): `tandem-artifacts` MCP, storage, preview + full-page UI
- `docs/mcp-auth.md` — daemon-held OAuth sign-in + authenticating proxy for remote (HTTP) MCP servers
- `docs/acp-notes.md` — pinned ACP protocol facts
- `docs/roadmap.md` — agreed work in order, with status; worked through by the Tandem Dev paddler
- `docs/backlog.md` — deliberately-deferred cross-cutting work and why

## Known stubs

- `merge_back` — accepted over WS but returns an error `ack`; no diff review / merge-or-PR UI yet.
- `raw_pty` / `browser_frame` payloads are base64-in-JSON, not binary framing.
- `LocalChromiumDriver` remains the default, no-Docker path; `SteelDriver` is opt-in and requires a self-hosted Steel instance.

## Agent catalog TODOs

- **Stage 3 — ACP Registry discovery:** fetch/cache registry manifests, expose available
  agents and versions in settings, and resolve supported distribution types without
  installing during ordinary daemon startup.
- **Stage 4 — managed installs (npm built-ins complete):** built-in ACP bridges install into
  versioned runtime locations, record exact resolutions in a lockfile and persisted sessions,
  detect compatible updates, retain old versions, and support rollback. Extend this lifecycle
  to future ACP Registry distribution types.
- **Stage 5 — custom Git manifests:** accept pinned tags or commit SHAs only, require an
  explicit registry-compatible build/launch manifest, and never guess or execute an
  arbitrary repository's installation workflow.
