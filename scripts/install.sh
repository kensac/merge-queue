#!/usr/bin/env bash
# Puts the merge-queue binary for this runner in $RUNNER_TEMP/merge-queue/bin,
# and its path in the step's `bin` output.
#
# When this checkout of the action is exactly a release's source (its digest
# matches release/source.sha256), the release's binary for this runner is
# downloaded and checked against release/checksums.txt from this same
# checkout, so nothing fetched is trusted beyond the pinned commit. Otherwise
# (a branch, or a commit after the release) it prints build=true, and the
# action builds the binary from this checkout instead.
#
# Its `version` output is the release's version when this checkout is that
# release's source, and "dev" otherwise: a build of exactly a release's
# source is that release, as when the download is not yet published or
# fails.
#
# Inputs: ACTION_PATH (this checkout), RUNNER_OS, RUNNER_ARCH, RUNNER_TEMP,
# RELEASE_REPOSITORY (owner/name the releases live in), GITHUB_OUTPUT.
set -euo pipefail
cd "$ACTION_PATH"

out="$RUNNER_TEMP/merge-queue/bin"
mkdir -p "$out"
exe=merge-queue
if [ "$RUNNER_OS" = Windows ]; then exe=merge-queue.exe; fi
echo "bin=$out/$exe" >> "$GITHUB_OUTPUT"
echo "version=dev" >> "$GITHUB_OUTPUT"

build() {
  echo "$1; building from source"
  echo "build=true" >> "$GITHUB_OUTPUT"
  exit 0
}

[ -f release/VERSION ] || build "No release is recorded in this checkout"
version=$(cat release/VERSION)
[ "$(scripts/source-digest.sh)" = "$(cat release/source.sha256)" ] ||
  build "This checkout's source differs from $version's"
echo "version=$version" >> "$GITHUB_OUTPUT"

case "$RUNNER_OS" in
  Linux) os=linux ;;
  macOS) os=darwin ;;
  Windows) os=windows ;;
  *) build "No release binary for $RUNNER_OS" ;;
esac
case "$RUNNER_ARCH" in
  X64) arch=amd64 ;;
  ARM64) arch=arm64 ;;
  *) build "No release binary for $RUNNER_ARCH" ;;
esac
name="merge-queue_${os}_${arch}"
if [ "$os" = windows ]; then name="$name.exe"; fi
expected=$(awk -v name="$name" '$2 == name { print $1 }' release/checksums.txt)
[ -n "$expected" ] || build "release/checksums.txt has no $name"

url="https://github.com/$RELEASE_REPOSITORY/releases/download/$version/$name"
# The download is bounded, and the build is the fallback. One attempt may
# take a minute, many times what a binary of a few megabytes needs on a
# runner; curl retries a transient failure three times, two seconds apart, as
# long as a blip lasts. At worst that is four attempts, about four minutes,
# which with the build still fits the ten minutes the example workflow
# gives its command job, the shortest of its timeouts.
download_attempt_seconds=60
download_retries=3
download_retry_delay_seconds=2
# HTTPS only, redirects included: the release redirects to its asset host.
if ! curl --fail --silent --show-error --location --proto '=https' \
  --retry "$download_retries" --retry-delay "$download_retry_delay_seconds" \
  --max-time "$download_attempt_seconds" --output "$out/$exe" "$url"; then
  build "Could not download $url"
fi
# Read from stdin: given a path with a backslash, as on Windows, sha256sum
# escapes the name and puts a backslash before the digest.
if command -v sha256sum >/dev/null; then
  actual=$(sha256sum < "$out/$exe" | cut -d' ' -f1)
else
  actual=$(shasum -a 256 < "$out/$exe" | cut -d' ' -f1)
fi
if [ "$actual" != "$expected" ]; then
  rm -f "$out/$exe"
  echo "::error::$url has SHA-256 $actual, but release/checksums.txt at this commit says $expected"
  exit 1
fi
chmod +x "$out/$exe"
echo "Using $name from $version, SHA-256 $actual"
