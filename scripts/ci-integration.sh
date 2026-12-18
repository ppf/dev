#!/usr/bin/env bash
# Runs one part of the CI integration tests: "others" (every integration package but the big one) or "shard <i> <n>".
# A shard takes the tests of the big package whose index in the sorted list is i mod n; the parts must cover each test once.
set -euo pipefail

big=github.com/ppf/dev/internal/integration
part=${1:?usage: ci-integration.sh others | shard <i> <n>}

base=$(go list -f '{{.ImportPath}} {{.TestGoFiles}} {{.XTestGoFiles}}' ./... | LC_ALL=C sort)
tagged=$(go list -tags integration -f '{{.ImportPath}} {{.TestGoFiles}} {{.XTestGoFiles}}' ./... | LC_ALL=C sort)
selected=$(LC_ALL=C comm -13 <(printf '%s\n' "$base") <(printf '%s\n' "$tagged") | awk '{print $1}')
test -n "$selected"
grep -qxF "$big" <<<"$selected" || { echo "$big is not an integration package"; exit 1; }

case "$part" in
matrix)
  # The workflow's matrix must list "others" and shards 0..n-1 of one n, each once
  line=$(grep -E '^ +args: \[' .github/workflows/ci.yml)
  parts=$(grep -oE 'others|shard [0-9]+ [0-9]+' <<<"$line")
  n=$(grep -oE 'shard [0-9]+ [0-9]+' <<<"$parts" | awk '{print $3}' | sort -u)
  [ "$(grep -c . <<<"$n")" = 1 ] || { echo "shards disagree on the count"; exit 1; }
  want=$(printf 'others\n'; for k in $(seq 0 $((n - 1))); do echo "shard $k $n"; done)
  [ "$(sort <<<"$parts")" = "$(sort <<<"$want")" ] || { echo "matrix is not others + shards 0..$((n - 1)) of $n: $line"; exit 1; }
  ;;
others)
  others=()
  while IFS= read -r pkg; do
    [ "$pkg" = "$big" ] || others+=("$pkg")
  done <<<"$selected"
  test "${#others[@]}" -gt 0
  exec go test -tags integration -count=1 -timeout 15m -v "${others[@]}"
  ;;
shard)
  i=${2:?shard index}
  n=${3:?shard count}
  all=$(go test -tags integration -list '^Test' "$big" | grep '^Test' | LC_ALL=C sort)
  test -n "$all"
  [ "$(uniq -d <<<"$all")" = "" ] || { echo "duplicate test names"; exit 1; }
  pick() { awk -v i="$1" -v n="$n" '(NR - 1) % n == i' <<<"$all"; }
  # Partition check: the shards together are every test, each in exactly one
  union=$(for k in $(seq 0 $((n - 1))); do pick "$k"; done | LC_ALL=C sort)
  [ "$union" = "$all" ] || { echo "shards do not cover the tests exactly once"; diff <(echo "$all") <(echo "$union") || true; exit 1; }
  mine=$(pick "$i")
  want=$(grep -c . <<<"$mine")
  test "$want" -gt 0
  regex="^($(paste -sd'|' - <<<"$mine"))\$"
  out=$(mktemp)
  trap 'rm -f "$out"' EXIT
  go test -tags integration -count=1 -timeout 15m -v -run "$regex" "$big" 2>&1 | tee "$out"
  # -run must have matched every test of the shard (a top-level result line per test)
  got=$(grep -cE '^--- (PASS|FAIL|SKIP): Test[^/ ]* ' "$out" || true)
  [ "$got" = "$want" ] || { echo "shard $i ran $got tests, expected $want"; exit 1; }
  echo "shard $i: $got of $(grep -c . <<<"$all") tests"
  ;;
*)
  echo "unknown part $part"
  exit 1
  ;;
esac
