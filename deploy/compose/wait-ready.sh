#!/bin/sh
# Waits until the NimbusDb of the local compose stack answers 200 on /ready, and fails after about 30 seconds.
# It asks from outside the container, so it works for any server image, whatever tools that image contains.
#
# environment:
#   NIMBUS_HEALTH_PORT   host port of the health server (default 18080, as in compose.yaml)
set -eu

url="http://127.0.0.1:${NIMBUS_HEALTH_PORT:-18080}/ready"
tries=30
until answer=$(curl --noproxy '*' --silent --show-error --fail --max-time 2 "$url" 2>&1); do
  tries=$((tries - 1))
  if [ "$tries" -eq 0 ]; then
    echo "NimbusDb is not ready: $url did not answer 200 within 30 tries. Last answer: $answer" >&2
    exit 1
  fi
  sleep 1
done
