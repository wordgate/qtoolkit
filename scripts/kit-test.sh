#!/usr/bin/env bash
# Vet and test the kit modules in workspace mode, so changes in a sibling are tested together.
# Usage: scripts/kit-test.sh [module ...] [-- go test flags]   (no module = all that exist)
# On k2ci (labtest suite "kits") MariaDB and redis come from LABTEST_*; elsewhere set
# QTOOLKIT_TEST_DSN and QTOOLKIT_TEST_REDIS yourself.
set -euo pipefail
cd "$(dirname "$0")/.."
ALL="api db redis asynq mail crud tenant auth auth/gormstore auth/social auth/totp auth/authz auth/oidc qt growth example"
mods=(); while [ $# -gt 0 ]; do [ "$1" = -- ] && { shift; break; }; mods+=("${1%/}"); shift; done
[ ${#mods[@]} -gt 0 ] || for m in $ALL; do [ -f "$m/go.mod" ] && mods+=("$m"); done

sql() { mariadb --skip-ssl -uroot -pci -h127.0.0.1 -P"$port" -N -e "$1"; }
port=3306; stop=:
# KIT_MARIADB=10.6 runs a private server of the version we deploy on; the box has
# 11.8, whose innodb_snapshot_isolation changes what concurrent transactions see.
if [ "${KIT_MARIADB:-}" = 10.6 ]; then
  v=10.6.28; my="$HOME/.cache/qtoolkit-mariadb-$v"; data=$(mktemp -d)
  if [ ! -x "$my/bin/mariadbd" ]; then
    f=mariadb-$v-linux-systemd-x86_64.tar.gz
    for site in https://mirrors.aliyun.com/mariadb https://archive.mariadb.org; do
      curl -fsSL --speed-limit 300000 --speed-time 20 -o "$data/$f" "$site/mariadb-$v/bintar-linux-systemd-x86_64/$f" && break
    done
    echo "80ca39575e5dd9670d9015b674835cd1d37548576547425763694d1bcc686ce2  $data/$f" | sha256sum -c -
    mkdir "$data/my"; tar -xzf "$data/$f" -C "$data/my" --strip-components=1 --exclude='*/mysql-test' --exclude='*-test*'
    rm -rf "$my"; mv "$data/my" "$my"; rm "$data/$f"
  fi
  port=$((20000 + $$ % 12000)) # below the range the kernel hands out itself
  while (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; do port=$((port + 1)); done
  "$my/scripts/mariadb-install-db" --no-defaults --basedir="$my" --datadir="$data/db" \
    --auth-root-authentication-method=normal --skip-test-db >"$data/init.log" 2>&1 || { tail -20 "$data/init.log"; exit 1; }
  # --init-file takes one statement per line.
  printf '%s\n' "SET PASSWORD FOR root@'127.0.0.1' = PASSWORD('ci');" "CREATE DATABASE kits;" >"$data/init.sql"
  "$my/bin/mariadbd" --no-defaults --basedir="$my" --datadir="$data/db" --port=$port --bind-address=127.0.0.1 \
    --socket="$data/my.sock" --skip-name-resolve --init-file="$data/init.sql" >"$data/err.log" 2>&1 &
  pid=$!; stop='kill $pid; wait $pid || true; rm -rf "$data"'
  trap "$stop" EXIT
  for _ in $(seq 60); do sql "SELECT 1" >/dev/null 2>&1 && break; sleep 0.5; done
  sql "SELECT 1" >/dev/null || { tail -20 "$data/err.log"; exit 1; }
  LABTEST_MYSQL_DB=kits
fi

if [ -n "${LABTEST_MYSQL_DB:-}" ]; then
  export QTOOLKIT_TEST_DSN="root:ci@tcp(127.0.0.1:$port)/$LABTEST_MYSQL_DB?parseTime=true&charset=utf8mb4&loc=UTC"
  export GROWTH_TEST_DSN="$QTOOLKIT_TEST_DSN"
  export QTOOLKIT_TEST_REDIS="${LABTEST_REDIS_ADDR:-}"
  sql "SELECT VERSION(); SHOW VARIABLES LIKE 'innodb_snapshot_isolation'"
  # crudtest makes one database per package; labtest drops only its own.
  drop() {
    sql "SELECT schema_name FROM information_schema.schemata
      WHERE LEFT(schema_name, CHAR_LENGTH('${LABTEST_MYSQL_DB}_')) = '${LABTEST_MYSQL_DB}_'" |
      while read -r d; do sql "DROP DATABASE \`$d\`"; done
  }
  trap "drop; $stop" EXIT
fi

log=$(mktemp); fail=""; total=0
for m in "${mods[@]}"; do
  echo "=== $m"
  if ! (cd "$m" && go vet ./... && go test -race -count=1 -v "$@" ./...) >"$log" 2>&1; then
    grep -E '^ *--- FAIL' "$log" || true # the tail below may cut them off
    grep -vE '^(=== (RUN|PAUSE|CONT)| *--- PASS|PASS$)' "$log" | tail -80; fail="$fail $m"; continue
  fi
  grep -E '^(ok|\?)' "$log" || true
  n=$(grep -cE '^ *--- PASS' "$log" || true); total=$((total + n)); echo "passed: $n"
  if grep -E -- '--- SKIP' "$log"; then echo "unexpected SKIP in $m"; fail="$fail $m"; fi
done
[ -z "$fail" ] || { echo "FAILED:$fail"; exit 1; }
[ "$total" -gt 0 ] || { echo "FAILED: no test ran (a quoted -run pattern matches nothing)"; exit 1; }
