#!/usr/bin/env bash
# Prints the version to release from the current commit.
#
# The commits since the highest vX.Y.Z tag in the history of this commit decide (https://www.conventionalcommits.org):
#   major   a "!" before the colon ("fix!:", "feat(api)!:") or a "BREAKING CHANGE:" footer
#   minor   "feat:" or "feat(scope):"
#   patch   everything else
#
# A commit that already carries a version tag gets that version again. This is what makes it safe to re-run
# a release that failed after its tag was pushed.
set -euo pipefail

# highest_tag prints the highest tag that is exactly vX.Y.Z, or nothing. Tags such as v1.2, v1.2.3-rc1 and v1.2.3.4
# do not count.
#   $@ - options for git tag that limit which tags are considered
highest_tag() {
  local number='(0|[1-9][0-9]*)' tags
  tags=$(git tag --sort=-version:refname "$@" | sed -nE "/^v$number\.$number\.$number\$/p")
  echo "${tags%%$'\n'*}"
}

current=$(highest_tag --points-at HEAD)
if [[ -n $current ]]; then
  echo "$current"
  exit
fi

latest=$(highest_tag --merged HEAD)
range=${latest:+$latest..}HEAD
latest=${latest:-v0.0.0}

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
