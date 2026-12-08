#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Proves the iPhone backup job, the password handling and the incremental flag on a test machine with the stand-in
# tools. The end-to-end test runs as root on the VM, through the installed agent package (its
# "ananas-agent fs-job", the service user and real systemd jobs), with the stand-ins of deploy/ios/standin in
# place of the shipped libimobiledevice: the originals are kept in /root/ananas-backup/ios and put back at the end.
#
# Runs on: Windows (Git Bash), macOS or Linux, in the repository; ssh access to the build VM and the test VM as in
# README.md. The package must be built first (deploy/build-agent.sh, needs dist/ios from deploy/ios).
# Usage: deploy/ios/prove-standin.sh [--keep]   --keep leaves the stand-ins in place on the test VM
# Environment: VM_SSH (default ananas-test), DEV_SSH (default ananas-dev).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
vm="${VM_SSH:-ananas-test}" dev="${DEV_SSH:-ananas-dev}"
keep=0
[ "${1:-}" = "--keep" ] && keep=1
pkg="$(ls dist/ananas-agent_*_amd64.stage.tar.gz | sort -V | tail -1)"
test -n "$pkg" || { echo "no agent stage in dist/: run deploy/build-agent.sh" >&2; exit 1; }

echo "== the agent package on the test VM"
scp -q "$pkg" "$vm:/tmp/agent-stage.tar.gz"
ssh "$vm" 'set -e; rm -rf /tmp/agent-stage && mkdir /tmp/agent-stage && tar -xzf /tmp/agent-stage.tar.gz -C /tmp/agent-stage
  cd /tmp/agent-stage && pkg=$(ls -d ananas-agent_*_amd64 | head -1) && bash pack-deb.sh "$pkg" . >/dev/null
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q "/tmp/agent-stage/$pkg.deb"
  sudo ananas-agent version'

echo "== the end-to-end test, compiled on the build VM"
bash deploy/devvm.sh 'mkdir -p dist/ios && go test -c -o dist/ios/ios-e2e.test ./agent/ops/ios/'
bash deploy/devvm.sh --back dist/ios/ios-e2e.test -- 'true'
test -s dist/ios/ios-e2e.test || { echo "the test binary is missing" >&2; exit 1; }
scp -q dist/ios/ios-e2e.test "$vm:/tmp/ios-e2e.test"
ssh "$vm" 'chmod 0755 /tmp/ios-e2e.test'

echo "== stand-ins in place of the shipped tools"
tar -C deploy/ios/standin -czf - . | ssh "$vm" 'rm -rf /tmp/ananas-standin && mkdir -p /tmp/ananas-standin && tar -xzf - -C /tmp/ananas-standin'
ssh "$vm" 'set -e
sudo mkdir -p /root/ananas-backup/ios
for t in idevice_id ideviceinfo idevicepair idevicebackup2; do
    [ -f /root/ananas-backup/ios/$t ] || sudo cp -a /opt/ananas/ios/bin/$t /root/ananas-backup/ios/$t
    sudo install -m 0755 /tmp/ananas-standin/$t /opt/ananas/ios/bin/$t
done'

status=0
ssh "$vm" 'sudo ANANAS_IOS_E2E=1 /tmp/ios-e2e.test -test.run TestLinuxIOSEndToEnd -test.v -test.count=1' || status=$?

if [ "$keep" = 0 ]; then
    echo "== the shipped tools are put back"
    ssh "$vm" 'set -e
    for t in idevice_id ideviceinfo idevicepair idevicebackup2; do
        sudo install -m 0755 /root/ananas-backup/ios/$t /opt/ananas/ios/bin/$t
    done
    sudo rm -rf /run/ios-standin'
fi
exit "$status"
