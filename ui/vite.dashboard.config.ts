import { defineConfig } from 'vite';

// The Telegram dashboard page (src/dashboardHost.ts). It is built apart from
// the Tandem UI because internal/dashboardhost serves only this directory.
export default defineConfig({
  root: 'dashboard-host',
  publicDir: false,
  build: {
    target: 'es2022',
    outDir: '../dist/dashboard-host',
    emptyOutDir: true,
  },
});
