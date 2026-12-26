// How agent-authored HTML is framed, shared by the Tandem UI and the Telegram
// dashboard page (dashboardHost.ts). Keep it free of UI imports.

// The document an interactive artifact frame renders, with injected (markup for
// the frame's own use) ahead of the authored content. A srcdoc document inherits
// Tandem's base URL, so a plain `#section` link would navigate the frame to
// Tandem itself; an about:srcdoc base keeps it in the document. That base cannot
// resolve protocol-relative (`//cdn…`) URLs, so a document using them keeps the
// inherited one, as does a document that sets its own.
export function artifactDocument(html: string, injected = ''): string {
  // Keep an initial doctype first, including any leading whitespace/comments,
  // so injecting markup doesn't switch a standards-mode page to quirks.
  const offset = /^(?:[\t\n\f\r \uFEFF]|<!--[\s\S]*?-->)*<!doctype\b[^>]*>/i.exec(html)?.[0].length ?? 0;
  const keepsBase = /<base\s[^>]*\bhref\b/i.test(html) || /["'(=]\s*\/\/[a-z0-9]/i.test(html);
  return html.slice(0, offset) + injected + (keepsBase ? '' : '<base href="about:srcdoc">') + html.slice(offset);
}

// The sandbox for agent-authored HTML: scripts run, but without
// allow-same-origin the document has an opaque origin and cannot reach
// Tandem's storage (the bearer token), cookies, or DOM.
export const ARTIFACT_SANDBOX = 'allow-scripts allow-forms allow-modals allow-popups allow-popups-to-escape-sandbox allow-downloads';
