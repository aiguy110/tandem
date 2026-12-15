// The app is a fixed viewport-height shell whose panes scroll internally; the document
// itself must stay at 0,0. Mobile browsers still scroll it programmatically:
// Chrome lifts a focused input above the on-screen keyboard by scrolling the
// document, and scrollIntoView scrolls every ancestor up to the root.
// overflow: hidden blocks only user scrolling, so nothing scrolls it back, and
// the bottom of the app (composer config bar, context meter) stays below the
// screen edge until a reload. The guard restores the origin whenever the
// keyboard is closed. While it is open, the browser's offset is what keeps the
// focused input visible, so it is left alone.

// A visual viewport this much shorter than the layout viewport means an
// on-screen keyboard (or similar inset) is covering the page.
const KEYBOARD_MIN_PX = 80;

export function installDocumentScrollGuard(
  report: (detail: string) => void,
  win: Window = window,
): () => void {
  const doc = win.document;
  let frame = 0;

  const check = (trigger: string) => {
    frame = 0;
    const root = doc.scrollingElement ?? doc.documentElement;
    const { scrollTop, scrollLeft } = root;
    if (!scrollTop && !scrollLeft) return;
    const viewport = win.visualViewport;
    if (viewport && win.innerHeight - viewport.height > KEYBOARD_MIN_PX) return;
    win.scrollTo(0, 0);
    report(`trigger=${trigger} scroll=${scrollLeft},${scrollTop} inner=${win.innerWidth}x${win.innerHeight}`
      + (viewport ? ` visual=${Math.round(viewport.width)}x${Math.round(viewport.height)}` : ''));
  };
  // Defer to the next frame so focus moves and keyboard animations settle
  // before measuring.
  const schedule = (trigger: string) => () => {
    if (!frame) frame = win.requestAnimationFrame(() => check(trigger));
  };

  const listeners: [EventTarget, string, () => void][] = [
    [win, 'scroll', schedule('scroll')],
    [win, 'focusout', schedule('focusout')],
    [win, 'pageshow', schedule('pageshow')],
    [doc, 'visibilitychange', schedule('visible')],
  ];
  if (win.visualViewport) listeners.push([win.visualViewport, 'resize', schedule('viewport_resize')]);
  for (const [target, type, listener] of listeners) target.addEventListener(type, listener, { passive: true });
  return () => {
    if (frame) win.cancelAnimationFrame(frame);
    for (const [target, type, listener] of listeners) target.removeEventListener(type, listener);
  };
}
