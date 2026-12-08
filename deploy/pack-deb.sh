#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Turns a staged package tree made by deploy/build-agent.sh into a .deb.
# Runs on: Debian or Proxmox (needs dpkg-deb). No root needed.
#
# Usage: pack-deb.sh STAGE_DIR OUTPUT_DIR
set -euo pipefail

stage="${1:?usage: pack-deb.sh STAGE_DIR OUTPUT_DIR}"
out="${2:?usage: pack-deb.sh STAGE_DIR OUTPUT_DIR}"
stage="${stage%/}"
[ -f "$stage/DEBIAN/control" ] || { echo "$stage is not a staged package" >&2; exit 1; }

# The iOS tools travel next to the stage as a tarball of the /opt/ananas/ios tree. It is unpacked before
# the modes are set: its directories are group-writable as built, and tar keeps that when run as root.
ios_tgz="$(dirname "$stage")/ananas-ios-1.4.0.tar.gz"
[ -f "$ios_tgz" ] || { echo "missing $ios_tgz (deploy/ios/build-libimobiledevice.sh)" >&2; exit 1; }
tar -C "$stage" --no-same-owner -xzf "$ios_tgz"
test -f "$stage/opt/ananas/ios/bin/idevicebackup2" || { echo "the iOS tools are missing from $ios_tgz" >&2; exit 1; }

# The tree may come from a file system without Unix permissions: set every mode explicitly.
find "$stage" -type d -exec chmod 0755 {} +
find "$stage" -type f -exec chmod 0644 {} +
chmod 0755 "$stage/opt/ananas/bin/ananas-agent" "$stage/opt/ananas/bin/rclone" "$stage/DEBIAN/postinst" "$stage/DEBIAN/prerm" "$stage/DEBIAN/postrm" \
    "$stage"/opt/ananas/ios/bin/*

# A symlink does not survive a stage made on Windows, so it is created here.
mkdir -p "$stage/usr/bin"
ln -sfn /opt/ananas/bin/ananas-agent "$stage/usr/bin/ananas-agent"
# dhclient runs the agent under this name as its script (agent/ops/net, DHCP networks).
ln -sfn ananas-agent "$stage/opt/ananas/bin/ananas-dhcp-hook"

size="$(du -sk --exclude=DEBIAN "$stage" | cut -f1)"
sed -i "s/@INSTALLED_SIZE@/$size/" "$stage/DEBIAN/control"

deb="$out/$(basename "$stage").deb"
dpkg-deb --root-owner-group --build "$stage" "$deb" >/dev/null
echo "package: $deb"
dpkg-deb --info "$deb" | sed -n '1,14p'
