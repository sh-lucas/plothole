#!/usr/bin/env bash
# Runs the deep-search fixtures with large budgets and summarizes them against expect.json.
# Usage: ci/deep/run.sh [reach_states] [out_dir]   (needs PLOTHOLE_PG_DSN for pg_* targets)
set -euo pipefail
reach_states=${1:-20000}
out=${2:-reports}
targets=(marketplace pg_billing dispatch)

mkdir -p "$out"
go build -o "$out/plothole" ./cmd/plothole
for t in "${targets[@]}"; do
  echo "== $t (reach_states=$reach_states)" >&2
  code=0
  GOFLAGS=-mod=mod "$out/plothole" check -c "testdata/$t/plothole.yaml" -format json -v \
    -reach 16 -reach-states "$reach_states" -timeout 40m \
    >"$out/$t.json" 2>"$out/$t.log" || code=$?
  # exit 1 only means findings; 2 is a usage/harness/infrastructure error
  if [ "$code" -ge 2 ]; then
    echo "$t: plothole exited $code" >&2
    tail -30 "$out/$t.log" >&2
    exit "$code"
  fi
done
# every reachable trace must reproduce its violation when re-executed for real
abs_out=$(cd "$out" && pwd)
for t in "${targets[@]}"; do
  if [ ! -d "testdata/$t/replay" ]; then
    echo "$t: missing testdata/$t/replay" >&2
    exit 1
  fi
  if ! (cd "testdata/$t" && PLOTHOLE_REPORT="$abs_out/$t.json" GOFLAGS=-mod=mod go test -count=1 ./replay >"$abs_out/$t.replay.log" 2>&1); then
    echo "$t: reported traces do not replay" >&2
    tail -30 "$abs_out/$t.replay.log" >&2
    exit 1
  fi
done
go run ./ci/deepreport -expect ci/deep/expect.json -reports "$out"
