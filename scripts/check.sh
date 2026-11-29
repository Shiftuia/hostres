#!/usr/bin/env bash
set -euo pipefail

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

go vet ./...
GOOS=darwin go build ./client/... ./clock/...
golangci-lint run
make -C acceptance/step4 check
go test -race ./...
python3 -I scripts/check-contracts.py .
