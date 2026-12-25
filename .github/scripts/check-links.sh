#!/usr/bin/env bash
# Checks the links between the files of this repository in all Markdown files. Run it anywhere inside the repository.
#
# A link must be relative to the file it is in: GitHub resolves "/devdocs/api.md" from the root of the repository, but
# editors take it for the root of the disk. The file must exist in the repository, spelled exactly like this, and the
# heading after "#" must exist in that file. Links to other sites are not checked, and neither is anything in code.
#
# Headings must be written with "#". In a heading that a link points to, only ASCII letters are supported.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

# The files as git sees them, not as the disk does: a link to an ignored file, or one in the wrong case on macOS, works
# on this machine only. New files count before they are added, deleted ones do not.
files=$(git -c core.quotePath=false ls-files --cached --others --exclude-standard | sort -u |
  while IFS= read -r file; do if [[ -e $file ]]; then echo "$file"; fi; done)

# LC_ALL=C makes every awk count bytes.
LC_ALL=C awk '
  # fail reports one bad link.
  function fail(file, line, target, reason) {
    printf "%s:%d: %s: %s\n", file, line, target, reason > "/dev/stderr"
    failed = 1
  }

  # without_code removes code spans: text between two runs of the same number of backticks. Line breaks stay.
  function without_code(text,    out, run, rest, end) {
    out = ""
    while (match(text, /`+/)) {
      out = out substr(text, 1, RSTART - 1)
      run = substr(text, RSTART, RLENGTH)
      text = substr(text, RSTART + RLENGTH)
      rest = text; end = 0
      while (match(rest, /`+/)) {
        if (RLENGTH == length(run)) { end = length(text) - length(rest) + RSTART; break }
        rest = substr(rest, RSTART + RLENGTH)
      }
      if (end) {
        run = substr(text, 1, end - 1); gsub(/[^\n]/, "", run)
        out = out run
        text = substr(text, end + RLENGTH)
      }
    }
    return out text
  }

  # anchor returns the id GitHub gives to a heading: lower case, spaces become hyphens, punctuation goes.
  function anchor(heading) {
    gsub(/`/, "", heading)
    while (match(heading, /\]\([^)]*\)/)) heading = substr(heading, 1, RSTART) substr(heading, RSTART + RLENGTH)
    heading = tolower(heading)
    gsub(/[^a-z0-9_ \200-\377-]/, "", heading)
    gsub(/ /, "-", heading)
    return heading
  }

  # add_heading remembers the id of a heading. A repeated one gets the first free suffix: -1, -2 and so on.
  function add_heading(file, heading,    id, base) {
    sub(/^ *#+[ \t]+/, "", heading); sub(/[ \t]+#*[ \t]*$/, "", heading)
    id = base = anchor(heading)
    while ((file, id) in headings) id = base "-" (++repeated[file, base])
    headings[file, id] = 1
  }

  # add_link remembers a link, to be checked when all headings are known.
  function add_link(file, line, target) {
    sub(/^[ \t\n]+/, "", target)
    if (target ~ /^</) { sub(/^</, "", target); sub(/>.*/, "", target) } else sub(/[ \t\n].*/, "", target)
    links++; from[links] = file; at[links] = line; to[links] = target
  }

  # end_paragraph collects the links of the lines read so far. A code span can go over several of them.
  function end_paragraph(    text, line, before) {
    text = without_code(paragraph); line = first; paragraph = ""
    while (match(text, /\]\([^)]*\)|(href|src)="[^"]*"|(^|\n) ? ? ?\[[^]\n]+\]:[ \t]*[^ \t\n]+/)) {
      before = substr(text, 1, RSTART); line += gsub(/\n/, "", before)
      before = substr(text, RSTART, RLENGTH); text = substr(text, RSTART + RLENGTH)
      if (before ~ /^\]\(/) add_link(name, line, substr(before, 3, length(before) - 3))
      else if (before ~ /^(href|src)=/) add_link(name, line, substr(before, index(before, "\"") + 1, length(before) - index(before, "\"") - 1))
      else { sub(/^\n? *\[[^]]+\]:/, "", before); add_link(name, line, before); before = "" }
      line += gsub(/\n/, "", before)
    }
  }

  # resolve turns a target into a path from the root of the repository. The result is "" for the root itself.
  function resolve(file, target,    parts, n, i, depth, path) {
    sub(/[^\/]*$/, "", file)
    n = split(file target, parts, "/"); depth = 0
    for (i = 1; i <= n; i++) {
      if (parts[i] == "" || parts[i] == ".") continue
      if (parts[i] == "..") { if (--depth < 0) return ".." } else stack[++depth] = parts[i]
    }
    path = ""
    for (i = 1; i <= depth; i++) path = path (i > 1 ? "/" : "") stack[i]
    return path
  }

  # check judges one link.
  function check(file, line, target,    path, id, hash) {
    if (target ~ /^\//) { fail(file, line, target, "starts with /, write it relative to this file"); return }
    if (target ~ /^[A-Za-z][A-Za-z0-9+.-]*:/) return
    hash = index(target, "#"); id = ""; path = target
    if (hash) { path = substr(target, 1, hash - 1); id = substr(target, hash + 1) }
    path = path == "" && hash ? file : resolve(file, path)
    if (target == "" || path != "" && !(path in exists)) { fail(file, line, target, "no such file in the repository"); return }
    if (!hash || path !~ /\.md$/ && id ~ /^L[0-9]+(-L[0-9]+)?$/) return
    if (!((path, id) in headings)) fail(file, line, target, "no such heading in " path)
  }

  # The first input is the list of files. Their directories exist too.
  NR == FNR {
    exists[$0] = 1
    if ($0 ~ /\.md$/) ARGV[ARGC++] = "./" $0
    while (sub(/\/[^\/]*$/, "")) exists[$0] = 1
    next
  }

  FNR == 1 { end_paragraph(); name = substr(FILENAME, 3); fence = "" }
  { sub(/\r$/, "") }

  # Inside a code block nothing counts but its end: the same character, at least as often.
  fence != "" {
    mark = $0; gsub(/[ \t]/, "", mark)
    if (index(mark, fence) == 1 && mark ~ (substr(fence, 1, 1) == "`" ? "^`+$" : "^~+$")) fence = ""
    next
  }
  /^[ \t]*(```[^`]*$|~~~|````+[^`]*$)/ {
    end_paragraph()
    match($0, /`+|~+/); fence = substr($0, RSTART, RLENGTH)
    next
  }
  /^[ \t]*$/ { end_paragraph(); next }
  /^ ? ? ?#+[ \t]/ { end_paragraph(); add_heading(name, $0) }
  { if (paragraph == "") { first = FNR; paragraph = $0 } else paragraph = paragraph "\n" $0 }

  END {
    end_paragraph()
    for (i = 1; i <= links; i++) check(from[i], at[i], to[i])
    exit failed
  }
' - <<<"$files"
