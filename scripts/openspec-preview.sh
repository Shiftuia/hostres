#!/usr/bin/env bash
# Archives one OpenSpec change in a scratch copy of openspec/ and checks what the archive would leave: strict
# validation, the capability specs' byte budget and requirement length. Run it after writing a delta and before
# writing code, so a change that would break the specs' budget fails at the proposal.
set -euo pipefail

change="${1:-}"
if [[ -z "$change" || $# -ne 1 ]]; then
  echo "usage: scripts/openspec-preview.sh <change-id>" >&2
  exit 2
fi
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [[ ! -d "$repo/openspec/changes/$change" ]]; then
  echo "openspec-preview: no change folder openspec/changes/$change" >&2
  exit 2
fi
command -v openspec >/dev/null || { echo "FAIL: the openspec CLI is required on PATH" >&2; exit 1; }

work="$(mktemp -d "${TMPDIR:-/tmp}/openspec-preview.XXXXXX")"
trap 'rm -rf "$work"' EXIT
cp -R "$repo/openspec" "$work/openspec"

if ! out="$(cd "$work" && openspec archive -y "$change" 2>&1)"; then
  printf '%s\n' "$out" >&2
  echo "FAIL: openspec archive $change" >&2
  exit 1
fi
if ! out="$(cd "$work" && openspec validate --all --strict --no-interactive 2>&1)"; then
  printf '%s\n' "$out" >&2
  echo "FAIL: the archived specs do not validate" >&2
  exit 1
fi
(cd "$repo" && go run ./tools/doccheck -openspec "$work")
echo "openspec-preview: $change archives cleanly"
