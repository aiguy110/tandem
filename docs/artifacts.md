# Artifacts

An artifact is a rendered document an agent publishes for the user: free-form
HTML or a PDF. The user sees it in the chat as a scaled-down preview card (live
for HTML, the first page for a PDF), can open it on its own full-window page
(and navigate back to the chat), and can download it as a single file.

The content decides the type: a file that starts with `%PDF-` is a PDF, and
anything else must be UTF-8 HTML. An artifact keeps its type across revisions.

## Agent-facing MCP tools (`tandem-artifacts`)

Declared for every ACP agent (`tandem mcp-artifacts`, see
`internal/browser/mcp.go`) with `TANDEM_CONTROL_URL`, `TANDEM_TOKEN`,
`TANDEM_AGENT_ID` and `TANDEM_WORKSPACE_CWD`.

| Tool | Arguments | Result |
|---|---|---|
| `artifact_publish` | exactly one of `path` (HTML or PDF file, absolute or workspace-relative) or `html` (string); `title?`, `filename?`; `artifactId?` to add a revision to an existing artifact, `baseRevision?` to refuse the update if a newer revision exists | the revision: `{artifactId, revision, revisionNumber, type, title, filename, mimeType, size, contentSha256, sessionId, sourcePath?, createdAt, status: "published", note}` |
| `artifact_list` | `query?`, `limit?` | `{artifacts: [revision + sessionName]}`: latest revision of every artifact on this host, newest first |
| `artifact_revisions` | `artifactId` | `{artifactId, revisions}` newest first |
| `artifact_read` | `artifactId`, `revision?` (default latest), `path?` | `{revision, content}`; with `path` the document is written to that workspace file and `content` omitted. A PDF needs `path` |
| `artifact_docs` | `guide?` | Markdown guidance (`internal/artifactsmcp/docs.go`): rendering environment, sandbox limits, design advice, and the list of guides. With `guide`, a task playbook from `internal/artifactsmcp/guides.go` |

Guides:

- `paper-explainer` — converting/summarizing a white paper, spec, or plan as a
  "scrollytelling" explainer: one figure (often a sequence diagram) pinned at
  the top of the view, whose elements are highlighted, annotated, added, or
  animated by a pure `setStep(n)` as the step text below scrolls past.

The MCP subprocess runs on the agent's host, so it reads and writes `path`
arguments itself and POSTs to `POST /internal/artifacts/{publish,list,revisions,read}`
with the agent's session ID. The daemon never touches agent-supplied paths.
Agents only see artifacts on their own host.

An artifact published from a [sandbox](sandboxes.md#artifacts) is marked `private`, along with its
later revisions: only the owning paddler's sessions and scripts can list, read or revise it through
these tools. Its document is static (`internal/artifacts/confine.go`). Browsers show it like any
other. Sandboxed sessions cannot publish PDFs, because Tandem cannot limit what a downloaded one
loads.

## Revisions and storage

- Every artifact is a line of revisions in a bare git repository,
  `$TANDEM_HOME/artifacts.git` (`internal/artifacts/repo.go`). Each artifact is
  the ref `refs/artifacts/<artifactId>` (`art-<16 hex>`); each revision is a
  commit on it whose tree holds the document as `index.html` and whose message
  is the title plus the revision metadata as JSON (`revisionNumber`, `title`,
  `filename`, `size`, `contentSha256`, publishing `sessionId`, `createdAt`,
  …). Only plumbing (`hash-object`, `mktree`, `commit-tree`, `update-ref` with
  the expected old value) is used, so writers share no work tree and an update
  is a compare-and-swap. The tree entry is named `index.html` for PDFs too.
  Limit: 10 MB per revision.
- Session publishes normally append an `artifact` event with the revision
  metadata. A chat card previews exactly that revision; old cards don't
  change. Approved automation scripts can publish without a chat card.
  A failed transcript announcement does not undo a saved revision.
- Browsers fetch a revision from
  `GET /api/agents/<session>/artifacts/<artifactId>/<revision>` (bearer token).
  The session only routes the request: a federated session's artifacts live in
  its host's repository and are fetched over the tunnel
  (`get_artifact_revision`). Responses carry `Content-Security-Policy: sandbox`
  and `Content-Disposition: attachment`, and cache as immutable.
- Artifacts published before revisions existed have events without
  `revision` whose `artifactId` is the SHA-256 of the document, stored as a
  session asset (`GET /api/agents/<session>/assets/<artifactId>`). On boot the
  daemon imports each into the repository as a one-revision artifact under
  that same ID, so they appear in the gallery and agents can revise them; the
  old events are left alone and still fetch the asset.

## UI

- `ui/src/artifacts.ts` — route helpers, a small immutable-content cache, and
  the iframe sandbox flags.
- `ui/src/components/ArtifactView.tsx` — `ArtifactCard` (transcript preview: the
  page rendered at 1280×800 and CSS-scaled to the card, inert, lazily loaded
  when scrolled near) and `ArtifactPage` (full window).
- The full page is the hash route
  `#/artifact/<sessionId>/<artifactId>[/<revision>]`, pushed
  onto browser history so Back (button, Esc, or the browser's own) returns to
  the chat. A hash route keeps the relative-base UI bundle loadable on reload.
  The page overlays the still-mounted app, so the chat is exactly as left.
- Artifacts render via `srcdoc` in a sandboxed iframe without
  `allow-same-origin`: scripts run with an opaque origin and cannot reach the
  bearer token in localStorage, cookies, or the app DOM. The preview allows
  only scripts; the full page also allows forms, modals, popups and downloads.
- PDFs are drawn by pdf.js (`ui/src/components/PdfView.tsx`, loaded only when a
  PDF is on screen) in the app's own page, on phones too: scrolling pages, zoom
  (buttons, pinch, Ctrl+wheel), selectable text and links. Document scripts and
  forms are off. A password-protected PDF can only be downloaded.
  `ui/scripts/copy-wasm.mjs` copies the character maps, fonts and image decoders
  pdf.js fetches into `public/pdfjs/`.
- The full page and dashboards add `<base href="about:srcdoc">` when rendering
  (never to the stored or downloaded file), so `#anchor` links scroll instead of
  navigating the frame to Tandem. Documents with their own `<base href>` or
  protocol-relative (`//host/…`) URLs are left as authored.

## Review and proposals

Use **Review** in the full-page artifact header to comment on the displayed
revision. Select document text and use **Quote selection**, or type a section
or figure label. Quotes are optional. Add multiple comments and use **Send
feedback** to deliver them as one prompt to the session that published that
revision, even if another session published an earlier revision. If the agent
is busy, the normal prompt queue applies. A closed or read-only session cannot
receive feedback. Unsent comments stay in the open view until you leave it
or switch revisions; they are not synced across devices.

Review lives in Tandem's UI, not in the artifact. An HTML artifact's sandboxed frame can only
supply selected text on request; it cannot submit feedback or choose a session.
Previews, downloads, and pinned dashboards do not get a review panel.

The bundled [`make-proposal` skill](../internal/agentskills/make-proposal/SKILL.md)
teaches agents to publish proposals as reviewable HTML artifacts, with diagrams,
interactive examples where useful, and a static alternative to motion. Invoke it
using your agent's skill syntax, or ask it to make a proposal.

## Gallery

"Artifacts Gallery" in the command palette (`artifacts.gallery`) opens
`ui/src/components/ArtifactsGallery.tsx`: the latest revision of every
artifact on every readable host (`list_artifacts`, see `docs/ws-protocol.md`),
newest first, as lazily loaded preview tiles with a fuzzy title/session filter
(Enter opens the top match). An artifact opens on the usual full page over the
gallery; Back returns to it.

## Dashboards

New artifacts published from a paddler session or a script acting for a
paddler (`wake.agentProfile: paddler:<slug>`) belong to that paddler. Only
the owner can update or pin them. A paddler can pin one with
`tandem-paddlers.dashboard_set {artifactId}`, or unpin with an empty ID.
Open **Dashboard** from the paddler's menu. It shows the current revision and
can read collections without a session. A paddler on another host opens the
same way: its host checks the pin and serves the reads, writes and session
starts, subject to that host's federation access policy (reads need `view`,
writes `operate`, session starts `admin`). A paddler with nothing pinned
shows **Dashboard (none pinned)…** instead, which offers to send the paddler
an editable quick-send message asking it to build, publish, and pin one.

The `dashboard/v1` bridge is available only in the pinned view. See
`artifact_docs` for the `postMessage` API. It can read the owner's private
collections and other paddlers' shared ones. It can also `put`, `patch` and
`delete` documents in the owner's own collections (never another paddler's),
with the same arguments, `ifRevision` guard, results and `collection_changed`
events as the collection tools, and without a confirmation dialog so it works
for checkboxes. Its `spawn` action asks to start a new session of the owning paddler
with a prompt the dashboard composes. Tandem never starts it silently: a
dialog shows the paddler, the editable prompt, and an editable lowercase
kebab-case name suggestion if the dashboard supplied a title. Once confirmed,
Tandem shows **Creating session**, **Submitting prompt**, and **Prompt queued**
as they happen. A definite failure preserves the edits; if Tandem can't
confirm the outcome, check the session list before starting another.
The daemon starts sessions only for the current pin and revision. After success,
the dashboard stays open with **Open session**, unless its `spawn` request sets
`autoOpen: true`. Both paths open normal chat with **Back to dashboard**.
`open_session` follows a session link in the same Tandem tab. For an open
session, chat includes **Back to dashboard**. Pass the dashboard host's session
ID. Keep a normal session URL on links for modified clicks and non-Tandem viewers.
`asks` lists the open `request_attention` cards, permissions and forms of the
dashboard host's sessions, leaving out those the user hid with a reminder. It also returns
`openTurns`, the sessions with a finished turn the user has not read, answered or dismissed.
`respond_permission` and `respond_form` only open Tandem's own dialog with the
request as it was asked, and that dialog ignores its buttons for the first half
second. A page can therefore neither answer a request nor change what the user
reads. Any pinned dashboard can use these.
Only HTML can be pinned. Pin trusted, preferably self-contained HTML: scripts run in
the dashboard can read and transmit any collection data and requests made available to it.
Artifacts, including the HTML of pinned dashboards, are readable independently
of the bridge, so don't bake private collection values into published HTML.
Downloads and historical revisions cannot use the bridge.

See the [dashboard cookbook](../internal/agentskills/tandem/references/cookbook.md#6-dashboards-over-collections)
for publishing and pinning, and the [roadmap recipe](../internal/agentskills/tandem/references/cookbook.md#7-working-through-a-roadmap)
for a dashboard with subscription usage and dispatch pause markers.

A dashboard's URL is `#/dashboard/<slug>`, or `#/dashboard/<hostId>/<slug>` for another host's
paddler. It can end in `?<params>`, which Tandem passes to the page unread, so a link can say
what to highlight. The page gets them when it loads, and over the bridge when the user
follows another link while it is open. They stay in the address, so a reload passes them again.

The parent side of the bridge is `ui/src/dashboardBridge.ts`. The Telegram dashboard page
([channels.md § Dashboards](channels.md#dashboards)) uses it too, without `spawn`,
`open_session` or the request actions.

## Revision picker

The full page's header has a revision picker (`list_artifact_revisions`)
labelled `rev N · time · session`. Choosing one replaces the route's revision
without a new history entry, so Back still returns to the chat or gallery the
page was opened from. A pre-revision link (no revision in the route) is
matched to its revision by `contentSha256`.

Choose **Compare** to render two revisions side by side (PDFs have no Inline view). It starts with the
previous revision when available; the comparison picker can choose a different
one. Review the selected revision after leaving Compare; Download still
downloads the revision in the main picker.

**Inline** highlights added and edited blocks in the newer rendering
and shows removed blocks in the older rendering. Switch between Before and
After to inspect a changed figure. Mark individual prose blocks and figures
with unique, non-nested `data-tandem-diff` slugs, and keep each slug across
revisions. The view tracks these blocks, not the output of arbitrary scripts
or changes to the rest of the page. Use side-by-side for unmarked artifacts
or changes outside marked blocks.
