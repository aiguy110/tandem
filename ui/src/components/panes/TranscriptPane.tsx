import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { useStore } from '../../store';
import type { SessionView } from '../../store';
import type { AgentAddress } from '../../wire';
import { addressHost, addressHostLabel, splitSessionId, findAgentByAddress } from '../../messaging';
import { usesSoftKeyboard } from '../../mobile';
import { GlobalAudioPlayer } from '../audio/GlobalAudioPlayer';
import { projectTranscriptItems, groupTranscriptItems } from './transcriptProjection';
import type { TranscriptItem, TranscriptNode } from './transcriptProjection';
import { MessageTime, Row } from './TranscriptRows';
import { draftID, readCommentDrafts, writeCommentDrafts, useAnnotationLinks, readSelectionAnchor, mobilePopoverPosition, CommentPopover, AnnotationTray } from './TranscriptAnnotations';
import type { SelectionAnchor, CommentDraft } from './TranscriptAnnotations';
import { SubagentParentBar, PromptBar } from './TranscriptComposer';
import { useTranscriptAudio } from './TranscriptAudio';
import { AttentionPanel } from './TranscriptAttention';
import { TaskList } from './TranscriptTaskList';
import { sendMessageTo, sendMessageToPaddler } from './TranscriptUserMessage';
import { SessionConfigBar } from './TranscriptSessionConfig';

// The Transcript pane renders the normalized SessionEvent stream (docs/ui.md):
// merged prose, dimmed thoughts, collapsed tool cards with status chips, plans,
// per-terminal mini-terminals, inline permission cards, and error banners. A
// prompt input sends {t:'prompt'}; Esc/Interrupt sends {t:'interrupt'}.
//
// Rows also carry their representative `seq` (docs/transcript-annotations.md)
// so a DOM text selection inside an annotatable row (user/message/thought;
// tool rows are skipped for v1) can be anchored to it and turned into a
// durable Annotation. `permission` and `plan` rows are never annotatable.

export function TranscriptPane() {
  const agent = useStore((s) => (s.focusedId ? s.sessions[s.focusedId] : undefined)) as SessionView | undefined;
  const respond = useStore((s) => s.respond);
  const setRateLimitAutoContinue = useStore((s) => s.setRateLimitAutoContinue);
  const forkSession = useStore((s) => s.forkSession);
  const annotations = useStore((s) => (agent ? s.annotations[agent.id] : undefined)) ?? [];
  const attentionItems = useStore((s) => s.attentionItems);
  const attentionRequests = useMemo(
    () => (agent ? attentionItems.filter((item) => item.kind === 'request_attention' && item.subject === agent.id && !item.resolvedAt) : []),
    [attentionItems, agent?.id],
  );
  const addAnnotation = useStore((s) => s.addAnnotation);
  const updateAnnotation = useStore((s) => s.updateAnnotation);
  const removeAnnotation = useStore((s) => s.removeAnnotation);
  const scrollRef = useRef<HTMLDivElement>(null);
  // `stick` follows the tail as new items arrive; it flips off the moment the
  // user scrolls up and back on when they return (or hit the button). Kept in a
  // ref so the scroll handler and the items effect share it without re-rendering.
  const stick = useRef(true);
  const [atBottom, setAtBottom] = useState(true);
  const [selAnchor, setSelAnchor] = useState<SelectionAnchor | null>(null);
  const [commentDrafts, setCommentDrafts] = useState<CommentDraft[]>([]);
  const [draftsSessionId, setDraftsSessionId] = useState<string | null>(null);
  const [focusedDraftId, setFocusedDraftId] = useState<string | null>(null);
  const captureSelectionRef = useRef<() => void>(() => {});

  const items = useMemo(() => (agent ? projectTranscriptItems(agent.events, agent.pendingApprovals) : []), [agent?.events, agent?.pendingApprovals]);
  const taskList = items.find((item): item is Extract<TranscriptItem, { kind: 'plan' }> => item.kind === 'plan');
  const transcriptItems = useMemo(() => items.filter((item) => item.kind !== 'plan'), [items]);
  const transcriptTree = useMemo(() => groupTranscriptItems(transcriptItems), [transcriptItems]);
  const lastMessageItem = useMemo(
    () => [...transcriptItems].reverse().find((it): it is Extract<TranscriptItem, { kind: 'message' }> => it.kind === 'message'),
    [transcriptItems],
  );
  // Rows animate in only when they arrive while the transcript is already on
  // screen; the first render for an agent (initial load, replay, or switching
  // agents) seeds the set silently so history does not stampede in.
  const seenRows = useRef<{ sessionId: string; keys: Set<string> }>({ sessionId: '', keys: new Set() });
  const seededForAgent = seenRows.current.sessionId === (agent?.id ?? '');
  const isNewRow = (key: string) => seededForAgent && !seenRows.current.keys.has(key);
  useLayoutEffect(() => {
    const seen = seenRows.current;
    const id = agent?.id ?? '';
    if (seen.sessionId !== id) {
      seen.sessionId = id;
      seen.keys = new Set();
    }
    for (const it of transcriptItems) seen.keys.add(it.key);
  });

  const audioPlaylist = useTranscriptAudio(agent, items);
  const { knownSeqs, quoteLinksBySeq } = useAnnotationLinks(transcriptItems, annotations);

  const scrollToBottom = (smooth = false) => {
    const el = scrollRef.current;
    if (!el) return;
    const reducedMotion = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches ?? false;
    if (smooth && !reducedMotion && typeof el.scrollTo === 'function') el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' });
    else el.scrollTop = el.scrollHeight;
    stick.current = true;
    setAtBottom(true);
  };

  // On mount and whenever the focused agent changes, open to the latest message.
  const sessionId = agent?.id;
  const contentRef = useRef<HTMLDivElement>(null);
  const lastScrollTop = useRef(0);
  useLayoutEffect(() => {
    stick.current = true;
    scrollToBottom();
    lastScrollTop.current = scrollRef.current?.scrollTop ?? 0;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId]);

  // Keep the tail pinned while sticking, driven by the content's actual size
  // rather than by item changes: replayed history, markdown, code blocks, and
  // images keep growing after React commits, and a smooth scroll aimed at a
  // stale scrollHeight would otherwise stop short of the bottom. Large jumps
  // (history replay, switching agents) snap instantly; small live growth
  // slides smoothly so existing rows ease upward as a new row arrives.
  const historyLoaded = agent?.historyLoaded ?? false;
  useLayoutEffect(() => {
    const el = scrollRef.current;
    const content = contentRef.current;
    if (!el || !content) return;
    const pin = () => {
      if (!stick.current) return;
      const gap = el.scrollHeight - el.scrollTop - el.clientHeight;
      if (gap <= 1) return;
      scrollToBottom(historyLoaded && gap < el.clientHeight / 2);
    };
    pin();
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver(pin);
    ro.observe(content);
    ro.observe(el);
    return () => ro.disconnect();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId, historyLoaded]);

  // Only an upward scroll (user intent) releases the pin. Programmatic smooth
  // scrolls pass through "not near bottom" positions on their way down, and
  // content growth momentarily widens the gap; neither should unstick.
  const onScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const top = el.scrollTop;
    const nearBottom = el.scrollHeight - top - el.clientHeight < 120;
    if (nearBottom) stick.current = true;
    else if (top < lastScrollTop.current - 2) stick.current = false;
    lastScrollTop.current = top;
    setAtBottom(nearBottom || stick.current);
  };

  // Clicking the peer on an agent-message card focuses that agent, reveals it
  // in the sessions rail, and scrolls its transcript to the card carrying the
  // same envelope id. The target transcript may not be on screen yet, so the
  // id waits here until the pane shows that agent's loaded history.
  const pendingEnvelope = useRef<string | null>(null);
  const [scrollTick, setScrollTick] = useState(0);
  const focusAgent = useStore((s) => s.focus);
  const lastPeerOpen = useRef(0);
  // A paddler's address does not say which of its sessions took part, so its
  // host looks the message up in its transcripts.
  const openPeer = async (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => {
    let state = useStore.getState();
    const open = ++lastPeerOpen.current;
    let address = peer;
    if (peer.agent.startsWith('paddler:')) {
      const host = addressHost(state.hosts, peer);
      if (!host) {
        state.showToast(`${addressHostLabel(state.hosts, peer)} can’t be reached from here`);
        return;
      }
      const from = state.focusedId;
      const found = await state.findMessageSession(host.id, envelopeId, direction === 'in' ? 'out' : 'in');
      state = useStore.getState();
      // The user has moved on while the host was looking.
      if (open !== lastPeerOpen.current || state.focusedId !== from) return;
      if (found.error || !found.sessionId) {
        state.showToast(`Couldn’t find the session: ${found.error ?? 'no answer'}`);
        return;
      }
      address = { ...peer, agent: splitSessionId(found.sessionId).sessionId };
    }
    const target = findAgentByAddress(state.sessions, state.hosts, address);
    if (!target) {
      if (address.agent.includes(':')) return; // a person or a script, not a session
      state.showToast('That session isn’t open. If it was closed, you can resume it here.');
      state.openResume(address.agent);
      return;
    }
    pendingEnvelope.current = envelopeId;
    if (target.id === agent?.id) setScrollTick((n) => n + 1);
    else focusAgent(target.id);
    state.revealInRail(target.id);
  };
  useEffect(() => {
    const id = pendingEnvelope.current;
    if (!id || !agent?.historyLoaded) return;
    const el = Array.from(scrollRef.current?.querySelectorAll<HTMLElement>('[data-envelope-id]') ?? []).find((node) => node.dataset.envelopeId === id);
    pendingEnvelope.current = null;
    if (!el) return;
    stick.current = false;
    setAtBottom(false);
    centerInTranscript(el);
    flash(el, 'annotation-flash', 2550);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, agent?.historyLoaded, transcriptItems, scrollTick]);

  const clearPendingSelection = () => {
    setSelAnchor(null);
  };

  const saveCommentDrafts = (drafts: CommentDraft[]) => {
    setCommentDrafts(drafts);
    if (agent) writeCommentDrafts(agent.id, drafts);
  };

  useLayoutEffect(() => {
    if (!agent) return;
    setSelAnchor(null);
    setCommentDrafts(readCommentDrafts(agent.id));
    setDraftsSessionId(agent.id);
    setFocusedDraftId(null);
  }, [agent?.id]);

  // scrollIntoView also scrolls every ancestor, including the document, which
  // mobile browsers leave shifted (see documentScrollGuard.ts). Keep jumps
  // inside the transcript scroller.
  const centerInTranscript = (el: HTMLElement) => {
    const scroller = scrollRef.current;
    if (!scroller?.contains(el)) {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' });
      return;
    }
    const box = scroller.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    scroller.scrollTo({ top: scroller.scrollTop + rect.top - box.top - (scroller.clientHeight - rect.height) / 2, behavior: 'smooth' });
  };

  const flash = (el: HTMLElement, className: string, duration = 2550) => {
    el.classList.remove(className);
    // Restart the animation when a user revisits the same link before its
    // previous pulse has finished.
    void el.offsetWidth;
    el.classList.add(className);
    window.setTimeout(() => el.classList.remove(className), duration);
  };

  // Scroll to the precise quoted region where it is available. Older saved
  // annotations and unusual rendered markdown can lack an exact DOM match; in
  // that case retain the useful row-level fallback.
  const jumpToQuote = (seq: number, targetId: string): boolean => {
    const el = scrollRef.current?.querySelector(`[data-seq="${seq}"]`) as HTMLElement | null;
    if (!el) return false;
    const highlight = Array.from(el.querySelectorAll<HTMLElement>('.annotation-quote-highlight'))
      .find((mark) => mark.dataset.annotationTargets?.split('|').includes(targetId));
    const destination = highlight ?? el;
    centerInTranscript(destination);
    flash(destination, highlight ? 'annotation-quote-flash' : 'annotation-flash', 2550);
    return true;
  };

  const jumpToLinkedBlock = (targetId: string) => {
    const target = document.getElementById(targetId);
    if (!target) return;
    centerInTranscript(target);
    flash(target, 'annotation-link-flash', 2550);
  };

  // Native long-press selection is not tied reliably to a touchend event. iOS
  // may omit it while its edit menu owns the gesture, and both iOS and Android
  // can update the selection after touchend as the handles move. The document
  // selectionchange listener below is therefore the primary mobile path;
  // mouseup/touchend remain useful fast-paths and compatibility fallbacks.
  const captureSelection = () => {
    setSelAnchor(readSelectionAnchor(scrollRef.current));
  };
  captureSelectionRef.current = captureSelection;

  useEffect(() => {
    let timer: number | undefined;
    const onSelectionChange = () => {
      window.clearTimeout(timer);
      // Let WebKit/Chromium finish laying out the native selection before
      // asking its Range for geometry.
      timer = window.setTimeout(() => captureSelectionRef.current(), 40);
    };
    document.addEventListener('selectionchange', onSelectionChange);
    return () => {
      window.clearTimeout(timer);
      document.removeEventListener('selectionchange', onSelectionChange);
    };
  }, []);

  if (!agent) return null;

  const renderTranscriptNode = (node: TranscriptNode): React.ReactNode => {
    const it = node.item;
    const row = (
      <Row
        item={it}
        entering={isNewRow(it.key)}
        commands={agent.commands}
        quoteLinks={it.kind === 'user' || it.kind === 'message' || it.kind === 'thought' ? quoteLinksBySeq.get(it.seq) ?? [] : []}
        onRespond={(opt) => it.kind === 'permission' && respond(agent.id, it.reqId, opt)}
        onRateLimitToggle={(enabled) => setRateLimitAutoContinue(agent.id, enabled, it.kind === 'rate-limit' ? it.queuedMessage : undefined)}
        onJumpToQuote={jumpToQuote}
        onJumpToLinkedBlock={jumpToLinkedBlock}
        onOpenPeer={openPeer}
        onFork={it.kind === 'user' && agent.adapter === 'acp' && agent.asideSupport === true
          ? (edit) => forkSession(agent.id, { seq: it.seq, edit })
          : undefined}
        onSendTo={it.kind === 'user' ? (targetId) => sendMessageTo(agent.id, targetId, it.blocks) : undefined}
        onSendToPaddler={it.kind === 'user' ? (target) => sendMessageToPaddler(agent.id, target, it.blocks) : undefined}
        sessionId={agent.id}
        canRenderAudio={it.kind === 'message' && !(agent.status === 'working' && it.key === lastMessageItem?.key)}
        cachedAudio={it.kind === 'message' && (agent.audioReadySeqs.includes(it.seq) || (agent.audioState === 'ready' && agent.audioSeq === it.seq))}
        renderingAudio={it.kind === 'message' && agent.audioState === 'rendering' && agent.audioSeq === it.seq}
        subagentActivity={it.kind === 'tool' && node.children.length > 0 ? (
          <div className="subagent-children" role="group" aria-label="Sub-agent activity">
            <div className="subagent-label" aria-hidden="true">Sub-agent activity</div>
            {node.children.map(renderTranscriptNode)}
          </div>
        ) : undefined}
      />
    );
    if (node.children.length === 0 || it.kind !== 'tool') {
      return (
        <div key={`${agent.id}:${it.key}`} className="transcript-node">
          {row}
          {'ts' in it && it.ts != null && <MessageTime ts={it.ts} kind={it.kind} />}
        </div>
      );
    }
    // The delegate's own calls live inside its tool card's collapsible body, so
    // collapsing the spawning call folds its whole sub-agent run away.
    return (
      <section key={`${agent.id}:${it.key}`} className="transcript-node subagent-group" aria-label={`Delegated activity for ${it.title}`} data-parent-tool-id={it.id}>
        {row}
      </section>
    );
  };

  return (
    <div className="pane">
      <div className="transcript-wrap">
        <div className="transcript-history">
          <div
            className="transcript"
            ref={scrollRef}
            onScroll={onScroll}
            onMouseUp={captureSelection}
            onTouchEnd={() => window.setTimeout(() => captureSelectionRef.current(), 80)}
          >
            <div className="transcript-content" ref={contentRef}>
              {transcriptItems.length === 0 && (agent.historyLoaded
                ? <div className="empty">No activity yet. Send a prompt below to start a turn.</div>
                : <div className="loading-state" role="status"><span className="spinner" aria-hidden="true" />Loading conversation…</div>)}
              {transcriptTree.map(renderTranscriptNode)}
            </div>
          </div>
          {!atBottom && (
            <button className="scroll-latest" onClick={() => scrollToBottom(true)} title="Scroll to latest">
              ↓ Latest
            </button>
          )}
          {selAnchor && (
            <button
              type="button"
              className="annotation-comment-btn"
              style={{
                top: usesSoftKeyboard() ? selAnchor.rect.top + selAnchor.rect.height + 10 : selAnchor.rect.top - 34,
                left: selAnchor.rect.left + selAnchor.rect.width / 2,
              }}
              onClick={() => {
                const position = usesSoftKeyboard()
                  ? mobilePopoverPosition()
                  : { top: selAnchor.rect.top - 34, left: selAnchor.rect.left };
                const draft: CommentDraft = { id: draftID(selAnchor), anchor: selAnchor, position, text: '' };
                // Reopening an existing selection focuses its box instead of
                // duplicating it; different selections stay open together.
                const existing = commentDrafts.find((item) => item.id === draft.id);
                saveCommentDrafts(existing ? commentDrafts : [...commentDrafts, draft]);
                setFocusedDraftId(draft.id);
                clearPendingSelection();
              }}
            >
              💬 Comment
            </button>
          )}
          {draftsSessionId === agent.id && commentDrafts.map((draft) => (
            <CommentPopover
              key={draft.id}
              sessionId={agent.id}
              draft={draft}
              autoFocus={focusedDraftId === draft.id}
              onChange={(change) => saveCommentDrafts(commentDrafts.map((item) => item.id === draft.id ? { ...item, ...change } : item))}
              onCancel={() => saveCommentDrafts(commentDrafts.filter((item) => item.id !== draft.id))}
              onAdd={() => {
                void addAnnotation(agent.id, { seq: draft.anchor.seq, role: draft.anchor.role, quote: draft.anchor.quote }, draft.text.trim());
                window.getSelection()?.removeAllRanges();
                saveCommentDrafts(commentDrafts.filter((item) => item.id !== draft.id));
              }}
            />
          ))}
        </div>
        {attentionRequests.length > 0 && <AttentionPanel sessionId={agent.id} requests={attentionRequests} />}
        {annotations.length > 0 && (
          <AnnotationTray
            sessionId={agent.id}
            annotations={annotations}
            knownSeqs={knownSeqs}
            onJump={jumpToQuote}
            onUpdate={updateAnnotation}
            onRemove={removeAnnotation}
          />
        )}
        {taskList && <TaskList key={agent.id} item={taskList} sessionId={agent.id} />}
      </div>
      {audioPlaylist.length > 0 && <GlobalAudioPlayer sessionId={agent.id} />}
      {agent.subagent?.canSendToParent && <SubagentParentBar sessionId={agent.id} canSendText={agent.subagent.canPrompt} />}
      {agent.subagent && !agent.subagent.canPrompt ? (
        // A child the agent won't take prompts for stays readable; its
        // model/mode belong to the parent's run.
        <div className="prompt-bar prompt-readonly">
          <div className="prompt-main">
            <div className="prompt-text-wrap" title={agent.agent === 'claude'
              ? "Claude doesn't accept messages for its subagents."
              : 'Its agent process no longer runs this subagent (e.g. after a restart), so it can only be read.'}>
              <textarea disabled rows={1} aria-label="Message" placeholder={agent.agent === 'claude' ? "Claude subagents can't be messaged" : 'This subagent is no longer live'} />
            </div>
          </div>
        </div>
      ) : (
        <>
          <PromptBar sessionId={agent.id} working={agent.status === 'working' || agent.status === 'blocked'} subagent={agent.subagent} />
          {!agent.subagent && <SessionConfigBar sessionId={agent.id} sessionConfig={agent.sessionConfig} usage={agent.usage} />}
        </>
      )}
    </div>
  );
}
