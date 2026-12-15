import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { installDocumentScrollGuard } from './documentScrollGuard';
import { installPWAExternalLinkHandler } from './pwaLinks';
import { useStore } from './store';
import { installViewportDiag } from './viewportDiag';
import 'katex/dist/katex.min.css';
import './styles.css';

installPWAExternalLinkHandler();
installDocumentScrollGuard((detail) => useStore.getState().reportClientDiag({ kind: 'document_scrolled', detail }));
const reportViewport = installViewportDiag((detail) => useStore.getState().reportClientDiag({ kind: 'viewport', detail }));
if (reportViewport) {
  // Reports sent before the daemon connection opens are dropped, so take the
  // load-time snapshot on connect, and again once startup layout settles.
  useStore.subscribe((state, prev) => {
    if (state.conn !== 'connected' || prev.conn === 'connected') return;
    reportViewport('open');
    window.setTimeout(() => reportViewport('open+3s'), 3000);
  });
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
