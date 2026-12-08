// SPDX-License-Identifier: AGPL-3.0-only

import { defineConfig } from "@playwright/test";

// The Files acceptance in a real browser against a deployed instance. Run it through
// deploy/accept-files-ui.sh, which passes the instance address and the test users' passwords in the environment.
export default defineConfig({
  testDir: "e2e/deployed",
  outputDir: "e2e/results-deployed",
  workers: 1,
  fullyParallel: false,
  timeout: 180_000,
  reporter: [["list"]],
  use: {
    baseURL: process.env.ANANAS_URL,
    ignoreHTTPSErrors: true, // the instance has a self-signed certificate
    viewport: { width: 1440, height: 900 },
    channel: process.platform === "win32" ? "msedge" : undefined,
    trace: "retain-on-failure",
  },
});
