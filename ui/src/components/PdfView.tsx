// PDF artifacts, drawn with pdf.js (docs/artifacts.md). Loaded on demand: the
// library and its worker are larger than the rest of the UI. Nothing in the
// document runs; pdf.js draws it, and the only live parts are links and text.

import { useEffect, useRef, useState } from 'react';
// The legacy build is the one that supports older phones.
import * as pdfjs from 'pdfjs-dist/legacy/build/pdf.mjs';
import workerSrc from 'pdfjs-dist/legacy/build/pdf.worker.min.mjs?url';
import type { PDFDocumentLoadingTask, PDFDocumentProxy } from 'pdfjs-dist';
import type { PDFViewer } from 'pdfjs-dist/legacy/web/pdf_viewer.mjs';

// Canvases beyond this many device pixels per CSS pixel cost memory on phones
// without looking sharper.
const MAX_PREVIEW_DENSITY = 2;
const LINK_TARGET_BLANK = 2;
const ANNOTATIONS_WITHOUT_FORMS = 1;
const NO_ANNOTATION_EDITOR = -1;

pdfjs.GlobalWorkerOptions.workerSrc = workerSrc;

async function openPdf(pdf: Blob): Promise<PDFDocumentLoadingTask> {
  // scripts/copy-wasm.mjs puts these beside the bundle.
  const asset = (dir: string) => new URL(`pdfjs/${dir}/`, document.baseURI).href;
  return pdfjs.getDocument({
    data: new Uint8Array(await pdf.arrayBuffer()), // pdf.js takes the buffer, so never a shared one
    cMapUrl: asset('cmaps'),
    cMapPacked: true,
    standardFontDataUrl: asset('standard_fonts'),
    wasmUrl: asset('wasm'),
    iccUrl: asset('iccs'),
  });
}

function pdfError(error: unknown): string {
  if (error instanceof Error && error.name === 'PasswordException') return 'This PDF is password-protected. Download it to open it.';
  console.warn('Could not display PDF artifact', error);
  return 'Could not display this PDF. Download it instead.';
}

/** The top of the first page, as wide as its container. */
export function PdfPreview({ pdf }: { pdf: Blob }) {
  const ref = useRef<HTMLCanvasElement>(null);
  const [state, setState] = useState<{ error?: string; ready?: boolean }>({});
  useEffect(() => {
    let live = true;
    let task: PDFDocumentLoadingTask | undefined;
    setState({});
    void (async () => {
      try {
        task = await openPdf(pdf);
        if (!live) return;
        const page = await (await task.promise).getPage(1);
        const canvas = ref.current;
        const frame = canvas?.parentElement;
        if (!live || !canvas || !frame) return;
        const density = Math.min(window.devicePixelRatio || 1, MAX_PREVIEW_DENSITY);
        const natural = page.getViewport({ scale: 1 });
        const viewport = page.getViewport({ scale: frame.clientWidth * density / natural.width });
        canvas.width = Math.floor(viewport.width);
        canvas.height = Math.floor(Math.min(viewport.height, frame.clientHeight * density));
        await page.render({ canvas, viewport }).promise;
        if (live) setState({ ready: true });
      } catch (error) {
        if (live) setState({ error: pdfError(error) });
      } finally {
        void task?.destroy();
      }
    })();
    return () => {
      live = false;
      void task?.destroy();
    };
  }, [pdf]);
  return <>
    <canvas ref={ref} className="pdf-preview" aria-hidden="true" />
    {!state.ready && <span className={`artifact-preview-status${state.error ? ' error' : ''}`}>{state.error ?? 'Loading preview…'}</span>}
  </>;
}

/** The whole document: scrolling pages, zoom, selectable text and links. */
export function PdfDocument({ pdf, title }: { pdf: Blob; title: string }) {
  const container = useRef<HTMLDivElement>(null);
  const pages = useRef<HTMLDivElement>(null);
  const viewer = useRef<PDFViewer | null>(null);
  const [error, setError] = useState('');
  const [page, setPage] = useState(1);
  const [count, setCount] = useState(0);
  const [scale, setScale] = useState(1);

  useEffect(() => {
    const box = container.current!;
    const stop = new AbortController();
    const { signal } = stop;
    let task: PDFDocumentLoadingTask | undefined;
    setError('');
    setCount(0);
    setPage(1);

    void (async () => {
      try {
        // The viewer module reads the library from this global while it is
        // evaluated, so it cannot be a static import.
        Object.assign(globalThis, { pdfjsLib: pdfjs });
        const lib = await import('pdfjs-dist/legacy/web/pdf_viewer.mjs');
        if (signal.aborted) return;
        task = await openPdf(pdf);
        if (signal.aborted) {
          void task.destroy();
          return;
        }
        const doc = await task.promise;
        if (signal.aborted) return;
        const eventBus = new lib.EventBus();
        const linkService = new lib.PDFLinkService({ eventBus, externalLinkTarget: LINK_TARGET_BLANK });
        // abortSignal is missing from the published option types.
        const options = {
          container: box,
          viewer: pages.current!,
          eventBus,
          linkService,
          removePageBorders: true,
          annotationMode: ANNOTATIONS_WITHOUT_FORMS,
          annotationEditorMode: NO_ANNOTATION_EDITOR,
          abortSignal: signal,
        };
        const view = new lib.PDFViewer(options);
        linkService.setViewer(view);
        eventBus.on('pagesinit', () => {
          view.currentScaleValue = 'auto';
          setCount(doc.numPages);
        });
        eventBus.on('pagechanging', (event: { pageNumber: number }) => setPage(event.pageNumber));
        eventBus.on('scalechanging', (event: { scale: number }) => setScale(event.scale));
        view.setDocument(doc);
        linkService.setDocument(doc);
        viewer.current = view;
      } catch (err) {
        if (!signal.aborted) setError(pdfError(err));
      }
    })();

    // A fitted document stays fitted when the window or a side panel changes.
    const resize = typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(() => {
      const view = viewer.current;
      if (!view?.pagesCount) return;
      if (view.currentScaleValue === 'auto') view.currentScaleValue = 'auto';
      view.update();
    });
    resize?.observe(box);

    // The app's viewport turns the browser's own pinch zoom off.
    let pinch: number | undefined;
    box.addEventListener('touchmove', (event) => {
      if (event.touches.length !== 2) return;
      event.preventDefault();
      const [a, b] = event.touches;
      const distance = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
      if (pinch) {
        viewer.current?.updateScale({
          scaleFactor: distance / pinch,
          origin: [(a.clientX + b.clientX) / 2, (a.clientY + b.clientY) / 2],
          drawingDelay: 400,
        });
      }
      pinch = distance;
    }, { passive: false, signal });
    const endPinch = () => { pinch = undefined; };
    box.addEventListener('touchstart', endPinch, { passive: true, signal });
    box.addEventListener('touchend', endPinch, { signal });
    box.addEventListener('touchcancel', endPinch, { signal });
    // Ctrl+wheel, which is also how a trackpad reports a pinch.
    box.addEventListener('wheel', (event) => {
      if (!event.ctrlKey) return;
      event.preventDefault();
      viewer.current?.updateScale({
        scaleFactor: Math.exp(-Math.max(-50, Math.min(50, event.deltaY)) / 200),
        origin: [event.clientX, event.clientY],
        drawingDelay: 400,
      });
    }, { passive: false, signal });

    return () => {
      stop.abort();
      resize?.disconnect();
      viewer.current?.setDocument(null as unknown as PDFDocumentProxy);
      viewer.current = null;
      void task?.destroy();
    };
  }, [pdf]);

  return <div className="pdf-view">
    {count > 0 && <div className="pdf-toolbar">
      <span>Page {page} of {count}</span>
      <button type="button" aria-label="Zoom out" title="Zoom out" onClick={() => viewer.current?.decreaseScale()}>−</button>
      <span className="pdf-zoom">{Math.round(scale * 100)}%</span>
      <button type="button" aria-label="Zoom in" title="Zoom in" onClick={() => viewer.current?.increaseScale()}>+</button>
      <button type="button" title="Fit to the window" onClick={() => { if (viewer.current) viewer.current.currentScaleValue = 'auto'; }}>Fit</button>
    </div>}
    <div className="pdf-scroll">
      <div ref={container} className="pdf-container" role="document" aria-label={title} tabIndex={0}>
        <div ref={pages} className="pdfViewer" />
      </div>
      {error ? <div className="artifact-page-status error" role="alert">{error}</div>
        : !count && <div className="artifact-page-status" role="status">Loading…</div>}
    </div>
  </div>;
}
