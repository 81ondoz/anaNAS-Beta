// SPDX-License-Identifier: AGPL-3.0-only

// The last step of "npm run build": writes a Brotli (.br) and a gzip (.gz) variant next to every text file of
// dist/ (scripts, styles, pages, SVG images, JSON), at the highest level, once, so that the backend never
// compresses anything while it serves (server/internal/api/ui.go sends the variant the browser accepts). A
// variant that is not smaller than its file is not written. Fonts and images are compressed formats already.
import { readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { extname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";

const root = fileURLToPath(new URL("./dist/", import.meta.url));
const text = new Set([".js", ".css", ".html", ".svg", ".json", ".txt", ".webmanifest"]);
const variant = new Set([".br", ".gz"]);
// Below this a variant saves less than its own headers cost.
const minimum = 512;

const each = (dir, fn) => {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) each(path, fn);
    else fn(path);
  }
};

// A variant of an earlier run whose file is gone or changed must not be served: all of them go first.
each(root, (path) => {
  if (variant.has(extname(path))) rmSync(path);
});

let files = 0;
let raw = 0;
let br = 0;
let gz = 0;
each(root, (path) => {
  if (!text.has(extname(path)) || statSync(path).size < minimum) return;
  const data = readFileSync(path);
  const out = {
    br: brotliCompressSync(data, {
      params: { [constants.BROTLI_PARAM_QUALITY]: constants.BROTLI_MAX_QUALITY, [constants.BROTLI_PARAM_SIZE_HINT]: data.length },
    }),
    gz: gzipSync(data, { level: constants.Z_BEST_COMPRESSION }),
  };
  files++;
  raw += data.length;
  if (out.br.length < data.length) {
    writeFileSync(`${path}.br`, out.br);
    br += out.br.length;
  }
  if (out.gz.length < data.length) {
    writeFileSync(`${path}.gz`, out.gz);
    gz += out.gz.length;
  }
});
const kib = (n) => `${(n / 1024).toFixed(1)} KiB`;
console.log(`precompressed ${files} files: ${kib(raw)} raw, ${kib(gz)} gzip, ${kib(br)} brotli`);
