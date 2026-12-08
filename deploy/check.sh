#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Runs every check a session must pass before it closes:
#   go vet, gofmt and the whole Go suite with the race detector on Linux (the Linux-only tests and the rclone
#   tests against a simulated remote among them), the licence gate (deploy/licenses.sh), the cloud end to end as
#   root on the test VM, the frontend type check and the end-to-end tests (Base and each paid edition with a web/ part).
# The Go toolchain runs on Linux: here when this is Linux, otherwise on the build VM (deploy/devvm.sh,;
# Windows Smart App Control refuses Go's own tools). Runs on: Windows (Git Bash), macOS or Linux, in the
# repository. Needs Node, and ssh access to the Proxmox host, the build VM and the test VM as in README.md.
#
# Usage: deploy/check.sh [--no-vm] [--no-e2e]
#   --no-vm    skip the cloud end to end on the test VM (the result is then reported as INCOMPLETE)
#   --no-e2e   skip the end-to-end tests (INCOMPLETE as well)
# Environment: PVE_SSH (default proxmox), VM_SSH (default ananas-test), VM_ID (default 900),
#              PVE_TEST_VM_ID (default 901: never running together with VM_ID), DEV_SSH (default ananas-dev).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
pve_ssh="${PVE_SSH:-proxmox}" vm_ssh="${VM_SSH:-ananas-test}" vm_id="${VM_ID:-900}" pve_vm="${PVE_TEST_VM_ID:-901}"
dev_ssh="${DEV_SSH:-ananas-dev}"
use_vm=1 use_e2e=1 incomplete=()
for a in "$@"; do
    case "$a" in
        --no-vm) use_vm=0; incomplete+=("cloud end to end on the test VM") ;;
        --no-e2e) use_e2e=0; incomplete+=("end-to-end tests") ;;
        *) sed -n '2,14p' "$0"; exit 2 ;;
    esac
done
[ -d "/c/Program Files/Go/bin" ] && export PATH="/c/Program Files/Go/bin:$PATH"
linux=0
[ "$(uname -s)" = Linux ] && linux=1
# gox CMD: a shell command that needs the Go toolchain, on Linux.
gox() { if [ "$linux" = 1 ]; then bash -c "$1"; else bash deploy/devvm.sh "$1"; fi; }
. deploy/lib/go.sh

step() { printf '\n== %s\n' "$*"; }
started=0 dev_up=1
[ "$linux" = 1 ] || ssh -o ConnectTimeout=3 "$dev_ssh" true 2>/dev/null || dev_up=0
cleanup() {
    [ "$started" = 1 ] && ssh "$vm_ssh" 'sudo systemctl poweroff' 2>/dev/null || true
    [ "$dev_up" = 1 ] || bash deploy/devvm.sh --stop
}
trap cleanup EXIT

# The pinned rclone (checksum verified) for the simulated-remote tests of agent/ops/cloud.
rclone_v="$(tr -d "[:space:]" < deploy/rclone/VERSION)"
rclone_zip="rclone-$rclone_v-linux-amd64.zip"
mkdir -p dist/cache
[ -f "dist/cache/$rclone_zip" ] || curl -fsSL -o "dist/cache/$rclone_zip" "https://downloads.rclone.org/$rclone_v/$rclone_zip"
(cd dist/cache && sha256sum -c --status ../../deploy/rclone/SHA256SUMS) || { echo "rclone checksum mismatch" >&2; exit 1; }
if [ "$linux" = 1 ]; then
    unzip -p "dist/cache/$rclone_zip" "rclone-$rclone_v-linux-amd64/rclone" > dist/cache/rclone && chmod 0755 dist/cache/rclone
    rclone="$root/dist/cache/rclone"
else
    bash deploy/devvm.sh true # starts the build VM when it is off
    unzip -p "dist/cache/$rclone_zip" "rclone-$rclone_v-linux-amd64/rclone" | ssh "$dev_ssh" "cat > ~/ananas-rclone && chmod 0755 ~/ananas-rclone"
    rclone='~/ananas-rclone'
fi

dirs=(agent server)
for d in pro promax; do [ -d "$d" ] && dirs+=("$d"); done
step "go vet, gofmt, go test -race ($([ "$linux" = 1 ] && echo here || echo "on $dev_ssh"))"
# The working tree, not HEAD: uncommitted changes are what is being checked.
gox "go vet ./... && u=\$(gofmt -l ${dirs[*]}) && { [ -z \"\$u\" ] || { echo \"not formatted: \$u\"; exit 1; }; } &&
    ANANAS_RCLONE=$rclone go test -race -count=1 ./..."

# The paid editions: their packages carry a build tag, so the step above built Base only; each edition's
# own packages and both of its binaries are vetted, tested and built here.
for d in pro promax; do
    [ -d "$d" ] || continue
    step "edition $d: go vet, go test -race, both binaries (build tag $d)"
    gox "go vet -tags $d ./$d/... && go test -race -count=1 -tags $d ./$d/... &&
        go build -tags $d -o /dev/null ./$d/cmd/ananas-agent && go build -tags $d -o /dev/null ./$d/cmd/ananas-api"
done

step "licences"
bash deploy/licenses.sh --check

step "SPDX headers"
bash deploy/spdx.sh --check

step "public build without pro/ or promax/"
# Base never imports a paid module: no package of the two binaries and no import line names them.
gox "! go list -deps ./agent/cmd/... ./server/cmd/... | grep -E '^github.com/81ondoz/ananas/(pro|promax)(/|\$)'" &&
    ! git grep -nE '"github.com/81ondoz/ananas/(pro|promax)(/|")' -- agent server web notices.go ||
    { echo "Base imports pro/ or promax/" >&2; exit 1; }
echo "ok"

step "known vulnerabilities (govulncheck, npm audit)"
# Both read public advisory databases, so they need the network: an unreachable database marks the check
# incomplete, a finding fails it. GOVULNCHECK pins the tool's version.
set +e
gox "go run golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK:-latest} ./..."
s=$?
set -e
case "$s" in
    0) ;;
    3) echo "govulncheck found vulnerabilities in called code" >&2; exit 1 ;;
    *) incomplete+=("govulncheck (exit $s: no network or no advisory database?)") ;;
esac
set +e
audit="$(cd web && npm audit --omit=dev --audit-level=moderate 2>&1)"
s=$?
set -e
echo "$audit" | tail -n 5
if [ "$s" != 0 ]; then
    if echo "$audit" | grep -qiE 'ENOTFOUND|EAI_AGAIN|ECONNREFUSED|ETIMEDOUT|network|audit endpoint'; then
        incomplete+=("npm audit (the registry could not be reached)")
    else
        echo "npm audit found vulnerabilities in the production dependencies" >&2
        exit 1
    fi
fi

if [ "$use_vm" = 1 ]; then
    # Cloud runs end to end (real systemd jobs, ZFS and rclone), as root, with the installed agent package.
    golinux dist/ananas-cloud.test test -c -o dist/ananas-cloud.test ./agent/ops/cloud
    vm_state="$(ssh "$pve_ssh" "sudo qm status $vm_id" | awk '{print $2}')"
    if [ "$vm_state" != running ]; then
        other="$(ssh "$pve_ssh" "sudo qm status $pve_vm 2>/dev/null" | awk '{print $2}' || true)"
        [ "$other" != running ] || { echo "VM $pve_vm is running: stop it first (never both at once)" >&2; exit 1; }
        ssh "$pve_ssh" "sudo qm start $vm_id"
        started=1
        for _ in $(seq 1 30); do ssh -o ConnectTimeout=3 "$vm_ssh" true 2>/dev/null && break; sleep 4; done
    fi
    want="$(tr -d "[:space:]" < deploy/agent/VERSION)"
    have="$(ssh "$vm_ssh" '/opt/ananas/bin/ananas-agent version 2>/dev/null' | awk '{print $2}' || true)"
    if [ "$have" = "$want" ]; then
        step "cloud end to end on the test VM (agent $have)"
        ssh "$vm_ssh" 'cat > /var/tmp/ananas-cloud.test && chmod 0755 /var/tmp/ananas-cloud.test' < dist/ananas-cloud.test
        ssh "$vm_ssh" 'cd /var/tmp && sudo ANANAS_CLOUD_E2E=1 ./ananas-cloud.test -test.run LinuxCloud -test.count=1 -test.v | grep -E "^(--- |ok|PASS|FAIL)"; s=${PIPESTATUS[0]}; rm -f ananas-cloud.test; exit $s'
    else
        incomplete+=("cloud end to end (the test VM has agent ${have:-none}, not $want: install the package there)")
    fi
    rm -f dist/ananas-cloud.test
fi

step "frontend type check"
(cd web && npm run --silent typecheck)
if [ -d pro/web ]; then
    step "frontend type check, edition pro"
    (cd web && ANANAS_EDITION=pro npm run --silent typecheck)
fi

if [ "$use_e2e" = 1 ]; then
    step "end-to-end tests"
    if [ "$linux" = 1 ]; then
        (cd web && npm run --silent e2e)
    else
        # The development server runs on the build VM (it embeds the frontend built here), Playwright here.
        (cd web && npm run --silent build)
        bash deploy/devvm.sh 'pkill -x devserver.test; go test -c -o dist/devserver.test ./server/internal/api && cd dist &&
            (ANANAS_DEV_LISTEN=0.0.0.0:8443 setsid nohup ./devserver.test -test.run TestDevServer -test.timeout 0 > devserver.log 2>&1 < /dev/null &)'
        dev_host="$(ssh -G "$dev_ssh" | awk '$1 == "hostname" {print $2}')"
        for _ in $(seq 1 60); do curl -sfk "https://$dev_host:8443/api/v1/health" >/dev/null && break; sleep 2; done
        e2e=0
        (cd web && ANANAS_E2E_URL="https://$dev_host:8443" npx playwright test) || e2e=$?
        ssh "$dev_ssh" 'pkill -x devserver.test' || true
        [ "$e2e" = 0 ] || { echo "end-to-end tests failed" >&2; exit 1; }
    fi
    if [ -d pro/web ]; then
        # The Pro interface: its own frontend build against the Pro development server (the Base
        # one plus the module domain on a simulated domain). The Base frontend is built again afterwards, so
        # web/dist never holds the Pro interface when this script ends (SKIP_WEB=1 Base builds reuse it).
        step "end-to-end tests, edition pro"
        e2e=0
        if [ "$linux" = 1 ]; then
            (cd web && ANANAS_EDITION=pro npm run --silent e2e:pro) || e2e=$?
        else
            (cd web && ANANAS_EDITION=pro npm run --silent build)
            bash deploy/devvm.sh 'pkill -x devserver.test; go test -tags pro -c -o dist/devserver.test ./pro/server/domain && cd dist &&
                (ANANAS_DEV_LISTEN=0.0.0.0:8443 setsid nohup ./devserver.test -test.run TestDevServer -test.timeout 0 > devserver.log 2>&1 < /dev/null &)'
            dev_host="$(ssh -G "$dev_ssh" | awk '$1 == "hostname" {print $2}')"
            for _ in $(seq 1 60); do curl -sfk "https://$dev_host:8443/api/v1/health" >/dev/null && break; sleep 2; done
            (cd web && ANANAS_E2E_URL="https://$dev_host:8443" npx playwright test -c ../pro/web/playwright.config.ts) || e2e=$?
            ssh "$dev_ssh" 'pkill -x devserver.test' || true
        fi
        (cd web && npm run --silent build)
        [ "$e2e" = 0 ] || { echo "end-to-end tests of the Pro edition failed" >&2; exit 1; }
    fi
fi

if [ "${#incomplete[@]}" -gt 0 ]; then
    printf '\nINCOMPLETE: skipped %s\n' "$(IFS=,; echo "${incomplete[*]}")"
    exit 3
fi
printf '\nALL CHECKS PASSED\n'
