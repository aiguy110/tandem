import { useState } from 'react';
import { useStore } from '../../store';
import type { AttentionItem } from '../../wire';
import { renderMarkdown } from '../../markdown';
import { handleCodeCopyClick } from './TranscriptMarkdown';

// The session's open request_attention items, docked at the bottom of the
// transcript. The rail card shows only a title and a short summary; this panel
// shows the agent's full markdown message, then Tandem's note on how the
// request clears. Collapsible like the annotation tray, expanded by default.
// A request that a later turn has outlived shrinks to one line.
const attentionPanelExpanded = new Map<string, boolean>();

export function AttentionPanel({ sessionId, requests }: { sessionId: string; requests: AttentionItem[] }) {
  const [expanded, setExpanded] = useState(() => attentionPanelExpanded.get(sessionId) ?? true);
  const toggle = () => {
    attentionPanelExpanded.set(sessionId, !expanded);
    setExpanded(!expanded);
  };
  const [opened, setOpened] = useState<Record<string, boolean>>({});
  const detailsOf = (request: AttentionItem) => request.details as { body?: string; stale?: boolean } | undefined;
  const isShrunk = (request: AttentionItem) => !!detailsOf(request)?.stale && !opened[request.id];
  // Stale requests are one line each, so they need no header to fold them.
  const allStale = requests.every((request) => detailsOf(request)?.stale);
  const label = requests.length === 1 ? 'Attention requested' : `Attention requested (${requests.length})`;
  return (
    <div className={`attention-panel${expanded ? ' open' : ''}`}>
      {!allStale && (
        <button type="button" className="attention-panel-header" aria-expanded={expanded} onClick={toggle}>
          <span className="task-list-chevron" aria-hidden="true">›</span>
          <span>{label}</span>
        </button>
      )}
      {(expanded || allStale) && (
        <div className="attention-panel-body">
          {requests.map((request) => {
            const details = detailsOf(request);
            const body = details?.body || request.message || '';
            const shrunk = isShrunk(request);
            return (
              <div className="attention-request" key={request.id}>
                <AttentionRequestHead
                  id={request.id}
                  title={request.title}
                  stale={details?.stale ? { open: !shrunk, toggle: () => setOpened((prev) => ({ ...prev, [request.id]: shrunk })) } : undefined}
                />
                <div hidden={shrunk}>
                  {body && <div className="attention-request-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(body) }} onClick={handleCodeCopyClick} />}
                </div>
              </div>
            );
          })}
          {requests.some((request) => !isShrunk(request)) && (
            <div className="attention-panel-note">
              Tandem: your next message to this session (prompt, steer, or aside) clears {requests.length === 1 ? 'this request' : 'these requests'}. Reply below; a queued reply reaches the agent after its current turn.
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function AttentionRequestHead({ id, title, stale }: { id: string; title: string; stale?: { open: boolean; toggle: () => void } }) {
  const act = useStore((s) => s.actOnSystemNotification);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const dismiss = async () => {
    setBusy(true);
    setError('');
    const result = await act(id, 'dismiss');
    // On success the feed drops the request and this unmounts.
    if (result.error) {
      setError(result.error);
      setBusy(false);
    }
  };
  return (
    <>
      <div className="attention-request-head">
        {stale ? (
          <button type="button" className="attention-request-stale" aria-expanded={stale.open} title={title} onClick={stale.toggle}>Still waiting: {title}</button>
        ) : (
          <div className="attention-request-title">{title}</div>
        )}
        <button type="button" className="btn ghost" disabled={busy} title="Clear this request without answering" aria-label={`Dismiss: ${title}`} onClick={() => void dismiss()}>Dismiss</button>
      </div>
      {error && <div className="attention-request-error" role="alert">{error}</div>}
    </>
  );
}
