#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# anaNAS Beta: the one-line installer for Proxmox VE, with menus, in the style of the community helper scripts.
# Runs on: Proxmox as root (the Shell of the node in the Proxmox web interface is enough):
#
#   bash -c "$(curl -fsSL https://raw.githubusercontent.com/81ondoz/anaNAS-Beta/main/ananas.sh)"
#
# On a host without anaNAS it installs it (default settings, or advanced ones: container ID, address, storage, NAS
# data); on a host with anaNAS it offers upgrade or removal. The real work is done by install.sh and uninstall.sh
# of the signed release: install.sh checks the release signature before it unpacks or runs anything.
# Without a terminal (or with ANANAS_YES=1) it installs or upgrades with the default settings and asks nothing.
# Environment: ANANAS_REPO (default 81ondoz/anaNAS-Beta) the GitHub repository of the releases.
set -euo pipefail

repo="${ANANAS_REPO:-81ondoz/anaNAS-Beta}"
base="https://github.com/$repo/releases/latest/download"
title="anaNAS Beta"

if [ -t 1 ]; then
    RD=$'\033[01;31m' GN=$'\033[1;92m' YW=$'\033[33m' BL=$'\033[36m' BD=$'\033[1m' CL=$'\033[m'
else
    RD="" GN="" YW="" BL="" BD="" CL=""
fi
msg() { echo -e " ${BL}➜${CL} $*"; }
ok() { echo -e " ${GN}✔${CL} $*"; }
warn() { echo -e " ${YW}!${CL} $*"; }
die() { echo -e " ${RD}✖ $*${CL}" >&2; exit 1; }

header() {
    clear 2>/dev/null || true
    cat <<'BANNER'
    __  ___          _   _____   _____
   /  |/  /___  _  _/ | / /   | / ___/
  / /|_/ / __ \| |/_/  |/ / /| | \__ \
 / /  / / /_/ />  </ /|  / ___ |___/ /
/_/  /_/\____/_/|_/_/ |_/_/  |_/____/   Beta
BANNER
    echo -e "  ${BD}A NAS for Proxmox VE${CL} — ZFS, SMB/NFS/Time Machine, a web file manager, cloud synchronisation, ransomware protection"
    echo -e "  ${YW}Beta software: keep another copy of any data you trust to it.${CL}"
    echo
}

# ---- checks
header
[ "$(id -u)" = 0 ] || die "run it as root on the Proxmox host (Proxmox web interface → node → Shell)"
command -v pveversion >/dev/null || die "this is not a Proxmox VE host"
pve="$(pveversion | sed -n 's#^pve-manager/\([0-9]*\)\..*#\1#p')"
[ "${pve:-0}" -ge 9 ] || die "anaNAS needs Proxmox VE 9 or later (this host: $(pveversion | cut -d' ' -f1))"
[ "$(dpkg --print-architecture)" = amd64 ] || die "anaNAS is built for amd64 only"
for c in curl openssl perl; do command -v "$c" >/dev/null || die "$c is missing (apt install $c)"; done
ok "Proxmox VE $(pveversion | sed -n 's#^pve-manager/\([^ ]*\).*#\1#p'), amd64, root"

interactive=1
if [ "${ANANAS_YES:-0}" = 1 ] || [ ! -t 0 ] || ! command -v whiptail >/dev/null; then interactive=0; fi
# whiptail wrappers: the answer goes to stdout, Cancel ends the script.
wt() { whiptail --backtitle "$title — Proxmox VE" --title "$title" "$@" 3>&1 1>&2 2>&3; }
ask() { wt --inputbox "$1" 10 72 "$2" || { warn "cancelled: nothing was changed"; exit 0; }; }
yesno() { whiptail --backtitle "$title — Proxmox VE" --title "$title" --yesno "$1" "${2:-12}" 72; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fetch() { # fetch NAME: a file of the latest release into $work
    curl -fsSL --proto '=https' --max-filesize 1073741824 -o "$work/$1" "$base/$1" ||
        die "cannot download $base/$1 (no Internet access, or no release published yet)"
}
latest="$(curl -fsSL --proto '=https' "$base/release.json" 2>/dev/null | sed -n 's/.*"version":"\([0-9.]*\)".*/\1/p' || true)"
[ -n "$latest" ] || die "cannot read the latest release of $repo ($base/release.json)"
installed="$({ dpkg-query -W -f '${db:Status-Abbrev} ${Version}' ananas-agent 2>/dev/null || true; } | awk '$1 == "ii" {print $2}')"

# ---- anaNAS already here: upgrade or remove
if [ -n "$installed" ] && [ -f /etc/ananas/agent.yaml ]; then
    ok "anaNAS is installed (agent $installed); the latest release is $latest"
    action=upgrade
    if [ "$interactive" = 1 ]; then
        action="$(wt --menu "anaNAS is installed here (agent $installed).\nLatest release: $latest.\n\nWhat do you want to do?" 16 72 3 \
            upgrade "Upgrade to the latest release (data and settings kept)" \
            uninstall "Remove anaNAS (pools, datasets and files are never touched)" \
            exit "Leave everything as it is")" || exit 0
    fi
    case "$action" in
        upgrade)
            msg "upgrading to $latest (the previous version is saved in /root/ananas-backup/)"
            fetch install.sh
            exec bash "$work/install.sh" --release "$base/release.json"
            ;;
        uninstall)
            opts=()
            picked="$(wt --separate-output --checklist "Remove anaNAS. Pools, datasets, files and the NAS accounts that own them are never touched.\n\nAlso:" 18 76 4 \
                keep-shares "Keep serving the shares without anaNAS" OFF \
                remove-container "Destroy the interface container (database saved first)" OFF \
                remove-api-user "Remove the Proxmox API user ananas@pve and its roles" OFF \
                purge "Delete /etc/ananas, the configuration backups, the audit trail" OFF)" || exit 0
            for p in $picked; do
                case "$p" in purge) opts+=(--purge --yes) ;; *) opts+=("--$p") ;; esac
            done
            yesno "Remove anaNAS now?\n\nOptions: ${opts[*]:-none}" 12 || { warn "cancelled: nothing was changed"; exit 0; }
            fetch uninstall.sh
            exec bash "$work/uninstall.sh" "${opts[@]}"
            ;;
        *) exit 0 ;;
    esac
fi

# ---- a new installation
args=()
if [ "$interactive" = 1 ]; then
    yesno "This installs anaNAS $latest (beta) on this Proxmox host:\n\n • the NAS engine on the host (ZFS, Samba, NFS, the anaNAS agent)\n • a small Debian container for the web interface\n • a read-only Proxmox API user ananas@pve\n\nNo disk is wiped by the installer. Continue?" 16 ||
        { warn "cancelled: nothing was changed"; exit 0; }
    mode="$(wt --menu "Settings" 12 72 2 \
        default "Default settings (DHCP, next free ID, storage chosen by itself)" \
        advanced "Advanced settings")" || exit 0
    if [ "$mode" = advanced ]; then
        next="$(pvesh get /cluster/nextid 2>/dev/null || echo 120)"
        vmid="$(ask "Container ID of the anaNAS interface:" "$next")"
        [[ "$vmid" =~ ^[1-9][0-9]{2,8}$ ]] || die "invalid container ID: $vmid"
        [ ! -e "/etc/pve/lxc/$vmid.conf" ] && [ ! -e "/etc/pve/qemu-server/$vmid.conf" ] || die "ID $vmid is already used by another guest"
        args+=(--vmid "$vmid")
        net="$(wt --menu "Address of the interface container" 12 72 2 dhcp "DHCP (from your router)" static "Static address")" || exit 0
        if [ "$net" = static ]; then
            cidr="$(ask "Static address with prefix (example 192.168.1.50/24):" "")"
            gw="$(ask "Gateway (example 192.168.1.1):" "")"
            [[ "$cidr" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$ ]] || die "invalid address: $cidr"
            [[ "$gw" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || die "invalid gateway: $gw"
            args+=(--ip "$cidr" --gw "$gw")
        fi
        stores=()
        while read -r id type _; do stores+=("$id" "$type"); done < <(pvesm status -content rootdir 2>/dev/null | awk 'NR > 1 && $3 == "active" {print $1, $2}')
        if [ "${#stores[@]}" -gt 2 ]; then
            st="$(wt --menu "Proxmox storage of the container disk (8 GB)" 16 72 6 "${stores[@]}")" || exit 0
            args+=(--storage "$st")
        fi
        data="$(wt --menu "Where NAS data lives" 15 76 3 \
            auto "Decide later in the setup assistant (extra disk, or rpool/nas)" \
            pool "An existing ZFS pool that already holds NAS data" \
            dataset "A dataset in a pool anaNAS does not own (e.g. rpool/nas)")" || exit 0
        case "$data" in
            pool) args+=(--pool "$(ask "Name of the existing ZFS pool:" "")") ;;
            dataset) args+=(--nas-root "$(ask "Dataset for NAS data:" "rpool/nas")") ;;
        esac
    fi
    yesno "Ready to install anaNAS $latest.\n\nOptions: ${args[*]:-default settings}\n\nInstall now?" 12 ||
        { warn "cancelled: nothing was changed"; exit 0; }
fi

msg "downloading the installer of anaNAS $latest"
fetch install.sh
msg "installing (a few minutes: Debian packages, the container template, the agent, the backend)"
bash "$work/install.sh" --release "$base/release.json" "${args[@]}"
echo
ok "${BD}anaNAS Beta is installed.${CL} Open the address printed above in a browser and follow the first run."
echo -e "   Guide: ${BL}https://github.com/$repo/blob/main/docs/INSTALL.md${CL}"
echo -e "   Problems: ${BL}https://github.com/$repo/issues${CL} (attach System → Support → support bundle)"
