import { useEffect, useMemo, useState } from 'react';
import { createPortal } from 'react-dom';
import { isLocalHost, useStore } from '../../store';
import type { AckResult, SessionView } from '../../store';
import type { ImageAssetRef, PromptBlock, QuickSendAttachment } from '../../wire';
import { storedToken } from '../../ws/client';
import { readableHosts } from '../../messaging';
import { fuzzyFilterFields } from '../../fuzzy';
import { filterQuickSendTargets, orderQuickSendTargets, quickSendFilesError, quickSendTargets, uploadQuickSendFile } from '../../quickSend';
import type { QuickSendTarget } from '../../quickSend';
import { usesSoftKeyboard } from '../../mobile';

function assetUrl(sessionId: string, assetId: string): string {
  return `/api/agents/${encodeURIComponent(sessionId)}/assets/${encodeURIComponent(assetId)}`;
}

export function TranscriptImage({ block }: { block: Extract<PromptBlock, { type: 'image' }> }) {
  const sessionId = useStore((s) => s.focusedId);
  const [src, setSrc] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    if (!sessionId) return;
    const controller = new AbortController();
    let objectUrl: string | null = null;
    void fetch(assetUrl(sessionId, block.assetId), {
      headers: storedToken() ? { Authorization: `Bearer ${storedToken()}` } : {},
      signal: controller.signal,
    })
      .then((response) => {
        if (!response.ok) throw new Error(`asset fetch failed (${response.status})`);
        return response.blob();
      })
      .then((blob) => {
        objectUrl = URL.createObjectURL(blob);
        setSrc(objectUrl);
      })
      .catch((error: unknown) => {
        if (!(error instanceof DOMException && error.name === 'AbortError')) setFailed(true);
      });
    return () => {
      controller.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [sessionId, block.assetId]);

  if (failed) return <div className="transcript-image-failed" data-quote-ignore>{`Image unavailable: ${block.name ?? 'attachment'}`}</div>;
  if (!src) return <div className="transcript-image-loading" data-quote-ignore>{`Loading ${block.name ?? 'image'}…`}</div>;
  return <img className="transcript-image" src={src} alt={block.name ?? 'Uploaded image'} />;
}

// The daemon prefixes a session's first prompt with Tandem guidance; editing
// shows only what the user typed (the daemon re-adds the framing).
const SESSION_PREAMBLE = /^## Tandem session\n\n[\s\S]*?\n\n## User task\n\n/;

function editableText(blocks: PromptBlock[]): string {
  return blocks.filter((b) => b.type === 'text').map((b) => (b.type === 'text' ? b.text : '')).join('\n\n').replace(SESSION_PREAMBLE, '');
}

// Replace a message's text while keeping its images and quote citations.
function withEditedText(blocks: PromptBlock[], text: string): PromptBlock[] {
  const out: PromptBlock[] = [];
  let placed = false;
  for (const block of blocks) {
    if (block.type !== 'text') out.push(block);
    else if (!placed) {
      placed = true;
      if (text) out.push({ type: 'text', text });
    }
  }
  if (!placed && text) out.push({ type: 'text', text });
  return out;
}

export type MenuImage = { src: string; name: string };

// Sends a sent user message on to another session as a new prompt. Images are
// authorized per session, so each one is copied into the target's assets
// (content-addressed, so no second copy on disk). Quote citations point at
// this session's transcript, so they go as the text the agent saw.
export async function sendMessageTo(sourceId: string, targetId: string, blocks: PromptBlock[]): Promise<AckResult> {
  const token = storedToken();
  const auth: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {};
  let copied: PromptBlock[];
  try {
    copied = await Promise.all(blocks.map(async (block): Promise<PromptBlock> => {
      if (block.type !== 'image') return { type: 'text', text: forwardedText(block) };
      const source = await fetch(assetUrl(sourceId, block.assetId), { headers: auth });
      if (!source.ok) throw new Error(`Could not read ${block.name ?? 'image'} (${source.status}).`);
      const upload = await fetch(`/api/agents/${encodeURIComponent(targetId)}/assets`, {
        method: 'POST',
        headers: {
          ...auth,
          'Content-Type': block.mimeType,
          'X-File-Name': encodeURIComponent(block.name ?? 'image'),
          'X-Store-Image-Asset': 'true',
        },
        body: await source.blob(),
      });
      const body = await upload.json().catch(() => null) as { asset?: ImageAssetRef; error?: string } | null;
      if (!upload.ok || !body?.asset) throw new Error(body?.error ?? `Image upload failed (${upload.status}).`);
      return { type: 'image', assetId: body.asset.assetId, mimeType: body.asset.mimeType, name: block.name };
    }));
  } catch (err) {
    console.warn('Copying message to another session failed', { sourceId, targetId, err });
    return { error: err instanceof Error ? err.message : 'Could not copy the message.' };
  }
  copied = copied.filter((block) => block.type !== 'text' || block.text);
  if (copied.length === 0) return { error: 'This message has nothing to send.' };
  return useStore.getState().prompt(targetId, copied, { keepDraft: true });
}

// A forwarded message's text: the session preamble dropped, a quote spelled out.
function forwardedText(block: Exclude<PromptBlock, { type: 'image' }>): string {
  if (block.type === 'text') return block.text.replace(SESSION_PREAMBLE, '');
  return `> [${block.role}] "${block.quote}"\n  ${block.comment}`;
}

// Queues a copy of a user message in a paddler's inbox as a quick send
// (delivered to its primary session; held while the paddler is paused). Text
// blocks are joined in order; images become attachments.
export async function sendMessageToPaddler(sourceId: string, target: QuickSendTarget, blocks: PromptBlock[]): Promise<AckResult> {
  const text = blocks.flatMap((block) => (block.type === 'image' ? [] : [forwardedText(block).trim()])).filter(Boolean).join('\n\n');
  const images = blocks.filter((block): block is Extract<PromptBlock, { type: 'image' }> => block.type === 'image');
  if (!text && images.length === 0) return { error: 'This message has nothing to send.' };
  const token = storedToken();
  const auth: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {};
  const hostId = isLocalHost(target.hostId) ? undefined : target.hostId;
  const attachments: QuickSendAttachment[] = [];
  try {
    const files = await Promise.all(images.map(async (block) => {
      const source = await fetch(assetUrl(sourceId, block.assetId), { headers: auth });
      if (!source.ok) throw new Error(`Could not read ${block.name ?? 'image'} (${source.status}).`);
      return new File([await source.blob()], block.name ?? 'image', { type: block.mimeType });
    }));
    const problem = quickSendFilesError(files);
    if (problem) return { error: problem };
    for (const file of files) attachments.push(await uploadQuickSendFile(file, hostId, () => {}));
  } catch (err) {
    console.warn('Copying message to a paddler failed', { sourceId, target: target.key, err });
    return { error: err instanceof Error ? err.message : 'Could not copy the message.' };
  }
  const result = await useStore.getState().quickSend(target, text, attachments);
  if (!result.error) useStore.getState().showToast(`Queued for ${target.name}`);
  return result;
}

function downloadImage(image: MenuImage) {
  const link = document.createElement('a');
  link.href = image.src;
  link.download = image.name || 'image';
  document.body.appendChild(link);
  link.click();
  link.remove();
}

// The async Clipboard API reliably accepts only image/png, so re-encode other
// formats through a canvas first.
async function copyImage(image: MenuImage) {
  if (!navigator.clipboard?.write || typeof ClipboardItem === 'undefined') throw new Error('Clipboard unavailable (needs a secure context).');
  const blob = await fetch(image.src).then((response) => response.blob());
  const png = blob.type === 'image/png' ? blob : await toPng(blob);
  await navigator.clipboard.write([new ClipboardItem({ 'image/png': png })]);
}

async function toPng(blob: Blob): Promise<Blob> {
  const bitmap = await createImageBitmap(blob);
  const canvas = document.createElement('canvas');
  canvas.width = bitmap.width;
  canvas.height = bitmap.height;
  canvas.getContext('2d')?.drawImage(bitmap, 0, 0);
  bitmap.close();
  return new Promise((resolve, reject) => canvas.toBlob((out) => (out ? resolve(out) : reject(new Error('Image conversion failed.'))), 'image/png'));
}

export function UserMessageMenu({ position, image, sessionId, onClose, onEdit, onFork, onSendTo, onSendToPaddler }: {
  position: { x: number; y: number };
  image?: MenuImage;
  sessionId: string;
  onClose: () => void;
  onEdit?: () => void;
  onFork?: () => Promise<AckResult>;
  onSendTo?: (targetId: string) => Promise<AckResult>;
  onSendToPaddler?: (target: QuickSendTarget) => Promise<AckResult>;
}) {
  const [forking, setForking] = useState(false);
  const [error, setError] = useState('');
  const [picking, setPicking] = useState<'session' | 'paddler' | null>(null);
  const [query, setQuery] = useState('');
  const [sending, setSending] = useState<string | null>(null);
  const sessions = useStore((s) => s.sessions);
  const order = useStore((s) => s.order);
  const hosts = useStore((s) => s.hosts);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const recent = useStore((s) => s.quickSendPrefs?.recent);
  const targets = useMemo(() => {
    const live = order.map((id) => sessions[id]).filter((s): s is SessionView => !!s && s.id !== sessionId && s.adapter === 'acp');
    return fuzzyFilterFields(query, live, (s) => [[s.name, 3], [s.workspace.repo, 1], [s.hostName ?? '', 1]]);
  }, [order, sessions, sessionId, query]);
  const paddlerTargets = useMemo(
    () => (picking === 'paddler' ? filterQuickSendTargets(query, orderQuickSendTargets(quickSendTargets(hosts, paddlersByHost), recent)) : []),
    [picking, query, hosts, paddlersByHost, recent],
  );
  useEffect(() => {
    if (picking !== 'paddler') return;
    // The local list arrives on connect; federated hosts' are read on open.
    const st = useStore.getState();
    for (const host of readableHosts(st.hosts)) {
      if (!host.local && !isLocalHost(host.id)) st.refreshPaddlers(host.id);
    }
  }, [picking]);
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onClose();
    };
    window.addEventListener('pointerdown', onClose);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', onClose);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [onClose]);
  const send = (targetId: string) => {
    if (!onSendTo || sending) return;
    setSending(targetId);
    setError('');
    void onSendTo(targetId).then((result) => {
      if (result.error) setError(result.error);
      else onClose();
    }).finally(() => setSending(null));
  };
  const sendToPaddler = (target: QuickSendTarget) => {
    if (!onSendToPaddler || sending) return;
    setSending(target.key);
    setError('');
    void onSendToPaddler(target).then((result) => {
      if (result.error) setError(result.error);
      else onClose();
    }).finally(() => setSending(null));
  };
  if (picking === 'paddler') {
    return createPortal(
      <div
        className="session-context-menu send-to-menu"
        style={{ left: Math.min(position.x, window.innerWidth - 280), top: Math.max(8, Math.min(position.y, window.innerHeight - 380)) }}
        role="menu"
        aria-label="Send to paddler"
        onPointerDown={(event) => event.stopPropagation()}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && paddlerTargets[0]) {
            event.preventDefault();
            sendToPaddler(paddlerTargets[0]);
          }
        }}
      >
        <input
          className="send-to-filter"
          autoFocus={!usesSoftKeyboard()}
          placeholder="Send to paddler…"
          aria-label="Filter paddlers"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        <div className="send-to-list">
          {paddlerTargets.length === 0 && <div className="send-to-empty">No paddlers.</div>}
          {paddlerTargets.map((target) => (
            <button key={target.key} type="button" role="menuitem" disabled={sending !== null} onClick={() => sendToPaddler(target)}>
              <span className="send-to-name">{sending === target.key ? `Sending to ${target.name}…` : target.name}{target.paused ? ' (paused)' : ''}</span>
              <span className="send-to-host">{target.hostLabel}</span>
            </button>
          ))}
        </div>
        {error && <div className="session-rename-error">{error}</div>}
      </div>,
      document.body,
    );
  }
  if (picking === 'session') {
    return createPortal(
      <div
        className="session-context-menu send-to-menu"
        style={{ left: Math.min(position.x, window.innerWidth - 280), top: Math.max(8, Math.min(position.y, window.innerHeight - 380)) }}
        role="menu"
        aria-label="Send to session"
        onPointerDown={(event) => event.stopPropagation()}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && targets[0]) {
            event.preventDefault();
            send(targets[0].id);
          }
        }}
      >
        <input
          className="send-to-filter"
          autoFocus={!usesSoftKeyboard()}
          placeholder="Send to session…"
          aria-label="Filter sessions"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        <div className="send-to-list">
          {targets.length === 0 && <div className="send-to-empty">No other sessions.</div>}
          {targets.map((target) => (
            <button key={target.id} type="button" role="menuitem" disabled={sending !== null} onClick={() => send(target.id)}>
              <span className={`dot ${target.status}`} aria-hidden="true" />
              <span className="send-to-name">{sending === target.id ? `Sending to ${target.name}…` : target.name}</span>
              {target.hostName && <span className="send-to-host">{target.hostName}</span>}
            </button>
          ))}
        </div>
        {error && <div className="session-rename-error">{error}</div>}
      </div>,
      document.body,
    );
  }
  return createPortal(
    <div
      className="session-context-menu"
      style={{ left: position.x, top: position.y }}
      role="menu"
      aria-label="Message actions"
      onPointerDown={(event) => event.stopPropagation()}
      onClick={(event) => event.stopPropagation()}
    >
      {image && (
        <>
          <button type="button" role="menuitem" onClick={() => { downloadImage(image); onClose(); }}>
            Download image
          </button>
          <button type="button" role="menuitem" onClick={() => {
            setError('');
            void copyImage(image).then(onClose, (err: unknown) => setError(err instanceof Error ? err.message : 'Copy failed.'));
          }}>
            Copy image
          </button>
        </>
      )}
      {onEdit && (
        <button type="button" role="menuitem" title="Rewrite this message in a new session forked from just before it" onClick={onEdit}>
          Edit…
        </button>
      )}
      {onFork && (
        <button type="button" role="menuitem" disabled={forking} title="New session with the conversation through this message's turn" onClick={() => {
          setForking(true);
          setError('');
          void onFork().then((result) => {
            if (result.error) setError(result.error);
            else onClose();
          }).finally(() => setForking(false));
        }}>
          {forking ? 'Forking…' : 'Fork from here'}
        </button>
      )}
      {onSendTo && (
        <button type="button" role="menuitem" title="Send this exact message as a new prompt to another session" onClick={() => { setError(''); setPicking('session'); }}>
          Send to session…
        </button>
      )}
      {onSendToPaddler && (
        <button type="button" role="menuitem" title="Queue this message in a paddler's inbox for its primary session" onClick={() => { setError(''); setPicking('paddler'); }}>
          Send to paddler…
        </button>
      )}
      {error && <div className="session-rename-error">{error}</div>}
    </div>,
    document.body,
  );
}

export function UserMessageEditor({ blocks, onSubmit, onCancel }: {
  blocks: PromptBlock[];
  onSubmit: (blocks: PromptBlock[]) => Promise<AckResult>;
  onCancel: () => void;
}) {
  const [text, setText] = useState(() => editableText(blocks));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const edited = withEditedText(blocks, text.trim() ? text : '');
  const submit = () => {
    if (sending || edited.length === 0) return;
    setSending(true);
    setError('');
    void onSubmit(edited).then((result) => {
      if (result.error) setError(result.error);
      else onCancel();
    }).finally(() => setSending(false));
  };
  return (
    <div className="ev user user-edit">
      <textarea
        autoFocus
        value={text}
        rows={Math.min(12, Math.max(3, text.split('\n').length))}
        onChange={(event) => setText(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'Escape') onCancel();
          else if (event.key === 'Enter' && (event.metaKey || event.ctrlKey)) submit();
        }}
      />
      <div className="user-edit-foot">
        <span>Sends in a new forked session. Files are not rewound.</span>
        <button type="button" className="btn ghost" onClick={onCancel} disabled={sending}>Cancel</button>
        <button type="button" className="btn primary" onClick={submit} disabled={sending || edited.length === 0}>
          {sending ? 'Forking…' : 'Send'}
        </button>
      </div>
      {error && <div className="session-rename-error">{error}</div>}
    </div>
  );
}
