#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Runs a command on the build VM, on a copy of this working tree: the Go toolchain runs there, not on
# the development machine (Windows Smart App Control refuses Go's own tools and freshly built test binaries).
# Runs on: Windows (Git Bash), macOS or Linux, in the repository; ssh access to the Proxmox host and to the
# build VM as described in README.md.
#
# Usage: deploy/devvm.sh [--back PATH]... [--] COMMAND   run COMMAND (a shell string) in the copy, then copy
#                                                       each PATH back here (files the command made)
#        deploy/devvm.sh --stop                          power the build VM off
# The copy leaves out .git, dist/ (it holds credentials and keys: never sent), node_modules and test output;
# the VM keeps its own dist/ between runs. The VM is started when it is off and left running.
# Environment: DEV_SSH (default ananas-dev), DEV_VM_ID (default 902), PVE_SSH (default proxmox).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
dev="${DEV_SSH:-ananas-dev}" id="${DEV_VM_ID:-902}" pve="${PVE_SSH:-proxmox}"
back=()
while [ $# -gt 0 ]; do
    case "$1" in
        --stop) ssh "$dev" 'sudo systemctl poweroff' 2>/dev/null || true; exit 0 ;;
        --back) back+=("$2"); shift 2 ;;
        --) shift; break ;;
        -*) sed -n '2,13p' "$0"; exit 2 ;;
        *) break ;;
    esac
done
[ $# -gt 0 ] || { sed -n '2,13p' "$0"; exit 2; }

if ! ssh -o ConnectTimeout=3 "$dev" true 2>/dev/null; then
    [ "$(ssh "$pve" "sudo qm status $id" | awk '{print $2}')" = running ] || ssh "$pve" "sudo qm start $id"
    for _ in $(seq 1 40); do ssh -o ConnectTimeout=3 "$dev" true 2>/dev/null && break; sleep 3; done
fi
tar --exclude=./.git --exclude=./dist --exclude=./web/node_modules --exclude=./web/test-results \
    --exclude=./web/playwright-report --exclude=./web/e2e/results -czf - . |
    ssh "$dev" 'mkdir -p ~/ananas && cd ~/ananas && find . -mindepth 1 -maxdepth 1 ! -name dist -exec rm -rf {} + &&
        tar -xzf - 2>/dev/null'
status=0
ssh "$dev" "cd ~/ananas && export PATH=/usr/local/go/bin:\$PATH && $*" || status=$?
if [ "$status" = 0 ] && [ "${#back[@]}" -gt 0 ]; then
    ssh "$dev" "cd ~/ananas && tar -czf - ${back[*]}" | tar -xzf -
fi
exit "$status"
