#!/bin/sh
# Compare CLI speed between the working tree and a base revision.
#
# Usage: [COUNT=N] bench/compare.sh [base-ref]
#   bench/compare.sh              # against the merge base with origin/main
#   COUNT=10 bench/compare.sh v2.9.1
#
# Base and head take turns for COUNT rounds (default 6, the fewest benchstat
# needs for a 95% confidence interval), so a machine that slows down midway
# affects both. The report goes to stdout and progress to stderr. The
# benchmarks are offline; only fetching benchstat needs the network.
set -eu

BENCHSTAT_VERSION=v0.0.0-20261209194708-331cfee220ce
COUNT="${COUNT:-6}"
# A non-numeric COUNT makes the test itself fail, so one check covers both.
[ "$COUNT" -ge 1 ] 2>/dev/null || { echo "COUNT must be a positive integer, got '$COUNT'" >&2; exit 2; }

cd "$(dirname "$0")/.."
BASE_REF="${1:-$(git merge-base origin/main HEAD)}"
BASE="$(git rev-parse --verify "$BASE_REF^{commit}")"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# benchstat needs a newer Go than this module does; GOTOOLCHAIN=auto lets the
# go command fetch one. Installed first so a failure shows up immediately.
echo "installing benchstat" >&2
GOTOOLCHAIN=auto GOBIN="$TMP" go install "golang.org/x/perf/cmd/benchstat@$BENCHSTAT_VERSION"

echo "building head (working tree) and base ($BASE)" >&2
go test -c -o "$TMP/head.test" .
mkdir "$TMP/src"
git archive "$BASE" | tar -x -C "$TMP/src"
(cd "$TMP/src" && go test -c -o "$TMP/base.test" .)

run() {
  echo "  $1" >&2
  # On failure the reason is in the benchmark output, so show it. A compiled
  # test binary has no default timeout (only the go test driver adds one), so
  # without -test.timeout a hung command would block until the CI step limit
  # and leave no goroutine dump behind.
  { "$TMP/$1.test" -test.run '^$' -test.bench . -test.skip '^BenchmarkCLI$' -test.benchtime 200ms -test.timeout 5m &&
    "$TMP/$1.test" -test.run '^$' -test.bench '^BenchmarkCLI$' -test.benchtime 10x -test.timeout 5m; } >"$TMP/round.txt" 2>&1 || {
    cat "$TMP/round.txt" >&2
    echo "$1 benchmarks failed" >&2
    exit 1
  }
  cat "$TMP/round.txt" >>"$TMP/$1.txt"
}

# Listed on its own so a base that crashes here fails the script instead of
# reading as "no benchmarks".
base_benchmarks="$("$TMP/base.test" -test.list '^Benchmark')" || {
  echo "base.test failed to list its benchmarks" >&2
  exit 1
}
has_base=1
[ -n "$base_benchmarks" ] || has_base=0

round=1
while [ "$round" -le "$COUNT" ]; do
  echo "round $round of $COUNT" >&2
  if [ "$has_base" -eq 1 ]; then run base; fi
  run head
  round=$((round + 1))
done

cd "$TMP"
if [ "$has_base" -eq 1 ]; then
  ./benchstat base=base.txt head=head.txt
else
  echo "The base revision has no benchmarks; showing head only."
  echo
  ./benchstat head=head.txt
fi
