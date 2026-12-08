// SPDX-License-Identifier: AGPL-3.0-only

// Licence gate and third-party notices. Called by deploy/licenses.sh; see there for usage.
//
// It lists every dependency that ships: the Go modules compiled into ananas-agent and ananas-api for
// linux/amd64 (with the Go standard library), and the production tree of web/package.json. Each licence is
// read from the dependency itself (the licence file of a Go module, package.json of an npm package), checked
// against the allow-list, and written with its full text to THIRD_PARTY_NOTICES.
import { execFileSync, execSync } from "node:child_process";
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, relative } from "node:path";

// public-domain is SQLite (no licence at all, the most permissive case), added to the list of.
const ALLOWED = new Set(["MIT", "BSD-2-Clause", "BSD-3-Clause", "ISC", "Apache-2.0", "0BSD", "Unlicense", "OFL-1.1", "public-domain"]);
// Files next to a licence that are not a licence of code that ships, read by hand: they are copied into the
// notices but do not count as a licence. Key: module path and file name.
const REVIEWED = new Map([
  ["modernc.org/memory LICENSE-LOGO", "the source of the project logo, which is not compiled in"],
  ["modernc.org/sqlite LICENSE-3RD-PARTY.md", "an index of the licences of the other modules, each listed here"],
]);
const root = join(import.meta.dirname, "..");
const out = join(root, "THIRD_PARTY_NOTICES");
const check = process.argv.includes("--check");

// Licence texts are recognised by sentences that only their own text contains.
function classify(text) {
  const t = text.replace(/\s+/g, " ");
  if (/Apache License,? Version 2\.0/i.test(t)) return "Apache-2.0";
  if (/This is free and unencumbered software released into the public domain/i.test(t)) return "Unlicense";
  if (/SIL OPEN FONT LICENSE Version 1\.1/i.test(t)) return "OFL-1.1";
  if (/Permission is hereby granted, free of charge, to any person obtaining a copy/i.test(t)) return "MIT";
  if (/SQLite Is Public Domain/i.test(t)) return "public-domain";
  if (/Permission to use, copy, modify,? and(\/or)? distribute this software for any purpose with or without fee/i.test(t)) {
    return /copyright notice and this permission notice appear in all copies/i.test(t) ? "ISC" : "0BSD";
  }
  if (/Redistribution and use in source and binary forms/i.test(t)) {
    return /(Neither the name|The names? of (its|the) (contributors|authors?|copyright holders?) may not be used)/i.test(t)
      ? "BSD-3-Clause" : "BSD-2-Clause";
  }
  return "UNKNOWN";
}

const licenceFiles = (dir) =>
  readdirSync(dir).filter((f) => /^(LICEN[CS]E|COPYING|NOTICE)([.-].*)?$/i.test(f) && !/\.(go|js|ts)$/.test(f)).sort();

// An SPDX expression is allowed when every AND term, or any OR alternative, is on the list.
function allowed(expr) {
  const e = expr.replace(/[()]/g, " ").trim();
  if (/ OR /i.test(e)) return e.split(/ OR /i).some((p) => allowed(p));
  if (/ AND /i.test(e)) return e.split(/ AND /i).every((p) => allowed(p));
  return ALLOWED.has(e);
}

const entries = [];
const problems = [];

// ---- Go
// --go-from DIR: what deploy/lib/golicenses.sh collected where Go runs (the build VM), instead of running go here.
const goFrom = process.argv.includes("--go-from") ? process.argv[process.argv.indexOf("--go-from") + 1] : "";
let goVersion, goLicence, listed;
if (goFrom) {
  goVersion = readFileSync(join(goFrom, "goversion"), "utf8").trim();
  goLicence = readFileSync(join(goFrom, "GOROOT_LICENSE"), "utf8");
  listed = readFileSync(join(goFrom, "modules.tsv"), "utf8").split("\n").filter(Boolean)
    .map((l) => { const [p, v, rel] = l.split("\t"); return [p, v, join(goFrom, rel)].join("\t"); }).join("\n");
} else {
  const env = { ...process.env, GOOS: "linux", GOARCH: "amd64", CGO_ENABLED: "0" };
  const goroot = execFileSync("go", ["env", "GOROOT"], { encoding: "utf8", env }).trim();
  goVersion = execFileSync("go", ["env", "GOVERSION"], { encoding: "utf8", env }).trim();
  goLicence = readFileSync(join(goroot, "LICENSE"), "utf8");
  listed = execFileSync("go", ["list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}",
    "./agent/cmd/ananas-agent", "./server/cmd/ananas-api"], { cwd: root, encoding: "utf8", env });
}
// The release is built with the toolchain go.mod names and the hosted run installs that one. The notices state the
// standard library of that version, so a different Go here would write a file the hosted run refuses.
const pinned = /^toolchain (\S+)\s*$/m.exec(readFileSync(join(root, "go.mod"), "utf8"))?.[1];
if (pinned && pinned !== goVersion) {
  console.error(`go.mod names the toolchain ${pinned} but Go here is ${goVersion}: build with that one, or name this one (go mod edit -toolchain=${goVersion})`);
  process.exit(1);
}
entries.push({ kind: "Go", name: "Go standard library", version: goVersion, licence: "BSD-3-Clause", texts: [goLicence] });
const modules = new Map();
for (const line of listed.split("\n").filter(Boolean)) {
  const [path, version, dir] = line.split("\t");
  modules.set(path, { path, version, dir });
}
for (const m of modules.values()) {
  const files = licenceFiles(m.dir);
  const texts = files.map((f) => readFileSync(join(m.dir, f), "utf8"));
  const kinds = [...new Set(files.map((f, i) => (/^NOTICE/i.test(f) || REVIEWED.has(m.path + " " + f) ? "" : classify(texts[i]))).filter(Boolean))];
  const licence = kinds.length ? kinds.join(" AND ") : "NO LICENCE FILE";
  if (!kinds.length || !allowed(licence)) problems.push(`Go ${m.path} ${m.version}: ${licence}`);
  entries.push({ kind: "Go", name: m.path, version: m.version, licence, texts });
}

// ---- Frontend: the production tree, as npm resolved it in web/node_modules.
const web = join(root, "web");
if (!existsSync(join(web, "node_modules"))) {
  console.error("web/node_modules is missing: run npm ci in web/ first");
  process.exit(1);
}
const parseable = execSync("npm ls --omit=dev --all --parseable", { cwd: web, encoding: "utf8" });
const seen = new Set();
for (const dir of parseable.split(/\r?\n/).filter(Boolean)) {
  if (relative(web, dir) === "" || !existsSync(join(dir, "package.json"))) continue;
  const pkg = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"));
  // A package built for one system (`os`, `cpu`) is a native program of the build tools, a different one on each
  // machine: none of them reaches the browser, and listing the one of this machine would make the file differ.
  if (pkg.os || pkg.cpu) continue;
  const id = `${pkg.name}@${pkg.version}`;
  if (seen.has(id)) continue;
  seen.add(id);
  let licence = typeof pkg.license === "string" ? pkg.license : pkg.license?.type;
  if (!licence && Array.isArray(pkg.licenses)) licence = pkg.licenses.map((l) => l.type ?? l).join(" OR ");
  licence ||= "NO LICENCE FIELD";
  const files = licenceFiles(dir);
  const texts = files.map((f) => readFileSync(join(dir, f), "utf8"));
  if (!allowed(licence)) problems.push(`npm ${id}: ${licence}`);
  entries.push({ kind: "npm", name: pkg.name, version: pkg.version, licence, texts,
    note: files.length ? "" : "The package ships no licence file; its package.json declares " + licence + "." });
}

// By code unit, not by the rules of a language: the order must be the same on every machine that checks the file.
const order = (a, b) => (a < b ? -1 : a > b ? 1 : 0);
entries.sort((a, b) => order(a.kind, b.kind) || order(a.name, b.name) || order(a.version, b.version));
const lines = [
  "THIRD-PARTY NOTICES",
  "",
  "anaNAS includes the following third-party software. This file is generated by deploy/licenses.sh from the",
  "dependencies themselves; do not edit it by hand.",
  "",
  ...entries.map((e) => `- ${e.kind} ${e.name} ${e.version}: ${e.licence}`),
  "",
];
for (const e of entries) {
  lines.push("=".repeat(100), `${e.kind} ${e.name} ${e.version} (${e.licence})`, "=".repeat(100), "");
  if (e.note) lines.push(e.note, "");
  for (const t of e.texts) lines.push(t.replace(/\r\n/g, "\n").trimEnd(), "");
}
// The separate programs of the agent package (rclone, the libimobiledevice stack): written by hand in
// deploy/notices/programs.txt with the source offer, followed by their licence texts (debt).
const notice = (p) => readFileSync(join(root, p), "utf8").replace(/\r\n/g, "\n").trimEnd();
lines.push("=".repeat(100), notice("deploy/notices/programs.txt"), "", "=".repeat(100),
  "rclone (MIT)", "=".repeat(100), "", notice("deploy/rclone/COPYING"), "", "=".repeat(100),
  "libplist, libimobiledevice-glue, libusbmuxd, libtatsu, libimobiledevice (LGPL-2.1-or-later)", "=".repeat(100), "",
  notice("deploy/notices/LGPL-2.1.txt"), "");
const text = lines.join("\n");

console.log(`${entries.length} dependencies: ${entries.filter((e) => e.kind === "Go").length} Go, ${entries.filter((e) => e.kind === "npm").length} npm`);
if (problems.length) {
  console.error("licences outside the allow-list (" + [...ALLOWED].join(", ") + "):\n  " + problems.join("\n  "));
  process.exit(1);
}
if (check) {
  const old = existsSync(out) ? readFileSync(out, "utf8") : "";
  if (old !== text) {
    const was = old.split("\n");
    const now = text.split("\n");
    const at = now.findIndex((l, i) => l !== was[i]);
    console.error("THIRD_PARTY_NOTICES is out of date: run bash deploy/licenses.sh and commit it");
    console.error(`first difference at line ${at + 1}: in the file "${was[at] ?? "(end)"}", generated "${now[at] ?? "(end)"}"`);
    process.exit(1);
  }
  console.log("THIRD_PARTY_NOTICES is up to date");
} else {
  writeFileSync(out, text);
  console.log("written: THIRD_PARTY_NOTICES");
}
