# Using anaNAS Beta — a first tour

This tour goes from a freshly installed anaNAS to a working NAS: storage, a share, a user, protection, and the
everyday apps. It assumes you have completed the first sign-in of [INSTALL.md](INSTALL.md).

The interface is a workspace: open an app from the **navigation** on the left, and it stays as a **tab** until you
close it, with what you were doing in it. Press **Ctrl+K** (⌘K on a Mac) to search apps and actions. Notifications,
running jobs and the theme (seven, light and dark) are at the top-right; the language (English, Italian) is in your
account menu. The bar at the bottom shows the state of the NAS and the live figures of the host on every page. Forms show the common fields; **Advanced** shows every option.

## 1. The setup assistant

It opens by itself after the first sign-in (and later from **System → Setup**). Four steps:

1. **Storage** – the free disks, what is on the used ones, and the pool to create.
   - One disk: a single pool. Two disks: a **mirror** (recommended: survives the loss of one disk).
     Three or more: RAIDZ.
   - A used disk must be wiped first: the assistant shows what is on it and asks you to type its serial number.
     Disks holding the system, a guest, LVM, RAID, LUKS or mounted file systems cannot be wiped.
   - On a host installed on ZFS with no extra disk, this step is already done (`rpool/nas`).
2. **A share** – a dataset and an SMB share on it; optionally a Time Machine target or an NFS export.
3. **A user** – a NAS user with a password for the shares.
4. **Protection** – snapshot schedules, the passphrase of the configuration backup, and a notification channel.

You can fold or close the assistant and come back to it.

## 2. Connect to a share

| From | How |
| --- | --- |
| Windows | File Explorer → address bar `\\<NAS address>\<share>`, or *Network* (the NAS is announced by WS-Discovery). Sign in with the NAS user. The network profile must be *Private*. |
| macOS | Finder → *Go → Connect to Server* → `smb://<NAS address>/<share>`, or the NAS in the sidebar. For **Time Machine**: *System Settings → General → Time Machine → Add backup disk*. |
| Linux | `smb://<NAS address>/<share>` in the file manager, or `mount -t cifs`; NFS: `mount -t nfs <NAS address>:<path> /mnt` from an allowed subnet |
| iPhone / iPad | *Files → … → Connect to Server* → `smb://<NAS address>` |

`<NAS address>` is the Proxmox host address, or the dedicated NAS address and name if you set one in
**System → Network**.

## 3. The apps

### Overview
Health at a glance: pools, capacity and fill trend, CPU, memory, network, disk temperatures, running jobs, latest
events and who is connected over SMB. Widgets can be rearranged.

### Storage
- **Disks**: the disk map with model, serial, hours and temperature; open a disk for its SMART data and history,
  start a SMART test, or wipe it (used disks only, with its serial number).
- **Pools**: create, expand, attach a disk to make a mirror, replace a failing disk (guided), scrub and its schedule.
- **Datasets**: create datasets for your data (for example `photos`, `documents`), with quota, reservation,
  compression and record size.

### Snapshots
- Add a **schedule** to a dataset: hourly, daily, weekly, monthly, each with how many to keep.
- Take a manual snapshot before a risky change.
- **Roll back** (the preview shows what would be lost), **clone** a snapshot into a new dataset, or open the
  snapshot in the Files app to restore single files.
- **Hold** or **lock until a date**: a locked snapshot cannot be deleted before that date, by anyone.

### Shares
- **SMB**: choose the dataset, who may read and write (users and groups), and options: recycle bin, Windows
  *Previous Versions* (from the snapshots), hidden share, Time Machine target with a size limit.
- **NFS**: export a dataset to a subnet, read-only or read-write.
- **Networks**: limit a share to some NAS networks (VLANs).
- **Write-once folders**: files written there cannot be changed or deleted afterwards (for archives and camera
  footage).
- **Connections**: see who is connected and disconnect a session.

Deleting a share or changing an export asks for your password again.

### Users & Groups
- **NAS users and groups**: the accounts that open the shares. Set a password, groups and share access.
- **Interface users**: who may sign in to anaNAS and with which role (administrator or user). A user linked to a NAS
  account can use the Files app on the shares that account may open.
- **Your account**: password, **second factor** (authenticator app), **passkeys** (after you set a trusted
  certificate), and approval of sign-ins from your phone through a QR code.

### Files
Your shares in the browser: browse, **drag and drop** to upload (large files resume after an interruption),
download, rename, move, copy, delete (to the recycle bin), compress and extract, search in a folder, and preview
images, video, PDF and text. **Versions** shows the snapshots of the current folder so you can restore a file.
Long operations run as jobs in the job centre.

### Cloud
1. **Add an account**: OneDrive and Google Drive sign in in your browser; iCloud asks for a code sent to your Apple
   devices; WebDAV needs an address, user and password.
2. **Create a task**: a NAS folder, a cloud folder, the direction (NAS → cloud, cloud → NAS, or two-way), the
   schedule, include/exclude lists, bandwidth and deletion limits.
3. Every run takes a ZFS snapshot of the NAS folder first; NAS → cloud keeps changed and deleted files in a
   versions folder.
4. Mark an account as a **recovery destination** to also upload the encrypted configuration backup there.

### Backup — iPhone and iPad (experimental)
1. Plug the device into a USB port of the Proxmox server, unlock it and tap **Trust**.
2. In **Backup**, the device appears: choose whether the backup is encrypted (recommended: it includes saved passwords
   and Health data) and start it, or set a schedule.
3. Every backup is kept as a version (a snapshot); set how many to keep.
4. **Restore** a version to a plugged-in device, guided step by step.

Keep a backup in iCloud or on a computer as well until this feature leaves beta.

### Protection (ransomware)
- anaNAS watches every account for ransomware behaviour: touched **canary files**, many renames or rewrites in a
  short time, known ransomware extensions.
- On an incident the account is **blocked everywhere** (SMB, interface, the Files app), clean snapshots are **held**,
  cloud tasks are **paused** (so the damage is not uploaded), and a notification goes out.
- The **Protection** app shows the state, the incidents and the rules; **guided recovery** restores the damaged
  files from the last good snapshot, then you release the account.
- The detection rules can be adjusted in the app; write-once folders and locked snapshots add protection for what must never change.

### Notifications
Add a channel (e-mail via SMTP, Telegram, ntfy, webhook), send a test, then choose which events go where and from
which severity: degraded pool, SMART warnings, pool almost full, scrub errors, failed backup or sync, suspicious
sign-in, configuration drift, certificate expiry, ransomware incident.

### System
- **Network**: a dedicated **NAS address and name** for the file services (separate from the Proxmox management
  address), spare ports, bonds, VLANs, MTU. Each change must be **confirmed** within a short time or it is undone by
  itself, so a mistake cannot lock you out.
- **Certificate**: an anaNAS-CA certificate for the name you choose, or an ACME certificate (DNS-01) from a public CA.
  To avoid the browser warning with the anaNAS CA, import the CA certificate into your devices (download it here).
- **UPS**: a USB UPS connected to the server, or a NUT server on the network; the host shuts down cleanly on low battery.
- **Disks**: spin-down of idle disks.
- **Configuration backup**: automatic and manual, encrypted with your passphrase; restore it on a new installation
  to get shares, users and settings back.
- **Drift**: if something on the host was changed outside anaNAS, it shows and offers **Re-apply**.
- **Updates**: paste `https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/release.json` as the release
  address to get a notice when a new beta is out (the upgrade itself is the install line, see INSTALL.md).
- **Support** (support bundle with secrets removed), **About** (versions, licence, notices).

### Logs
Events, the agent's audit trail (every change made on the host, append-only), and the Samba, NFS, ZFS and kernel
logs, with filters.

## 4. Things worth testing

If you are testing this beta, these are the most useful things to try and report on:

- installation on your hardware (disks, network cards), and an upgrade when a new beta is published;
- shares from Windows, macOS, Linux and phones, including Time Machine and Previous Versions;
- a disk replacement or a scrub on a mirror;
- the Cloud app with your real OneDrive, iCloud or Google Drive account;
- iPhone or iPad backup and restore over USB;
- a UPS, real notification providers, a bond on a real switch;
- the interface in Italian and English, on desktop and mobile browsers.

Report what you find as an [issue](https://github.com/81ondoz/anaNAS-Beta/issues), with the support bundle from
**System → Support**.
