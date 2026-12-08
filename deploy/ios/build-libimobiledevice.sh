#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Builds the libimobiledevice stack the iPhone backup needs: libplist, libimobiledevice-glue, libusbmuxd,
# libtatsu and libimobiledevice 1.4.0 from the upstream release tarballs, into a private prefix, then packs the
# result as /opt/ananas/ios (the tools in bin/, the libraries in lib/, RUNPATH set to /opt/ananas/ios/lib).
#
# Runs on a Debian build machine only (never on the host, never on the development machine):
#   bash deploy/devvm.sh --back dist/ios/ananas-ios-1.4.0.tar.gz 'bash deploy/ios/build-libimobiledevice.sh'
# With --sources it only writes dist/ios/ananas-ios-sources-<version>.tar.gz (the source offer) and stops.
# The result is dist/ios/ananas-ios-<version>.tar.gz on the VM (the VM keeps its own dist/); the caller copies it
# back with --back and the package build (deploy/build-agent.sh) takes it from dist/ios/.
#
# Build tools: build-essential autoconf automake libtool pkg-config libssl-dev libusb-1.0-0-dev
# libcurl4-openssl-dev (Debian 13 packages, installed on the VM once; nothing from them is shipped).
set -euo pipefail
sums="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/SHA256SUMS"

sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -q patchelf >/dev/null

PLIST=2.8.1
GLUE=1.3.3
USBMUXD=2.1.1
TATSU=1.1.1
IMOBILEDEVICE=1.4.0
PREFIX=/opt/ananas/ios

work="$HOME/ios-build"
src="$work/src"
root="$work/root"          # the install prefix while building; the packed tree is taken from here
out="$HOME/ananas/dist/ios/ananas-ios-$IMOBILEDEVICE.tar.gz"
mkdir -p "$(dirname "$out")"

rm -rf "$src" "$root"
mkdir -p "$src" "$root"
cd "$src"

# The sources are pinned: each tarball must match deploy/ios/SHA256SUMS before it is unpacked, as
# rclone is checked against deploy/rclone/SHA256SUMS. A new version changes both lines in the same commit.
[ -f "$sums" ] || { echo "missing $sums" >&2; exit 1; }
fetch() { # repo version
    local repo=$1 ver=$2 want
    curl -sfL "https://github.com/libimobiledevice/$repo/archive/refs/tags/$ver.tar.gz" -o "$repo-$ver.tar.gz"
    want="$(awk -v f="$repo-$ver.tar.gz" '$2 == f {print $1}' "$sums")"
    [ -n "$want" ] || { echo "$repo-$ver.tar.gz has no pinned checksum in $sums" >&2; exit 1; }
    echo "$want  $repo-$ver.tar.gz" | sha256sum -c --status - ||
        { echo "checksum mismatch: $repo-$ver.tar.gz (want $want)" >&2; exit 1; }
    mkdir "$repo-$ver" && tar -xzf "$repo-$ver.tar.gz" -C "$repo-$ver" --strip-components=1
    # The archives of a tag carry no version file: autotools needs one.
    echo "$ver" > "$repo-$ver/.tarball-version"
}

fetch libplist "$PLIST"
fetch libimobiledevice-glue "$GLUE"
fetch libusbmuxd "$USBMUXD"
fetch libtatsu "$TATSU"
fetch libimobiledevice "$IMOBILEDEVICE"
# The corresponding source of what ships (the LGPL source offer, deploy/notices/programs.txt): the five pinned
# tarballs, their sums and this script, published beside every release. --sources stops after writing it.
sources="$(dirname "$out")/ananas-ios-sources-$IMOBILEDEVICE.tar.gz"
cp "$sums" SHA256SUMS && cp "$(dirname "$sums")/build-libimobiledevice.sh" build-libimobiledevice.sh
tar -czf "$sources" SHA256SUMS build-libimobiledevice.sh ./*.tar.gz
rm -f SHA256SUMS build-libimobiledevice.sh
echo "sources in $sources"
[ "${1:-}" != --sources ] || exit 0

export PKG_CONFIG_PATH="$root/lib/pkgconfig"
export CFLAGS="-O2 -fstack-protector-strong -D_FORTIFY_SOURCE=2"
# The library search path of the final tree: the tools find their libraries without LD_LIBRARY_PATH.
export LDFLAGS="-Wl,-rpath,$PREFIX/lib -Wl,-z,relro -Wl,-z,now"

build() { # dir, then configure arguments
    local dir=$1
    shift
    (
        cd "$src/$dir"
        autoreconf -fi >/dev/null 2>&1
        ./configure --prefix="$root" --without-cython "$@" >"$src/$dir.configure.log" 2>&1
        make -j"$(nproc)" >"$src/$dir.make.log" 2>&1
        make install >"$src/$dir.install.log" 2>&1
    ) || { echo "build of $dir failed, see $src/$dir.*.log" >&2; tail -30 "$src/$dir.configure.log" "$src/$dir.make.log" >&2 || true; exit 1; }
    echo "built $dir"
}

build libplist-"$PLIST"
build libimobiledevice-glue-"$GLUE"
build libusbmuxd-"$USBMUXD"
build libtatsu-"$TATSU"
build libimobiledevice-"$IMOBILEDEVICE" --enable-debug=no

# Only the tools the agent runs (the agent starts no other program of the package); the libraries are packed whole.
for t in idevice_id ideviceinfo idevicepair idevicebackup2; do
    test -x "$root/bin/$t" || { echo "missing tool $t" >&2; exit 1; }
done
rm -f "$root"/lib/*.la
# The tree that ships: the same layout under /opt/ananas/ios, nothing else.
stage="$work/stage"
rm -rf "$stage"
mkdir -p "$stage/opt/ananas/ios"
mkdir -p "$stage/opt/ananas/ios/bin"
for t in idevice_id ideviceinfo idevicepair idevicebackup2; do cp -a "$root/bin/$t" "$stage/opt/ananas/ios/bin/"; done
cp -a "$root/lib" "$stage/opt/ananas/ios/"
rm -rf "$stage/opt/ananas/ios/lib/pkgconfig" "$stage/opt/ananas/ios/lib/cmake"
find "$stage/opt/ananas/ios/lib" -name '*.a' -delete
# libtool writes the build prefix into RUNPATH: point every ELF file at the final library directory instead.
while IFS= read -r f; do
    if head -c 4 "$f" | grep -q "ELF"; then patchelf --set-rpath "$PREFIX/lib" "$f"; fi
done < <(find "$stage/opt/ananas/ios/bin" "$stage/opt/ananas/ios/lib" -type f)
for f in "$stage/opt/ananas/ios/bin/"*; do
    rp=$(patchelf --print-rpath "$f" 2>/dev/null || true)
    [ "$rp" = "$PREFIX/lib" ] || { echo "$f: RUNPATH is $rp" >&2; exit 1; }
done
mkdir -p "$stage/opt/ananas/ios/licenses"
for d in libplist-"$PLIST" libimobiledevice-"$IMOBILEDEVICE" libimobiledevice-glue-"$GLUE" libusbmuxd-"$USBMUXD" libtatsu-"$TATSU"; do
    cp "$src/$d"/COPYING* "$stage/opt/ananas/ios/licenses/$d.COPYING" 2>/dev/null || true
done
tar -C "$stage" -czf "$out" opt
sha256sum "$out" | tee "$out.sha256"
echo "packed $out"
