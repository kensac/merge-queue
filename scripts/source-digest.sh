#!/usr/bin/env bash
# Prints one digest of everything that goes into the binary: go.mod, go.sum
# and every non-test Go file under cmd/ and internal/. The action compares it
# with release/source.sha256 to tell whether a released binary was built from
# exactly this source. Run from the repository's root.
set -euo pipefail

sha() {
  if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

{
  echo go.mod
  echo go.sum
  find cmd internal -type f -name '*.go' ! -name '*_test.go'
} | LC_ALL=C sort | while IFS= read -r path; do
  printf '%s  %s\n' "$(sha "$path" | cut -d' ' -f1)" "$path"
done | sha | cut -d' ' -f1
