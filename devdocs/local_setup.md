# Local Setup

This guide will help you set up the NimbusDb project on your local machine.

## Prerequisites

To run NimbusDb and try it out:

- **Podman** or **Docker** with a compose command
- `make` and `curl`
- [NATS CLI](https://github.com/nats-io/natscli), to send requests by hand

To change NimbusDb, also:

- **Go**, in the version that [`.tool-versions`](../.tool-versions) names
- [shellcheck](https://www.shellcheck.net/), for `make lint`

### Go with asdf

We use [asdf](https://asdf-vm.com/) to manage Go versions. Install version 0.16 or later as described in its
[getting started guide](https://asdf-vm.com/guide/getting-started.html). On macOS, or on Linux with Homebrew:

```bash
brew install asdf
```

asdf does not support Windows itself. Use WSL2.

Put its shims at the front of your `PATH`, in `~/.zshrc` or `~/.bash_profile`, and open a new shell:

```bash
export PATH="${ASDF_DATA_DIR:-$HOME/.asdf}/shims:$PATH"
```

Then, from the project root:

```bash
asdf plugin add golang https://github.com/asdf-community/asdf-golang.git
asdf install        # installs the version from .tool-versions
go version
```

Repeat `asdf install` whenever `.tool-versions` changes. `asdf set golang <version>` changes the file. Keep the version in
`go.mod`, `e2e/go.mod`, `Dockerfile` and `deploy/linux-docker/Dockerfile` the same.

You can also [install Go directly](https://go.dev/doc/install). A different Go version then downloads the right one by
itself, unless `GOTOOLCHAIN` is set to `local`.

### Containers

The Makefile uses `docker` if it finds it, otherwise `podman`. To choose:

```bash
export ENGINE=podman
```

Podman needs [`docker-compose`](https://github.com/docker/compose/releases) as its compose provider, and on macOS a running
machine (`podman machine start`). The similarly named `podman-compose` is not supported: it can keep the old server running
after a rebuild. `podman compose version` shows which one you have. Podman prefers `docker-compose` when both are installed.

## First run

```bash
git clone https://github.com/connectionloops/nimbusdb.git
cd nimbusdb
make up
```

This does not need Go on your machine. `make up` builds the server image, starts NATS, MinIO and NimbusDb, creates the
[bucket](api.md#bucket) `nimbus-data`, and returns when NimbusDb is ready. These containers together are called the *local
stack*. Check it:

```bash
curl http://localhost:18080/ready
```

The answer is `Ready`. Now send requests with the [examples in the API doc](api.md#trying-it-out).

| Service | Address | Change the port with |
| --- | --- | --- |
| NATS | `localhost:14222` | `NIMBUS_NATS_PORT` |
| MinIO (S3 API) | `localhost:19000` | `NIMBUS_STORAGE_PORT` |
| NimbusDb health, readiness, metrics | `localhost:18080` | `NIMBUS_HEALTH_PORT` |
| Prometheus, only with `COMPOSE_PROFILES=metrics` | `localhost:19090` | `NIMBUS_PROMETHEUS_PORT` |

The stack listens on your machine only. Its credentials are in `compose.yaml` and `deploy/compose/nats.conf`, and the other
settings you can change at the top of `compose.yaml`.

`make up` again after a code change rebuilds and replaces the server. `make down` stops everything and deletes the data.

## Run from source

[`.config.yml`](../.config.yml) matches the local stack. Stop the server container first, otherwise NATS shares the requests
between both servers:

```bash
make up
podman compose stop nimbusdb    # or docker
go run .
```

This server uses port 8080 for health and metrics. Stop it with Ctrl+C.

`make build` creates the binary `bin/nimbusdb`.

## Configuration and secrets

All settings are described in [Configuration](config.md). Never put real secrets into `.config.yml`. Set them as
environment variables, which win over the file, best from a secret manager.

If you are a Connection Loops employee, the Doppler project is already set up in `doppler.yaml`:

```bash
doppler setup
doppler run -- go run .
```

## Everyday commands

`make` lists all targets. The ones you need most:

```bash
gofmt -l -w .   # format
make test       # unit tests
make lint       # linters for Go, workflows and scripts
make ci         # everything a pull request has to pass
```

More about tests in [Testing](testing.md).

## Run on a real Docker engine

CI uses Docker on Linux. If you only have Podman, for example on a Mac, `deploy/linux-docker/run.sh` gives you the same Docker
and Compose versions inside one Podman container. Use it when a test passes for you and fails in CI, or after changing how
containers are started:

```bash
deploy/linux-docker/run.sh make e2e              # copies this checkout in, with uncommitted changes, and runs there
deploy/linux-docker/run.sh make down
podman stop nimbusdb-linux-docker                # keep it for next time
deploy/linux-docker/run.sh down                  # or delete it with everything inside
```

The container is **privileged**, because Docker cannot run inside a container otherwise. A privileged container has full
control over the machine it runs on: with Podman on a Mac that is the virtual machine, on Linux it is your own computer. Run
only code you trust in it. It may use 5 GB of memory (`LINUX_DOCKER_MEMORY`), so do not run other tests beside it.

## Troubleshooting

**`go version` shows the wrong version, or `go: go.mod requires go >= ...`**<br />
Another Go comes first in your `PATH`. `which -a go` should list the asdf shim first. If the version is not installed yet, run
`asdf install`.

**`asdf global` or `asdf local` is an unknown command**<br />
They were removed in asdf 0.16. Use `asdf install`, and `asdf set` to change a version.

**`make up` fails because a port is in use**<br />
Set another port, for example `NIMBUS_HEALTH_PORT=28080 make up`. The end-to-end tests then need the matching `E2E_*`
settings from [e2e/README.md](../e2e/README.md#settings).

**`make up` does not get ready**<br />
Look at the logs of the server and of the one-shot container that prepares MinIO:

```bash
podman compose logs nimbusdb storage-setup
```

**NimbusDb exits right after the start**<br />
The last log line says why. Usually a setting is invalid, or NATS or MinIO cannot be reached.

**`nats` answers "no responders"**<br />
No server is running, the subject prefix is different, or the shard id is not below the shard count (16 unless you set
`SHARD_COUNT`).

**A request is answered with 400 and "wrong shard"**<br />
Every request has to go to the shard of its file name. The examples in the [API doc](api.md#trying-it-out) use names that
belong to shard 1 of the 16 shards of the local stack. For your own names, or after
you changed `SHARD_COUNT`, [calculate the shard](api.md#how-to-calculate-the-shard).

**`nats` talks to the wrong server or reports a problem with credentials**<br />
Use the helper from the [API doc](api.md#trying-it-out), which ignores your selected context. Also unset `NATS_CREDS`
for the CLI: it expects a path there, NimbusDb expects the content.

**You want to look inside the running container**<br />
The image is based on Alpine, so it has a shell and the usual small tools:

```bash
podman compose exec nimbusdb sh
```

**A second checkout on the same machine**<br />
Give it a project name and ports of its own, in every shell where you use it. The project name also names the containers, the
data and the image, so the two do not touch each other:

```bash
export COMPOSE_PROJECT_NAME=nimbus2
export NIMBUS_NATS_PORT=24222 NIMBUS_STORAGE_PORT=29000 NIMBUS_HEALTH_PORT=28080
make up
make down
```

The end-to-end tests then need the matching `E2E_*` settings from [e2e/README.md](../e2e/README.md#settings).

## Additional Resources

- [Go Documentation](https://go.dev/doc/)
- [asdf Documentation](https://asdf-vm.com/guide/getting-started.html)
- [Go Testing Documentation](https://go.dev/doc/tutorial/add-a-test)
