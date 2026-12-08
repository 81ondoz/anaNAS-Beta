#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Upgrades anaNAS: the agent package on the Proxmox host first, then the certificates when they are about to expire,
# then the backend in the interface container.
#
# Two ways to run it:
#   From the development machine (Windows Git Bash, macOS, Linux), in the repository:
#       deploy/update.sh [--agent|--api] [--vmid ID] [--renew-certs]
#     builds what is asked (default both), puts the signed release bundle in dist/release/, copies it to the host
#     (ssh alias PVE_SSH, default "proxmox") and runs this same script there with --here.
#       deploy/update.sh --bundle-only   builds both into dist/release/, signs them and makes the publishable
#                                        release in dist/publish/ (release.json, the bundle and its signature,
#                                        install.sh), then stops
#   On Proxmox as root, inside an unpacked release bundle (install.sh runs it so on an installed host):
#       bash update.sh --here [--agent|--api] [--vmid ID] [--renew-certs] [--allow-downgrade]
#
# On the host the bundle is checked first: SHA256SUMS signed by the anaNAS release key below, every file listed
# and matching, nothing else in the directory. Then:
#   1. certificates (when both parts are updated): the agent and backend certificates are issued again from the
#      CA in /etc/ananas/ca when one expires within 90 days (the CA itself within a year), or with --renew-certs;
#   2. agent: the package installed (never an older one without --allow-downgrade), ananas-agent selftest;
#   3. backend: installed into the container (never an older one without --allow-downgrade), ananas-api check.
# Before replacing anything it saves the previous agent binary and configuration, the certificates, the backend
# binary and database under /root/ananas-backup/ (the newest five of each kind are kept); if a check fails
# afterwards, it puts them back.
# Environment (PC side): SKIP_WEB=1 reuses the last frontend build; RELEASE_BASE is where the bundle will be
# published (default the GitHub release of the version); RELEASE_NOTES the notes of release.json.
set -euo pipefail

here=0 do_agent=1 do_api=1 vmid="" bundle_only=0 renew=0 downgrade=0
args=() all_args=("$@")
while [ $# -gt 0 ]; do
    case "$1" in
        --here) here=1; shift ;;
        --bundle-only) bundle_only=1; shift ;;
        --agent) do_api=0; args+=("$1"); shift ;;
        --api) do_agent=0; args+=("$1"); shift ;;
        --vmid) vmid="$2"; args+=("$1" "$2"); shift 2 ;;
        --renew-certs) renew=1; args+=("$1"); shift ;;
        --allow-downgrade) downgrade=1; args+=("$1"); shift ;;
        *) sed -n '2,26p' "$0"; exit 2 ;;
    esac
done
[ "$do_agent" = 1 ] || [ "$do_api" = 1 ] || { echo "--agent and --api together: give neither" >&2; exit 2; }
die() { echo "error: $*" >&2; exit 1; }
[ -z "$vmid" ] || [[ "$vmid" =~ ^[1-9][0-9]{2,8}$ ]] || die "invalid --vmid"

# The anaNAS release key. The same block is in install.sh; deploy/release-key.pub is its source.
release_key() {
    cat <<'KEY'
-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAwibkRQCaE6jzY7naApbr7hd5tMbgld6v9EYNlkezr+I=
-----END PUBLIC KEY-----
KEY
}
# verify_bundle DIR: SHA256SUMS is signed by the release key, every file in DIR is listed in it and matches, and
# DIR holds nothing else (no link, no directory, no file of someone else's to be picked by a name pattern).
verify_bundle() {
    local dir=$1 k f b rc=0
    [ -f "$dir/SHA256SUMS" ] && [ -f "$dir/SHA256SUMS.sig" ] || { echo "the bundle in $dir is not signed" >&2; return 1; }
    k="$(mktemp)"
    release_key > "$k"
    openssl pkeyutl -verify -pubin -inkey "$k" -rawin -in "$dir/SHA256SUMS" -sigfile "$dir/SHA256SUMS.sig" >/dev/null 2>&1 || rc=1
    rm -f "$k"
    [ "$rc" = 0 ] || { echo "the signature of $dir/SHA256SUMS is not the anaNAS release key's" >&2; return 1; }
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

if [ "$here" = 0 ]; then
    root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
    cd "$root"
    pve_ssh="${PVE_SSH:-proxmox}"
    key=dist/release-key/release.key
    # The signing key stays on the development machine (dist/ is never committed nor copied to the build VM).
    [ -f "$key" ] || die "no release key in $key (openssl genpkey -algorithm ED25519 -out $key, then
    openssl pkey -in $key -pubout -out deploy/release-key.pub and put it in the key block of update.sh and install.sh)"
    openssl pkey -in "$key" -pubout 2>/dev/null | tr -d "\r" | cmp -s - deploy/release-key.pub || die "$key is not the key of deploy/release-key.pub"
    for s in deploy/update.sh deploy/install.sh; do
        sed -n '/^-----BEGIN PUBLIC KEY-----$/,/^-----END PUBLIC KEY-----$/p' "$s" | cmp -s - deploy/release-key.pub ||
            die "the release key in $s is not deploy/release-key.pub"
    done
    rm -rf dist/release && mkdir -p dist/release
    agent_v="$(tr -d '[:space:]' < deploy/agent/VERSION)" api_v="$(tr -d '[:space:]' < deploy/api/VERSION)"
    if [ "$do_agent" = 1 ]; then
        bash deploy/build-agent.sh
        cp "dist/ananas-agent_${agent_v}_amd64.stage.tar.gz" dist/release/
    fi
    if [ "$do_api" = 1 ]; then
        bash deploy/build-api.sh
        cp "dist/ananas-api_${api_v}_amd64.tar.gz" dist/release/
    fi
    cp deploy/update.sh deploy/install.sh deploy/uninstall.sh deploy/setup-pve.sh deploy/gen-certs.sh dist/release/
    (cd dist/release && sha256sum -- * | sed 's/ [*]/  /' > ../SHA256SUMS && mv ../SHA256SUMS . &&
        openssl pkeyutl -sign -inkey "../../$key" -rawin -in SHA256SUMS -out SHA256SUMS.sig)
    verify_bundle dist/release || die "the bundle just signed does not verify"
    echo "== signed bundle in dist/release/ (agent ${agent_v}, backend ${api_v})"
    if [ "$bundle_only" = 1 ]; then
        # The publishable release: what goes to the release page of version $api_v.
        base="${RELEASE_BASE:-https://github.com/81ondoz/anaNAS-Beta/releases/download/v$api_v}"
        name="ananas-$api_v.tar.gz"
        rm -rf dist/publish && mkdir -p dist/publish
        tar -C dist/release -czf "dist/publish/$name" .
        openssl pkeyutl -sign -inkey "$key" -rawin -in "dist/publish/$name" -out "dist/publish/$name.sig"
        cp deploy/install.sh dist/publish/
        # The LGPL source offer (deploy/notices/programs.txt): the source of the libimobiledevice stack that ships.
        srcs=dist/ios/ananas-ios-sources-1.4.0.tar.gz
        [ -s "$srcs" ] || bash deploy/devvm.sh --back "$srcs" 'bash deploy/ios/build-libimobiledevice.sh --sources'
        [ -s "$srcs" ] || die "no $srcs: the source offer must be published with the release"
        cp "$srcs" dist/publish/
        openssl pkeyutl -sign -inkey "$key" -rawin -in "$srcs" -out "dist/publish/$(basename "$srcs").sig"
        notes="${RELEASE_NOTES:-anaNAS $api_v (agent $agent_v)}"
        notes="$(printf %s "$notes" | sed 's/\\/\\\\/g; s/"/\\"/g' | tr '\n\t' '  ')"
        printf '{"version":"%s","url":"%s/%s","notes":"%s","agent":"%s"}\n' "$api_v" "$base" "$name" "$notes" "$agent_v" \
            > dist/publish/release.json
        echo "== release in dist/publish/ (release.json, $name and its .sig, install.sh, the iOS sources and their .sig)"
        exit 0
    fi
    echo "== copying the bundle to $pve_ssh"
    ssh "$pve_ssh" 'sudo rm -rf ~/ananas-release && mkdir ~/ananas-release'
    scp -q dist/release/* "$pve_ssh:ananas-release/"
    exec ssh "$pve_ssh" "cd ~/ananas-release && sudo bash update.sh --here ${args[*]:-}"
fi

# ---- On the Proxmox host, as root.
[ "$(id -u)" = 0 ] || die "run as root on the Proxmox host"
command -v openssl >/dev/null || die "openssl is needed to check the bundle"
bundle="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The bundle is copied into a directory only root can reach and checked there, and this script runs again from the
# copy: a file swapped in the original directory after the check is never used.
if [ "${ANANAS_BUNDLE_COPY:-}" != "$bundle" ]; then
    copy="$(mktemp -d)"
    chmod 0700 "$copy"
    cp -RP --preserve=mode -- "$bundle/." "$copy/"
    verify_bundle "$copy" || { rm -rf "$copy"; die "refusing to install from $bundle"; }
    set +e
    ANANAS_BUNDLE_COPY="$copy" bash "$copy/update.sh" "${all_args[@]}"
    rc=$?
    rm -rf "$copy"
    exit "$rc"
fi
cd "$bundle"
shopt -s nullglob
verify_bundle "$bundle" || die "refusing to install from $bundle"
echo "== bundle signed by the anaNAS release key"
backup=/root/ananas-backup
install -d -m 0700 "$backup"
stamp="$(date +%Y%m%d-%H%M%S)"
work="$(mktemp -d)" && trap 'rm -rf "$work"' EXIT
last() { [ $# -eq 0 ] || printf '%s\n' "$@" | sort -V | tail -1; } # newest of the matching files, or nothing
# prune PREFIX: keeps the newest five backups named PREFIX<stamp> (older ones of that kind are deleted).
prune() {
    local f
    ls -1dt -- "$backup/$1"* 2>/dev/null | grep -E "$1[0-9]{8}-[0-9]{6}\$" | tail -n +6 | while IFS= read -r f; do rm -rf -- "$f"; done
}
# installed: the version of the installed agent package (a removed one that kept its files counts as none).
installed() { { dpkg-query -W -f '${db:Status-Abbrev} ${Version}' ananas-agent 2>/dev/null || true; } | awk '$1 == "ii" {print $2}'; }
older() { [ -n "$1" ] && [ -n "$2" ] && dpkg --compare-versions "$2" lt "$1"; } # older INSTALLED NEW

# ---- certificates: issued again from the CA on this host before they expire. First: the
# agent self-test fails on a certificate about to expire, so the package step would roll back.
ca=/etc/ananas/ca renewed=0
expiring() { ! openssl x509 -in "$1" -noout -checkend "$2" >/dev/null 2>&1; } # expiring FILE SECONDS
if [ "$do_agent" = 1 ] && [ "$do_api" = 1 ]; then
    if [ ! -s "$ca/ca.key" ] || [ ! -s "$ca/agent.crt" ] || [ ! -s "$ca/ananas-api.crt" ]; then
        end="$(openssl x509 -in /etc/ananas/tls/agent.crt -noout -enddate 2>/dev/null | cut -d= -f2 || true)"
        echo "== certificates: no CA in $ca on this host, not renewed (the agent certificate ends ${end:-?})"
    else
        why=""
        [ "$renew" = 0 ] || why="--renew-certs"
        for c in agent ananas-api; do
            [ -n "$why" ] || ! expiring "$ca/$c.crt" $((90 * 86400)) || why="$c.crt ends within 90 days"
        done
        rotate_ca=0
        if expiring "$ca/ca.crt" $((365 * 86400)); then rotate_ca=1 why="the CA ends within a year"; fi
        if [ -n "$why" ]; then
            echo "== certificates: issued again ($why)"
            san="$(openssl x509 -in "$ca/agent.crt" -noout -ext subjectAltName | tail -n +2 |
                sed 's/IP Address:/IP:/g; s/DNS:/DNS:/g; s/[[:space:]]//g')"
            [ -n "$san" ] || die "cannot read the names of $ca/agent.crt"
            cp -a "$ca" "$backup/ca.$stamp"
            cp -a /etc/ananas/tls "$backup/tls.$stamp"
            prune "ca." && prune "tls."
            if [ "$rotate_ca" = 1 ]; then rm -f "$ca/ca.key" "$ca/ca.crt" "$ca/ca.srl"; fi
            bash gen-certs.sh -o "$ca" -s "$san" >/dev/null
            chmod 0600 "$ca"/*.key
            install -m 0644 "$ca/ca.crt" "$ca/agent.crt" /etc/ananas/tls/
            install -m 0600 "$ca/agent.key" /etc/ananas/tls/
            # The agent of the next step checks them again; a removed one (uninstall.sh kept the CA) has no test.
            [ -z "$(installed)" ] || systemctl restart ananas-agent
            if [ -n "$(installed)" ] && ! ananas-agent selftest >/dev/null; then
                echo "self-test failed with the new certificates: restoring the old ones" >&2
                rm -rf "$ca" && cp -a "$backup/ca.$stamp" "$ca"
                install -m 0644 "$ca/ca.crt" "$ca/agent.crt" /etc/ananas/tls/
                install -m 0600 "$ca/agent.key" /etc/ananas/tls/
                systemctl restart ananas-agent
                die "certificate renewal failed"
            fi
            renewed=1
            echo "    agent certificate valid until $(openssl x509 -in "$ca/agent.crt" -noout -enddate | cut -d= -f2)"
        else
            echo "== certificates: valid for more than 90 days, kept (agent until $(openssl x509 -in "$ca/agent.crt" -noout -enddate | cut -d= -f2))"
        fi
    fi
elif [ "$renew" = 1 ]; then
    die "--renew-certs needs both parts (no --agent or --api)"
fi

if [ "$do_agent" = 1 ]; then
    deb="$(last ananas-agent_*_amd64.deb)"
    if [ -z "$deb" ]; then
        stage="$(last ananas-agent_*_amd64.stage.tar.gz)"
        [ -n "$stage" ] || die "no agent package or stage in $bundle"
        # The package is made from the verified stage in a private directory, never next to the bundle.
        tar -xzf "$stage" -C "$work"
        name="$(basename "${stage%.stage.tar.gz}")"
        bash "$work/pack-deb.sh" "$work/$name" "$work" >/dev/null
        deb="$work/$name.deb"
    else
        deb="$bundle/$deb"
    fi
    new="$(dpkg-deb -f "$deb" Version)"
    old="$(installed)"
    if older "$old" "$new" && [ "$downgrade" = 0 ]; then
        die "agent $new is older than the installed $old (--allow-downgrade to install it anyway)"
    fi
    echo "== agent: ${old:-not installed} -> $new"
    if [ -n "$old" ]; then
        cp -a /opt/ananas/bin/ananas-agent "$backup/ananas-agent.$old.$stamp"
        [ -f /etc/ananas/agent.yaml ] && cp -a /etc/ananas/agent.yaml "$backup/agent.yaml.$stamp"
        prune "ananas-agent.*." && prune "agent.yaml."
    fi
    apt-get install -y -q "$deb" >/dev/null
    if ! ananas-agent selftest; then
        if [ -n "$old" ]; then
            echo "self-test failed: restoring agent $old" >&2
            install -m 0755 "$backup/ananas-agent.$old.$stamp" /opt/ananas/bin/ananas-agent
            systemctl restart ananas-agent
        fi
        die "agent self-test failed"
    fi
    systemctl is-active --quiet ananas-agent || die "ananas-agent is not running"
fi

if [ "$do_api" = 1 ]; then
    bundle_api="$(last ananas-api_*_amd64.tar.gz)"
    [ -n "$bundle_api" ] || die "no backend bundle in $bundle"
    want="$vmid"
    vmid="$(ct_find "$want")"
    [ -n "$vmid" ] || die "no anaNAS container ${want:+$want }on this host: use install.sh"
    pct status "$vmid" | grep -q running || die "container $vmid is not running"
    ct() { pct exec "$vmid" -- "$@"; }
    ct test -f /etc/ananas/api.yaml || die "container $vmid has no /etc/ananas/api.yaml: use install.sh"
    old="$(ct /opt/ananas/bin/ananas-api version 2>/dev/null | awk '{print $NF}' || true)"
    new="$(echo "$bundle_api" | sed -n 's/^ananas-api_\(.*\)_amd64\.tar\.gz$/\1/p')"
    if older "$old" "$new" && [ "$downgrade" = 0 ]; then
        die "backend $new is older than the installed $old: its database may be newer than it knows (--allow-downgrade)"
    fi
    echo "== backend in container $vmid: ${old:-unknown} -> $new"
    ct systemctl stop ananas-api
    pct pull "$vmid" /opt/ananas/bin/ananas-api "$backup/ananas-api.$old.$stamp"
    for f in ananas.db ananas.db-wal; do
        if ct test -f "/var/lib/ananas/$f"; then
            pct pull "$vmid" "/var/lib/ananas/$f" "$backup/$f.$stamp"
            chmod 600 "$backup/$f.$stamp"
        fi
    done
    prune "ananas-api.*." && prune "ananas.db." && prune "ananas.db-wal."
    mkdir "$work/api" && tar -xzf "$bundle_api" -C "$work/api"
    restore_api() {
        echo "restoring backend $old and its database" >&2
        ct systemctl stop ananas-api || true
        pct push "$vmid" "$backup/ananas-api.$old.$stamp" /opt/ananas/bin/ananas-api --perms 0755
        ct rm -f /var/lib/ananas/ananas.db-wal /var/lib/ananas/ananas.db-shm
        for f in ananas.db ananas.db-wal; do
            [ ! -f "$backup/$f.$stamp" ] || pct push "$vmid" "$backup/$f.$stamp" "/var/lib/ananas/$f" \
                --perms 0600 --user ananas --group ananas
        done
        ct systemctl start ananas-api
    }
    certs=()
    [ "$renewed" = 0 ] || certs=(--certs "$ca")
    if ! bash "$work/api/lxc-api.sh" --vmid "$vmid" "${certs[@]}"; then restore_api; die "backend install failed"; fi
    if ! ct runuser -u ananas -- /opt/ananas/bin/ananas-api check; then restore_api; die "backend check failed"; fi
fi
echo "== update done"
