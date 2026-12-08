#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Calls every Proxmox API endpoint anaNAS uses, plus a few it must NOT be able to use, with the ananas@pve
# token, and prints the HTTP status and the reason Proxmox gives. Read-only: only GET requests.
# Runs on: Proxmox as root (it reads the token file and the cluster CA).
#
# Usage: deploy/check-pve-token.sh [--vmid ID] [--token-file PATH] [--other-vmid ID]
#   --other-vmid   a guest that is not the anaNAS container, to prove it is out of reach
set -euo pipefail

vmid=120 other="" token_file=/etc/ananas/pve-token
while [ $# -gt 0 ]; do
    case "$1" in
        --vmid) vmid="$2"; shift 2 ;;
        --other-vmid) other="$2"; shift 2 ;;
        --token-file) token_file="$2"; shift 2 ;;
        *) sed -n '2,8p' "$0"; exit 2 ;;
    esac
done
[ -s "$token_file" ] || { echo "error: $token_file not found" >&2; exit 1; }
node="$(hostname -s)"
base="https://localhost:8006/api2/json"

# The secret goes to curl through a header file readable only by root, never on a command line.
hdr="$(mktemp)"
trap 'rm -f "$hdr"' EXIT
printf 'Authorization: PVEAPIToken=ananas@pve!api=%s\n' "$(tr -d '[:space:]' < "$token_file")" > "$hdr"

probe() { # probe EXPECTATION PATH
    local line
    line="$(curl -sS -o /dev/null -D - --cacert /etc/pve/pve-root-ca.pem -H @"$hdr" "$base$2" | sed -n 1p | tr -d '\r')"
    printf '%-9s %-50s %s\n' "$1" "$2" "${line#HTTP/* }"
}

echo "expected  endpoint                                           result"
probe allowed "/version"
probe allowed "/access/permissions"
probe allowed "/nodes/$node/status"
probe allowed "/nodes/$node/disks/list"
first_disk="$(lsblk -dno NAME,TYPE | awk '$2 == "disk" {print "/dev/" $1; exit}')"
probe allowed "/nodes/$node/disks/smart?disk=$first_disk"
probe allowed "/nodes/$node/disks/zfs"
probe allowed "/nodes/$node/storage"
probe allowed "/nodes/$node/lxc/$vmid/status/current"
probe allowed "/nodes/$node/lxc/$vmid/config"
[ -z "$other" ] || probe refused "/nodes/$node/lxc/$other/status/current"
probe refused "/nodes/$node/syslog"
probe refused "/nodes/$node/apt/update"
probe refused "/nodes/$node/journal"
# Some endpoints answer 200 to everybody and only filter their content (/nodes/<node>/storage,
# /nodes/<node>/network, /access/users, /nodes/<node>/lxc, /nodes/<node>/qemu): a 200 there proves nothing.
echo
echo "storages visible to the token (needs Datastore.Audit):"
curl -sS --cacert /etc/pve/pve-root-ca.pem -H @"$hdr" "$base/nodes/$node/storage" |
    tr ',{' '\n\n' | sed -n 's/.*"storage":"\([^"]*\)".*/  \1/p'
