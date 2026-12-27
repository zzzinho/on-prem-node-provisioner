#!/usr/bin/env bash
# Prints "true" if the OCI reference is already in the registry, "false" if not,
# so that a re-run of a release never overwrites what an earlier run pushed.
# Any other answer from the registry (authorization, network) is a failure.
#
# With a revision, an existing image must carry that commit in its
# org.opencontainers.image.revision label; otherwise the script fails.
#
# Usage: check-published.sh <ref> [revision]
set -euo pipefail

ref="${1:?ref}"
revision="${2:-}"
errors="$(mktemp)"
trap 'rm -f "$errors"' EXIT

if ! docker buildx imagetools inspect "$ref" >/dev/null 2>"$errors"; then
  if grep -qF "$ref: not found" "$errors"; then
    echo false
    exit 0
  fi
  cat "$errors" >&2
  exit 1
fi

if [ -n "$revision" ]; then
  image="$(docker buildx imagetools inspect "$ref" --format '{{json .Image}}')"
  if ! jq -e --arg want "$revision" \
    '[.. | objects | .Labels? // empty | ."org.opencontainers.image.revision"]
     | length > 0 and all(. == $want)' <<<"$image" >/dev/null; then
    echo "::error::$ref already exists and was not built from $revision. Release a new version." >&2
    exit 1
  fi
fi

echo true
