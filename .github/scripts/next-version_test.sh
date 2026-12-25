#!/usr/bin/env bash
# Tests next-version.sh against throwaway git repositories. Run it directly; it needs nothing but bash and git.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/next-version.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# Keep the developer's own git settings (signing, hooks, templates) out of the test.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com

# new_repo starts an empty repository and makes it the current directory.
new_repo() {
  local dir
  dir=$(mktemp -d "$work/XXXXXX")
  git init -q "$dir"
  cd "$dir"
}

# commit adds an empty commit with the given message.
commit() { git commit -q --allow-empty -m "$1"; }

# expect compares the version for the current commit with the wanted one.
#   $1 - wanted output
#   $2 - what is being tested
expect() {
  local got
  got=$("$script")
  if [[ $got == "$1" ]]; then
    echo "ok    $2"
  else
    echo "FAIL  $2: want '$1', got '$got'"
    failures=$((failures + 1))
  fi
}

# expect_after checks the version that one commit on top of v1.2.3 leads to.
#   $1 - wanted output
#   $2 - commit message
expect_after() {
  new_repo
  commit "feat!: before the release, must not count"
  git tag v1.2.3
  commit "$2"
  expect "$1" "${2//$'\n'/ | }"
}

expect_after v2.0.0 'feat!: x'
expect_after v2.0.0 'fix!: x'
expect_after v2.0.0 'feat(api)!: x'
expect_after v2.0.0 $'fix: x\n\nSome text.\n\nBREAKING CHANGE: the header moved'
expect_after v2.0.0 $'fix: x\n\nBREAKING-CHANGE: the header moved'
expect_after v2.0.0 'BREAKING CHANGE: x'
expect_after v1.3.0 'feat: x'
expect_after v1.3.0 'feat(scope): x'
expect_after v1.2.4 'fix: x'
expect_after v1.2.4 'fix(scope): x'
expect_after v1.2.4 'Minor readme changes'
expect_after v1.2.4 'feature: not the feat type'
expect_after v1.2.4 'fix: say wow!: loudly'
expect_after v1.2.4 $'docs: x\n\nfeat: only mentioned in the body'
expect_after v1.2.4 $'docs: x\n\nThis is not a BREAKING CHANGE: just prose'

new_repo
commit 'initial commit'
expect v0.0.1 'no tag yet'

new_repo
commit 'feat: a'
git tag v1.2.3
expect v1.2.3 'the commit is already tagged (re-run)'

new_repo
commit 'feat: a'
git tag -a v1.9.0 -m 'Release v1.9.0'
commit 'fix: b'
commit 'feat: c'
commit 'docs: d'
expect v1.10.0 'the biggest change wins, whatever its position'

new_repo
commit 'feat: a'
git tag v1.2.3
commit 'fix: b'
git tag nightly
git tag v1.2.4-rc1
expect v1.2.4 'other tags are ignored'

new_repo
commit 'feat: a'
git tag v1.10.0
commit 'fix: b'
git tag v1.9.1
commit 'fix: c'
expect v1.10.1 'the highest tag counts, not the nearest'

new_repo
commit 'feat: a'
git tag v1.2.3
commit 'fix: b'
for tag in v1 v1.3 v1.3.0.1 v1.3.0-rc1 v1.3.0+build v1.3.x v01.3.0 1.3.0 xv1.3.0; do git tag "$tag"; done
expect v1.2.4 'tags that are not exactly vX.Y.Z are ignored, on this commit'
commit 'fix: c'
expect v1.2.4 'tags that are not exactly vX.Y.Z are ignored, on an older commit'

new_repo
commit 'feat: a'
git tag v1.2.3
git checkout -q -b hotfix
commit 'fix: b'
git tag v1.2.4
git checkout -q -
commit 'fix: c'
expect v1.2.4 'tags of unmerged branches are ignored (release.yml refuses the clash)'

new_repo
commit 'feat: a'
git tag v0.1.1
git checkout -q -b topic
commit 'feat: on a branch'
git checkout -q -
commit 'fix: on main'
git merge -q --no-ff -m 'Merge pull request #1 from topic' topic
expect v0.2.0 'commits of a merged branch count'

exit $((failures > 0))
