# Shared browser

Joint agent + human control of one browser **per agent**. The agent drives via Playwright
MCP over CDP; the user views and controls the same browser via a CDP screencast, arbitrated
by a **control-owner token**. Builds on D4 (CDP-screencast, Steel-based) and D13.

> **Status: production on the Go daemon.** The broker, both drivers, CDP-proxy hard-pause
> gate, MCP wiring, screencast/input over the daemon WS, and UI Browser pane live in
> `internal/browser/` + `ui/src/components/panes/BrowserPane.tsx`. The process-level browser
> tests live with the Go browser packages.

## Topology

In a federated deployment the browser broker and Chromium/Steel session remain on the
child that owns the agent. The parent proxies screencast frames, input, takeover requests,
and grab/release operations over the daemon link. Local and parent UIs are peer clients;
the same per-agent control-owner token continues to serialize human and agent input.

```
        ┌───────────── Steel session (self-hosted, Docker) · per agent ──────────┐
        │                        one Chromium, CDP endpoint                        │
        └───────────────────────────────────────────────────────────────────────┘
             ▲ CDP (Playwright)                         ▲ CDP screencast + Input.*
             │                                          │
   Playwright MCP  ──▶ Tandem browser broker            Browser pane (user)
   (--cdp-endpoint = broker URL)   │ lazily provisions   grab / release the wheel
             ▲ MCP tools           │ Steel on first use
             │                     ▼
        the ACP agent        Steel session (created on demand)
```

Both the agent (Playwright over CDP) and the user (screencast + `Input.*` over CDP) are
clients of **one** browser; the token serializes them.

## Agent → browser (Playwright MCP)

- **Every agent has browser tools, provisioned lazily.** Tandem registers a Playwright MCP
  server in the agent's ACP `mcpServers` at `session/new`, pointed at a **stable per-agent
  CDP URL served by a Tandem browser broker**. The broker spins up the Steel session on the
  **first** browser tool call and proxies CDP thereafter — so no Steel session exists until a
  browser is actually used.
- Playwright MCP runs in **snapshot mode** (deterministic accessibility tree) — the agent
  acts on structure, the human on pixels; same page, two lenses.
- Agents reach it through `tandem-browser`, a router that adds a `browserId` argument to
  every Playwright tool (see *Multiple browser instances* below).
- Alongside it, Tandem exposes a small **Tandem-control MCP** with
  `browser.request_takeover(reason)` (see Attention).
- Isolation: **one Steel session per agent** (own cookies/auth/state), matching the
  worktree-per-agent model. Agents never collide on one page.
- Agents without an MCP client (e.g. pi via a custom `agents:` entry) get no browser
  tools; Tandem passes servers only through ACP `mcpServers`.

## User → browser

- The Browser pane renders Steel's **screencast** (`Page.startScreencast`) and forwards the
  user's mouse/keyboard back via `Input.dispatchMouseEvent` / `dispatchKeyEvent`.
- Only the **focused** agent's browser streams live (bandwidth); others pause and resume on
  focus — mirrors the terminal focus rule.

## Control token & enforcement (hard-pause)

A per-browser **control owner** — `agent` or `user`. The non-owner is view-only.

- Because the Playwright MCP is **Tandem-mediated**, when `controlOwner = user` Tandem
  **holds the agent's browser tool calls** (async, like a slow tool) until control returns —
  no races, no errors, no agent cooperation required.
- When `controlOwner = agent`, the user's input events are suppressed (view-only), but the
  user can **grab** at any time, which immediately pauses the agent.

## Attention: signaling that a human is needed

Folds into the same attention/approvals rail as permissions. Two directions:

- **User-initiated grab:** *Grab the wheel* → Tandem pauses the agent → user drives →
  *Release* → the agent's next tool call resumes. The agent never had to know.
- **Agent-initiated handoff:** the agent calls `browser.request_takeover("log in to
  continue")`. Tandem (which hosts that MCP) sets the agent's status to
  **`blocked · needs you`**, adds an attention item, and shows a Browser-pane banner
  *"web-1 needs you — log in to continue. [Take the wheel]"*. Taking the wheel dismisses
  the attention item and banner, and highlights the browser action as **Return control**.
  When the user completes the step and returns control, the agent's blocked tool call **resolves with
  the result** and it continues.
- **Agent blocked by a user grab (the inverse):** while the user holds a browser, any
  agent browser tool call in flight polls the daemon with `waiting=1`; the broker then
  reports `agentWaiting` in `browser_state` (lapsing ~3s after polls stop, cleared on
  release). The UI shows an attention card and Browser-pane banner *"web-1 is waiting —
  you're holding control. [Release control] [Keep control]"* and highlights the Browser
  tab. *Keep control* silences it until the agent's current wait ends.

## Lifecycle

- The Steel session is provisioned lazily and **torn down when the agent closes**.
- Browser auth/state is per-agent and **ephemeral in v1** — not restored across daemon
  restart (the agent re-navigates). Persisting browser cookies/state is deferred.

## What's real (Phase 5)

Implemented in `internal/browser/` (`driver.go`, `broker.go`, `shared_browser.go`, `mcp.go`,
`takeover.go`) and wired through the native registry and daemon; the control MCP is the
`tandem mcp-control` subcommand. UI code remains in `BrowserPane.tsx` + `browserHub.ts`.

### Driver selection (D13 amendment)

One `BrowserDriver` seam — `provision(agentId) → { cdpUrl }` / `teardown(agentId)`:

- **`LocalChromiumDriver`** (default): launches an installed Chrome/Chromium executable per
  agent with a per-agent user-data dir under `$TANDEM_HOME/browser-profiles/<agent>`.
  Used by all automated tests and wherever no Steel/Docker exists.
- **`SteelDriver`**: `POST {STEEL_BASE_URL}/v1/sessions` → the session's CDP websocket
  URL (host-normalized, see below); `POST .../{id}/release` on teardown. **Verified
  field names are isolated in one driver if a Steel build differs.

Config: `TANDEM_BROWSER_DRIVER=local|steel` (default `local`; `steel` requires
`STEEL_BASE_URL`, optional `STEEL_API_KEY`). `TANDEM_BROWSER_MCP=off` disables the MCP
registration at `session/new` (mock-agent derisk suites run with it off; default on).
The setup wizard persists the equivalent `browserDriver`, `steelBaseUrl`, and optional
`steelApiKey` settings in owner-only `$TANDEM_HOME/config.yml`; environment variables
continue to take precedence.
The Go local driver accepts `TANDEM_CHROMIUM_EXECUTABLE`; when unset it searches ordinary
Chrome/Chromium executable names on `PATH` (branded Chrome first, plus standard macOS
application paths). It does not depend on Playwright's private browser installation or
`chromium.executablePath()`.

To reduce bot-detection signals, the local driver runs Chrome **headful** inside a private
`Xvfb` server (1280x800, the browser window's size, started per browser with `-displayfd` and reaped with Chrome), so
no windows appear on the user's desktop. It also launches with
`--disable-blink-features=AutomationControlled` (so `navigator.webdriver` is false) and
omits `--no-sandbox` unless running as root. When `Xvfb` is not installed it falls back to
`--headless=new` with a `--user-agent` override that hides the `HeadlessChrome` token.
Remaining tells (CDP side effects, SwiftShader WebGL, IP reputation) are not addressed.

### Self-hosting Steel

Steel is the open-source headless-browser API (`ghcr.io/steel-dev/steel-browser`) that
provisions/releases per-agent Chrome sessions over a CDP endpoint. Run one with Docker:

```bash
docker run -d --name tandem-steel --restart unless-stopped --shm-size=2g -p 3000:3000 -p 9223:9223 \
  -e CHROME_HEADLESS=false -e DISPLAY=:10 \
  --entrypoint /bin/sh ghcr.io/steel-dev/steel-browser:latest \
  -c 'Xvfb :10 -screen 0 1920x1080x24 -nolisten tcp & exec /app/api/entrypoint.sh'
```

- **Ports:** `3000` = REST API **and** the browser-level CDP websocket (`ws://host:3000/`);
  `9223` = Steel's CDP/debugger HTTP; UI at `http://localhost:3000/ui`.
- **`--shm-size=2g`** — Chrome exhausts the default 64 MB `/dev/shm` and dies with SIGTRAP.
- **Headful + Xvfb** — removes Chrome's explicit headless identity while retaining a virtual
  display suitable for a server. Setting `CHROME_HEADLESS=false` alone is insufficient: the
  current image contains Xvfb but does not start it, so Chrome otherwise fails with
  `Missing X server or $DISPLAY`.
- Point Tandem at it:
  ```bash
  TANDEM_BROWSER_DRIVER=steel STEEL_BASE_URL=http://localhost:3000 ./start-dev-server.sh
  ```
  (For Steel Cloud / an authed deployment, also set `STEEL_API_KEY`.)
- Run the Go browser tests with `go test ./internal/browser`.

Tandem passes optional Steel session settings from `STEEL_SESSION_OPTIONS`. For the bundled
Chromium 149 image, a practical anti-detection baseline is:

```bash
export STEEL_SESSION_OPTIONS='{
  "userAgent":"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36",
  "dimensions":{"width":1365,"height":768},
  "persistProfile":true
}'
```

Keep the Chrome major version aligned with the image: a mismatched UA and client-hint
fingerprint is more detectable than the default. Tandem remembers a returned `profileId`
per agent and supplies it on that agent's next Steel session. Self-hosted Steel has no
Profiles API and ignores `persistProfile`; its live session still retains cookies until the
agent is closed. Steel Cloud can additionally accept `deviceConfig`, `stealthConfig`,
`solveCaptcha`, and `useProxy` through the same JSON object. Interaction pacing is controlled
by the agent/Playwright workflow, not by Steel's session API.

### Steel Cloud vs. self-hosted Steel

The local driver is the recommended default: it covers the launch-level anti-detection that
self-hosted Steel provides (headful Chrome under Xvfb, no `navigator.webdriver`, a real UA)
without a container to babysit. Self-hosted Steel's Xvfb runs as an unsupervised background
process; if it dies, every `POST /v1/sessions` fails with `500` (`Browser process error
(launch_failed) … Missing X server or $DISPLAY`) until the container is restarted.

What self-hosted Steel does **not** include is Steel Cloud's managed residential proxies,
dedicated IPs, and CAPTCHA solving. On Steel Cloud, CAPTCHA solving is exposed as:

- **Session flag:** `solveCaptcha: true` at session create enables detection, solving, and
  verification for the whole session. `stealthConfig.autoCaptchaSolving: false` keeps
  detection but leaves solving to explicit calls.
- **Endpoints:** `sessions.captchas.status(sessionId)` returns per-page tasks (`type`,
  `status` = `detected → solving → validating → solved`, `detectionTime`, `solveTime`,
  `totalDuration`); `sessions.captchas.solve(sessionId, {taskId | url | pageId})` triggers a
  solve manually.
- **Coverage:** auto-solves reCAPTCHA v2/v3, Cloudflare Turnstile, image-to-text, and slider
  challenges. DataDome, Imperva, Amazon WAF, and FunCAPTCHA are detected but not solved.

Pricing (as of 2026-10): the **Launch** plan has no subscription — $0/month plus usage at
$0.10/browser-hour, $3 per 1k CAPTCHA solves, and $10/GB proxy bandwidth, with $30 of
one-time credit; CAPTCHA solving and proxies require a $10 prepaid balance to verify the
account. **Scale** is $250/month plus lower usage rates ($0.08/hour, $1/1k solves, $6/GB).
See <https://docs.steel.dev/overview/pricinglimits>. Tandem already forwards `solveCaptcha`,
`useProxy`, and `stealthConfig` from `STEEL_SESSION_OPTIONS`, but does not yet call the
CAPTCHA status/solve endpoints.

**How the CDP URL is derived (why `SteelDriver` doesn't just use `/json/version`):** Steel's
`/json/version` (port 9223) advertises a *port-less* `ws://localhost/devtools/...` that
Playwright dials as `:80` and fails. So the driver uses the create response's
`websocketUrl` (`ws://0.0.0.0:3000/`) and rewrites the bind-address host to `STEEL_BASE_URL`'s
host — a dialable `ws://host:3000/`. The broker accepts that ws:// upstream directly
(`resolveBrowserWs` + the `onHttp` ws-branch synthesize the `/json/version` Playwright needs).

**Bundled-Chromium launch failures.** Steel ships its own Chromium; on some hosts (e.g.
Ubuntu 24.04) it crashes on launch (`Failed to launch the browser process` / SIGTRAP) for
reasons unrelated to Tandem. Point Steel at a known-good Chromium instead — mount one in and
set `CHROME_EXECUTABLE_PATH` (Playwright's bundled Chromium works well):

```bash
PW=$(node -e "console.log(require('playwright-core').chromium.executablePath())")
docker run -d --name steel --shm-size=2g -p 3000:3000 -p 9223:9223 \
  -v "$(dirname "$PW")":/opt/chromium:ro -e CHROME_EXECUTABLE_PATH=/opt/chromium/chrome \
  ghcr.io/steel-dev/steel-browser:latest
```

If Chrome still won't start, add `--security-opt seccomp=unconfined --security-opt apparmor=unconfined`.

### The broker: a gated CDP proxy (the design choice)

The broker runs its own localhost HTTP/WS server and serves a **stable per-agent CDP URL**
(`http://127.0.0.1:<broker>/cdp/<agentId>`) that Playwright MCP gets via `--cdp-endpoint`.
Nothing is provisioned until the **first CDP request** hits that URL (HTTP `/json/version`
or the WS upgrade); the broker then provisions via the driver, rewrites the advertised
`webSocketDebuggerUrl` to point back through itself, and **proxies CDP frames**.

The hard-pause gate lives **in this proxy**, not in front of the MCP process: while
`controlOwner = user`, CDP frames from the agent's connection are **queued** (not forwarded,
not errored) and flushed in order on release. This was chosen over fronting the MCP process
because Playwright MCP speaks CDP directly to the endpoint we hand it — the proxy is the one
layer that (a) preserves the laziness invariant (provision on first connect) and (b) can hold
the agent's actions with zero agent/MCP cooperation. The daemon's own screencast + `Input.*`
run on a **separate, ungated** CDP connection, so the human's view and input keep working
while the agent is held. (One CDP subtlety: frames must be relayed as **text**, not binary —
Chrome closes the socket otherwise.)

### Wire protocol (see ws-protocol.md)

- `browser_frame` / `browser_state` (daemon → UI), `browser_input` / `browser_control`
  (UI → daemon); `takeover_request` is a normalized `AgentEvent` on the transcript channel.
- Screencast follows the **focus rule**: only a client subscribed to the agent's `browser`
  channel streams; the UI subscribes it only while the Browser pane is open for the focused
  agent, and the daemon stops the cast when the last subscriber leaves.

### Attention (implemented)

The Tandem-control MCP (`tandem mcp-control`, over stdio) exposes
`browser_request_takeover(reason)`. Tandem supplies both this declaration and the external
`@playwright/mcp` declaration in ACP `session/new`; the ACP agent owns and cleans up both
MCP subprocesses. Tandem's Bun runtime (managed, or `TANDEM_BUN_CMD`) launches Playwright
MCP rather than deriving a runtime from the Tandem executable.
It POSTs to the daemon's internal HTTP surface (bearer-token authed); the daemon emits
`{kind:'takeover_request', reqId, reason}` + `status: blocked` (only when the session is
working; a request raised by a background job leaves an idle session idle), and the tool call blocks until
the human **releases** the wheel, then returns and the agent resumes (`working`). The UI shows
the Browser-pane banner and an attention card in the approvals rail.

## Human navigation and page tabs

The Browser pane lists live page targets, including pages opened by the agent.
Selecting a tab changes the daemon's screencast/input attachment without activating
the target or changing Playwright's selected page. The viewer retains its selected
target across CDP reconnects, and selects a remaining page if its tab closes.

The URL bar and Back, Forward, and Reload controls operate on the viewed page.
Navigation requires human control, enforced by the broker as well as the UI;
viewing other tabs does not require taking control. The `+` after the tabs opens a
blank tab (`browser_new_page`, also requiring control) and shows it in the viewer
without changing Playwright's selected page. With control, use `×` on any tab
to close it. Closing the last tab leaves a fresh blank tab so the browser stays
open. Navigation history comes from CDP, so the buttons reflect the page's real
history. While the pane is open, the client requests `browser_pages` every 1.5
seconds (with no overlapping polls). `browser_select_page` and `browser_close_page`
accept `event.targetId`; all four tab commands return `data` with
`pages`, `selectedTargetId`, `canGoBack`, and `canGoForward`. Navigation uses the
ordered `browser_input` queue with kinds `navigate` (and `url`), `back`, `forward`,
and `reload`.

## JavaScript dialogs

A JavaScript dialog (`alert`, `confirm`, `prompt`, or `beforeunload`) blocks its page's
renderer until someone answers it. While it is open, CDP calls that need that page hang:
`Runtime.evaluate`, `Page.enable` on a newly attached session, screencast changes, and
`Input.*`. The CDP screencast never shows native dialogs, so before this was handled the
human saw a frozen page and every agent tool call for that browser hung.

- **Tracking.** With `BrokerConfig.WatchDialogs` (on in the daemon), every provisioned
  browser gets a *dialog watcher* (`internal/browser/dialogs.go`). It has its own direct
  CDP connection, separate from the human viewer's, and follows targets with
  `Target.setDiscoverTargets`. It attaches a Page-enabled session to every page as soon
  as the page appears. This has to happen early: once a dialog is open, a session that
  attaches afterwards can neither enable Page nor see or answer the dialog
  (`Page.handleJavaScriptDialog` fails with "No dialog is showing"). The watcher reports
  `Page.javascriptDialogOpening`/`Closed` per target. Open dialogs are part of
  `BrowserState.dialogs` and are pushed to the UI in `browser_state`. Dialogs survive a
  watcher reconnect but cannot then be answered through Tandem. A dialog that was already
  open when the daemon attached (for example after a daemon restart) is not seen.
- **Human.** The Browser pane shows a banner for each pending dialog on the viewed instance:
  type, page, message, and the page's own choices (*Leave page* / *Stay on page* for
  `beforeunload`, *OK* / *Cancel*, plus a reply field for `prompt`). A dialog in another
  instance shows a "Show it" banner. Answering sends `browser_dialog`. It does **not**
  require holding control, because the dialog blocks the agent and the human alike, and
  it bypasses the ordered `browser_input` queue, whose clicks would each wait out a CDP
  timeout first.
- **Agent.** `tandem mcp-browser` asks the daemon (`GET /internal/browser/dialogs`,
  bearer-authed) before each Playwright tool call. While a dialog is open on that browser,
  every tool except `browser_handle_dialog` fails at once, with the dialog's type, page,
  and message and how to answer it. A dialog that opens *during* a call ends that call's
  wait immediately, so a `browser_navigate` that triggers `beforeunload` reports the
  dialog instead of timing out after 60 s. The interrupted call keeps the browser until it
  settles, which answering the dialog allows. `browser_handle_dialog` is answered through
  the daemon (`POST /internal/browser/dialogs/handle`), so it works even when Playwright
  MCP never recorded the dialog. Playwright still records the dialogs it does see as
  "modal state", so after a dialog the router reported has closed, the router first sends
  Playwright a `browser_handle_dialog` with `accept: false` to clear any stale modal state.
  It uses dismiss rather than accept so that a dialog the daemon missed is never confirmed.
- **No automatic answers.** Tandem never answers a dialog by itself. Accepting
  `beforeunload` leaves the page and discards unsaved form input, possibly input the human
  typed in the shared view, so that choice stays with a person or an explicit agent call.

### Bounded tool calls

The router runs each browser's Playwright calls one at a time, because Playwright MCP keeps
per-page state. A call that never returns would otherwise hold that browser forever, and
every later call would queue behind it. Each call, and each wait for the previous call, is
bounded by `browsermcp.DefaultCallTimeout` (2 minutes). Only time the agent holds control
counts: during a human takeover the broker deliberately queues the agent's CDP traffic. On
timeout the router closes that browser's Playwright MCP child and returns an error. The
browser, its tabs, and its logins are untouched, and the next call starts a fresh child.

## Multiple browser instances and saved browser profiles

Terminology:

- **Saved browser profile** — Tandem's reusable starting state: a copy of a browser's
  user data (cookies, logins, local storage, IndexedDB, history, preferences). Captured
  from the Browser pane ("Save profile"). The store and wire protocol still call these
  *snapshots* (`BrowserSnapshot`, `capture_snapshot`, `snapshotId`).
- **Browser instance** — a running working copy owned by one agent session. Each instance
  has its own Chromium process and profile, tabs and control owner. Every session has the
  `default` instance (seeded from the spawn-time saved profile, if any); additional
  instances exist only after a human approved them. A working copy never writes back to
  its source profile, and opening the same saved profile twice yields two independent
  instances.
- **Page snapshot** — Playwright's accessibility-tree observation (`browser_snapshot`).

Agents get browser tools from `tandem-browser` (`tandem mcp-browser`,
`internal/browsermcp`). It re-exports every Playwright MCP tool with a **required
`browserId`** argument (`"default"` for the original browser) and routes each call to a
Playwright MCP child connected to that instance's broker endpoint; calls to one instance
are serialized. Element references from an additional instance are prefixed with its ID
(`[ref=b2:e7]`); a reference whose prefix names another browser — or a bare reference
sent to an additional browser — is rejected rather than resolved against the wrong page.
It adds:

- `browser_list_saved_profiles()` — IDs, names, capture time, driver compatibility. Never
  storage paths; listing grants nothing.
- `browser_list_instances()` — the session's open browsers.
- `browser_request_instance(source, savedProfileId?, reason, name?)` — `source` is
  `fresh`, `saved_profile` or `user_choice` (the human picks a saved profile or fresh).
  Blocks until the human approves or denies in the attention rail; approval launches the
  instance and returns its `browserId`.
- `browser_close_instance(browserId)` — discards an additional instance.

`browser_request_takeover(reason, browserId?)` in tandem-control targets one instance.
Automation runs keep the plain single-browser `tandem-playwright` server.

Enforcement lives in the daemon: the broker's `Authorize` hook refuses to provision any
non-default broker key (`<sessionId>~<browserId>`) that is not in its live session's
approved list, whichever path asks first. Approval is per request and independent of the
agent's permission mode; it covers the instance's lifetime, and closing it ends the grant.

The instance list is durable: every change appends a `browser_instances` event holding
the full list (newest wins), which the daemon reloads after a restart and the UI projects
from the transcript. Requests are `browser_instance_request` / `browser_instance_resolved`
events; requests orphaned by a daemon restart are resolved as denied. Instance IDs are
never reused within a session.

In the UI, a selector above the Browser pane appears once a session has more than one
instance. Choosing one only changes which screencast this client watches (`browser_view`);
it never redirects the agent. Grab/Release, tabs, navigation, restart and "Save profile"
act on the viewed instance. Browser commands (`browser_control`, `browser_input`,
`browser_pages`, `browser_select_page`, `browser_new_page`, `browser_close_page`,
`restart_browser`, `capture_snapshot`) accept an
optional `browserId`; `browser_state` and `browser_frame` carry one.

### Native desktop windows

A local-driver browser can run as a real window on the desktop of the machine running the
daemon instead of on its private Xvfb display. This is for work the screencast cannot judge,
such as animations, transitions and video at full frame rate. Native browsers keep the GPU
(mirrored ones run with `--disable-gpu`) and use the desktop's Wayland or X11 session.

- Agents ask with `browser_request_instance(..., window: "native")`. The request fails fast
  when the host has no desktop session.
- In the Browser pane, **Open on desktop** and **Back into Tandem** (`set_browser_window`)
  move the viewed browser between modes. A running browser is stopped with SIGTERM, which
  flushes its profile, then relaunched on the same profile. Logins and site data carry over,
  and its open pages are reopened.
- The mode is stored on the instance (`Instance.window` in the `browser_instances` event).
  The broker's `WindowMode` hook applies it at every launch, so it survives restarts.
- `browser_state` reports `window` and `nativeAvailable`. A host without a desktop never
  offers the toggle, and a stored native mode falls back to mirrored there. An X11 desktop
  counts only while its server accepts the daemon's `XAUTHORITY` cookie, so a `DISPLAY`
  left in the service environment after the user logs out (only the login screen is
  running) is treated as no desktop rather than launching a Chrome that exits at once.
- The screencast keeps running as a mirror. Input typed directly into the native window
  bypasses the control token, because the broker can only gate input that arrives over CDP.

### Whole-screen view

A mirrored local-driver browser renders on its own private Xvfb display. The CDP
screencast shows only the page, so Chrome's own UI never reaches it: the **Load unpacked**
folder picker, the Web Store's **Add extension?** confirmation, permission bubbles and
other native dialogs. **Whole screen** in the Browser pane streams the entire display
instead, and **Page only** switches back.

- `browser_state.displayAvailable` is true while the browser runs on a private display. A
  headless, native-window or Steel browser has none, and the pane hides the toggle.
- The view is per client: `browser_view` (or `subscribe`) with `surface: "display"`. The
  broker's capture loop runs only while a client watches: it grabs the root window about
  four times a second over the X protocol (pure Go, `jezek/xgb`) and sends a JPEG only
  when the screen changed. Frames carry `surface: "display"` and the display's size.
- Input sent with `surface: "display"` is injected through XTEST: pointer moves, buttons,
  wheel clicks and keys, with modifiers synthesized per key. It follows the control
  token like page input, so take control before clicking. Characters the keymap lacks are
  bound to a spare keycode on demand.
- Each Xvfb runs with `-auth` and a fresh MIT-MAGIC-COOKIE-1 in a private Xauthority file
  (FamilyWild, outside the profile directory, so saved profiles never contain it). Chrome
  gets it through `XAUTHORITY`. Other local users cannot connect to the display.
- Chrome on the private display gets no session bus (`DBUS_SESSION_BUS_ADDRESS` points at
  a socket that cannot exist, and `GTK_USE_PORTAL=0`). Through the user's bus its file
  chooser would go to `xdg-desktop-portal`, which draws the dialog on the user's desktop.

### Paddler browsers

A paddler's `browser:` frontmatter field names a saved browser profile (id or unique
name). Every session of the paddler starts its default browser from a copy of that
profile, with logins and installed extensions, so it needs no `browser_request_instance`
or standing approval. The reference resolves when a session spawns, and an unknown,
ambiguous or other-driver profile fails the spawn. The Browser pane lists it as the
default browser's source. Each session gets its own copy, so state that must exist once
per host, such as a single extension connection, needs a paddler whose sessions do not
overlap (a `persistent` session policy).

### Standing approvals (auto-approve)

A session can pre-approve browser-instance requests that start from a given saved profile,
or from a fresh profile (`profileId: ""`). The human adds one with **Always allow** on a
request card (`resolve_browser_instance` with `always: true`) or from the Browser pane's
**Auto-approve** menu (`set_browser_grant`).

Matching requests open without a card. A `fresh` or `saved_profile` request needs a grant
for exactly that source. A `user_choice` request is answered only when the session has
exactly one grant. A grant stops applying while the session has 6 or more additional
browsers open, and such requests go back to the human. If an auto-approved browser fails
to launch, the request also falls back to the human.

Grants are per session and durable: each change appends a `browser_instance_grants` event
holding the full list, and the newest one wins. Window mode is not part of a grant.

## Deferred

- **VNC/desktop fallback** for OS-level needs (native file pickers, dialogs, extensions,
  non-browser apps) — only if CDP screencast proves insufficient.
- **Shared profile / cross-agent logins** (log in once, many agents reuse).
- **Persisted browser sessions** across restart.
