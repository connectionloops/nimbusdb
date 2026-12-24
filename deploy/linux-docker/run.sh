#!/bin/sh
# Runs Makefile targets against a real Docker engine on Linux, as CI does, from a machine that only has podman.
# Docker runs inside one privileged podman container, so its images, containers and networks stay apart from yours.
#
#   deploy/linux-docker/run.sh make e2e     copy this checkout in and run a command there
#   deploy/linux-docker/run.sh down         delete the container with everything in it
#
# The first run creates the container; later runs reuse it with its caches and whatever is still running in it.
# After a change of the Dockerfile the next run replaces the container and keeps the Docker images inside.
#
# environment:
#   LINUX_DOCKER_MEMORY   memory limit for everything inside (default 5g)
set -eu

name=nimbusdb-linux-docker
image=localhost/$name:dev
label=in.cloops.nimbusdb=linux-docker
root=$(cd "$(dirname "$0")/../.." && pwd)

# start creates the container if there is none of the current image, starts it, and waits for the Docker engine.
start() {
  # Takes a second when nothing has changed.
  wanted=$(podman build --quiet --label "$label" --tag "$image" "$root/deploy/linux-docker")
  if podman container exists "$name"; then
    current=$(podman container inspect --format '{{.Image}}' "$name")
    if [ "$current" != "$wanted" ]; then
      podman rm --force --time 20 "$name"
      podman image rm "$current"
    fi
  fi
  if ! podman container exists "$name"; then
    podman network exists "$name" || podman network create --label "$label" "$name"
    podman volume exists "$name" || podman volume create --label "$label" "$name"
    memory=${LINUX_DOCKER_MEMORY:-5g}
    # All containers inside share one process limit, and podman's default of 2048 is too low for the e2e suite.
    # Four processors are what GitHub's machines have.
    # Naming the host turns off the unprotected TCP port that the image opens by default.
    podman create --name "$name" --label "$label" --privileged --network "$name" --volume "$name:/var/lib/docker" \
      --cpus 4 --memory "$memory" --memory-swap "$memory" --pids-limit 16384 "$image" dockerd --host=unix:///var/run/docker.sock
  fi
  podman start "$name" >/dev/null
  tries=60
  until podman exec "$name" docker info >/dev/null 2>&1; do
    tries=$((tries - 1))
    if [ "$tries" -eq 0 ]; then
      echo "The Docker engine did not start. See: podman logs $name" >&2
      exit 1
    fi
    sleep 1
  done
}

# copy_sources replaces /src with the files of this checkout that git does not ignore, committed or not.
copy_sources() {
  podman exec "$name" sh -c 'find /src -mindepth 1 -delete'
  (
    cd "$root"
    git ls-files --cached --others --exclude-standard |
      while IFS= read -r file; do [ ! -e "$file" ] || printf '%s\n' "$file"; done |
      COPYFILE_DISABLE=1 tar -cf - -T -
  ) | podman exec -i "$name" tar -xf - -C /src
}

case "${1:-}" in
  "")
    echo "usage: $0 <command> [arguments] | down" >&2
    exit 2
    ;;
  down)
    podman rm --force --ignore "$name"
    podman volume rm --force "$name"
    podman network rm --force "$name"
    podman image rm --force --ignore "$image"
    ;;
  *)
    start
    copy_sources
    exec podman exec "$name" "$@"
    ;;
esac
