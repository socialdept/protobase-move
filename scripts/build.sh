#!/usr/bin/env bash
# Builds protobase-move for Linux amd64 and arm64 into dist/<version>, with
# install.sh and SHA256SUMS beside them. The release workflow runs this, and
# so does scripts/release.sh for a local dry run.
#
#   scripts/build.sh v0.1.0
set -euo pipefail

cd "$(dirname "$0")/.."

version=${1:?Give the version, such as v0.1.0}
out="dist/$version"
rm -rf "$out"
mkdir -p "$out"

for arch in amd64 arm64; do
    echo "Building protobase-move for linux/$arch"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X github.com/socialdept/protobase-move/internal/version.Version=$version" \
        -o "$out/protobase-move-linux-$arch" .
done
cp install.sh "$out/install.sh"

if command -v sha256sum >/dev/null; then
    sum() { sha256sum "$@"; }
else
    sum() { shasum -a 256 "$@"; }
fi
(cd "$out" && sum protobase-move-linux-amd64 protobase-move-linux-arm64 install.sh >SHA256SUMS)
cat "$out/SHA256SUMS"
