import { ErrorCodes, parse, type DefaultTreeAdapterTypes } from 'parse5';
import { artifactDocument } from './artifactDocument';

const MARK = 'data-tandem-diff';
const SLUG = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const HTML_NAMESPACE = 'http://www.w3.org/1999/xhtml';
const SVG_NAMESPACE = 'http://www.w3.org/2000/svg';
const PROSE: Record<string, true> = {
  article: true, aside: true, blockquote: true, dd: true, details: true, div: true, dl: true, dt: true,
  h1: true, h2: true, h3: true, h4: true, h5: true, h6: true, li: true, ol: true, p: true, pre: true,
  section: true, summary: true, td: true, th: true, ul: true,
};
const FIGURES: Record<string, true> = { canvas: true, figure: true, img: true, picture: true };

type ElementNode = DefaultTreeAdapterTypes.Element;
type NodeWithChildren = DefaultTreeAdapterTypes.ParentNode;
export type InlineSide = 'before' | 'after';

type Block = { node: ElementNode; figure: boolean };
type Revision = { html: string; blocks: Map<string, Block>; anchors: Map<string, number>; navOffset: number; prefix: string };
const changeLabels = { added: 'Added', edited: 'Edited', removed: 'Removed', previous: 'Before edit' } as const;
type Status = keyof typeof changeLabels;
type Change = { slug: string; status: Status; block: Block };

type Unavailable = { unavailable: 'invalid' | 'unmarked' | 'unshared' };
type Comparison = {
  beforeCount: number;
  afterCount: number;
  hasChangedFigure: boolean;
  render(side: InlineSide): string;
};

function revision(html: string): Revision | Unavailable {
  if (!/data-tandem-diff/i.test(html)) return { unavailable: 'unmarked' };
  const duplicateAttributes: number[] = [];
  // A pure data parse gives offsets into the original source. Rendering a
  // serialization instead could move CSP, change scripts or lose the doctype.
  const doc = parse(html, {
    sourceCodeLocationInfo: true,
    onParseError: issue => {
      if (issue.code === ErrorCodes.duplicateAttribute) duplicateAttributes.push(issue.startOffset);
    },
  });
  const blocks = new Map<string, Block>();
  const anchors = new Map<string, number>();
  const reserved = new Set<string>();
  let body: ElementNode | undefined;
  const stack: { parent: NodeWithChildren; index: number; inBody: boolean; inBlock: boolean }[] = [
    { parent: doc, index: 0, inBody: false, inBlock: false },
  ];
  while (stack.length) {
    const scope = stack[stack.length - 1];
    const node = scope.parent.childNodes[scope.index++];
    if (!node) { stack.pop(); continue; }
    if (!('tagName' in node)) continue;
    const isBody = node.tagName === 'body' && node.namespaceURI === HTML_NAMESPACE;
    if (isBody) body = node;
    let slug: string | undefined;
    for (const attr of node.attrs) {
      const { name, value } = attr;
      if (!attr.namespace && name === MARK) slug = value;
      if (!attr.namespace && (name === 'id' || name === 'name')) anchors.set(value, (anchors.get(value) ?? 0) + 1);
      if (name.startsWith('data-tandem-inline')) reserved.add(name);
    }
    if (slug !== undefined) {
      const figure = node.namespaceURI === HTML_NAMESPACE && Object.hasOwn(FIGURES, node.tagName)
        || node.namespaceURI === SVG_NAMESPACE && node.tagName === 'svg' && 'namespaceURI' in scope.parent && scope.parent.namespaceURI === HTML_NAMESPACE;
      const prose = node.namespaceURI === HTML_NAMESPACE && Object.hasOwn(PROSE, node.tagName);
      const tag = node.sourceCodeLocation?.startTag;
      if (!scope.inBody || scope.inBlock || (!figure && !prose) || !SLUG.test(slug) || blocks.has(slug) || !tag
        || duplicateAttributes.some(offset => offset >= tag.startOffset && offset < tag.endOffset)) {
        return { unavailable: 'invalid' };
      }
      blocks.set(slug, { node, figure });
    }
    if ('content' in node) {
      // Opt-ins inside inert templates are not rendered blocks.
      stack.push({ parent: node.content, index: 0, inBody: false, inBlock: false });
    }
    if (node.childNodes.length) stack.push({
      parent: node, index: 0, inBody: scope.inBody || isBody, inBlock: scope.inBlock || slug !== undefined,
    });
  }
  if (!blocks.size || !body) return { unavailable: 'unmarked' };
  let navOffset = body.sourceCodeLocation?.endTag?.startOffset ?? body.sourceCodeLocation?.startTag?.endOffset;
  if (navOffset === undefined) {
    for (const node of body.childNodes) {
      const offset = node.sourceCodeLocation?.startOffset;
      if (offset !== undefined && (navOffset === undefined || offset < navOffset)) navOffset = offset;
    }
  }
  if (navOffset === undefined) return { unavailable: 'invalid' };
  let prefix = 'tandem-inline';
  const usedPrefixes = new Set<string>();
  for (const anchor of anchors.keys()) {
    const match = /^(tandem-inline\d*)-/.exec(anchor);
    if (match) usedPrefixes.add(match[1]);
  }
  for (let suffix = 1; usedPrefixes.has(prefix) || reserved.has(`data-${prefix}-state`); suffix++) {
    prefix = `tandem-inline${suffix}`;
  }
  return { html, blocks, anchors, navOffset, prefix };
}

function blockMarkup(template: HTMLTemplateElement, source: string, block: Block, slug: string): string | undefined {
  const location = block.node.sourceCodeLocation!;
  // Only the browser's inert template contents receive authored markup. Never
  // adopt a node into the app document (including for images, frames and CSS).
  template.innerHTML = source.slice(location.startOffset, location.endOffset);
  const element = template.content.firstElementChild;
  if (!element || element.nextElementSibling || element.getAttribute(MARK) !== slug
    || element.namespaceURI !== block.node.namespaceURI || element.localName !== block.node.tagName) return;

  // Ignore formatting of the tags themselves, attribute order and comments.
  // Text and attribute values stay exact: whitespace matters in preformatted
  // prose, inline spacing, SVG and CSS, and may be significant via authored CSS.
  const tokens = [];
  const stack: { nodes: NodeListOf<ChildNode>; index: number; text?: string }[] = [
    { nodes: template.content.childNodes, index: 0 },
  ];
  while (stack.length) {
    const scope = stack[stack.length - 1];
    const node = scope.nodes[scope.index++];
    if (node?.nodeType === Node.COMMENT_NODE) continue;
    if (node?.nodeType === Node.TEXT_NODE || node?.nodeType === Node.CDATA_SECTION_NODE) {
      scope.text = (scope.text ?? '') + (node.nodeValue ?? '');
      continue;
    }
    if (scope.text !== undefined) { tokens.push(scope.text); scope.text = undefined; }
    if (!node) { stack.pop(); tokens.push(null); continue; }
    if (node.nodeType === Node.ELEMENT_NODE) {
      const child = node as Element;
      const attrs = Array.from(child.attributes).sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
      tokens.push([child.namespaceURI, child.localName, attrs.map(attr => [attr.namespaceURI, attr.name, attr.value])]);
      stack.push({ nodes: child instanceof HTMLTemplateElement ? child.content.childNodes : child.childNodes, index: 0 });
    }
  }
  return JSON.stringify(tokens);
}

function render(rev: Revision, changes: Change[]): string {
  if (!changes.length) return artifactDocument(rev.html);
  const attribute = `data-${rev.prefix}-state`;
  const navigation = `${rev.prefix}-navigation`;
  const items: string[] = [];
  const edits: { offset: number; markup: string }[] = [];
  for (const { slug, status, block } of changes) {
    const { node, figure } = block;
    const existing = node.attrs.find(attr => !attr.namespace && attr.name === 'id');
    const anchor = existing?.value ?? `${rev.prefix}-block-${slug}`;
    // Existing IDs remain untouched. Link to them only when they are unique
    // and URL encoding cannot throw on a malformed Unicode string.
    const linkable = !existing || (rev.anchors.get(anchor) === 1 && anchor.length > 0 && !/\p{Surrogate}/u.test(anchor));
    const label = `${changeLabels[status]}${figure ? ' figure' : ''}: ${slug}`;
    items.push(linkable
      ? `<li><a target="_self" href="about:srcdoc#${encodeURIComponent(anchor)}">${label}</a></li>`
      : `<li>${label} (highlighted; no unique jump target)</li>`);
    edits.push({
      offset: node.sourceCodeLocation!.startTag!.startOffset + 1 + node.tagName.length,
      markup: ` ${attribute}="${status}"${existing ? '' : ` id="${anchor}"`}`,
    });
  }
  // Native fragment links work without scripts, including confined artifacts,
  // and use the frame's URL even when an author supplies a different base URL.
  edits.push({ offset: rev.navOffset, markup: `<style>
#${navigation}{position:fixed;inset:auto 1rem 1rem auto;z-index:2147483647;box-sizing:border-box;max-width:calc(100vw - 2rem);max-height:45vh;overflow:auto;background:#fff;color:#222;border:1px solid #777;border-radius:.4rem;padding:.65rem;font:14px/1.4 system-ui,sans-serif}
#${navigation} summary{cursor:pointer}
#${navigation} ul{margin:.4rem 0 0;padding:0 0 0 1.25rem}
#${navigation} a{color:#174da0}
[${attribute}]{outline:3px solid #3574c9!important;outline-offset:2px;scroll-margin:12px}
[${attribute}="added"]{outline-color:#26834b!important}
[${attribute}="removed"]{outline:3px dashed #b76b16!important}
</style><nav id="${navigation}" aria-label="Jump to artifact changes"><details><summary>Jump to changes (${changes.length})</summary><ul>${items.join('')}</ul></details></nav>` });
  edits.sort((a, b) => a.offset - b.offset);
  const pieces: string[] = [];
  let start = 0;
  for (const { offset, markup } of edits) {
    pieces.push(rev.html.slice(start, offset), markup);
    start = offset;
  }
  pieces.push(rev.html.slice(start));
  return artifactDocument(pieces.join(''));
}

export function compareInlineArtifacts(before: string, after: string): Comparison | Unavailable {
  const old = revision(before);
  const next = revision(after);
  if ('unavailable' in old || 'unavailable' in next) {
    return { unavailable: ('unavailable' in old && old.unavailable === 'invalid')
      || ('unavailable' in next && next.unavailable === 'invalid') ? 'invalid' : 'unmarked' };
  }
  let template: HTMLTemplateElement | undefined;
  const newer: Change[] = [];
  const edited = new Set<string>();
  let hasChangedFigure = false;
  for (const [slug, block] of next.blocks) {
    const prior = old.blocks.get(slug);
    if (!prior) { newer.push({ slug, block, status: 'added' }); continue; }
    template ??= document.createElement('template');
    const original = blockMarkup(template, before, prior, slug);
    const modified = blockMarkup(template, after, block, slug);
    if (original === undefined || modified === undefined) return { unavailable: 'invalid' };
    if (original !== modified) {
      newer.push({ slug, block, status: 'edited' });
      edited.add(slug);
      hasChangedFigure ||= prior.figure || block.figure;
    }
  }
  if (!template) return { unavailable: 'unshared' };
  const older: Change[] = [];
  for (const [slug, block] of old.blocks) {
    if (!next.blocks.has(slug)) older.push({ slug, block, status: 'removed' });
    else if (edited.has(slug)) older.push({ slug, block, status: 'previous' });
  }
  return {
    beforeCount: older.length,
    afterCount: newer.length,
    hasChangedFigure,
    render: side => side === 'before' ? render(old, older) : render(next, newer),
  };
}
