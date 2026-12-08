# Contributing to anaNAS

Thank you for your interest. anaNAS Base is free software under the GNU Affero General Public License, version 3
only (`LICENSE`); its documentation is under CC BY-SA 4.0. anaNAS is an independent project for Proxmox VE and is
not affiliated with Proxmox Server Solutions GmbH.

## Before you open a pull request

**Contributor licence agreement.** anaNAS is also offered in paid editions (Pro and Pro Max) built on top of Base.
So that a contribution to Base can ship in those editions too, every contribution is accepted only under the
contributor licence agreement in `docs/CLA.md`: you keep the copyright of your work, you license it to the project
under AGPL-3.0-only, and you also grant the maintainer the right to distribute it under other licences. A pull
request says, in its description, "I agree to the anaNAS contributor licence agreement" from the author of every
commit in it. No pull request is merged before that.

The agreement is a draft until a lawyer has read it; until then outside pull requests are not merged at all.

## The rules the code follows

The design is in `docs/ARCHITECTURE.md`. Read its invariants before changing the agent or the
backend: they bind every change. The short form:

- The NAS engine runs on the Proxmox host; the interface and its logic run in an unprivileged container that reaches
  the host only through the read-only Proxmox API and the agent's whitelisted operations.
- Every agent operation has a JSON schema in `agent/proto/`, checks every input, and has unit tests including
  malicious input. Every backend endpoint is in `api/openapi.yaml` and has integration tests against the simulated
  agent (`agent/agenttest`) and the simulated Proxmox API (`server/internal/pve/pvetest`).
- anaNAS never changes a Proxmox guest it did not create, never touches a system dataset or a guest volume, and
  never reuses a user or group ID.
- Base never imports `pro/` or `promax/`.

## Repository

| Path | What it is |
| --- | --- |
| `agent/` | The host agent (Go, static binary, `.deb` package) and its contract in `agent/proto/` |
| `server/` | The backend in the container (Go, chi, SQLite, goose migrations, WebSocket) |
| `web/` | The interface (React, TypeScript, Vite, Tailwind, TanStack Query and Router, i18next) |
| `api/openapi.yaml` | The API contract; `web/src/api/schema.d.ts` is generated from it (`npm run gen:api`) |
| `deploy/` | Build, install, update, uninstall and check scripts |
| `docs/` | Design, user guide, decisions |

## Building and testing

Go 1.26 or later, Node 22 or later, on Linux (the agent tests that start real processes are Linux-only).

```bash
go test ./...                       # every Go test
go vet ./... && gofmt -l agent/ server/
cd web && npm ci && npm run typecheck && npm run build && npm run e2e
bash deploy/licenses.sh --check     # licence gate and THIRD_PARTY_NOTICES
bash deploy/spdx.sh --check         # every source file carries its SPDX header
```

`.github/workflows/ci.yml` runs the same checks, plus `govulncheck` and `npm audit`, on every pull request.

## Style

- Everything in the repository is in English: code, comments, identifiers, documentation, commit messages and
  interface strings (other languages are i18n translations in `web/src/i18n/`; a new string goes into `en.json`
  and `it.json`).
- Small commits with conventional messages: `feat(agent): …`, `fix(web): …`, `docs: …`.
- Every new source file starts with the SPDX header of the files around it
  (`SPDX-License-Identifier: AGPL-3.0-only`).
- New dependencies must be under a licence of the allow-list in `deploy/licenses.mjs` (MIT, BSD, ISC, Apache-2.0,
  0BSD, Unlicense, OFL-1.1).
- Interface: components only from `web/src/ui/`, colours only from `web/src/ui/tokens.css`.

## Reporting a security problem

Please do not open a public issue. Write to the maintainer through the private vulnerability reporting of the
GitHub repository (Security → Report a vulnerability), with the version and the steps to reproduce.
