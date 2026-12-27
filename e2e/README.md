# End-to-end tests

These suites check NimbusDb from the outside. They talk NATS, HTTP and S3 to a running server and import nothing from the
main module, so they can judge any implementation of the contract, for example a rewrite in another language. They use
no language-specific metrics and no wording of the server's log. They look at the log only for what is documented: its
format, the configuration in it, the name of a bucket that cannot be used, and that no secret is.

[RULES.md](RULES.md) lists every documented rule with the test that proves it, and the rules that no test can prove from
outside. It is also the checklist for another implementation.

| Suite | What it proves | Needs | Takes about |
|---|---|---|---|
| `functional` | Every operation, status code, header and name rule, HTTP endpoint, metric, setting and permission works as documented; shutdown answers everything | stack, image | 2 min |
| `consistency` | Reads see earlier writes, ordered requests stay ordered, create-only writes have one winner and lines no gap even across instances, nothing is processed twice | stack, image | 30 s |
| `resilience` | Outages of NATS, storage or a server give honest answers and heal without a manual step; no acknowledged write is lost | image | 4 min |
| `stress` | Overload gives quick 503s; no reply is lost, doubled or mixed up; memory stays bounded; service is normal again right after | stack, image | 1.5 min |
| `performance` | Nothing by itself: it measures throughput and latency, with the storage alone as a baseline | stack, image | 5 min |

"Stack" is the shared stack from `compose.yaml`. "Image" is the server image, from which tests start private copies when
they need special settings or have to break something. Private copies run in their own network with their own NATS and
storage (a *lab*), so they never disturb the shared stack. A suite needs about 2 GB of memory for its labs.

## Run

From the repository root, with podman or docker:

```bash
make up                 # build the image and start the stack
make e2e                # functional and consistency
make e2e-resilience
make e2e-stress
make e2e-perf
make down
```

Or directly, which also gives you single tests:

```bash
cd e2e
go test -count=1 ./functional/
go test -count=1 ./consistency/
go test -count=1 -timeout 15m ./resilience/
go test -count=1 -v -timeout 15m ./stress/
go test -count=1 -v ./performance/
go test -count=1 -v -run TestOverwrite ./functional/
go test -count=1 -p 1 -timeout 30m ./...        # everything, one suite after the other
```

`-count=1` stops Go from showing an old result. `-v` shows the measurements. `-p 1` matters for everything at once:
suites that run side by side disturb each other's numbers.

The `Makefile` runs at most 8 tests of a suite at the same time (`PARALLEL=4` for fewer). Go alone takes as many as your
computer has CPUs. If the containers run in a smaller virtual machine, as on a Mac, add `-parallel 8` to the direct commands.
Do not run several suites side by side there: together they can bring the container engine to a halt.

Before the first test, a suite checks that the shared stack runs the image in `NIMBUS_IMAGE`, so that you never test an
old server by mistake. It asks the container command for this. The check is left out with `E2E_CONTAINER_CLI=none` and
for a server on another machine.

When a test fails, the last log lines of its private containers are printed to help you. A run that is killed can leave
containers behind. This removes them, and nothing else (with `docker` or `podman`):

```bash
docker ps -aq --filter label=nimbusdb-e2e | xargs docker rm -f -v
docker network ls -q --filter label=nimbusdb-e2e | xargs docker network rm
```

## Test another implementation

1. Package it as an image whose `ENTRYPOINT` is the server. It must take the same environment variables and arguments as
   NimbusDb, serve HTTP on `HEALTH_PORT`, and run with a read-only root file system and without capabilities. The tests
   also start the entrypoint a second time inside a running container, with other settings.
2. `NIMBUS_IMAGE=my/implementation:dev make up`, then run the suites with the same `NIMBUS_IMAGE`.

To test a server that runs somewhere else, set the `E2E_*` endpoints below. The S3 key must be allowed to read, write, list and
delete objects in the bucket of that server. The tests use only keys with random prefixes of their own, and remove them. Without containers, set
`E2E_CONTAINER_CLI=none`: tests that need a lab are then reported as skipped, so the result is not a full verdict.

## Settings

Endpoints. The defaults match `compose.yaml`.

| Variable | Default |
|---|---|
| `E2E_NATS_URL` | `nats://nimbusdb-client:throwaway-client-password@localhost:14222` |
| `E2E_NATS_CREDS` | none; the content of a creds file |
| `E2E_SUBJECT_PREFIX` | `nimbus` |
| `E2E_HTTP_URL` | `http://localhost:18080` |
| `E2E_S3_ENDPOINT` | `localhost:19000` |
| `E2E_BUCKET` | `nimbus-data`; the bucket of the server |
| `E2E_S3_ACCESS_KEY`, `E2E_S3_SECRET_KEY` | the storage administrator of `compose.yaml` |

Labs:

| Variable | Default | Meaning |
|---|---|---|
| `NIMBUS_IMAGE` | `localhost/nimbusdb:dev` | server under test |
| `E2E_NATS_IMAGE`, `E2E_STORAGE_IMAGE` | as in `compose.yaml` | surroundings; the storage must be a MinIO, because some tests create restricted keys through its admin API |
| `E2E_CONTAINER_CLI` | docker, else podman (like the `Makefile`) | container command, or `none`. It must be the one that runs the shared stack |
| `E2E_SERVER_MEMORY` | `1g` | memory limit of each server |
| `E2E_LONG_OUTAGE` | `150s` | length of the long NATS outage |

Stress. The limits catch something that is broken, not something that is slow:

| Variable | Default | Meaning |
|---|---|---|
| `E2E_STRESS_DURATION` | `1m` | total time under load, split over the tests |
| `E2E_STRESS_MAX_503_P99` | `2s` | slowest acceptable refusal, seen by ordinary clients next to the flood |
| `E2E_STRESS_MAX_RECOVERED_P99` | `1s` | latency right after the load |
| `E2E_STRESS_MAX_MEMORY_MIB` | `512` | peak memory with small objects, without the point cache |
| `E2E_STRESS_MAX_LARGE_MEMORY_MIB` | `256` | the same with 100 open requests of 1 MiB |
| `E2E_STRESS_MAX_PAGES_MEMORY_MIB` | `512` | the same with many readers of full pages |
| `E2E_STRESS_MAX_HANG_MEMORY_MIB` | `200` | peak memory with 1 MiB writes and a frozen storage |

Performance:

| Variable | Default | Meaning |
|---|---|---|
| `E2E_PERF_DURATION` | `10s` | length of each of the 24 runs; short warm-ups come before them |
| `E2E_PERF_CLIENTS` | `32` | concurrent clients in closed-loop runs |
| `E2E_PERF_CONNECTIONS` | `4` | NATS connections they share |
| `E2E_PERF_RATE` | `500` | requests per second in open-loop runs |
| `E2E_PERF_OBJECT_SIZE` | `4096` | bytes per object |
| `E2E_PERF_READ_SHARE` | `0.8` | share of reads in mixed runs |
| `E2E_PERF_OBJECTS` | `1000` | number of different objects |
| `E2E_PERF_REPORT` | `../reports/performance.json` | where the JSON report goes, relative to `e2e/performance/`: by default `e2e/reports/performance.json` |
| `E2E_PERF_MAX_ERROR_PERCENT` | `1` | failed requests, of NimbusDb and of the storage baseline |
| `E2E_PERF_MIN_THROUGHPUT` | off | requests per second in every closed-loop run |
| `E2E_PERF_MAX_P99` | off | for example `50ms` |

The hot reads come from the point cache. A server fills it only some time after its start, `db.pointCacheDelay`, and
the suite waits until then. The reads without a cache and the cold starts use a server and a storage of their own, so
compare the reads only with the baseline next to them. In a cold start the server finds the end of a line it knows
nothing about and returns the last object, for one client at a time. Line operations have no baseline, because one
request of theirs is several to the storage. The reads of long pages use at most 8 clients, which already keep the
storage busy.

`line read, 1 object, N clients` shows what happens when more clients come than `db.lineReaders` has room for: by default 16
line reads run, 16 wait, and further ones get a 503. The column `503 %` is the share of the requests that were refused.
In these four runs a refusal does not count for `E2E_PERF_MAX_ERROR_PERCENT`. A refused client asks again at once, so the
share is higher than with clients that wait a little. Look at the pages per second as well.

Baseline and server take turns in going first, so that neither profits from what the machine did before.

Closed loop: each client waits for its reply before it sends again, which shows the throughput at that concurrency.
Open loop: requests start at a fixed rate whatever happens, and latency counts from the moment a request was due, so
stalls are not hidden. Latencies cover successful requests only, so read them together with the number of failures
next to them. Compare numbers only between runs on the same, otherwise idle machine. On macOS all traffic also crosses
the port forwarding of the container machine, for NimbusDb and for the baseline. Under heavy load it can starve single
connections for seconds. To leave it out, run the suite inside the network of the stack:

```bash
GOOS=linux CGO_ENABLED=0 go test -c -o /tmp/e2e/performance.test ./performance      # add GOARCH if it differs
podman run --rm --network nimbusdb_default -v /tmp/e2e:/e2e -w /e2e \
  -e E2E_NATS_URL=nats://nimbusdb-client:throwaway-client-password@nats:4222 \
  -e E2E_HTTP_URL=http://nimbusdb:8080 -e E2E_S3_ENDPOINT=storage:9000 -e E2E_PERF_REPORT=/e2e/performance.json \
  docker.io/library/alpine /e2e/performance.test -test.v
```

## How it is built

- `harness`: clients for NimbusDb, S3 and HTTP; labs and containers. Every reply passes `ParseReply`, so the general
  rules (exactly one header, known code, well-formed error body, no leaked internals) are checked thousands of times. The
  parser is strict on purpose: keys, types and digits must be exactly the documented ones.
- Starting containers is what takes time. Tests that only need a server with settings of its own share one lab
  (`CalmLab`), and each server there has its own subject prefix and its own bucket. Whoever stops or freezes NATS or the storage takes a
  private lab (`NewLab`). To make the storage hang for one server only, use `GateStorage`.
  The gate also counts requests and treats chosen ones: it answers in place of the storage, delays, loses the answer,
  repeats a request, or lets it arrive long after the server gave up. To try a setting that only has
  to be accepted or refused, use `Server.Accepts` and `Server.Refuses`, which start a second process in a running
  container.
- A request goes to the shard of its key, so different keys spread over all shards by themselves. `KeyOn` finds a key for a
  certain shard. `OnShard` and `OnWrongShard` send a request elsewhere. A key that must be refused is sent to
  every shard, because on a single one the shard alone could be the reason for the 400.
- Labs wait for NATS and storage from outside, over their own protocols. The storage image has no shell or tools, so
  nothing may be run inside it.
- On a busy machine, mostly on macOS, a container cannot always reach a proxy in the test process for some seconds. If that
  is the proxy in front of NATS, the server gives up at startup, as documented, and the harness starts it again and says so
  in the log of the test.
- `line.go` and `layout.go` in `harness` know lines: the page of a line read is checked message by message (`PageRules`),
  and `Storage.Line` reads the files of a line and its manifest without the server.
- The point cache only knows the writes of its own server. Tests with several instances switch it off, and so do tests that
  change a point behind the server's back, or they use a new name each time.
- `load`: `Audit` accounts for every request of a flood; `Closed` and `Open` measure. `Ledger` numbers every write, and
  compares the storage with them afterwards: it finds a write that was acknowledged and then lost, or replaced by an
  older one. It demands exactly the order that the documentation promises, and no more.
  `LineLedger` does the same for lines: every acknowledged object once and at its position, no gap, nothing twice.
- Tests share no objects, so they run in parallel wherever the machine is not the thing being tested. A server has one bucket.
  Every server in a lab gets a new one, and there keys are sent as the test writes them. On the shared stack all tests use the
  same bucket, so the client from `OpenShared` puts a random prefix of 9 bytes in front of every key, for requests and for direct
  access to the storage. A test does not notice, with two exceptions: `With` and the other options of a request set a header
  as it is (`DB.Key` gives the complete key), and a prefix changes the shard and the length of a key. So a test about certain
  keys, or about everything in a bucket, takes a server in a lab. `NewRange` gives a second range to one test.
  `StartTwo` starts two instances with the same bucket.
