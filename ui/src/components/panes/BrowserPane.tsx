// Browser pane (D7/D13, docs/browser.md) — a session's shared browsers: a CDP
// screencast painted into a <canvas>, a control-owner wheel (grab/release), user
// input forwarding when the user holds the wheel, and the session-initiated
// takeover banner. A session may own several browser instances; the selector
// picks which one this client watches without changing the agent's target.
// Frames arrive via browserHub (out of the reactive store).
//
// Focus/bandwidth rule: mounting opts this agent's browser channel in
// (setBrowserSub) so the daemon streams only the focused, viewing client;
// unmounting opts back out and the screencast stops.

import { useEffect, useRef, useState, type ReactNode } from 'react';
import { DEFAULT_BROWSER_ID, agentBlockedOn, isLocalHost, useStore, type BrowserInstanceState, type Takeover } from '../../store';
import { browserHub, type Frame } from '../../terminal/browserHub';
import type { BrowserDialog, BrowserInputEvent, BrowserInstance, BrowserInstanceGrant, BrowserPages, BrowserSnapshot } from '../../wire';

const NO_TAKEOVERS: Takeover[] = [];
const NO_DIALOGS: BrowserDialog[] = [];
const NO_INSTANCES: BrowserInstance[] = [];
const NO_STATES: Record<string, BrowserInstanceState> = {};
const NO_GRANTS: BrowserInstanceGrant[] = [];

// The page's own words for a dialog's two answers.
function dialogChoices(type: string): { accept: string; dismiss?: string } {
  switch (type) {
    case 'beforeunload': return { accept: 'Leave page', dismiss: 'Stay on page' };
    case 'alert': return { accept: 'OK' };
    default: return { accept: 'OK', dismiss: 'Cancel' };
  }
}

// A JavaScript dialog blocks its page, and with it the agent's browser tools,
// until answered. The screencast never shows native dialogs, so this banner is
// the only place the human sees one. Answering does not need the wheel.
function DialogBanner({ sessionId, browserId, dialog, pageTitle }: { sessionId: string; browserId: string; dialog: BrowserDialog; pageTitle?: string }) {
  const answerBrowserDialog = useStore((s) => s.answerBrowserDialog);
  const [promptText, setPromptText] = useState(dialog.defaultPrompt ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const choices = dialogChoices(dialog.type);
  const answer = async (accept: boolean) => {
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      const result = await answerBrowserDialog(sessionId, browserId, dialog.targetId, accept, dialog.type === 'prompt' && accept ? promptText : undefined);
      if (result.error) throw new Error(result.error);
    } catch (e) {
      setError((e as Error).message);
    } finally { setBusy(false); }
  };
  const where = pageTitle || dialog.url || 'a page';
  return (
    <div className="takeover-banner browser-dialog-banner" role="alertdialog" aria-label={`Page dialog: ${dialog.type}`} onKeyDown={(event) => event.stopPropagation()}>
      <span>
        <b>{dialog.type === 'beforeunload' ? 'Leave page?' : `Page ${dialog.type}`}</b> on {where}
        {dialog.message ? <> — “{dialog.message}”</> : null}
        {dialog.type === 'beforeunload' ? ' Leaving discards unsaved form input.' : ''}
        {' '}The page (and the agent's browser tools) wait for an answer.
      </span>
      {dialog.type === 'prompt' && (
        <input className="browser-dialog-input" value={promptText} onChange={(event) => setPromptText(event.target.value)} aria-label="Prompt reply" />
      )}
      <button className="wheel-btn hot" disabled={busy} onClick={() => void answer(true)}>{choices.accept}</button>
      {choices.dismiss && <button className="wheel-btn" disabled={busy} onClick={() => void answer(false)}>{choices.dismiss}</button>}
      {error && <span role="status" className="browser-bar-message" title={error}>{error}</span>}
    </div>
  );
}

type BrowserIconName = 'agent' | 'user' | 'play' | 'restart' | 'keyboard' | 'wheel' | 'save' | 'close';

function BrowserIcon({ name }: { name: BrowserIconName }) {
  const paths: Record<BrowserIconName, ReactNode> = {
    agent: <><rect x="4" y="6" width="16" height="13" rx="3" /><path d="M9 2h6M12 2v4M8 12h.01M16 12h.01M8 16h8" /></>,
    user: <><path d="M7 11V6a2 2 0 0 1 4 0v4-6a2 2 0 0 1 4 0v6-4a2 2 0 0 1 4 0v7c0 5-3 8-8 8h-1c-3 0-5-1-7-4l-2-3a2 2 0 0 1 3-3l3 3" /></>,
    play: <path d="m8 5 11 7-11 7Z" />,
    restart: <><path d="M20 7v5h-5" /><path d="M19 12a7 7 0 1 0-2 5" /></>,
    keyboard: <><rect x="3" y="6" width="18" height="12" rx="2" /><path d="M7 10h.01M11 10h.01M15 10h.01M19 10h.01M7 14h10" /></>,
    wheel: <><rect x="7" y="3" width="10" height="18" rx="5" /><path d="M12 7v3" /></>,
    save: <><path d="M5 3h12l2 2v16H5Z" /><path d="M8 3v6h8V3M8 21v-7h8v7" /></>,
    close: <path d="m7 7 10 10M17 7 7 17" />,
  };
  return <svg className="browser-action-icon" viewBox="0 0 24 24" aria-hidden="true">{paths[name]}</svg>;
}

export function BrowserPane() {
  const sessionId = useStore((s) => s.focusedId)!;
  const active = useStore((s) => s.sessions[sessionId]?.browserActive ?? false);
  const owner = useStore((s) => s.sessions[sessionId]?.browserOwner ?? 'agent');
  const takeoverHeld = useStore((s) => s.sessions[sessionId]?.browserTakeoverHeld ?? false);
  const allTakeovers = useStore((s) => s.sessions[sessionId]?.takeovers ?? NO_TAKEOVERS);
  const instances = useStore((s) => s.sessions[sessionId]?.browserInstances ?? NO_INSTANCES);
  const browserStates = useStore((s) => s.sessions[sessionId]?.browserStates ?? NO_STATES);
  const viewId = useStore((s) => s.sessions[sessionId]?.browserViewId ?? DEFAULT_BROWSER_ID);
  const setBrowserView = useStore((s) => s.setBrowserView);
  const dismissTakeover = useStore((s) => s.dismissTakeover);
  const releaseBrowser = useStore((s) => s.releaseBrowser);
  const keepBrowserControl = useStore((s) => s.keepBrowserControl);
  const closeBrowserInstance = useStore((s) => s.closeBrowserInstance);
  const setBrowserWindow = useStore((s) => s.setBrowserWindow);
  const setBrowserGrant = useStore((s) => s.setBrowserGrant);
  const grants = useStore((s) => s.sessions[sessionId]?.browserGrants ?? NO_GRANTS);
  const viewedState = browserStates[viewId];
  const native = viewedState?.window === 'native';
  const nativeAvailable = !!viewedState?.nativeAvailable;
  const displayAvailable = !!viewedState?.displayAvailable;
  const surface = useStore((s) => s.sessions[sessionId]?.browserSurface);
  const setBrowserSurface = useStore((s) => s.setBrowserSurface);
  const wholeScreen = surface === 'display';
  const [windowBusy, setWindowBusy] = useState(false);
  const [windowMsg, setWindowMsg] = useState('');
  const toggleNative = async () => {
    if (windowBusy) return;
    setWindowBusy(true);
    setWindowMsg('');
    const result = await setBrowserWindow(sessionId, viewId, native ? 'mirrored' : 'native');
    setWindowMsg(result.error ?? '');
    setWindowBusy(false);
  };
  const [grantPick, setGrantPick] = useState('');
  const [grantMsg, setGrantMsg] = useState('');
  const changeGrant = async (profileId: string, enabled: boolean) => {
    setGrantMsg('');
    const result = await setBrowserGrant(sessionId, profileId, enabled);
    if (result.error) setGrantMsg(result.error);
  };
  const takeovers = allTakeovers.filter((t) => (t.browserId ?? DEFAULT_BROWSER_ID) === viewId);
  const otherTakeover = allTakeovers.find((t) => (t.browserId ?? DEFAULT_BROWSER_ID) !== viewId);
  const viewed = instances.find((instance) => instance.id === viewId);
  const dialogs = browserStates[viewId]?.dialogs ?? NO_DIALOGS;
  const agentBlocked = agentBlockedOn(browserStates[viewId]);
  const otherBlockedBrowser = instances.find((instance) => instance.id !== viewId && agentBlockedOn(browserStates[instance.id]));
  const otherDialogBrowser = instances.find((instance) => instance.id !== viewId && (browserStates[instance.id]?.dialogs?.length ?? 0) > 0);
  const setBrowserSub = useStore((s) => s.setBrowserSub);
  const toggleWheel = useStore((s) => s.toggleWheel);
  const browserInput = useStore((s) => s.browserInput);
  const browserPages = useStore((s) => s.browserPages);
  const browserNavigate = useStore((s) => s.browserNavigate);
  const [pages, setPages] = useState<BrowserPages | null>(null);
  const [address, setAddress] = useState('');
  const [editingAddress, setEditingAddress] = useState(false);
  const [navMsg, setNavMsg] = useState('');
  const [navBusy, setNavBusy] = useState(false);
  const addressRef = useRef<HTMLInputElement>(null);
  const pageURL = pages?.pages?.find((page) => page.targetId === pages.selectedTargetId)?.url ?? '';

  // A blank tab shows an empty address bar, ready for a URL.
  useEffect(() => { if (!editingAddress) setAddress(pageURL === 'about:blank' ? '' : pageURL); }, [pageURL, editingAddress]);
  useEffect(() => { setEditingAddress(false); }, [pages?.selectedTargetId]);
  useEffect(() => {
    let disposed = false;
    let timer: ReturnType<typeof setTimeout>;
    setPages(null);
    setAddress('');
    setEditingAddress(false);
    setNavMsg('');
    if (!active) return;
    const refresh = async () => {
      try {
        const result = await browserPages(sessionId);
        if (!disposed) setPages(result);
      } catch (error) {
        if (!disposed) setNavMsg((error as Error).message);
      } finally {
        if (!disposed) timer = setTimeout(() => void refresh(), 1500);
      }
    };
    void refresh();
    return () => { disposed = true; clearTimeout(timer); };
  }, [sessionId, viewId, active, browserPages]);

  const navigate = async (event: BrowserInputEvent) => {
    if (navBusy || owner !== 'user') return;
    setNavBusy(true);
    setNavMsg('');
    try {
      const result = await browserNavigate(sessionId, event);
      if (result.error) throw new Error(result.error);
      setPages(await browserPages(sessionId));
      setEditingAddress(false);
    } catch (error) {
      setNavMsg((error as Error).message);
    } finally { setNavBusy(false); }
  };
  const closePage = async (targetId: string) => {
    if (navBusy || owner !== 'user') return;
    setNavBusy(true);
    setNavMsg('');
    try {
      const result = await browserPages(sessionId, { closePage: targetId });
      if ((useStore.getState().sessions[sessionId]?.browserViewId ?? DEFAULT_BROWSER_ID) === viewId) {
        setPages(result);
      }
    } catch (error) {
      setNavMsg((error as Error).message);
    } finally { setNavBusy(false); }
  };
  const captureSnapshot = useStore((s) => s.captureSnapshot);
  const localSnapshots = useStore((s) => s.snapshots);
  const listSnapshots = useStore((s) => s.listSnapshots);
  const restartBrowser = useStore((s) => s.restartBrowser);
  const [seed, setSeed] = useState('');
  const [restartBusy, setRestartBusy] = useState(false);
  const [restartMsg, setRestartMsg] = useState('');
  // Saved profiles live on the daemon that captured them, so a session on
  // another host starts from that host's profiles.
  const sessionHostId = useStore((s) => s.sessions[sessionId]?.hostId);
  const remoteHost = !isLocalHost(sessionHostId);
  const [remoteSnapshots, setRemoteSnapshots] = useState<BrowserSnapshot[]>([]);
  const snapshots = remoteHost ? remoteSnapshots : localSnapshots;

  useEffect(() => {
    let cancelled = false;
    setRemoteSnapshots([]);
    if (!remoteHost) {
      void listSnapshots().catch(() => {});
      return;
    }
    void listSnapshots(sessionHostId).then((list) => {
      if (!cancelled) setRemoteSnapshots(list);
    }).catch(() => {});
    return () => { cancelled = true; };
  }, [listSnapshots, remoteHost, sessionHostId]);

  const doRestart = async () => {
    if (restartBusy) return;
    setRestartBusy(true);
    setRestartMsg('');
    try {
      const result = await restartBrowser(sessionId, seed || undefined);
      if (result.error) throw new Error(result.error);
    } catch (e) {
      setRestartMsg((e as Error).message);
    } finally {
      setRestartBusy(false);
    }
  };

  // Inline "capture snapshot" naming form (opens from the browser bar).
  const [capturing, setCapturing] = useState(false);
  const [snapName, setSnapName] = useState('');
  const [snapBusy, setSnapBusy] = useState(false);
  const [snapMsg, setSnapMsg] = useState('');
  const doCapture = async () => {
    const name = snapName.trim();
    if (!name || snapBusy) return;
    setSnapBusy(true);
    setSnapMsg('');
    try {
      await captureSnapshot(sessionId, name);
      if (remoteHost) setRemoteSnapshots(await listSnapshots(sessionHostId));
      setSnapMsg(`Saved profile “${name}”`);
      setSnapName('');
      setCapturing(false);
    } catch (e) {
      setSnapMsg((e as Error).message);
    } finally {
      setSnapBusy(false);
    }
  };

  const canvasRef = useRef<HTMLCanvasElement>(null);
  // Last painted image rect + device size, for canvas→page coordinate mapping.
  const rectRef = useRef({ x: 0, y: 0, w: 1, h: 1, dw: 1280, dh: 800 });
  // Local viewer zoom is intentionally independent of the remote page. It
  // magnifies and pans the screencast without sending a pinch gesture to CDP.
  const viewRef = useRef({ scale: 1, tx: 0, ty: 0 });
  const redrawRef = useRef<(() => void) | null>(null);
  type TouchState =
    | { kind: 'single'; sx: number; sy: number; lx: number; ly: number; scrolling: boolean }
    | { kind: 'pinch'; distance: number; scale: number; contentX: number; contentY: number };
  const touchRef = useRef<TouchState | null>(null);
  const pressedPointerRef = useRef<{ pointerId: number; x: number; y: number; button: BrowserInputEvent['button'] } | null>(null);
  const pendingMoveRef = useRef<BrowserInputEvent | null>(null);
  const moveFrameRef = useRef<number | null>(null);
  // Hidden field that drives the mobile soft keyboard (see onKbdInput).
  const kbdRef = useRef<HTMLTextAreaElement>(null);
  const userOwns = owner === 'user';

  // Opt this agent's browser channel in for the pane's lifetime (focus rule).
  useEffect(() => {
    setBrowserSub(sessionId);
    return () => setBrowserSub(null);
  }, [sessionId, setBrowserSub]);

  // Paint frames into the canvas (scale to fit, letterbox).
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const ctx = canvas.getContext('2d');
    if (!ctx) return;
    let disposed = false;
    let image: HTMLImageElement | null = null;
    let frame: Frame | null = null;
    let decoding = false;
    let pendingFrame: Frame | null = null;

    const redraw = () => {
      if (disposed || !image || !frame) return;
      const parent = canvas.parentElement!;
      const cw = parent.clientWidth;
      const ch = parent.clientHeight;
      const dpr = window.devicePixelRatio || 1;
      canvas.width = Math.round(cw * dpr);
      canvas.height = Math.round(ch * dpr);
      const dw = frame.meta.deviceWidth || image.width;
      const dh = frame.meta.deviceHeight || image.height;
      const fit = Math.min(cw / dw, ch / dh);
      const baseW = dw * fit;
      const baseH = dh * fit;
      const baseX = (cw - baseW) / 2;
      const baseY = (ch - baseH) / 2;
      const view = viewRef.current;
      const x = baseX + view.tx;
      const y = baseY + view.ty;
      const w = baseW * view.scale;
      const h = baseH * view.scale;
      rectRef.current = { x, y, w, h, dw, dh };
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.fillStyle = '#0b0f14';
      ctx.fillRect(0, 0, cw, ch);
      ctx.drawImage(image, x, y, w, h);
    };
    redrawRef.current = redraw;

    const decode = (f: Frame) => {
      decoding = true;
      const img = new Image();
      img.onload = () => {
        if (disposed) return;
        image = img;
        frame = f;
        redraw();
        decoding = false;
        const next = pendingFrame;
        pendingFrame = null;
        if (next) decode(next);
      };
      img.onerror = () => {
        decoding = false;
        const next = pendingFrame;
        pendingFrame = null;
        if (!disposed && next) decode(next);
      };
      img.src = 'data:image/jpeg;base64,' + f.dataB64;
    };
    // JPEG decoding is asynchronous. Keep at most one decode in flight and one
    // latest pending frame; decoding every stale frame makes the UI fall farther
    // behind during animated pages.
    const paint = (f: Frame) => {
      if (decoding) {
        pendingFrame = f;
        return;
      }
      decode(f);
    };

    const observer = new ResizeObserver(redraw);
    observer.observe(canvas.parentElement!);
    const unsub = browserHub.subscribe(sessionId, paint);
    return () => {
      disposed = true;
      redrawRef.current = null;
      observer.disconnect();
      unsub();
    };
    // `active` is a dep: the <canvas> only exists once the browser is active, so
    // the effect must re-run when it appears to attach the frame subscription.
  }, [sessionId, viewId, active]);

  // Map a client (clientX/clientY) point on the canvas to device (page) coords.
  const clientToPage = (clientX: number, clientY: number): { x: number; y: number } | null => {
    const canvas = canvasRef.current;
    if (!canvas) return null;
    const r = canvas.getBoundingClientRect();
    const { x, y, w, h, dw, dh } = rectRef.current;
    const cx = clientX - r.left - x;
    const cy = clientY - r.top - y;
    if (cx < 0 || cy < 0 || cx > w || cy > h) return null;
    return { x: Math.round((cx / w) * dw), y: Math.round((cy / h) * dh) };
  };
  // Map an event on the canvas to device (page) coordinates.
  const toPage = (e: { clientX: number; clientY: number }): { x: number; y: number } | null => clientToPage(e.clientX, e.clientY);

  const emit = (event: BrowserInputEvent) => browserInput(sessionId, event);
  // Chromium's built-in editing/navigation commands (delete-backward, caret
  // movement, etc.) key off the CDP event's windowsVirtualKeyCode, not just
  // `key`/`code` — a synthetic Backspace with no VK code reaches the page's
  // JS `keydown` listener but doesn't trigger the native character deletion.
  const VK_CODES: Record<string, number> = {
    Backspace: 8, Tab: 9, Enter: 13, Escape: 27, Delete: 46,
    ArrowLeft: 37, ArrowUp: 38, ArrowRight: 39, ArrowDown: 40, Home: 36, End: 35, PageUp: 33, PageDown: 34,
  };
  const keyCode = (e: React.KeyboardEvent) => e.keyCode || VK_CODES[e.key];
  // CDP modifier bitmask: Alt=1, Ctrl=2, Meta=4, Shift=8.
  const modifiers = (e: React.KeyboardEvent) =>
    (e.altKey ? 1 : 0) | (e.ctrlKey ? 2 : 0) | (e.metaKey ? 4 : 0) | (e.shiftKey ? 8 : 0);
  // A Ctrl/Cmd chord is a shortcut (select all, copy, …), not typed text;
  // sending its character would insert it instead. AltGr reports Ctrl+Alt but
  // does type characters.
  const typedText = (e: React.KeyboardEvent) =>
    e.key.length === 1 && (!(e.ctrlKey || e.metaKey) || e.getModifierState('AltGraph')) ? e.key : undefined;
  const emitKeyDown = (e: React.KeyboardEvent) => emit({
    kind: 'keydown', key: e.key, code: e.code, keyCode: keyCode(e),
    autoRepeat: e.repeat, modifiers: modifiers(e),
    text: typedText(e),
  });
  const emitKeyUp = (e: React.KeyboardEvent) => emit({ kind: 'keyup', key: e.key, code: e.code, keyCode: keyCode(e), modifiers: modifiers(e) });
  const emitKeyPress = (key: string, code: string) => {
    const vk = VK_CODES[key];
    emit({ kind: 'keydown', key, code, keyCode: vk });
    emit({ kind: 'keyup', key, code, keyCode: vk });
  };

  const buttonName = (button: number): BrowserInputEvent['button'] => button === 1 ? 'middle' : button === 2 ? 'right' : 'left';
  const flushMove = () => {
    moveFrameRef.current = null;
    const pending = pendingMoveRef.current;
    pendingMoveRef.current = null;
    if (pending) emit(pending);
  };
  const onPointerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!userOwns || e.pointerType !== 'mouse') return;
    const p = toPage(e);
    if (!p) return;
    e.currentTarget.focus();
    e.currentTarget.setPointerCapture(e.pointerId);
    const button = buttonName(e.button);
    pressedPointerRef.current = { pointerId: e.pointerId, x: p.x, y: p.y, button };
    emit({ kind: 'mousedown', x: p.x, y: p.y, button, buttons: e.buttons });
  };
  const onPointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!userOwns || e.pointerType !== 'mouse') return;
    const p = toPage(e);
    if (!p) return;
    if (pressedPointerRef.current?.pointerId === e.pointerId) {
      pressedPointerRef.current = { ...pressedPointerRef.current, x: p.x, y: p.y };
    }
    pendingMoveRef.current = { kind: 'mousemove', x: p.x, y: p.y, buttons: e.buttons };
    if (moveFrameRef.current === null) moveFrameRef.current = requestAnimationFrame(flushMove);
  };
  const releasePointer = (e: React.PointerEvent<HTMLDivElement>) => {
    if (e.pointerType !== 'mouse') return;
    const pressed = pressedPointerRef.current;
    if (!pressed || pressed.pointerId !== e.pointerId) return;
    const p = toPage(e) ?? pressed;
    pressedPointerRef.current = null;
    emit({ kind: 'mouseup', x: p.x, y: p.y, button: pressed.button, buttons: 0 });
    if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
  };
  const onWheel = (e: React.WheelEvent) => {
    if (!userOwns) return;
    const canvas = canvasRef.current!;
    const r = canvas.getBoundingClientRect();
    const { x, y, w, h, dw, dh } = rectRef.current;
    const cx = e.clientX - r.left - x;
    const cy = e.clientY - r.top - y;
    emit({ kind: 'wheel', x: Math.round((cx / w) * dw), y: Math.round((cy / h) * dh), deltaX: e.deltaX, deltaY: e.deltaY });
  };
  const onKeyDown = (e: React.KeyboardEvent) => {
    if (!userOwns) return;
    // We own the wheel, so this keystroke is meant for the remote page, not the
    // app. stopPropagation keeps it from bubbling to the window-level global key
    // handler — otherwise bare keys bound there fire too (e.g. Backspace =
    // agent.close would tear down the session mid-type). preventDefault alone
    // doesn't stop propagation. The mobile soft-keyboard path rides a real
    // <textarea>, which useGlobalKeys already treats as text-input scope.
    e.preventDefault();
    e.stopPropagation();
    emitKeyDown(e);
  };
  const onKeyUp = (e: React.KeyboardEvent) => {
    if (!userOwns) return;
    e.preventDefault();
    e.stopPropagation();
    emitKeyUp(e);
  };

  useEffect(() => {
    const release = () => {
      const pressed = pressedPointerRef.current;
      if (!pressed || !userOwns) return;
      pressedPointerRef.current = null;
      emit({ kind: 'mouseup', x: pressed.x, y: pressed.y, button: pressed.button, buttons: 0 });
    };
    window.addEventListener('blur', release);
    return () => {
      window.removeEventListener('blur', release);
      release();
      if (moveFrameRef.current !== null) cancelAnimationFrame(moveFrameRef.current);
      moveFrameRef.current = null;
      pendingMoveRef.current = null;
    };
  }, [sessionId, userOwns]);

  // One finger taps or scrolls the remote page. Two fingers zoom and pan only
  // this local viewer; input coordinates are mapped back through that view.
  const TAP_SLOP = 8; // px of movement before a touch counts as a scroll
  const onTouchStart = (e: React.TouchEvent) => {
    if (e.touches.length === 2) {
      const [a, b] = [e.touches[0], e.touches[1]];
      const mx = (a.clientX + b.clientX) / 2;
      const my = (a.clientY + b.clientY) / 2;
      const canvasRect = canvasRef.current!.getBoundingClientRect();
      const { x, y } = rectRef.current;
      const view = viewRef.current;
      touchRef.current = {
        kind: 'pinch', distance: Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY), scale: view.scale,
        contentX: (mx - canvasRect.left - x) / view.scale,
        contentY: (my - canvasRect.top - y) / view.scale,
      };
    } else if (userOwns && e.touches.length === 1) {
      const t = e.touches[0];
      touchRef.current = { kind: 'single', sx: t.clientX, sy: t.clientY, lx: t.clientX, ly: t.clientY, scrolling: false };
    }
  };
  const onTouchMove = (e: React.TouchEvent) => {
    const st = touchRef.current;
    if (!st) return;
    if (st.kind === 'pinch' && e.touches.length === 2) {
      const [a, b] = [e.touches[0], e.touches[1]];
      const distance = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
      const scale = Math.max(1, Math.min(4, st.scale * distance / Math.max(st.distance, 1)));
      const mx = (a.clientX + b.clientX) / 2;
      const my = (a.clientY + b.clientY) / 2;
      const canvasRect = canvasRef.current!.getBoundingClientRect();
      const current = rectRef.current;
      const baseX = current.x - viewRef.current.tx;
      const baseY = current.y - viewRef.current.ty;
      viewRef.current = scale === 1 ? { scale: 1, tx: 0, ty: 0 } : {
        scale,
        tx: mx - canvasRect.left - baseX - st.contentX * scale,
        ty: my - canvasRect.top - baseY - st.contentY * scale,
      };
      redrawRef.current?.();
      return;
    }
    if (!userOwns || st.kind !== 'single' || e.touches.length !== 1) return;
    const t = e.touches[0];
    if (!st.scrolling && Math.hypot(t.clientX - st.sx, t.clientY - st.sy) < TAP_SLOP) return;
    st.scrolling = true;
    const p = clientToPage(t.clientX, t.clientY) ?? clientToPage(st.lx, st.ly);
    if (p) emit({ kind: 'wheel', x: p.x, y: p.y, deltaX: st.lx - t.clientX, deltaY: st.ly - t.clientY });
    st.lx = t.clientX;
    st.ly = t.clientY;
  };
  const onTouchEnd = (e: React.TouchEvent) => {
    const st = touchRef.current;
    touchRef.current = null;
    if (!userOwns || !st || st.kind === 'pinch') {
      if (userOwns && e.touches.length === 1) {
        const t = e.touches[0];
        touchRef.current = { kind: 'single', sx: t.clientX, sy: t.clientY, lx: t.clientX, ly: t.clientY, scrolling: true };
      }
      return;
    }
    if (st.scrolling) return;
    const p = clientToPage(st.sx, st.sy);
    if (!p) return;
    emit({ kind: 'mousedown', x: p.x, y: p.y, buttons: 1 });
    emit({ kind: 'mouseup', x: p.x, y: p.y, buttons: 0 });
  };

  // Soft keyboard. A <canvas> can't summon a phone's on-screen keyboard, so a
  // hidden <textarea> stands in: the ⌨ button focuses it, and its events are
  // forwarded to the remote page. It always holds a single sentinel char, so
  // it's never truly empty — iOS fires no event at all on an empty field.
  //
  // Printable characters go through onKbdInput: mobile IMEs report them via
  // keydown as 229/Unidentified, but they arrive cleanly as `input` events.
  // Backspace/Enter/navigation keys fire a real keydown on both GBoard and iOS,
  // so they go through onKbdKeyDown. Backspace specifically CANNOT ride the
  // input event: resetting the field there desyncs the keyboard's own edit
  // buffer, which then swallows the next deleteContentBackward.
  const SENTINEL = ' ';
  // Some mobile IMEs report one Backspace as both a keydown and a later
  // deleteContentBackward input event. Track those expected input echoes by
  // count instead of elapsed time: an IME is free to delay the input event and
  // it will still consume exactly the keydown that already emitted. Repeated
  // keydowns each add one expected echo, while keyboards that emit input only
  // see a zero count and forward the deletion normally.
  const pendingBkspInputsRef = useRef(0);
  const resetKbd = () => {
    const el = kbdRef.current;
    if (!el) return;
    el.value = SENTINEL;
    el.setSelectionRange(SENTINEL.length, SENTINEL.length);
  };
  const focusKeyboard = () => {
    pendingBkspInputsRef.current = 0;
    resetKbd();
    kbdRef.current?.focus();
  };
  const onKbdInput = (e: React.FormEvent<HTMLTextAreaElement>) => {
    if (userOwns) {
      const ne = e.nativeEvent as InputEvent;
      switch (ne.inputType) {
        case 'insertText':
        case 'insertReplacementText':
        case 'insertCompositionText':
          pendingBkspInputsRef.current = 0;
          if (ne.data) emit({ kind: 'text', text: ne.data });
          break;
        case 'insertLineBreak':
        case 'insertParagraph':
          pendingBkspInputsRef.current = 0;
          emitKeyPress('Enter', 'Enter');
          break;
        case 'deleteContentBackward':
        case 'deleteWordBackward':
          if (pendingBkspInputsRef.current > 0) {
            pendingBkspInputsRef.current -= 1;
          } else {
            emitKeyPress('Backspace', 'Backspace');
          }
          break;
        case 'deleteContentForward':
          pendingBkspInputsRef.current = 0;
          emitKeyPress('Delete', 'Delete');
          break;
      }
    }
    resetKbd();
  };
  // Backspace, Enter and navigation keys fire a real keydown on mobile (unlike
  // printable characters, which report 229/Unidentified and go through
  // onKbdInput). Backspace is driven from here because resetting the field
  // inside the input handler desyncs the keyboard's edit buffer and swallows a
  // subsequent deleteContentBackward. We do NOT preventDefault Backspace, so
  // the field still deletes the sentinel and the input-event fallback can fire
  // on keyboards that skip keydown; pendingBkspInputsRef pairs and suppresses
  // each delayed input echo without relying on device-specific timing.
  const onKbdKeyDown = (e: React.KeyboardEvent) => {
    if (!userOwns) return;
    e.stopPropagation();
    const k = e.key;
    if (k === 'Backspace') {
      pendingBkspInputsRef.current += 1;
      emit({ kind: 'keydown', key: 'Backspace', code: 'Backspace', keyCode: VK_CODES.Backspace });
      return;
    }
    if (k.length === 1 || k === 'Enter' || k === 'Unidentified' || k === 'Process') return;
    e.preventDefault();
    emit({ kind: 'keydown', key: k, code: e.code, keyCode: VK_CODES[k] || e.keyCode });
  };
  const onKbdKeyUp = (e: React.KeyboardEvent) => {
    if (!userOwns) return;
    e.stopPropagation();
    const k = e.key;
    if (k.length === 1 || k === 'Unidentified' || k === 'Process') return;
    e.preventDefault();
    emit({ kind: 'keyup', key: k, code: e.code, keyCode: VK_CODES[k] || e.keyCode });
  };

  const [closeMsg, setCloseMsg] = useState('');
  const closeInstance = async (browserId: string, name: string) => {
    if (!window.confirm(`Close browser “${name}”? Its tabs and any changes since it opened are discarded.`)) return;
    const result = await closeBrowserInstance(sessionId, browserId);
    setCloseMsg(result.error ?? '');
  };

  return (
    <div className="pane browser-pane">
      {instances.length > 1 && (
        <div className="browser-instances" role="tablist" aria-label="Browser instances">
          {instances.map((instance) => {
            const state = browserStates[instance.id];
            const waiting = allTakeovers.some((t) => (t.browserId ?? DEFAULT_BROWSER_ID) === instance.id) || agentBlockedOn(state);
            return (
              <span key={instance.id} className={`browser-instance${instance.id === viewId ? ' selected' : ''}`}>
                <button role="tab" aria-selected={instance.id === viewId} onClick={() => setBrowserView(sessionId, instance.id)}
                  title={`${instance.name} · ${instance.sourceProfileName ? `from saved profile “${instance.sourceProfileName}”` : 'fresh profile'} · ${instance.id}`}>
                  <span className={`dot ${waiting ? 'blocked' : state?.active ? (state.owner === 'user' ? 'working' : 'idle') : 'off'}`} />
                  {instance.name}
                  {instance.sourceProfileName && instance.sourceProfileName !== instance.name && <span className="sub"> · {instance.sourceProfileName}</span>}
                </button>
                {instance.id !== DEFAULT_BROWSER_ID && (
                  <button className="browser-instance-close" aria-label={`Close browser ${instance.name}`} title="Close this browser" onClick={() => void closeInstance(instance.id, instance.name)}>×</button>
                )}
              </span>
            );
          })}
          {closeMsg && <span role="status" className="browser-bar-message">{closeMsg}</span>}
        </div>
      )}
      <div className="browser-bar">
        <div className="browser-status-group">
          <span className={`owner-badge ${owner}`}>
            <BrowserIcon name={owner === 'user' ? 'user' : 'agent'} />
            {owner === 'user' ? 'You have control' : 'Agent has control'}
          </span>
          {(restartMsg || snapMsg || navMsg || windowMsg) && <span role="status" className="browser-bar-message" title={restartMsg || snapMsg || navMsg || windowMsg}>{restartMsg || snapMsg || navMsg || windowMsg}</span>}
        </div>

        <div className="browser-seed-group">
          <label htmlFor="browser-state-seed">{instances.length > 1 ? `Restart ${viewed?.name ?? 'browser'} from` : 'Start from'}</label>
          <select id="browser-state-seed" value={seed} onChange={(e) => setSeed(e.target.value)} title="Saved browser profile to start this browser from">
            <option value="">Fresh profile</option>
            {snapshots.map((snapshot) => (
              <option key={snapshot.id} value={snapshot.id}>{snapshot.name}</option>
            ))}
          </select>
          <button className="browser-action-btn" disabled={restartBusy} onClick={() => void doRestart()}>
            <BrowserIcon name={active ? 'restart' : 'play'} />
            {restartBusy ? 'Starting…' : active ? 'Restart' : 'Start'}
          </button>
        </div>

        <div className="browser-actions">
          {active && userOwns && (
            <button className="browser-action-btn icon-only mobile-keyboard-btn" onClick={focusKeyboard} title="Show keyboard" aria-label="Show keyboard">
              <BrowserIcon name="keyboard" />
            </button>
          )}
          {(displayAvailable || wholeScreen) && (
            <button className={'browser-action-btn' + (wholeScreen ? ' primary' : '')} aria-pressed={wholeScreen}
              title={wholeScreen
                ? 'Show only the page again'
                : 'Show the browser’s whole screen, including Chrome’s own dialogs and file pickers (take control to click and type in them)'}
              onClick={() => setBrowserSurface(sessionId, wholeScreen ? undefined : 'display')}>
              {wholeScreen ? 'Page only' : 'Whole screen'}
            </button>
          )}
          {(nativeAvailable || native) && (
            <button className="browser-action-btn" disabled={windowBusy}
              title={native
                ? 'Relaunch this browser inside Tandem’s mirrored view (logins and open pages carry over)'
                : 'Relaunch this browser as a real window on the desktop of the machine running this session, for full-frame-rate viewing (logins and open pages carry over)'}
              onClick={() => void toggleNative()}>
              {windowBusy ? 'Moving…' : native ? 'Back into Tandem' : 'Open on desktop'}
            </button>
          )}
          <details className="browser-grants">
            <summary className="browser-action-btn" title="Browser requests from this session that open without asking you">
              Auto-approve{grants.length ? ` (${grants.length})` : ''}
            </summary>
            <div className="browser-grants-menu" onKeyDown={(event) => event.stopPropagation()}>
              <div className="sub">New browsers this session requests from these profiles open without asking (up to 6 open at once).</div>
              {grants.length === 0 && <div className="sub">None — every request asks you.</div>}
              {grants.map((grant) => (
                <div key={grant.profileId || 'fresh'} className="browser-grant">
                  <span>{grant.profileId ? grant.profileName || grant.profileId : 'Fresh profile'}</span>
                  <button className="browser-action-btn icon-only" aria-label="Stop auto-approving" title="Stop auto-approving" onClick={() => void changeGrant(grant.profileId, false)}>×</button>
                </div>
              ))}
              <div className="browser-grant-add">
                <select value={grantPick} onChange={(e) => setGrantPick(e.target.value)} aria-label="Profile to auto-approve">
                  <option value="">Fresh profile</option>
                  {snapshots.map((snapshot) => <option key={snapshot.id} value={snapshot.id}>{snapshot.name}</option>)}
                </select>
                <button className="browser-action-btn" disabled={grants.some((g) => g.profileId === grantPick)} onClick={() => void changeGrant(grantPick, true)}>Add</button>
              </div>
              {grantMsg && <div className="modal-err">{grantMsg}</div>}
            </div>
          </details>
          <button className={`browser-action-btn${takeoverHeld ? ' return-control' : ''}`} disabled={!active} onClick={() => toggleWheel(sessionId)}>
            <BrowserIcon name="wheel" />
            {owner === 'user' ? (takeoverHeld ? 'Return control' : 'Release control') : 'Take control'} <kbd>w</kbd>
          </button>
          {active && !capturing && (
            <button className="browser-action-btn" onClick={() => { setCapturing(true); setSnapMsg(''); }} title="Save this browser's cookies, logins and site data as a reusable saved browser profile">
              <BrowserIcon name="save" />
              Save profile
            </button>
          )}
          {active && capturing && (
            <span className="snapshot-capture">
            <input
              autoFocus
              value={snapName}
              placeholder="Saved profile name…"
              onChange={(e) => setSnapName(e.target.value)}
              onKeyDown={(e) => {
                e.stopPropagation();
                if (e.key === 'Enter') void doCapture();
                if (e.key === 'Escape') { setCapturing(false); setSnapName(''); }
              }}
            />
            <button className="browser-action-btn primary" disabled={!snapName.trim() || snapBusy} onClick={() => void doCapture()}>
              <BrowserIcon name="save" /> {snapBusy ? 'Saving…' : 'Save'}
            </button>
            <button className="browser-action-btn icon-only" title="Cancel" aria-label="Cancel saving profile" onClick={() => { setCapturing(false); setSnapName(''); }}>
              <BrowserIcon name="close" />
            </button>
          </span>
          )}
        </div>
      </div>

      {active && (
        <div className="browser-navigation" onKeyDown={(event) => event.stopPropagation()}>
          <div className="browser-page-tabs" role="tablist" aria-label="Browser pages">
            {pages?.pages?.map((page) => {
              const name = page.title || page.url || 'New tab';
              const selected = page.targetId === pages.selectedTargetId;
              return (
                <span key={page.targetId} className={`browser-page-tab${selected ? ' selected' : ''}`}>
                  <button type="button" role="tab" aria-selected={selected} title={page.url}
                    onClick={() => { void browserPages(sessionId, page.targetId).then(setPages).catch((error: Error) => setNavMsg(error.message)); }}>
                    {name}
                  </button>
                  <button type="button" className="browser-close-tab" aria-label={`Close tab: ${name}`}
                    title={userOwns ? 'Close tab' : 'Take control to close a tab'} disabled={!userOwns || navBusy}
                    onClick={() => void closePage(page.targetId)}>×</button>
                </span>
              );
            })}
            <button type="button" className="browser-new-tab" aria-label="New tab" title={userOwns ? 'New tab' : 'Take control to open a tab'} disabled={!userOwns || navBusy}
              onClick={() => {
                setNavMsg('');
                void browserPages(sessionId, { newPage: true }).then((result) => {
                  setPages(result);
                  addressRef.current?.focus();
                }).catch((error: Error) => setNavMsg(error.message));
              }}>+</button>
          </div>
          <form className="browser-address-bar" onSubmit={(event) => {
            event.preventDefault();
            const value = address.trim();
            if (!value) return;
            const url = /^[a-z][a-z\d+.-]*:/i.test(value) && !/^[^/]+:\d+(\/|$)/.test(value) ? value : `${/^(localhost|127\.|\[::1\])/.test(value) ? 'http' : 'https'}://${value}`;
            void navigate({ kind: 'navigate', url });
          }}>
            <button type="button" className="browser-action-btn icon-only" aria-label="Back" title="Back" disabled={!userOwns || navBusy || !pages?.canGoBack} onClick={() => void navigate({ kind: 'back' })}>←</button>
            <button type="button" className="browser-action-btn icon-only" aria-label="Forward" title="Forward" disabled={!userOwns || navBusy || !pages?.canGoForward} onClick={() => void navigate({ kind: 'forward' })}>→</button>
            <button type="button" className="browser-action-btn icon-only" aria-label="Reload page" title="Reload page" disabled={!userOwns || navBusy} onClick={() => void navigate({ kind: 'reload' })}><BrowserIcon name="restart" /></button>
            <input ref={addressRef} aria-label="Browser URL" value={address} disabled={!userOwns} title={userOwns ? undefined : 'Take control to navigate'} placeholder="Enter URL" autoCapitalize="off" autoCorrect="off" spellCheck={false}
              onChange={(event) => { setEditingAddress(true); setAddress(event.target.value); }}
              onKeyDown={(event) => { if (event.key === 'Escape') { setEditingAddress(false); event.currentTarget.blur(); } }} />
            <button className="browser-action-btn" type="submit" disabled={!userOwns || navBusy || !address.trim()}>Go</button>
          </form>
        </div>
      )}

      {dialogs.map((dialog) => (
        <DialogBanner key={`${dialog.targetId}-${dialog.openedAt}`} sessionId={sessionId} browserId={viewId} dialog={dialog}
          pageTitle={pages?.pages?.find((page) => page.targetId === dialog.targetId)?.title} />
      ))}
      {otherDialogBrowser && (
        <div className="takeover-banner">
          <span>A page dialog is waiting in browser <b>{otherDialogBrowser.name}</b>.</span>
          <button className="wheel-btn hot" onClick={() => setBrowserView(sessionId, otherDialogBrowser.id)}>Show it</button>
        </div>
      )}

      {agentBlocked && (
        <div className="takeover-banner" role="alert">
          <span>
            <b>{sessionId}</b> is waiting{instances.length > 1 ? ` on ${viewed?.name ?? viewId}` : ''} — you're holding control of the browser, so its browser tools are blocked.
          </span>
          <button className="wheel-btn hot" onClick={() => releaseBrowser(sessionId, viewId)}>
            Release control
          </button>
          <button className="wheel-btn" title="Keep holding the browser; the agent stays blocked until you release it" onClick={() => keepBrowserControl(sessionId, viewId)}>
            Keep control
          </button>
        </div>
      )}
      {!agentBlocked && otherBlockedBrowser && (
        <div className="takeover-banner">
          <span>The agent is waiting on browser <b>{otherBlockedBrowser.name}</b> — you're holding control of it.</span>
          <button className="wheel-btn hot" onClick={() => releaseBrowser(sessionId, otherBlockedBrowser.id)}>Release control</button>
          <button className="wheel-btn" onClick={() => setBrowserView(sessionId, otherBlockedBrowser.id)}>Show it</button>
        </div>
      )}

      {takeovers.length === 0 && otherTakeover && (
        <div className="takeover-banner">
          <span>
            The agent needs you in browser <b>{instances.find((i) => i.id === (otherTakeover.browserId ?? DEFAULT_BROWSER_ID))?.name ?? otherTakeover.browserId}</b> — {otherTakeover.reason}
          </span>
          <button className="wheel-btn hot" onClick={() => setBrowserView(sessionId, otherTakeover.browserId ?? DEFAULT_BROWSER_ID)}>
            Show it
          </button>
          <button className="wheel-btn" title="Clear this request without taking the wheel" onClick={() => void dismissTakeover(sessionId, otherTakeover.reqId)}>
            Dismiss
          </button>
        </div>
      )}

      {takeovers.length > 0 && (
        <div className="takeover-banner">
          <span>
            <b>{sessionId}</b> needs you{instances.length > 1 ? ` in ${viewed?.name ?? viewId}` : ''} — {takeovers[takeovers.length - 1].reason}
          </span>
          {owner !== 'user' && (
            <button className="wheel-btn hot" onClick={() => toggleWheel(sessionId)}>
              Take the wheel
            </button>
          )}
          <button className="wheel-btn" title="Clear this request without taking the wheel" onClick={() => void dismissTakeover(sessionId, takeovers[takeovers.length - 1].reqId)}>
            Dismiss
          </button>
        </div>
      )}

      {!active ? (
        <div className="pane-placeholder">
          <div className="big">◉</div>
          <div>
            <b>Browser</b> — no browser yet for this session. It spins up lazily the first time the agent uses a browser tool, then the live view appears here.
          </div>
        </div>
      ) : (
        <div
          className={`browser-canvas-wrap${userOwns ? ' live' : ''}`}
          tabIndex={0}
          onKeyDown={onKeyDown}
          onKeyUp={onKeyUp}
          onPointerDown={onPointerDown}
          onPointerUp={releasePointer}
          onPointerCancel={releasePointer}
          onPointerMove={onPointerMove}
          onWheel={onWheel}
          onTouchStart={onTouchStart}
          onTouchMove={onTouchMove}
          onTouchEnd={onTouchEnd}
          onTouchCancel={() => { touchRef.current = null; }}
        >
          {native && (
            <div className="browser-native-note" role="status">
              Open as a native window on the host’s desktop. This view is a mirror of it; input from either side reaches the same page, and Take control does not lock the native window.
            </div>
          )}
          <canvas ref={canvasRef} className="browser-canvas" />
          <textarea
            ref={kbdRef}
            className="browser-kbd-catcher"
            autoCapitalize="off"
            autoComplete="off"
            autoCorrect="off"
            spellCheck={false}
            aria-hidden="true"
            tabIndex={-1}
            defaultValue={SENTINEL}
            onInput={onKbdInput}
            onKeyDown={onKbdKeyDown}
            onKeyUp={onKbdKeyUp}
          />
        </div>
      )}
    </div>
  );
}
