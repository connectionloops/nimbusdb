#!/usr/bin/env bash
# Checks that the end-to-end tests start the same NATS and storage images as compose.yaml. Dependabot updates only
# compose.yaml, so without this check the two would drift apart unnoticed.
set -euo pipefail
cd "$(dirname "$0")/../.."

lab=e2e/harness/lab.go
images=$(grep -oE '"[^" ]+@sha256:[0-9a-f]{64}"' "$lab" | tr -d '"') || { echo "$lab names no pinned image" >&2; exit 1; }
status=0
while IFS= read -r image; do
  if ! grep -qE "^ +image: (&[a-z-]+ )?${image//./\\.}\$" compose.yaml; then
    echo "$lab uses $image, compose.yaml does not" >&2
    status=1
  fi
done <<<"$images"
exit $status
