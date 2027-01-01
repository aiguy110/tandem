import { useEffect, useLayoutEffect, useMemo, useReducer, useRef, useState } from 'react';
import { useStore } from '../../store';
import type { AckResult } from '../../store';
import type { AgentAddress, AuthMethod, PromptBlock, SlashCommand } from '../../wire';
import { renderMarkdown } from '../../markdown';
import type { QuickSendTarget } from '../../quickSend';
import { usesSoftKeyboard } from '../../mobile';
import { PermissionActions, PermissionRequestDetails } from '../PermissionRequest';
import { ElicitationCard, ElicitationRecord } from '../ElicitationCard';
import { useUpdateFlash } from '../../transitions';
import { ArtifactCard } from '../ArtifactView';
import type { TranscriptItem } from './transcriptProjection';
import { citationTargetId, applyQuoteHighlights, selectionWithin, previewText } from './TranscriptAnnotations';
import type { QuoteLink } from './TranscriptAnnotations';
import { MessageAudio } from './TranscriptAudio';
import { handleCodeCopyClick, SkillText, UserMarkdown } from './TranscriptMarkdown';
import { AgentMessageCard, SessionMessageCard } from './TranscriptMessages';
import { TaskList } from './TranscriptTaskList';
import { TranscriptImage, UserMessageMenu, UserMessageEditor } from './TranscriptUserMessage';
import type { MenuImage } from './TranscriptUserMessage';
import { ToolCard, CompactionCard } from './TranscriptToolCards';

// An agent refused a prompt for missing credentials (ACP auth_required): each
// of its terminal sign-in methods runs in the Terminal tab, and the next prompt
// relaunches the agent with the new credentials.
function AgentSignInNotice({ sessionId, message, methods }: { sessionId: string; message: string; methods: AuthMethod[] }) {
  const signIn = useStore((s) => s.signIn);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  return (
    <div className="mcp-auth-banner">
      <span>
        The agent needs you to sign in: {message}
        {methods.length === 0 && <> Run its login command in the Terminal tab, then send your prompt again.</>}
        {error && <> {error}</>}
      </span>
      {methods.map((m) => (
        <button
          key={m.id}
          type="button"
          title={m.description}
          disabled={busy !== null}
          onClick={() => {
            setBusy(m.id);
            setError(null);
            void signIn(sessionId, m.id)
              .then((r) => setError(r.error ?? null))
              .finally(() => setBusy(null));
          }}
        >
          {busy === m.id ? 'Starting…' : m.name}
        </button>
      ))}
    </div>
  );
}

// A session started while an HTTP MCP server awaited sign-in has none of its
// tools. Say so where the user is looking, with Tandem's own Authorize action
// instead of the harness's "/mcp" advice, which does not apply under Tandem.
function McpAuthNotice({ server, serverKey }: { server: string; serverKey: string }) {
  const servers = useStore((s) => s.mcpServers);
  const listMcpServers = useStore((s) => s.listMcpServers);
  const authorize = useStore((s) => s.authorizeMcpServer);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (servers === null) void listMcpServers().catch(() => undefined);
  }, [servers, listMcpServers]);
  const authorized = servers?.find((row) => row.key === serverKey)?.state === 'authorized';
  return (
    <div className="mcp-auth-banner">
      <span>
        {authorized
          ? <>The <b>{server}</b> MCP server is now authorized. Restart this session's harness to give it access.</>
          : <>This session has no <b>{server}</b> tools: the MCP server needs sign-in.{error && <> {error}</>}</>}
      </span>
      {!authorized && (
        <button
          type="button"
          disabled={busy}
          onClick={() => {
            setBusy(true);
            setError(null);
            authorize(serverKey)
              .catch((err) => setError(err instanceof Error ? err.message : String(err)))
              .finally(() => setBusy(false));
          }}
        >
          {busy ? 'Opening…' : 'Authorize'}
        </button>
      )}
    </div>
  );
}

// When a message was sent, under its row: the time, with the date once it is
// not from today. It sits outside the row so quoting never picks it up.
export function MessageTime({ ts, kind }: { ts: number; kind: TranscriptItem['kind'] }) {
  const at = new Date(ts);
  const time = at.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  const now = new Date();
  const label = at.toDateString() === now.toDateString()
    ? time
    : `${at.toLocaleDateString([], { month: 'short', day: 'numeric', year: at.getFullYear() === now.getFullYear() ? undefined : 'numeric' })}, ${time}`;
  return <time className={`message-time${kind === 'message' ? '' : ' boxed'}${kind === 'user' ? ' end' : ''}`} dateTime={at.toISOString()} title={at.toLocaleString([], { dateStyle: 'full', timeStyle: 'medium' })}>{label}</time>;
}

// A `quote` prompt block rendered as a citation chip in a sent user message —
// click to scroll to (and flash) the row it references.
function QuoteChip({
  block,
  targetId,
  onJump,
}: {
  block: Extract<PromptBlock, { type: 'quote' }>;
  targetId: string;
  onJump: (seq: number, targetId: string) => boolean;
}) {
  return (
    <div id={targetId} className={`citation-chip${block.refSeq > 0 ? ' citation-chip-linked' : ''}`} onClick={block.refSeq > 0 ? () => onJump(block.refSeq, targetId) : undefined} title={block.refSeq > 0 ? `Jump to the referenced ${block.role} quote` : `${block.role} quote`}>
      <div className="citation-chip-quote">&ldquo;{previewText(block.quote, 160)}&rdquo;</div>
      {block.comment && <div className="citation-chip-comment">{block.comment}</div>}
    </div>
  );
}

export function Row({
  item,
  entering,
  commands,
  sessionId,
  canRenderAudio,
  cachedAudio,
  renderingAudio,
  quoteLinks,
  onRespond,
  onRateLimitToggle,
  onJumpToQuote,
  onJumpToLinkedBlock,
  onOpenPeer,
  onFork,
  onSendTo,
  onSendToPaddler,
  subagentActivity,
}: {
  item: TranscriptItem;
  entering: boolean;
  commands: SlashCommand[];
  sessionId: string;
  canRenderAudio: boolean;
  cachedAudio: boolean;
  renderingAudio: boolean;
  quoteLinks: QuoteLink[];
  onRespond: (optionId: string) => void;
  onRateLimitToggle: (enabled: boolean) => Promise<AckResult>;
  onJumpToQuote: (seq: number, targetId: string) => boolean;
  onJumpToLinkedBlock: (targetId: string) => void;
  onOpenPeer: (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => void;
  // Offered on user messages when the agent can fork: with no argument it
  // forks after this message's turn; with blocks it forks before the message
  // and sends them in its place.
  onFork?: (edit?: PromptBlock[]) => Promise<AckResult>;
  onSendTo?: (targetId: string) => Promise<AckResult>;
  onSendToPaddler?: (target: QuickSendTarget) => Promise<AckResult>;
  // Rendered transcript nodes attributed to this tool call's sub-agent.
  subagentActivity?: React.ReactNode;
}) {
  const sourceRef = useRef<HTMLElement>(null);
  const [userMenu, setUserMenu] = useState<{ x: number; y: number; image?: MenuImage } | null>(null);
  const [editingUser, setEditingUser] = useState(false);
  // Latched at mount so re-renders while the row streams cannot restart (or cut
  // short) the entrance animation, then dropped once it has played -- leaving it
  // on would collide with the update-flash animation on the same element.
  const [enterClass, setEnterClass] = useState(entering ? ' ev-enter' : '');
  useEffect(() => {
    if (!enterClass) return;
    const timer = window.setTimeout(() => setEnterClass(''), 255);
    return () => window.clearTimeout(timer);
  }, [enterClass]);
  // A user prompt can change after it is first rendered (an image attachment
  // finishing upload, a quote resolving); flash so the edit is noticeable.
  const userFlash = useUpdateFlash(
    item.kind === 'user' ? item.blocks.map((b) => (b.type === 'text' ? b.text : b.type)).join('\u0000') : null,
  );
  // A streaming message re-renders its markdown on every chunk, which replaces
  // the row's DOM and collapses any selection in it. Hold the last rendered
  // HTML while the pointer is pressed in the row or a selection touches it, so
  // an in-progress reply can be selected and commented on; the row catches up
  // as soon as the selection clears.
  const messageText = item.kind === 'message' ? item.text : null;
  const messageHtml = useMemo(() => (messageText == null ? '' : renderMarkdown(messageText)), [messageText]);
  const shownHtml = useRef(messageHtml);
  const pressed = useRef(false);
  const [, refresh] = useReducer((n: number) => n + 1, 0);
  if (shownHtml.current !== messageHtml && !pressed.current && !selectionWithin(sourceRef.current)) shownHtml.current = messageHtml;
  const held = shownHtml.current !== messageHtml;
  useEffect(() => {
    if (!held) return;
    document.addEventListener('selectionchange', refresh);
    return () => document.removeEventListener('selectionchange', refresh);
  }, [held]);
  const holdWhilePressed = () => {
    pressed.current = true;
    const release = () => {
      pressed.current = false;
      window.removeEventListener('pointerup', release);
      window.removeEventListener('pointercancel', release);
      refresh();
    };
    window.addEventListener('pointerup', release);
    window.addEventListener('pointercancel', release);
  };
  // Re-highlighting unwraps and rebuilds the text nodes under the row, which
  // would yank an in-progress native selection anchored inside them. Every
  // transcript event rebuilds every item object, so key the pass on the links'
  // and the row's rendered content rather than on object identity.
  const quoteLinksKey = quoteLinks.map((link) => `${link.targetId}\u0000${link.quote}`).join('\u0001');
  const highlightSource = item.kind === 'message'
    ? shownHtml.current
    : item.kind === 'thought'
      ? item.text
      : item.kind === 'user'
        ? JSON.stringify(item.blocks)
        : '';
  useLayoutEffect(() => {
    if (sourceRef.current) applyQuoteHighlights(sourceRef.current, quoteLinks);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [quoteLinksKey, highlightSource, commands]);

  const onSourceClick = (event: React.MouseEvent<HTMLElement>) => {
    const highlight = (event.target as HTMLElement).closest<HTMLElement>('.annotation-quote-highlight');
    const targetId = highlight?.dataset.annotationTargets?.split('|')[0];
    if (!targetId) return;
    event.preventDefault();
    event.stopPropagation();
    onJumpToLinkedBlock(targetId);
  };

  // Native <details> only toggles from its summary. On a phone the expanded
  // thought body is otherwise a large dead tap target, so make a normal tap in
  // it dismiss the thought as well. Keep summary taps native (and desktop text
  // selection/click behavior unchanged).
  const onThoughtClick = (event: React.MouseEvent<HTMLDetailsElement>) => {
    onSourceClick(event);
    if (
      usesSoftKeyboard()
      && event.currentTarget.open
      && !(event.target as HTMLElement).closest('summary')
    ) event.currentTarget.open = false;
  };

  switch (item.kind) {
    case 'user':
      if (editingUser && onFork) {
        return <UserMessageEditor blocks={item.blocks} onSubmit={(blocks) => onFork(blocks)} onCancel={() => setEditingUser(false)} />;
      }
      return (
        <div
          ref={sourceRef as React.RefObject<HTMLDivElement>}
          className={`ev user${enterClass}${userFlash ? ` ${userFlash}` : ''}`}
          data-seq={item.seq}
          data-role="user"
          data-key={item.key}
          onClick={onSourceClick}
          onContextMenu={onFork || onSendTo ? (event) => {
            // Leave the native menu for copying a text selection.
            if (window.getSelection()?.toString()) return;
            event.preventDefault();
            const img = (event.target as HTMLElement).closest<HTMLImageElement>('img.transcript-image');
            const image = img ? { src: img.currentSrc || img.src, name: img.alt } : undefined;
            setUserMenu({ x: Math.min(event.clientX, window.innerWidth - 200), y: Math.min(event.clientY, window.innerHeight - (image ? 240 : 170)), image });
          } : undefined}
        >
          {item.blocks.map((block, i) => {
            if (block.type === 'text') return <UserMarkdown key={i} text={block.text} commands={commands} />;
            if (block.type === 'image') return <TranscriptImage key={`${block.assetId}-${i}`} block={block} />;
            return <QuoteChip key={i} block={block} targetId={citationTargetId(item.seq, i)} onJump={onJumpToQuote} />;
          })}
          {userMenu && (
            <UserMessageMenu
              position={userMenu}
              image={userMenu.image}
              sessionId={sessionId}
              onClose={() => setUserMenu(null)}
              onEdit={onFork ? () => { setUserMenu(null); setEditingUser(true); } : undefined}
              onFork={onFork}
              onSendTo={onSendTo}
              onSendToPaddler={onSendToPaddler}
            />
          )}
        </div>
      );
    case 'message':
      return (
        <div
          className="ev msg"
          ref={sourceRef as React.RefObject<HTMLDivElement>}
          data-seq={item.seq}
          data-role="assistant"
          data-key={item.key}
          onPointerDown={holdWhilePressed}
          onClick={(event) => {
            if ((event.target as HTMLElement).closest('.annotation-quote-highlight')) onSourceClick(event);
            else handleCodeCopyClick(event);
          }}
        >
          <div className="message-content markdown" dangerouslySetInnerHTML={{ __html: shownHtml.current }} />
          <MessageAudio sessionId={sessionId} seq={item.seq} enabled={canRenderAudio} cachedAudio={cachedAudio} renderingAudio={renderingAudio} />
        </div>
      );
    case 'thought':
      return (
        <details ref={sourceRef as React.RefObject<HTMLDetailsElement>} className="ev thought" data-seq={item.seq} data-role="thought" data-key={item.key} onClick={onThoughtClick}>
          <summary>thinking…</summary>
          {item.text}
        </details>
      );
    case 'tool':
      return <ToolCard item={item} sessionId={sessionId} enterClass={enterClass} subagentActivity={subagentActivity} />;
    case 'compaction':
      return <CompactionCard item={item} enterClass={enterClass} />;
    case 'plan':
      return <TaskList item={item} sessionId={sessionId} />;
    case 'terminal':
      return (
        <div className="mini-term">
          <div className="th">▌ terminal {item.termId}{item.truncated ? ' (truncated)' : ''}</div>
          {item.text}
        </div>
      );
    case 'permission':
      return (
        <div className="inline-approval">
          <div className="permission-request-label">Permission request</div>
          <PermissionRequestDetails title={item.title} source={item.source} />
          <PermissionActions options={item.options} onRespond={onRespond} />
        </div>
      );
    case 'elicitation':
      return item.open
        ? <div className="inline-approval"><ElicitationCard sessionId={sessionId} reqId={item.reqId} request={item.request} /></div>
        : <ElicitationRecord request={item.request} resolution={item.resolution} content={item.content} via={item.via} />;
    case 'error':
      if (item.authMethods) return <AgentSignInNotice sessionId={sessionId} message={item.message} methods={item.authMethods} />;
      return <div className="err-banner">⛔ {item.message}</div>;
    case 'mcp-auth':
      return <McpAuthNotice server={item.server} serverKey={item.serverKey} />;
    case 'workspace-rebuilt': {
      const at = item.commit.slice(0, 10);
      return (
        <div className="warn-banner">
          {item.from === 'saved-tip'
            ? <>Branch <code>{item.branch}</code> had been deleted. Recreated it at its last commit <code>{at}</code>, so nothing was lost.</>
            : <>Branch <code>{item.branch}</code> had been deleted and its last commit was not recorded. Recreated it from{' '}
                {item.from === 'integration' ? <code>{item.ref.replace(/^refs\/(heads|remotes)\//, '')}</code> : 'the commit this session started from'}{' '}
                (<code>{at}</code>). Commits that were not merged there are missing from this checkout.</>}
        </div>
      );
    }
    case 'agent-message':
      return <AgentMessageCard item={item} enterClass={enterClass} onOpenPeer={onOpenPeer} />;
    case 'session-message':
      return <SessionMessageCard item={item} sessionId={sessionId} enterClass={enterClass} />;
    case 'spawn-prompt':
      return (
        <details className="spawn-prompt" aria-label="Spawn context">
          <summary>Spawn context</summary>
          <div className="markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.text) }} onClick={handleCodeCopyClick} />
        </details>
      );
    case 'artifact':
      return <ArtifactCard sessionId={sessionId} artifact={item.artifact} />;
    case 'rate-limit':
      return <RateLimitWidget item={item} onToggle={onRateLimitToggle} />;
    case 'aside':
      return (
        <section className="aside-card" aria-label="Context-isolated aside">
          <div className="aside-label">Aside · excluded from future turns</div>
          <div className="aside-question"><SkillText text={item.question} commands={commands} /></div>
          {item.thought && <details className="aside-thought"><summary>thinking…</summary>{item.thought}</details>}
          {item.answer && <div className="aside-answer markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.answer) }} onClick={handleCodeCopyClick} />}
          {!item.complete && !item.answer && <div className="aside-pending">Asking in existing context…</div>}
          {item.error && <div className="aside-error">{item.error}</div>}
        </section>
      );
  }
}

function RateLimitWidget({ item, onToggle }: { item: Extract<TranscriptItem, { kind: 'rate-limit' }>; onToggle: (enabled: boolean) => Promise<AckResult> }) {
  const [now, setNow] = useState(Date.now());
  const [enabled, setEnabled] = useState(item.enabled);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => setEnabled(item.enabled), [item.enabled]);
  useEffect(() => {
    if (item.state !== 'pending') return;
    const timer = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, [item.state]);
  const remaining = Math.max(0, item.resetAt - now);
  const minutes = Math.ceil(remaining / 60_000);
  const resetLabel = new Intl.DateTimeFormat(undefined, { weekday: 'short', hour: 'numeric', minute: '2-digit', timeZoneName: 'short' }).format(new Date(item.resetAt));
  return (
    <section className={`rate-limit-card ${item.state}`} aria-label="Usage limit">
      <div className="rate-limit-icon" aria-hidden="true">◷</div>
      <div className="rate-limit-copy">
        <strong>{item.state === 'sent' ? 'Continuation sent' : item.state === 'failed' ? 'Could not continue automatically' : item.enabled ? 'Wake-up scheduled' : 'Usage limit reached'}</strong>
        <span>{item.state === 'pending' ? `${item.enabled ? 'Will wake' : 'Resets'} ${resetLabel}${minutes > 0 ? ` · in about ${minutes} min` : ''}` : item.error ?? (item.state === 'sent' ? 'Sent the scheduled message to the agent.' : '')}</span>
      </div>
      {item.state === 'pending' && (
        <label className="rate-limit-toggle">
          <span>Wake after reset</span>
          <input
            type="checkbox"
            role="switch"
            checked={enabled}
            onChange={(event) => {
              const next = event.target.checked;
              setEnabled(next);
              setError(null);
              void onToggle(next).then((result) => {
                if (result.error) {
                  setEnabled(item.enabled);
                  setError(result.error);
                }
              });
            }}
          />
        </label>
      )}
      {error && <span role="alert">{error}</span>}
    </section>
  );
}
