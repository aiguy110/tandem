import { lazy, Suspense, type ComponentType } from 'react';

// pdf.js loads only once a PDF artifact is on screen. A tab left open across a
// daemon update asks for a file that is gone; that must not take the app down.
function lazyPdf<P extends object>(pick: (module: typeof import('./PdfView')) => ComponentType<P>, className: string) {
  return lazy(() => import('./PdfView').then(
    (module) => ({ default: pick(module) }),
    (error: unknown) => {
      console.warn('Could not load the PDF viewer', error);
      const Failed: ComponentType<P> = () => <div className={`${className} error`} role="alert">Could not load the PDF viewer. Reload Tandem.</div>;
      return { default: Failed };
    },
  ));
}

const PdfPreview = lazyPdf((module) => module.PdfPreview, 'artifact-preview-status');
const PdfDocument = lazyPdf((module) => module.PdfDocument, 'artifact-page-status');

export function PdfThumbnail({ pdf }: { pdf: Blob }) {
  return <Suspense fallback={<span className="artifact-preview-status">Loading preview…</span>}><PdfPreview pdf={pdf} /></Suspense>;
}

export function PdfFrame({ pdf, title }: { pdf: Blob; title: string }) {
  return <Suspense fallback={<div className="artifact-page-status" role="status">Loading…</div>}><PdfDocument pdf={pdf} title={title} /></Suspense>;
}
