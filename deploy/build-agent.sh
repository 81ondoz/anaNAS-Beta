#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Builds ananas-agent for linux/amd64 and stages the Debian package.
# Runs on: any system with Go (Linux, macOS, Windows Git Bash). The .deb itself is produced only where
# dpkg-deb exists; elsewhere the script leaves a stage tarball to feed to deploy/pack-deb.sh on Debian.
#
# Usage: deploy/build-agent.sh [VERSION]      (default: deploy/agent/VERSION)
# Environment: EDITION=pro builds the Pro agent from pro/cmd/ananas-agent (build tag pro); default Base.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

version="${1:-$(tr -d '[:space:]' < deploy/agent/VERSION)}"
if ! [[ "$version" =~ ^[0-9][0-9A-Za-z.+~-]*$ ]]; then
    echo "invalid version: $version" >&2
    exit 1
fi

pkg="ananas-agent_${version}_amd64"
stage="dist/pkg/$pkg"
rm -rf dist/pkg
mkdir -p "$stage/DEBIAN" "$stage/opt/ananas/bin" "$stage/usr/bin" "$stage/usr/lib/systemd/system" \
    "$stage/usr/share/doc/ananas-agent"

echo "building ananas-agent $version (linux/amd64, static)"
. deploy/lib/go.sh
cmd=./agent/cmd/ananas-agent tags=()
case "${EDITION:-base}" in
    base) ;;
    pro) [ -d pro ] || { echo "EDITION=pro needs pro/" >&2; exit 1; }; cmd=./pro/cmd/ananas-agent tags=(-tags pro) ;;
    *) echo "EDITION is base or pro" >&2; exit 1 ;;
esac
echo "edition ${EDITION:-base}"
golinux dist/ananas-agent build -trimpath "${tags[@]}" \
    -ldflags "-s -w -X github.com/81ondoz/ananas/agent/internal/app.Version=$version" \
    -o dist/ananas-agent "$cmd"

cp dist/ananas-agent "$stage/opt/ananas/bin/ananas-agent"
# rclone: the pinned release, verified against the checksum kept in the repository, never "latest".
rclone_v="$(tr -d "[:space:]" < deploy/rclone/VERSION)"
rclone_zip="rclone-$rclone_v-linux-amd64.zip"
mkdir -p dist/cache
[ -f "dist/cache/$rclone_zip" ] || curl -fsSL -o "dist/cache/$rclone_zip" "https://downloads.rclone.org/$rclone_v/$rclone_zip"
(cd dist/cache && sha256sum -c --status ../../deploy/rclone/SHA256SUMS) || { echo "rclone checksum mismatch: $rclone_zip" >&2; rm -f "dist/cache/$rclone_zip"; exit 1; }
unzip -p "dist/cache/$rclone_zip" "rclone-$rclone_v-linux-amd64/rclone" > "$stage/opt/ananas/bin/rclone"
# libimobiledevice 1.4.0 for the iPhone backup: built on the build VM by deploy/ios/build-libimobiledevice.sh
# and carried next to the stage; pack-deb.sh unpacks it under /opt/ananas/ios on Debian (symbolic links cannot be made here).
ios_tgz=dist/ios/ananas-ios-1.4.0.tar.gz
if [ ! -f "$ios_tgz" ]; then
    echo "missing $ios_tgz: run deploy/ios/build-libimobiledevice.sh on the build VM (deploy/devvm.sh --back)" >&2
    exit 1
fi
cp "$ios_tgz" dist/pkg/
cp deploy/rclone/COPYING "$stage/usr/share/doc/ananas-agent/rclone-COPYING"
cp deploy/agent/ananas-agent.service deploy/agent/ananas-net.service deploy/agent/ananas-mdns.service "$stage/usr/lib/systemd/system/"
install -D -m 0644 deploy/agent/logrotate "$stage/etc/logrotate.d/ananas-agent"
for svc in smbd nfs-server; do
    install -D -m 0644 "deploy/agent/dropins/$svc.conf" "$stage/usr/lib/systemd/system/$svc.service.d/ananas.conf"
done
cp deploy/agent/agent.example.yaml THIRD_PARTY_NOTICES "$stage/usr/share/doc/ananas-agent/"
cp deploy/agent/debian/postinst deploy/agent/debian/prerm deploy/agent/debian/postrm "$stage/DEBIAN/"
sed -e "s/@VERSION@/$version/" deploy/agent/debian/control.in > "$stage/DEBIAN/control"
# The Pro agent joins a domain with winbind (pro/agent/domain): suggested like Samba, checked by domain.join.
[ "${EDITION:-base}" = pro ] && sed -i -e '/^Suggests:/s/$/, winbind, libnss-winbind/' "$stage/DEBIAN/control"

# pack-deb.sh travels inside the tarball, so the Debian side needs nothing else from the repository.
cp deploy/pack-deb.sh dist/pkg/
tar -C dist/pkg -czf "dist/$pkg.stage.tar.gz" "$pkg" pack-deb.sh ananas-ios-1.4.0.tar.gz
echo "stage: dist/$pkg.stage.tar.gz"

if command -v dpkg-deb >/dev/null 2>&1; then
    bash deploy/pack-deb.sh "$stage" dist
else
    echo "dpkg-deb not found here: copy the stage tarball to a Debian system and run"
    echo "  tar xzf $pkg.stage.tar.gz && bash pack-deb.sh $pkg ."
fi
