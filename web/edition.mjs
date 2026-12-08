// SPDX-License-Identifier: AGPL-3.0-only

// The edition step of "npm run build" and "npm run typecheck". Base (ANANAS_EDITION unset or not
// "pro"): nothing to do, tsc has checked src/ already. Pro: pro/web/ must exist; its node_modules is linked to
// these (a junction on Windows), so the Pro entry, its tests and the core resolve one copy of each package; then
// the core and pro/web/ are type-checked together (tsconfig.pro.json).
import { spawnSync } from "node:child_process";
import { existsSync, lstatSync, symlinkSync } from "node:fs";
import { fileURLToPath } from "node:url";

if (process.env.ANANAS_EDITION === "pro") {
  const pro = fileURLToPath(new URL("../pro/web/", import.meta.url));
  if (!existsSync(`${pro}index.ts`)) {
    console.error("ANANAS_EDITION=pro, but pro/web/index.ts is missing: this tree has no Pro edition");
    process.exit(1);
  }
  const link = `${pro}node_modules`;
  let linked = false;
  try {
    linked = lstatSync(link).isSymbolicLink() || existsSync(`${link}/react`);
  } catch {
    // Not there yet.
  }
  if (!linked) symlinkSync(fileURLToPath(new URL("./node_modules", import.meta.url)), link, "junction");
  const tsc = spawnSync("tsc", ["--noEmit", "-p", "tsconfig.pro.json"], { stdio: "inherit", shell: true });
  process.exit(tsc.status ?? 1);
}
