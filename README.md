# anaNAS Beta

**Turn a Proxmox VE host into a NAS with a workspace web interface.**

ZFS pools and snapshots, SMB / NFS / Time Machine shares, a web file manager, cloud synchronisation, iPhone backup,
ransomware protection, notifications and UPS shutdown: managed from one interface, with the NAS running on the
hypervisor you already have.

> [!WARNING]
> **This is a beta, for testers.** It has passed its own automated and acceptance tests, but it has not yet been run
> on many machines. Install it on a host you can afford to experiment with, and keep another copy of any data you
> entrust to it. Features marked **experimental** have only been proven against simulated hardware or accounts
> (see [the list](#experimental-features)).

anaNAS is an independent project for Proxmox VE. It is not affiliated with, endorsed by or sponsored by Proxmox Server
Solutions GmbH. "Proxmox" is a registered trademark of Proxmox Server Solutions GmbH.

## Install in one line

On the Proxmox host, as root (Proxmox web interface → your node → **Shell**):

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/81ondoz/anaNAS-Beta/main/ananas.sh)"
```

A menu asks for **default** or **advanced** settings, then the installer checks the signature of the release,
sets everything up and prints the address to open. The same line upgrades or removes anaNAS later.

Full instructions: **[docs/INSTALL.md](docs/INSTALL.md)**. How to use it: **[docs/USAGE.md](docs/USAGE.md)**.

## Requirements

- Proxmox VE 9, amd64, root shell.
- A place for NAS data: one or more extra disks, **or** Proxmox installed on ZFS (anaNAS then uses `rpool/nas`).
  One single disk with Proxmox on LVM is refused, with the reason.
- DHCP on the LAN (or a free static address), Internet access during installation.
- About 1 GB of RAM and 8 GB of disk for the interface container.

## How it works

```text
 Browser ──HTTPS──▶  anaNAS interface (unprivileged LXC: web UI, backend, database)
                          │                     │
                read-only Proxmox API     mutual TLS, internal bridge
                          ▼                     ▼
                 Proxmox VE host ◀──── ananas-agent (fixed list of checked operations)
                 ZFS · Samba · NFS · rclone · libimobiledevice · NUT
```

- **The NAS engine runs on the host**, so shares keep working even when the interface container is stopped.
- **The interface lives in a disposable container**: it can be rebuilt at any time from the configuration backup.
- **The container never has root on the host.** Its Proxmox token is read-only, and every change goes through
  `ananas-agent`, which accepts only a fixed list of operations, each with a schema and checked input, over mutual TLS.
- System datasets and guest volumes of Proxmox are never offered as shares, never wiped and never destroyed.

The architecture, its eleven invariants and the security model are in [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md).

## Features

### Workspace interface
- A workspace, not a desktop: the apps in a navigation on the left, the ones you opened as tabs, a status bar with the
  live figures of the host on every page, and a search (**Ctrl+K**) for apps and actions.
- English and Italian; seven themes, light and dark; guided forms with an **Advanced** view for every option.
- Setup assistant on first run: storage, first share, first user, protection.
- Notification centre and a live view of running jobs.

### Overview
- Pool health and capacity with fill trend, CPU / RAM / ZFS ARC, network per interface, pool I/O.
- Disk temperatures, active jobs, latest events, connected SMB users.

### Storage
- Disk map with model, serial, power-on hours, temperature; SMART details, history and scheduled tests.
- Pools: create (single, mirror, RAIDZ1/2/3), expand, attach, guided disk replacement, scheduled scrub, resilver status.
- Datasets: create, quotas and reservations, compression, record size, inherited properties.
- Safe wipe of a used disk (you type its serial number); disks in use by the system, by guests, by LVM/RAID/LUKS or
  mounted cannot be wiped.

### Snapshots
- Per-dataset schedules with retention (hourly, daily, weekly, monthly) and manual snapshots.
- Roll back with a preview of what is lost, clone, browse and restore single files from the Files app.
- Held and date-locked snapshots that cannot be deleted before their date.

### Shares
- **SMB** for Windows, macOS and Linux: per-user and per-group permissions, network recycle bin, Windows
  *Previous Versions*, hidden shares, **Time Machine** targets.
- **NFS** exports per subnet with safe options.
- Network discovery (WS-Discovery for Windows, Bonjour/Avahi for macOS), active connections with disconnect.
- **Write-once folders** (files cannot be changed or deleted after they are written) and per-share network limits.

### Users & Groups
- NAS users and groups with share access; user IDs are never reused.
- Interface users with roles (administrator, user).
- Optional second factor: TOTP app, **passkeys**, or sign-in approval from an enrolled phone via QR code.
- Sensitive actions (deleting users or shares, resetting passwords, changing exports) ask for your password again.

### Files
- Web file manager for the shares: browse, drag & drop, resumable upload of large files, download.
- Rename, move, copy, delete (to the recycle bin), compress and extract, search.
- Preview of images, video, PDF and text; access to the snapshot versions of a folder.

### Cloud
- Tasks between a NAS folder and **OneDrive** (personal, Business, SharePoint), **iCloud Drive**, **iCloud Photos**
  (download only), **Google Drive** and any **WebDAV** server. OneDrive and Google Drive sign in in your browser;
  iCloud asks for a code sent to your Apple devices.
- One-way by default (NAS → cloud with a versions folder, or cloud → NAS), two-way on request.
- Schedules, bandwidth limit, include/exclude lists, deletion limit, conflict handling, a ZFS snapshot before every run.
- Upload of the encrypted configuration backup to chosen accounts as a recovery copy.

### Backup (experimental)
- Full backup of the **iPhones and iPads plugged into a USB port of the server** (settings, apps, messages and, when
  encrypted, saved passwords and Health); every version kept as a ZFS snapshot.
- Retention of versions and guided restore from a version.

### Protection (ransomware)
- Detection per account: canary files, rename and rewrite rate, known ransomware extensions.
- Automatic block of the offending account on every channel (SMB, interface, the Files app), held snapshots, paused cloud tasks.
- Incident view and **guided recovery** of the damaged files from the last good snapshot.

### Notifications
- Rules by event and severity: degraded pool, worsening SMART, pool above 80%, scrub errors, failed backup or sync,
  suspicious sign-in, configuration drift, certificate close to expiry, ransomware incident.
- Channels: e-mail (SMTP), Telegram, ntfy, webhook.

### System
- **Network**: a dedicated NAS address and name separate from the Proxmox management address, spare ports, bonds
  (active-backup, LACP), VLANs with per-share networks, jumbo frames with a path check. Every change is applied with
  *confirm-or-revert*: a change that cuts you off is undone by itself.
- **Certificates**: anaNAS certificate authority or ACME (Let's Encrypt and others, DNS-01), with expiry warnings.
- **UPS** through NUT (USB or network) with clean shutdown of the host; disk spin-down.
- Automatic and manual **configuration backup and restore** (encrypted with a passphrase).
- Configuration drift detection with *Re-apply*, update notices, support bundle with secrets removed, About page.

### Logs
- Events, the agent's append-only audit trail, Samba, NFS, ZFS and kernel logs, with filters.

### Upgrade and removal
- Signed releases; the installer checks the signature before running anything.
- Upgrades save the previous version and put it back if a check fails.
- Removal never touches pools, datasets, files or the NAS accounts that own them.

## Experimental features

| Feature | Proven with | Not yet tried with |
| --- | --- | --- |
| iPhone / iPad backup and restore over USB | a simulated device | a real iPhone or iPad |
| LACP bonds | virtual ports | a real LACP switch |
| SMB multichannel | Linux client | real Windows and macOS clients |
| iCloud Drive two-way sync, OneDrive, iCloud Photos, Google Drive | a WebDAV stand-in | real Microsoft, Apple and Google accounts |
| ACME certificates (DNS-01) | a test CA and DNS server | a public CA and a real DNS provider |
| UPS shutdown (NUT) | a simulated UPS | a real UPS on USB |
| E-mail, Telegram, ntfy, webhook notifications | local stand-in servers | the real providers |

**Testers' feedback on these is especially welcome.**

## Reporting a problem

Open an [issue](https://github.com/81ondoz/anaNAS-Beta/issues) with what you did, what you expected and what
happened. Attach the support bundle (**System → Support → Download**): passwords, tokens and keys are removed from
it, but read it before attaching it.

## Documentation

| Document | Contents |
| --- | --- |
| [docs/INSTALL.md](docs/INSTALL.md) | Installation, options, first sign-in, upgrade, removal, troubleshooting |
| [docs/USAGE.md](docs/USAGE.md) | A first tour: from an empty host to a working share, backups and protection |
| [docs/USER_GUIDE.md](docs/USER_GUIDE.md) | Reference guide: apps, security notes |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Architecture, invariants, security model |

## Build from source

One Go module at the root (Go 1.26 or later) and the frontend in `web/` (Node 22 or later, React and TypeScript).

```bash
cd web && npm ci && npm run build && cd ..   # the backend embeds web/dist
go test ./...
bash deploy/build-agent.sh                   # dist/ananas-agent and the package stage
bash deploy/build-api.sh                     # dist/api/ and the backend bundle
```

## Licence

anaNAS is free software under the GNU Affero General Public License, version 3 only ([`LICENSE`](LICENSE)). The
notices and licences of the software it includes are in [`THIRD_PARTY_NOTICES`](THIRD_PARTY_NOTICES) and on the
About page of the interface.
