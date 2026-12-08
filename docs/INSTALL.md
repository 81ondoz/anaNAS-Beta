# Installing anaNAS Beta

This guide takes you from a Proxmox VE host to a running anaNAS. Every command runs **on the Proxmox host, as root**:
in the Proxmox web interface, select your node and open **Shell** (or connect with `ssh root@<proxmox address>`).

> [!WARNING]
> anaNAS is beta software. Try it first on a host whose data you have backed up elsewhere. The installer never wipes
> a disk; wiping a used disk is a separate, explicit step in the interface, where you type its serial number.

## 1. Before you start

| You need | Notes |
| --- | --- |
| Proxmox VE 9 on amd64 | `pveversion` shows `pve-manager/9.x` |
| A place for NAS data | **One of:** an extra disk (empty or used); several disks (mirror, RAIDZ); or Proxmox installed on ZFS, where anaNAS uses a dataset `rpool/nas` on the system pool. A single disk with Proxmox on LVM is refused with the reason, and nothing is changed. |
| Network | DHCP on the LAN, or a free static address for the interface container |
| Internet access | for the Debian packages of the NAS engine and the container template |
| Resources | about 1 GB of RAM and 8 GB of disk for the interface container |

What the installer adds to the host:

- the NAS engine packages: Samba, NFS server, wsdd2, Avahi, smartmontools;
- the `ananas-agent` package (a systemd service), its configuration and the anaNAS certificate authority in
  `/etc/ananas/`;
- a Proxmox API user `ananas@pve` with **read-only** roles and its token;
- an internal bridge `vmbr1` for the channel between the container and the agent;
- an unprivileged Debian 13 container (default ID 120, or the next free one) described as "anaNAS interface".

Your existing VMs, containers and their storage are never changed.

## 2. Install

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/81ondoz/anaNAS-Beta/main/ananas.sh)"
```

The script checks the host (Proxmox version, architecture, root), finds the latest release and asks:

1. **Install?** – a summary of what will be added.
2. **Default or Advanced settings.**
   - *Default*: DHCP address, next free container ID, the container disk on `local-lvm`, `local-zfs` or the first
     suitable storage, the NAS data decided later in the setup assistant.
   - *Advanced*: you choose
     - the **container ID**;
     - **DHCP or a static address** (address with prefix, for example `192.168.1.50/24`, and the gateway);
     - the **Proxmox storage** of the container disk;
     - **where NAS data lives**: decide later, an existing ZFS pool that already holds your NAS data (anaNAS
       manages it from then on), or a dataset in a pool anaNAS does not own (for example `rpool/nas`).
3. **Confirm**, then the installation runs (a few minutes).

What happens during the installation:

1. the signed release is downloaded and its **signature checked before anything is unpacked**; every file of the
   bundle is checked against the signed list;
2. the host is checked for a place for NAS data (it stops with the reason, changing nothing, if there is none);
3. API user, bridge and container are created;
4. the certificate authority and the certificates of the agent and the backend are made (the CA key never leaves
   the host);
5. the agent and the NAS packages are installed and `ananas-agent selftest` runs;
6. the backend is installed in the container and checks both its channels.

At the end it prints something like:

```text
=== anaNAS installed
Open https://192.168.1.50 and follow the first run.
The first run asks for the setup token: pct exec 120 -- cat /var/lib/ananas/setup-token
```

Every step is idempotent: if the installation stops (for example for a network error), run the same line again.

### Without menus

To install with the default settings and no questions (for example in a script):

```bash
curl -fsSL https://raw.githubusercontent.com/81ondoz/anaNAS-Beta/main/ananas.sh | ANANAS_YES=1 bash
```

Or use the release installer directly with its options:

```bash
curl -fsSLO https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/install.sh
bash install.sh --release https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/release.json \
    --ip 192.168.1.50/24 --gw 192.168.1.1
```

| Option | Use |
| --- | --- |
| `--ip CIDR --gw ADDRESS` | static address of the interface container (default DHCP) |
| `--vmid ID` | container ID (default 120, or the next free one) |
| `--storage ID` | Proxmox storage of the container disk |
| `--pool NAME` | an existing ZFS pool that holds NAS data and is to be managed by anaNAS (repeatable) |
| `--nas-root DATASET` | a dataset to use as NAS storage in a pool anaNAS does not own |
| `--no-storage-check` | install even when the host has no place for NAS data yet |

## 3. First sign-in

1. Open the printed address, `https://<address>`. The browser warns about the certificate the first time: the
   interface uses a certificate of the anaNAS CA until you set a name and a certificate in **System → Certificate**.
   Accept the warning for now.
2. Enter the **setup token**. To read it, on the Proxmox host:

   ```bash
   pct exec 120 -- cat /var/lib/ananas/setup-token
   ```

   (replace `120` with the container ID the installer printed).
3. Create the **first administrator** (user name and password). A second factor (authenticator app or passkey) is
   optional and recommended: **Users & Groups → your account**.
4. The **setup assistant** opens beside the workspace. Continue with [docs/USAGE.md](USAGE.md).

## 4. Upgrade

Run the same line again:

```bash
bash -c "$(curl -fsSL https://raw.githubusercontent.com/81ondoz/anaNAS-Beta/main/ananas.sh)"
```

It sees that anaNAS is installed and offers **Upgrade**. The upgrade:

1. checks the signature of the new release;
2. saves the current agent, configuration, certificates, backend and database under `/root/ananas-backup/`;
3. updates the agent first (never to an older version) and runs `ananas-agent selftest`;
4. renews certificates that expire within 90 days;
5. updates the backend in the container and runs its check;
6. if a check fails, puts the previous version back.

Shares, pools and data are never touched by an upgrade. When **System → Updates** has a release address, the
interface shows a notice when a newer release exists; the upgrade itself is always the line above.

## 5. Remove

Run the same line and choose **Remove anaNAS**. A checklist offers:

| Option | Effect |
| --- | --- |
| *(none)* | the shares stop (Samba gets back the configuration it had before anaNAS), the container is stopped and no longer starts at boot, the agent is removed |
| Keep shares | the shares and exports keep being served by the host without anaNAS |
| Remove container | the interface container is destroyed too (its database and secret key are saved first) |
| Remove API user | the Proxmox user `ananas@pve`, its token and roles are removed |
| Purge | `/etc/ananas`, the configuration backups and the audit trail are deleted as well |

**Pools, datasets, files and the NAS accounts that own them are never touched.** Every file replaced is saved under
`/root/ananas-backup/uninstall-<time>/`. Installing again brings everything back. NAS addresses added in
**System → Network** stay until the next reboot of the host.

## 6. Troubleshooting

All commands on the Proxmox host as root; `120` is the container ID.

| Symptom | Check |
| --- | --- |
| The installer stops at the storage check | the host has no place for NAS data: add a disk, or install with `--nas-root` on an existing pool |
| The interface does not open | `pct status 120`; `pct exec 120 -- systemctl status ananas-api` |
| The interface says the host cannot be reached | `ananas-agent selftest`; `pct exec 120 -- runuser -u ananas -- /opt/ananas/bin/ananas-api check` |
| A share is not visible from Windows | `systemctl status smbd wsdd2`; the share's networks in **Shares**; the Windows network profile must be *Private* |
| A Mac does not offer the Time Machine share | set a NAS name in **System → Network**, or connect once with *Finder → Go → Connect to Server* `smb://<address>` |
| An upgrade stopped | its output names the failed check; the previous version was put back; copies in `/root/ananas-backup/` |
| Locked out of the only administrator account | on the host: `pct exec 120 -- runuser -u ananas -- /opt/ananas/bin/ananas-api recover`, then open the interface and run the first setup again |
| Something else | **System → Support → Download** the support bundle and attach it to an [issue](https://github.com/81ondoz/anaNAS-Beta/issues) |
