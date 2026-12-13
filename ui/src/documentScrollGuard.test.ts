import { afterEach, describe, expect, it, vi } from 'vitest';
import { installDocumentScrollGuard } from './documentScrollGuard';

describe('installDocumentScrollGuard', () => {
  let uninstall = () => {};
  afterEach(() => {
    uninstall();
    vi.restoreAllMocks();
    Reflect.deleteProperty(window, 'visualViewport');
    document.documentElement.scrollTop = 0;
  });

  function setup(visualHeight: number) {
    const report = vi.fn();
    const scrollTo = vi.spyOn(window, 'scrollTo').mockImplementation(() => { document.documentElement.scrollTop = 0; });
    vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => { cb(0); return 1; });
    vi.spyOn(window, 'innerHeight', 'get').mockReturnValue(800);
    const viewport = Object.assign(new EventTarget(), { width: 400, height: visualHeight });
    Object.defineProperty(window, 'visualViewport', { value: viewport, configurable: true });
    uninstall = installDocumentScrollGuard(report);
    document.documentElement.scrollTop = 120;
    return { report, scrollTo, viewport };
  }

  it('scrolls a shifted document back once the keyboard has closed', () => {
    const { report, scrollTo, viewport } = setup(800);
    viewport.dispatchEvent(new Event('resize'));
    expect(scrollTo).toHaveBeenCalledWith(0, 0);
    expect(report).toHaveBeenCalledWith('trigger=viewport_resize scroll=0,120 inner=1024x800 visual=400x800');
  });

  it('leaves the offset alone while the keyboard covers the page', () => {
    const { report, scrollTo } = setup(450);
    window.dispatchEvent(new Event('focusout'));
    expect(scrollTo).not.toHaveBeenCalled();
    expect(report).not.toHaveBeenCalled();
  });
});
