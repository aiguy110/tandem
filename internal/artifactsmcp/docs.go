package artifactsmcp

// SandboxDocs precedes every artifact_docs answer in a sandboxed session. The
// limits are enforced by internal/artifacts/confine.go.
const SandboxDocs = `# You are in a sandbox: these rules override what follows

- Only HTML can be published, not PDF.
- Documents are static. Scripts, <link>, http-equiv meta tags, forms, frames
  and anything loaded from the network do not work, and <script>, <link> and
  http-equiv are refused. Put CSS in <style>, images in data: URIs or inline
  <svg>, and show every step or state on the page instead of animating it.
  Write http-equiv in text as http&#45;equiv. Ordinary links work.
- You see and can revise only your own paddler's artifacts. Agents outside your
  paddler cannot find or read them with these tools; the user can.
- File paths are paths in your container.
- Dashboards are not available.

`

// Docs is the artifact_docs tool's answer: agent-facing guidance for
// publishing artifacts. Keep it in step with docs/artifacts.md.
const Docs = `# Tandem artifacts

An artifact is a rendered document you publish for the user with artifact_publish.
It is free-form HTML or a PDF. Prefer HTML unless the user wants a PDF or the
document already is one: HTML adapts to phones and can be interactive.

## What the user sees

- In the chat: a card with the title and a live, scaled-down preview of the page
  (rendered at a 1280px-wide desktop viewport, shrunk to fit the card, and
  non-interactive). Clicking it opens the artifact.
- Full page: Back returns to Tandem, Download saves the file, and Review
  collects comments (including selected quotes) on the displayed revision.
  Send feedback delivers them as one prompt to the session that published that
  revision. Do not put a feedback form or sending code in the artifact.
- Artifacts are part of the session transcript, so they survive reloads and
  reconnects and are visible from every device.

## Publishing

- Pass exactly one of:
  - path: an HTML or PDF file (absolute, or relative to your workspace). Best for
    large or iteratively edited documents: write the file, then publish it.
  - html: the complete document as a string. Fine for small one-offs.
- title: short and specific ("Q3 latency report", not "Report").
- filename: optional download name; .html or .pdf is appended when missing.
- Without artifactId, each call creates a new artifact (a new artifactId).
- Limit: 10 MB. HTML must be UTF-8.
- Approved automation scripts can publish to the Artifacts gallery without
  posting a chat card. For a session publish, tell the user briefly what it is
  rather than pasting the HTML into your reply.

## PDFs

- artifact_publish({path: "report.pdf", title}) publishes a PDF. The content
  decides the type, not the name.
- The chat card shows the first page. The full page is a scrolling viewer with
  zoom, selectable text and working links, on phones too. Scripts and form
  fields in the PDF do not work.
- Review works as for HTML; quoting needs a PDF with a text layer, not a scan.
  Compare shows two revisions side by side only.
- An artifact keeps its type: a PDF artifact only takes PDF revisions. To
  offer both formats, publish two artifacts.
- artifact_read returns only a PDF's metadata unless you pass path.
- Password-protected PDFs can only be downloaded, not viewed.
- A PDF cannot be pinned as a dashboard.

## Revisions: finding and updating artifacts

Every artifact keeps a history of revisions. Artifacts on this host are readable
across sessions. Only its owning paddler can revise a paddler-owned artifact.

- artifact_list({query?}) finds artifacts (latest revision of each).
- artifact_revisions({artifactId}) lists an artifact's history.
- artifact_read({artifactId, revision?, path?}) fetches a revision's document;
  with path it writes the file into your workspace instead of returning it.
- To revise: artifact_read({artifactId, path}) → edit the file →
  artifact_publish({path, artifactId, baseRevision}) where baseRevision is the
  revision you read. The update is refused if a newer revision appeared in
  the meantime; read again and reapply your change.
- When the user asks to change an artifact you (or another session) already
  published, update it rather than publishing a new one, so its history stays
  in one place. Title and download name carry over unless you pass new ones.
- The gallery shows the latest revision; the full-page artifact view has a
  revision picker. Existing chat cards keep showing the revision they announced.

## Rendering environment (HTML)

- The page runs in a sandboxed iframe with an opaque origin: scripts run, but
  the page cannot read Tandem's cookies, storage, or DOM, and same-origin
  APIs (localStorage, sessionStorage, IndexedDB, cookies) fail or are
  unavailable. Keep state in memory.
- Forms, modals (alert/confirm), and links that open new tabs work. In-page
  #anchor links scroll, unless the document has its own <base href> or uses
  protocol-relative (//host/...) URLs; write https:// instead. Other links
  without target="_blank" navigate the iframe itself; prefer target="_blank"
  for external links.
- There is no access to the agent's filesystem: relative URLs (./style.css,
  img/plot.png) will NOT resolve. Make the document self-contained:
  - inline CSS in <style> and JS in <script>;
  - embed images as data: URIs or inline <svg>;
  - CDN scripts/fonts (https://...) generally load, but the user may be offline
    or behind a proxy, so inline anything essential and degrade gracefully.
- The download is the same single file, so a self-contained document also
  makes the download work anywhere.

## Paddler dashboards

Publish a new artifact from a paddler session (or an approved script whose
wake.agentProfile is paddler:<slug>) and call tandem-paddlers.dashboard_set
with its artifactId. Users open Dashboard from that local paddler's menu.
The view follows the newest revision; changing collection data does not
require a new revision. Pass an empty artifactId to unpin.

Dashboard code can read its owner's collections, including private ones, or
another paddler's shared collections, and can change its owner's own
collections. Pin only trusted HTML and scripts; an external script loaded by
the page can read, change and transmit that data. Do not put
private records in the artifact itself. Only the pinned view has a bridge;
the same HTML opened as a normal artifact or download must handle its absence.

Send one request per MessageChannel. Copy the injected
window.tandemDashboardToken to the token field and transfer the second port.
The first port receives {tandem: "dashboard/v1", result} or
{tandem: "dashboard/v1", error}. For example:

    async function dashboardRequest(op, args = {}) {
      const token = window.tandemDashboardToken;
      if (!token) throw new Error("Open this page from the paddler's Dashboard menu");
      const { port1, port2 } = new MessageChannel();
      try {
        return await new Promise((resolve, reject) => {
          const timer = op === "spawn" ? undefined :
            setTimeout(() => reject(new Error("Dashboard request timed out")), 15000);
          port1.onmessage = ({ data }) => {
            clearTimeout(timer);
            if (data.error) reject(new Error(data.error));
            else resolve(data.result);
          };
          parent.postMessage({ ...args, tandem: "dashboard/v1", token, op }, "*", [port2]);
        });
      } finally {
        port1.close();
      }
    }
    const { docs, nextCursor } = await dashboardRequest("query", {
      collection: "work", where: { status: "open" }, orderBy: "-_updatedAt"
    });

Use list (optional paddler), get (collection, id, optional paddler) or
query (collection, optional paddler, where, orderBy, limit, cursor). They
return the same results as collection_list, collection_get and collection_query.
To refresh, send op: "watch" with a separate channel, and keep its first port
open. It receives {tandem: "dashboard/v1", type: "changed"}; fetch again using
the reads above. Notifications carry no data and may combine several changes.
Use textContent for untrusted collection values rather than innerHTML.

Links to a dashboard can carry parameters, for example to highlight what
changed since the user last looked:

    <Tandem address>/#/dashboard/<slug>?changed=item-1&changed=item-2

Use /#/dashboard/<hostId>/<slug>?... for a paddler on another host. The page
gets everything after the ? as a string in window.tandemDashboardParams (empty
if there is none). If the user follows another link while the dashboard is
open, the page does not reload; the watch port receives
{tandem: "dashboard/v1", type: "params", params} with the new string, which is
empty for a link without parameters:

    function highlight(params) {
      const changed = new URLSearchParams(params).getAll("changed");
      // mark those rows
    }
    highlight(window.tandemDashboardParams);
    watchPort.onmessage = ({ data }) =>
      data.type === "params" ? highlight(data.params) : refresh();

Following a link identical to the open one sends nothing, so add a value that
varies (such as a time) if repeats matter. Anyone can write a link: treat
parameters as untrusted text, and never write or spawn because of one. Older
Tandem versions do not open links that have parameters. Dashboards opened from
Telegram get no parameters.

In the Tandem app, window.tandemDashboardCanOpenSession is true. In a plain
click handler, use open_session with {sessionId} (the dashboard host's session
ID) to open chat in the app without a reload. Leave the regular session URL
as the anchor href for modified clicks, Telegram and older app versions.
Do not open a session automatically just because a parameter names it.

To show what waits on the user, use asks. It returns {asks}: the open
request_attention cards, tool permissions, and forms from agents and MCP
servers, of all sessions on the dashboard's host. Each is {id, kind:
"attention", "permission" or "form", version, sessionId, sessionName, title,
message, raisedAt}; version changes with the content. It also returns
openTurns: the IDs of sessions with a finished turn the user has not read,
answered or dismissed (missing in older versions). After the first asks, the
watch port also receives {type: "asks"} when either list changes.

- respond_permission {id} and respond_form {id} open Tandem's own dialog, where
  the user reads the request and answers. The page can't choose the answer.
- An "attention" card can't be answered here: link to its session.

Both return {} once the session has the answer, or an error ("cancelled" if
the user closed the dialog). Don't time them out or resend them. Only one
Tandem dialog can be open at a time. They work only in the Tandem app; the
Telegram page and older versions reply with an error, so hide the list then.

To change the owning paddler's own collections (never another paddler's), use
put (collection, data, optional id), patch (collection, id, merge) or delete
(collection, id). Each takes an optional ifRevision and returns the same result
as collection_put, collection_patch or collection_delete. data is the whole
document, a JSON object of at most 64 KB; merge sets top-level fields and
null removes one; ifRevision applies the write only if the document is at that
revision (0: only if it does not exist yet). Writes need no confirmation, so
they suit checkboxes and inline edits. Each write publishes collection_changed
(triggers and standing intents can match it) and notifies watch, including the
page that wrote. A write error means the change was not confirmed: show it and
refetch rather than assume either outcome. Disable a control while its write
is in flight; at most 8 reads and writes can be outstanding. For example:

    checkbox.onchange = async () => {
      checkbox.disabled = true;
      try {
        await dashboardRequest("patch", {
          collection: "shopping", id: item.id,
          merge: { status: checkbox.checked ? "got" : "need" },
          ifRevision: item.revision,
        });
      } catch (e) {
        showError(e.message);
      } finally {
        checkbox.disabled = false;
        refresh();
      }
    };

Older Tandem versions reply "Invalid dashboard read" to put, patch and delete.

To start a new session of the owning paddler (with its charter, memory and
collections), send op: "spawn" with prompt (a non-empty string, at most
32 KiB of UTF-8) and optionally title (at most 200 characters; converted to
a lowercase kebab-case name suggestion). Tandem owns the confirmation and
progress; do not add another confirmation in the page. The user can edit the
prompt and name. After the prompt is queued, the iframe gets the same
{sessionId, ref} result (ref is the @session: reference). By default Tandem
stays on the dashboard with a native Open session button. Set autoOpen: true
to open chat immediately on success, with Back to dashboard.

Don't time out or automatically resend a spawn, even on error or disconnect:
Tandem may have created the session, and the user may still be editing or
correcting a failed attempt. Cancel returns an error (usually "cancelled").
Only one spawn can be outstanding at a time. Older Tandem versions can ignore
autoOpen or reply "Invalid dashboard read". Send the request from a button:

    const { sessionId, ref } = await dashboardRequest("spawn", { prompt, title, autoOpen: true });

## Making it look good

- Always start with <!doctype html>, <meta charset="utf-8">, and
  <meta name="viewport" content="width=device-width, initial-scale=1">.
- Set your own background and text colours on html/body; the iframe does not
  inherit Tandem's theme. A neutral light page or a deliberate dark page both
  work; support prefers-color-scheme if you like.
- Design for widths from ~360px (phone) to wide desktop: use max-width
  containers, flex/grid, and responsive units. The chat preview shows the top
  of a 1280x800 viewport, so put a clear title and the key content first.
- Prefer system font stacks (system-ui, -apple-system, Segoe UI, sans-serif).
- For charts, inline SVG or a small inline script is most robust; if you use a
  charting library from a CDN, render a readable fallback if it fails to load.
- Avoid auto-playing audio, infinite heavy animations, and huge DOMs (the
  preview runs your scripts too).

## Good uses

Reports and summaries with tables or charts, visual diffs or comparisons,
interactive explorers or calculators, diagrams, mockups and UI prototypes,
rendered documentation.

## Guides

Task-specific playbooks; fetch one with artifact_docs({"guide": "<name>"}).

- paper-explainer: converting or summarizing a white paper, spec, design doc,
  or plan as a "scrollytelling" explainer: a figure (e.g. a sequence diagram)
  pinned at the top that highlights, annotates, adds, or animates elements as
  the text below scrolls. Read it whenever you are asked to explain, convert,
  or summarize a paper or document.
`
