#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# SPDX check: every source file of Base carries "SPDX-License-Identifier: AGPL-3.0-only" in its
# first lines; files under pro/ and promax/ carry "SPDX-License-Identifier: LicenseRef-anaNAS-Commercial".
# Runs on: Windows (Git Bash), macOS or Linux, in the repository (tracked and new files, not ignored ones).
#
# Usage: deploy/spdx.sh --check   list the files without their header and fail (check.sh, the hosted CI)
#        deploy/spdx.sh --fix     add the header where it is missing (after the shebang or the doctype)
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
mode="${1:---check}"
case "$mode" in --check|--fix) ;; *) echo "usage: $0 --check|--fix" >&2; exit 2 ;; esac

base="AGPL-3.0-only" paid="LicenseRef-anaNAS-Commercial"
# Generated or third-party files keep the header of their source (or none): listed here, nowhere else.
skip='^(web/src/api/schema\.d\.ts|deploy/rclone/.*|deploy/ios/standin/.*|.*/testdata/.*|web/public/.*)$'

comment() { # comment FILE ID: the header line in the comment syntax of the file
    case "$1" in
        *.go|*.ts|*.tsx|*.js|*.mjs|*.cjs) echo "// SPDX-License-Identifier: $2" ;;
        *.sh|*.yaml|*.yml|*.service|*.timer|*.path|*.conf|*.in) echo "# SPDX-License-Identifier: $2" ;;
        *.sql) echo "-- SPDX-License-Identifier: $2" ;;
        *.css) echo "/* SPDX-License-Identifier: $2 */" ;;
        *.html) echo "<!-- SPDX-License-Identifier: $2 -->" ;;
    esac
}

missing=0
while IFS= read -r f; do
    [ -f "$f" ] || continue
    [[ "$f" =~ $skip ]] && continue
    case "$f" in
        *.go|*.ts|*.tsx|*.js|*.mjs|*.cjs|*.sh|*.sql|*.css|*.html|*.yaml|*.yml) ;;
        *) continue ;;
    esac
    id="$base"
    case "$f" in pro/*|promax/*) id="$paid" ;; esac
    if head -n 3 "$f" | grep -q "SPDX-License-Identifier: $id\b"; then continue; fi
    if head -n 3 "$f" | grep -q "SPDX-License-Identifier:"; then
        echo "wrong licence identifier (want $id): $f"; missing=$((missing + 1)); continue
    fi
    if [ "$mode" = --check ]; then
        echo "no SPDX header: $f"; missing=$((missing + 1)); continue
    fi
    line="$(comment "$f" "$id")"
    first="$(head -n 1 "$f")"
    if [[ "$first" == '#!'* ]] || [[ "$first" == '<!doctype'* ]] || [[ "$first" == '<!DOCTYPE'* ]]; then
        { printf '%s\n%s\n' "$first" "$line"; tail -n +2 "$f"; } > "$f.spdx"
    elif [[ "$f" == *.go || "$f" == *.ts || "$f" == *.tsx || "$f" == *.js || "$f" == *.mjs || "$f" == *.cjs ]]; then
        # A blank line keeps the header out of a package comment and before a //go:build line.
        { printf '%s\n\n' "$line"; cat "$f"; } > "$f.spdx"
    else
        { printf '%s\n' "$line"; cat "$f"; } > "$f.spdx"
    fi
    chmod --reference="$f" "$f.spdx" 2>/dev/null || true
    mv "$f.spdx" "$f"
    echo "added: $f"
done < <(git ls-files --cached --others --exclude-standard)

if [ "$mode" = --check ] && [ "$missing" -gt 0 ]; then
    echo "SPDX check: $missing file(s) without the right header (bash deploy/spdx.sh --fix)" >&2
    exit 1
fi
echo "SPDX check: ok"
