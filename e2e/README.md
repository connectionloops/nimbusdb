# End-to-end tests

These suites check NimbusDb from the outside. They talk NATS, HTTP and S3 to a running server and import nothing from the
main module, so they can judge any implementation of the contract, for example a rewrite in another language. They read
no server logs for assertions and use no language-specific metrics.

| Suite | What it proves | Needs | Takes about |
|---|---|---|---|
| `functional` | Every operation, status code, header and name rule, HTTP endpoint, metric, setting and permission works as documented; shutdown answers everything | stack, image | 1 min |
| `consistency` | Reads see earlier writes, ordered requests stay ordered, create-only writes have one winner even across instances, nothing is processed twice | stack, image | 20 s |
| `resilience` | Outages of NATS, storage or a server give honest answers and heal without a manual step; no acknowledged write is lost | image | 3 min |
| `stress` | Overload gives quick 503s; no reply is lost, doubled or mixed up; memory stays bounded; service is normal again right after | stack, image | 1.5 min |
| `performance` | Nothing by itself: it measures throughput and latency, with the storage alone as a baseline | stack | 1.5 min |

"Stack" is the shared stack from `compose.yaml`. "Image" is the server image, from which tests start private copies when
they need special settings or have to break something. Private copies run in their own network with their own NATS and
storage (a *lab*), so they never disturb the shared stack.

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

When a test fails, the last log lines of its private containers are printed to help you. A run that is killed can leave
containers behind. This removes them, and nothing else:

```bash
podman ps -aq --filter label=nimbusdb-e2e | xargs podman rm -f -v
podman network ls -q --filter label=nimbusdb-e2e | xargs podman network rm
```

## Test another implementation

1. Package it as an image whose entrypoint is the server. It must take the same environment variables and arguments as
   NimbusDb, serve HTTP on `HEALTH_PORT`, and run with a read-only root file system and without capabilities.
2. `NIMBUS_IMAGE=my/implementation:dev make up`, then run the suites with the same `NIMBUS_IMAGE`.

To test a server that runs somewhere else, set the `E2E_*` endpoints below. The S3 key must be allowed to create and
delete buckets named `nimbus-e2e-*`, and the server must be allowed to use them. Without containers, set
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
| `E2E_S3_ACCESS_KEY`, `E2E_S3_SECRET_KEY` | the storage administrator of `compose.yaml` |

Labs:

| Variable | Default | Meaning |
|---|---|---|
| `NIMBUS_IMAGE` | `localhost/nimbusdb:dev` | server under test |
| `E2E_NATS_IMAGE`, `E2E_STORAGE_IMAGE` | as in `compose.yaml` | surroundings; the storage must be a MinIO, because one test creates a restricted key through its admin API |
| `E2E_CONTAINER_CLI` | podman, else docker | container command, or `none` |
| `E2E_SERVER_MEMORY` | `1g` | memory limit of each server |
| `E2E_LONG_OUTAGE` | `150s` | length of the long NATS outage |

Stress. The limits catch something that is broken, not something that is slow:

| Variable | Default | Meaning |
|---|---|---|
| `E2E_STRESS_DURATION` | `1m` | total time under load, split over the tests |
| `E2E_STRESS_MAX_503_P99` | `2s` | slowest acceptable refusal, seen by ordinary clients next to the flood |
| `E2E_STRESS_MAX_RECOVERED_P99` | `1s` | latency right after the load |
| `E2E_STRESS_MAX_MEMORY_MIB` | `512` | peak memory with small objects |
| `E2E_STRESS_MAX_HANG_MEMORY_MIB` | `200` | peak memory with 1 MiB writes and a frozen storage |

Performance:

| Variable | Default | Meaning |
|---|---|---|
| `E2E_PERF_DURATION` | `10s` | length of each of the nine runs |
| `E2E_PERF_CLIENTS` | `32` | concurrent clients in closed-loop runs |
| `E2E_PERF_CONNECTIONS` | `4` | NATS connections they share |
| `E2E_PERF_RATE` | `500` | requests per second in open-loop runs |
| `E2E_PERF_OBJECT_SIZE` | `4096` | bytes per object |
| `E2E_PERF_READ_SHARE` | `0.8` | share of reads in mixed runs |
| `E2E_PERF_OBJECTS` | `1000` | number of different objects |
| `E2E_PERF_REPORT` | `../reports/performance.json` | where the JSON report goes, relative to `e2e/performance/`: by default `e2e/reports/performance.json` |
| `E2E_PERF_MAX_ERROR_PERCENT` | `1` | failed requests |
| `E2E_PERF_MIN_THROUGHPUT` | off | requests per second in every closed-loop run |
| `E2E_PERF_MAX_P99` | off | for example `50ms` |

Closed loop: each client waits for its reply before it sends again, which shows the throughput at that concurrency. Open
loop: requests start at a fixed rate whatever happens, and latency counts from the moment a request was due, so stalls are
not hidden. Compare numbers only between runs on the same, otherwise idle machine. On macOS all traffic also crosses the
port forwarding of the container machine, for NimbusDb and for the baseline. Under heavy load it can starve single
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
  rules (one status header, known code, well-formed error body, no leaked internals) are checked thousands of times.
- Labs wait for NATS and storage from outside, over their own protocols. The storage image has no shell or tools, so
  nothing may be run inside it.
- `load`: `Audit` accounts for every request of a flood; `Closed` and `Open` measure.
- Tests share no buckets, so they run in parallel wherever the machine is not the thing being tested.

## Contract coverage

Tests without a prefix are in `functional`. C = `consistency`, R = `resilience`, S = `stress`.

| Rule | Test |
|---|---|
| **Subjects and headers** | |
| `{prefix}.config.getShardCount` and its body | `TestGetShardCountIgnoresTheRequest`, every `Connect` |
| `{prefix}.shards.{id}.op` for every id, and no other | `TestShards`, `TestShardCountSetting` |
| Queue groups `common_config_qg` and `shard-owners` | `TestLeastNATSPermissions` (NATS allows no other), C `TestNothingIsProcessedTwice` |
| Header names are case-sensitive | `TestRequiredHeaders` |
| `type` 0 to 3, others are 400 | `TestWriteThenRead`, `TestCollectionOperationsAreNotImplemented`, `TestRequiredHeaders` |
| `overwrite` default, true, false, invalid; only for writes | `TestOverwrite` |
| Write body is raw bytes, empty is valid | `TestBinaryFidelity`, `TestDataIsNeverMistakenForAnError` |
| Messages without a reply subject | `TestRequestsWithoutReplySubject` |
| **Replies** | |
| `nimbusStatus` on every reply, error body, no internals in the text | `harness.ParseReply` on every reply of every suite |
| A read returns exactly the stored bytes | `TestBinaryFidelity`, C `TestRepliesNeverGetMixedUp`, S all |
| Body of a successful write | `Reply.Succeeds` on every write |
| Errors and data cannot be confused | `TestDataIsNeverMistakenForAnError` |
| 400 for names that only the storage rejects, result `invalid_name` | `TestNamesTheStorageRejects`, `TestEveryRequestIsCounted` |
| 403, result `access_denied` | `TestLeastStoragePermissions` |
| 400 | `TestRequiredHeaders`, `TestInvalidFileNames`, `TestInvalidBucketNames`, `TestOverwrite` |
| 404 for objects and buckets | `TestMissingThings` |
| 409 | `TestOverwrite`, C `TestCreateOnlyRace…` |
| 413 | `TestObjectsTooLargeForOneReply`, `TestSizesAroundTheReplyLimit` |
| 500 | `TestUnexpectedStorageAnswer`. A recovered panic cannot be caused from outside |
| 501 | `TestCollectionOperationsAreNotImplemented` |
| 503: queue full, deadline passed | `TestBusyServerAnswersAtOnce`, S `TestOverload` |
| 503: storage unreachable, storage timeout | R `TestStorageDown`, R `TestStorageHangs` |
| **Names** | |
| Strict bucket names | `TestInvalidBucketNames`, `TestValidBucketNames` |
| One leading slash is stripped, everywhere | `TestOneLeadingSlashIsIgnored` |
| UTF-8, 1024 bytes, control characters, backslash, segments | `TestInvalidFileNames`, `TestValidFileNames`, `TestUnicodeFormsStayDistinct` |
| **Request path** | |
| A full queue is refused at once, other requests are not held up | `TestBusyServerAnswersAtOnce`, S `TestHotKey` |
| Deadline counts from receipt; expired requests do not touch the storage | `TestBusyServerAnswersAtOnce` |
| At most `workerCount` storage operations at a time | `TestBusyServerAnswersAtOnce` |
| Requests for one object stay in order | C `TestOrderedRequestsForOneObject` |
| Reads see acknowledged writes, whole and in order, also across instances | C `TestReadYourWrite`, C `TestReadYourWriteAcrossInstances`, C `TestLastWriteWinsAcrossInstances`, C `TestReadsNeverSeeHalfAWrite` |
| Acknowledged writes survive every outage | R `TestStorageRestartUnderLoad`, R `TestNATSRestartUnderLoad`, R `TestServerCrash` |
| Memory is bounded by the queues | S `TestOverload`, S `TestLargeObjects`, S `TestMemoryIsBoundedWhenStorageHangs` |
| Up to 256 shards under load | S `TestManyShards` |
| Create-only writes are not retried inside the server; a lost answer is 503 | R `TestLostAnswerToCreateIsNotAConflict` |
| Create-only is atomic everywhere | C `TestCreateOnlyRaceInOneInstance`, C `TestCreateOnlyRaceAcrossInstances` |
| Shutdown answers what was accepted, exit code 0 | `TestIdleServerStopsCleanly`, `TestShutdownUnderLoadAnswersEverything`, R `TestServerRestartUnderLoad`, R `TestRollingRestartIsInvisible` |
| Shutdown order: not ready first, HTTP last | `TestDrainingServerIsNotReadyButAlive` |
| Shutdown limit, non-zero exit code when requests are abandoned | `TestShutdownHasATimeLimit`, R `TestShutdownDuringNATSOutage` |
| **NATS connection** | |
| Reconnects without limit | R `TestNATSOutageLongerThanTwoMinutes`, R `TestNATSRestart` |
| Reconnects after repeated login errors | R `TestNATSRejectsTheLoginForAWhile` |
| Credentials only when set, as content | `TestNATSCredentials`; all other labs run without |
| A denied subscription fails startup | `TestDeniedSubscriptionFailsStartup` |
| Unexpected close ends the process | not testable from outside: with unlimited reconnects nothing closes the connection |
| Passwords stay out of the log | not here: the suite does not read logs |
| **Storage** | |
| Objects are plain S3 objects, both ways | `TestWriteThenRead`, `TestObjectsWrittenDirectlyAreReadable` |
| Anything written can be read | `TestBinaryFidelity` up to the largest message |
| A key that may only read (and write) objects is enough | `TestLeastStoragePermissions` |
| Startup fails on a wrong secret or unreachable storage | `TestInvalidSettingsFailStartup` |
| `CreateBucket` and its lifecycle values | not reachable through the API |
| **Metrics** | |
| Series exist at zero on a fresh server; build info; process metrics | `TestMetricsBeforeTheFirstRequest` |
| Requests, durations, storage results, payload sizes | `TestEveryRequestIsCounted`, `TestDurationsAreSeconds` |
| Storage results `unavailable` and `error` | R `TestStorageDown`, `TestUnexpectedStorageAnswer` |
| Queued and in-flight gauges | `TestBusyServerAnswersAtOnce` |
| `nats_connected`, `nats_reconnects_total` | R `TestNATSRestart` |
| `dropped_messages_total` stays zero | S all. Making it grow needs a server that is broken |
| Fixed label values, buckets | `TestEveryRequestIsCounted`, `TestHostileHeadersStayOutOfMetrics` |
| **Configuration** | |
| Every rule of the table | `TestInvalidSettingsFailStartup`, `TestShardCountSetting`, `TestSubjectPrefixSeparatesServers` |
| Foreign variables are ignored | `TestForeignVariablesAreIgnored` |
| An empty variable counts as unset | the shared stack: `compose.yaml` passes several empty ones |
| YAML file, unknown keys, durations, missing file | `TestConfigurationFile` |
| Log format, `useSSL` | not tested here: no logs are read, and the stack has no TLS |
| **HTTP and program** | |
| GET and HEAD on `/health`, `/ready`, `/metrics` | `TestHTTPEndpoints` |
| Ready follows NATS and shutdown, not the storage | R `TestNATSRestart`, R `TestStorageDown`, `TestDrainingServerIsNotReadyButAlive` |
| `--version`, `--mode distributed` | `TestCommandLine` |
