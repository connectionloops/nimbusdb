# Rules and the tests that prove them

One row per promise in the documentation, with the test that fails when a server breaks it. Use it as the checklist for
another implementation, and add a row whenever the documentation makes a new promise.

Tests without a prefix are in `functional`. C = `consistency`, R = `resilience`, S = `stress`. "Every reply" means that
`harness.ParseReply` checks it on each reply that any suite receives.

A test must judge from the outside: by the reply, by what is in the storage, by what arrives at the storage (`Gate`), by
the exit code. The server's own metrics count only where the metric itself is the promise, or to know when to go on.

A 503 of a busy server is no defect. A test that has more line reads open at one server than `db.lineReaders` must either
accept 503 or start a server with more readers. The same goes for requests for one object and `db.workerQueueSize`.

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
| The shard is the XXH64 (seed 0, unsigned) of the key modulo shardCount: the documented vectors with 10, 16 and 256 shards | `TestShardVectors`, by the numbers of the documentation. `TestShardOf` in `harness` checks the client of the tests |
| One leading slash is not part of the key, so both spellings of a key have the same shard | `TestShardVectors` |
| The key is hashed as it is: no normalisation, decoding or case folding | `TestNamesAreHashedAsTheyAre` |
| A request on the wrong shard is 400, for all four operations | `TestShardVectors`: every key on every shard |
| Such a request touches neither the storage nor a worker | `TestRequestsOnTheWrongShardNeverReachTheStorage`, `TestBusyServerAnswersAtOnce` |
| Only the key decides, no other header | `TestUnneededPartsAreIgnored` |
| After a change of shardCount, old shard ids give 400 or "no responders" | `TestAnotherShardCountAfterARestart` |

### Request headers

| Rule | Test |
| --- | --- |
| `type` is exactly `0`, `1`, `2` or `3`; any other spelling is 400 | `TestRequiredHeaders` |
| `type` and `partitionKey` are required; empty counts as missing | `TestRequiredHeaders` |
| The old header `fileName` is unknown: alone it is 400, next to `partitionKey` it is ignored | `TestRequiredHeaders`, `TestUnneededPartsAreIgnored` |
| Header names are case-sensitive | `TestRequiredHeaders` |
| The first value of a repeated header counts | `TestFirstOfRepeatedHeadersCounts` |
| Unknown headers are ignored | `TestUnneededPartsAreIgnored` |
| The old header `bucketName` is unknown too: with any value the request goes to the bucket of the server | `TestBucketNameHeaderIsIgnored` |
| `overwrite` is exactly `true` or `false`; missing or empty means `true`; any other spelling is 400 | `TestOverwrite` |
| A read does not look at `overwrite` | `TestOverwrite` |
| Line writes ignore `overwrite`; only line reads look at `from` and `limit` | `TestUnneededPartsAreIgnored` |
| Spaces around a header value, also at the ends of a key | not tested: NATS libraries trim them on both sides, each in its own way |

### Names

| Rule | Test |
| --- | --- |
| One leading slash is removed, for every operation and in the storage | `TestOneLeadingSlashIsIgnored`, `TestValidKeys` |
| Keys: at most 1000 bytes, and it is bytes that count | `TestInvalidKeys`, `TestValidKeys`, `TestEveryRequestIsCounted` (the storage is not even asked) |
| Keys: valid UTF-8, no backslash, no empty, `.` or `..` segment | `TestInvalidKeys` |
| Keys: no control character, not only white space, by the complete Unicode properties | `TestEveryControlCharacterAndWhiteSpaceIsRefused` (CR and LF cannot travel in a header) |
| Everything else is allowed and stored under exactly this key | `TestValidKeys` |
| No normalisation, decoding or case folding | `TestUnicodeFormsStayDistinct`, `TestValidKeys`, `TestMissingThings` |
| No segment may be `manifest.json` or `<digits>.bin`; anything that only looks alike is allowed | `TestInvalidKeys`, `TestValidKeys` |
| Keys inside keys do not disturb each other, and a listing of the bucket shows every file | `TestKeysInsideKeys` |
| A key that only the storage refuses is 400 | `TestNamesTheStorageRejects` |

### Sizes

| Rule | Test |
| --- | --- |
| Bodies from nothing to the largest NATS message are stored and returned byte by byte | `TestBinaryFidelity` |
| The largest readable object has exactly `max_payload` - 31 bytes, a larger one is 413 | `TestSizesAroundTheReplyLimit`, `TestObjectsTooLargeForOneReply` |
| That limit follows the `max_payload` of NATS, also when it changes | `TestTheReplyLimitFollowsNATS` |
| A line write takes at most `max_payload` - 256 bytes, a larger one is 413 | `TestLargestLineWrite`, `TestTheReplyLimitFollowsNATS` |
| A write above `max_payload` | not a rule for the server: NATS refuses it |

### Replies

| Rule | Test |
| --- | --- |
| Exactly one header, `nimbusStatus`, except for objects of a line, with a known code of three digits, in a block of 31 bytes | every reply; byte by byte for each code: `TestReplyHeaderBytes` |
| A read returns exactly the stored bytes | `TestBinaryFidelity`, `TestCachedObjectsAreCopies`, `TestObjectsWrittenDirectlyAreReadable`, C `TestRepliesNeverGetMixedUp` |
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
| 400 for a missing or invalid header, or the wrong shard | `TestRequiredHeaders`, `TestShardVectors`, `TestOverwrite`, `TestInvalidKeys` |
| 403 does not exist | every reply |
| 404 for a missing object | `TestMissingThings` |
| 500, and never 404 or an empty line, when the bucket is missing | `TestBucketIsDeleted`, `TestStorageErrors`, `TestStorageErrorsOfLineWrites` |
| 500 when the storage denies access or refuses the credentials | `TestAccessIsWithdrawn`, `TestStorageErrors` |
| That 500 does not name the bucket, but the log does | `TestBucketIsDeleted`, `TestAccessIsWithdrawn` |
| 500 for a line that is damaged or has a manifest of another format | `TestDamagedLine`, `TestManifestOfAnotherFormat` |
| 409 only when `overwrite` is `false` and the object exists | `TestOverwrite`, C `TestCreateOnlyRaceInOneInstance` |
| 413 | see Sizes |
| 500 for an answer of the storage that nobody expects | `TestStorageErrors` |
| 500 after a panic in a worker, and the worker goes on | not testable from outside: no request causes a panic |
| 503 when the queue is full, at once, and the request is never executed | `TestBusyServerAnswersAtOnce`, S `TestOverload` |
| 503 when all line readers and their queue are taken | `TestFullLineReaders`, `TestDefaultLineReaders` |
| 503 when the request took too long | `TestExpiredRequestsAreNeverExecuted`, R `TestStorageHangs` |
| 503 when the storage is unreachable | R `TestStorageDown` |
| 503 when the storage is too busy, timed out or failed (5xx, 429, `RequestTimeout`) | `TestStorageErrors` |
| "No responders" when nobody is subscribed | `TestShards` |

### Create-only writes

| Rule | Test |
| --- | --- |
| Exactly one winner, also across instances, and its data stays | C `TestCreateOnlyRaceInOneInstance`, C `TestCreateOnlyRaceAcrossInstances` |
| The storage decides in the same request, without a look before | `TestOneStorageRequestPerOperation` |
| Sent to the storage once, never retried | `TestStorageErrors`, `TestShortStorageTroubleIsHiddenFromReads`, `TestBrokenConnectionDuringAWrite`, R `TestLostAnswerToCreateIsNotAConflict` |
| The first reply is never a false 409: a lost answer is 503 | R `TestLostAnswerToCreateIsNotAConflict` |
| The same when S3 reports overlapping conditional writes (`ConditionalRequestConflict`) | `TestCreateOnlyAnswersOfTheStorage` |

### Line writes

| Rule | Test |
| --- | --- |
| The reply is `{"error":"","status":200,"position":n}`; positions start at 1 and have no gaps | `TestLineWriteThenRead`, `TestLineWriteBodyIsStrict` in `harness`, C `TestLineWritersOfOneServer` |
| A point and a line under one name do not see each other: 404 both ways | `TestPointAndLineDoNotMix` |
| Several servers may append to one line at once | C `TestLineWritersOfTwoServers` |
| Line writes of one line happen in the order of arrival, one after the other | C `TestOrderedLineWrites`, C `TestLineWritesOfOneLineNeverOverlap` |
| Acknowledged only when stored, and then never lost | C `TestNoLineWriteIsAcknowledgedBeforeItIsStored`, S `TestLines`, R all that use traffic |
| One conditional PUT per write, never retried | `TestOnePUTPerLineWrite`, `TestStorageErrorsOfLineWrites` |
| An unclear outcome is 503. The object can be there or arrive later, and the line stays right | `TestLostAnswersOfLineWrites`, `TestLateLineWrites`, `TestLineWriteDeadline` |
| A PUT that the network repeats is recognised as the own one | `TestRepeatedLineWrites` |
| Files that others wrote are found and never replaced | `TestLineWriteBehindFilesOfOthers` |
| While the end is unknown nothing is written | `TestLineWriteWhileTheEndIsUnknown` |

### Line reads

| Rule | Test |
| --- | --- |
| Objects come in order with their position, then one last message with `next` and `end` | every page: `harness.PageRules`; the checker itself: `TestPageRulesAreStrict` in `harness` |
| `from` and `limit`: defaults, 1000 at most, plain decimals, empty is missing, anything else is 400 | `TestLineReadPages`, `TestInvalidPages`, `TestLongestPage` |
| A page ends after 8 MiB | `TestPagesEndByTheirSize` |
| A page ends before the deadline, with what it has | `TestPagesEndBeforeTheDeadline` |
| Behind the end only the last message comes; without a line 404 | `TestLineReadPages`, `TestMissingThings` |
| `end` is never true when more was acknowledged before the request | C `TestOrderedLineWrites`, `TestLineReadSeesFilesOfOthers` |
| Objects of every size, also empty ones; one that is too large for a message is 413 | `TestObjectsOfEverySize` |
| A missing file in the middle is 500 | `TestDamagedLine` |
| A failure after the first object comes with `next`, before it as a plain error | `TestStorageErrorsDuringAPage` |
| A client that goes away does not block a reader | `TestClientDisappearsDuringAPage` |

### Ordering

| Rule | Test |
| --- | --- |
| One instance never works on two requests for one object at the same time, by either of its names | C `TestOneObjectIsNeverProcessedTwiceAtOnce` |
| One instance keeps the order of requests for one object | C `TestOrderedRequestsForOneObject`; under overload, for every read and the final content: S `TestOverload`, S `TestHotKey`, S `TestManyShards` |
| A write is acknowledged only when it is stored | C `TestNoWriteIsAcknowledgedBeforeItIsStored` |
| A read after an acknowledged write sees it or a newer one, also across instances | C `TestAcknowledgedWritesAreNeverUndone`, C `TestReadYourWrite`, C `TestReadYourWriteAcrossInstances`, C `TestLastWriteWinsAcrossInstances` |
| No acknowledged write is lost or replaced by an older one | S all, R `TestServerCrash`, R `TestNATSRestartUnderLoad`, R `TestStorageRestartUnderLoad`, `TestShutdownUnderLoadAnswersEverything`: the ledger compares the storage with every write |
| A read never returns half a write | C `TestReadsNeverSeeHalfAWrite` |
| Several instances on one bucket need `db.pointCacheMb: 0` | C all tests with two servers run like that |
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
| `db.lineReaders`, `db.maxConcurrentReads`, `db.pointCacheMb`, `db.manifestCacheMb` | `TestEverySettingHasAnEffect`, `TestPointCacheOff`, `TestPointCacheBudget`, `TestManyLinesInASmallManifestCache` |
| `nats.url`: several URLs, a scheme that is left out, except with credentials from the second on | `TestValidSettingsAreAccepted`, `TestInvalidSettingsFailStartup`, `TestSpecialCharactersInTheNATSLogin` |
| `nats.subjectPrefix`: ASCII letters, digits, `_`, `-`, `:`, single dots | `TestInvalidSettingsFailStartup`, `TestTwoDatabases` |
| `blob.bucket`: required, and what the strict S3 rules forbid is refused, whatever the storage says | `TestInvalidBucketNamesFailStartup` |
| `blob.bucket`: everything that is allowed works, such as 3 or 63 characters, a digit first, dots, hyphens | `TestValidBucketNames` |
| Deployments with their own prefix and bucket do not see each other | `TestTwoDatabases` |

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
| The documented NATS permissions are enough, also for a page of 1000 objects | `TestLeastNATSPermissions` |
| A reply subject outside the inboxes gets nothing; the server says so in a metric and goes on | `TestReplySubjectOutsideTheInboxes` |
| With the recommended permissions one inbox is good for any number of requests | `TestOneInboxForManyRequests` |
| A denied subscription fails the start | `TestLeastNATSPermissions` |
| `s3:GetObject` and `s3:PutObject` are enough for MinIO, no right to list is needed | `TestLeastStoragePermissions`, and the key of the shared stack |
| Without `s3:ListBucket` AWS answers 403 for a missing object, and the server does not start | `TestMissingObjectsThatLookForbidden`, by a proxy that answers like AWS |
| A key that may not write is noticed at the first write, which is 500 | `TestReadOnlyKey` |

## [Metrics](../devdocs/metrics.md)

| Rule | Test |
| --- | --- |
| Classic Prometheus text, not OpenMetrics | `TestMetricsAreClassicPrometheusText` |
| Names, types, labels, label values and buckets | `checkFamilies` in `TestEveryRequestIsCounted` and `TestHostileHeadersStayOutOfMetrics` |
| Bucket names, keys and error texts are never labels | `TestHostileHeadersStayOutOfMetrics` |
| The common series exist from the start at zero, also those of the histograms | `TestMetricsBeforeTheFirstRequest` |
| Each request is counted once, with its operation and status, whether answered, refused or expired | `TestEveryRequestIsCounted`, `TestBusyServerAnswersAtOnce`, `TestExpiredRequestsAreNeverExecuted`, `TestStorageErrors` |
| The request duration is in seconds and includes the wait in the queue | `TestDurationsAreSeconds`, `TestRequestDurationIncludesTheQueue` |
| Each storage call is counted once, with its operation and result, the retries of a read included | `TestEveryRequestIsCounted`, `TestStorageErrors`, `TestLeastStoragePermissions` |
| Payload sizes in bytes, of successful requests only, in the right bucket | `TestEveryRequestIsCounted` |
| `nimbusdb_queued_requests`, `nimbusdb_in_flight_requests`, never more than `db.workerCount` | `TestBusyServerAnswersAtOnce`, `TestDefaults` |
| Hits, misses, evictions and size of both caches | `TestCacheMetrics`, `TestPointCacheBudget`, `TestManyLinesInASmallManifestCache` |
| Pages and objects of line reads, searches for the end, failed manifest writes | `TestLineMetrics` |
| Keys that are never cached again | `TestUnknownOutcomeEndsCaching` |
| `nimbusdb_dropped_messages_total` stays 0 | S all. Making it grow needs a broken server |
| `nimbusdb_nats_connected`, `nimbusdb_nats_reconnects_total` | R `TestNATSRestart` |
| `nimbusdb_build_info` is 1 and has `version` and `commit` | `TestMetricsBeforeTheFirstRequest`, `TestCommandLine` |
| `process_resident_memory_bytes`, `process_cpu_seconds_total` | `TestMetricsBeforeTheFirstRequest` |

## [Behaviour](../devdocs/README.md)

### Requests

| Rule | Test |
| --- | --- |
| Invalid requests are answered without the storage or a worker | `TestEveryRequestIsCounted`, `TestBusyServerAnswersAtOnce` |
| The deadline counts from receipt; a request that is late does not touch the storage | `TestExpiredRequestsAreNeverExecuted` |
| At most `db.workerCount` storage operations at the same time | `TestDefaults` |
| One busy object holds up only those that share its worker | S `TestHotKey` |
| Memory is bounded by the queues and the caches | S `TestLargePages`, S `TestPointCacheStaysInItsBudget`, S `TestOverload`, S `TestLargeObjects`, S `TestMemoryIsBoundedWhenStorageHangs` |
| A read is one GET, a write one PUT, never a multipart upload | `TestOneStorageRequestPerOperation` |
| Layout: a point is `<key>/0.bin`, a line `<key>/0000000001.bin` and so on, plus `<key>/manifest.json`; plain S3 objects, both ways | `TestWriteThenRead`, `TestObjectsWrittenDirectlyAreReadable`, `TestLineWriteThenRead`, `TestLineReadSeesFilesOfOthers` |
| An object that is too large is refused without downloading it | `TestTooLargeObjectsAreNotDownloaded` |
| Reads are tried up to three times, within the deadline | `TestShortStorageTroubleIsHiddenFromReads`, `TestStorageErrors`, R `TestStorageHangs` |
| Every write is sent once; without an answer it is a 503, and after one that nobody expects a 500 | `TestBrokenConnectionDuringAWrite`, `TestShortStorageTroubleIsHiddenFromReads`, `TestStorageErrors`, C `TestAcknowledgedWritesAreNeverUndone` |

### Manifest

| Rule | Test |
| --- | --- |
| Written at multiples of 64 only, after the reply, and only over the version that the server knows | `TestManifestIsWrittenEvery64Objects`, `TestManifestIsWrittenAfterTheReply` |
| A hint: missing, wrong or damaged, the files decide | `TestTheManifestIsOnlyAHint` |
| A failed write of it does no harm, and the next one works again | `TestFailedManifestWritesDoNoHarm`, `TestManifestIsWrittenAgainAfterAConflict` |
| Another format: 500 for the line, and the file is not touched | `TestManifestOfAnotherFormat` |
| The end is found with few requests | `TestFindingTheEndOfALine` |
| A restart goes on with the line | `TestRestartGoesOnWithTheLine` |

### Point cache

| Rule | Test |
| --- | --- |
| A second read needs no storage | `TestPointCache` |
| A read after an acknowledged write is never older | C `TestCachedReadYourWrite`, S `TestHotKey` |
| Failures are not cached | `TestFailuresAreNotCached` |
| After an unclear write the key is never cached again | `TestUnknownOutcomeEndsCaching`, `TestAnswersThatLeaveTheOutcomeOpen` |
| The same when the connection broke during the write | `TestBrokenConnectionDuringAWrite` |
| A write that certainly failed does not have this effect | `TestWritesWithAKnownFailureKeepTheCacheRight` |
| It stays in its budget, keeps what is in use, and takes nothing above an eighth of it | `TestPointCacheBudget`, S `TestPointCacheStaysInItsBudget` |
| Nothing is put into it before `db.pointCacheDelay` is over, so a write from before a restart is seen | `TestPointCacheIsNotFilledRightAfterTheStart`, `TestWriteThatArrivesAfterARestart` |
| 0 switches it off; then a change in the storage shows at once | `TestPointCacheOff`, C `TestLastWriteWinsAcrossInstances` |

### Startup

| Rule | Test |
| --- | --- |
| Every failure ends with exit code 1: settings, NATS, bucket, key, subscription, HTTP port in use | `TestInvalidSettingsFailStartup`, `TestLeastNATSPermissions` |
| A bucket that is missing or forbidden, or wrong credentials, end the start. The log names the bucket and the setting | `TestUnusableBucketEndsTheStart` |
| When the storage gives no clear answer the server starts, within `db.requestTimeout`, and answers 503 until the storage is back | `TestUnclearAnswerDoesNotStopTheStart`, R `TestStorageIsDownAtTheStart` |
| The order of the steps | not testable from outside, except that `/ready` comes when requests work: every `StartServer` |

### Shutdown

| Rule | Test |
| --- | --- |
| SIGINT and SIGTERM do the same; exit code 0 when clean | `TestIdleServerStopsCleanly`, `TestDrainingServerIsNotReadyButAlive` |
| A second SIGINT or SIGTERM ends the process at once, exit status not 0 | `TestSecondSignalEndsTheServerAtOnce` |
| `/ready` is 503 first, then nothing new arrives, `/health` answers until the end | `TestDrainingServerIsNotReadyButAlive` |
| Everything that arrived is answered, also what NATS had just sent | `TestShutdownForgetsNothingOnTheWay`, `TestShutdownUnderLoadAnswersEverything`, R `TestServerRestartUnderLoad`, R `TestRollingRestartIsInvisible` |
| A page that is being sent ends with a last message | `TestShutdownEndsAPage` |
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
