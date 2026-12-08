#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Removes anaNAS from a Proxmox VE host. Pools, datasets, the NAS roots and every file on them are never
# touched; neither are the NAS accounts (they own those files) nor the Samba and NFS packages.
# Runs on: Proxmox as root (from a release bundle, or alone: it needs nothing else).
#
# Usage: bash uninstall.sh [options]
#   --keep-shares        leave the shares and exports anaNAS wrote in place (served without anaNAS from now on)
#   --remove-container   also destroy the anaNAS container (its database and secret key are saved first) and the
#                        internal bridge of the agent channel when no other guest uses it
#   --remove-api-user    also remove the Proxmox API user ananas@pve, its token and the roles anaNAS, anaNASGuest
#   --purge --yes        also delete /etc/ananas (the CA, the record of the accounts, the configuration), the
#                        configuration backups of /var/lib/ananas and the audit trail in /var/log/ananas; without it
#                        they are kept, so a new installation finds the accounts anaNAS made (UIDs never reused)
#   --vmid ID            the anaNAS container            (default: the one install.sh made, "anaNAS interface")
#
# What it does, in order (every file it replaces or removes is saved under /root/ananas-backup/uninstall-<time>/):
#   1. the shares stop: smb.conf goes back to the one found before anaNAS (or a minimal one), the anaNAS exports,
#      the Avahi, wsdd2 and NFS drop-ins and the spindown rule are removed, NUT gets its old files back;
#   2. the container is stopped and no longer starts at boot (destroyed with --remove-container);
#   3. the agent package is removed (its units go with it); the append-only attribute of the audit log is cleared
#      first, so the log can be kept as an ordinary file or deleted;
#   4. on request, the API user and the purge. NAS addresses added by System > Network stay until the next boot.
set -euo pipefail

keep_shares=0 rm_ct=0 rm_user=0 purge=0 yes=0 vmid=""
while [ $# -gt 0 ]; do
    case "$1" in
        --keep-shares) keep_shares=1; shift ;;
        --remove-container) rm_ct=1; shift ;;
        --remove-api-user) rm_user=1; shift ;;
        --purge) purge=1; shift ;;
        --yes) yes=1; shift ;;
        --vmid) vmid="$2"; shift 2 ;;
        *) sed -n '2,26p' "$0"; exit 2 ;;
    esac
done
die() { echo "error: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run as root on the Proxmox host"
[ -z "$vmid" ] || [[ "$vmid" =~ ^[1-9][0-9]{2,8}$ ]] || die "invalid --vmid"
[ "$purge" = 0 ] || [ "$yes" = 1 ] || die "--purge deletes the CA, the record of the accounts and the audit trail for good: add --yes"
installed() { { dpkg-query -W -f '${db:Status-Abbrev} ${Version}' ananas-agent 2>/dev/null || true; } | awk '$1 == "ii" {print $2}'; }
[ -n "$(installed)" ] || [ -d /etc/ananas ] || die "anaNAS is not installed here"
node="$(hostname -s)"
stamp="$(date +%Y%m%d-%H%M%S)"
saved=/root/ananas-backup/uninstall-$stamp
install -d -m 0700 /root/ananas-backup "$saved"
# save PATH: a copy under $saved with its directories, before the path is replaced or removed.
save() { [ ! -e "$1" ] || { mkdir -p "$saved$(dirname "$1")" && cp -a "$1" "$saved$1"; }; }
# The anaNAS container. The same block is in install.sh, update.sh and uninstall.sh. install.sh
# records the container's ID and the MAC address of its card on the agent bridge in /etc/ananas/container; a
# container is used only when it matches that record. On a host installed before the record, the one container with
# the "anaNAS interface" description is used only when it also has a card on the agent bridge, and is recorded then.
# A description alone (any Proxmox user who may edit a guest can write one) never makes a guest the anaNAS container.
ctrec=/etc/ananas/container
ct_mac() { # ct_mac VMID: the MAC address of the container's card on the agent bridge (current configuration only)
    local br
    br="$(sed -n 's/^bind_device:[[:space:]]*\([A-Za-z0-9_.-]*\).*/\1/p' /etc/ananas/agent.yaml 2>/dev/null | head -1)"
    [ -f "/etc/pve/lxc/$1.conf" ] || return 0
    sed '/^\[/q' "/etc/pve/lxc/$1.conf" | grep -E "^net[0-9]+: (.*,)?bridge=${br:-vmbr1}(,|\$)" |
        grep -oE 'hwaddr=[0-9A-Fa-f:]{17}' | head -1 | cut -d= -f2 | tr a-f A-F || true
}
ct_record() { # ct_record VMID: writes the record (install.sh after creating the container, ct_find on an older host)
    local mac
    mac="$(ct_mac "$1")"
    [ -n "$mac" ] || die "container $1 has no card on the agent bridge: it is not the anaNAS container"
    printf 'vmid=%s\nmac=%s\n' "$1" "$mac" > "$ctrec.new" && chmod 0600 "$ctrec.new" && mv -f "$ctrec.new" "$ctrec"
}
ct_find() { # ct_find [VMID]: prints the ID of the anaNAS container, nothing when there is none; exits on a mismatch
    local want="${1-}" id mac rmac
    if [ -s "$ctrec" ]; then
        id="$(sed -n 's/^vmid=\([1-9][0-9]*\)$/\1/p' "$ctrec")" rmac="$(sed -n 's/^mac=\([0-9A-F:]\{17\}\)$/\1/p' "$ctrec")"
        [ -n "$id" ] && [ -n "$rmac" ] || die "$ctrec is damaged (remove it to find the container by its description)"
        [ -z "$want" ] || [ "$want" = "$id" ] || die "container $want is not the anaNAS container ($id in $ctrec): not touched"
        [ -f "/etc/pve/lxc/$id.conf" ] || return 0
        mac="$(ct_mac "$id")"
        [ "$mac" = "$rmac" ] || die "container $id has not the card recorded in $ctrec (${mac:-none} on the agent bridge, recorded $rmac): not touched"
        echo "$id"
        return 0
    fi
    id="$want"
    if [ -z "$id" ]; then
        id="$({ grep -l 'anaNAS interface' /etc/pve/lxc/*.conf 2>/dev/null || true; } | sed 's#.*/##; s#\.conf$##' | sort -n)"
        [ "$(echo "$id" | grep -c .)" -le 1 ] || die "several containers say \"anaNAS interface\" ($(echo $id)): name the anaNAS one with --vmid"
    fi
    [ -n "$id" ] && [ -f "/etc/pve/lxc/$id.conf" ] || return 0
    grep -q 'anaNAS interface' "/etc/pve/lxc/$id.conf" || die "container $id is not the anaNAS container (no \"anaNAS interface\" description): not touched"
    [ ! -d /etc/ananas ] || ct_record "$id"
    echo "$id"
}
# The container: the recorded one (--vmid must name the same), or on an older host the one with the description
# install.sh wrote and a card on the agent bridge. Never another guest.
vmid="$(ct_find "$vmid")"
echo "=== anaNAS on $node: agent $(installed | grep . || echo 'not installed'), container ${vmid:-none}"
echo "    pools and datasets (kept): $(zpool list -H -o name 2>/dev/null | tr '\n' ' ')"

echo "=== 1/4 shares"
if [ "$keep_shares" = 1 ]; then
    echo "    kept (--keep-shares): Samba and NFS go on serving them without anaNAS"
else
    if [ -f /etc/samba/smb.conf ] && head -1 /etc/samba/smb.conf | grep -q '^# Managed by anaNAS'; then
        save /etc/samba/smb.conf
        if [ -s /etc/ananas/backup/smb.conf.orig ]; then
            install -m 0644 /etc/ananas/backup/smb.conf.orig /etc/samba/smb.conf
            echo "    smb.conf: the one found before anaNAS"
        else
            printf '%s\n' '# Written by anaNAS uninstall.sh: no share.' '[global]' '   server role = standalone server' \
                '   map to guest = never' > /etc/samba/smb.conf
            echo "    smb.conf: a minimal one without shares"
        fi
    fi
    for f in /etc/exports.d/ananas.exports /etc/nfs.conf.d/ananas.conf /etc/avahi/services/ananas-smb.service \
        /etc/systemd/system/wsdd2.service.d/ananas.conf /etc/udev/rules.d/69-ananas-spindown.rules; do
        if [ -e "$f" ]; then save "$f"; rm -f "$f"; echo "    removed $f"; fi
    done
    if [ -f /etc/ananas/backup/avahi-hosts ]; then
        save /etc/avahi/hosts
        install -m 0644 /etc/ananas/backup/avahi-hosts /etc/avahi/hosts
    fi
    if [ -d /etc/ananas/backup/nut ]; then
        for f in /etc/ananas/backup/nut/*; do
            [ -f "$f" ] || continue
            save "/etc/nut/${f##*/}"
            cp -a "$f" "/etc/nut/${f##*/}"
        done
        if [ -e /etc/nut/ananas-dummy.dev ]; then save /etc/nut/ananas-dummy.dev; rm -f /etc/nut/ananas-dummy.dev; fi
        echo "    NUT: its files from before anaNAS"
    fi
    systemctl daemon-reload
    udevadm control --reload 2>/dev/null || true
    command -v exportfs >/dev/null && { exportfs -ra 2>/dev/null || true; }
    for u in smbd nfs-server avahi-daemon wsdd2 nut-monitor; do
        systemctl try-reload-or-restart "$u" 2>/dev/null || true
    done
    echo "    the anaNAS shares and exports are no longer served (their data is untouched)"
fi

echo "=== 2/4 container"
if [ -z "$vmid" ] || [ ! -f "/etc/pve/lxc/$vmid.conf" ]; then
    echo "    no anaNAS container"
elif [ "$rm_ct" = 1 ]; then
    if pct status "$vmid" | grep -q running; then
        pct exec "$vmid" -- systemctl stop ananas-api 2>/dev/null || true
        for f in ananas.db secret.key; do
            if pct exec "$vmid" -- test -f "/var/lib/ananas/$f"; then
                pct pull "$vmid" "/var/lib/ananas/$f" "$saved/container-$vmid-$f" && chmod 0600 "$saved/container-$vmid-$f"
            fi
        done
        pct stop "$vmid"
    fi
    pct destroy "$vmid" --purge 1
    if [ -f "$ctrec" ]; then save "$ctrec"; rm -f "$ctrec"; fi
    echo "    container $vmid destroyed (its database and secret key are in $saved)"
    br="$(sed -n 's/^bind_device:[[:space:]]*\([A-Za-z0-9_.-]*\).*/\1/p' /etc/ananas/agent.yaml 2>/dev/null || true)"
    br="${br:-vmbr1}"
    if pvesh get "/nodes/$node/network/$br" --output-format json 2>/dev/null | grep -q 'anaNAS agent channel'; then
        if grep -ls "bridge=$br\([,[:space:]]\|$\)" /etc/pve/lxc/*.conf /etc/pve/qemu-server/*.conf 2>/dev/null | grep -q .; then
            echo "    bridge $br kept: another guest uses it"
        else
            save /etc/network/interfaces
            pvesh delete "/nodes/$node/network/$br"
            pvesh set "/nodes/$node/network"
            echo "    bridge $br removed"
        fi
    fi
else
    pct status "$vmid" | grep -q running && pct stop "$vmid"
    pct set "$vmid" --onboot 0
    echo "    container $vmid stopped, no longer started at boot (kept: --remove-container destroys it)"
fi

echo "=== 3/4 agent"
# The audit log is append-only while the agent runs (chattr +a): cleared, or it could be neither
# rotated, truncated nor deleted once the agent and its logrotate rule are gone.
for f in /var/log/ananas/audit.log*; do
    [ -f "$f" ] && chattr -a "$f" 2>/dev/null || true
done
if [ -n "$(installed)" ]; then
    save /etc/ananas/agent.yaml
    DEBIAN_FRONTEND=noninteractive apt-get remove -y -q ananas-agent >/dev/null
    echo "    package ananas-agent removed"
fi
for u in ananas-agent ananas-net ananas-mdns; do systemctl stop "$u" 2>/dev/null || true; done
systemctl reset-failed 'ananas-*' 2>/dev/null || true
if lsattr /var/log/ananas/audit.log 2>/dev/null | cut -d' ' -f1 | grep -q a; then
    die "the audit log is still append-only"
fi
echo "    audit log: append-only attribute cleared"

echo "=== 4/4 API user and purge"
if [ "$rm_user" = 1 ]; then
    if pveum user list --output-format json 2>/dev/null | grep -q '"userid":"ananas@pve"'; then
        pveum user delete ananas@pve
        echo "    API user ananas@pve and its token removed"
    fi
    for r in anaNAS anaNASGuest; do
        if pveum role list --output-format json 2>/dev/null | grep -q "\"roleid\":\"$r\""; then pveum role delete "$r"; fi
    done
    [ ! -f /etc/ananas/pve-token ] || { rm -f /etc/ananas/pve-token; echo "    token secret deleted"; }
else
    echo "    API user ananas@pve kept (--remove-api-user removes it)"
fi
if [ "$purge" = 1 ]; then
    # The accounts anaNAS made stay on the host and own their files: the highest UID and GID it ever handed out are
    # kept (no names, nothing else), so a new installation never hands one of those numbers out again (invariant 3,
    #). install.sh also starts above every account of the range it finds.
    marks="$(perl -MJSON::PP -0777 -ne 'my $j = eval { decode_json($_) } or exit 1;
        printf "%d %d\n", $j->{high_uid} // 0, $j->{high_gid} // 0' /etc/ananas/accounts.json 2>/dev/null || echo "0 0")"
    save /etc/ananas/accounts.json
    rm -rf /etc/ananas /var/lib/ananas /var/log/ananas /opt/ananas
    install -d -m 0750 /etc/ananas
    printf '{"users":{},"groups":{},"high_uid":%d,"high_gid":%d}\n' $marks > /etc/ananas/accounts.json
    chmod 0600 /etc/ananas/accounts.json
    echo "    purged: /etc/ananas, /var/lib/ananas, /var/log/ananas, /opt/ananas"
    echo "    kept: the highest UID and GID anaNAS handed out ($marks), in /etc/ananas/accounts.json, so they are never reused"
else
    echo "    kept: /etc/ananas (CA, record of the accounts), /var/lib/ananas (configuration backups), /var/log/ananas"
fi
echo "=== anaNAS removed. Data, pools and datasets are as they were; saved files are in $saved"
