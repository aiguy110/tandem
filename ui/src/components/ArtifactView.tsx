import { lazy, Suspense, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { useStore } from '../store';
import type { ArtifactRevisionInfo } from '../wire';
import { ARTIFACT_SANDBOX, artifactDocument } from '../artifactDocument';
import { controllableHosts, sessionRoute } from '../messaging';
import { ArtifactReview } from './ArtifactReview';
import { PdfFrame, PdfThumbnail } from './PdfFrame';
import {
  ARTIFACT_PREVIEW_SANDBOX,
  closeArtifact,
  downloadArtifact,
  formatBytes,
  knownArtifact,
  openArtifact,
  showArtifactRevision,
  useArtifactContent,
  type ArtifactContent,
  type ArtifactEvent,
  type ArtifactRoute,
} from '../artifacts';

// The preview renders the artifact at a desktop viewport and scales it down,
// so it looks like a thumbnail of the full page rather than a squeezed layout.
const PREVIEW_WIDTH = 1280;
const PREVIEW_HEIGHT = 800;

// A preview frame scaled to its width, loaded (and its scripts run) only once
// scrolled near view: transcripts and the gallery can hold many artifacts.
// Once loaded, a preview stays mounted.
function useLazyPreview() {
  const frameRef = useRef<HTMLDivElement>(null);
  const [scale, setScale] = useState(0.4);
  const [visible, setVisible] = useState(typeof IntersectionObserver === 'undefined');

  useLayoutEffect(() => {
    const el = frameRef.current;
    if (!el) return;
    const measure = () => { if (el.clientWidth > 0) setScale(el.clientWidth / PREVIEW_WIDTH); };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    const el = frameRef.current;
    if (visible || !el) return;
    const observer = new IntersectionObserver((entries) => {
      if (entries.some((entry) => entry.isIntersecting)) setVisible(true);
    }, { rootMargin: '400px' });
    observer.observe(el);
    return () => observer.disconnect();
  }, [visible]);

  return { frameRef, scale, visible };
}

// The clickable, inert thumbnail. Not a <button>: an iframe is not allowed
// inside one.
function PreviewFrame({ title, content, preview, onOpen }: {
  title: string;
  content: ArtifactContent;
  preview: ReturnType<typeof useLazyPreview>;
  onOpen: () => void;
}) {
  const { frameRef, scale } = preview;
  return (
    <div
      ref={frameRef}
      role="button"
      tabIndex={0}
      className="artifact-preview"
      style={{ height: PREVIEW_HEIGHT * scale }}
      onClick={onOpen}
      onKeyDown={(event) => {
        if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault();
          onOpen();
        }
      }}
      aria-label={`Open ${title}`}
    >
      {content.state === 'ready' && (content.pdf ? <PdfThumbnail pdf={content.pdf} /> :
        <iframe
          title={`Preview of ${title}`}
          sandbox={ARTIFACT_PREVIEW_SANDBOX}
          srcDoc={content.html}
          tabIndex={-1}
          aria-hidden="true"
          style={{ width: PREVIEW_WIDTH, height: PREVIEW_HEIGHT, transform: `scale(${scale})` }}
        />
      )}
      {content.state === 'loading' && <span className="artifact-preview-status">Loading preview…</span>}
      {content.state === 'error' && <span className="artifact-preview-status error">{content.message}</span>}
      <span className="artifact-preview-open" aria-hidden="true">Open ↗</span>
    </div>
  );
}

// Inline transcript card: title, size, and a live scaled-down preview. The
// whole preview opens the artifact page; the preview itself is inert.
export function ArtifactCard({ sessionId, artifact }: { sessionId: string; artifact: ArtifactEvent }) {
  const preview = useLazyPreview();
  const content = useArtifactContent(sessionId, artifact.artifactId, artifact.revision, preview.visible);
  const open = () => openArtifact(sessionId, artifact.artifactId, artifact.revision);
  const updated = (artifact.revisionNumber ?? 1) > 1;
  return (
    <section className="artifact-card" aria-label={`Artifact: ${artifact.title}`}>
      <header className="artifact-card-head">
        <span className="artifact-card-badge">{artifact.type === 'pdf' ? 'PDF' : 'HTML'}</span>
        <button type="button" className="artifact-card-title" onClick={open} title="Open artifact">{artifact.title}</button>
        {updated && <span className="artifact-card-rev" title={`Revision ${artifact.revisionNumber} of this artifact`}>rev {artifact.revisionNumber}</span>}
        <span className="artifact-card-meta">{formatBytes(artifact.size)}</span>
        <button
          type="button"
          className="artifact-card-download"
          disabled={content.state !== 'ready'}
          onClick={() => content.state === 'ready' && downloadArtifact(content, artifact.filename)}
          title={`Download ${artifact.filename}`}
        >
          Download
        </button>
      </header>
      <PreviewFrame title={artifact.title} content={content} preview={preview} onOpen={open} />
    </section>
  );
}

// Artifacts gallery tile: the preview above the title and where it came from.
export function ArtifactTile({ sessionId, artifact, source, onOpen }: {
  sessionId: string;
  artifact: ArtifactEvent;
  source: string;
  onOpen: () => void;
}) {
  const preview = useLazyPreview();
  const content = useArtifactContent(sessionId, artifact.artifactId, artifact.revision, preview.visible);
  const revisions = artifact.revisionNumber ?? 1;
  return (
    <li className="artifact-tile">
      <PreviewFrame title={artifact.title} content={content} preview={preview} onOpen={onOpen} />
      <div className="artifact-tile-text">
        <button type="button" className="artifact-card-title" onClick={onOpen} tabIndex={-1} title={artifact.title}>{artifact.title}</button>
        <span className="artifact-tile-meta">{[source, new Date(artifact.createdAt).toLocaleString(), revisions > 1 ? `${revisions} revisions` : formatBytes(artifact.size)].filter(Boolean).join(' · ')}</span>
      </div>
    </li>
  );
}

type CompareMode = 'side-by-side' | 'inline';

const ArtifactInlineDiff = lazy(() => import('./ArtifactInlineDiff').then((module) => ({ default: module.ArtifactInlineDiff })));

function revisionOptionLabel(rev: ArtifactRevisionInfo, latest: boolean): string {
  return `rev ${rev.revisionNumber}${latest ? ' (latest)' : ''} · ${new Date(rev.createdAt).toLocaleString()}${rev.sessionName ? ` · ${rev.sessionName}` : ''}`;
}

function ArtifactComparison({ route, primary, content, other, mode }: {
  route: ArtifactRoute;
  primary: ArtifactRevisionInfo;
  content: ArtifactContent;
  other: ArtifactRevisionInfo;
  mode: CompareMode;
}) {
  const otherContent = useArtifactContent(route.sessionId, route.artifactId, other.revision);
  const primaryIsOlder = primary.revisionNumber < other.revisionNumber;
  const older = primaryIsOlder ? primary : other;
  const newer = primaryIsOlder ? other : primary;
  const before = primaryIsOlder ? content : otherContent;
  const after = primaryIsOlder ? otherContent : content;
  const olderLabel = `Older · rev ${older.revisionNumber}`;
  const newerLabel = `Newer · rev ${newer.revisionNumber}`;

  if (mode === 'inline') {
    if (before.state === 'ready' && after.state === 'ready' && before.html !== undefined && after.html !== undefined) {
      return <Suspense fallback={<ArtifactPageStatus message="Loading inline comparison…" />}>
        <ArtifactInlineDiff
          before={before.html}
          after={after.html}
          beforeLabel={`${olderLabel}: ${older.title}`}
          afterLabel={`${newerLabel}: ${newer.title}`}
        />
      </Suspense>;
    }
    if (before.state === 'error') return <ArtifactPageStatus message={`${olderLabel}: ${before.message}`} error />;
    if (after.state === 'error') return <ArtifactPageStatus message={`${newerLabel}: ${after.message}`} error />;
    return <ArtifactPageStatus message="Loading revisions…" />;
  }

  return <div className="artifact-compare-panes">
    <ArtifactComparePane key={older.revision} label={olderLabel} title={older.title} content={before} />
    <ArtifactComparePane key={newer.revision} label={newerLabel} title={newer.title} content={after} />
  </div>;
}

function ArtifactComparePane({ label, title, content }: { label: string; title: string; content: ArtifactContent }) {
  return <section className="artifact-compare-pane" aria-label={label}>
    <header className="artifact-compare-heading"><strong>{label}</strong><span>{title}</span></header>
    <div className="artifact-compare-document">
      {content.state === 'ready'
        ? content.pdf
          ? <PdfFrame pdf={content.pdf} title={`${label}: ${title}`} />
          : <iframe title={`${label}: ${title}`} sandbox={ARTIFACT_PREVIEW_SANDBOX} srcDoc={artifactDocument(content.html)} />
        : <ArtifactPageStatus message={content.state === 'error' ? content.message : 'Loading…'} error={content.state === 'error'} />}
    </div>
  </section>;
}

function ArtifactPageStatus({ message, error = false }: { message: string; error?: boolean }) {
  return <div className={`artifact-page-status${error ? ' error' : ''}`} role={error ? 'alert' : 'status'}>{message}</div>;
}

// Full-page artifact view, shown over the app for #/artifact/<session>/<id>
// [/<revision>]. The app stays mounted underneath so Back returns to the chat
// (or gallery) exactly as it was left. The header's picker switches between
// the artifact's revisions.
export function ArtifactPage({ route }: { route: ArtifactRoute }) {
  const events = useStore((s) => s.sessions[route.sessionId]?.events);
  const liveName = useStore((s) => s.sessions[route.sessionId]?.name);
  const listRevisions = useStore((s) => s.listArtifactRevisions);
  const known = knownArtifact(route.sessionId, route.artifactId);
  const event = useMemo(() => {
    for (let i = (events?.length ?? 0) - 1; i >= 0; i--) {
      const ev = events![i].event;
      if (ev.kind === 'artifact' && ev.artifactId === route.artifactId && (!route.revision || ev.revision === route.revision)) return ev;
    }
    return known?.artifact;
  }, [events, route.artifactId, route.revision, known]);
  const [revisions, setRevisions] = useState<ArtifactRevisionInfo[] | null>(null);
  const [reviewOpen, setReviewOpen] = useState(false);
  const [compareMode, setCompareMode] = useState<CompareMode>();
  const [compareRevision, setCompareRevision] = useState<string>();
  // A session not being viewed holds only state events, not its artifacts.
  const loadHistory = useStore((s) => s.loadHistory);
  const partial = useStore((s) => !!s.sessions[route.sessionId]?.historyPartial);
  useEffect(() => {
    if (partial) loadHistory(route.sessionId);
  }, [loadHistory, partial, route.sessionId]);

  useEffect(() => {
    let live = true;
    setRevisions(null);
    listRevisions(route.sessionId, route.artifactId)
      .then((list) => { if (live) setRevisions(list); })
      // No picker for a host too old to keep revisions; the page still works.
      .catch(() => { if (live) setRevisions([]); });
    return () => { live = false; };
  }, [listRevisions, route.sessionId, route.artifactId]);

  // A pre-revision link names no revision: its document is the asset whose
  // content hash is the artifactId, which is also its first revision.
  const selectedIndex = revisions?.findIndex((rev) => route.revision
    ? rev.revision === route.revision
    : rev.contentSha256 === route.artifactId) ?? -1;
  const selected = revisions?.[selectedIndex];
  // History is newest first. Prefer the preceding revision in time; at the
  // earliest revision the only adjacent comparison is the next one.
  const adjacent = selected && (revisions?.[selectedIndex + 1] ?? revisions?.[selectedIndex - 1]);
  const other = adjacent && compareMode && (revisions?.find((rev) => rev.revision === compareRevision && rev !== selected) ?? adjacent);
  const content = useArtifactContent(route.sessionId, route.artifactId, route.revision);
  // Inline comparison reads HTML. An artifact keeps its type across revisions.
  const isPdf = content.state === 'ready' && !!content.pdf;
  const title = selected?.title ?? event?.title ?? 'Artifact';
  const filename = selected?.filename ?? event?.filename ?? `artifact-${route.artifactId.slice(0, 8)}.${isPdf ? 'pdf' : 'html'}`;
  const size = selected?.size ?? event?.size;
  const createdAt = selected?.createdAt ?? event?.createdAt;
  const by = selected ? selected.sessionName : liveName ?? known?.sessionName;
  // The route's session only identifies the artifact's host. A later revision
  // may have been published by a different session on that host.
  const { hostId } = sessionRoute({ id: route.sessionId });
  const publisherId = selected && (hostId ? `fed~${hostId}~${selected.sessionId}` : selected.sessionId);
  const publisher = useStore((s) => publisherId ? s.sessions[publisherId] : undefined);
  const canReviewHost = useStore((s) => !hostId || controllableHosts(s.hosts).some((host) => host.id === hostId));

  return (
    <ArtifactPageSurface
      title={title}
      filename={filename}
      content={content}
      meta={[by, size !== undefined && formatBytes(size), createdAt !== undefined && new Date(createdAt).toLocaleString()].filter(Boolean).join(' · ')}
      header={<>
        {revisions && revisions.length > 0 && <select
          className="artifact-page-revision"
          aria-label="Revision"
          title="Show another revision"
          value={selected?.revision ?? ''}
          onChange={(e) => {
            const revision = e.target.value;
            if (!revision) return;
            if (other?.revision === revision) setCompareRevision(selected?.revision);
            showArtifactRevision(route, revision);
          }}
        >
          {!selected && <option value="">This version</option>}
          {revisions.map((rev, i) => (
            <option key={rev.revision} value={rev.revision}>
              {revisionOptionLabel(rev, i === 0)}
            </option>
          ))}
        </select>}
        {adjacent && <button
          type="button"
          className="artifact-page-back"
          aria-pressed={!!other}
          onClick={() => {
            setCompareMode(other ? undefined : 'side-by-side');
            setCompareRevision(other ? undefined : adjacent.revision);
          }}
        >Compare</button>}
        {other && <select
          className="artifact-page-revision"
          aria-label="Compare with revision"
          value={other.revision}
          onChange={(e) => setCompareRevision(e.target.value)}
        >
          {revisions?.map((rev, i) => rev !== selected && (
            <option key={rev.revision} value={rev.revision}>{revisionOptionLabel(rev, i === 0)}</option>
          ))}
        </select>}
        {other && !isPdf && <div className="artifact-compare-mode" role="group" aria-label="Comparison view">
          <button type="button" className="artifact-page-back" aria-pressed={compareMode === 'side-by-side'} onClick={() => setCompareMode('side-by-side')}>Side by side</button>
          <button type="button" className="artifact-page-back" aria-pressed={compareMode === 'inline'} onClick={() => setCompareMode('inline')}>Inline</button>
        </div>}
        {selected && !other && <button type="button" className="artifact-page-back" aria-pressed={reviewOpen} disabled={content.state !== 'ready'} onClick={() => setReviewOpen((open) => !open)}>Review</button>}
      </>}
      frame={selected && publisherId && content.state === 'ready' ? <ArtifactReview
        key={selected.revision}
        body={content}
        title={title}
        revision={selected}
        sessionId={publisherId}
        sessionName={publisher?.name ?? selected.sessionName ?? selected.sessionId}
        open={reviewOpen}
        canSend={!!publisher && canReviewHost}
        suspended={!!other}
      /> : undefined}
      comparison={other && selected && compareMode ? <ArtifactComparison
        route={route}
        primary={selected}
        content={content}
        other={other}
        mode={isPdf ? 'side-by-side' : compareMode}
      /> : undefined}
    />
  );
}

// Shared chrome for full-page artifacts. Only dashboard frames receive a dashboard
// capability; previews and revision history never do.
export function ArtifactPageSurface({ title, filename, content, meta, header, frame, comparison, active = true }: {
  active?: boolean;
  title: string;
  filename?: string;
  content: ArtifactContent;
  meta?: string;
  header?: ReactNode;
  frame?: ReactNode;
  comparison?: ReactNode;
}) {
  const backRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (active) backRef.current?.focus();
  }, [active]);

  useEffect(() => {
    if (!active) return;
    const previous = document.title;
    document.title = `${title} · Tandem`;
    return () => { document.title = previous; };
  }, [active, title]);

  useEffect(() => {
    if (!active) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        closeArtifact();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [active]);

  return (
    <div className="artifact-page" role="dialog" aria-modal="true" aria-label={title}>
      <header className="artifact-page-bar">
        <button type="button" ref={backRef} className="artifact-page-back" onClick={closeArtifact} title="Back (Esc)">
          ← Back
        </button>
        <div className="artifact-page-heading">
          <span className="artifact-page-title">{title}</span>
          <span className="artifact-page-meta">{meta}</span>
        </div>
        {header}
        {filename && (
          <button
            type="button"
            className="artifact-page-download"
            disabled={content.state !== 'ready'}
            onClick={() => content.state === 'ready' && downloadArtifact(content, filename)}
            title={`Download ${filename}`}
          >
            Download
          </button>
        )}
      </header>
      <div className="artifact-page-body">
        {content.state === 'ready' && (frame ?? (!comparison && (content.pdf
          ? <PdfFrame pdf={content.pdf} title={title} />
          : <iframe title={title} sandbox={ARTIFACT_SANDBOX} srcDoc={artifactDocument(content.html)} />)))}
        {comparison ?? (content.state !== 'ready' && <ArtifactPageStatus
          message={content.state === 'error' ? content.message : 'Loading…'}
          error={content.state === 'error'}
        />)}
      </div>
    </div>
  );
}
