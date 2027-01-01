import { useEffect, useState } from 'react';
import { UnifiedDiff } from '../diff/UnifiedDiff';
import { createUnifiedPatch } from '../diff/textDiff';
import type { ImageAssetRef } from '../../wire';
import { renderMarkdown } from '../../markdown';
import { usePresence, useUpdateFlash } from '../../transitions';
import type { TranscriptItem } from './transcriptProjection';
import { handleCodeCopyClick } from './TranscriptMarkdown';
import { SubagentLinks } from './TranscriptMessages';
import { TranscriptImage } from './TranscriptUserMessage';
import { compactTokens } from './TranscriptSessionConfig';

// ACP tool_call content is an array of ToolCallContent blocks — most are
// `{ type: 'content', content: { type: 'text', text } }`, some are
// `{ type: 'diff', path, oldText, newText }`. Flatten to plain text for
// display rather than dumping the raw JSON envelope.
type ToolImage =
  | ({ type: 'image' } & ImageAssetRef)
  | { type: 'image'; data: string; mimeType: string; name?: string };

type ToolDiff = { path: string; oldText: string; newText: string };

function parseToolContent(content: unknown): { text: string | null; images: ToolImage[]; diffs: ToolDiff[] } {
  if (content == null) return { text: null, images: [], diffs: [] };
  if (typeof content === 'string') return { text: content || null, images: [], diffs: [] };
  if (Array.isArray(content)) {
    const images: ToolImage[] = [];
    const diffs: ToolDiff[] = [];
    const parts = content
      .map((block: any) => {
        if (block?.type === 'content' && block.content?.type === 'text') return block.content.text ?? '';
        if (block?.type === 'content' && block.content?.type === 'image' && block.content.assetId && block.content.mimeType) {
          images.push({ type: 'image', assetId: block.content.assetId, mimeType: block.content.mimeType, name: block.content.name });
          return null;
        }
        // Inline data only exists in transcripts written before tool images
        // were asset-backed. Render it for replay compatibility; new events
        // are normalized by the daemon before persistence.
        if (block?.type === 'content' && block.content?.type === 'image' && block.content.data && block.content.mimeType) {
          images.push({ type: 'image', data: block.content.data, mimeType: block.content.mimeType, name: block.content.name });
          return null;
        }
        // Older events may still contain uncaptured local resource links. Keep
        // them legible even though browsers cannot load local paths directly.
        if (block?.type === 'content' && block.content?.type === 'resource_link') return block.content.name ?? block.content.uri ?? null;
        if (block?.type === 'diff' && typeof block.path === 'string') {
          diffs.push({ path: block.path, oldText: typeof block.oldText === 'string' ? block.oldText : '', newText: typeof block.newText === 'string' ? block.newText : '' });
        }
        return null;
      })
      .filter((s): s is string => !!s);
    return { text: parts.length ? parts.join('\n') : null, images, diffs };
  }
  return { text: JSON.stringify(content, null, 2), images: [], diffs: [] };
}

// ACP diff content holds the complete before/after text instead of a unified
// patch. Synthesize one so tool results use the same readable renderer as the
// workspace Diff tab.
function toolDiffPatch({ path, oldText, newText }: ToolDiff): string {
  return createUnifiedPatch(path, oldText, newText);
}

// rawInput is the ACP tool_call's arguments (e.g. { path, content } for a
// write) — kept separate from `content`, which is the tool's *output*. Shown
// as pretty-printed JSON since it's a structured params object, not prose.
function formatArgs(rawInput: unknown): string | null {
  if (rawInput == null) return null;
  if (typeof rawInput === 'string') return rawInput || null;
  try {
    const s = JSON.stringify(rawInput, null, 2);
    return s === '{}' ? null : s;
  } catch {
    return null;
  }
}

// A shell command run via the 'execute' tool kind carries its command text in
// rawInput.command (structured) — MCP-routed calls nest their params one level
// down under `arguments`. Fall back to the title, which agents that skip
// rawInput (e.g. a generic tool name) or a bare literal title don't give us
// a struct for; `fromInput` records whether the command text actually came
// from rawInput, since a title fallback leaves the real arguments unshown.
function terminalCommand(item: Extract<TranscriptItem, { kind: 'tool' }>): { text: string; fromInput: boolean } | null {
  for (const source of [item.rawInput, (item.rawInput as { arguments?: unknown } | null)?.arguments]) {
    if (source && typeof source === 'object' && 'command' in source) {
      const cmd = (source as { command?: unknown }).command;
      if (typeof cmd === 'string' && cmd) return { text: cmd, fromInput: true };
    }
  }
  if (item.title && item.title !== 'Terminal') return { text: item.title, fromInput: false };
  return null;
}

// A human-readable statement of what a tool call is for: Claude's Bash tool
// carries it as rawInput.description, omp as the call's `_meta.intent` (the
// daemon's `intent`). Claude's ACP bridge also reports the description as the
// call's text content until real output arrives, so it would otherwise
// masquerade as the command's output while pending.
function toolDescription(item: Extract<TranscriptItem, { kind: 'tool' }>): string | null {
  for (const source of [item.rawInput, (item.rawInput as { arguments?: unknown } | null)?.arguments]) {
    if (source && typeof source === 'object' && 'description' in source) {
      const desc = (source as { description?: unknown }).description;
      if (typeof desc === 'string' && desc.trim()) return desc.trim();
    }
  }
  return item.intent?.trim() || null;
}

// Terminal output is already displayed in a preformatted block. Some ACP
// agents additionally wrap it in a Markdown code fence (usually ```console),
// which would otherwise be shown as literal, redundant text. Strip only that
// outer wrapper; fences within the command's actual output remain intact.
function terminalOutput(text: string): string {
  const withoutOpeningFence = text.replace(/^```[^\r\n]*\r?\n/, '');
  return withoutOpeningFence.replace(/\r?\n```[ \t]*$/, '');
}

// A tool call spawns a sub-agent when output is attributed to it, or — before
// any arrives — when its input names a subagent type (Claude's Agent/Task tool).
function isSubagentTool(item: Extract<TranscriptItem, { kind: 'tool' }>, hasActivity: boolean): boolean {
  if (hasActivity) return true;
  const input = item.rawInput;
  return input != null && typeof input === 'object' && typeof (input as Record<string, unknown>).subagent_type === 'string';
}

export function ToolCard({ item, sessionId, enterClass, subagentActivity }: { item: Extract<TranscriptItem, { kind: 'tool' }>; sessionId: string; enterClass: string; subagentActivity?: React.ReactNode }) {
  const [open, setOpen] = useState(false);
  // Keep the body mounted slightly beyond its 225ms collapse keyframe so the
  // final frame has time to paint before React removes it.
  const { mounted: bodyMounted, closing: bodyClosing } = usePresence(open, 255);
  // Flash on status transitions (pending -> in_progress -> completed/failed)
  // rather than on every streamed output chunk, which would strobe.
  const statusFlash = useUpdateFlash(item.status);
  const { text: contentBody, images, diffs } = parseToolContent(item.content);
  // Terminal chunks are delivered independently of tool-call updates. Prefer
  // that live buffer whenever present; the completion event still contains a
  // durable terminal snapshot for transcript replay.
  const args = formatArgs(item.rawInput);
  const isExecute = item.toolKind === 'execute';
  const command = isExecute ? terminalCommand(item) : null;
  // A non-command card's title is often the intent itself (omp titles tools by
  // it), so only show a description that adds something.
  const toolDesc = toolDescription(item);
  const description = command != null || toolDesc !== item.title.trim() ? toolDesc : null;
  const rawBody = item.terminalOutput ?? contentBody;
  const body = description != null && rawBody?.trim() === description ? null : rawBody;
  // For a plain execute call, the command *is* the args — showing it again as
  // a raw JSON "Arguments" blob under a terminal prompt line is noise. But when
  // the prompt line is only the tool's title (an MCP `execute` tool whose
  // params aren't a `command` string, say a script body), the args are the only
  // place the executed code appears, so they must stay visible.
  const showArgs = args != null && !(isExecute && command?.fromInput);
  const subagent = isSubagentTool(item, subagentActivity != null) || (item.subagents?.length ?? 0) > 0;
  const hasBody = body != null || showArgs || images.length > 0 || diffs.length > 0 || command != null || subagentActivity != null;
  useEffect(() => {
    if (images.length > 0) setOpen(true);
  }, [images.length]);
  return (
    <div className={`card${subagent ? ' subagent-card' : ''}${enterClass}${statusFlash ? ` ${statusFlash}` : ''}`}>
      <div className={`card-head${open ? ' open' : ''}`} onClick={() => hasBody && setOpen((o) => !o)}>
        <span>{hasBody ? (open ? '▾' : '▸') : '⚙'}</span>
        {subagent && (
          <svg className="subagent-icon" viewBox="0 0 24 24" role="img" aria-label="Sub-agent">
            <rect x="7" y="3" width="10" height="7" rx="2" />
            <path d="M12 10v4M6 21v-2a3 3 0 0 1 3-3h6a3 3 0 0 1 3 3v2M9.5 6.5h.01M14.5 6.5h.01" />
          </svg>
        )}
        {command != null ? (
          <span className="title tool-cmd-title">
            {description != null && <span className="tool-cmd-desc">{description}</span>}
            <span className="tool-cmd-line"><span className="tool-prompt">$</span> {command.text}</span>
          </span>
        ) : description != null ? (
          <span className="title tool-cmd-title">
            <span className="tool-cmd-desc">{description}</span>
            <span className="tool-cmd-line">{item.title}</span>
          </span>
        ) : (
          <span className="title">{item.title}</span>
        )}
        {item.subagents && item.subagents.length > 0 && <SubagentLinks sessionId={sessionId} externalIds={item.subagents} />}
        <span className={`chip ${item.status}`}>{item.status}</span>
      </div>
      {bodyMounted && hasBody && (
        <div className={`card-body-wrap${bodyClosing ? ' collapsing' : ' open entering'}`} aria-hidden={bodyClosing}>
          <div className="card-body-inner">
            <div className="card-body">
          {command != null ? (
            <>
              {command.fromInput ? (
                <ToolText label="Command" className="tool-terminal-command">{command.text}</ToolText>
              ) : showArgs && (
                <div className="tool-args">
                  <div className="tool-args-label">Arguments</div>
                  <pre>{args}</pre>
                </div>
              )}
              {body != null ? (
                <ToolText label="Output" className="tool-terminal-output">{terminalOutput(body)}</ToolText>
              ) : (
                <div className="tool-terminal-empty">(no output)</div>
              )}
              {item.terminalTruncated && <div className="tool-terminal-truncated">(output truncated)</div>}
            </>
          ) : (
            <>
              <ToolText label="Tool" className="tool-call-title">{item.title}</ToolText>
              {showArgs && (
                <div className="tool-args">
                  <div className="tool-args-label">Arguments</div>
                  <pre>{args}</pre>
                </div>
              )}
              {diffs.map((diff, index) => <UnifiedDiff key={`${diff.path}-${index}`} patch={toolDiffPatch(diff)} />)}
              {subagentActivity}
              {body != null && <ToolText label="Output" className="tool-output">{body}</ToolText>}
            </>
          )}
          {command != null && subagentActivity}
          {images.map((image, index) => <ToolResultImage key={`${'assetId' in image ? image.assetId : index}-${index}`} image={image} />)}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

export function CompactionCard({ item, enterClass }: { item: Extract<TranscriptItem, { kind: 'compaction' }>; enterClass: string }) {
  const [open, setOpen] = useState(false);
  const { mounted: bodyMounted, closing: bodyClosing } = usePresence(open, 255);
  const statusFlash = useUpdateFlash(item.status);
  const hasBody = item.summary !== '' || item.error != null;
  const title = item.status === 'running' ? 'Compacting conversation…' : item.status === 'done' ? 'Compacted conversation' : 'Compact conversation';
  const details = [
    item.trigger === 'automatic' ? 'auto' : undefined,
    item.preTokens != null && item.postTokens != null ? `${compactTokens(item.preTokens)} → ${compactTokens(item.postTokens)} tokens` : item.preTokens != null ? `${compactTokens(item.preTokens)} tokens` : undefined,
    item.durationMs != null ? `${(item.durationMs / 1000).toFixed(1)}s` : undefined,
  ].filter(Boolean).join(' · ');
  return (
    <div className={`card compaction-card${enterClass}${statusFlash ? ` ${statusFlash}` : ''}`}>
      <div className={`card-head${open ? ' open' : ''}`} onClick={() => hasBody && setOpen((o) => !o)}>
        <span>{hasBody ? (open ? '▾' : '▸') : '⚙'}</span>
        <span className="title">{title}{details && <span className="compaction-details"> · {details}</span>}</span>
        <span className={`chip ${item.status}`}>{item.status}</span>
      </div>
      {bodyMounted && hasBody && (
        <div className={`card-body-wrap${bodyClosing ? ' collapsing' : ' open entering'}`} aria-hidden={bodyClosing}>
          <div className="card-body-inner">
            <div className="card-body">
              {item.error != null && <div className="aside-error">{item.error}</div>}
              {item.summary !== '' && (
                <div className="tool-text-section">
                  <div className="tool-args-label">Retained summary</div>
                  <div className="compaction-summary markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.summary) }} onClick={handleCodeCopyClick} />
                </div>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

// Headers stay compact; opening a tool call exposes every byte of its command,
// input, and output in the body without relying on a hover tooltip or a
// fixed-height inner scroller.
function ToolText({ label, className, children }: { label: string; className: string; children: string }) {
  return (
    <div className="tool-text-section">
      <div className="tool-args-label">{label}</div>
      <pre className={className}>{children}</pre>
    </div>
  );
}

function ToolResultImage({ image }: { image: ToolImage }) {
  if ('assetId' in image) return <TranscriptImage block={image} />;
  return <img className="transcript-image" src={`data:${image.mimeType};base64,${image.data}`} alt={image.name ?? 'Tool result'} />;
}
