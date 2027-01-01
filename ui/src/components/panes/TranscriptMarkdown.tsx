import { useMemo } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../../store';
import type { SlashCommand } from '../../wire';
import { hostRefLabel } from '../../messaging';
import { renderMarkdown } from '../../markdown';
import { PADDLER_MENTION_PREFIX, mentionSegments } from './transcriptMentionTokens';

// renderMarkdown wraps fenced code blocks with a `[data-copy-btn]` button;
// since that HTML is injected via innerHTML we can't attach a React handler
// to the button itself, so we delegate from the containing message div.
export function handleCodeCopyClick(e: React.MouseEvent<HTMLDivElement>) {
  const target = e.target as HTMLElement;
  const btn = target.closest('[data-copy-btn]') as HTMLButtonElement | null;
  if (!btn) return;
  const code = btn.parentElement?.querySelector('pre code');
  const text = code?.textContent ?? '';
  navigator.clipboard.writeText(text).then(() => {
    const prevLabel = btn.textContent;
    btn.textContent = 'Copied!';
    btn.classList.add('copied');
    window.setTimeout(() => {
      btn.textContent = prevLabel;
      btn.classList.remove('copied');
    }, 1500);
  });
}

export function SkillText({ text, commands, asideSupport = false }: { text: string; commands: SlashCommand[]; asideSupport?: boolean | null }) {
  // Keep the highlight layer in sync with the send path's token rules.
  const names = new Set(commands.map((command) => command.name));
  let offset = 0;
  const parts = mentionSegments(text, names, asideSupport).map((part) => {
    const start = offset;
    if (typeof part === 'string') {
      offset += part.length;
      return part;
    }
    offset += part.token.length;
    return <span className={part.className} key={start}>{part.token}</span>;
  });
  return <>{parts}</>;
}

// A sent user prompt rendered as markdown, with slash commands and file
// mentions still highlighted. Mentions are wrapped in the rendered HTML's text
// nodes (never inside code), so markdown syntax and mentions don't interfere.
function renderUserMarkdown(text: string, commands: SlashCommand[]): string {
  const names = new Set(commands.map((command) => command.name));
  const template = document.createElement('template');
  template.innerHTML = renderMarkdown(text);
  const walker = document.createTreeWalker(template.content, NodeFilter.SHOW_TEXT, {
    acceptNode: (candidate) =>
      candidate.parentElement?.closest('code, pre, .katex') ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT,
  });
  const nodes: Text[] = [];
  for (let node = walker.nextNode(); node; node = walker.nextNode()) nodes.push(node as Text);
  for (const node of nodes) {
    const parts = mentionSegments(node.data, names);
    if (parts.length === 1 && typeof parts[0] === 'string') continue;
    node.replaceWith(...parts.map((part) => {
      if (typeof part === 'string') return part;
      const span = document.createElement('span');
      span.className = part.className;
      span.textContent = part.token;
      return span;
    }));
  }
  return template.innerHTML;
}

// Opens the paddler a clicked `@paddler:<host>/<slug>` mention names, matching
// its host label the way references name hosts.
function openPaddlerMention(token: string) {
  const [label, slug] = token.slice(PADDLER_MENTION_PREFIX.length).split('/');
  if (!label || !slug) return;
  const { hosts, openPaddlerModal } = useStore.getState();
  const host = hosts.find((candidate) => hostRefLabel(hosts, candidate).toLowerCase() === label.toLowerCase());
  if (!host) return;
  openPaddlerModal('paddler-files', { hostId: host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id, slug });
}

export function UserMarkdown({ text, commands }: { text: string; commands: SlashCommand[] }) {
  const html = useMemo(() => renderUserMarkdown(text, commands), [text, commands]);
  return (
    <div
      className="user-content markdown"
      dangerouslySetInnerHTML={{ __html: html }}
      onClick={(event) => {
        const mention = (event.target as HTMLElement).closest('.mention-paddler');
        if (mention) openPaddlerMention(mention.textContent ?? '');
        else handleCodeCopyClick(event);
      }}
    />
  );
}
