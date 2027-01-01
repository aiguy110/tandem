import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { subagentActive, useStore } from '../../store';
import type { AckResult, DraftAttachment, PromptProgress } from '../../store';
import type { PromptBlock, QueuedPrompt, SubagentInfo } from '../../wire';
import { storedToken } from '../../ws/client';
import { canAdminHost, sessionRoute, splitSessionId } from '../../messaging';
import { usesSoftKeyboard } from '../../mobile';
import { AttachmentMenu } from '../AttachmentMenu';
import { HeldMessages, useHeldMessages } from '../HeldMessages';
import { AD_HOC_PEER_TOKEN, findBareAdHocPeer, waitsForInvite } from '../../adHocPeer';
import { SkillText } from './TranscriptMarkdown';
import { blocksText, queuedUserBlocks, QueuedPromptPreview } from './TranscriptMessages';
import { useMentionCompletion } from './TranscriptMentionCompletion';

const SEND_TO_PARENT_HINT = 'Ordinary messages to a subagent only leave a quiet note for its parent; this delivers to the parent and wakes it.';

// Send-to-parent actions above a subagent child's composer: the child's latest
// reply, or (when the child takes prompts) the composer text instead — also
// Alt+Enter in the composer.
export function SubagentParentBar({ sessionId, canSendText }: { sessionId: string; canSendText: boolean }) {
  const sendToParent = useStore((s) => s.subagentSendToParent);
  const draft = useStore((s) => s.drafts[sessionId] ?? '');
  const setDraft = useStore((s) => s.setDraft);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const text = canSendText ? draft.trim() : '';
  const send = async (withText: boolean) => {
    setSending(true);
    setError(null);
    try {
      const result = await sendToParent(sessionId, withText ? text : undefined);
      if (result.error) setError(result.error);
      else if (withText) setDraft(sessionId, '');
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : 'Could not send to the parent.');
    } finally {
      setSending(false);
    }
  };
  return (
    <div className="subagent-parent-bar">
      <button type="button" className="btn" disabled={sending} title={`Send this subagent's latest reply to its parent. ${SEND_TO_PARENT_HINT}`} onClick={() => void send(false)}>
        Send result to parent
      </button>
      {text && (
        <button type="button" className="btn" disabled={sending} title={`Send the composer text to the parent instead of this subagent (Alt+Enter). ${SEND_TO_PARENT_HINT}`} onClick={() => void send(true)}>
          Send text to parent
        </button>
      )}
      {error && <div className="prompt-attachment-error" role="alert">{error}</div>}
    </div>
  );
}

const ACCEPTED_IMAGE_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);
const MAX_IMAGE_BYTES = 10 * 1024 * 1024;
const MAX_TURN_IMAGE_BYTES = 20 * 1024 * 1024;
const MAX_IMAGES = 4;
// Pastes longer than this are attached as a text file rather than inlined.
const LARGE_PASTE_CHARS = 2048;

const attachmentUploads = new Map<string, AbortController>();
const attachmentUploadKey = (sessionId: string, localId: string) => `${sessionId}\0${localId}`;

// Fit the composer to its content (or placeholder), up to its CSS max-height.
function fitPromptTextarea(el: HTMLTextAreaElement, highlight: HTMLElement | null) {
  // Ignore the button-alignment minimum while measuring. Otherwise 100%
  // retains the previous row height and a cleared draft cannot shrink.
  el.style.minHeight = '0';
  el.style.height = '0';
  const style = getComputedStyle(el);
  const maxHeight = Number.parseFloat(style.maxHeight);
  const contentHeight = el.scrollHeight + Number.parseFloat(style.borderTopWidth) + Number.parseFloat(style.borderBottomWidth);
  el.style.height = `${Math.min(contentHeight, maxHeight)}px`;
  el.style.minHeight = '';
  el.style.overflowY = contentHeight > maxHeight ? 'auto' : 'hidden';
  if (highlight) {
    highlight.scrollTop = el.scrollTop;
    highlight.scrollLeft = el.scrollLeft;
  }
}

// A sent prompt whose `@new-repo-session:` or `@new-paddler-session:` agents
// the daemon is still spawning, with its latest phase and a once-a-second
// elapsed time so a slow spawn does not look frozen.
function PromptSpawnProgress({ progress }: { progress: PromptProgress }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);
  const seconds = Math.max(0, Math.floor((now - progress.startedAt) / 1000));
  return (
    <div className="prompt-spawn-progress" role="status">
      <span className="spinner" aria-hidden="true" />
      <span className="prompt-spawn-progress-phase" title={progress.phase}>{progress.phase}</span>
      <span className="prompt-spawn-progress-elapsed">{seconds} s</span>
    </div>
  );
}

export function PromptBar({ sessionId, working, subagent }: { sessionId: string; working: boolean; subagent?: SubagentInfo }) {
  const prompt = useStore((s) => s.prompt);
  const steer = useStore((s) => s.steer);
  const holdPrompt = useStore((s) => s.holdPrompt);
  const aside = useStore((s) => s.aside);
  const setRateLimitAutoContinue = useStore((s) => s.setRateLimitAutoContinue);
  const interrupt = useStore((s) => s.interrupt);
  const removeQueuedPrompt = useStore((s) => s.removeQueuedPrompt);
  const clearPromptQueue = useStore((s) => s.clearPromptQueue);
  // Pending annotations (review tray) consumed into quote blocks on send.
  const annotations = useStore((s) => s.annotations[sessionId] ?? []);
  const clearAnnotations = useStore((s) => s.clearAnnotations);
  // Draft lives in the store (keyed by agent) so it survives the remounts that a
  // tab switch or agent switch cause.
  const text = useStore((s) => s.drafts[sessionId] ?? '');
  const setDraft = useStore((s) => s.setDraft);
  // The most recent rate-limit event is authoritative. While it is pending,
  // the ordinary composer becomes the multiline message for its wake-up.
  const scheduledRateLimitEvent = useStore((s) => {
    const events = s.sessions[sessionId]?.events ?? [];
    for (let i = events.length - 1; i >= 0; i--) {
      const event = events[i].event;
      // A prompt sent after the limit was detected (e.g. via "Send now") ends the wake-up flow.
      if (event.kind === 'user_message') return null;
      if (event.kind === 'rate_limit') return event.state === 'pending' ? event : null;
    }
    return null;
  });
  // Escape hatch: the limit may have been lifted early (e.g. a raised spend
  // cap), so let the user abandon the wake-up and prompt the agent directly.
  const [bypassedLimitId, setBypassedLimitId] = useState<string | null>(null);
  const scheduledRateLimit = scheduledRateLimitEvent && scheduledRateLimitEvent.id !== bypassedLimitId ? scheduledRateLimitEvent : null;
  const commands = useStore((s) => s.sessions[sessionId]?.commands ?? []);
  const imageSupport = useStore((s) => s.sessions[sessionId]?.imagePromptSupport ?? null);
  const asideSupport = useStore((s) => s.sessions[sessionId]?.asideSupport ?? null);
  const steeringSupport = useStore((s) => s.sessions[sessionId]?.steeringSupport ?? null);
  const turnQueuedPrompts = useStore((s) => s.sessions[sessionId]?.queuedPrompts ?? []);
  const wakePromptId = scheduledRateLimit ? `wake-${scheduledRateLimit.id}` : null;
  const queuedPrompts: QueuedPrompt[] = [
    ...(scheduledRateLimit?.enabled && scheduledRateLimit.queuedMessage ? [{
      id: wakePromptId!, blocks: [{ type: 'text' as const, text: scheduledRateLimit.queuedMessage }],
      queuedAt: new Date(scheduledRateLimit.detectedAt).toISOString(),
    }] : []),
    ...turnQueuedPrompts,
  ];
  // A federated agent's ID is namespaced by its owning host, which reads as
  // noise in a placeholder; its name is what the rail shows.
  const agentLabel = useStore((s) => subagent?.title || s.sessions[sessionId]?.name || sessionId);
  // A prompt to a running subagent child steers its current run (no queue).
  const steersChild = subagent != null && (working || subagentActive(subagent));
  const placeholder = steersChild
    ? (usesSoftKeyboard() ? `Steer the running subagent ${agentLabel}…  (use the button to steer)` : `Steer the running subagent ${agentLabel}…  (Enter to steer, Shift+Enter for newline)`)
    : scheduledRateLimit
    ? (usesSoftKeyboard() ? 'Message for the scheduled wake-up…  (use the button to schedule)' : 'Message for the scheduled wake-up…  (Enter to schedule, Shift+Enter for newline)')
    : (usesSoftKeyboard()
      ? (working ? 'Queue a follow-up…  (use the button to queue)' : `Prompt ${agentLabel}…  (use the button to send)`)
      : (working ? 'Queue a follow-up…  (Enter to queue, Shift+Enter for newline)' : `Prompt ${agentLabel}…  (Enter to send, Shift+Enter for newline)`));
  const sendToParent = useStore((s) => s.subagentSendToParent);
  const textRef = useRef<HTMLTextAreaElement>(null);
  const highlightRef = useRef<HTMLDivElement>(null);
  // The draft is shared Zustand state so it survives pane remounts. Preserve
  // the native selection across that controlled-value update; otherwise some
  // browsers collapse it to the end while the user is typing mid-prompt.
  const pendingSelectionRef = useRef<{ value: string; start: number; end: number } | null>(null);
  const attachments = useStore((s) => s.draftAttachments[sessionId] ?? []);
  const setAttachments = (update: DraftAttachment[] | ((current: DraftAttachment[]) => DraftAttachment[])) => {
    useStore.setState((state) => {
      const current = state.draftAttachments[sessionId] ?? [];
      const next = typeof update === 'function' ? update(current) : update;
      return { draftAttachments: { ...state.draftAttachments, [sessionId]: next } };
    });
  };
  const [attachmentError, setAttachmentError] = useState<string | null>(null);
  const [promptRecoveryId, setPromptRecoveryId] = useState<string>();
  const promptUnconfirmed = useStore(st => promptRecoveryId ? st.promptTimeouts[promptRecoveryId] : undefined);
  useEffect(() => {
    if (promptRecoveryId && promptUnconfirmed === false) {
      setAttachmentError(null);
      setPromptRecoveryId(undefined);
    }
  }, [promptRecoveryId, promptUnconfirmed]);

  const [dragging, setDragging] = useState(false);
  const [sending, setSending] = useState(false);
  const sendingRef = useRef(false);
  const [queuedPosition, setQueuedPosition] = useState<number | null>(null);
  const promptProgress = useStore(st => st.promptProgress[sessionId]);
  const commandsWithBtw = useMemo(() => asideSupport ? [{ name: 'btw', description: 'Ask without adding to future context', input: 'question' }, ...commands.filter((c) => c.name !== 'btw')] : commands, [asideSupport, commands]);
  const mention = useMentionCompletion({ sessionId, text, setText: (next) => setDraft(sessionId, next), inputRef: textRef, commands: commandsWithBtw });
  const { setCaret, updateCaret } = mention;
  // Prompts for this agent that wait for an invite to be redeemed.
  const hostId = useStore((s) => (s.sessions[sessionId] ? sessionRoute(s.sessions[sessionId]).hostId : undefined));
  const ownSessionId = splitSessionId(sessionId).sessionId;
  const held = useHeldMessages(hostId, useStore((s) => canAdminHost(s.hosts, hostId)));

  useLayoutEffect(() => {
    const el = textRef.current;
    if (!el) return;
    fitPromptTextarea(el, highlightRef.current);
    const pendingSelection = pendingSelectionRef.current;
    if (pendingSelection?.value === text && document.activeElement === el) {
      el.setSelectionRange(pendingSelection.start, pendingSelection.end);
      pendingSelectionRef.current = null;
    }
  }, [text, placeholder]);

  // The fitted height depends on the wrap width (the placeholder counts too):
  // measured while the pane is narrow or mid-layout, an empty composer would
  // otherwise keep a multi-line height until the next keystroke.
  useEffect(() => {
    const el = textRef.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    let width = el.clientWidth;
    const observer = new ResizeObserver(() => {
      if (el.clientWidth === width) return;
      width = el.clientWidth;
      fitPromptTextarea(el, highlightRef.current);
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, []);

  const upload = async (attachment: DraftAttachment) => {
    const controller = new AbortController();
    const uploadKey = attachmentUploadKey(sessionId, attachment.localId);
    attachmentUploads.set(uploadKey, controller);
    try {
      const token = storedToken();
      const { status, body } = await new Promise<{ status: number; body: unknown }>((resolve, reject) => {
        const request = new XMLHttpRequest();
        request.open('POST', `/api/agents/${encodeURIComponent(sessionId)}/assets`);
        request.setRequestHeader('Content-Type', attachment.file.type);
        request.setRequestHeader('X-File-Name', encodeURIComponent(attachment.file.name));
        if (attachment.file.type.startsWith('image/') && imageSupport === true) request.setRequestHeader('X-Store-Image-Asset', 'true');
        if (token) request.setRequestHeader('Authorization', `Bearer ${token}`);
        request.upload.onprogress = (event) => {
          if (!event.lengthComputable) return;
          const uploadProgress = Math.min(100, Math.round((event.loaded / event.total) * 100));
          setAttachments((current) => current.map((item) => item.localId === attachment.localId
            ? { ...item, uploadProgress }
            : item));
        };
        request.onload = () => {
          let responseBody: unknown = null;
          try { responseBody = JSON.parse(request.responseText); } catch { /* response error handled below */ }
          resolve({ status: request.status, body: responseBody });
        };
        request.onerror = () => reject(new Error('Upload failed: network error'));
        request.onabort = () => reject(new DOMException('Upload cancelled', 'AbortError'));
        controller.signal.addEventListener('abort', () => request.abort(), { once: true });
        request.send(attachment.file);
      });
      const response = { ok: status >= 200 && status < 300, status };
      const parsedBody = body as
        | { asset?: { assetId: string; mimeType: string; name?: string }; upload?: { path: string }; error?: string }
        | null;
      if (!response.ok || (!parsedBody?.upload && !parsedBody?.asset)) throw new Error(parsedBody?.error ?? `Upload failed (${response.status})`);
      const asset = parsedBody.asset && imageSupport === true ? { type: 'image' as const, ...parsedBody.asset } : undefined;
      setAttachments((current) => current.map((item) => item.localId === attachment.localId
        ? { ...item, status: 'ready', uploadProgress: 100, asset, uploadPath: parsedBody.upload?.path, error: undefined }
        : item));
    } catch (error) {
      if (error instanceof DOMException && error.name === 'AbortError') return;
      const message = error instanceof Error ? error.message : 'Upload failed';
      setAttachments((current) => current.map((item) => item.localId === attachment.localId
        ? { ...item, status: 'error', error: message }
        : item));
    } finally {
      attachmentUploads.delete(uploadKey);
    }
  };

  const addFiles = (files: File[]) => {
    setAttachmentError(null);
    if (!files.length) return;
    const images = files.filter((file) => file.type.startsWith('image/') && imageSupport === true);
    const invalid = images.find((file) => !ACCEPTED_IMAGE_TYPES.has(file.type));
    if (invalid) {
      setAttachmentError(`${invalid.name}: use PNG, JPEG, GIF, or WebP.`);
      return;
    }
    const oversized = images.find((file) => file.size > MAX_IMAGE_BYTES);
    if (oversized) {
      setAttachmentError(`${oversized.name} exceeds the 10 MiB per-image limit.`);
      return;
    }
    if (attachments.filter((attachment) => attachment.asset || (attachment.file.type.startsWith('image/') && imageSupport === true)).length + images.length > MAX_IMAGES) {
      setAttachmentError(`A prompt can contain at most ${MAX_IMAGES} images.`);
      return;
    }
    const total = attachments.filter((item) => item.file.type.startsWith('image/') && imageSupport === true).reduce((sum, item) => sum + item.file.size, 0) + images.reduce((sum, file) => sum + file.size, 0);
    if (total > MAX_TURN_IMAGE_BYTES) {
      setAttachmentError('Images exceed the 20 MiB per-prompt limit.');
      return;
    }
    const added: DraftAttachment[] = files.map((file) => ({
      localId: crypto.randomUUID(),
      file,
      previewUrl: file.type.startsWith('image/') ? URL.createObjectURL(file) : undefined,
      status: 'uploading',
      uploadProgress: 0,
    }));
    setAttachments((current) => [...current, ...added]);
    for (const attachment of added) void upload(attachment);
  };

  const removeAttachment = (localId: string) => {
    const attachment = attachments.find((item) => item.localId === localId);
    attachmentUploads.get(attachmentUploadKey(sessionId, localId))?.abort();
    if (attachment?.previewUrl) URL.revokeObjectURL(attachment.previewUrl);
    setAttachments((current) => current.filter((item) => item.localId !== localId));
    setAttachmentError(null);
  };

  const retryAttachment = (attachment: DraftAttachment) => {
    setAttachments((current) => current.map((item) => item.localId === attachment.localId
      ? { ...item, status: 'uploading', uploadProgress: 0, error: undefined }
      : item));
    void upload(attachment);
  };

  const send = async (steering = false, draft = text) => {
    if (sendingRef.current) return;
    const t = draft.trim();
    if (mention.redeemPending(draft, (next) => void sendRef.current(steering, next))) return;
    if (annotations.some((a) => findBareAdHocPeer(a.comment)) && canAdminHost(useStore.getState().hosts, hostId)) {
      setAttachmentError(`A comment names ${AD_HOC_PEER_TOKEN} without an invite. Edit the comment and choose to create or redeem one.`);
      return;
    }
    // The daemon keeps the message until the invites it mentions are redeemed,
    // then sends it as an ordinary prompt.
    const waits = waitsForInvite(t) || annotations.some((a) => waitsForInvite(a.comment));
    if (waits && /^\/btw(?:\s|$)/i.test(t)) {
      setAttachmentError('A /btw question cannot wait for an invite to be redeemed.');
      return;
    }
    const deliver = waits ? holdPrompt : steering ? steer : prompt;
    const hasAnnotations = annotations.length > 0;
    // Steering with nothing typed injects what is already waiting: the queued
    // prompts (moved out of the queue by the daemon) behind any annotations.
    const steerQueue = steering && !t && attachments.length === 0 && turnQueuedPrompts.length > 0;
    if (!t && attachments.length === 0 && !hasAnnotations && !steerQueue) return;
    if (scheduledRateLimit && !waits) {
      if (steering || attachments.length > 0 || hasAnnotations) {
        setAttachmentError('The scheduled wake-up accepts text from the prompt box only.');
        return;
      }
      sendingRef.current = true;
      setSending(true);
      try {
        const result = await setRateLimitAutoContinue(sessionId, true, t);
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else {
          setDraft(sessionId, '');
          setAttachmentError(null);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not schedule wake-up.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    if (steerQueue) {
      const quotes: PromptBlock[] = [...annotations]
        .sort((a, b) => a.seq - b.seq)
        .map((a) => ({ type: 'quote', refSeq: a.seq, role: a.role, quote: a.quote, comment: a.comment }));
      sendingRef.current = true;
      setSending(true);
      try {
        const result = await steer(sessionId, quotes, { includeQueue: true });
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else {
          setAttachmentError(null);
          if (hasAnnotations) void clearAnnotations(sessionId);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not steer queued prompts.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    if (attachments.some((attachment) => attachment.status === 'uploading')) {
      setAttachmentError('Wait for image uploads to finish.');
      return;
    }
    if (attachments.some((attachment) => attachment.status === 'error' || (!attachment.uploadPath && !attachment.asset) || (attachment.file.type.startsWith('image/') && imageSupport === true && !attachment.asset))) {
      setAttachmentError('Remove or retry failed uploads before sending.');
      return;
    }
    if (attachments.length === 0 && !hasAnnotations) {
      sendingRef.current = true;
      setSending(true);
      try {
        const btw = t.match(/^\/btw(?:\s+|$)([\s\S]*)$/i);
        const result = !steering && btw ? await aside(sessionId, btw[1].trim()) : await deliver(sessionId, t);
        if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
        else if (waits) setAttachmentError(null);
        if (result.disposition === 'queued') {
          setQueuedPosition(result.position ?? 1);
          window.setTimeout(() => setQueuedPosition(null), 2000);
        }
      } catch (error) {
        setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
      } finally {
        sendingRef.current = false;
        setSending(false);
      }
      return;
    }
    // Consumed annotations become one `quote` block each, in transcript/seq
    // order, ahead of any trailing free-text block (docs/transcript-annotations.md
    // "Sending flow"). Quote blocks alone (no text, no attachments) are valid.
    const blocks: PromptBlock[] = [...annotations]
      .sort((a, b) => a.seq - b.seq)
      .map((a) => ({ type: 'quote', refSeq: a.seq, role: a.role, quote: a.quote, comment: a.comment }));
    if (t) blocks.push({ type: 'text', text: t });
    blocks.push(...attachments.flatMap((attachment) => attachment.asset ? [attachment.asset] : []));
    const uploaded = attachments.flatMap((attachment) => attachment.uploadPath ? [attachment.uploadPath] : []);
    if (uploaded.length > 0) blocks.push({ type: 'text', text: `Tandem saved these uploaded files: ${uploaded.join(', ')}. Read or use them as needed.` });
    sendingRef.current = true;
    setSending(true);
    let result: AckResult;
    try {
      result = await deliver(sessionId, blocks);
    } catch (error) {
      setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
      return;
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
    if (result.error) {
      setAttachmentError(result.error);
      setPromptRecoveryId(result.recoveryId);
      return;
    }
    for (const attachment of attachments) if (attachment.previewUrl) URL.revokeObjectURL(attachment.previewUrl);
    setAttachments([]);
    setAttachmentError(null);
    if (hasAnnotations) void clearAnnotations(sessionId);
    if (result.disposition === 'queued') {
      setQueuedPosition(result.position ?? 1);
      window.setTimeout(() => setQueuedPosition(null), 2000);
    }
  };

  // A send that an invite dialog interrupted continues with the current state.
  const sendRef = useRef(send);
  sendRef.current = send;

  // Alt+Enter on a subagent child: the text goes to the parent instead,
  // waking it (SubagentParentBar's "Send text to parent").
  const sendTextToParent = async () => {
    const t = text.trim();
    if (sendingRef.current || !t) return;
    if (waitsForInvite(t) || findBareAdHocPeer(t)) {
      setAttachmentError(`Text for the parent cannot name ${AD_HOC_PEER_TOKEN}. Prompt the parent directly instead.`);
      return;
    }
    sendingRef.current = true;
    setSending(true);
    try {
      const result = await sendToParent(sessionId, t);
      if (result.error) setAttachmentError(result.error);
      else {
        setDraft(sessionId, '');
        setAttachmentError(null);
      }
    } catch (error) {
      setAttachmentError(error instanceof Error ? error.message : 'Could not send to the parent.');
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
  };

  const canSubmit = !!text.trim() || attachments.length > 0 || annotations.length > 0;
  const uploadsPending = attachments.some((item) => item.status === 'uploading');

  const editQueuedPrompt = async (queued: QueuedPrompt, blocks: PromptBlock[]) => {
    if (text.trim() || attachments.length > 0) {
      setAttachmentError('Send or clear the current draft before editing a queued prompt.');
      return;
    }
    if (blocks.some((block) => block.type === 'image')) {
      setAttachmentError('Queued prompts with images cannot be edited yet.');
      return;
    }
    const result = queued.id === wakePromptId ? {} : await removeQueuedPrompt(sessionId, queued.id);
    if (result.error) {
      setAttachmentError(result.error);
      setPromptRecoveryId(result.recoveryId);
      return;
    }
    fillDraft(blocksText(blocks, '\n\n'));
  };

  const fillDraft = (draft: string) => {
    setDraft(sessionId, draft);
    setAttachmentError(null);
    requestAnimationFrame(() => {
      const el = textRef.current;
      if (!el) return;
      el.focus();
      el.setSelectionRange(draft.length, draft.length);
      setCaret(draft.length);
    });
  };

  return (
    <div
      className={`prompt-bar${dragging ? ' dragging' : ''}`}
      onDragEnter={(e) => { if (e.dataTransfer.types.includes('Files')) { e.preventDefault(); setDragging(true); } }}
      onDragOver={(e) => { if (e.dataTransfer.types.includes('Files')) e.preventDefault(); }}
      onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
      onDrop={(e) => {
        e.preventDefault();
        setDragging(false);
        addFiles(Array.from(e.dataTransfer.files));
      }}
    >
      {mention.popup}
      {attachments.length > 0 && (
        <div className="prompt-attachments">
          {attachments.map((attachment) => (
            <div className={`prompt-attachment ${attachment.status}`} key={attachment.localId}>
              {attachment.previewUrl ? <img src={attachment.previewUrl} alt="" /> : <span className="attachment-file-icon" aria-hidden="true">▤</span>}
              <div className="attachment-meta">
                <span title={attachment.file.name}>{attachment.file.name}</span>
                {attachment.status === 'uploading' ? <>
                  <small>Uploading… {attachment.uploadProgress ?? 0}%</small>
                  <progress value={attachment.uploadProgress ?? 0} max="100" aria-label={`Uploading ${attachment.file.name}: ${attachment.uploadProgress ?? 0}%`} />
                </> : <small>{attachment.status === 'error' ? attachment.error : 'Ready'}</small>}
              </div>
              {attachment.status === 'error' && <button type="button" onClick={() => retryAttachment(attachment)} title="Retry upload">↻</button>}
              <button type="button" onClick={() => removeAttachment(attachment.localId)} title={`Remove ${attachment.file.name}`}>×</button>
            </div>
          ))}
        </div>
      )}
      {attachmentError && <div className="prompt-attachment-error">{attachmentError}</div>}
      {promptProgress && <PromptSpawnProgress progress={promptProgress} />}
      <HeldMessages
        hostId={hostId}
        messages={held.messages.filter((message) => message.sessionId === ownSessionId)}
        now={held.now}
        reload={held.reload}
        targetOf={() => ({ hostId, agent: { sessionId: ownSessionId }, name: agentLabel })}
        editing={{
          blocked: () => (text.trim() || attachments.length > 0 ? 'Send or clear the current draft before editing a waiting message.' : null),
          fill: fillDraft,
        }}
      />
      {queuedPrompts.length > 0 && (
        <div className="prompt-queue">
          <div className="prompt-queue-header">
            <span>{scheduledRateLimit ? `Wake message (${queuedPrompts.length})` : `Next up (${queuedPrompts.length})`}</span>
            {scheduledRateLimit && <small>Sent when the agent wakes.</small>}
            <span className="prompt-queue-actions">
              <button type="button" onClick={() => {
                if (scheduledRateLimit?.queuedMessage) void setRateLimitAutoContinue(sessionId, scheduledRateLimit.enabled, '');
                void clearPromptQueue(sessionId);
              }}>Clear queue</button>
            </span>
          </div>
          {queuedPrompts.map((queued, index) => {
            const editable = queuedUserBlocks(queued);
            return (
              <div className={`prompt-queue-row${queued.event?.kind === 'agent_message' ? ' agent' : ''}`} key={queued.id}>
                <span className="prompt-queue-position">{queued.id === wakePromptId ? '◷' : `${index + 1}.`}</span>
                <QueuedPromptPreview queued={queued} />
                {editable && <button type="button" onClick={() => void editQueuedPrompt(queued, editable)} title="Edit queued prompt" aria-label={`Edit queued prompt ${index + 1}`}>Edit</button>}
                <button type="button" onClick={() => {
                  if (queued.id === wakePromptId && scheduledRateLimit) void setRateLimitAutoContinue(sessionId, scheduledRateLimit.enabled, '');
                  else void removeQueuedPrompt(sessionId, queued.id);
                }} title="Remove queued prompt" aria-label={`Remove queued prompt ${index + 1}`}>×</button>
              </div>
            );
          })}
        </div>
      )}
      <div className="prompt-main">
        <div className="prompt-text-wrap">
          <div className="prompt-text-highlight" ref={highlightRef} aria-hidden="true"><SkillText text={text} commands={commands} asideSupport={asideSupport} />{/* A trailing newline renders no line box in pre-wrap, leaving this layer a line shorter than the textarea so it can't follow its scroll. */}{text.endsWith('\n') ? '\u200b' : null}</div>
          <textarea
            ref={textRef}
            data-prompt-agent={sessionId}
            placeholder={placeholder}
            value={text}
            onPaste={(e) => {
              const images = Array.from(e.clipboardData.files).filter((file) => file.type.startsWith('image/'));
              if (images.length) {
                e.preventDefault();
                addFiles(images);
                return;
              }
              if (mention.handlePaste(e)) return;
              // Long pastes (logs, HAR captures, dumps) become a text file
              // attachment instead of flooding the prompt and transcript.
              const pasted = e.clipboardData.getData('text/plain');
              if (pasted.length > LARGE_PASTE_CHARS) {
                e.preventDefault();
                const stamp = new Date().toISOString().replace(/[:.]/g, '-');
                addFiles([new File([pasted], `pasted-${stamp}.txt`, { type: 'text/plain' })]);
              }
            }}
            onChange={(e) => {
              pendingSelectionRef.current = {
                value: e.target.value,
                start: e.target.selectionStart ?? e.target.value.length,
                end: e.target.selectionEnd ?? e.target.value.length,
              };
              setDraft(sessionId, e.target.value);
              updateCaret(e.target);
            }}
            onClick={(e) => updateCaret(e.currentTarget)}
            onKeyUp={(e) => updateCaret(e.currentTarget)}
            onScroll={(e) => {
              if (highlightRef.current) {
                highlightRef.current.scrollTop = e.currentTarget.scrollTop;
                highlightRef.current.scrollLeft = e.currentTarget.scrollLeft;
              }
            }}
            onKeyDown={(e) => {
              if (e.key === 'Escape') {
                e.preventDefault();
                mention.dismiss();
                e.currentTarget.blur();
                return;
              }
              if (mention.handleKeyDown(e)) return;
              if (e.key === 'Enter' && e.altKey && subagent?.canSendToParent) {
                e.preventDefault();
                void sendTextToParent();
                return;
              }
              if (e.key === 'Enter' && !e.shiftKey && !usesSoftKeyboard()) {
                e.preventDefault();
                void send();
              }
            }}
            rows={1}
          />
        </div>
        <div className={`prompt-actions${working ? ' working' : ''}${working && !subagent && steeringSupport === true ? ' has-steering' : ''}`}>
          <AttachmentMenu onFiles={addFiles} disabled={imageSupport !== true} />
          {working && (!subagent || subagent.canCancel) && (
              <button className="btn stop-btn" onClick={() => interrupt(sessionId)} title={subagent ? "Stop this subagent's current run" : 'Stop current turn; queued prompts will continue'} aria-label={subagent ? 'Stop subagent' : 'Stop current turn'}>
              <span className="stop-btn-icon" aria-hidden="true" />
            </button>
          )}
          {working && !subagent && steeringSupport === true && (
            <button
              className="btn steer-btn"
              onClick={() => void send(true)}
              disabled={sending || uploadsPending || !(canSubmit || turnQueuedPrompts.length > 0)}
              title={canSubmit || turnQueuedPrompts.length === 0 ? 'Inject this message into the current turn' : 'Inject the queued prompts into the current turn'}
              aria-label="Steer current turn"
            >
              <svg viewBox="0 0 24 24" aria-hidden="true">
                <circle cx="12" cy="12" r="8" />
                <circle cx="12" cy="12" r="2" />
                <path d="M6.3 6.3 10.6 10.6M17.7 6.3l-4.3 4.3M12 14v6" />
              </svg>
            </button>
          )}
          {scheduledRateLimit && (
            <button
              className="btn"
              title="Cancel the scheduled wake-up and send the prompt (or 'continue') to the agent now, e.g. after raising your spend limit"
              disabled={sending}
              onClick={() => {
                if (waitsForInvite(text) || findBareAdHocPeer(text)) return void send();
                const message = text.trim() || scheduledRateLimit.queuedMessage?.trim() || 'continue';
                setBypassedLimitId(scheduledRateLimit.id);
                setSending(true);
                void (async () => {
                  try {
                    if (scheduledRateLimit.enabled) await setRateLimitAutoContinue(sessionId, false, '');
                    const result = await prompt(sessionId, message);
                    if (result.error) { setAttachmentError(result.error); setPromptRecoveryId(result.recoveryId); }
                    else setAttachmentError(null);
                  } catch (error) {
                    setAttachmentError(error instanceof Error ? error.message : 'Could not send prompt.');
                  } finally {
                    setSending(false);
                  }
                })();
              }}
            >
              Send now
            </button>
          )}
          <button
            className="btn primary"
            onClick={() => void send()}
            disabled={sending || uploadsPending || !canSubmit}
            title={steersChild ? 'Send to the running subagent; it steers its current run without interrupting' : scheduledRateLimit ? 'Send this multiline message when the rate limit resets' : working ? 'Send after the current turn finishes' : 'Send prompt'}
          >
            {sending ? (scheduledRateLimit ? 'Scheduling…' : promptProgress ? 'Spawning…' : 'Sending…') : scheduledRateLimit ? 'Schedule wake-up' : queuedPosition != null ? `Queued #${queuedPosition} ✓` : steersChild ? 'Steer' : working ? 'Queue' : 'Send'}
          </button>
        </div>
      </div>
      {dragging && <div className="prompt-drop-hint">Drop files to attach</div>}
    </div>
  );
}
