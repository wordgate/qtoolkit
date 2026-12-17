#!/usr/bin/env bash
# Run the OpenID Foundation's conformance suite (release v5.3.5) against the example:
# the plans Basic OP and Config OP. No Docker, no root. Needs Linux x86_64, Java 17 or
# later, Python 3.10 or later, openssl, Go and a MariaDB: OIDC_DSN, or the one of
# labtest (suite "oidc-conformance"). The results go to OIDC_RESULTS.
#
# To raise a version, change it here and put the new sum into downloads.sha256.
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
host=localhost.emobix.co.uk # a public name of 127.0.0.1, which the suite expects
dsn=${OIDC_DSN:-root:ci@tcp(127.0.0.1:3306)/${LABTEST_MYSQL_DB:?set OIDC_DSN}?parseTime=true&charset=utf8mb4&loc=UTC}
results=${OIDC_RESULTS:-$here/../../../.labtest-out/oidc-conformance}

cache="$HOME/.cache/qtoolkit-oidc-conformance"
tools="$cache/$(sha256sum downloads.sha256 | cut -c1-16)" # another list, another directory
work=$(mktemp -d)
pids=()
stop() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$work"; }
trap stop EXIT

for port in 8080 8081 8443 8444 9443 27017; do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then echo "port $port is in use"; exit 1; fi
done

if [ ! -d "$tools" ]; then
  get="$work/get"; mkdir -p "$get" "$work/tools/python" "$work/suite"
  image=openid/conformance-suite
  token=$(curl -fsS "https://gitlab.com/jwt/auth?service=container_registry&scope=repository:$image:pull" |
    python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')
  # The layer of the official image that has the program.
  layer=$(sed -n 's/  suite-.*//p' downloads.sha256)
  curl -fsSL -H "Authorization: Bearer $token" -o "$get/suite-v5.3.5.tar.gz" "https://registry.gitlab.com/v2/$image/blobs/sha256:$layer"
  curl -fsSL -o "$get/mongodb-7.0.14.tgz" https://fastdl.mongodb.org/linux/mongodb-linux-x86_64-debian12-7.0.14.tgz
  for f in run-test-plan.py conformance.py test_plan_parser.py; do
    curl -fsSL -o "$get/$f" "https://gitlab.com/$image/-/raw/release-v5.3.5/scripts/$f"
  done
  for f in $(sed -n 's/.*  \(.*\.whl\)/\1/p' downloads.sha256); do
    name=$(echo "${f%%-*}" | tr _ -)
    curl -fsSL -o "$get/$f" "https://files.pythonhosted.org/packages/py3/${name:0:1}/$name/$f"
  done
  (cd "$get" && sha256sum -c "$here/downloads.sha256")
  tar -xzf "$get/suite-v5.3.5.tar.gz" -C "$work/suite"
  mv "$(find "$work/suite" -name fapi-test-suite.jar)" "$work/tools/suite.jar"
  tar -xzf "$get/mongodb-7.0.14.tgz" -C "$work/tools" --strip-components=2 --wildcards '*/bin/mongod'
  mv "$get"/*.py "$work/tools"
  mkdir "$work/tools/certs-keys" # the runner lists it; these plans need none of its files
  for f in "$get"/*.whl; do python3 -m zipfile -e "$f" "$work/tools/python"; done
  mkdir -p "$cache"; mv "$work/tools" "$tools"
fi

# Keys of this run only. The client secrets are examples: they are in config.json too.
indent() { sed 's/^/          /'; }
sum() { printf %s "$1" | sha256sum | cut -d' ' -f1; }
callback="https://$host:8443/test/a/qtoolkit/callback"
cat >"$work/config.yml" <<YML
auth:
  issuer: "https://$host:9443"
  audience: "example"
  signing_key: "s"
  keys:
    - kid: "s"
      private_key: |
$(openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 2>/dev/null | indent)
  oidc:
    login_url: "https://$host:9443/signin"
    signing_key: "r"
    keys:
      - kid: "r"
        private_key: |
$(openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 2>/dev/null | indent)
    clients:
      - {id: "basic", name: "Conformance suite", secret_sha256: "$(sum basic-example-secret)", redirect_uris: ["$callback"], scopes: ["openid", "email", "profile", "offline_access"]}
      - {id: "basic2", name: "Conformance suite 2", secret_sha256: "$(sum basic2-example-secret)", redirect_uris: ["$callback", "$callback?dummy1=lorem&dummy2=ipsum"], scopes: ["openid", "email", "profile", "offline_access"]}
      - {id: "post", name: "Conformance suite 3", secret_sha256: "$(sum post-example-secret)", redirect_uris: ["$callback"], scopes: ["openid", "email", "profile", "offline_access"]}
YML

(cd .. && go build -o "$work/example" ./example && go build -o "$work/proxy" ./conformance/proxy)
mkdir "$work/db"
"$tools/mongod" --dbpath "$work/db" --bind_ip 127.0.0.1 --port 27017 --wiredTigerCacheSizeGB 0.25 >"$work/mongod.log" 2>&1 & pids+=($!)
"$work/example" -config "$work/config.yml" -dsn "$dsn" -addr 127.0.0.1:8081 >"$work/example.log" 2>&1 & pids+=($!)
"$work/proxy" "$host" 8443=http://127.0.0.1:8080 8444=http://127.0.0.1:8080 9443=http://127.0.0.1:8081 >"$work/proxy.log" 2>&1 & pids+=($!)
java -Xmx1g -jar "$tools/suite.jar" --spring.profiles.active=dev --openid.mongodb.targetFeatureCompatibilityVersion= \
  --server.address=127.0.0.1 --server.port=8080 >"$work/suite.log" 2>&1 & pids+=($!)

ready() { curl -fsk -o /dev/null "$1"; }
for _ in $(seq 90); do
  ready "https://$host:8443/api/runner/available" && ready "https://$host:9443/keys" && break
  sleep 2
done
if ! ready "https://$host:8443/api/runner/available" || ! ready "https://$host:9443/keys"; then
  echo "not up after 3 minutes"; tail -n 20 "$work"/*.log; exit 1
fi

rm -rf "$results"; mkdir -p "$results"
rc=0
CONFORMANCE_SERVER="https://$host:8443/" CONFORMANCE_DEV_MODE=1 PYTHONPATH="$tools/python" \
  python3 "$tools/run-test-plan.py" --verbose --no-parallel --export-dir "$results" \
  --expected-failures-file "$here/expected-warnings.json" --expected-skips-file "$here/expected-skips.json" \
  'oidcc-basic-certification-test-plan[server_metadata=discovery][client_registration=static_client]' "$here/config.json" \
  oidcc-config-certification-test-plan "$here/config.json" >"$results/run.log" 2>&1 || rc=$?
sed -i 's/\x1b\[[0-9;]*[mK]//g' "$results/run.log"
cp "$work"/*.log "$results"
grep -E 'result (FAILED|WARNING|REVIEW|SKIPPED)|INTERRUPTED|Overall totals|[Uu]nexpected|Condition:|did not happen|^20.*\*\*' "$results/run.log" || tail -n 50 "$results/run.log"
echo "REVIEW: read page_source in the exported log, $results"
exit $rc
