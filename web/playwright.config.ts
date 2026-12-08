// SPDX-License-Identifier: AGPL-3.0-only

import { defineConfig } from "@playwright/test";

// End-to-end tests run against the development mode of the backend: the real service with a simulated agent
// and Proxmox API, serving the frontend built into it ("npm run e2e" builds first). Nothing touches a host.
const address = "127.0.0.1:8443";
// ANANAS_E2E_URL points the tests at a development server started elsewhere (on Windows, Smart App Control may
// refuse the Go test binary: run it on the test VM, GOOS=linux go test -c ./server/internal/api).
const external = process.env.ANANAS_E2E_URL;

export default defineConfig({
  testDir: "e2e",
  testIgnore: "deployed/**", // run against a deployed instance by deploy/accept-files-ui.sh
  outputDir: "e2e/results",
  // One browser at a time, in file order: the tests share one backend and its database.
  workers: 1,
  fullyParallel: false,
  timeout: 90_000,
  reporter: [["list"]],
  use: {
    baseURL: external ?? `https://${address}`,
    ignoreHTTPSErrors: true, // the development server has a self-signed certificate
    viewport: { width: 1440, height: 900 },
    // On Windows use the installed Edge instead of downloading a browser.
    channel: process.platform === "win32" ? "msedge" : undefined,
    trace: "retain-on-failure",
  },
  webServer: external
    ? undefined
    : {
        command: "go test ./server/internal/api -run TestDevServer -count=1 -timeout 0",
        cwd: "..",
        env: { ANANAS_DEV_LISTEN: address },
        url: `https://${address}/api/v1/health`,
        ignoreHTTPSErrors: true,
        reuseExistingServer: false,
        timeout: 300_000,
      },
});
