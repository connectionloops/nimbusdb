#!/usr/bin/env bash
# Tests check-links.sh against a throwaway git repository. Run it directly; it needs nothing but bash, awk and git.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/check-links.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# Keep the developer's own git settings out of the test.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
git init -q "$work"
cd "$work"
mkdir docs
echo 'ignored.md' >.gitignore
echo '# Ignored' >ignored.md
echo 'package main' >main.go
cat >docs/api.md <<'END'
# The API
## 2. and 3. `type`: what's new?
## Same
## Same
## Same-1
## See [the code](../main.go)
```bash
# Not a heading
```
END

# expect checks README.md with the given content, which starts on line 3.
#   $1 - part of the wanted message, or nothing if the content is correct
#   $2 - what is being tested
#   $3 - content of README.md
expect() {
  local got status=0
  printf '# Read me\n\n%s\n' "$3" >README.md
  got=$("$script" 2>&1) || status=$?
  if [[ -z $1 && $status -eq 0 && -z $got ]] || [[ -n $1 && $status -eq 1 && $got == "README.md:$1" ]]; then
    echo "ok    $2"
  else
    echo "FAIL  $2: want '${1:-no message}', got exit code $status and '$got'"
    failures=$((failures + 1))
  fi
}

no_file='no such file in the repository'
no_heading='no such heading in docs/api.md'

expect '' 'a file, a directory and the same file' '[a](docs/api.md) [b](docs/) [c](./main.go) [d](#read-me)'
expect '' 'punctuation in a heading' '[a](docs/api.md#2-and-3-type-whats-new)'
expect '' 'repeated headings' '[a](docs/api.md#same) [b](docs/api.md#same-1) [c](docs/api.md#same-1-1)'
expect '' 'a link in a heading' '[a](docs/api.md#see-the-code)'
expect '' 'a line of a source file' '[a](main.go#L1)'
expect '' 'other sites' '[a](https://example.com/x#y) [b](mailto:test@example.com)'
expect '' 'code blocks and code spans' $'`[a](/x)` ``[b](`/x)``\n\n```\n[c](/x)\n```\n\n~~~~\n~~~\n[d](/x)\n~~~~'

expect '3: /docs/api.md: starts with /, write it relative to this file' 'a link from the root' '[a](/docs/api.md)'
expect "3: docs/gone.md: $no_file" 'a missing file' '[a](docs/gone.md)'
expect "3: docs/API.md: $no_file" 'a file in the wrong case' '[a](docs/API.md)'
expect "3: ignored.md: $no_file" 'a file that git ignores' '[a](ignored.md)'
expect "3: ../README.md: $no_file" 'a file outside the repository' '[a](../README.md)'
expect "3: docs/api.md#gone: $no_heading" 'a missing heading' '[a](docs/api.md#gone)'
expect "3: docs/api.md#same-3: $no_heading" 'one repeated heading too many' '[a](docs/api.md#same-3)'
expect "3: docs/api.md#Same: $no_heading" 'a heading in the wrong case' '[a](docs/api.md#Same)'
expect "3: docs/api.md#not-a-heading: $no_heading" 'a comment in a code block' '[a](docs/api.md#not-a-heading)'
expect "4: gone.md: $no_file" 'code as the text, over two lines' $'a `b` [`c`\nd](gone.md)'
expect "7: gone.md: $no_file" 'a link after a code block' $'```\nx\n```\n\n[a](gone.md)'
expect "3: gone.png: $no_file" 'an image in HTML' '<img src="gone.png">'
expect "4: gone.md: $no_file" 'a link with its target elsewhere' $'[a]: main.go\n[b]: gone.md'

exit $((failures > 0))
