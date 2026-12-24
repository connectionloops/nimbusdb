#!/usr/bin/env bash
# Prints the version to release from the current commit.
#
# The commits since the latest vX.Y.Z tag decide (https://www.conventionalcommits.org):
#   major   a "!" before the colon ("fix!:", "feat(api)!:") or a "BREAKING CHANGE:" footer
#   minor   "feat:" or "feat(scope):"
#   patch   everything else
#
# A commit that already carries a version tag gets that version again. This is what makes it safe to re-run
# a release that failed after its tag was pushed.
set -euo pipefail

tags=(--match 'v[0-9]*.[0-9]*.[0-9]*' --exclude '*-*')

if current=$(git describe --tags --exact-match "${tags[@]}" 2>/dev/null); then
  echo "$current"
  exit
fi

if latest=$(git describe --tags --abbrev=0 "${tags[@]}" 2>/dev/null); then
  range="$latest..HEAD"
else
  latest=v0.0.0
  range=HEAD
fi

subjects=$(git log --format=%s "$range")
bodies=$(git log --format=%b "$range")
IFS=. read -r major minor patch <<<"${latest#v}"

type='^[a-zA-Z]+(\([^)]*\))?' # "feat" or "feat(scope)"
if grep -qE "$type!:" <<<"$subjects" || grep -qE '^BREAKING[ -]CHANGE:' <<<"$subjects"$'\n'"$bodies"; then
  echo "v$((major + 1)).0.0"
elif grep -qE '^feat(\([^)]*\))?:' <<<"$subjects"; then
  echo "v$major.$((minor + 1)).0"
else
  echo "v$major.$minor.$((patch + 1))"
fi
