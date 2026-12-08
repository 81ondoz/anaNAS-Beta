# anaNAS architecture

anaNAS turns a Proxmox VE host into a NAS. This document describes how it is built and the rules that keep it safe.

## Overview

The interface and its logic run in an unprivileged LXC container; all work on data happens on the host. There are
only two channels from the container to the host: the Proxmox API, **read-only**, for inventory (disks, SMART,
storages, the state of the container itself), and `ananas-agent` for every write and for everything else.

```text
 Browser ──HTTPS──▶ LXC ananas-ui (disposable)
                    React web app + Go API, SQLite (desired state)
                    scheduler, job queue, notifications, reconciler
                       │ read-only token             │ mTLS, fixed operations
 ┌─ Proxmox VE host ───▼─────────────────────────────▼─────────────────┐
 │              Proxmox API                   ananas-agent            │
 │          (disks, SMART, storages)   (validated operations, audit)  │
 │                                                 │                   │
 │      ┌──────────────┬───────────────┬───────────┴────┐              │
 │      ▼              ▼               ▼                ▼              │
 │     ZFS        Samba / NFS    libimobiledevice     rclone           │
 │ pools, datasets, wsdd2, Avahi, usbmuxd,        OneDrive, iCloud,    │
 │ snapshots,     Time Machine    iPhone backup   Google Drive, WebDAV │
 └─────────────────────▲───────────────▲───────────────▲───────────────┘
                       │ SMB, NFS      │ USB           │ sync
                  LAN clients        iPhone           Cloud
```

- **Container `ananas-ui`:** web app, API, SQLite database with the desired state, scheduler, job queue,
  notifications. It can be destroyed and recreated from the configuration backup.
- **`ananas-agent`:** a static binary on the host; it runs only a fixed list of operations and owns only its own
  files (`/etc/ananas/`, the Samba and NFS include files, the binaries in `/opt/ananas/`).
- **NAS engine:** standard Debian packages (Samba, NFS, wsdd2, Avahi, usbmuxd, libimobiledevice) plus a pinned
  rclone; none of them is a Proxmox dependency.
- **Reconciler:** on every change, or on "Re-apply configuration", it translates the desired state into agent
  operations and checks the result, so a file altered outside anaNAS returns to the expected state.
- **Startup:** NAS services start with the host and do not depend on the container; if the interface is down,
  shares and host-side schedules keep working. Schedules kept by the backend (snapshots, cloud sync) pause while the
  container is down and catch up on restart; a job already started on the host goes on and the backend re-attaches
  to it. UPS shutdown is done by `upsmon` on the host.
- **Agent channel:** an internal bridge without physical ports (for example `vmbr1`, a /30 subnet) connects the
  container to the agent; the listener is bound to the bridge device, not only to its address, so the agent is not
  reachable from the LAN even through a route.
- **Disaster recovery:** the certificate authority lives on the host; a passphrase-encrypted configuration backup
  (database and secret key) is written every day to the host, to the NAS pool and to the cloud accounts marked as
  recovery destinations, so the container, the system disk or the whole machine can be lost and the NAS rebuilt.

## Invariants

Every feature keeps these rules:

1. The Proxmox token never gets a write or power privilege.
2. No agent operation installs or runs code received over the channel; no secret travels on a command line or
   into the audit log.
3. UIDs and GIDs are chosen by the backend and never reused.
4. Access to a share is enforced by the file system (per-share groups and default ACLs), whatever the protocol.
5. Nothing serves, writes or syncs a dataset that is not mounted.
6. The agent never touches a Proxmox guest volume, even inside a NAS pool.
7. File access on behalf of a user runs in a child process with that user's credentials, through `os.Root`
   opened on the share; never as root, never by comparing path prefixes.
8. Third-party tools (rclone, `idevicebackup2`) never run as root; long work runs as a transient systemd unit that
   survives a restart of the agent and of the container, one writer per dataset.
9. User content is never rendered in the interface origin.
10. Automation that protects the host or the data (UPS shutdown, the mount checks, the ransomware guard) lives on
    the host, not in the container.
11. A backend with an empty database never applies over a host that already has anaNAS state without the user
    restoring or confirming.

## Modules

A feature is a **module** that can be built, tested, switched on or off and extended without touching the others.
Modules are compiled in, not loaded at run time: a plug-in that brings its own code to the host would break
invariant 2.

| Layer | What the module owns | How it is attached |
| --- | --- | --- |
| Agent | `agent/ops/<module>/`, its schemas `agent/proto/ops/<module>.*.json` | One registration call; the registry, validation, audit and jobs are shared |
| Backend | `server/internal/<module>/`: routes, migrations, reconciler, jobs, scheduler | One `Module` value registered at start-up: routes under `/api/v1/<module>`, capabilities, event types, settings schema, what it adds to the configuration backup and to "Re-apply" |
| API | Its paths in `api/openapi.yaml` under one tag | — |
| Frontend | `web/src/apps/<module>/`, its i18n namespace | One entry in the app registry, with the capability that shows it |
| Tests | Canned results in the simulated agent, its end-to-end spec | — |

Four shared services keep modules apart:

- **Capabilities, not roles.** Every route asks for a capability (`shares.write`, `storage.destroy`,
  `audit.read`); a role is a named set of capabilities. `admin` and `user` are the built-in roles.
- **Typed events.** Every change emits `{type, actor, object, severity, data}`. Notifications, the audit view and
  the ransomware guard consume events; no module calls another to tell it something happened.
- **Module settings.** One JSON document per module, validated by the module's schema.
- **Feature switches.** Each module is on or off in System; an off module registers no routes, shows no app and
  runs no scheduler.

A module may depend on shared services and on the core modules (storage, users, shares, jobs); it never imports
another feature module.

## Security model

Whoever controls the interface container effectively controls the host, so security hinges on the container → host
channel: it allows only defined operations, never a shell.

| Surface | Risk | Measure |
| --- | --- | --- |
| Channel to the host agent | Arbitrary command execution as root | Fixed operations only, each with a JSON schema; every parameter validated (dataset names by pattern, paths only under declared NAS pools, no shell metacharacters); `exec` without a shell, arguments as an array |
| Agent transport | Access from other LAN hosts | mTLS (TLS 1.3): the agent listens only on the internal bridge, bound to the device, and accepts only the container's client certificate |
| Proxmox API token | Escalation through the API | `ananas@pve` user with a read-only custom role (`Sys.Audit`, `Datastore.Audit`, `VM.Audit` on its own container); never a write or power privilege; never `root@pam` |
| Web interface | Session theft, brute force | HTTPS only; Argon2id passwords; optional second factor (TOTP, passkeys, or approval from an enrolled phone through a QR code), with a permanent warning for an administrator without one; rate limiting and lockout; `HttpOnly`/`Secure`/`SameSite=Strict` cookies; CSRF tokens; a fresh confirmation before a destructive action |
| User file content | Script running in the interface origin with an administrator's session | Every file response carries `Content-Security-Policy: sandbox`, `nosniff` and `attachment` unless its type is on a short inline list; no HTML or SVG preview |
| SMB/NFS services on the host | Hypervisor exposure | SMB3 minimum, mandatory signing, `hosts allow`; NFS only for explicit addresses or subnets; nothing served from an unmounted dataset |
| Third-party tools and updates | Code running as root on the hypervisor | rclone and `idevicebackup2` run as an unprivileged system user in transient systemd units; thumbnails and archives use Go code only; no code or package is accepted over the channel; releases are signed and checked before anything runs |
| Destructive operations | Human error (destroying a pool) | Confirmation by typing the name; preview of what is lost; audit log on the host; Proxmox guest volumes refused |
| Secrets at rest | Database theft | Keys and tokens encrypted in the database with a key in a separate `0600` file; cloud credentials stay on the host and never return to the container; iPhone backup and Apple ID passwords never stored |
| Ransomware on a client | Encrypted shares, uploaded to the cloud | Detection on the host, account blocked on every channel, clean snapshots held, cloud tasks paused, guided recovery |

Every agent call carries a request ID and the originating user; the agent writes an append-only audit log on the
host, so the trail survives even if the container is compromised or recreated.

## Technology

| Component | Choice |
| --- | --- |
| Host agent (`ananas-agent`) | Go, static binary, systemd unit, `.deb` package: no dependency on Python or host libraries, so a Proxmox upgrade does not break it |
| Backend (`ananas-api`, in the container) | Go, `chi` router, SQLite (`modernc.org/sqlite`, no CGO), `goose` migrations |
| Real time | WebSocket for events and metrics (CPU, network, pool I/O, job progress) |
| Long jobs | Persistent queue in SQLite with progress and logs; survives a container restart |
| Frontend | React + TypeScript + Vite, Tailwind CSS, shadcn/ui (Radix), TanStack Query and Router, Recharts, Motion, i18next (English, Italian) |
| API | OpenAPI 3.1 in `api/openapi.yaml`; generated TypeScript types |
| Tests | Go `testing` with a simulated agent and a simulated Proxmox API; Playwright end-to-end tests with accessibility checks |
| Distribution | A signed release; `install.sh` on the host installs the agent, creates the API user and the container, and copies in the backend with the embedded frontend |

## Repository layout

```text
api/openapi.yaml            backend <-> frontend contract
agent/                      ananas-agent (host)
  ops/                      one folder per family: zfs/ smb/ nfs/ users/ fs/ ios/ cloud/ net/ guard/ sys/
  proto/                    JSON schemas of the operations
server/                     ananas-api (container)
  internal/pve/             Proxmox API client
  internal/reconcile/       desired state -> agent operations
  internal/jobs/            job queue
  migrations/               database migrations
web/                        React frontend
  src/apps/                 one folder per app
  src/ui/                   design system
deploy/                     install, update and uninstall scripts, build scripts, systemd units
docs/                       installation, usage, user guide, this document
ananas.sh                   the one-line installer
```
