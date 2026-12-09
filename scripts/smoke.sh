#!/bin/sh
# Smoke test: start the runner from $BIN, then for every backend x mode run 1k writes + 1k reads
# and check the run completed, nothing errored, and the counter matches successful writes.
set -eu
BIN=${BIN:-$(pwd)/bin}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
PORT=${SMOKE_PORT:-18000}
RESULTS=$(mktemp -d)
LOG="$RESULTS/runner.log"

RESULTS_DIR=$RESULTS VALKEY_SERVER=${VALKEY_SERVER:-valkey-server} VALKEY_PORT=${SMOKE_VALKEY_PORT:-16379} \
BACKEND_PORT=${SMOKE_BACKEND_PORT:-18080} LISTEN_ADDR=127.0.0.1:$PORT \
BACKEND_GO_CMD=$BIN/go-server BACKEND_RUST_CMD=$BIN/rust-server \
BACKEND_EXPRESS_CMD="node server.js" BACKEND_EXPRESS_DIR=$ROOT/backends/express \
  "$BIN/runner" >"$LOG" 2>&1 &
RUNNER=$!
trap 'kill $RUNNER 2>/dev/null; wait $RUNNER 2>/dev/null || true' EXIT

i=0; until curl -sf "http://127.0.0.1:$PORT/api/env" >/dev/null; do
  i=$((i+1)); [ $i -lt 100 ] || { cat "$LOG"; echo "runner did not start"; exit 1; }; sleep 0.1
done
API=http://127.0.0.1:$PORT/api
fail=0
for be in ${SMOKE_BACKENDS:-go rust express}; do
  for mode in single multi; do
    body="{\"backend\":\"$be\",\"mode\":\"$mode\",\"cpu_limit\":1,\"mem_limit_mib\":256,\"writes\":1000,\"reads\":1000,\"read_hit_pct\":50,\"concurrency\":16,\"payload_bytes\":256}"
    id=$(curl -s -XPOST "$API/runs" -d "$body" | node -e 'let d="";process.stdin.on("data",c=>d+=c).on("end",()=>{const j=JSON.parse(d);if(!j.run_id){console.error(d);process.exit(1)}console.log(j.run_id)})') || { fail=1; continue; }
    while curl -s "$API/runs/$id" | grep -q '"status":"running"'; do sleep 0.3; done
    if curl -s "$API/runs/$id" | node -e '
      let d="";process.stdin.on("data",c=>d+=c).on("end",()=>{
        const s=JSON.parse(d), r=s.reads||{}, errs=s.run.errors+s.run.timeouts;
        const ok = s.status==="completed" && errs===0 && s.valkey.consistent && r.hits+r.mocks===1000;
        console.log(`${ok?"PASS":"FAIL"} ${process.argv[1]}: ${s.status} ${s.run.ops_per_sec} ops/s, errors ${errs}, hits ${r.hits}, mocks ${r.mocks}, consistent ${s.valkey.consistent} ${s.error||""}`);
        process.exit(ok?0:1)})' "$be/$mode"; then :; else fail=1; fi
  done
done
[ $fail -eq 0 ] || { echo "--- runner log"; tail -50 "$LOG"; exit 1; }
echo "smoke OK (results in $RESULTS)"
