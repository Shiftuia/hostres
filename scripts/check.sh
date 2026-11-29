#!/usr/bin/env bash
set -euo pipefail

check_start=$SECONDS
warn_check_time() {
  local elapsed=$((SECONDS - check_start))
  if (( elapsed > 180 )); then
    printf 'WARNING: make check took %ds (target at most 180s)\n' "$elapsed" >&2
  fi
}
trap warn_check_time EXIT

gen_out="$(make -s contracts 2>&1)"
if [[ -n "$gen_out" ]]; then
  printf '%s\n' "$gen_out" >&2
  echo "FAIL: make contracts produced warnings or unexpected output" >&2
  exit 1
fi
git diff --exit-code contractv1/

qgen_out="$(make -s queries 2>&1)"
if [[ -n "$qgen_out" ]]; then
  printf '%s\n' "$qgen_out" >&2
  echo "FAIL: make queries produced warnings or unexpected output" >&2
  exit 1
fi
git diff --exit-code store/

# Docs cleanup gates: no archive references in live docs, and <= 4096 bytes for one-page docs.
for doc in docs/SPEC.md docs/ARCHITECTURE.md docs/INVARIANTS.md AGENTS.md; do
  if [[ ! -f "$doc" ]]; then
    echo "FAIL: missing required doc $doc" >&2
    exit 1
  fi
  if grep -Fq "docs/archive" "$doc"; then
    echo "FAIL: $doc must not reference docs/archive/" >&2
    exit 1
  fi
  if [[ "$doc" == docs/* ]] && grep -Fq "(archive/" "$doc"; then
    echo "FAIL: $doc must not link to archive/" >&2
    exit 1
  fi
done
for onepage in docs/INVARIANTS.md AGENTS.md; do
  size="$(wc -c < "$onepage")"
  if (( size > 4096 )); then
    echo "FAIL: $onepage is ${size} bytes (max 4096)" >&2
    exit 1
  fi
done

go vet ./...
GOOS=darwin go build ./client/... ./clock/...
golangci-lint run
make -C acceptance/step4 check | python3 -I scripts/check-test-time.py
go test -race ./... | python3 -I scripts/check-test-time.py
python3 -I scripts/check-contracts.py .
