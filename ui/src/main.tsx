import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { installDocumentScrollGuard } from './documentScrollGuard';
import { installPWAExternalLinkHandler } from './pwaLinks';
import { useStore } from './store';
import 'katex/dist/katex.min.css';
import './styles.css';

installPWAExternalLinkHandler();
installDocumentScrollGuard((detail) => useStore.getState().reportClientDiag({ kind: 'document_scrolled', detail }));

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
