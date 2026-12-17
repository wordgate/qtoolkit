#!/usr/bin/env bash
# go mod tidy for a kit module whose siblings are not published yet.
# Adds replace lines, tidies, removes them again. Usage: scripts/kit-tidy.sh <module>
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD; p=github.com/wordgate/qtoolkit
cd "$1"
sibs=$(cd "$root" && for m in api crud tenant auth auth/gormstore auth/social auth/totp auth/authz qt; do [ -f "$m/go.mod" ] && echo "$m"; done)
drop() { for m in $sibs; do go mod edit -dropreplace "$p/$m"; done; }
trap drop EXIT
for m in $sibs; do [ "$m" = "$1" ] || go mod edit -replace "$p/$m=$root/$m"; done
GOWORK=off go mod tidy
