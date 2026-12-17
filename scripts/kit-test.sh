#!/usr/bin/env bash
# Vet and test the kit modules in workspace mode, so unpublished siblings resolve locally.
# Usage: scripts/kit-test.sh [module ...] [-- go test flags]   (no module = all that exist)
# On k2ci (labtest suite "kits") MariaDB and redis come from LABTEST_*; elsewhere set
# QTOOLKIT_TEST_DSN and QTOOLKIT_TEST_REDIS yourself.
set -euo pipefail
cd "$(dirname "$0")/.."
ALL="api crud tenant auth auth/gormstore auth/social auth/totp auth/authz qt example"
mods=(); while [ $# -gt 0 ]; do [ "$1" = -- ] && { shift; break; }; mods+=("${1%/}"); shift; done
[ ${#mods[@]} -gt 0 ] || for m in $ALL; do [ -f "$m/go.mod" ] && mods+=("$m"); done

if [ -n "${LABTEST_MYSQL_DB:-}" ]; then
  export QTOOLKIT_TEST_DSN="root:ci@tcp(127.0.0.1:3306)/$LABTEST_MYSQL_DB?parseTime=true&charset=utf8mb4&loc=UTC"
  export QTOOLKIT_TEST_REDIS="${LABTEST_REDIS_ADDR:-}"
  mariadb -uroot -pci -h127.0.0.1 -e "SELECT VERSION(); SHOW VARIABLES LIKE 'innodb_snapshot_isolation'" -N
  # crudtest makes one database per package; labtest drops only its own.
  drop() {
    mariadb -uroot -pci -h127.0.0.1 -N -e "SELECT schema_name FROM information_schema.schemata
      WHERE LEFT(schema_name, CHAR_LENGTH('${LABTEST_MYSQL_DB}_')) = '${LABTEST_MYSQL_DB}_'" |
      while read -r d; do mariadb -uroot -pci -h127.0.0.1 -e "DROP DATABASE \`$d\`"; done
  }
  trap drop EXIT
fi

log=$(mktemp); fail=""
for m in "${mods[@]}"; do
  echo "=== $m"
  if ! (cd "$m" && go vet ./... && go test -race -count=1 -v "$@" ./...) >"$log" 2>&1; then
    grep -E '^ *--- FAIL' "$log" || true # the tail below may cut them off
    grep -vE '^(=== (RUN|PAUSE|CONT)| *--- PASS|PASS$)' "$log" | tail -80; fail="$fail $m"; continue
  fi
  grep -E '^(ok|\?)' "$log" || true
  echo "passed: $(grep -cE '^ *--- PASS' "$log" || true)"
  if grep -E -- '--- SKIP' "$log"; then echo "unexpected SKIP in $m"; fail="$fail $m"; fi
done
[ -z "$fail" ] || { echo "FAILED:$fail"; exit 1; }
