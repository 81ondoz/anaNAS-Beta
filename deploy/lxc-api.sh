#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Installs or upgrades ananas-api inside the interface LXC, from the bundle made by deploy/build-api.sh.
# Runs on: Proxmox as root, from the directory where the bundle was unpacked. Internal part of the release:
# install.sh and update.sh run it, it is not a command of its own (it replaced lxc-install-api.sh).
#
# Usage: lxc-api.sh [--pve-url URL] [options]
#   --pve-url URL       Proxmox API as the LXC reaches it, on an address listed in the API certificate,
#                       needed only on the first install (an existing api.yaml is kept),
#                       e.g. https://192.168.1.10:8006
#   --vmid ID           container                                   (default 120)
#   --agent-url URL     agent address; omit to configure the backend without the agent
#   --certs DIR         directory with ca.crt, ananas-api.crt, ananas-api.key from deploy/gen-certs.sh
#                       (required with --agent-url; alone, it replaces the certificates of an installed backend)
#   --token-file PATH   token secret written by deploy/setup-pve.sh    (default /etc/ananas/pve-token)
#
# An existing /etc/ananas/api.yaml in the container is kept. Secrets are copied, never printed.
set -euo pipefail

vmid=120 pve_url="" agent_url="" certs="" token_file=/etc/ananas/pve-token
usage() { sed -n '2,15p' "$0"; exit 2; }
while [ $# -gt 0 ]; do
    case "$1" in
        --vmid) vmid="$2"; shift 2 ;;
        --pve-url) pve_url="$2"; shift 2 ;;
        --agent-url) agent_url="$2"; shift 2 ;;
        --certs) certs="$2"; shift 2 ;;
        --token-file) token_file="$2"; shift 2 ;;
        *) usage ;;
    esac
done
die() { echo "error: $*" >&2; exit 1; }
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
url_re='^https://[A-Za-z0-9.-]+:[0-9]{1,5}$'
[ "$(id -u)" = 0 ] || die "run as root on the Proxmox host"
[[ "$vmid" =~ ^[1-9][0-9]{2,8}$ ]] || die "invalid --vmid"
[ -z "$pve_url" ] || [[ "$pve_url" =~ $url_re ]] || die "--pve-url must look like https://host:8006"
[ -z "$agent_url" ] || [[ "$agent_url" =~ $url_re ]] || die "--agent-url must look like https://host:8443"
[ -x "$here/ananas-api" ] || [ -f "$here/ananas-api" ] || die "ananas-api not found next to this script"
[ -s "$token_file" ] || die "$token_file not found: run deploy/setup-pve.sh first"
[ -z "$agent_url" ] || [ -n "$certs" ] || die "--agent-url needs --certs"
if [ -n "$certs" ]; then
    for f in ca.crt ananas-api.crt ananas-api.key; do
        [ -s "$certs/$f" ] || die "$certs/$f not found"
    done
fi
pct status "$vmid" | grep -q running || die "container $vmid is not running"

ct() { pct exec "$vmid" -- "$@"; }
node="$(hostname -s)"

echo "== service account and directories"
ct sh -c 'id ananas >/dev/null 2>&1 || useradd --system --home-dir /var/lib/ananas --shell /usr/sbin/nologin ananas'
ct install -d -m 0755 /opt/ananas /opt/ananas/bin
ct install -d -m 0750 -o root -g ananas /etc/ananas /etc/ananas/tls

echo "== binary, unit, certificates and token"
ct sh -c 'systemctl stop ananas-api 2>/dev/null || true'
pct push "$vmid" "$here/ananas-api" /opt/ananas/bin/ananas-api --perms 0755
pct push "$vmid" "$here/ananas-api.service" /etc/systemd/system/ananas-api.service --perms 0644
pct push "$vmid" /etc/pve/pve-root-ca.pem /etc/ananas/tls/pve-root-ca.pem --perms 0644
pct push "$vmid" "$token_file" /etc/ananas/pve-token --perms 0640 --user root --group ananas
if [ -n "$certs" ]; then # update.sh passes them alone after renewing them
    pct push "$vmid" "$certs/ca.crt" /etc/ananas/tls/ca.crt --perms 0644
    pct push "$vmid" "$certs/ananas-api.crt" /etc/ananas/tls/ananas-api.crt --perms 0644
    pct push "$vmid" "$certs/ananas-api.key" /etc/ananas/tls/ananas-api.key --perms 0640 --user root --group ananas
fi

if ct test -f /etc/ananas/api.yaml; then
    echo "== /etc/ananas/api.yaml exists: kept"
else
    [ -n "$pve_url" ] || die "first install: --pve-url is required"
    echo "== /etc/ananas/api.yaml"
    tmp="$(mktemp)"
    trap 'rm -f "$tmp"' EXIT
    {
        echo '# Written by deploy/lxc-api.sh. Reference: api.example.yaml in the repository.'
        echo 'listen: "0.0.0.0:443"'
        echo 'data_dir: /var/lib/ananas'
        if [ -n "$agent_url" ]; then
            echo 'agent:'
            echo "  url: \"$agent_url\""
            echo '  ca_file: /etc/ananas/tls/ca.crt'
            echo '  cert_file: /etc/ananas/tls/ananas-api.crt'
            echo '  key_file: /etc/ananas/tls/ananas-api.key'
        fi
        echo 'proxmox:'
        echo "  url: \"$pve_url\""
        echo "  node: $node"
        echo '  token_id: "ananas@pve!api"'
        echo '  token_file: /etc/ananas/pve-token'
        echo '  ca_file: /etc/ananas/tls/pve-root-ca.pem'
        echo "  vmid: $vmid"
    } > "$tmp"
    pct push "$vmid" "$tmp" /etc/ananas/api.yaml --perms 0640 --user root --group ananas
fi

echo "== start"
ct systemctl daemon-reload
ct systemctl enable --now ananas-api
sleep 2
ct systemctl is-active ananas-api || { ct journalctl -u ananas-api -n 30 --no-pager; die "ananas-api did not start"; }
ct /opt/ananas/bin/ananas-api version
if ct test -f /var/lib/ananas/setup-token; then
    echo "first run pending: read the setup token with"
    echo "  pct exec $vmid -- cat /var/lib/ananas/setup-token"
fi
