# Agent contract

The JSON schemas in this directory are the contract between `ananas-agent` (host) and `ananas-api` (LXC). They
are embedded in the agent binary and importable from Go as `github.com/81ondoz/ananas/agent/proto`.

Contract version: see `ContractVersion` in `proto.go` (semantic versioning). The backend must refuse an agent
whose major version differs.

## Transport

HTTPS with mutual TLS, TLS 1.3 only. The agent accepts a client certificate only if it is signed by the local
anaNAS CA and its common name is listed in `tls.allowed_clients` of `/etc/ananas/agent.yaml`. Certificates are
made with `deploy/gen-certs.sh`.

## Endpoints

| Method and path | Purpose |
| --- | --- |
| `GET /v1/version` | Agent version, contract version, registered operations (`version.schema.json`) |
| `POST /v1/op/<family>.<action>` | Run an operation |

Request body (`request.schema.json`):

```json
{ "request_id": "3f2b9c1e", "user": "admin", "params": { "dataset": "tank/nas" } }
```

`request_id` and `user` are mandatory and are written to the audit log on the host. `params` is validated
against `$defs/params` of `ops/<operation>.json`; unknown keys are always rejected.

Reply (`response.schema.json`): `{ "ok": true, "request_id": "...", "result": { ... } }` or
`{ "ok": false, "request_id": "...", "error": { "code": "...", "message": "..." } }`.

| Error code | HTTP | Meaning |
| --- | --- | --- |
| `bad_request` | 400 | Malformed body or envelope |
| `invalid_params` | 400 | Parameters rejected by the schema or by a validator |
| `forbidden` | 403 | Client certificate not allowed |
| `forbidden_pool` | 403 | Pool or dataset outside `nas_pools` |
| `unknown_op` | 404 | Operation not in the whitelist |
| `not_found` | 404 | Pool or dataset does not exist |
| `already_exists` | 409 | The pool or dataset exists already |
| `disk_in_use` | 409 | A disk carries data (partition, file system, mount, other pool) or is unknown |
| `busy` | 409 | The object is in use, or a scrub is (not) running |
| `no_space` | 507 | The pool has no room for the change |
| `not_installed` | 503 | A required host tool is missing |
| `blocked` | 403 | The NAS account is blocked by the ransomware guard, or cloud runs are paused (contract 1.12) |
| `locked` | 403 | A lock date (`ananas:lock-until`) forbids the destroy, rollback or hold release (contract 1.13) |
| `precondition` | 412 | The host is not ready for the change: the DNS of a domain, the clock, PAM files changed by hand (contract 1.14) |
| `exec_failed`, `audit_failed`, `internal` | 500 | Host command failed; audit log unavailable; anything else |

## Streaming operations

An operation whose schema has `"x-ananas-stream": true` replies with `text/event-stream`. Each `sample` event
carries one object matching `$defs/result`; a failure after the stream has started arrives as a final `error`
event carrying an error object. A request rejected before the stream starts gets the normal JSON reply.

## Binary operations (contract 1.4,)

An operation whose schema has `"x-ananas-binary": "in"` or `"out"` carries the envelope base64-encoded in the
header `X-Ananas-Request` and the bytes as the raw body: the request body for `in` (`fs.write`, at most 64 MiB
per call), the reply body for `out` (`fs.read`, `fs.thumbnail`), whose `$defs/result` then travels base64-encoded
in the reply header `X-Ananas-Result`. A request rejected before the bytes start gets the normal JSON reply; a
failure after that aborts the connection, so the caller sees a body shorter than `Content-Length`. Operations
may skip the audit line of a call that does not end a file: `fs.write` is audited once per file, on its final
chunk, and every failure.

## Files and jobs (contract 1.4,)

Every `fs` operation names the NAS `account` and the `dataset`. The agent resolves the account in
`/etc/passwd` and `/etc/group` (UID 2000-59999, primary group never 0, only groups in the anaNAS range kept),
checks that the dataset is under a NAS pool, is not a Proxmox guest volume and is mounted (`/proc/self/mountinfo`
and `zfs list`; an unmounted dataset fails with `busy` for that dataset only), then runs `ananas-agent fs-child`
with the account's UID, GID and groups. The child refuses to run as root and reaches files only through an
`os.Root` opened on the mountpoint: paths are relative to the share, `..`, `.`, empty components, a leading `/`
and NUL are refused, and a link that leads out of the share is not followed (the kernel resolves each path
beneath the root). Writes into `.zfs` and `.ananas-upload` are refused. Errors: `not_found`, `already_exists`,
`forbidden` (permission denied, or a path leading out of the share), `no_space`, `busy`.

| Operation | Parameters (besides `account`, `dataset`) | Notes |
| --- | --- | --- |
| `fs.list` | `path` | At most 20,000 entries (`truncated`); links are listed, not followed |
| `fs.stat` | `path` | |
| `fs.search` | `path`, `query` | Names containing `query`, case-insensitive, at most 500; skips `.ananas-upload` |
| `fs.mkdir` | `path` | One folder, mode 0770 (the share default ACLs apply) |
| `fs.move` | `src`, `dst`, `overwrite` | Inside one share |
| `fs.delete` | `paths`, `permanent` | Without `permanent`, into `.recycle/<account>/` keeping the tree (the Samba recycle bin); items already in the bin can only be deleted permanently |
| `fs.recycle.empty` | none | Empties `.recycle/<account>` |
| `fs.read` | `path`, `offset`, `length` | Binary out; `length` 0 = to the end |
| `fs.thumbnail` | `path`, `size` (16-512) | Binary out, JPEG; PNG, JPEG and GIF decoded by Go code, at most 64 MB and 40 megapixels |
| `fs.write` | `path`, `upload_id`, `offset`, `final`, `overwrite` | Binary in; appends to `.ananas-upload/<account>-<upload_id>` when `offset` equals its size (else `busy`), renames it to `path` on the final chunk; staged uploads abandoned for a week are removed |
| `fs.upload.status` | `upload_id` | Bytes staged so far: where a resumed upload continues |
| `fs.copy` | `src`, `dst`, `overwrite` | Job; the source may be in `.zfs/snapshot/` (a restore); links are skipped |
| `fs.archive` | `paths`, `dst` | Job; a new zip file |
| `fs.extract` | `path`, `dst` | Job; zip; entries leading out of `dst` and links are skipped, existing files are never replaced |
| `jobs.list` | none | Every job, newest first |
| `jobs.status` | `id`, `after` | The job and its message lines numbered after `after` (at most 500) |
| `jobs.cancel` | `id` | `systemctl stop` of its unit |

A job is a transient unit `ananas-job-<id>.service` started with `systemd-run` with the account's UID, GID and
groups, `NoNewPrivileges`, `MemoryMax=1G` and `UMask=0007`. It survives a restart of the agent and of the LXC.
Its specification is in `/var/lib/ananas/jobs/` (root only) and its log in `/var/log/ananas/jobs/<id>.log`, one
JSON line per message or progress step, the last one saying how it ended; a job whose log has no end line is
`running` while its unit is active, `interrupted` otherwise. A second job on a dataset that has a running one is
refused with `busy`. The files of a job finished more than 30 days ago are removed.

## Cloud sync and the configuration backup (contract 1.5,)

rclone is the pinned release shipped in the agent package (`/opt/ananas/bin/rclone`, version and SHA-256 in
`deploy/rclone/`), never run as root. A cloud account ("remote") is saved on the host only, one rclone section
per file in `/etc/ananas/rclone/remotes/` (root, 0600); no operation returns a token, a password, a cookie or a
trust token, and the operations that carry a secret (`cloud.remote.create`, `cloud.remote.verify`) are never
audited. Each run gets a copy of its remote section in a 0600 file owned by the account of the run, in a private
directory under `/var/lib/ananas/rclone/run/`; when the run ends the agent copies back only the keys rclone
refreshes (`token`, `cookies`, `trust_token`, `auth_session`) and removes the directory. Tasks are saved in
`/etc/ananas/rclone/tasks/` and run by id.

| Operation | Parameters | Notes |
| --- | --- | --- |
| `cloud.oauth.start` | `remote`, `type` (`onedrive`, `drive`) | The sign-in address of rclone own client with its `localhost:53682` redirect, PKCE and a state valid 15 minutes |
| `cloud.remote.create` | `remote`, `type`, `replace`; OAuth `redirect_url`; iCloud `apple_id`, `password`, `service` (`drive`, `photos`); WebDAV `url`, `user`, `password`, `vendor` | OAuth: the pasted address must be `http://localhost:53682/` (or `127.0.0.1`) with the pending state; the agent exchanges the code (OneDrive also reads the drive id). iCloud: the password is written obscured to a tmpfs file of `ananas-svc` and rclone signs in through `rclone rcd` on a unix socket (no secret on a command line); the answer is `pending_code` with the question. The Apple ID password is never saved |
| `cloud.remote.verify` | `remote`, `code` | The answer to the pending iCloud question: the 2FA code, `sms`, or the number of a phone; the trust token and cookies are saved, the pending file removed |
| `cloud.remote.list` | none | Type, `ready` or `pending_code`, sign-in date, iCloud session end (30 days) |
| `cloud.remote.test` | `remote` | Lists the root as `ananas-svc`; `about` sizes when the service knows them; `ok: false` with a message on failure |
| `cloud.remote.delete` | `remote` | Refused (`busy`) while a task uses it |
| `cloud.task.apply` | `task` | Validated: the remote exists, the dataset is in a NAS pool, the account is a NAS account, folders are clean relative paths without filter characters, `max_delete` is required (files for `push` and `pull`, percent 1-100 for `bisync`), `push` needs a `versions_path` outside the synced folder, iCloud Photos only `pull`, `bisync` on iCloud Drive needs `experimental`, the bandwidth limit is an rclone timetable |
| `cloud.task.delete`, `cloud.task.list` | `task` / none | |
| `cloud.task.run` | `task`, `dry_run`, `resync`, `resync_mode` (`path1`, `path2`, `newer`) | Job `cloud.task.run` as the account of the task. Refused (`busy`) when the dataset is not mounted, has a guest volume or an unmounted child below it (`zfs.Servable`), or another job writes it; the task folder must not be a link. Before a run that is not a dry run: snapshot `<dataset>@ananas-presync-<task>-<UTC>` (recursive) and the oldest beyond `presync_keep` destroyed. `push` is `rclone sync` with `--backup-dir <versions_path>/<UTC>`, `pull` is `rclone copy`, `bisync` runs with `--resilient --recover --max-lock 2m --conflict-resolve <conflict> --conflict-loser num --conflict-suffix conflict --compare size,modtime` and only with `resync` when asked |
| `cloud.backup.upload` | `name`, `remotes` | Job as `ananas-svc`: `rclone copyto` of a host backup to `anaNAS-recovery/<name>` of each account |
| `sys.backup.put` | `name` (`ananas-config-<UTC>.anb`) | Binary in (at most 64 MiB): the encrypted backup written by the backend, kept in `/var/lib/ananas/backup/` (0640 root:ananas-svc) and in `<pool mountpoint>/.ananas-config/` of every mounted NAS pool, the newest 14 in each |
| `sys.backup.list` | none | The backups and where their copies are |
| `sys.backup.get` | `name` or `latest` | Binary out |

A cloud job log keeps one line per rclone statistic (every 10 s), notice and error, never one per file (at most
100 errors are listed). Its end line has the result `{dry_run, transfers, bytes, deletes, errors, conflicts,
preview}` (`preview`: what a dry run would do, at most 1000 entries; `conflicts`: the paths bisync reported "New
or changed in both paths") or an error with the code `max_delete` (stopped by `--max-delete`), `resync_required`
(a two-way task needs a resync the user asks for), `auth_required` (the account must sign in again) or
`exec_failed`.

## Monitoring, UPS and drift (contract 1.6,)

| Operation | Parameters | Notes |
| --- | --- | --- |
| `zfs.pool.events` | `after` (eid) | The ZFS event queue (`zpool events -H -v`) of the NAS pools after an eid: device errors, state changes (a disk `REMOVED` or `FAULTED`), scrub and resilver ends; history and config-sync events are left out, at most 500. `last_eid` is the highest eid seen; the queue starts again at boot, so a `last_eid` lower than the `after` sent means a reboot |
| `zfs.disk.smart` | `disk` | `smartctl -j -a` of a whole disk listed by `zfs.disk.list`, by its by-id name: health, temperature, hours, the ATA counters 5/197/198/199, the NVMe wear and errors, the self-test state. Exit bits 2-7 (disk problems) still answer; bits 0-1 fail |
| `zfs.disk.smart.test` | `disk`, `type` (`short`, `long`) | `busy` when the disk refuses (a test is running) |
| `zfs.disk.spindown.apply` | `disks` [{`disk`, `minutes` 0-330}], `check` | Spinning disks only (`queue/rotational`); `hdparm -S` now and `/etc/udev/rules.d/69-ananas-spindown.rules` for every boot; the whole list each time |
| `sys.sensors` | none | hwmon temperatures (CPU, board, NVMe; SATA with `drivetemp`) |
| `sys.logs.read` | `source`, `lines` (1-2000), `since` (Unix seconds), `priority` (0-7) | The journal of one NAS service from a fixed list, the kernel, or the agent audit log (`audit`, without call parameters) |
| `sys.nut.apply` | `mode` (`off`, `standalone`, `netclient`); standalone `driver` (`usbhid-ups`, `nutdrv_qx`, `blazer_usb`, `dummy-ups`), `low_battery`; netclient `host`, `ups`, `user`, `password` (secret); `check` | Renders `/etc/nut/{nut.conf,ups.conf,upsd.conf,upsd.users,upsmon.conf}` (the originals kept once in `/etc/ananas/backup/nut/`, the group of each replaced file kept) and starts what the mode needs; `upsmon` on the host runs `/sbin/shutdown -h +0` on battery and low (invariant 10). The local upsmon password is made by the agent (`/etc/ananas/nut/upsmon.pass`) and never leaves the host. `dummy-ups` reads `/etc/nut/ananas-dummy.dev`, written once and then left to whoever simulates a power cut. Never audited (the remote password) |
| `sys.nut.status` | none | `upsc` of the UPS upsmon watches: status flags, charge, runtime, load |

**Drift.** `smb.config.apply`, `nfs.exports.apply`, `sys.nut.apply` and `zfs.disk.spindown.apply` accept
`check: true`: the file is rendered from the model and compared with the live one, nothing is written or run, and
`changed` lists the files that differ (a hand edit or a package upgrade). The backend re-applies on request.

## Operations in contract 1.3

Changed in 1.3: every `zfs` write first lists the tree and refuses volumes and datasets named like Proxmox guest volumes (`vm-N-disk-N`, `subvol-N-disk-N`, `base-N-…`); a recursive snapshot leaves them out (one atomic `zfs snapshot` of the eligible file systems) and a recursive dataset destroy is refused when the tree holds one.

| Operation | Parameters | Notes |
| --- | --- | --- |
| `sys.info` | none | Host, kernel, CPU, memory, ZFS and Proxmox VE versions, declared NAS pools |
| `sys.services.status` | `services` (optional subset of the enum) | State of the NAS services as seen by systemd |
| `sys.metrics.stream` | `interval_ms` (500–60000, default 2000), `count` (optional) | Stream: CPU, load, memory, ARC, network, pool I/O |
| `zfs.pool.status` | `pool` (optional) | Health, capacity, last scan, vdev tree; `redundant` is false for a single-disk pool |
| `zfs.dataset.list` | `root` (optional) | File systems and volumes with their main properties |
| `zfs.snapshot.list` | `dataset`, `recursive` | Oldest first (by creation transaction) |
| `zfs.disk.list` | none | Whole disks with a `/dev/disk/by-id` id; `free` is false with a `reason` (`partitioned`, `filesystem`, `mounted`, `in_use`) when the disk carries data. Added in 1.1 |
| `zfs.pool.create` | `name`, `layout` (`single`, `mirror`, `raidz1`-`raidz3`), `disks` (1-16 ids) | Creates a managed pool (`ananas:managed=on`) on free disks; never forces. Added in 1.1 |
| `zfs.pool.attach` | `pool`, `device` (leaf vdev), `disk` | Mirrors a leaf vdev onto a free disk. Added in 1.1 |
| `zfs.pool.replace` | `pool`, `device` (leaf vdev), `disk` | Replaces a leaf vdev with a free disk. Added in 1.1 |
| `zfs.pool.scrub.start`, `zfs.pool.scrub.stop` | `pool` | Starts or stops a scrub. Added in 1.1 |
| `zfs.dataset.create` | `name`, `properties` (optional) | `zfs create`, never `-p`, always with `setuid=off` and `devices=off` (1.3). `properties`: `compression`, `recordsize`, `atime`, `quota_bytes`, `refquota_bytes`, `reservation_bytes` (0 = none). Added in 1.1 |
| `zfs.dataset.update` | `name`, `properties` (at least one key) | `zfs set` in one call, `zfs inherit` for each key given as `inherit`. Properties are applied in order (`set` first, then each `inherit`), so a failure can leave earlier ones applied. Added in 1.1 |
| `zfs.dataset.destroy` | `name`, `confirm_name`, `recursive` | `confirm_name` must equal `name` exactly; a pool root is refused. Added in 1.1 |
| `zfs.snapshot.create` | `dataset`, `name`, `recursive` | Result `snapshot` is `dataset@name`. Added in 1.1 |
| `zfs.snapshot.destroy` | `snapshot`, `confirm_name`, `recursive` | `confirm_name` must equal `snapshot` exactly. Added in 1.1 |
| `zfs.snapshot.rollback` | `snapshot`, `confirm_name`, `destroy_newer` | `destroy_newer` adds `-r`. Added in 1.1 |
| `zfs.snapshot.clone` | `snapshot`, `target` | The target must be in the pool of the snapshot. Added in 1.1 |
| `smb.config.read` | none | Effective Samba configuration from `testparm -s` |
| `nfs.exports.read` | none | `/etc/exports` and `/etc/exports.d/*.exports`, parsed |
| `users.user.create` | `name`, `uid` | Host account without login or home with the UID chosen by the backend (2000-59999, refused when in use; since 1.3), primary group `ananas-users` (created when missing). A name taken by any user or group is refused. Added in 1.2 |
| `users.user.update` | `name`, `groups` | Replaces the supplementary groups; only anaNAS groups (GID 2000-59999) can be given. Added in 1.2 |
| `users.user.delete` | `name`, `confirm_name` | Removes the Samba and the host account; files are kept. Added in 1.2 |
| `users.group.create`, `users.group.delete` | `name`, `gid` (`confirm_name` to delete) | Groups with the GID chosen by the backend (2000-59999, refused when in use; since 1.3). Added in 1.2 |
| `smb.config.apply` | `workgroup` (optional), `shares` | Generates the whole `smb.conf`, checks the candidate with `testparm`, replaces the live file and reloads Samba; the first foreign `smb.conf` is kept as `/etc/ananas/backup/smb.conf.orig`. A share names a dataset, never a path. Since 1.3 every share has `root preexec = /opt/ananas/bin/ananas-agent mountcheck <dataset>` with `root preexec close = yes` (an unmounted dataset refuses the connection) and `inherit acls = yes`; no forced group or masks. Since 1.8 a guest share names `guest_group` (its read-only host group, since agent 0.8.2 exactly `<share>-ro`): `guest account = ananas-guest`, and that account is made a member of exactly the guest groups (`usermod -G`), so a guest reads through the ACLs. Added in 1.2 |
| `smb.share.prepare` | `dataset`, `rw_group`, `ro_group` | Sets `xattr=sa`, `acltype=posixacl`, then `root:root 0770` on the root of the dataset with access and default ACLs (`setfacl --set`): `rw_group` `rwx`, `ro_group` `r-x`, owning group and others `---` (since 1.3). Only the root folder is changed; idempotent. Added in 1.2 |
| `smb.user.setpassword` | `name`, `password` | `smbpasswd -s -a` with the password on standard input. The parameters are never written to the audit log. Added in 1.2 |
| `smb.user.setenabled` | `name`, `enabled` | Enables or disables the Samba account. Added in 1.2 |
| `smb.sessions.list` | none | Sessions from `smbstatus -j` with the shares each one uses. Added in 1.2 |
| `smb.session.kill` | `pid` | Stops the `smbd` process of a session; the process must be in the session list. Added in 1.2 |
| `nfs.exports.apply` | `exports` (`dataset`, `squash`, `group`, `clients` with `client` and `access`) | Every export carries `mp`, so an unmounted dataset is not offered; with `squash: all`, `group` is the GID clients are mapped to (since 1.3). Generates `/etc/exports.d/ananas.exports` and runs `exportfs -ra`; on failure the previous file is put back. Clients are addresses or CIDR networks only. Added in 1.2 |

Operations on accounts answer `forbidden` for an account outside the anaNAS range and `not_found` for one that
does not exist.

## Fresh installation (contract 1.11,)

The scope of the agent is a set of NAS roots: `nas_pools` (whole pools) and `nas_roots` (datasets of a pool the agent
does not own, such as `rpool/nas`); a root that is or holds the dataset of `/` is dropped at start. `zfs.disk.list` adds
`contents`, `guests` and `wipe_blocker` (`mounted`, `pool`, `lvm`, `raid`, `system`, `guest`), and a disk named by a guest
configuration is not free (`reason: guest`). `zfs.disk.wipe` (`id`, `confirm`: the serial, or the id without one) clears
ZFS labels then every signature. `users.accounts.list` returns `/etc/ananas/accounts.json`, the accounts anaNAS made and
the highest IDs it ever made: only recorded accounts are managed, and an ID at or below the highest is refused.
`sys.info` adds `nas_roots` and `system` (`root_fs`, `root_dataset`). `ananas-agent storage-check` prints the same facts
for `install.sh` (exit 3: nowhere to put NAS data).

## Ransomware guard (contract 1.12,)

Detection and the block run in the agent, so they work while the LXC is down (invariant 10). Every Samba share has
`full_audit` first in its `vfs objects`; the global section logs `create_file`, `renameat` and `unlinkat` (success and
failure) with the prefix `ananas|%u|%I|%S` to syslog (identifier `smbd_audit`), and the packaged smbd drop-in turns the
journal rate limit off for smbd. The agent reads those lines as they are written, with one long-lived
`journalctl -f` after its cursor while the guard is on and watches a share (contract 1.16, below; before, and
whenever that reader is not running, once a second with `journalctl --after-cursor`), and counts, per
account, within `rate_seconds`: files renamed or rewritten in place (`open` with write access; an overwrite or a delete
of a file the account read first), files deleted, and files given a known ransomware name or a ransom note. Files the
account created itself in the window are never counted (a copy, a download, an office save). Touching a canary (write,
rename, delete, even when refused) blocks at once; reading one does not. Exclusions (accounts, client addresses or
subnets, shares) skip everything, canaries included. Every minute the canaries are also checked on disk: one missing or
changed with no SMB client seen opens an incident without an account.

A hit writes the incident to `/etc/ananas/guard/state.json` first; from then on `smb.user.setenabled` (enabled), every
`fs` operation of the account and `cloud.task.run` answer `blocked`, and a state that cannot be read refuses them too.
Then the Samba account is disabled, its smbd processes are stopped, each watched dataset gets the user hold
`ananas-guard-<id>` on its newest snapshot older than the first suspicious change and on a fresh snapshot
`<dataset>@ananas-guard-<id>-<UTC time>`, and running cloud jobs are cancelled. Nothing is destroyed. The block is
written to the audit log (`guard.block`, `guard.block#end`, client `guard`). The canaries
(`!ananas-canary-do-not-touch.txt`, `~ananas-canary-do-not-touch.txt`, mode 0444, written as root through an `os.Root`)
are hidden from `fs.list`.

| Operation | Parameters | Notes |
| --- | --- | --- |
| `guard.status` | none | Rules, incidents (`id`, `account`, `reason` canary, rate, deletes, extension or canary_changed, `first_suspicious`, `files`, `holds`, `errors`, `active`), `cloud_paused`, the canaries of each share, the audit source: `mode` (`off`, `follow`, `poll`), its last line, its error and `follower_error` |
| `guard.apply` | `enabled`, `rate_files` (40), `rate_seconds` (60), `delete_files` (500), `extension_files` (3), `extensions`, `canaries`, `exclusions` {`accounts`, `addresses`, `shares`}, `shares` [{`name`, `dataset`}] | The whole rule set each time (desired state of the backend); each dataset must be servable; missing canaries are placed, changed ones reported and left as they are |
| `guard.events` | `after`, `limit`, `wait_seconds` (0 to 55, contract 1.16) | The newest 1000 events: `detected`, `account_disabled`, `sessions_ended`, `snapshot_held`, `cloud_paused`, `released`, `holds_released` |
| `guard.release` | `incident`, `confirm_account` (the blocked account, empty when none), `enable_account`, `release_holds` | Ends the incident; `enable_account` turns the Samba account back on (only when no other incident blocks it); `release_holds` drops the holds, also later on a released incident |

Also in 1.12: `zfs.disk.wipe` refuses a disk holding a pool a Proxmox storage names, a file system `/etc/fstab` or a
systemd mount unit names, a stacked child that is not a partition, or a device a guest names through any `/dev/disk`
link or `/dev/mapper`. A handler panic is answered `internal` and audited.

## Write-once and lock dates (contract 1.13,)

**Write-once (WORM).** A rule names a dataset and a folder of it (empty: the whole share) and a grace period (60 s to
10 years). A file whose last change (ctime) is older than the grace period can no longer be changed, renamed, moved or
deleted; new files can always be added. Three layers enforce it: Samba's `vfs_worm` (`worm` right after `full_audit`,
`worm:grace_period`) for a whole write-once share (`smb.config.apply` share field `worm_grace_seconds`, refused with
`time_machine`); the `fs` operations, which refuse a locked entry, a folder holding one, and the write-once folder or
any folder above it (`forbidden`; the rules reach the child process and the fs jobs in the request); and the guard's
sweep, every minute, which sets the immutable flag (`FS_IOC_SETFLAGS`, `FS_IMMUTABLE_FL`) on every regular file of a
rule whose grace is over, so NFS, the host and every other path obey too. The sweep opens the dataset as an `os.Root`,
does not cross into a dataset mounted below, opens each file without following a final link and checks it is the
entry it walked; it skips `.zfs`, `.recycle`, `.ananas-upload` and the canaries, looks only at files whose grace ended
since the last sweep, and at all of them once a day. The agent never clears the flag: removing a rule only stops new
files from being locked (destroying the dataset, when it has no lock date, drops them). The rules are part of
`guard.apply` (`worm` [{`dataset`, `folder`, `grace_seconds`}], applied whether detection is enabled or not) and
`guard.status` reports them and the sweep (`worm` {`last_sweep`, `locked`, `errors`}).

**Lock date.** `zfs.dataset.lock` {`dataset`, `until`} sets the user property `ananas:lock-until` (RFC 3339, UTC) on a
dataset below a NAS root; the date in force (set there or inherited from a dataset above) can only be moved later, at
most 100 years ahead. Before it the agent answers `locked` (403) to `zfs.dataset.destroy` of the dataset or one above
it, `zfs.snapshot.rollback`, `zfs.snapshot.destroy` of any of its snapshots (recursively: of the datasets below) and
`guard.release` with `release_holds` of an incident holding one of its snapshots (nothing is released then). A value the
agent cannot read locks forever (fail closed). `zfs.dataset.list` reports `lock_until`. It does not hold against root
on the host.

**Guided restore.** `zfs.snapshot.diff` {`snapshot`} lists what changed in a servable, mounted dataset since one of its
snapshots (`zfs diff -FH`, unescaped, relative to the dataset root; `.zfs`, the recycle bins, the upload area and the
canaries left out; at most 10000, `truncated`). `fs.restore` {`account`, `dataset`, `snapshot`, `paths`} is an fs job
that copies the paths back from `.zfs/snapshot/<snapshot>` with the account's credentials (invariant 7), replacing what
is there; a path that fails is logged and the job fails at the end with the count.

| Operation | Parameters | Notes |
| --- | --- | --- |
| `zfs.dataset.lock` | `dataset`, `until` | Extend only; a pool or NAS root is refused |
| `zfs.snapshot.diff` | `snapshot` | `changes` [{`change` modified, added, removed, renamed; `type` file, directory, link, other; `path`; `new_path`}] |
| `fs.restore` | `account`, `dataset`, `snapshot` (the part after `@`), `paths` (1 to 1000) | Job |

## Directory accounts and the domain (contract 1.14,)

**Core (every edition).** A directory account or group is `WORKGROUP\name`: the workgroup in capitals, a backslash,
the name (letters, digits, `.`, `_`, `-`, single inner spaces; at most 64). The core accepts such a name only while
a module of the edition provides an account directory and says the host is a member; otherwise it is
`invalid_params` (the Base edition has no directory). Every ID a directory gives is checked by the core against the
reserved range 10,000,000–19,999,999: a UID or primary GID outside it is `forbidden`, groups outside it are
dropped.

| Where | What changes |
| --- | --- |
| `fs.*` `account` | A directory account runs the child with its UID, primary GID and its groups in the reserved range (never root, never a host or anaNAS group); a blocked one answers `blocked` |
| `smb.config.apply` `rw_users`, `ro_users`, `rw_groups`, `ro_groups` | Directory names are rendered quoted (`"ANATEST\alice"`, `@"ANATEST\nas-staff"`); while the host is a member, `[global]` takes the member lines of the directory (a closed set of keys checked by the core) and every share loads `acl_xattr` after the guard's modules. The model of every apply is kept in `/etc/ananas/samba/model.json`: a join or a leave renders the same shares again (after a leave without the directory principals, a share left with nobody switched off) |
| `smb.share.prepare` `directory` | Up to 64 `{kind: user\|group, name, access: rw\|ro}` added to the access and default ACL of the share root as numeric entries resolved on the host (`u:<uid>`, `g:<gid>`) |
| `guard.*` | On a member the guard counts and blocks a directory account by its full name (never the local account of the same name); every blocked account, local or directory, is in `/etc/ananas/samba/blocked.conf` as `invalid users`, included in `[global]`; a directory account has no `smbpasswd -d`; the release admits it again (`account_enabled` stays false: there is no Samba account to enable) |

New error code `precondition` (412): the host is not ready for the change (DNS, clock, PAM files changed by hand).

**Contract 1.15.** On a member the guard keeps any `WORKGROUP\name` of the audit whole, also a name
outside the syntax above (an apostrophe, an accent, a machine account's `$`): Samba's `%u` may write `_` for an
unsafe byte, so the block also records the spellings of the account's SMB sessions that the audit's spelling stands
for (`names`: each `_` for any byte but an ASCII letter or digit, the same length) and refuses each one Samba can
take quoted (`"` `\` `%` `,` `|`, control characters and outer spaces excluded); an account it cannot refuse by name
gets the share-level block, the share's dataset `readonly=on` until the release (`read_only`, put back as it was).
`guard.status` incidents gain `names`, `read_only`, `read_only_local`; `guard.release` `confirm_account` takes the
account as `guard.status` gives it. `domain.status` gains `joining`: a join running now, or one cut half-way (the
agent killed): not a member (smb.conf standalone, no lookups or sign-in), `domain.join` refused until `domain.leave`,
and undone by the agent's start.

**Pro module `domain`** (schemas in `pro/agent/domain/schema/ops/`, built only with the tag `pro`):

| Operation | Parameters | Notes |
| --- | --- | --- |
| `domain.status` | none | `member`, `installed` (winbind and its NSS module), `realm`, `workgroup`, `controller`, `joined_at`, `online` (`wbinfo -t`, at most 5 s) |
| `domain.join` | `realm` (capitals), `workgroup`, `admin`, `password` (secret) | First `_ldap._tcp` and `_kerberos._udp` of the realm through the host's own resolver and the clock of the controller (SMB2 NEGOTIATE, within 4 minutes): `precondition` otherwise, nothing changed; smb.conf rendered again as it is; then the standalone `krb5.conf` and `nsswitch.conf` saved under `/etc/ananas/domain/saved/`, `krb5.conf` and the member `smb.conf` written, `net ads join -U <admin> --no-dns-updates` with the password on standard input (`PASSWD_FD=0`), `nsswitch.conf` with `files winbind` on `passwd` and `group` only, `pam-auth-update --package --disable winbind` (checked: PAM files changed by hand are `precondition`), winbind and smbd restarted. Any failure puts the standalone files back. Never audited with its parameters |
| `domain.leave` | `admin` and `password` (secret), both or neither | With them `net ads leave` first (its failure is reported, the leave goes on); then the saved files written back in place, the PAM profile enabled again if it was, smb.conf rendered standalone, winbind and smbd restarted; works with the controller down |
| `domain.users.list`, `domain.groups.list` | `query`, `limit` (1–500, default 200) | `wbinfo -u` / `-g`: names of the joined workgroup with their ID, only IDs in the reserved range |
| `domain.authenticate` | `account` (`WORKGROUP\name`), `password` (secret) | `ntlm_auth --helper-protocol=squid-2.5-basic` reads the name and password (each byte but letters and digits as `%XX`) on standard input; `authenticated`, the canonical `account` and `uid`; `busy` when they do not match and `wbinfo -P` finds no controller within 5 s (a sign-in while the controller is down is not a wrong password) |

**Contract 1.16 (performance pass).** The audit lines are read by a long-lived reader
(`journalctl -f -n all -o json --output-fields=MESSAGE -t smbd_audit` after the cursor), a child of the agent started
through the streaming runner of `sysexec` (the allowlist, an argument array, the clean environment, no shell, no
standard input). The watcher supervises it: when it ends it is started again after the cursor, with a delay of 1 s
that doubles up to 5 minutes, and until then the journal is read as before, on a timer, from the same cursor; every
5 minutes the journal itself is asked once, and a reader holding back a line older than 5 s is stopped and started
again. `guard.status` reports `audit.mode`: `off` (the guard is off or watches no share: nothing is read, and
when it is turned on the reading starts at that moment), `follow` or `poll` (with `audit.follower_error`, why the
reader is not running). `guard.events` takes `wait_seconds`: with no event after `after` the answer waits until one
is added or the time is over (at most 8 calls wait at once; one more is answered at once), without the family lock.
**A successful `guard.events` that returns no event is not written to the audit log**; one that returns events, a
refused or failed one and every other call are, as before.

## Adding an operation

1. Write `ops/<family>.<action>.json` with `$defs/params` (a closed object) and `$defs/result`.
2. Implement the handler in `agent/ops/<family>/` using only `sysexec.System` to reach the host, and register
   it in `agent/internal/app/app.go`. Add the program to `sysexec.Programs` if it is new.
3. Test it through `optest.Harness`, including `optest.MaliciousNames` for every name parameter.
4. Bump `ContractVersion`: minor for an addition, major for an incompatible change.

## NAS networks (contract 1.7,)

The agent keeps the NAS network model in `/etc/ananas/net/state.json` (root, 0600), never in
`/etc/network/interfaces`, which Proxmox VE manages; `ananas-net.service` (`ananas-agent net-boot`) applies it at
boot, before Samba, NFS, Avahi and wsdd2. It is applied with `ip`: addresses with `noprefixroute`, and each network
gets a routing table and rule of its own (`4200` + its index, `from <address>`), so replies leave from the network
they arrived on and the main table, the management address and its bridge are never changed. A network on a
bridge or on the management port (shared with Proxmox) takes only an extra static address or a VLAN interface of
its own; MTU, DHCP and bonds need spare ports: physical, not the management port, not named by the Proxmox network
configuration (bridge ports, bond slaves, a method other than `manual`, pending `interfaces.new` included), no
master, no address. The agent channel bridge is never used. A bond or VLAN interface that already exists is refused unless the
applied model made it (agent 0.8.2,), and the NAS subnet may not overlap the agent channel's.

| Operation | Parameters | Notes |
| --- | --- | --- |
| `net.status` | none | Interfaces (guests' `veth`/`tap`/`fw*` left out), with `spare` and the `reason` a port is not spare; the management devices; the applied model; `pending` and `revert_at` |
| `net.apply` | `model` {`name`, `exclusive`, `multichannel`, `bonds` [{`name` `anabond0-9`, `mode` `active-backup`/`802.3ad`, `ports`}], `networks` [{`id`, `device`, `vlan`, `address` or `dhcp`, `gateway`, `mtu`, `check_target`}]}, `confirm_seconds` (30-900, default 120), `check` | The whole model each time. A static address must not be on the host already and is ARP-probed (RFC 5227) on its link: `already_exists` when another device answers. The revert timer `ananas-net-revert` (a transient systemd timer running `ananas-agent net-revert`) is armed before anything changes; then the steps of the old plan the new one lacks are removed and the new ones added, the DHCP leases awaited (30 s), each `check_target` pinged from the NAS address (with an MTU above 1500: a full-size packet with "do not fragment"), and the service files written. A failed check reverts at once (`exec_failed`, "the previous network configuration was put back"). `busy` while a change waits. `check: true` compares only (drift) |
| `net.confirm` | none | Keeps the change: the state loses its previous model and the timer is stopped |
| `net.revert` | none | Puts the previous model back now |

A change that is never confirmed is reverted by the timer, by the host alone, with the LXC down (invariant 10); a
reboot before the confirmation drops it too (`net-boot`). DHCP runs `dhclient` as the transient unit
`ananas-dhcp-<link>` with the agent itself as its script (`/opt/ananas/bin/ananas-dhcp-hook`): the lease sets the
address and the network's own table only, never the main default route, DNS or the host name. A lease that is
another link's address or overlaps the management or agent subnets is refused and dropped (0.8.2). The changes
of the state (`net.apply`, `net.confirm`, `net.revert`, `net-revert`, `net-boot`) hold `flock` on
`/run/ananas-net.lock`; the responder answers only senders on the link's own subnets.

Service files written with the model: `/etc/ananas/samba/bind.conf` (included at the end of the global section of
`smb.conf`: `netbios name`, `multicast dns register = no`, with `exclusive` also `interfaces` and `bind interfaces
only`, with `multichannel` `server multi channel support`), `/etc/nfs.conf.d/ananas.conf` (`[nfsd] host=` with
`exclusive` and only static addresses), `/etc/ananas/net/mdns.json` (since 1.8: the NAS name and, per NAS link, its address, read by `ananas-mdns.service`,
the agent binary as `ananas-agent mdns` under a dynamic user, which answers mDNS for `<name>.local` and LLMNR for
`<name>` on the NAS links only and only with their NAS addresses), `/etc/avahi/services/ananas-smb.service`
(SMB, device info and the Time Machine shares of `smb.conf` under the NAS name) and the wsdd2 drop-in
`/etc/systemd/system/wsdd2.service.d/ananas.conf` (`-w` WSD only since 1.8, `-N`, `-H`, and `-i` with one exclusive
link). `/etc/avahi/hosts` is no longer written (Avahi refuses a second name for the host's own addresses): a file
of 1.7 is emptied to its header. The agent writes the files again when it starts. `smb.config.apply`
writes them again after `smb.conf`, so the Time Machine records follow the shares. A share's `hosts_allow` (IPv4
subnets) becomes its `hosts allow`.

## iPhone backup (contract 1.9,)

| Operation | Parameters | Notes |
| --- | --- | --- |
| `ios.devices.list` | none | `tools_version` (at least 1.4.0) and the devices: UDID, name, model, iOS version, paired. Runs the tools as `ananas-svc`; read only: `ideviceinfo -s`, so listing never pairs (no trust dialog) |
| `ios.pair.start` | `udid` | `pending` until the trust dialog is answered on the device; `denied`; `paired` |
| `ios.pair.status` | `udid` | Whether the device trusts the host now |
| `ios.backup.start` | `udid`, `dataset` (`<pool>/backup/ios/<udid>`, mounted), `full` | Job `ios.backup.start` as `ananas-svc`; without `full` the tool continues the last backup; the agent first gives the mounted root to `ananas-svc` (0700); the job log has the progress and the error lines; success needs exit 0, no error line and the tool's `Backup Successful.`; the snapshot is the backend's |
| `ios.backup.encryption` | `udid`, `enabled`, `password` (secret, 1 to 255 printable ASCII characters) | Synchronous; `idevicebackup2 -i` (interactive mode, the only one that reads standard input). `enabled` true: the password is the new one (sent twice on standard input); false: the current one. Never audited, never on a command line, never returned |

A job of this family is started with `fs-job` as the `ios.` kinds (`agent/cmd/ananas-agent/main.go`).
