# Rules and the tests that prove them

One row per promise in the documentation, with the test that fails when a server breaks it. Use it as the checklist for
another implementation, and add a row whenever the documentation makes a new promise.

Tests without a prefix are in `functional`. C = `consistency`, R = `resilience`, S = `stress`. "Every reply" means that
`harness.ParseReply` checks it on each reply that any suite receives.

A test must judge from the outside: by the reply, by what is in the storage, by what arrives at the storage (`Gate`), by
the exit code. The server's own metrics count only where the metric itself is the promise, or to know when to go on.

## [API](../devdocs/api.md)

### Subjects and shards

| Rule | Test |
| --- | --- |
| `{prefix}.config.getShardCount` answers 200 with exactly `{"shardCount":N}` | `TestGetShardCountIgnoresTheRequest`, strict body in every `Connect` |
| It ignores headers and body | `TestGetShardCountIgnoresTheRequest` |
| It works while all workers are busy | `TestBusyServerAnswersAtOnce` |
| Shards 0 to shardCount - 1 have a subscriber, no other id has | `TestShards`, `TestShardCountSetting` |
| Queue groups are `common_config_qg` and `shard-owners` | `TestLeastNATSPermissions`: NATS allows no other |
| NATS gives each request to one instance | C `TestNothingIsProcessedTwice` |

### The shard of an object

| Rule | Test |
| --- | --- |
| The shard is the XXH64 (seed 0, unsigned) of the file name modulo shardCount: the documented vectors with 10, 16 and 256 shards | `TestShardVectors`, by the numbers of the documentation. `TestShardOf` in `harness` checks the client of the tests |
| One leading slash is not part of the name, so both names of an object have the same shard | `TestShardVectors` |
| The name is hashed as it is: no normalisation, decoding or case folding | `TestNamesAreHashedAsTheyAre` |
| The bucket is not part of the calculation | `TestShardVectors`: each name in two buckets |
| A request on the wrong shard is 400, for reads and writes | `TestShardVectors`: every name on every shard |
| Such a request touches neither the storage nor a worker | `TestRequestsOnTheWrongShardNeverReachTheStorage`, `TestBusyServerAnswersAtOnce` |
| Types 2 and 3 are 501 on every shard | `TestCollectionOperationsAreNotImplemented` |
| Only the file name decides, no other header | `TestUnneededPartsAreIgnored` |
| After a change of shardCount, old shard ids give 400 or "no responders" | `TestAnotherShardCountAfterARestart` |

### Request headers

| Rule | Test |
| --- | --- |
| `type` is exactly `0`, `1`, `2` or `3`; any other spelling is 400 | `TestRequiredHeaders` |
| `type`, `bucketName` and `fileName` are required; empty counts as missing | `TestRequiredHeaders` |
| Header names are case-sensitive | `TestRequiredHeaders` |
| The first value of a repeated header counts | `TestFirstOfRepeatedHeadersCounts` |
| Unknown headers are ignored | `TestUnneededPartsAreIgnored` |
| `overwrite` is exactly `true` or `false`; missing or empty means `true`; any other spelling is 400 | `TestOverwrite` |
| A read does not look at `overwrite` | `TestOverwrite` |
| Spaces around a header value, also at the ends of a file name | not tested: NATS libraries trim them on both sides, each in its own way |

### Names

| Rule | Test |
| --- | --- |
| Bucket names follow the strict S3 rules: what is forbidden | `TestInvalidBucketNames` |
| Bucket names: everything that is allowed works, such as 3 or 63 characters, a digit first, dots, hyphens | `TestValidBucketNames` |
| One leading slash is removed, for every operation and in the storage | `TestOneLeadingSlashIsIgnored`, `TestValidFileNames` |
| File names: at most 1024 bytes, and it is bytes that count | `TestInvalidFileNames`, `TestValidFileNames`, `TestEveryRequestIsCounted` (the storage is not even asked) |
| File names: valid UTF-8, no backslash, no empty, `.` or `..` segment | `TestInvalidFileNames` |
| File names: no control character, not only white space, by the complete Unicode properties | `TestEveryControlCharacterAndWhiteSpaceIsRefused` (CR and LF cannot travel in a header) |
| Everything else is allowed and stored under exactly that key | `TestValidFileNames` |
| No normalisation, decoding or case folding | `TestUnicodeFormsStayDistinct`, `TestValidFileNames`, `TestMissingThings` |
| A name that only the storage refuses is 400 | `TestNamesTheStorageRejects` |

### Sizes

| Rule | Test |
| --- | --- |
| Bodies from nothing to the largest NATS message are stored and returned byte by byte | `TestBinaryFidelity` |
| The largest readable object has exactly `max_payload` - 31 bytes, a larger one is 413 | `TestSizesAroundTheReplyLimit`, `TestObjectsTooLargeForOneReply` |
| That limit follows the `max_payload` of NATS, also when it changes | `TestTheReplyLimitFollowsNATS` |
| A write above `max_payload` | not a rule for the server: NATS refuses it |

### Replies

| Rule | Test |
| --- | --- |
| Exactly one header, `nimbusStatus`, with a known code of three digits, in a block of 31 bytes | every reply; byte by byte for each code: `TestReplyHeaderBytes` |
| A read returns exactly the stored bytes | `TestBinaryFidelity`, `TestObjectsWrittenDirectlyAreReadable`, C `TestRepliesNeverGetMixedUp` |
| A write returns `{"error":"","status":200}` | `Reply.IsAcknowledged` on every write |
| A failure returns `{"error":"<text>","status":<code>}` with the code of the header. Keys exact, once, no others; order and white space are free | every reply; the checker itself: `TestParseReplyIsStrict` in `harness` |
| Data that looks like an error is returned as data | `TestDataIsNeverMistakenForAnError` |
| Error texts contain no address, URL or name of the infrastructure | every reply |
| Error texts contain no words of the storage | `TestStorageErrors`: a marker in the storage's answer, and its error code |
| Error texts are fixed and do not repeat header values | `TestErrorTextsAreFixed`, `TestRequestsOnTheWrongShardNeverReachTheStorage`, and the bucket name in every reply |
| Error texts contain no words of the NATS library | not testable from outside: an error of NATS never leads to a reply |
| A message without a reply subject is processed | `TestRequestsWithoutReplySubject` |

### Status codes

| Rule | Test |
| --- | --- |
| 200 | `TestWriteThenRead` |
| 400 for a missing or invalid header, or the wrong shard | `TestRequiredHeaders`, `TestShardVectors`, `TestOverwrite`, `TestInvalidFileNames`, `TestInvalidBucketNames` |
| 403 when the storage key may not do this, for reads, writes and create-only writes | `TestLeastStoragePermissions`, `TestStorageErrors` |
| 404 for a missing object, and for a missing bucket also on writes | `TestMissingThings` |
| 409 only when `overwrite` is `false` and the object exists | `TestOverwrite`, C `TestCreateOnlyRaceInOneInstance` |
| 413 | see Sizes |
| 500 for an answer of the storage that nobody expects | `TestStorageErrors` |
| 500 after a panic in a worker, and the worker goes on | not testable from outside: no request causes a panic |
| 501 for types 2 and 3, whatever the other headers say | `TestCollectionOperationsAreNotImplemented` |
| 503 when the queue is full, at once, and the request is never executed | `TestBusyServerAnswersAtOnce`, S `TestOverload` |
| 503 when the request took too long | `TestExpiredRequestsAreNeverExecuted`, R `TestStorageHangs` |
| 503 when the storage is unreachable | R `TestStorageDown` |
| 503 when the storage is too busy, timed out or failed (5xx, 429, `RequestTimeout`) | `TestStorageErrors` |
| "No responders" when nobody is subscribed | `TestShards`, `TestSubjectPrefixSeparatesServers` |

### Create-only writes

| Rule | Test |
| --- | --- |
| Exactly one winner, also across instances, and its data stays | C `TestCreateOnlyRaceInOneInstance`, C `TestCreateOnlyRaceAcrossInstances` |
| The storage decides in the same request, without a look before | `TestOneStorageRequestPerOperation` |
| Sent to the storage once, never retried | `TestStorageErrors`, `TestShortStorageTroubleIsHidden`, R `TestLostAnswerToCreateIsNotAConflict` |
| The first reply is never a false 409: a lost answer is 503 | R `TestLostAnswerToCreateIsNotAConflict` |
| The same when S3 reports overlapping conditional writes (`ConditionalRequestConflict`) | `TestCreateOnlyAnswersOfTheStorage` |

### Ordering

| Rule | Test |
| --- | --- |
| One instance never works on two requests for one object at the same time, by either of its names | C `TestOneObjectIsNeverProcessedTwiceAtOnce` |
| One instance keeps the order of requests for one object | C `TestOrderedRequestsForOneObject`; under overload, for every read and the final content: S `TestOverload`, S `TestHotKey`, S `TestManyShards` |
| A write is acknowledged only when it is stored | C `TestNoWriteIsAcknowledgedBeforeItIsStored` |
| A read after an acknowledged write sees it or a newer one, also across instances | C `TestReadYourWrite`, C `TestReadYourWriteAcrossInstances`, C `TestLastWriteWinsAcrossInstances` |
| No acknowledged write is lost or replaced by an older one | S all, R `TestServerCrash`, R `TestNATSRestartUnderLoad`, R `TestStorageRestartUnderLoad`, `TestShutdownUnderLoadAnswersEverything`: the ledger compares the storage with every write |
| A read never returns half a write | C `TestReadsNeverSeeHalfAWrite` |
| What is *not* guaranteed: order across instances, of refused requests, after a timeout | allowed by the ledger (`load.Ledger`), so no test demands it |

## [Configuration](../devdocs/config.md)

### Sources

| Rule | Test |
| --- | --- |
| Defaults: 16 shards, port 8080, prefix `nimbus` | `TestShardCountSetting`, every `StartServer`, `TestLeastNATSPermissions` |
| Defaults: 64 workers, queues of 16, 10 s per request, 25 s for the shutdown | `TestDefaults`, `TestDefaultShutdownTimeout` |
| Default `nats.url` | not testable in a lab: nothing listens on the loopback address of the container |
| Default log level | not testable: it is not documented what a level shows |
| `-config` names the file; else `.config.yml` in the working directory; without it no file is needed | `TestWhereTheFileIsFound` |
| A file given with `-config` must exist | `TestMistakesInTheFileAreErrors` |
| Every key of the file and every variable is read, and the variable wins | `TestEveryKeyIsReadFromFileAndVariable`, `TestEverySettingHasAnEffect`; `nats.creds`: `TestNATSCredentials` |
| Unknown keys, decimal numbers and a second document are errors | `TestMistakesInTheFileAreErrors` |
| An empty variable counts as unset | `TestEverySettingHasAnEffect`: all variables are empty there and the file decides |
| Variables that are not listed are ignored | `TestValidSettingsAreAccepted` |
| Durations need a unit; units, decimals, no spaces | `TestInvalidSettingsFailStartup`, `TestValidSettingsAreAccepted` |
| All problems of variables and values are reported together, those of the file first | `TestTypeErrorsNameThePlaceAndHideTheValue` |
| A wrong type is reported with the variable or the line of the file, never with the value | `TestTypeErrorsNameThePlaceAndHideTheValue` |
| Settings and credentials are read once, at startup | not tested: a file or variable of a running container cannot be changed from outside |
| The final configuration is logged at startup | `TestLog`, by two values |

### Settings

| Rule | Test |
| --- | --- |
| Each range: outside is refused | `TestInvalidSettingsFailStartup` |
| Each range: both ends work | `TestValidSettingsAreAccepted`, `TestShardCountSetting`. Not port 1, which needs a privilege |
| `shardCount`, `healthPort`, `nats.subjectPrefix`, `db.*`, `shutdownTimeout`, `blob.endpoint` and keys do what they say | `TestEverySettingHasAnEffect`, `TestHealthPortSetting` |
| `logLevel`: the five names in any case, no others | `TestInvalidSettingsFailStartup`, `TestValidSettingsAreAccepted` |
| Logs go to stderr, as JSON when that is no terminal | `TestLog`. Text on a terminal is not tested |
| `blob.useSSL` | only that `true` fails against a storage without TLS; a working TLS connection is not tested, the labs have none |
| A warning is logged while `blob.useSSL` is `false` | not tested: its wording is free |
| The two cleanup delays | only their ranges: they have no effect yet |
| `nats.url`: several URLs, a scheme that is left out, except with credentials from the second on | `TestValidSettingsAreAccepted`, `TestInvalidSettingsFailStartup`, `TestSpecialCharactersInTheNATSLogin` |
| `nats.subjectPrefix`: ASCII letters, digits, `_`, `-`, `:`, single dots | `TestInvalidSettingsFailStartup`, `TestSubjectPrefixSeparatesServers` |

### Arguments

| Rule | Test |
| --- | --- |
| `--config`, `--mode`, `--help`, `--version`, short and with one dash | `TestCommandLine`, `TestWhereTheFileIsFound` |
| `--version` prints the version and commit that the metrics show; exit code 0 | `TestCommandLine` |
| `--help` prints the arguments; exit code 0 | `TestCommandLine`. The wording is free |
| `distributed`, unknown modes and unknown arguments end with exit code 1 | `TestCommandLine` |

### Secrets and permissions

| Rule | Test |
| --- | --- |
| `NATS_CREDS` is the content of a file; a path is refused, also that of a valid file | `TestNATSCredentials` |
| Special characters in the login of `nats.url` are percent-encoded | `TestSpecialCharactersInTheNATSLogin` |
| Storage keys, creds and NATS logins are never printed, not even by an error or at level `trace` | `TestLog`, `TestNATSCredentials`, `TestSpecialCharactersInTheNATSLogin` |
| The documented NATS permissions are enough, and only one reply is published per request | `TestLeastNATSPermissions` |
| A denied subscription fails the start | `TestLeastNATSPermissions` |
| `s3:GetObject` and `s3:PutObject` are enough, no right to list is needed | `TestLeastStoragePermissions`, and the key of the shared stack |
| Without `s3:ListBucket` AWS answers 403 for a missing object | not testable here: MinIO answers 404 |

## [Metrics](../devdocs/metrics.md)

| Rule | Test |
| --- | --- |
| Classic Prometheus text, not OpenMetrics | `TestMetricsAreClassicPrometheusText` |
| Names, types, labels, label values and buckets | `checkFamilies` in `TestEveryRequestIsCounted` and `TestHostileHeadersStayOutOfMetrics` |
| Bucket names, file names and error texts are never labels | `TestHostileHeadersStayOutOfMetrics` |
| The common series exist from the start at zero, also those of the histograms | `TestMetricsBeforeTheFirstRequest` |
| Each request is counted once, with its operation and status, whether answered, refused or expired | `TestEveryRequestIsCounted`, `TestBusyServerAnswersAtOnce`, `TestExpiredRequestsAreNeverExecuted`, `TestStorageErrors` |
| The request duration is in seconds and includes the wait in the queue | `TestDurationsAreSeconds`, `TestRequestDurationIncludesTheQueue` |
| Each storage call is counted once, with its operation and result, retries included | `TestEveryRequestIsCounted`, `TestStorageErrors`, `TestLeastStoragePermissions` |
| Payload sizes in bytes, of successful requests only, in the right bucket | `TestEveryRequestIsCounted` |
| `nimbusdb_queued_requests`, `nimbusdb_in_flight_requests`, never more than `db.workerCount` | `TestBusyServerAnswersAtOnce`, `TestDefaults` |
| `nimbusdb_dropped_messages_total` stays 0 | S all. Making it grow needs a broken server |
| `nimbusdb_nats_connected`, `nimbusdb_nats_reconnects_total` | R `TestNATSRestart` |
| `nimbusdb_build_info` is 1 and has `version` and `commit` | `TestMetricsBeforeTheFirstRequest`, `TestCommandLine` |
| `process_resident_memory_bytes`, `process_cpu_seconds_total` | `TestMetricsBeforeTheFirstRequest` |

## [Behaviour](../devdocs/README.md)

### Requests

| Rule | Test |
| --- | --- |
| Invalid requests and collection operations are answered without the storage or a worker | `TestEveryRequestIsCounted`, `TestBusyServerAnswersAtOnce` |
| The deadline counts from receipt; a request that is late does not touch the storage | `TestExpiredRequestsAreNeverExecuted` |
| At most `db.workerCount` storage operations at the same time | `TestDefaults` |
| One busy object holds up only those that share its worker | S `TestHotKey` |
| Memory is bounded by the queues | S `TestOverload`, S `TestLargeObjects`, S `TestMemoryIsBoundedWhenStorageHangs` |
| A read is one GET, a write one PUT, never a multipart upload | `TestOneStorageRequestPerOperation` |
| Objects are plain S3 objects under their own key, both ways | `TestWriteThenRead`, `TestObjectsWrittenDirectlyAreReadable` |
| An object that is too large is refused without downloading it | `TestTooLargeObjectsAreNotDownloaded` |
| Reads and plain writes are tried up to three times, within the deadline | `TestShortStorageTroubleIsHidden`, `TestStorageErrors`, R `TestStorageHangs` |
| The server keeps no data of its own: a change in the storage shows at once | `TestSizesAroundTheReplyLimit`, C `TestLastWriteWinsAcrossInstances` |

### Startup

| Rule | Test |
| --- | --- |
| Every failure ends with exit code 1: settings, NATS, storage, key, subscription, HTTP port in use | `TestInvalidSettingsFailStartup`, `TestLeastNATSPermissions` |
| The storage has 10 s to answer | `TestHangingStorageFailsStartup` |
| The order of the steps | not testable from outside, except that `/ready` comes when requests work: every `StartServer` |

### Shutdown

| Rule | Test |
| --- | --- |
| SIGINT and SIGTERM do the same; exit code 0 when clean | `TestIdleServerStopsCleanly`, `TestDrainingServerIsNotReadyButAlive` |
| A second SIGINT or SIGTERM ends the process at once, exit status not 0 | `TestSecondSignalEndsTheServerAtOnce` |
| `/ready` is 503 first, then nothing new arrives, `/health` answers until the end | `TestDrainingServerIsNotReadyButAlive` |
| Everything that arrived is answered, also what NATS had just sent | `TestShutdownForgetsNothingOnTheWay`, `TestShutdownUnderLoadAnswersEverything`, R `TestServerRestartUnderLoad`, R `TestRollingRestartIsInvisible` |
| `shutdownTimeout` limits it, then exit code 1 | `TestShutdownHasATimeLimit`, `TestDefaultShutdownTimeout` |
| It also ends during a NATS outage | R `TestShutdownDuringNATSOutage` |

### NATS outages and HTTP

| Rule | Test |
| --- | --- |
| Reconnects without limit, all subscriptions come back | R `TestNATSOutageLongerThanTwoMinutes`, R `TestNATSRestart` |
| Also after repeated login errors | R `TestNATSRejectsTheLoginForAWhile` |
| A connection that is closed for good ends the process with exit code 1 | not testable from outside: with unlimited reconnects nothing closes it |
| GET and HEAD on `/health`, `/ready` and `/metrics`; every other path is 404 | `TestHTTPEndpoints` |
| `/ready` is 503 while NATS is away or a shutdown runs, `/health` stays 200 | R `TestNATSRestart`, `TestDrainingServerIsNotReadyButAlive` |
| The health check of the image follows `HEALTH_PORT` | not here: it belongs to the image, not to the server |
| An outage of the storage does not change `/ready` | R `TestStorageDown`, R `TestStorageHangs` |
