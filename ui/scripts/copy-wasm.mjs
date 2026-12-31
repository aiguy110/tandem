// Copy files that libraries fetch at run time into public/, so Vite serves them
// as static assets: ghostty-web's WASM engine, and the character maps, fonts,
// image decoders and color profiles pdf.js needs for some PDFs. Kept out of git
// via .gitignore.
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ui = path.join(path.dirname(fileURLToPath(import.meta.url)), '..');
const modules = path.join(ui, 'node_modules');
const dest = path.join(ui, 'public');
fs.mkdirSync(dest, { recursive: true });

const wasm = path.join(modules, 'ghostty-web', 'ghostty-vt.wasm');
if (fs.existsSync(wasm)) {
  fs.copyFileSync(wasm, path.join(dest, 'ghostty-vt.wasm'));
  console.log('[copy-wasm] ghostty-vt.wasm -> public/');
} else {
  console.warn('[copy-wasm] ghostty-vt.wasm not found — run npm install first. Terminal will use the xterm.js fallback.');
}

const pdfjs = path.join(modules, 'pdfjs-dist');
if (fs.existsSync(pdfjs)) {
  fs.rmSync(path.join(dest, 'pdfjs'), { recursive: true, force: true });
  for (const dir of ['cmaps', 'standard_fonts', 'wasm', 'iccs']) {
    fs.cpSync(path.join(pdfjs, dir), path.join(dest, 'pdfjs', dir), {
      recursive: true,
      // Document scripting is never enabled, and every supported browser has WASM.
      filter: (file) => !/^quickjs|_nowasm_fallback\.js$/.test(path.basename(file)),
    });
  }
  console.log('[copy-wasm] pdf.js data -> public/pdfjs/');
} else {
  console.warn('[copy-wasm] pdfjs-dist not found — run npm install first. PDF artifacts will not display.');
}
