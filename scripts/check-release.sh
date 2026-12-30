#!/usr/bin/env bash
# Fails unless a release tag may be published: the tag is "v" + the chart's
# version and appVersion, docs/releases has notes for the version, and the tagged
# commit is on the main branch.
#
# Usage: check-release.sh <tag> <commit> [main-ref]
set -euo pipefail

tag="${1:?tag}"
commit="${2:?commit}"
main="${3:-origin/main}"
chart="$(dirname "$0")/../charts/onp/Chart.yaml"

field() { sed -n "s/^$1: *\"\{0,1\}\([^\" ]*\).*/\1/p" "$chart"; }

for name in version appVersion; do
  value="$(field "$name")"
  if [ "$tag" != "v$value" ]; then
    echo "::error::Tag $tag does not match $name \"$value\" in charts/onp/Chart.yaml." >&2
    exit 1
  fi
done

notes="docs/releases/${tag#v}.md"
if [ ! -s "$(dirname "$0")/../$notes" ]; then
  echo "::error::Release notes $notes are missing." >&2
  exit 1
fi

if ! git merge-base --is-ancestor "$commit" "$main"; then
  echo "::error::Commit $commit of tag $tag is not on $main." >&2
  exit 1
fi
