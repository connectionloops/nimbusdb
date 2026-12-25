# Testing

| What | Command | Needs |
| --- | --- | --- |
| Unit tests | `make test` | Go |
| Unit tests with race detector and coverage gate | `make cover` | Go, a C compiler for the race detector |
| Benchmarks | `make bench` | Go |
| End-to-end tests | `make e2e`, `make e2e-resilience` | containers |
| Stress and performance | `make e2e-stress`, `make e2e-perf` | containers, an otherwise idle machine |
| Lint | `make lint` | Go, shellcheck |
| Known vulnerabilities | `make vuln` | Go |
| Everything a pull request has to pass | `make ci` | all of the above |

`make` alone lists all targets. CI runs the same ones. How to get the tools: [Local Setup](/devdocs/local_setup.md).

## Unit tests

```bash
make test                                   # everything
go test ./configurations                    # one package
go test -v -run TestLoad ./configurations   # tests whose name matches a pattern
```

Unit tests need no network, no containers and no fixed ports. They start a NATS server inside the test process
and use a small S3 server from `internal/s3fake`.

## Coverage

`make cover` fails if less than 100% of the statements are covered, and lists the functions with gaps. To see the lines:

```bash
go tool cover -html=coverage.out
```

Coverage only shows that a line ran. A test for a fix must fail when the fix is taken out again.

## Benchmarks

`make bench` measures validation, dispatch and handling without network or storage. Use it to compare two versions of the
code on the same machine, not as a promise of throughput.

```bash
go test -run='^$' -bench=Dispatch -benchmem -count=10 ./db
```

## End-to-end tests

The suites in `e2e/` talk NATS, HTTP and S3 to a running server and know nothing about its code.

```bash
make e2e              # functional and consistency tests; starts the local stack if needed
make e2e-resilience   # outages of NATS, the object store and the server
make down             # stop the local stack and delete its data
```

What each suite proves, how to run single tests and all settings are in [e2e/README.md](/e2e/README.md). Every documented
rule and the test that proves it are in [e2e/RULES.md](/e2e/RULES.md).

To see how much of the server the suites reach:

```bash
make e2e COVER=1
podman compose stop nimbusdb          # or docker; the server writes its counters when it stops
go tool covdata percent -i=.coverage
```

## Stress and performance

```bash
make e2e-stress E2E_STRESS_DURATION=5m
make e2e-perf
```

- Stress tests push the server beyond its limits and fail if a reply is lost, doubled or mixed up, if refusals are slow, or
  if memory grows without bound.
- Performance runs measure throughput and latency, and measure the object store alone for comparison. They fail on errors,
  and on slow results only if you set a threshold. The report is written to `e2e/reports/performance.json`.

Compare numbers only between runs on the same machine.

## Test another implementation

The end-to-end suites can judge any server that follows [the API](/devdocs/api.md), for example a port to Rust:

```bash
NIMBUS_IMAGE=my/implementation:dev make e2e e2e-resilience e2e-stress
```

With `NIMBUS_IMAGE` set, nothing is built from this checkout. The image has to take the same environment variables and
arguments as NimbusDb. [e2e/README.md](/e2e/README.md#test-another-implementation) lists the exact requirements, and how to
test a server that is already running somewhere.
