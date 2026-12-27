#!/usr/bin/env bash
# Writes release/ for a version: the source digest, the version, and the
# checksum of each release binary, built exactly as .goreleaser.yaml builds
# them. A release that is not a pre-release also becomes the one the
# documented setup pins (README.md, examples/merge-queue.yml). Commit the
# result in the release pull request, then tag its merge.
#
#   scripts/release-files.sh v2.0.0          write release/, pin the docs to it
#   scripts/release-files.sh --check         rebuild and compare with release/
set -euo pipefail
cd "$(dirname "$0")/.."

# The targets and the build flags below are .goreleaser.yaml's; a test
# (internal/setupcheck) fails when they differ.
targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64)

sha() {
  if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

build() {
  local version=$1 out=$2 toolchain
  # The toolchain go.mod names, as CI and the release build with: a newer
  # local Go would otherwise build other bytes, and checksums the release
  # refuses.
  toolchain="go$(go list -m -f '{{.GoVersion}}')"
  for target in "${targets[@]}"; do
    local os=${target%/*} arch=${target#*/} name="merge-queue_${target%/*}_${target#*/}"
    [ "$os" = windows ] && name="$name.exe"
    GOTOOLCHAIN=$toolchain CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false \
      -ldflags "-s -w -buildid= -X main.version=$version" -o "$out/$name" ./cmd/merge-queue
  done
  (cd "$out" && sha merge-queue_* | LC_ALL=C sort -k2)
}

usage() {
  echo "usage: $0 vX.Y.Z[-suffix] | --check" >&2
  exit 2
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
    # Its own command, not a process substitution: a build that fails stops
    # the script here, and is not reported as checksums that differ.
    build "$(cat release/VERSION)" "$out" > "$out/checksums.txt"
    if ! diff "$out/checksums.txt" release/checksums.txt; then
      echo "::error::release/checksums.txt does not match a rebuild of this source"
      exit 1
    fi
    echo "release/checksums.txt matches a rebuild of $(cat release/VERSION)"
    ;;
  v*)
    # The version goes into release/VERSION, the binaries and, through sed,
    # the documented setup: only a semantic version, with or without a
    # pre-release suffix, is one.
    [[ $1 =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || usage
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    mkdir -p release
    # The pins first: the binary embeds examples/merge-queue.yml, so the
    # checksums and the digest are of the source as it is committed.
    if [[ $1 != *-* ]]; then
      for doc in README.md examples/merge-queue.yml; do
        sed -E -i.bak -e "s|(kensac/merge-queue@[^ ]+ # )v[^ \`]+|\1$1|g" \
          -e "s|(cmd/merge-queue@)v[^ \`]+|\1$1|g" "$doc"
        rm "$doc.bak"
      done
    fi
    build "$1" "$out" > release/checksums.txt
    scripts/source-digest.sh > release/source.sha256
    echo "$1" > release/VERSION
    cat release/checksums.txt
    ;;
  *)
    usage
    ;;
esac
