// SPDX-License-Identifier: AGPL-3.0-only

import { fileURLToPath } from "node:url";

import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// The edition: ANANAS_EDITION=pro takes the entry module of pro/web/ in as `@edition`; any other value,
// or none, builds the Base edition with the empty entry of src/ext/base.ts. Run "node edition.mjs" first for Pro
// (npm run build does): it links pro/web/node_modules to these, so pro/web/ resolves the same packages.
const pro = process.env.ANANAS_EDITION === "pro";
const at = (path: string) => fileURLToPath(new URL(path, import.meta.url));

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      "@edition": at(pro ? "../pro/web/index.ts" : "./src/ext/base.ts"),
      "@": at("./src"),
    },
  },
  server: {
    port: 5173,
    strictPort: true,
    fs: pro ? { allow: [at("."), at("../pro/web")] } : undefined,
    // The API of the development server (see TestDevServer in server/internal/api). The session cookie is
    // Secure, which browsers accept on http://localhost; Origin is rewritten so the same-origin check passes.
    proxy: {
      "/api": {
        target: process.env.ANANAS_API ?? "https://127.0.0.1:8443",
        secure: false,
        ws: true,
        changeOrigin: true,
        configure: (proxy) => {
          proxy.on("proxyReq", (req) => req.removeHeader("origin"));
          proxy.on("proxyReqWs", (req) => req.removeHeader("origin"));
        },
      },
    },
  },
  build: { outDir: "dist", sourcemap: false },
});
