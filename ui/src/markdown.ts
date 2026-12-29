// Minimal markdown → HTML for streamed message chunks. The text is untrusted:
// agents quote web pages, files and each other, and the result goes into the
// app's own document. `marked` passes raw HTML through by default, which would
// let a message restyle the whole app or run script, so everything below keeps
// markup in the source as visible text.

import { marked, type Token, type TokenizerThis, type RendererThis } from 'marked';
import katex from 'katex';

marked.setOptions({ gfm: true, breaks: true });

function escapeHtml(text: string): string {
  return text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}

// Formatting tags agents use in prose and table cells, honored only without
// attributes.
const FORMATTING_TAG = /^<(?:br\s*\/?|\/?(?:b|i|u|s|em|strong|sub|sup|kbd|mark|small|details|summary))>/i;

marked.use({
  tokenizer: {
    // Returning undefined (not false, which falls back to marked's own
    // tokenizer) leaves the source to the text rules, which escape it.
    html: () => undefined,
    tag(src: string) {
      const raw = FORMATTING_TAG.exec(src)?.[0];
      if (!raw) return undefined;
      return { type: 'html', raw, text: raw, block: false, inLink: false, inRawBlock: false };
    },
  },
});

// Whether following the link runs script. marked leaves entities in `href` and
// browsers ignore some characters inside a scheme, so the browser's own parser
// (in an inert template) decides what the scheme is.
function isScriptUrl(href: string): boolean {
  const template = document.createElement('template');
  template.innerHTML = `<a href="${href.replace(/"/g, '&quot;')}"></a>`;
  return /^(?:javascript|vbscript|data):/.test((template.content.firstChild as HTMLAnchorElement).protocol);
}

// Wrap fenced code blocks with a copy button; TranscriptPane handles the
// click via event delegation since this HTML is injected via innerHTML.
const renderer = new marked.Renderer();
renderer.code = ({ text, lang }) => {
  const langString = (lang || '').match(/^\S*/)?.[0];
  const cls = langString ? ` class="language-${escapeHtml(langString)}"` : '';
  const code = escapeHtml(text.replace(/\n$/, '')) + '\n';
  return (
    `<div class="code-block">` +
    `<button type="button" class="code-copy-btn" data-copy-btn aria-label="Copy code">Copy</button>` +
    `<pre><code${cls}>${code}</code></pre>` +
    `</div>\n`
  );
};
marked.use({ renderer });
marked.use({
  renderer: {
    link({ href, tokens }) {
      return isScriptUrl(href) ? this.parser.parseInline(tokens) : false;
    },
  },
});

// Keep math as marked tokens instead of post-processing the generated HTML:
// that means a `$...$` inside a code span/fence stays literal code.  KaTeX is
// deliberately configured not to trust HTML-like commands in model output.
function renderMath(source: string, displayMode: boolean): string {
  return katex.renderToString(source.trim(), {
    displayMode,
    throwOnError: false,
    trust: false,
    strict: 'warn',
  });
}

// GFM strikethrough misfires constantly on prose that uses `~` for
// approximation ("~5 min", "10~20"). Take over every `~` run before marked's
// own `del` tokenizer sees it, and only strike when the tildes look like real
// delimiters: whitespace (or start of input) left of the opener, whitespace
// (or end of input) right of the closer, and non-whitespace hugging the inside
// of both.
const STRIKE_DOUBLE = /^~~(?=[^\s~])([^\n]*?[^\s~])~~(?=\s|$)/;
const STRIKE_SINGLE = /^~(?=[^\s~])([^~\n]*[^\s~])~(?=\s|$)/;

interface TildeToken {
  type: 'tilde';
  raw: string;
  text: string;
  tokens?: Token[];
}

function afterWhitespace(tokens: { raw?: string }[]): boolean {
  const raw = tokens[tokens.length - 1]?.raw;
  if (!raw) return true;
  return /\s$/.test(raw);
}

marked.use({
  extensions: [
    {
      name: 'tilde',
      level: 'inline',
      start(src: string) {
        return src.indexOf('~');
      },
      tokenizer(this: TokenizerThis, src: string, tokens: Token[]): TildeToken | undefined {
        if (!src.startsWith('~')) return undefined;
        if (afterWhitespace(tokens)) {
          const match = STRIKE_DOUBLE.exec(src) ?? STRIKE_SINGLE.exec(src);
          if (match) {
            return {
              type: 'tilde',
              raw: match[0],
              text: match[1],
              tokens: this.lexer.inlineTokens(match[1]),
            };
          }
        }
        // Not a strikethrough: emit the tilde run literally so marked's `del`
        // tokenizer never gets a crack at it.
        const run = /^~+/.exec(src)![0];
        return { type: 'tilde', raw: run, text: run, tokens: undefined };
      },
      renderer(this: RendererThis, token: Token) {
        const tok = token as TildeToken;
        if (!tok.tokens) return escapeHtml(tok.text);
        return `<del>${this.parser.parseInline(tok.tokens)}</del>`;
      },
    },
  ],
});

// A rejected `$` is emitted as literal text so a later `$` can't pair with it.
function literalDollar() {
  return { type: 'inlineMath', raw: '$', text: '$', literal: true };
}

marked.use({
  extensions: [
    {
      name: 'displayMath',
      level: 'block',
      start(src: string) {
        return src.search(/(?:^|\n)(?:\$\$|\\\[)/);
      },
      tokenizer(src: string) {
        const match = /^(?:\$\$\s*\n?([\s\S]*?)\n?\$\$|\\\[\s*\n?([\s\S]*?)\n?\\\])(?:\n|$)/.exec(src);
        if (!match) return undefined;
        return { type: 'displayMath', raw: match[0], text: match[1] ?? match[2] };
      },
      renderer(token: unknown) {
        return `<div class="math-display">${renderMath((token as { text: string }).text, true)}</div>\n`;
      },
    },
    {
      name: 'inlineMath',
      level: 'inline',
      start(src: string) {
        return src.search(/(?:\\\(|\$)/);
      },
      tokenizer(src: string, tokens: Token[]) {
        const paren = /^\\\((.+?)\\\)/s.exec(src);
        if (paren) return { type: 'inlineMath', raw: paren[0], text: paren[1] };

        if (!src.startsWith('$')) return undefined;
        // Do not consume `$$` (the block tokenizer owns that syntax). Single
        // dollars are usually currency ("$0.35–0.70/hr ... **$10–20**"), so
        // follow Pandoc's tex_math_dollars rules: the opener must not follow a
        // word character and must hug non-whitespace, the closer must hug
        // non-whitespace and must not be followed by a digit.
        if (/[\p{L}\p{N}]$/u.test(tokens[tokens.length - 1]?.raw ?? '')) return literalDollar();
        const dollar = /^\$(?![\s$])([^\n$]*?[^\s$\\])\$(?![\d$])/.exec(src);
        if (dollar) return { type: 'inlineMath', raw: dollar[0], text: dollar[1] };
        return literalDollar();
      },
      renderer(token: unknown) {
        const tok = token as { text: string; literal?: boolean };
        if (tok.literal) return escapeHtml(tok.text);
        return renderMath(tok.text, false);
      },
    },
  ],
});

export function renderMarkdown(src: string): string {
  // marked.parse can return a Promise only when async:true — we keep it sync.
  return marked.parse(src, { async: false }) as string;
}
