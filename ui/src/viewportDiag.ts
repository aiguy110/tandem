// Reports viewport geometry from touch devices so layout bugs that only show
// on a phone can be read from the daemon log. Installed Android apps can come
// back from a self-reload laid out taller than the visible window (the
// gesture-navigation bar covers the bottom of the app) until the keyboard
// resizes the viewport; these snapshots capture what the browser reports in
// that state. Server log detail is capped at 200 characters, so the format is
// terse:
//   i=innerWxH vv=visualH@offsetTop s=screenH/availH c=clientH
//   sa=safeTop,safeBottom rb=#root bottom dm=display-mode fit=viewport-fit
//   dpr cr=Chrome major version, rl=1 when this page load followed a version
//   reload

const reloadAttemptKey = 'tandem.versionReloadAttempt';

function displayMode(win: Window): string {
  for (const mode of ['fullscreen', 'standalone', 'minimal-ui']) {
    if (win.matchMedia(`(display-mode: ${mode})`).matches) return mode;
  }
  return 'browser';
}

export function viewportSnapshot(win: Window, probe: HTMLElement, versionReload: boolean): string {
  const doc = win.document;
  const vv = win.visualViewport;
  const probeStyle = win.getComputedStyle(probe);
  const meta = doc.querySelector<HTMLMetaElement>('meta[name=viewport]')?.content ?? '';
  const fit = /viewport-fit\s*=\s*(\w+)/.exec(meta)?.[1] ?? 'auto';
  const root = doc.getElementById('root')?.getBoundingClientRect().bottom;
  const parts = [
    `i=${win.innerWidth}x${win.innerHeight}`,
    vv ? `vv=${Math.round(vv.height)}@${Math.round(vv.offsetTop)}` : 'vv=none',
    `s=${win.screen.height}/${win.screen.availHeight}`,
    `c=${doc.documentElement.clientHeight}`,
    `sa=${parseFloat(probeStyle.paddingTop) || 0},${parseFloat(probeStyle.paddingBottom) || 0}`,
    `rb=${root === undefined ? 'none' : Math.round(root)}`,
    `dm=${displayMode(win)}`,
    `fit=${fit}`,
    `dpr=${Math.round(win.devicePixelRatio * 100) / 100}`,
    `cr=${/Chrome\/(\d+)/.exec(win.navigator.userAgent)?.[1] ?? 'none'}`,
  ];
  if (versionReload) parts.push('rl=1');
  return parts.join(' ');
}

// Reports a snapshot on each trigger, skipping ones whose geometry matches the
// last report. Returns a function that reports on demand (e.g. once the
// daemon connection opens, since reports sent before that are dropped) and
// tears nothing down: the listeners live as long as the page.
export function installViewportDiag(
  report: (detail: string) => void,
  win: Window = window,
): ((trigger: string) => void) | undefined {
  if (!win.matchMedia('(pointer: coarse)').matches) return undefined;
  const doc = win.document;
  // Read now: App clears the marker once the reloaded bundle matches the
  // daemon, which can happen before the connection opens.
  const versionReload = win.sessionStorage.getItem(reloadAttemptKey) !== null;
  const probe = doc.createElement('div');
  probe.setAttribute('aria-hidden', 'true');
  probe.style.cssText = 'position:fixed;visibility:hidden;pointer-events:none;'
    + 'padding-top:env(safe-area-inset-top,0px);padding-bottom:env(safe-area-inset-bottom,0px)';
  doc.body.appendChild(probe);

  let last = '';
  let timer = 0;
  const emit = (trigger: string) => {
    const snapshot = viewportSnapshot(win, probe, versionReload);
    if (snapshot === last) return;
    last = snapshot;
    report(`t=${trigger} ${snapshot}`);
  };
  // Resizes arrive in bursts (keyboard animation, rotation); report the
  // settled geometry.
  const settle = (trigger: string) => () => {
    win.clearTimeout(timer);
    timer = win.setTimeout(() => emit(trigger), 300);
  };
  win.addEventListener('resize', settle('resize'), { passive: true });
  win.addEventListener('pageshow', settle('pageshow'), { passive: true });
  doc.addEventListener('visibilitychange', () => {
    if (doc.visibilityState === 'visible') settle('visible')();
  }, { passive: true });
  win.visualViewport?.addEventListener('resize', settle('vv_resize'), { passive: true });
  return (trigger: string) => {
    last = '';
    emit(trigger);
  };
}
