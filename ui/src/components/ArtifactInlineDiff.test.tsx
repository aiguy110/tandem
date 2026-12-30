import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { ArtifactInlineDiff } from './ArtifactInlineDiff';

afterEach(cleanup);

const paragraph = (slug: string, content: string) => `<p data-tandem-diff="${slug}">${content}</p>`;

function compare(before: string, after: string) {
  return render(<ArtifactInlineDiff before={before} after={after} beforeLabel="rev 1" afterLabel="rev 2" />);
}

function rendered(side: 'Before' | 'After') {
  const frame = screen.getByTitle(`${side} · rev ${side === 'Before' ? 1 : 2}`) as HTMLIFrameElement;
  const template = document.createElement('template');
  template.innerHTML = frame.srcdoc;
  return { frame, content: template.content };
}

function expectJump(content: DocumentFragment, label: string, text: string) {
  const link = [...content.querySelectorAll('nav a')].find(a => a.textContent === label);
  const href = link?.getAttribute('href');
  expect(href).toMatch(/^about:srcdoc#/);
  expect(link?.getAttribute('target')).toBe('_self');
  const target = content.getElementById(decodeURIComponent(href!.slice('about:srcdoc#'.length)));
  expect(target?.textContent).toBe(text);
  return target;
}

describe('ArtifactInlineDiff', () => {
  it('marks additions and edits in the newer render and removals with their prior context', () => {
    const context = paragraph('context', 'Adjacent context');
    compare(
      paragraph('edit', 'Old recommendation') + paragraph('removed', 'Obsolete recommendation') + context,
      paragraph('edit', 'New recommendation') + paragraph('added', 'New decision') + context,
    );
    const after = rendered('After').content;
    expect(expectJump(after, 'Edited: edit', 'New recommendation')?.getAttribute('data-tandem-inline-state')).toBe('edited');
    expect(expectJump(after, 'Added: added', 'New decision')?.getAttribute('data-tandem-inline-state')).toBe('added');
    expect(after.querySelector('[data-tandem-diff="removed"]')).toBeNull();
    expect(after.querySelector('[data-tandem-diff="context"]')?.hasAttribute('data-tandem-inline-state')).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'Before' }));
    const before = rendered('Before').content;
    expect(expectJump(before, 'Before edit: edit', 'Old recommendation')?.getAttribute('data-tandem-inline-state')).toBe('previous');
    const removed = expectJump(before, 'Removed: removed', 'Obsolete recommendation');
    expect(removed?.getAttribute('data-tandem-inline-state')).toBe('removed');
    expect(removed?.nextElementSibling?.textContent).toBe('Adjacent context');
    expect(before.querySelector('[data-tandem-diff="added"]')).toBeNull();
  });

  it('compares actual figure markup and lets the reader jump to both versions', () => {
    const figure = (radius: number, color: string) => `<figure id="diagram" data-tandem-diff="path">
      <svg><style>circle { fill: ${color}; }</style><circle r="${radius}" /></svg><figcaption>Traffic path</figcaption>
    </figure>`;
    compare(figure(4, 'red'), figure(6, 'blue'));
    const after = rendered('After').content;
    const afterFigure = [...after.querySelectorAll('nav a')].find(a => a.textContent === 'Edited figure: path');
    expect(afterFigure?.getAttribute('href')).toBe('about:srcdoc#diagram');
    expect(after.getElementById('diagram')?.querySelector('circle')?.getAttribute('r')).toBe('6');
    expect(after.getElementById('diagram')?.querySelector('style')?.textContent).toContain('blue');
    fireEvent.click(screen.getByRole('button', { name: 'Before' }));
    const before = rendered('Before').content;
    expect([...before.querySelectorAll('nav a')].find(a => a.textContent === 'Before edit figure: path')?.getAttribute('href')).toBe('about:srcdoc#diagram');
    expect(before.getElementById('diagram')?.querySelector('circle')?.getAttribute('r')).toBe('4');
    expect(before.getElementById('diagram')?.querySelector('style')?.textContent).toContain('red');
  });

  it('opens the prior rendering for a removal-only diff', () => {
    const shared = paragraph('kept', 'Kept');
    compare(paragraph('removed', 'Obsolete') + shared, shared);
    expectJump(rendered('Before').content, 'Removed: removed', 'Obsolete');
  });

  it.each([
    ['unmarked revisions', '<p>Unmarked fixtures</p>', /both revisions need marked/i],
    ['unshared IDs', paragraph('different', 'Unshared'), /no .* markers in common/i],
    ['an invalid slug', paragraph('bad_slug', 'Invalid') + paragraph('shared', 'Text'), /must be unique/i],
    ['duplicate IDs', paragraph('shared', 'One') + paragraph('shared', 'Two'), /must be unique/i],
    ['duplicate attributes', '<p data-tandem-diff="shared" data-tandem-diff="again">Ambiguous</p>', /must be unique/i],
    ['nested markers', `<section data-tandem-diff="outer">${paragraph('shared', 'Nested')}</section>`, /non-nested/i],
    ['markers in templates', `<template>${paragraph('elsewhere', 'Not visible')}</template>${paragraph('shared', 'Text')}`, /must be unique/i],
  ])('explains the fallback for %s', (_case, after, explanation) => {
    compare(paragraph('shared', 'Text'), after);
    const notice = screen.getByRole('status');
    expect(notice.textContent).toMatch(explanation);
    expect(notice.textContent).toContain('Side by side');
    expect(screen.queryByTitle(/· rev/)).toBeNull();
  });

  it('ignores tag formatting and global changes but keeps whitespace that can affect rendering', () => {
    compare(
      `<style>body { color: red }</style><p class="text" data-tandem-diff="prose">A &amp; B</p><pre data-tandem-diff="code">A B</pre>${paragraph('gap', '<b>A</b> <b>B</b>')}`,
      `<style>body { color: blue }</style><p\n data-tandem-diff = 'prose' class=text>A <!-- formatting -->&#38; B</p><pre data-tandem-diff="code">A  B</pre>${paragraph('gap', '<b>A</b><b>B</b>')}`,
    );
    const after = rendered('After').content;
    expect([...after.querySelectorAll('nav li')].map(li => li.textContent)).toEqual(['Edited: code', 'Edited: gap']);
    expect(screen.getByRole('status').textContent).toMatch(/page-wide styles and script output, are not tracked/);
  });

  it('keeps CSP and author markup in an opaque frame and makes a script-free jump index', () => {
    const csp = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:">`;
    const html = (text: string) => `<!doctype html><html lang="en"><head>${csp}<base href="https://example.test/" target="_blank"></head><body class="paper">
      <p id='spoof"<&' data-tandem-diff="network"><img src="https://example.test/untrusted.png">${text}</p>
      <div id="tandem-inline-navigation">An unrelated anchor</div></body></html>`;
    compare(html('Before'), html('After'));
    const { frame, content } = rendered('After');
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
    expect(frame.srcdoc).toContain(`<head>${csp}`);
    expect(frame.srcdoc).toContain('<body class="paper">');
    expect(frame.srcdoc).toMatch(/^<!doctype html>/i);
    expect(content.querySelector('script')).toBeNull();
    expect(content.querySelector('nav')?.id).not.toBe('tandem-inline-navigation');
    expect(expectJump(content, 'Edited: network', 'After')?.id).toBe('spoof"<&');
    expect(document.querySelector('img[src="https://example.test/untrusted.png"]')).toBeNull();
  });

  it('labels an ambiguous existing anchor without rewriting it or creating a broken jump', () => {
    const changed = (text: string) => `<p id="dupe" data-tandem-diff="route">${text}</p><p id="dupe">Neighbor</p>`;
    compare(changed('Old'), changed('New'));
    const { content } = rendered('After');
    expect(content.querySelector('nav li')?.textContent).toContain('no unique jump target');
    expect(content.querySelector('nav a')).toBeNull();
    expect(content.querySelector('[data-tandem-diff="route"]')?.id).toBe('dupe');
  });
});
