import { describe, expect, it } from 'vitest';
import { renderMarkdown } from './markdown';

function render(src: string): HTMLElement {
  const host = document.createElement('div');
  host.innerHTML = renderMarkdown(src);
  return host;
}

describe('renderMarkdown with untrusted source', () => {
  it('shows raw HTML as text instead of applying it', () => {
    for (const src of [
      '<style>\nbutton{min-width:84px}\n</style>',
      'Here is the page:\n<!doctype html>\n<html><head><style>button{min-width:84px}</style></head>\n\n<button onclick="x()">Go</button>',
      '- item <style>button{color:red}</style>',
      '| a |\n|---|\n| <img src=x onerror=alert(1)> |',
      '<script>alert(1)</script>',
      '<kbd><img src=x onerror=alert(1) //',
      '<b onclick="alert(1)">x</b>',
      '<svg/onload=alert(1)>',
      '<!-- <img src=x onerror=alert(1)> -->',
    ]) {
      const host = render(src);
      expect(host.querySelector('style, script, img, svg, button, [onclick], [onerror]'), src).toBeNull();
    }
    expect(render('<style>\nbutton{min-width:84px}\n</style>').textContent).toContain('<style>');
  });

  it('does not let a code fence language add attributes', () => {
    const code = render('```x"onmouseover="alert(1)\nhi\n```').querySelector('code')!;
    expect(code.getAttributeNames()).toEqual(['class']);
  });

  it('drops script links and keeps ordinary ones', () => {
    for (const src of [
      '[x](javascript:alert(1))',
      '[x](JaVaScRiPt:alert(1))',
      '[x](java&#x09;script:alert(1))',
      '[x](javascript&colon;alert(1))',
      '[x](data:text/html,hi)',
      '<javascript:alert(1)>',
    ]) {
      const link = render(src).querySelector('a');
      expect(link?.protocol ?? 'none', src).not.toMatch(/^(?:javascript|data):/);
    }
    expect(render('[x](https://example.com/a)').querySelector('a')?.getAttribute('href')).toBe('https://example.com/a');
    expect(render('<https://example.com/>').querySelector('a')).not.toBeNull();
  });

  it('keeps attribute-free formatting tags', () => {
    expect(render('| a |\n|---|\n| one<br>two |').querySelector('td br')).not.toBeNull();
    expect(render('press <kbd>K</kbd>').querySelector('kbd')?.textContent).toBe('K');
    expect(render('<details>\n<summary>More</summary>\n\n**body**\n\n</details>').querySelector('details summary')).not.toBeNull();
  });
});

describe('renderMarkdown math', () => {
  it('renders inline dollar and parenthesized LaTex', () => {
    const html = renderMarkdown('A $K_{7,1}$ matrix and \\(V^T\\).');
    expect(html).toContain('class="katex"');
    expect(html).toContain('K');
    expect(html).toContain('V');
  });

  it('renders bracketed and dollar-delimited display math', () => {
    const html = renderMarkdown('\\[\\nK_{7,1}^{\\text{translated}} = K_{7,1}R\\n\\]\n\n$$\\nV_{7,1}S\\n$$');
    expect(html.match(/class="math-display"/g)).toHaveLength(2);
    expect(html).toContain('katex-display');
  });

  it('leaves currency dollars literal', () => {
    for (const src of [
      '**4090** (24 GB, about $0.35–0.70/hr): roughly 1.3× the speed. That\'s about 20–25 hours, or **$10–20**.',
      'costs $5 and $10',
      'from $5 to $ 10',
      'pay US$5 or US$9 today',
      'between $5, then $x',
    ]) {
      const html = renderMarkdown(src);
      expect(html).not.toContain('class="katex"');
      expect(html).toContain('$');
    }
    expect(renderMarkdown('or **$10–20**.')).toContain('<strong>$10–20</strong>');
  });

  it('still renders dollar math next to punctuation', () => {
    expect(renderMarkdown('($x^2$), and $y$.')).toContain('class="katex"');
    expect(renderMarkdown('($x^2$), and $y$.').match(/class="katex"/g)).toHaveLength(2);
  });

  it('does not interpret math delimiters inside code', () => {
    const html = renderMarkdown('`$not_math$`\n\n```text\n\\[not_math\\]\n```');
    expect(html).not.toContain('class="katex"');
    expect(html).toContain('$not_math$');
    expect(html).toContain('\\[not_math\\]');
  });
});

describe('renderMarkdown strikethrough', () => {
  it('strikes delimiters surrounded by whitespace outside and text inside', () => {
    expect(renderMarkdown('a ~~gone~~ b')).toContain('<del>gone</del>');
    expect(renderMarkdown('~~gone~~')).toContain('<del>gone</del>');
    expect(renderMarkdown('a ~gone~ b')).toContain('<del>gone</del>');
    expect(renderMarkdown('~~two words~~ after')).toContain('<del>two words</del>');
  });

  it('renders inline markup inside a strikethrough', () => {
    expect(renderMarkdown('~~a **b**~~')).toContain('<del>a <strong>b</strong></del>');
  });

  it('leaves approximation tildes alone', () => {
    for (const src of [
      'takes ~5 minutes',
      'about ~10 and ~20 items',
      '10~20 items',
      'a~b~c',
      'roughly ~ 5',
      'x ~~ y',
      'costs ~$5 and ~$9',
      'range ~5-~10 units',
    ]) {
      expect(renderMarkdown(src)).not.toContain('<del>');
    }
  });

  it('requires whitespace before the opener and after the closer', () => {
    expect(renderMarkdown('pre~~gone~~ post')).not.toContain('<del>');
    expect(renderMarkdown('pre ~~gone~~post')).not.toContain('<del>');
  });

  it('requires non-whitespace inside both delimiters', () => {
    expect(renderMarkdown('a ~~ gone~~ b')).not.toContain('<del>');
    expect(renderMarkdown('a ~~gone ~~ b')).not.toContain('<del>');
  });

  it('keeps tildes literal inside code', () => {
    const html = renderMarkdown('`~~code~~`\n\n```text\n~~fence~~\n```');
    expect(html).not.toContain('<del>');
    expect(html).toContain('~~code~~');
    expect(html).toContain('~~fence~~');
  });
});
