#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Licence gate: lists the licence of every dependency that ships, fails on anything outside the
# allow-list (MIT, BSD, ISC, Apache-2.0, 0BSD, Unlicense, OFL-1.1) and writes THIRD_PARTY_NOTICES with the
# notices and licence texts. The backend binary embeds the file and the agent package ships it.
# Runs on: Windows (Git Bash), macOS or Linux, in the repository. Needs Node and web/node_modules (npm ci) here,
# and Go here or, when it does not run here (Windows Smart App Control refuses go.exe), on the build VM through
# deploy/devvm.sh (deploy/lib/golicenses.sh collects the Go side there).
#
# Usage: deploy/licenses.sh            regenerate THIRD_PARTY_NOTICES
#        deploy/licenses.sh --check    fail if a licence is not allowed or the file is out of date (check.sh)
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
[ -d "/c/Program Files/Go/bin" ] && export PATH="/c/Program Files/Go/bin:$PATH"
if [ "$(uname -s)" = Linux ] || { [ "$(uname -s)" = Darwin ] && go env GOROOT >/dev/null 2>&1; }; then
    exec node deploy/licenses.mjs "$@"
fi
bash deploy/devvm.sh --back dist/golicenses.tar.gz 'bash deploy/lib/golicenses.sh dist/golicenses.tar.gz'
rm -rf dist/cache/golicenses
mkdir -p dist/cache/golicenses
tar -xzf dist/golicenses.tar.gz -C dist/cache/golicenses
rm -f dist/golicenses.tar.gz
exec node deploy/licenses.mjs --go-from dist/cache/golicenses "$@"
