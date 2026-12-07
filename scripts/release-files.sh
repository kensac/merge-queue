#!/usr/bin/env bash
# Writes release/ for a version: the source digest, the version, and the
# checksum of each release binary, built exactly as .goreleaser.yaml builds
# them. Commit the result in the release pull request, then tag its merge.
#
#   scripts/release-files.sh v2.0.0          write release/
#   scripts/release-files.sh --check         rebuild and compare with release/
set -euo pipefail
cd "$(dirname "$0")/.."

targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64)

sha() {
  if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

build() {
  local version=$1 out=$2
  for target in "${targets[@]}"; do
    local os=${target%/*} arch=${target#*/} name="merge-queue_${target%/*}_${target#*/}"
    [ "$os" = windows ] && name="$name.exe"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false \
      -ldflags "-s -w -buildid= -X main.version=$version" -o "$out/$name" ./cmd/merge-queue
  done
  (cd "$out" && sha merge-queue_* | LC_ALL=C sort -k2)
}

case "${1:-}" in
  --check)
    [ -f release/VERSION ] || { echo "release/ is empty: nothing to check"; exit 0; }
    if [ "$(scripts/source-digest.sh)" != "$(cat release/source.sha256)" ]; then
      echo "The source has changed since $(cat release/VERSION): the action builds it from source"
      exit 0
    fi
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    if ! diff <(build "$(cat release/VERSION)" "$out") release/checksums.txt; then
      echo "::error::release/checksums.txt does not match a rebuild of this source"
      exit 1
    fi
    echo "release/checksums.txt matches a rebuild of $(cat release/VERSION)"
    ;;
  v*)
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    mkdir -p release
    build "$1" "$out" > release/checksums.txt
    scripts/source-digest.sh > release/source.sha256
    echo "$1" > release/VERSION
    cat release/checksums.txt
    ;;
  *)
    echo "usage: $0 vX.Y.Z | --check" >&2
    exit 2
    ;;
esac
