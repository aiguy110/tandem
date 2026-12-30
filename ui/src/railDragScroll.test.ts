import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { edgeScrollSpeed, startRailDragScroll } from './railDragScroll';

const rect = (top: number, bottom: number) => ({ top, bottom, left: 0, right: 200 }) as DOMRect;
const drag = (type: string, clientX = 0, clientY = 0) => document.dispatchEvent(new MouseEvent(type, { clientX, clientY }));

describe('edgeScrollSpeed', () => {
  it('rests in the middle and speeds up toward and past either edge', () => {
    expect(edgeScrollSpeed(200, 0, 400)).toBe(0);
    expect(edgeScrollSpeed(390, 0, 400)).toBeGreaterThan(edgeScrollSpeed(360, 0, 400));
    expect(edgeScrollSpeed(10, 0, 400)).toBeLessThan(edgeScrollSpeed(40, 0, 400));
    expect(edgeScrollSpeed(500, 0, 400)).toBe(edgeScrollSpeed(400, 0, 400));
    expect(edgeScrollSpeed(-100, 0, 400)).toBe(-edgeScrollSpeed(400, 0, 400));
  });
});

describe('startRailDragScroll', () => {
  let scroller: HTMLElement;
  let stop: () => void;
  beforeEach(() => {
    vi.useFakeTimers();
    scroller = document.createElement('div');
    scroller.innerHTML = '<div class="session-host-divider"></div><div class="session-host-divider"></div>';
    scroller.getBoundingClientRect = () => rect(0, 400);
    // One divider pinned under the 30px head, one at the bottom: rows show in 60..370.
    scroller.children[0].getBoundingClientRect = () => rect(30, 60);
    scroller.children[1].getBoundingClientRect = () => rect(370, 400);
    const head = document.createElement('div');
    head.getBoundingClientRect = () => rect(0, 30);
    scroller.scrollTop = 1000;
    stop = startRailDragScroll(scroller, head);
  });
  afterEach(() => {
    stop();
    vi.useRealTimers();
  });

  it('keeps scrolling while the pointer is held beside the pinned dividers', () => {
    drag('dragover', 50, 365);
    vi.advanceTimersByTime(200);
    const down = scroller.scrollTop;
    expect(down).toBeGreaterThan(1050);
    drag('dragover', 50, 65);
    vi.advanceTimersByTime(200);
    expect(scroller.scrollTop).toBeLessThan(down - 50);
  });

  it('does not scroll from the middle or beside the rail', () => {
    drag('dragover', 50, 200);
    vi.advanceTimersByTime(200);
    drag('dragover', 300, 390);
    vi.advanceTimersByTime(200);
    expect(scroller.scrollTop).toBe(1000);
  });

  it('follows the pointer when rows scrolling under it turn dragover into dragenter', () => {
    drag('dragover', 50, 390);
    vi.advanceTimersByTime(200);
    drag('dragenter', 50, 200);
    vi.advanceTimersByTime(20);
    const settled = scroller.scrollTop;
    vi.advanceTimersByTime(200);
    expect(scroller.scrollTop).toBe(settled);
  });

  it('stops when the drag ends or goes silent', () => {
    drag('dragover', 50, 390);
    vi.advanceTimersByTime(1000);
    const silent = scroller.scrollTop;
    vi.advanceTimersByTime(1000);
    expect(scroller.scrollTop).toBe(silent);
    drag('dragover', 50, 390);
    drag('dragend');
    drag('dragover', 50, 390);
    vi.advanceTimersByTime(200);
    expect(scroller.scrollTop).toBe(silent);
  });
});
