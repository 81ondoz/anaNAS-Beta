#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Collects what the licence gate (deploy/licenses.mjs) needs from the Go toolchain, where Go runs: the Go version,
# the licence of the standard library and, for every module compiled into ananas-agent and ananas-api for
# linux/amd64, its path, version and licence files. Writes them as a tar.gz that licenses.mjs reads with
# --go-from (deploy/licenses.sh does both; Smart App Control refuses go.exe on the development machine).
# Runs on: Linux (the build VM through deploy/devvm.sh), macOS, in the repository.
#
# Usage: deploy/lib/golicenses.sh OUT.tar.gz
set -euo pipefail
out=${1:?usage: golicenses.sh OUT.tar.gz}
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
go env GOVERSION > "$work/goversion"
cp "$(go env GOROOT)/LICENSE" "$work/GOROOT_LICENSE"
: > "$work/modules.tsv"
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}	{{.Version}}	{{.Dir}}{{end}}{{end}}' \
    ./agent/cmd/ananas-agent ./server/cmd/ananas-api | sort -u |
    while IFS=$'\t' read -r path version dir; do
        [ -n "$path" ] || continue
        rel="mod/$path@$version"
        mkdir -p "$work/$rel"
        # A superset of the names licenses.mjs takes; it applies its own filter to the copy.
        find "$dir" -maxdepth 1 -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' \) \
            -exec cp {} "$work/$rel/" \;
        printf '%s\t%s\t%s\n' "$path" "$version" "$rel" >> "$work/modules.tsv"
    done
mkdir -p "$(dirname "$out")"
tar -czf "$out" -C "$work" .
