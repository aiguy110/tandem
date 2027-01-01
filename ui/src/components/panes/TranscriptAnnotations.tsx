import { useMemo, useRef, useState } from 'react';
import type { AckResult } from '../../store';
import type { Annotation } from '../../wire';
import { usesSoftKeyboard } from '../../mobile';
import type { TranscriptItem } from './transcriptProjection';
import { MentionTextarea } from './TranscriptMentionCompletion';

// A captured, in-progress selection: the anchor row it resolved to plus the
// selection's client rect (for positioning the floating Comment button /
// popover). docs/transcript-annotations.md "Selection capture".
export interface SelectionAnchor {
  seq: number;
  role: string;
  quote: string;
  rect: { top: number; left: number; width: number; height: number };
  // Offsets in the annotatable transcript row. These make the selection
  // independently recoverable from the popup, rather than relying on a quote
  // search that could choose the wrong repeated text after a refresh.
  range?: { start: number; end: number };
}

export interface CommentDraft {
  id: string;
  anchor: SelectionAnchor;
  position: { top: number; left: number };
  text: string;
}

const COMMENT_DRAFTS_STORAGE_KEY = 'tandem.annotationCommentDrafts';

export function draftID(anchor: SelectionAnchor) {
  const range = anchor.range;
  return `${anchor.seq}:${anchor.role}:${range?.start ?? -1}:${range?.end ?? -1}:${anchor.quote}`;
}

function parseCommentDraft(value: unknown): CommentDraft | null {
  if (!value || typeof value !== 'object') return null;
  const { anchor, position, text } = value as Record<string, unknown>;
  if (!anchor || typeof anchor !== 'object' || !position || typeof position !== 'object' || typeof text !== 'string') return null;
  const selection = anchor as Record<string, unknown>;
  const box = position as Record<string, unknown>;
  if (
    typeof selection.seq !== 'number' || typeof selection.role !== 'string' || typeof selection.quote !== 'string' ||
    !selection.rect || typeof selection.rect !== 'object' || typeof box.top !== 'number' || typeof box.left !== 'number'
  ) return null;
  const rect = selection.rect as Record<string, unknown>;
  if (typeof rect.top !== 'number' || typeof rect.left !== 'number' || typeof rect.width !== 'number' || typeof rect.height !== 'number') return null;
  const range = selection.range;
  const validRange = range && typeof range === 'object' && typeof (range as Record<string, unknown>).start === 'number' && typeof (range as Record<string, unknown>).end === 'number'
    ? { start: (range as Record<string, number>).start, end: (range as Record<string, number>).end }
    : undefined;
  const parsedAnchor = { seq: selection.seq, role: selection.role, quote: selection.quote, rect: { top: rect.top, left: rect.left, width: rect.width, height: rect.height }, range: validRange };
  return { id: typeof (value as Record<string, unknown>).id === 'string' ? (value as Record<string, string>).id : draftID(parsedAnchor), anchor: parsedAnchor, position: { top: box.top, left: box.left }, text };
}

export function readCommentDrafts(sessionId: string): CommentDraft[] {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(COMMENT_DRAFTS_STORAGE_KEY) ?? '{}');
    if (!saved || typeof saved !== 'object') return [];
    const drafts = (saved as Record<string, unknown>)[sessionId];
    // v0.9.11 stored one object. Read it as a one-item list so existing local
    // drafts continue to work when upgrading to independently editable boxes.
    const candidates = Array.isArray(drafts) ? drafts : [drafts];
    return candidates.map(parseCommentDraft).filter((draft): draft is CommentDraft => draft !== null);
  } catch {
    return [];
  }
}

export function writeCommentDrafts(sessionId: string, commentDrafts: CommentDraft[]) {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(COMMENT_DRAFTS_STORAGE_KEY) ?? '{}');
    const savedDrafts = saved && typeof saved === 'object' ? saved as Record<string, unknown> : {};
    if (commentDrafts.length) savedDrafts[sessionId] = commentDrafts;
    else delete savedDrafts[sessionId];
    localStorage.setItem(COMMENT_DRAFTS_STORAGE_KEY, JSON.stringify(savedDrafts));
  } catch {
    // Draft persistence is best effort: private-mode or quota failures must
    // never prevent someone from adding an annotation.
  }
}

// A quote can point to either a pending annotation in the review tray or a
// citation chip in an already-sent user message.  Keeping the target as a DOM
// id lets the source highlight work for both without giving persisted prompt
// blocks a UI-only identifier.
export interface QuoteLink {
  quote: string;
  targetId: string;
}

function annotationTargetId(id: string) {
  return `annotation-${id}`;
}

export function citationTargetId(seq: number, index: number) {
  return `citation-${seq}-${index}`;
}

export function useAnnotationLinks(transcriptItems: TranscriptItem[], annotations: Annotation[]) {
  // Which annotation anchors still resolve to a rendered row (vs. "context
  // unavailable" — compaction, etc.).
  const knownSeqs = useMemo(() => {
    const set = new Set<number>();
    for (const it of transcriptItems) {
      if (it.kind === 'user' || it.kind === 'message' || it.kind === 'thought') set.add(it.seq);
    }
    return set;
  }, [transcriptItems]);
  const quoteLinksBySeq = useMemo(() => {
    const links = new Map<number, QuoteLink[]>();
    const add = (seq: number, link: QuoteLink) => links.set(seq, [...(links.get(seq) ?? []), link]);
    for (const annotation of annotations) add(annotation.seq, { quote: annotation.quote, targetId: annotationTargetId(annotation.id) });
    for (const item of transcriptItems) {
      if (item.kind !== 'user') continue;
      item.blocks.forEach((block, index) => {
        if (block.type === 'quote') add(block.refSeq, { quote: block.quote, targetId: citationTargetId(item.seq, index) });
      });
    }
    return links;
  }, [annotations, transcriptItems]);
  return { knownSeqs, quoteLinksBySeq };
}

// Markdown is rendered as HTML, so a quote may span several text nodes. Split
// those nodes at every quoted-range boundary and attach all links that cover
// each resulting fragment. This preserves the existing markdown DOM while
// making the exact source text clickable. Re-run from the pristine React DOM
// whenever the row's text or links change.
export function applyQuoteHighlights(container: HTMLElement, links: QuoteLink[]) {
  // Only re-merge text where a previous pass split it. Normalizing the whole
  // container would also merge adjacent React-owned text nodes (e.g. `Loading
  // {name}…`), and React then crashes with a removeChild NotFoundError the next
  // time it updates them.
  const unwrappedParents = new Set<Node>();
  for (const mark of Array.from(container.querySelectorAll('.annotation-quote-highlight'))) {
    if (mark.parentNode) unwrappedParents.add(mark.parentNode);
    mark.replaceWith(...Array.from(mark.childNodes));
  }
  for (const parent of unwrappedParents) parent.normalize();
  if (links.length === 0) return;

  const walker = document.createTreeWalker(container, NodeFilter.SHOW_TEXT, {
    acceptNode: (candidate) =>
      candidate.parentElement?.closest('[data-quote-ignore]') ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  const nodes: { node: Text; start: number; end: number }[] = [];
  let text = '';
  let node: Text | null;
  while ((node = walker.nextNode() as Text | null)) {
    const start = text.length;
    text += node.data;
    nodes.push({ node, start, end: text.length });
  }

  const ranges = links.flatMap((link) => {
    const start = text.indexOf(link.quote);
    return start < 0 ? [] : [{ start, end: start + link.quote.length, targetId: link.targetId }];
  });
  if (ranges.length === 0) return;

  for (const { node: textNode, start, end } of nodes) {
    const overlapping = ranges.filter((range) => range.start < end && range.end > start);
    if (overlapping.length === 0) continue;
    const cuts = new Set<number>([0, textNode.data.length]);
    for (const range of overlapping) {
      cuts.add(Math.max(0, range.start - start));
      cuts.add(Math.min(textNode.data.length, range.end - start));
    }
    const boundaries = [...cuts].sort((a, b) => a - b);
    const fragment = document.createDocumentFragment();
    for (let i = 0; i < boundaries.length - 1; i++) {
      const from = boundaries[i];
      const to = boundaries[i + 1];
      const part = textNode.data.slice(from, to);
      const targets = overlapping
        .filter((range) => range.start < start + to && range.end > start + from)
        .map((range) => range.targetId);
      if (targets.length === 0) {
        fragment.append(part);
      } else {
        const mark = document.createElement('span');
        mark.className = 'annotation-quote-highlight';
        mark.dataset.annotationTargets = targets.join('|');
        mark.textContent = part;
        fragment.append(mark);
      }
    }
    textNode.replaceWith(fragment);
  }
}

// Whether the document's (non-empty) selection touches `el`.
export function selectionWithin(el: Element | null): boolean {
  const sel = window.getSelection();
  if (!el || !sel || sel.isCollapsed || sel.rangeCount === 0) return false;
  return sel.getRangeAt(0).intersectsNode(el);
}

// Walks up from a Selection's anchorNode to the nearest annotatable row
// (stamped with data-seq by Row, above). Text nodes aren't Elements, so start
// from the parent when needed.
function closestRow(node: Node | null): HTMLElement | null {
  if (!node) return null;
  const el = node.nodeType === Node.ELEMENT_NODE ? (node as Element) : node.parentElement;
  return (el?.closest('[data-seq]') as HTMLElement | null) ?? null;
}

const ANNOTATION_QUOTE_MAX = 2048;

export function readSelectionAnchor(transcript: HTMLDivElement | null): SelectionAnchor | null {
  const sel = window.getSelection();
  if (!sel || sel.isCollapsed || sel.rangeCount === 0) return null;
  const text = sel.toString().trim();
  if (!text) return null;
  // A drag that starts in row padding or between rows anchors outside any
  // row; fall back to the other end of the selection.
  const rowEl = closestRow(sel.anchorNode) ?? closestRow(sel.focusNode);
  if (!rowEl || !rowEl.dataset.seq || !transcript?.contains(rowEl)) return null;
  const seq = Number(rowEl.dataset.seq);
  const role = rowEl.dataset.role ?? 'assistant';
  // A still-streaming message row is commentable too: Row holds its rendered
  // markdown while the selection is inside it (see `selectionWithin`).
  const rect = sel.getRangeAt(0).getBoundingClientRect();
  if (rect.width === 0 && rect.height === 0) return null;
  const range = sel.getRangeAt(0);
  let offsets: { start: number; end: number } | undefined;
  try {
    // A Range's endpoints can be element boundaries as well as text nodes;
    // clone the row prefix instead of assuming either form. The offsets are
    // retained with the draft so its exact source range is recoverable.
    const beforeStart = document.createRange();
    beforeStart.selectNodeContents(rowEl);
    beforeStart.setEnd(range.startContainer, range.startOffset);
    const beforeEnd = document.createRange();
    beforeEnd.selectNodeContents(rowEl);
    beforeEnd.setEnd(range.endContainer, range.endOffset);
    offsets = { start: beforeStart.toString().length, end: beforeEnd.toString().length };
  } catch {
    // The quote remains a valid annotation anchor when a browser supplies a
    // selection endpoint it will not let us serialize.
  }
  return {
    seq,
    role,
    quote: text.length > ANNOTATION_QUOTE_MAX ? text.slice(0, ANNOTATION_QUOTE_MAX) : text,
    rect: { top: rect.top, left: rect.left, width: rect.width, height: rect.height },
    range: offsets,
  };
}

function visibleViewport() {
  const viewport = window.visualViewport;
  return {
    top: viewport?.offsetTop ?? 0,
    left: viewport?.offsetLeft ?? 0,
    width: viewport?.width ?? window.innerWidth,
    height: viewport?.height ?? window.innerHeight,
  };
}

export function mobilePopoverPosition() {
  const viewport = visibleViewport();
  const width = Math.min(360, viewport.width - 24);
  return { top: viewport.top + 8, left: viewport.left + (viewport.width - width) / 2 };
}

export function CommentPopover({ sessionId, draft, autoFocus, onChange, onCancel, onAdd }: {
  sessionId: string;
  draft: CommentDraft;
  autoFocus: boolean;
  onChange: (change: Partial<Pick<CommentDraft, 'position' | 'text'>>) => void;
  onCancel: () => void;
  onAdd: () => void;
}) {
  const dragOffset = useRef<{ x: number; y: number } | null>(null);
  return (
    <div className="annotation-popover" style={draft.position}>
      <div
        className="annotation-popover-quote annotation-popover-drag-handle"
        title="Drag to move comment"
        onPointerDown={(e) => {
          dragOffset.current = { x: e.clientX - draft.position.left, y: e.clientY - draft.position.top };
          e.currentTarget.setPointerCapture(e.pointerId);
          e.preventDefault();
        }}
        onPointerMove={(e) => {
          const offset = dragOffset.current;
          if (!offset) return;
          const popover = e.currentTarget.parentElement;
          const viewport = visibleViewport();
          const width = popover?.offsetWidth ?? 260;
          const height = popover?.offsetHeight ?? 160;
          const gutter = 8;
          onChange({ position: {
            top: Math.min(Math.max(e.clientY - offset.y, viewport.top + gutter), Math.max(viewport.top + gutter, viewport.top + viewport.height - height - gutter)),
            left: Math.min(Math.max(e.clientX - offset.x, viewport.left + gutter), Math.max(viewport.left + gutter, viewport.left + viewport.width - width - gutter)),
          } });
        }}
        onPointerUp={(e) => {
          dragOffset.current = null;
          if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
        }}
        onPointerCancel={() => { dragOffset.current = null; }}
      >
        &ldquo;{previewText(draft.anchor.quote, 160)}&rdquo;
      </div>
      <MentionTextarea
        sessionId={sessionId}
        autoFocus={autoFocus}
        rows={2}
        placeholder="Add a comment…"
        value={draft.text}
        onValueChange={(text) => onChange({ text })}
        onKeyDown={(e) => {
          if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing && !usesSoftKeyboard()) {
            e.preventDefault();
            onAdd();
          }
        }}
      />
      <div className="annotation-popover-actions">
        <button type="button" onClick={onCancel}>Cancel</button>
        <button type="button" className="btn primary" onClick={onAdd}>Add</button>
      </div>
    </div>
  );
}

// The pending-annotation review tray, rendered above PromptBar (visual
// precedent: the queued-prompts tray in PromptBar below). Annotations are
// daemon-owned; edits/removes just send the WS message and wait for the
// `annotations` broadcast to update this list. The tray collapses like the
// task list and caps its height at a draggable fraction of the transcript
// area (half by default) so a long review never covers the conversation.
const ANNOTATION_TRAY_FRACTION_KEY = 'tandem.annotationTrayMaxFraction';
const ANNOTATION_TRAY_DEFAULT_FRACTION = 0.5;
const ANNOTATION_TRAY_MIN_FRACTION = 0.1;
const ANNOTATION_TRAY_MAX_FRACTION = 0.9;
const annotationTrayExpanded = new Map<string, boolean>();

// Whole percents keep the stored value and the inline style readable.
function clampTrayFraction(value: number) {
  return Math.round(Math.min(ANNOTATION_TRAY_MAX_FRACTION, Math.max(ANNOTATION_TRAY_MIN_FRACTION, value)) * 100) / 100;
}

function loadTrayFraction() {
  const saved = Number(localStorage.getItem(ANNOTATION_TRAY_FRACTION_KEY));
  return saved > 0 ? clampTrayFraction(saved) : ANNOTATION_TRAY_DEFAULT_FRACTION;
}

function saveTrayFraction(value: number) {
  if (value === ANNOTATION_TRAY_DEFAULT_FRACTION) localStorage.removeItem(ANNOTATION_TRAY_FRACTION_KEY);
  else localStorage.setItem(ANNOTATION_TRAY_FRACTION_KEY, String(value));
}

export function AnnotationTray({
  sessionId,
  annotations,
  knownSeqs,
  onJump,
  onUpdate,
  onRemove,
}: {
  sessionId: string;
  annotations: Annotation[];
  knownSeqs: Set<number>;
  onJump: (seq: number, targetId: string) => boolean;
  onUpdate: (sessionId: string, id: string, comment: string) => Promise<AckResult>;
  onRemove: (sessionId: string, id: string) => Promise<AckResult>;
}) {
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editText, setEditText] = useState('');
  const [expanded, setExpanded] = useState(() => annotationTrayExpanded.get(sessionId) ?? true);
  const [fraction, setFraction] = useState(loadTrayFraction);
  const trayRef = useRef<HTMLDivElement>(null);

  const toggle = () => {
    annotationTrayExpanded.set(sessionId, !expanded);
    setExpanded(!expanded);
  };
  const commitFraction = (value: number) => {
    const next = clampTrayFraction(value);
    setFraction(next);
    saveTrayFraction(next);
  };
  // Dragging the top edge up grows the cap; measured against the transcript
  // area (the tray's parent) so the cap tracks window resizes.
  const startResize = (event: React.PointerEvent<HTMLDivElement>) => {
    const tray = trayRef.current;
    const area = tray?.parentElement?.getBoundingClientRect().height;
    if (!tray || !area) return;
    event.preventDefault();
    const handle = event.currentTarget;
    handle.setPointerCapture(event.pointerId);
    const startY = event.clientY;
    const startHeight = tray.getBoundingClientRect().height;
    let next = fraction;
    const move = (e: PointerEvent) => {
      next = clampTrayFraction((startHeight + startY - e.clientY) / area);
      setFraction(next);
    };
    const end = () => {
      handle.removeEventListener('pointermove', move);
      handle.removeEventListener('pointerup', end);
      handle.removeEventListener('pointercancel', end);
      saveTrayFraction(next);
    };
    handle.addEventListener('pointermove', move);
    handle.addEventListener('pointerup', end);
    handle.addEventListener('pointercancel', end);
  };

  const startEdit = (a: Annotation) => {
    setEditingId(a.id);
    setEditText(a.comment);
  };
  const saveEdit = async () => {
    if (!editingId) return;
    await onUpdate(sessionId, editingId, editText.trim());
    setEditingId(null);
    setEditText('');
  };

  return (
    <div
      ref={trayRef}
      className={`annotation-tray${expanded ? ' open' : ''}`}
      style={expanded ? { maxHeight: `${Math.round(fraction * 100)}%` } : undefined}
    >
      {expanded && (
        <div
          className="annotation-tray-resize"
          role="separator"
          aria-label="Resize annotations panel"
          aria-orientation="horizontal"
          aria-valuemin={ANNOTATION_TRAY_MIN_FRACTION * 100}
          aria-valuemax={ANNOTATION_TRAY_MAX_FRACTION * 100}
          aria-valuenow={Math.round(fraction * 100)}
          tabIndex={0}
          title="Drag to resize; double-click to reset"
          onPointerDown={startResize}
          onDoubleClick={() => commitFraction(ANNOTATION_TRAY_DEFAULT_FRACTION)}
          onKeyDown={(event) => {
            if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return;
            event.preventDefault();
            commitFraction(fraction + (event.key === 'ArrowUp' ? 0.05 : -0.05));
          }}
        />
      )}
      <button type="button" className="annotation-tray-header" aria-expanded={expanded} onClick={toggle}>
        <span className="task-list-chevron" aria-hidden="true">›</span>
        <span>Annotations ({annotations.length})</span>
      </button>
      {expanded && <div className="annotation-tray-body">
      {annotations.map((a) => {
        const available = knownSeqs.has(a.seq);
        const editing = editingId === a.id;
        return (
          <div className={`annotation-row${editing ? ' editing' : ''}`} id={annotationTargetId(a.id)} key={a.id}>
            <div
              className={`annotation-snippet${available ? '' : ' unavailable'}`}
              onClick={() => available && onJump(a.seq, annotationTargetId(a.id))}
              title={available ? 'Jump to source' : 'Context unavailable'}
            >
              <span className={`annotation-quote${available ? '' : ' unavailable'}`}>
                {available ? <>&ldquo;{previewText(a.quote, 90)}&rdquo;</> : 'context unavailable'}
              </span>
              {!editing && a.comment && <span className="annotation-comment">{a.comment}</span>}
            </div>
            {editing ? (
              <div className="annotation-edit">
                <MentionTextarea
                  sessionId={sessionId}
                  rows={2}
                  autoFocus
                  value={editText}
                  onValueChange={setEditText}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing && !usesSoftKeyboard()) {
                      e.preventDefault();
                      void saveEdit();
                    }
                  }}
                />
                <div className="annotation-edit-actions">
                  <button type="button" onClick={() => void saveEdit()}>Save</button>
                  <button type="button" onClick={() => setEditingId(null)}>Cancel</button>
                </div>
              </div>
            ) : (
              <div className="annotation-actions">
                <button type="button" onClick={() => startEdit(a)} title="Edit comment" aria-label="Edit annotation">Edit</button>
                <button type="button" onClick={() => void onRemove(sessionId, a.id)} title="Remove annotation" aria-label="Remove annotation">×</button>
              </div>
            )}
          </div>
        );
      })}
      </div>}
    </div>
  );
}

// Truncates for compact display (citation chips, tray snippets) — the full
// text is still sent/stored; this is purely a rendering affordance.
export function previewText(text: string, max: number): string {
  return text.length > max ? `${text.slice(0, max - 1)}…` : text;
}
