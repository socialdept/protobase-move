#!/usr/bin/env bash
# Releases protobase-move. Pushing the tag starts .github/workflows/release.yml,
# which tests, builds and publishes the GitHub release.
#
#   scripts/release.sh v0.1.0             # tests and builds locally, tags nothing
#   scripts/release.sh v0.1.0 --execute   # also tags main and pushes the tag
set -euo pipefail

cd "$(dirname "$0")/.."

tag=${1:-}
execute=false
[[ ${2:-} == --execute ]] && execute=true

if [[ ! $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "Give the version as vMAJOR.MINOR.PATCH, such as v0.1.0." >&2
    exit 1
fi
if [[ -n $(git status --porcelain) ]]; then
    echo "The working tree has uncommitted changes. Commit them first." >&2
    exit 1
fi
if [[ $(git branch --show-current) != main ]]; then
    echo "Releases are cut from main." >&2
    exit 1
fi
if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
    echo "$tag already exists." >&2
    exit 1
fi

echo "Testing"
go test ./... >/dev/null
scripts/build.sh "$tag"

if ! $execute; then
    echo "Built in dist/$tag. Nothing was tagged. Run again with --execute to tag $(git rev-parse --short HEAD) as $tag and push it."
    exit 0
fi

git tag -a "$tag" -m "Release $tag"
git push github "$tag"
echo "Pushed $tag. The release workflow builds and publishes it."
