# SPDX-License-Identifier: AGPL-3.0-only
# golinux OUT ARGS...: runs "go ARGS..." for linux/amd64, which writes OUT (a path in the repository): here on
# Linux, on the build VM elsewhere (deploy/devvm.sh), with OUT copied back. Sourced, never run.
# ANANAS_LOCAL_GO=1 forces the local toolchain.
golinux() {
    local out=$1
    shift
    if [ "$(uname -s)" = Linux ] || [ "${ANANAS_LOCAL_GO:-}" = 1 ]; then
        CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go "$@"
    else
        mkdir -p "$(dirname "$out")"
        bash "$(dirname "${BASH_SOURCE[0]}")/../devvm.sh" --back "$out" -- \
            "mkdir -p $(dirname "$out") && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go $(printf '%q ' "$@")"
    fi
}
