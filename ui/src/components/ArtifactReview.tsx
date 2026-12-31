import { useEffect, useMemo, useRef, useState } from 'react';
import { ARTIFACT_SANDBOX, artifactDocument } from '../artifactDocument';
import type { ArtifactBody } from '../artifacts';
import { useStore } from '../store';
import type { ArtifactRevisionInfo, PromptBlock } from '../wire';
import { PdfFrame } from './PdfFrame';

const SELECTION = 'tandem:artifact-selection';
const QUOTE_LIMIT = 2000;
// This script only answers a selection request. No artifact message can add
// a comment, trigger a send, or choose its destination.
const selectionReader = `<script>
window.addEventListener('message', (event) => {
  if (event.source !== window.parent || event.data?.type !== '${SELECTION}' || event.data.quote !== undefined) return;
  const quote = (window.getSelection()?.toString() ?? '').trim().slice(0, ${QUOTE_LIMIT});
  event.source.postMessage({type: '${SELECTION}', id: event.data.id, quote}, event.origin);
});
</script>`;

type Comment = { id: number; quote: string; comment: string };
const firstComment = (): Comment => ({ id: 0, quote: '', comment: '' });

export function ArtifactReview({ body, title, revision, sessionId, sessionName, open, canSend, suspended }: {
  body: ArtifactBody;
  title: string;
  revision: ArtifactRevisionInfo;
  sessionId: string;
  sessionName: string;
  open: boolean;
  canSend: boolean;
  suspended: boolean;
}) {
  const frame = useRef<HTMLIFrameElement>(null);
  const layout = useRef<HTMLDivElement>(null);
  const nextId = useRef(1);
  const nextSelection = useRef(0);
  const pending = useRef<{ id: number; row: number; timer: number } | null>(null);
  const sending = useRef(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const [error, setError] = useState('');
  const [selectionHint, setSelectionHint] = useState('');
  const [rows, setRows] = useState<Comment[]>(() => [firstComment()]);
  const prompt = useStore((s) => s.prompt);
  const connected = useStore((s) => s.conn === 'connected');
  const srcDoc = useMemo(() => body.html === undefined ? undefined : artifactDocument(body.html, selectionReader), [body.html]);

  useEffect(() => {
    if (!open || suspended) return;
    const receive = (event: MessageEvent) => {
      const request = pending.current;
      if (!request || event.source !== frame.current?.contentWindow || event.origin !== 'null' ||
          event.data?.type !== SELECTION || event.data.id !== request.id || typeof event.data.quote !== 'string') return;
      window.clearTimeout(request.timer);
      pending.current = null;
      setQuote(request.row, event.data.quote);
    };
    window.addEventListener('message', receive);
    return () => {
      window.removeEventListener('message', receive);
      if (pending.current) window.clearTimeout(pending.current.timer);
      pending.current = null;
    };
  }, [open, suspended]);

  function setQuote(id: number, text: string) {
    const quote = text.trim().slice(0, QUOTE_LIMIT).trim();
    if (quote) updateRow(id, { quote });
    setSelectionHint(quote ? '' : 'Select text in the document first, or type a reference below.');
  }

  function quoteSelection(row: number) {
    if (body.pdf) {
      // Drawn in this page, so its selection is ours to read.
      const selection = window.getSelection();
      const inside = !!selection?.anchorNode && !!layout.current?.querySelector('.pdf-view')?.contains(selection.anchorNode);
      setQuote(row, inside ? selection.toString() : '');
      return;
    }
    const target = frame.current?.contentWindow;
    if (!target) return;
    const id = ++nextSelection.current;
    if (pending.current) window.clearTimeout(pending.current.timer);
    setSelectionHint('');
    const timer = window.setTimeout(() => {
      pending.current = null;
      setSelectionHint('Could not capture text. Type or paste a reference instead.');
    }, 1000);
    pending.current = { id, row, timer };
    target.postMessage({ type: SELECTION, id }, '*'); // srcdoc has an opaque origin
  }

  async function send() {
    if (!canSend || !connected || sending.current) return;
    const blocks: PromptBlock[] = [{ type: 'text', text: `Review feedback for artifact ${revision.artifactId}, revision ${revision.revision} (rev ${revision.revisionNumber}).` }];
    for (const row of rows) {
      const comment = row.comment.trim();
      if (!comment) continue;
      const quote = row.quote.trim();
      // The artifact revision, not a transcript row, anchors this quote.
      blocks.push(quote ? { type: 'quote', refSeq: 0, role: 'artifact', quote, comment } : { type: 'text', text: comment });
    }
    if (blocks.length === 1) return;
    if (pending.current) window.clearTimeout(pending.current.timer);
    pending.current = null;
    sending.current = true;
    setBusy(true);
    setError('');
    setNotice('');
    try {
      const result = await prompt(sessionId, blocks, { keepDraft: true });
      if (result.error) {
        setError(result.error);
        return;
      }
      setRows([firstComment()]);
      setSelectionHint('');
      setNotice(result.disposition === 'queued' ? 'Feedback queued.' : 'Feedback sent.');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not send feedback.');
    } finally {
      sending.current = false;
      setBusy(false);
    }
  }

  function updateRow(id: number, change: Partial<Pick<Comment, 'quote' | 'comment'>>) {
    setRows((rows) => rows.map((row) => row.id === id ? { ...row, ...change } : row));
  }

  // Keep the draft but not the ordinary (less restricted) iframe in Compare.
  if (suspended) return null;
  return <div ref={layout} className="artifact-review-layout">
    {body.pdf ? <PdfFrame pdf={body.pdf} title={title} /> : <iframe ref={frame} title={title} sandbox={ARTIFACT_SANDBOX} srcDoc={srcDoc} />}
    {open && <aside className="artifact-review" aria-label="Review artifact">
      <div className="artifact-review-heading">
        <strong>Review · rev {revision.revisionNumber}</strong>
        <span>To {sessionName}</span>
      </div>
      <fieldset disabled={busy}>
        {rows.map((row, i) => <div className="artifact-review-comment" key={row.id}>
          <div className="artifact-review-actions">
            <button type="button" onMouseDown={(event) => event.preventDefault()} onClick={() => quoteSelection(row.id)}>Quote selection</button>
            {rows.length > 1 && <button type="button" aria-label={`Remove comment ${i + 1}`} onClick={() => setRows((rows) => rows.filter((item) => item.id !== row.id))}>Remove</button>}
          </div>
          <label>Quote or section (optional)
            <textarea rows={2} maxLength={QUOTE_LIMIT} value={row.quote} onChange={(event) => updateRow(row.id, { quote: event.target.value })} />
          </label>
          <label>Comment {i + 1}
            <textarea rows={3} maxLength={8000} value={row.comment} onChange={(event) => updateRow(row.id, { comment: event.target.value })} />
          </label>
        </div>)}
        <div className="artifact-review-actions">
          <button type="button" onClick={() => { const id = nextId.current++; setRows((rows) => [...rows, { id, quote: '', comment: '' }]); }}>Add comment</button>
          <button type="button" onClick={() => void send()} disabled={!canSend || !connected || !rows.some(({ comment }) => comment.trim())}>{busy ? 'Sending…' : 'Send feedback'}</button>
        </div>
      </fieldset>
      {selectionHint && <div role="status">{selectionHint}</div>}
      {!canSend ? <div role="status">The publishing session is unavailable or read-only.</div> : !connected && <div role="status">Reconnect to send feedback.</div>}
      {error && <div className="artifact-review-error" role="alert">{error}</div>}
      {notice && <div role="status">{notice}</div>}
    </aside>}
  </div>;
}
