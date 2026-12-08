#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Builds ananas-api for linux/amd64 (static, no CGO) and gathers what the LXC needs in dist/api/.
# Runs on: any system with Go (Linux, macOS, Windows Git Bash).
#
# Usage: deploy/build-api.sh [VERSION]      (default: deploy/api/VERSION)
# Environment: EDITION=pro builds the Pro backend from pro/cmd/ananas-api (build tag pro) with the Pro frontend
# (npm run build with ANANAS_EDITION=pro); default Base. SKIP_WEB=1 reuses the last frontend build,
# which must then be of the same edition.
#
# Result: dist/api/ananas-api, ananas-api.service, api.example.yaml, lxc-api.sh
#         dist/ananas-api_<version>_amd64.tar.gz   (the same files, to copy to the Proxmox host)
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

version="${1:-$(tr -d '[:space:]' < deploy/api/VERSION)}"
if ! [[ "$version" =~ ^[0-9][0-9A-Za-z.+~-]*$ ]]; then
    echo "invalid version: $version" >&2
    exit 1
fi

cmd=./server/cmd/ananas-api tags=()
case "${EDITION:-base}" in
    base) ;;
    pro) [ -d pro ] || { echo "EDITION=pro needs pro/" >&2; exit 1; }; cmd=./pro/cmd/ananas-api tags=(-tags pro) ;;
    *) echo "EDITION is base or pro" >&2; exit 1 ;;
esac
echo "edition ${EDITION:-base}"

# The binary embeds web/dist: build the frontend first. SKIP_WEB=1 reuses the last build.
if [ "${SKIP_WEB:-}" != 1 ]; then
    echo "building the frontend"
    if [ "${EDITION:-base}" = pro ]; then
        (cd web && npm ci --no-fund --no-audit && ANANAS_EDITION=pro npm run build)
    else
        (cd web && npm ci --no-fund --no-audit && npm run build)
    fi
fi
[ -f web/dist/index.html ] || { echo "web/dist/index.html is missing: build the frontend" >&2; exit 1; }

rm -rf dist/api
mkdir -p dist/api
echo "building ananas-api $version (linux/amd64, static)"
. deploy/lib/go.sh
golinux dist/api/ananas-api build -trimpath "${tags[@]}" \
    -ldflags "-s -w -X github.com/81ondoz/ananas/server/internal/app.Version=$version" \
    -o dist/api/ananas-api "$cmd"

cp deploy/api/ananas-api.service deploy/api/api.example.yaml deploy/lxc-api.sh dist/api/
tar -C dist/api -czf "dist/ananas-api_${version}_amd64.tar.gz" .
echo "bundle: dist/ananas-api_${version}_amd64.tar.gz"
