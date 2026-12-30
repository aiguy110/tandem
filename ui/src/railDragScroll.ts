// Scrolls the sessions rail while a row dragged from it is held near its top or
// bottom. The browser's own drag scrolling only reacts at the scroller's very
// edge, which the sticky rail head and host dividers cover.

const EDGE_ZONE_PX = 48;
const MIN_SPEED = 120; // px/s where the zone begins
const MAX_SPEED = 900; // px/s at the edge of the visible rows and beyond it
// A held pointer still gets a dragover every 50ms (Chromium) to 350ms (older
// Firefox). Longer silence means the drag left the window or ended unseen.
const STALE_MS = 500;

/** The part of the rail not covered by its head and the dividers stacked at either end. */
function visibleRows(scroller: HTMLElement, head: HTMLElement | null): { top: number; bottom: number } {
  const bounds = scroller.getBoundingClientRect();
  const dividers = [...scroller.querySelectorAll('.session-host-divider')].map((divider) => divider.getBoundingClientRect());
  let top = head ? head.getBoundingClientRect().bottom : bounds.top;
  while (dividers.length && dividers[0].top <= top + 1) top = dividers.shift()!.bottom;
  let bottom = bounds.bottom;
  while (dividers.length && dividers.at(-1)!.bottom >= bottom - 1) bottom = dividers.pop()!.top;
  return { top, bottom };
}

/** Scroll speed in px/s (negative is up) for a pointer at `y` over rows spanning `top` to `bottom`. */
export function edgeScrollSpeed(y: number, top: number, bottom: number): number {
  const zone = Math.min(EDGE_ZONE_PX, (bottom - top) / 4);
  if (zone <= 0) return 0;
  const speed = (depth: number) => MIN_SPEED + (MAX_SPEED - MIN_SPEED) * Math.min(1, depth / zone);
  if (y < top + zone) return -speed(top + zone - y);
  if (y > bottom - zone) return speed(y - (bottom - zone));
  return 0;
}

/** Follow the drag that just started in `scroller` until it ends. Returns a cancel. */
export function startRailDragScroll(scroller: HTMLElement, head: HTMLElement | null): () => void {
  let pointer = { x: 0, y: 0, at: 0 };
  let frame = 0;
  let last = 0;
  let carry = 0; // sub-pixel remainder, so slow scrolling survives high refresh rates
  const step = (now: number) => {
    frame = 0;
    const bounds = scroller.getBoundingClientRect();
    const rows = visibleRows(scroller, head);
    const inside = pointer.x >= bounds.left && pointer.x <= bounds.right;
    const speed = inside && performance.now() - pointer.at < STALE_MS ? edgeScrollSpeed(pointer.y, rows.top, rows.bottom) : 0;
    if (!speed) {
      carry = 0;
      return;
    }
    // A stalled frame must not turn into a jump.
    carry += speed * Math.min(0.05, Math.max(0, now - last) / 1000);
    last = now;
    const pixels = Math.trunc(carry);
    carry -= pixels;
    if (pixels) scroller.scrollTop += pixels;
    frame = requestAnimationFrame(step);
  };
  const onDragMove = (event: DragEvent) => {
    pointer = { x: event.clientX, y: event.clientY, at: performance.now() };
    if (frame) return;
    last = pointer.at;
    frame = requestAnimationFrame(step);
  };
  const stop = () => {
    cancelAnimationFrame(frame);
    document.removeEventListener('dragenter', onDragMove, true);
    document.removeEventListener('dragover', onDragMove, true);
    document.removeEventListener('drop', stop, true);
    document.removeEventListener('dragend', stop, true);
  };
  // On the document: the pointer may be held above or below the rail. Chromium
  // sends dragenter instead of dragover whenever the element under the pointer
  // changed, which while scrolling is most of the time.
  document.addEventListener('dragenter', onDragMove, true);
  document.addEventListener('dragover', onDragMove, true);
  document.addEventListener('drop', stop, true);
  document.addEventListener('dragend', stop, true);
  return stop;
}
