#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Prepares a Proxmox VE host for anaNAS through the Proxmox API (pvesh): the least-privilege API user, its
# roles and token, optionally the internal bridge for the agent channel, and the interface LXC.
# Runs on: Proxmox as root. It is idempotent: what already exists is left alone.
#
# Usage: deploy/setup-pve.sh --ip CIDR --gw ADDRESS [options]
#   --ip CIDR|dhcp        LAN address of the LXC, e.g. 192.168.1.50/24, or dhcp              (required)
#   --gw ADDRESS          LAN gateway                                      (required with a CIDR)
#   --vmid ID             container ID                                   (default 120)
#   --hostname NAME       container host name                            (default ananas-ui)
#   --template VOLID      OS template                                    (default: newest debian-13 in "local")
#   --storage ID          storage of the root disk                       (default local-lvm)
#   --disk GB             root disk size                                 (default 8)
#   --cores N             (default 2)        --memory MB    (default 1024)
#   --bridge NAME         LAN bridge                                     (default vmbr0)
#   --agent-bridge NAME   create an internal bridge without physical ports for the agent channel and give
#                         the LXC a second interface on it               (default: none)
#   --agent-host CIDR     host address on that bridge                    (default 10.255.255.1/30)
#   --agent-lxc CIDR      LXC address on that bridge                     (default 10.255.255.2/30)
#   --token-file PATH     where the token secret is written, mode 0600   (default /etc/ananas/pve-token)
#   --no-lxc              only user, roles, token and bridge
#   --dry-run             print what would be done and change nothing
#
# Privileges granted to ananas@pve (verified on Proxmox VE 9.2):
#   role anaNAS       Sys.Audit         on /              node status, disks, SMART, ZFS pools (SMART and the ZFS
#                                                          list are checked by Proxmox on "/", not on the node)
#                     Datastore.Audit   on /              storage list and usage
#   role anaNASGuest  VM.Audit          on /vms/<vmid>     state of the anaNAS container only
# Sys.Modify (disk operations) and VM.Config.Disk (own container) are not granted.
# The user has no password: it can only be used through the token. The secret is never printed.
set -euo pipefail

vmid=120 hostname=ananas-ui template="" storage=local-lvm disk=8 cores=2 memory=1024 bridge=vmbr0
ip="" gw="" agent_bridge="" agent_host=10.255.255.1/30 agent_lxc=10.255.255.2/30
token_file=/etc/ananas/pve-token make_lxc=1 dry=0
user=ananas@pve token=api

usage() { sed -n '2,28p' "$0"; exit 2; }
while [ $# -gt 0 ]; do
    case "$1" in
        --ip) ip="$2"; shift 2 ;;
        --gw) gw="$2"; shift 2 ;;
        --vmid) vmid="$2"; shift 2 ;;
        --hostname) hostname="$2"; shift 2 ;;
        --template) template="$2"; shift 2 ;;
        --storage) storage="$2"; shift 2 ;;
        --disk) disk="$2"; shift 2 ;;
        --cores) cores="$2"; shift 2 ;;
        --memory) memory="$2"; shift 2 ;;
        --bridge) bridge="$2"; shift 2 ;;
        --agent-bridge) agent_bridge="$2"; shift 2 ;;
        --agent-host) agent_host="$2"; shift 2 ;;
        --agent-lxc) agent_lxc="$2"; shift 2 ;;
        --token-file) token_file="$2"; shift 2 ;;
        --no-lxc) make_lxc=0; shift ;;
        --dry-run) dry=1; shift ;;
        *) usage ;;
    esac
done

die() { echo "error: $*" >&2; exit 1; }
cidr_re='^([0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}$'
[ "$(id -u)" = 0 ] || die "run as root on the Proxmox host"
command -v pvesh >/dev/null || die "pvesh not found: this is not a Proxmox VE host"
[[ "$vmid" =~ ^[1-9][0-9]{2,8}$ ]] || die "invalid --vmid"
[[ "$hostname" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || die "invalid --hostname"
[[ "$storage" =~ ^[A-Za-z][A-Za-z0-9_.-]*$ ]] || die "invalid --storage"
[[ "$bridge" =~ ^vmbr[0-9]{1,4}$ ]] || die "invalid --bridge"
[[ "$disk" =~ ^[1-9][0-9]{0,3}$ && "$cores" =~ ^[1-9][0-9]?$ && "$memory" =~ ^[1-9][0-9]{2,5}$ ]] || die "invalid size"
if [ "$make_lxc" = 1 ]; then
    if [ "$ip" != dhcp ]; then
        [[ "$ip" =~ $cidr_re ]] || die "--ip must be dhcp or an IPv4 address with prefix, e.g. 192.168.1.50/24"
        [[ "$gw" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die "--gw must be an IPv4 address"
    fi
fi
if [ -n "$agent_bridge" ]; then
    [[ "$agent_bridge" =~ ^vmbr[0-9]{1,4}$ ]] || die "invalid --agent-bridge"
    [ "$agent_bridge" != "$bridge" ] || die "--agent-bridge must differ from --bridge"
    [[ "$agent_host" =~ $cidr_re && "$agent_lxc" =~ $cidr_re ]] || die "invalid agent channel addresses"
fi

node="$(hostname -s)"
run() { # run a changing command, or only print it
    echo "+ $*"
    [ "$dry" = 1 ] || "$@"
}
exists() { pvesh get "$1" >/dev/null 2>&1; }

echo "== API user, roles and permissions (node $node)"
ensure_role() { # ensure_role NAME PRIVS: create the role or bring its privileges to exactly PRIVS
    if exists "/access/roles/$1"; then
        run pvesh set "/access/roles/$1" --privs "$2"
    else
        run pvesh create /access/roles --roleid "$1" --privs "$2"
    fi
}
ensure_role anaNAS "Sys.Audit Datastore.Audit"
ensure_role anaNASGuest "VM.Audit"
if exists "/access/users/$user"; then
    echo "user $user exists"
else
    run pvesh create /access/users --userid "$user" --comment "anaNAS backend (API token only, no password)"
fi
run pvesh set /access/acl --path / --roles anaNAS --users "$user" --propagate 1
run pvesh set /access/acl --path "/vms/$vmid" --roles anaNASGuest --users "$user" --propagate 0

echo "== API token"
if exists "/access/users/$user/token/$token"; then
    [ -s "$token_file" ] || die "token $user!$token exists but $token_file does not: remove the token \
(pvesh delete /access/users/$user/token/$token) and run again"
    echo "token $user!$token exists, secret kept in $token_file"
elif [ "$dry" = 1 ]; then
    echo "+ pvesh create /access/users/$user/token/$token --privsep 0   (secret written to $token_file)"
else
    old_umask=$(umask)
    umask 077 # for the secret only: a container made later under 077 cannot be unpacked (its rootfs is 0700)
    mkdir -p "$(dirname "$token_file")"
    # privsep 0: the token has exactly the permissions of its user, which has nothing but the roles above.
    pvesh create "/access/users/$user/token/$token" --privsep 0 --comment "ananas-api" --output-format json |
        sed -n 's/.*"value":"\([^"]*\)".*/\1/p' > "$token_file"
    [ -s "$token_file" ] || die "could not read the token secret from the API reply"
    chmod 600 "$token_file"
    umask "$old_umask"
    echo "token $user!$token created, secret written to $token_file"
fi

if [ -n "$agent_bridge" ]; then
    echo "== internal bridge $agent_bridge (agent channel, no physical port)"
    if exists "/nodes/$node/network/$agent_bridge"; then
        echo "bridge $agent_bridge exists"
    else
        run pvesh create "/nodes/$node/network" --iface "$agent_bridge" --type bridge --cidr "$agent_host" \
            --autostart 1 --comments "anaNAS agent channel (internal, no physical port)"
        # Applies the pending network configuration with ifreload: running interfaces are not restarted.
        run pvesh set "/nodes/$node/network"
    fi
fi

if [ "$make_lxc" = 1 ]; then
    echo "== container $vmid ($hostname)"
    if exists "/nodes/$node/lxc/$vmid/config"; then
        echo "container $vmid exists"
    else
        ! exists "/nodes/$node/qemu/$vmid/config" || die "ID $vmid is taken by a VM"
        if [ -z "$template" ]; then
            template="$(pvesh get "/nodes/$node/storage/local/content" --content vztmpl --output-format json |
                tr ',{' '\n\n' | sed -n 's/.*"volid":"\(local:vztmpl\/debian-13-[^"]*_amd64[^"]*\)".*/\1/p' | sort -V | tail -1)"
            [ -n "$template" ] || die "no debian-13 template in storage local: download one or pass --template"
        fi
        if [ "$ip" = dhcp ]; then
            nets=(--net0 "name=eth0,bridge=$bridge,ip=dhcp,type=veth")
        else
            nets=(--net0 "name=eth0,bridge=$bridge,ip=$ip,gw=$gw,type=veth")
        fi
        if [ -n "$agent_bridge" ]; then
            nets+=(--net1 "name=eth1,bridge=$agent_bridge,ip=$agent_lxc,type=veth")
        fi
        run pvesh create "/nodes/$node/lxc" --vmid "$vmid" --hostname "$hostname" --ostemplate "$template" \
            --rootfs "$storage:$disk" --cores "$cores" --memory "$memory" --swap 512 \
            --unprivileged 1 --features nesting=1 --onboot 1 --start 0 "${nets[@]}" \
            --description "anaNAS interface (web application and API). Disposable: rebuilt from the configuration backup."
        # pvesh runs the creation as a task and answers 0 even when the task fails: check its result.
        [ "$dry" = 1 ] || exists "/nodes/$node/lxc/$vmid/config" || die "the container could not be created (see the task log above)"
        run pvesh create "/nodes/$node/lxc/$vmid/status/start"
        [ "$dry" = 1 ] || pct status "$vmid" | grep -q running || die "container $vmid did not start"
    fi
fi
echo "done"
