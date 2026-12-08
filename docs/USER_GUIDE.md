# anaNAS user guide

anaNAS turns a Proxmox VE host into a NAS with a desktop-style web interface. The NAS
engine (ZFS, Samba, NFS, rclone, libimobiledevice) runs on the Proxmox host itself; the interface and its logic run in
a small container; the container reaches the host only through the Proxmox API (read-only) and the anaNAS agent, which
accepts a fixed list of checked operations.

anaNAS is an independent project for Proxmox VE. It is not affiliated with, endorsed by or sponsored by Proxmox Server
Solutions GmbH. "Proxmox" is a registered trademark of Proxmox Server Solutions GmbH.

This guide is licensed under CC BY-SA 4.0; the software under AGPL-3.0 (see `LICENSE`).

## Contents

1. [What you need](#1-what-you-need)
2. [Install](#2-install)
3. [First sign-in and the setup assistant](#3-first-sign-in-and-the-setup-assistant)
4. [The apps](#4-the-apps)
5. [Upgrade](#5-upgrade)
6. [Uninstall](#6-uninstall)
7. [Experimental features](#7-experimental-features)
8. [Security notes](#8-security-notes)
9. [Troubleshooting](#9-troubleshooting)

## 1. What you need

- Proxmox VE 9 on a 64-bit (amd64) machine, with root access to its shell (the web console of Proxmox is enough).
- Somewhere to keep the NAS data, one of:
  - one or more extra disks, empty or not (a used disk is wiped from the interface, after you type its serial number);
  - Proxmox installed on ZFS: with no extra disk anaNAS uses a dataset `rpool/nas` on the system pool.
  One disk with Proxmox installed on LVM is refused, with the reason: add a disk, or reinstall Proxmox on ZFS.
- A DHCP server on the LAN (or a free static address for the interface container), and Internet access for the
  installation (the Debian packages of the NAS engine and the container template).
- About 1 GB of RAM and 8 GB of disk for the interface container.

## 2. Install

On the Proxmox host, as root:

```bash
curl -fsSLO https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/install.sh
bash install.sh
```

`install.sh` downloads the latest release, checks its signature before it unpacks anything, checks every file of the
bundle against the signed list, and then:

1. checks where NAS data can live (and stops with the reason, changing nothing, when there is no place);
2. creates the Proxmox API user `ananas@pve` with read-only roles and its token, the internal bridge of the agent
   channel and the interface container;
3. creates the anaNAS certificate authority in `/etc/ananas/ca` on the host (its key never leaves the host) and the
   certificates of the agent and of the backend;
4. installs the agent package and the NAS engine (Samba, NFS, wsdd2, Avahi, smartmontools);
5. installs the backend in the container and prints the address to open.

Every step is idempotent: running `install.sh` again keeps what exists.

Useful options (the comment at the top of `install.sh` lists all of them):

| Option | Use |
| --- | --- |
| `--ip 192.0.2.10/24 --gw 192.0.2.1` | a static address for the interface container instead of DHCP |
| `--vmid ID`, `--storage ID` | the container ID and the Proxmox storage of its disk (chosen by themselves otherwise) |
| `--pool NAME` | an existing ZFS pool that already holds NAS data and is to be managed by anaNAS |
| `--nas-root DATASET` | a dataset to use as NAS storage in a pool anaNAS does not own |
| `--release URL\|FILE` | install from another release file (a mirror, or a copy on the host) |

## 3. First sign-in and the setup assistant

Open the address `install.sh` printed (`https://<address>`). The browser warns about the certificate the first time:
the interface uses a certificate of the anaNAS CA until you set a name and a certificate in System → Certificate.

The first page asks for the setup token (the installer prints the command that shows it: `pct exec <vmid> -- cat /var/lib/ananas/setup-token`) and creates the first administrator. A second factor
(TOTP or a passkey) is optional and recommended.

The setup assistant then opens beside the desktop. It walks through:

1. **Storage**: the free disks, what is on the used ones, and the pool to create (a mirror needs two disks). A disk
   that holds the system, is used by a Proxmox guest, is a member of an imported pool, holds LVM, RAID or LUKS, or is
   mounted cannot be wiped. On a host installed on ZFS with no extra disk this step is already done (`rpool/nas`).
2. **A share**: a dataset and a Samba share on it (optionally a Time Machine target or an NFS export).
3. **A user**: a NAS user with a password for the shares.
4. **Protection**: snapshot schedules, the configuration backup passphrase and the notification channels.

The assistant can be folded or closed; System → Setup opens it again.

If the database is new but the host already has shares or accounts made by anaNAS (for example after the container
was rebuilt), the interface asks you to restore the configuration backup or to adopt the host before it changes any
share or account: nothing on the host is overwritten without that choice.

## 4. The apps

| App | What it does |
| --- | --- |
| Dashboard | Pool health, capacity, CPU, memory, network, temperatures, the last events |
| Storage | Pools (create, scrub, attach, replace a disk), datasets, disks with SMART, wipe of a used disk |
| Snapshots | Snapshot schedules with retention, manual snapshots, clone and roll back |
| Shares | Samba shares (Windows, macOS, Linux; Time Machine; Previous Versions), NFS exports, per-share networks |
| Users & Groups | NAS users and groups, their passwords and share access; interface users and roles |
| Files | Browse, upload, download, move and rename files in the shares from the browser |
| Cloud | Tasks between a NAS folder and OneDrive, iCloud Drive, WebDAV or other rclone remotes |
| Backup | Full backup of an iPhone or iPad over USB, its versions as snapshots, and restore (experimental) |
| Notifications | E-mail, Telegram, ntfy and webhook channels, rules by event and severity |
| System | Network (NAS addresses, bonds, VLANs, MTU), certificate and name, UPS, disk spin-down, configuration backup and restore, support bundle, updates, About |
| Logs | Events, the agent's audit trail, Samba, NFS, ZFS and kernel logs |

Guided forms show only the fields most people need; "Advanced" shows every option.

## 5. Upgrade

On the Proxmox host, as root, the same command as the installation:

```bash
curl -fsSLO https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/install.sh
bash install.sh
```

On a host where anaNAS is installed, `install.sh` checks the new release and runs its `update.sh --here`, which:

1. updates the agent package first (never to an older version) and runs `ananas-agent selftest`;
2. issues the agent and backend certificates again when one ends within 90 days (the CA within a year);
3. updates the backend in the container (never to an older version: its database may be newer) and runs
   `ananas-api check`.

Before it replaces anything it saves the previous agent, configuration, certificates, backend and database under
`/root/ananas-backup/` (the newest five of each kind are kept), and puts them back when a check fails. Shares, pools
and data are not touched by an upgrade.

When System → Updates has a release URL, the interface shows a notice when a newer release exists; the upgrade
itself is always the command above.

## 6. Uninstall

On the Proxmox host, as root (from a release bundle, or download `uninstall.sh` from the release):

```bash
bash uninstall.sh
```

By default it stops the shares (Samba gets back the configuration found before anaNAS, the anaNAS exports are
removed), stops the container and keeps it off at boot, and removes the agent package. It never touches pools,
datasets, files or the NAS accounts that own them. `/etc/ananas` (the CA and the record of the accounts, so a new
installation never hands out a user ID twice), the configuration backups and the audit trail are kept. Every file it
replaces is saved under `/root/ananas-backup/uninstall-<time>/`. Running `install.sh` again brings everything back.

| Option | Effect |
| --- | --- |
| `--keep-shares` | leave the shares and exports served by the host without anaNAS |
| `--remove-container` | also destroy the container (its database and secret key are saved first) |
| `--remove-api-user` | also remove the Proxmox API user `ananas@pve`, its token and roles |
| `--purge --yes` | also delete `/etc/ananas`, the configuration backups and the audit trail |

NAS addresses added in System → Network stay until the next reboot of the host.

## 7. Experimental features

These features work in the tests of the project but have not yet been tried with the real hardware or accounts they
are for. They are marked "experimental" in the interface; keep another copy of anything you entrust to them.

| Feature | Proven with | Not yet tried with |
| --- | --- | --- |
| Backup app: iPhone and iPad backup and restore over USB | a simulated device on a test machine | a real iPhone or iPad; keep a backup in iCloud or on a computer as well |
| LACP bonds (802.3ad) | virtual ports on a test machine | a real switch set up for LACP (active-backup needs nothing from the switch) |
| SMB multichannel | configuration and a Linux client | real Windows and macOS clients over several ports |
| Two-way sync with iCloud Drive | a WebDAV stand-in | a real iCloud account (rclone itself marks it experimental: keep the deletion limit low) |
| OneDrive and iCloud Photos tasks | a WebDAV stand-in | real Microsoft and Apple accounts |
| ACME certificates (DNS-01) | a test CA and a test DNS server | a public CA and a real DNS provider |
| UPS shutdown (NUT) | a simulated UPS | a real UPS on USB |
| Notifications by e-mail, Telegram, ntfy and webhook | local stand-in servers | the real providers |
| Active Directory membership (Pro edition) | a Samba domain controller, Linux SMB and Kerberos clients | a Windows Server domain and Windows clients (Explorer's Security tab) |

## 8. Security notes

- **The container is the exposed part.** It never has root on the host: the Proxmox token is read-only and every
  host change goes through an agent operation that checks its input (names, paths, the datasets that may be shared).
  Keep the interface on the LAN; anaNAS has no remote access of its own (use a VPN).
- **UPS in network-client mode.** In System → UPS, the mode "network client" makes the host follow a NUT server on
  the network, and that server can order the host to shut down. Point it only at a UPS server you trust (your own
  NUT server or the UPS's network card on your LAN).
- **System datasets and guest volumes** of Proxmox are never offered as shares, never wiped and never destroyed; a
  pool root and the iPhone backup area are never shared.
- **Fresh confirmation.** Deleting users, groups and shares, resetting passwords and changing exports ask for your
  password (or second factor) again.
- **Support bundle.** System → Support makes an archive for a bug report (administrators only). Passwords, tokens,
  keys, ntfy topics and the paths of webhook and other URLs are removed from it; read it before sending it anyway.
- **Audit trail.** Every agent operation is written to `/var/log/ananas/audit.log` on the host, which is
  append-only (`chattr +a`).

## 9. Troubleshooting

All commands on the Proxmox host as root.

| Symptom | Check |
| --- | --- |
| The interface does not open | `pct status <vmid>`; `pct exec <vmid> -- systemctl status ananas-api` |
| The interface says the host cannot be reached | `ananas-agent selftest` on the host; `pct exec <vmid> -- runuser -u ananas -- /opt/ananas/bin/ananas-api check` |
| A share is not visible from Windows | `systemctl status smbd wsdd2`; the share's networks in Shares; the Windows network profile must be "private" |
| On a NAS joined to a domain (Pro edition), a local NAS user cannot open a share while the domain controller is down | sign in as `<NAS name>\<user>` (for example `NAS\anna`): Samba asks the controller about any other domain name, the client's own included; domain users already signed in on their computer keep working |
| An upgrade stopped | its output names the failed check; the previous version was put back; the saved copies are in `/root/ananas-backup/` |
| Something else | System → Support → download the support bundle and attach it to the bug report |
