#!/usr/bin/env bash
set -euo pipefail

make contracts
git diff --exit-code contractv1/
go vet ./...
golangci-lint run
go test ./...
python3 -I scripts/check-contracts.py .
