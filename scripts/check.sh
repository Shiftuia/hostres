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

# Fetch modules up front, quietly: in a fresh toolchain container the first `go run`
# would print "go: downloading ...", which the output-sensitive steps below treat as warnings.
go mod download

# First, so a schema change without a version decision fails before any slow step.
make -s check-contract-manifest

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

DOCCHECK_VERSION=v2.0.0

# Documentation layout, budgets, references and comment rules (AGENTS.md),
# plus every open change previewed: archived in a scratch copy and checked,
# so a delta that would break the specs fails here and not at its merge.
GOPRIVATE='github.com/Shiftuia/*' go run "github.com/Shiftuia/doccheck/v2@$DOCCHECK_VERSION"

go vet ./...
GOOS=darwin go build ./client/... ./clock/...
golangci-lint run
go test -race ./... | python3 -I scripts/check-test-time.py
python3 -I scripts/check-contracts.py .
