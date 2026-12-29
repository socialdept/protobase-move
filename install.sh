#!/bin/sh
# Installs protobase-move from the latest release of socialdept/protobase-move,
# after checking it against the release's SHA256SUMS.
#
#   curl -fsSL https://github.com/socialdept/protobase-move/releases/latest/download/install.sh | sh
#
# PROTOBASE_MOVE_VERSION picks a release (v0.1.0), PROTOBASE_MOVE_DIR the
# directory it goes in (/usr/local/bin).
set -eu

repo=socialdept/protobase-move
dir=${PROTOBASE_MOVE_DIR:-/usr/local/bin}

case $(uname -s) in
    Linux) ;;
    *) echo "protobase-move runs on Linux only." >&2; exit 1 ;;
esac

case $(uname -m) in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) echo "No protobase-move build for $(uname -m)." >&2; exit 1 ;;
esac

if [ -n "${PROTOBASE_MOVE_VERSION:-}" ]; then
    base="https://github.com/$repo/releases/download/$PROTOBASE_MOVE_VERSION"
else
    base="https://github.com/$repo/releases/latest/download"
fi

name="protobase-move-linux-$arch"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -fsSL "$base/$name" -o "$tmp/$name"
curl -fsSL "$base/SHA256SUMS" -o "$tmp/SHA256SUMS"

(cd "$tmp" && grep " $name\$" SHA256SUMS | sha256sum -c - >/dev/null) || {
    echo "The download does not match SHA256SUMS. Nothing was installed." >&2
    exit 1
}

install -m 755 "$tmp/$name" "$dir/protobase-move"
echo "Installed $("$dir/protobase-move" version) at $dir/protobase-move"
