#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Installs anaNAS on a Proxmox VE host with nothing prepared: one command, no answer needed.
# On a host where anaNAS is installed already it upgrades it instead (update.sh of the new release).
# Runs on: Proxmox as root, either alone (it downloads the latest signed release) or inside an unpacked
# release bundle (made by deploy/update.sh in dist/release/).
#
# Usage: bash install.sh [options]
#   --release URL|FILE the release file {version, url, notes} to install from
#                      (default https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/release.json)
#   --ip CIDR|dhcp     LAN address of the interface container                         (default dhcp)
#   --gw ADDRESS       LAN gateway, with a CIDR address
#   --vmid ID          container ID                                       (default 120, or the next free one)
#   --storage ID       Proxmox storage of the container's disk     (default local-lvm, local-zfs or the first)
#   --pool NAME        a ZFS pool that already holds NAS data and is anaNAS's (repeat for more)
#   --nas-root DS      a dataset to use as NAS storage in a pool anaNAS does not own, for example rpool/nas
#   --no-storage-check install even when the host has no place for NAS data yet
#
# What it does, each step idempotent (what exists is kept):
#   0. checks where NAS data can live (the agent's storage-check, the same guards as the setup assistant): a free
#      or a used extra disk (wiped later from the interface), or Proxmox installed on ZFS (then rpool/nas is made
#      when there is no extra disk). One disk with Proxmox on LVM is refused with the reason: nothing is changed.
#   1. the Proxmox API user with read-only roles and its token, the internal bridge vmbr1 of the agent channel and
#      the container (setup-pve.sh; the Debian 13 template is downloaded when missing);
#   2. the anaNAS CA and the certificates in /etc/ananas/ca on the host (the CA key never leaves the host);
#   3. the agent package, /etc/ananas/agent.yaml and an empty record of the anaNAS accounts;
#   4. the backend in the container with its client certificate (lxc-api.sh), then the address to open.
# Every bundle is checked before anything in it runs: the downloaded one by its signature, the unpacked one by its
# signed SHA256SUMS (the key below). Upgrades afterwards: this same command, or update.sh --here in a bundle.
set -euo pipefail

all_args=("$@")
ip=dhcp gw="" vmid="" storage="" pools=() roots=() check=1 release=""
while [ $# -gt 0 ]; do
    case "$1" in
        --release) release="$2"; shift 2 ;;
        --ip) ip="$2"; shift 2 ;;
        --gw) gw="$2"; shift 2 ;;
        --vmid) vmid="$2"; shift 2 ;;
        --storage) storage="$2"; shift 2 ;;
        --pool) pools+=("$2"); shift 2 ;;
        --nas-root) roots+=("$2"); shift 2 ;;
        --no-storage-check) check=0; shift ;;
        *) sed -n '2,29p' "$0"; exit 2 ;;
    esac
done
die() { echo "error: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run as root on the Proxmox host"
command -v pveversion >/dev/null || die "this is not a Proxmox VE host"
[ "$(dpkg --print-architecture)" = amd64 ] || die "anaNAS is built for amd64 only"
command -v openssl >/dev/null || die "openssl is needed to check the release"

# The anaNAS release key. The same block is in update.sh; deploy/release-key.pub is its source.
release_key() {
    cat <<'KEY'
-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAwibkRQCaE6jzY7naApbr7hd5tMbgld6v9EYNlkezr+I=
-----END PUBLIC KEY-----
KEY
}
verify_sig() { # verify_sig FILE SIGNATURE: an Ed25519 signature of FILE by the release key
    local k rc=0
    k="$(mktemp)"
    release_key > "$k"
    openssl pkeyutl -verify -pubin -inkey "$k" -rawin -in "$1" -sigfile "$2" >/dev/null 2>&1 || rc=1
    rm -f "$k"
    return "$rc"
}
# verify_bundle DIR: SHA256SUMS signed, every file in DIR listed in it and matching, nothing else in DIR.
verify_bundle() {
    local dir=$1 f b
    [ -f "$dir/SHA256SUMS" ] && [ -f "$dir/SHA256SUMS.sig" ] || { echo "the bundle in $dir is not signed" >&2; return 1; }
    verify_sig "$dir/SHA256SUMS" "$dir/SHA256SUMS.sig" || { echo "the signature of $dir/SHA256SUMS is not the anaNAS release key's" >&2; return 1; }
    ! grep -qvE '^[0-9a-f]{64}  [A-Za-z0-9][A-Za-z0-9._+~-]*$' "$dir/SHA256SUMS" || { echo "SHA256SUMS has a line that is not a plain file" >&2; return 1; }
    (cd "$dir" && sha256sum --quiet --strict -c SHA256SUMS) || { echo "a file of the bundle does not match SHA256SUMS" >&2; return 1; }
    for f in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
        [ -e "$f" ] || [ -L "$f" ] || continue
        b="${f##*/}"
        [ "$b" != SHA256SUMS ] && [ "$b" != SHA256SUMS.sig ] || continue
        if [ -L "$f" ] || [ ! -f "$f" ] || ! awk -v b="$b" '$2 == b {found = 1} END {exit !found}' "$dir/SHA256SUMS"; then
            echo "$f is not part of the signed bundle" >&2
            return 1
        fi
    done
}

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

here_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# ---- Alone (no bundle beside it) or --release: fetch the signed release, check it, run its own install.sh.
if [ -n "$release" ] || [ ! -f "$here_dir/SHA256SUMS" ]; then
    release="${release:-https://github.com/81ondoz/anaNAS-Beta/releases/latest/download/release.json}"
    dl="$(mktemp -d)"
    trap 'rm -rf "$dl"' EXIT
    get() { # get SOURCE TARGET: an http(s) URL, a file:// URL or a local path
        case "$1" in
            https://*|http://*) curl -fsSL --proto '=https,http' --max-filesize 1073741824 -o "$2" "$1" ;;
            file://*) cp -- "${1#file://}" "$2" ;;
            *) cp -- "$1" "$2" ;;
        esac
    }
    echo "=== release file $release"
    get "$release" "$dl/release.json" || die "cannot read the release file $release"
    meta="$(perl -MJSON::PP -0777 -ne 'my $j = eval { decode_json($_) } or exit 1;
        for (qw(version url)) { exit 1 unless defined $j->{$_} && !ref $j->{$_} && $j->{$_} !~ /[\s\x00-\x1f]/ }
        print "$j->{version}\n$j->{url}\n"' "$dl/release.json")" || die "the release file is not {version, url, notes}"
    version="$(echo "$meta" | sed -n 1p)" url="$(echo "$meta" | sed -n 2p)"
    [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "the release file names no version"
    # A bundle named relatively is next to the release file (a mirror, a copy on a USB stick).
    case "$url" in https://*|http://*|file://*|/*) ;; *) url="${release%/*}/$url" ;; esac
    [[ "${url##*/}" =~ ^ananas-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz$ ]] || die "the release file names no anaNAS bundle"
    echo "=== anaNAS $version: ${url##*/}"
    get "$url" "$dl/bundle.tar.gz" || die "cannot download $url"
    get "$url.sig" "$dl/bundle.tar.gz.sig" || die "cannot download $url.sig"
    verify_sig "$dl/bundle.tar.gz" "$dl/bundle.tar.gz.sig" || die "the signature of ${url##*/} is not the anaNAS release key's: nothing installed"
    echo "    signature checked (anaNAS release key)"
    mkdir -m 0700 "$dl/bundle"
    tar -xzf "$dl/bundle.tar.gz" -C "$dl/bundle" --no-same-owner --no-same-permissions
    verify_bundle "$dl/bundle" || die "the bundle of $version is not complete: nothing installed"
    # release.json is not signed: the signed bundle must be the version it names, so a mirror cannot
    # serve an older signed bundle as the new release.
    [ "${url##*/}" = "ananas-$version.tar.gz" ] || die "the release file names version $version but the bundle ${url##*/}"
    inside="$(cd "$dl/bundle" && ls ananas-api_*_amd64.tar.gz 2>/dev/null | sed 's/^ananas-api_\(.*\)_amd64\.tar\.gz$/\1/')"
    [ "$inside" = "$version" ] || die "the signed bundle holds backend ${inside:-none}, not the version $version the release file names: nothing installed"
    rest=() skip=0
    for a in "${all_args[@]}"; do
        if [ "$skip" = 1 ]; then skip=0; elif [ "$a" = --release ]; then skip=1; else rest+=("$a"); fi
    done
    set +e
    ANANAS_BUNDLE_COPY="$dl/bundle" bash "$dl/bundle/install.sh" "${rest[@]}"
    rc=$?
    exit "$rc"
fi
# An unpacked bundle is copied into a directory only root can reach, checked there, and run from the copy
#): a file swapped in the original directory after the check is never used. update.sh trusts the copy.
if [ "${ANANAS_BUNDLE_COPY:-}" != "$here_dir" ]; then
    copy="$(mktemp -d)"
    chmod 0700 "$copy"
    cp -RP --preserve=mode -- "$here_dir/." "$copy/"
    verify_bundle "$copy" || { rm -rf "$copy"; die "refusing to install from $here_dir"; }
    set +e
    ANANAS_BUNDLE_COPY="$copy" bash "$copy/install.sh" "${all_args[@]}"
    rc=$?
    rm -rf "$copy"
    exit "$rc"
fi
export ANANAS_BUNDLE_COPY
verify_bundle "$here_dir" || die "refusing to install from $here_dir"

# ---- Installed already: this is an upgrade, done by the update.sh of this bundle (agent, certificates, backend).
# installed: the version of the installed agent package (one removed by uninstall.sh keeps a record: none).
installed() { { dpkg-query -W -f '${db:Status-Abbrev} ${Version}' ananas-agent 2>/dev/null || true; } | awk '$1 == "ii" {print $2}'; }
if [ -f /etc/ananas/agent.yaml ] && [ -n "$(installed)" ]; then
    ct="$(ct_find "$vmid")"
    if [ -n "$ct" ]; then
        echo "=== anaNAS is installed here (agent $(installed), container $ct): upgrading"
        exec bash "$here_dir/update.sh" --here --vmid "$ct"
    fi
fi
for p in "${pools[@]}"; do [[ "$p" =~ ^[A-Za-z][A-Za-z0-9_.:-]{0,254}$ ]] || die "invalid pool name: $p"; done
for r in "${roots[@]}"; do [[ "$r" =~ ^[A-Za-z][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)+$ ]] || die "invalid dataset: $r"; done
[ "$ip" = dhcp ] || [ -n "$gw" ] || die "--gw is required with a static --ip"
bundle="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$bundle"
agent_host=10.255.255.1 agent_bridge=vmbr1
work="$(mktemp -d)" && trap 'rm -rf "$work"' EXIT
last() { [ $# -eq 0 ] || printf '%s\n' "$@" | sort -V | tail -1; }
shopt -s nullglob
fresh=0
[ -f /etc/ananas/agent.yaml ] || fresh=1

echo "=== 0/4 where NAS data can live"
stage="$(last ananas-agent_*_amd64.stage.tar.gz)"
[ -n "$stage" ] || die "no agent stage in $bundle"
tar -xzf "$stage" -C "$work"
probe="$(printf '%s\n' "$work"/*/opt/ananas/bin/ananas-agent | head -1)"
[ -f "$probe" ] || die "the agent binary is missing from $stage"
chmod 0755 "$probe" # the stage keeps its modes for pack-deb.sh
set +e
facts="$("$probe" storage-check)"
code=$?
set -e
echo "$facts" | sed 's/^/    /'
fact() { echo "$facts" | sed -n "s/^$1=//p"; }
# (A host that kept /etc/ananas/agent.yaml, after uninstall.sh, names its NAS storage there already.)
if [ "$code" = 3 ] && [ "$check" = 1 ] && [ "$fresh" = 1 ] && [ "${#pools[@]}" -eq 0 ] && [ "${#roots[@]}" -eq 0 ]; then
    cat >&2 <<'MSG'
anaNAS cannot be installed here: there is no place for NAS data.
This host has one disk, and Proxmox VE is installed on it with LVM, so all of its space belongs to Proxmox.
anaNAS never shares the system disk. Do one of these, then run install.sh again:
  - add a disk (or two, for a mirror) to this machine: the setup assistant makes a pool on it;
  - or reinstall Proxmox VE choosing ZFS as the file system: anaNAS then keeps its data in rpool/nas,
    a dataset beside the system that the guests and the system cannot reach.
Nothing was changed on this host.
MSG
    exit 3
fi
[ "$code" = 0 ] || [ "$code" = 3 ] || die "storage check failed"
if [ "$fresh" = 1 ] && [ "${#pools[@]}" -eq 0 ] && [ "${#roots[@]}" -eq 0 ] && [ "$(fact root_fs)" = zfs ] &&
    [ "$(fact free_disks)" = 0 ] && [ "$(fact wipeable_disks)" = 0 ]; then
    rootpool="$(fact root_dataset)" && rootpool="${rootpool%%/*}"
    roots+=("$rootpool/nas")
    echo "    one disk with Proxmox on ZFS: NAS data goes to $rootpool/nas"
fi
for r in "${roots[@]}"; do
    if ! zfs list -H -o name "$r" >/dev/null 2>&1; then
        echo "+ zfs create $r"
        zfs create -o setuid=off -o devices=off -o xattr=sa -o acltype=posixacl -o compression=lz4 "$r"
    fi
done

echo "=== 1/4 Proxmox API user, token, bridge and container"
if ! pveam list local 2>/dev/null | grep -q 'debian-13-standard_.*_amd64'; then
    pveam update >/dev/null
    tpl="$(pveam available --section system | awk '{print $2}' | grep '^debian-13-standard_.*_amd64' | sort -V | tail -1)"
    [ -n "$tpl" ] || die "no debian-13 template available from pveam"
    pveam download local "$tpl"
fi
[ -n "$vmid" ] || vmid="$(ct_find)" # a container kept by uninstall.sh (recorded, or with its description)
if [ -z "$vmid" ]; then
    vmid=120
    if pvesh get "/nodes/$(hostname -s)/lxc/120/config" >/dev/null 2>&1; then
        grep -q 'anaNAS interface' "/etc/pve/lxc/120.conf" 2>/dev/null || vmid="$(pvesh get /cluster/nextid)"
    elif pvesh get "/nodes/$(hostname -s)/qemu/120/config" >/dev/null 2>&1; then
        vmid="$(pvesh get /cluster/nextid)"
    fi
fi
if [ -z "$storage" ]; then
    avail="$(pvesm status --content rootdir 2>/dev/null | awk 'NR > 1 && $3 == "active" {print $1}')"
    for s in local-lvm local-zfs $avail; do
        if echo "$avail" | grep -qx "$s"; then storage="$s"; break; fi
    done
    [ -n "$storage" ] || die "no active Proxmox storage can hold a container disk: pass --storage"
fi
net=(--ip "$ip")
[ -z "$gw" ] || net+=(--gw "$gw")
bash setup-pve.sh "${net[@]}" --vmid "$vmid" --storage "$storage" --agent-bridge "$agent_bridge" --agent-host "$agent_host/30"
# The container is known by its ID and its card on the agent bridge from now on, not by its description.
install -d -m 0750 /etc/ananas
[ -s "$ctrec" ] || ct_record "$vmid"
[ "$(ct_find "$vmid")" = "$vmid" ] || die "container $vmid is not the one recorded in $ctrec"

echo "=== 2/4 certificates (CA on this host)"
ca=/etc/ananas/ca
install -d -m 0700 "$ca"
[ -s "$ca/agent.crt" ] || bash gen-certs.sh -o "$ca" -s "IP:$agent_host"
chmod 0600 "$ca"/*.key
install -d -m 0700 /etc/ananas/tls
install -m 0644 "$ca/ca.crt" "$ca/agent.crt" /etc/ananas/tls/
install -m 0600 "$ca/agent.key" /etc/ananas/tls/

echo "=== 3/4 agent"
if [ "$fresh" = 1 ]; then
    list() { # list KEY VALUES...: a YAML list, or [] when empty
        local key="$1"; shift
        if [ $# -eq 0 ]; then echo "$key: []"; else echo "$key:"; for v in "$@"; do echo "  - $v"; done; fi
    }
    {
        echo "# Written by install.sh. Reference: /usr/share/doc/ananas-agent/agent.example.yaml"
        echo "listen: \"$agent_host:8443\""
        echo "bind_device: $agent_bridge"
        echo "tls:"
        echo "  ca_file: /etc/ananas/tls/ca.crt"
        echo "  cert_file: /etc/ananas/tls/agent.crt"
        echo "  key_file: /etc/ananas/tls/agent.key"
        echo "  allowed_clients:"
        echo "    - ananas-api"
        list nas_pools "${pools[@]}"
        list nas_roots "${roots[@]}"
        echo "audit_log: /var/log/ananas/audit.log"
    } > /etc/ananas/agent.yaml.new
    chmod 0640 /etc/ananas/agent.yaml.new
    mv /etc/ananas/agent.yaml.new /etc/ananas/agent.yaml
    # A new host: anaNAS made no account yet, so the agent takes in none of the ones made by hand. The
    # high marks start above every UID and GID of the range the backend hands out (2000 to 59999), so accounts left
    # by an earlier installation removed with --purge never get their numbers handed out again (invariant 3,
    #). A system account above that range (Proxmox VE has one at 64045) is not counted: a mark past the
    # range would leave the backend with no number to give.
    if [ ! -f /etc/ananas/accounts.json ]; then
        high() { getent "$1" | awk -F: '$3 >= 2000 && $3 <= 59999 && $3 > m {m = $3} END {print m + 0}'; }
        printf '{"users":{},"groups":{},"high_uid":%s,"high_gid":%s}\n' "$(high passwd)" "$(high group)" > /etc/ananas/accounts.json
        chmod 0600 /etc/ananas/accounts.json
    fi
fi
# The package needs Samba, NFS and friends from Debian. A new Proxmox VE has the enterprise sources, which answer
# 401 without a subscription: apt then fails for those only, and the Debian ones still load.
apt-get update -q >/dev/null 2>&1 || echo "    note: some package sources could not be read (the Proxmox enterprise ones need a subscription)"
# The NAS engine (Debian packages, none of them a Proxmox dependency): the agent package only suggests them, so a
# host can be given a part of it by hand; a fresh installation gets all of it.
echo "+ apt-get install samba nfs-kernel-server wsdd2 avahi-daemon smartmontools"
DEBIAN_FRONTEND=noninteractive apt-get install -y -q samba nfs-kernel-server wsdd2 avahi-daemon smartmontools >/dev/null ||
    die "the NAS packages could not be installed (check the Debian package sources of this host)"
# update.sh installs the package (and packs it from the stage); the backend comes next.
bash update.sh --here --agent

echo "=== 4/4 backend in container $vmid"
# A container kept by uninstall.sh is stopped and off at boot: a new installation brings it back.
if ! pct status "$vmid" | grep -q running; then pct set "$vmid" --onboot 1 && pct start "$vmid"; fi
for _ in $(seq 1 30); do pct exec "$vmid" -- true 2>/dev/null && break; sleep 2; done
pve_addr="$(ip -4 -o addr show dev vmbr0 | awk '{print $4}' | cut -d/ -f1 | head -1)"
[ -n "$pve_addr" ] || die "no IPv4 address on vmbr0"
api="$(last ananas-api_*_amd64.tar.gz)"
[ -n "$api" ] || die "no backend bundle in $bundle"
mkdir "$work/api" && tar -xzf "$api" -C "$work/api"
bash "$work/api/lxc-api.sh" --vmid "$vmid" --pve-url "https://$pve_addr:8006" \
    --agent-url "https://$agent_host:8443" --certs "$ca"
pct exec "$vmid" -- runuser -u ananas -- /opt/ananas/bin/ananas-api check
addr=""
for _ in $(seq 1 30); do
    addr="$(pct exec "$vmid" -- ip -4 -o addr show dev eth0 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -1)"
    [ -z "$addr" ] || break
    sleep 2
done
echo "=== anaNAS installed"
echo "Open https://${addr:-<the address of container $vmid>} and follow the first run."
if pct exec "$vmid" -- test -f /var/lib/ananas/setup-token; then
    echo "The first run asks for the setup token: pct exec $vmid -- cat /var/lib/ananas/setup-token"
fi
