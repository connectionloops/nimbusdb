# Nimbus Architecture and Development Documents

- [API](api.md): concepts, examples, and the wire contract for clients and other server implementations
- [Configuration](config.md): settings, secrets and permissions
- [Metrics](metrics.md): what is measured, queries and alerts
- [Local Setup](local_setup.md): run Nimbus on your machine
- [Testing](testing.md): unit tests, benchmarks, end-to-end suites
- [Style Guide](style_guide.md): conventions for contributors

The rest of this page explains how the server works. It uses the words from the [concepts](api.md#concepts) of the
API, such as bucket, key, point, line and shard.

## Overview

NimbusDb is a process between NATS and one bucket of an S3 compatible object store. It keeps nothing on disk: every acknowledged
write is in the bucket. In memory it has two caches, which it can lose at any time.

Inside an instance, three kinds of code work on a request:

- A *callback* is the function that receives the messages of a NATS subscription. There is one per shard.
- A *worker* is a goroutine that calls the object store. All requests for one key go to the same worker.
- A *line reader* is a goroutine that fetches the files of a line and sends them to the client.

Between them are queues in memory:

```
client ── NATS ──> callback ──> worker queue ──> worker ──> object store
                   (per shard)                     │
                                                   └─ line reads ──> reader queue ──> line reader ──> object store
```

Each of the three can answer: the callback refuses invalid requests and those for a full queue, the worker answers point
operations and line writes, and the line reader answers line reads.

## Request path

1. NATS delivers the message to the callback of its shard subscription. The callback notes the time, then checks the headers.
   Invalid requests are answered with 400 right there.
2. The callback calculates the shard of the key, the same way the client did
   ([XXH64 mod shardCount](api.md#how-to-calculate-the-shard), in `db/shard.go`). A request that arrived on another
   shard is answered with 400.
3. The callback picks a worker by hashing the key (FNV-1a), and puts the request into the queue of that
   worker without ever waiting. This hash is internal and has nothing to do with the shard.
4. The worker takes requests from its queue one at a time. The deadline is the time of receipt plus `db.requestTimeout`. A
   request that is already late is answered with 503 without touching the object store.
5. What the worker does depends on the operation:
   - **Point read:** it takes the object from the point cache, or from the object store.
   - **Point write:** it writes one file.
   - **Line write:** it writes the next file of the line, see [Writing to a line](#writing-to-a-line).
   - **Line read:** it finds out where the line ends, and hands the request to the line readers. If their queue is full, the
     request is answered with 503.
6. The worker or the line reader sends the reply and records the metrics.

`getShardCount` is answered in its own callback, so it keeps working while the workers are busy.

A panic while a worker or a line reader handles a request is logged with its stack and answered with 500. The worker or line
reader goes on.

### Why workers

- **Limited concurrency.** At most `db.workerCount` requests run at the same time, and next to them `db.lineReaders` line reads.
- **Order.** The same key always goes to the same worker, so two requests for one key never overlap and keep the
  order in which their shard subscription received them. [Ordering](api.md#ordering) lists the limits.
- **No locks per key.** Only the worker of a key changes what the caches know about it.

### Why line readers

A line read can take seconds. If a worker did it, all other keys of this worker would have to wait. The worker only does the
short part that needs the order: it finds out how long the line is after all writes that came before. The files up to there never
change, so somebody else can read them at any time.

A line reader fetches up to `db.maxConcurrentReads` files at the same time and sends them in order. So at most
`db.lineReaders × db.maxConcurrentReads` files are in memory. After the last file it knows, it goes on one by one until there is no
next one. That is how it finds files that somebody else has written in the meantime.

A page fetches no more files once half of `db.requestTimeout` is over, counted from the receipt of the request. The other half is for
the files that are on their way and for the final message.

### Backpressure

Backpressure means telling clients to slow down when there is too much to do. When the queue of a worker or of the line readers
is full, the request is refused with 503 at once. Overload is visible to clients right away instead of turning into growing
latency and memory. One very busy key fills only the queue of its own worker, which it shares with the other keys that hash
to it.

NATS itself has no backpressure for replies: a client that reads too slowly loses messages. That is why line reads come in pages.

As a last resort the NATS library, nats.go, drops messages when callbacks cannot keep up with a subscription. Those
requests get no reply. Callbacks never block, so this should not happen. `nimbusdb_dropped_messages_total` shows if it
does.

### Object store access

- A missing bucket, a denied access and refused credentials are problems of the server, not of the client: the client gets a 500, and
  the log has the cause. A missing bucket is never reported as a missing object. The answer to a HEAD cannot always tell the two
  apart. So before a line read says that a page is behind the end of its line, it asks once more with a GET.
- A point read is one GET. The size is known before the content, so an object that is too large is refused without downloading
  it.
- A point write is one PUT, never a multipart upload. A create-only write is a PUT with `If-None-Match: *`, which the object
  store checks atomically.
- A line write is one PUT with `If-None-Match: *`, as long as the end of the line is known.
- The MinIO library tries GET and HEAD requests up to three times, always within the deadline.
- **Every write is sent exactly once.** Suppose NimbusDb repeated a write A by itself and answered it with 200, and then a newer
  write B with 200. If the first attempt of A arrived after that, the older object would win, and nobody would know. So a write
  without a clear answer ends with 503, or with 500 if the answer was unexpected, and [the client decides](api.md#unknown-outcome-of-a-write).

## Lines

How the files are named is part of the [API](api.md#files-in-the-bucket). The names are reserved: a key that contains one of them is
refused with 400. MinIO would store `a/0.bin` and `a/0.bin/0.bin` side by side, but a recursive listing shows only the first, so a
backup made from a listing would miss files without a warning.

### Writing to a line

1. The worker knows the number of the last file, from the manifest cache or by looking for [the end](#the-end-of-a-line).
2. It creates the next number, on the condition that this file does not exist. Each request has a random id, which is stored in
   the metadata of the file.
3. If the file exists already, the worker looks at its id. Its own id means that the write has worked, and only the first
   answer got lost on the way. Another id means that somebody else has this number, and the worker takes the next one. After the
   second time in a row it looks for the end again.
4. If the outcome is unknown, for example after a timeout, or when S3 reports overlapping writes (`ConditionalRequestConflict`),
   the client gets a 503 and the worker still takes the old number for the last one. If the file does arrive, the next write
   finds it in its way and takes the number after it.

So number n + 1 is only tried when number n exists, and a line has no gaps. Nothing has to be locked, and nothing is
overwritten, not even when two instances write to the same line.

### The end of a line

After a restart, or when a line is no longer in the manifest cache, NimbusDb has to find its last file. It reads
`manifest.json`, if there is one, and checks that the file it names exists. From there it asks for files at growing distances (1, 2,
4, 8 ...) until one is missing, and then searches in between. For a line of 60 files that is about a dozen short requests, once.

The manifest is written after every 64th file, after the client has got its reply. If that fails, nothing is lost: the manifest is a
hint, and the next search takes a little longer. A line with fewer than 64 files has no manifest.

After a restore the manifest can name a file that does not exist. NimbusDb then searches from the beginning, and the next manifest
write corrects it.

### Why no versioning

An object store can keep the old versions of a file. The reason to use this would be compaction, a planned function that merges many
small files of a line into a few large ones: if it replaced files, a client that is reading the line at that moment could only
finish with the old versions.

New file names solve this without versions. A file of a line never changes, and its name is never used again. So compaction can
write its result under new names, and readers finish with the files they have started with. There is nothing to lock, and no old
versions fill the bucket.

## Caches

Both caches use the same code, package `cache`: a fixed budget in bytes, and the eviction rule
[SIEVE](https://cachemon.github.io/SIEVE-website/), which removes entries that have not been used for a while.

| Cache | Holds | Saves |
| --- | --- | --- |
| Point cache | whole objects of points | the GET of a point read |
| Manifest cache | the last number of a line, and the etag of its manifest | looking for the end of the line |

The objects of line reads are not cached.

### When a point is not cached

The point cache must never return an old object. Only the worker of a key touches its entry, one request after the other:

- A read that misses the cache puts the object into it. Failures are never cached.
- A write removes the entry **before** it sends the PUT, and does not put the new object in. The next read does.

One case is left: a write with an unknown outcome, for example a timeout. The object store may still carry it out much later. If
a read filled the cache before that, the cache would be wrong from then on. So **after a point write with an unknown outcome this
key is never cached again** until NimbusDb restarts, and its reads always go to the object store. A later write that succeeds does
not change this, because the late one can still come after it.

A restart forgets these keys, but a write sent before the restart may still arrive after it. So NimbusDb puts nothing into the
point cache for the first minute after its start ([`db.pointCacheDelay`](config.md#caches)). All point reads go to the object store
until then, so expect a hit rate of zero at first.

Unknown is every outcome except a clear answer of the object store: stored, already there, too large, access denied or no such
bucket. A request that never reached the object store, for example because the queue was full, changes nothing.

NimbusDb remembers these keys in a bitmap of 1 MiB, by a hash of the key. It cannot overflow. Two keys can share a bit, and
then the second one is not cached either, which costs time but is never wrong. `nimbusdb_uncacheable_keys_total` counts how often it
happens.

All this needs a single instance: see [One instance](config.md#one-instance).

## Startup

In this order, and each failure ends the process with exit code 1, with one exception in step 3:

1. Read arguments and [configuration](config.md).
2. Connect to NATS.
3. Check the bucket: NimbusDb asks it once for an object that does not exist, and waits at most `db.requestTimeout`.
   - The object store says no, because the bucket is missing, the access is denied or the credentials are wrong: that is a failure. The
     log names the bucket and the setting.
   - There is no clear answer, because the object store is unreachable, too slow or has a problem of its own: NimbusDb logs a warning
     and **starts all the same**. Requests get a 503 until the object store is back, as in any later outage.
4. Start the workers and subscribe. NimbusDb waits for the NATS server to confirm, so a denied subscription is a failure.
5. Start the HTTP server.

NimbusDb does not wait for NATS to appear. Whatever runs it has to restart it.

## Shutdown

SIGINT and SIGTERM start a graceful shutdown. A second SIGINT or SIGTERM during the shutdown ends the process at once:
nothing more is answered or flushed, and the exit status is not 0. The order of a graceful shutdown matters:

1. `/ready` turns to 503.
2. Tell the line readers to end their pages, and drain all subscriptions: NATS sends nothing new, and the callbacks finish what
   was delivered.
3. Close the worker queues. This must come after step 2, because a callback that sends to a closed queue would panic.
4. Wait until the workers have answered everything that was queued.
5. Wait until the line readers have answered the line reads that are left. The pages are short now, but each ends with a final
   message, from which the client can go on later.
6. Drain the NATS connection, so the last replies reach the NATS server.
7. Stop the HTTP server. `/health` answers until then.

`shutdownTimeout` limits all steps together. If it runs out, NimbusDb logs what it gave up, closes the connection and
exits with code 1. After a clean shutdown the exit code is 0.

During a NATS outage step 2 closes the subscriptions without draining, because there is nobody to ask.

## NATS outages

The connection reconnects without limit, also after repeated login errors. An instance therefore survives a period in
which NATS refuses its credentials, and is back as soon as NATS accepts them again. NimbusDb reads its credentials once at
startup: new credentials need a restart.
Subscriptions are restored automatically. Requests sent during the outage never arrive, and replies can be lost, so clients
need [timeouts and retries](api.md#status-codes).

If the connection is ever closed for good, the process shuts down and exits with code 1.

## HTTP endpoints

All on `healthPort`, for GET and HEAD:

| Path | Answer |
| --- | --- |
| `/health` | 200 while the process is alive. Use it for liveness. |
| `/ready` | 200 while NATS is connected and no shutdown is running, otherwise 503. Use it for readiness. |
| `/metrics` | [Metrics](metrics.md) |

Every other path is answered with 404.

An outage of the object store does not change `/ready`. All instances share the object store, so all of them would be taken
out at the same moment. The outage shows in 503 replies and in the metrics instead.

## Package map

| Path | Content |
| --- | --- |
| `main.go` | Signals and exit code, nothing else |
| `app` | Wires everything together: startup, NATS connection, readiness, shutdown |
| `db` | The API: subscriptions, validation, the shard of a key (`shard.go`), workers, line readers, replies |
| `blob` | Object store access. Turns storage errors into a few typed errors. |
| `cache` | The cache type of the point cache and the manifest cache |
| `configurations` | Settings, validation, arguments, logging |
| `metrics` | All metrics, in a registry of their own |
| `health` | The HTTP server |
| `version` | Build information |
| `internal/s3fake` | A small object store for unit tests |
| `e2e` | [End-to-end tests](../e2e/README.md), a separate Go module |
| `deploy/compose` | Files for the local stack in `compose.yaml` |

`db` knows the object store only through the interface `db.Store`, and `app` is the only package that knows all the others.

## Planned: shard ownership

> **Planned, not built.** This section describes the design NimbusDb is heading for, called *distributed mode*. Today
> there is only *single mode*: every instance serves all shards, and `--mode distributed` is refused at startup.

There are always more shards than nodes. A node is one running NimbusDb process. In distributed mode a metadata cluster, a group
of processes that agree with each other by the [Raft](https://raft.github.io) protocol, assigns each shard to exactly one data
node, the **shard owner**. Only the owner subscribes to `{prefix}.shards.{shardId}.op`, so all requests of a shard are processed
by one node, and those for one key in the order in which they arrive. That closes the gap that several instances leave today:
[order across instances](api.md#ordering).

When nodes join, leave or fail, the metadata cluster assigns shards again. The list of shards a node serves therefore
changes while it runs. It is runtime state, not configuration: it starts empty, is filled by the assignment, and is not
stored anywhere on the node.

What is already in place for this:

- Clients send every request to the subject of one shard, calculated from the
  [key](api.md#how-to-calculate-the-shard), and the server checks it. Clients will not have to change.
- The server subscribes per shard, with the shard ids from `configurations.State`. In single mode that state holds all
  shards from the start and never changes.
- The queue group of the shard subscriptions is already called `shard-owners`.

What is missing: the metadata cluster, the assignment, and subscribing and unsubscribing while requests are running.

## Known limits

- **One instance.** With the point cache on, a second instance would return old objects. Without the cache several instances can
  share the load, but then requests for one key can overtake each other. See [One instance](config.md#one-instance). Fixing this
  needs distributed mode, see [Planned: shard ownership](#planned-shard-ownership).
- **A very late write.** If a write is still under way when NimbusDb stops, and arrives in the object store more than
  `db.pointCacheDelay` after the next start, the point cache can hide it.
- **Line reads are not cached.** Every file of every line read comes from the object store.
- **No compaction.** A line with many small objects stays many small files, and reading it needs one request per file.
- **A line write can be stored twice** if the client repeats it after a 503. NimbusDb does not recognise the repetition.
- **Nothing can be deleted, listed or searched.** There are no requests for that.
- **One bucket for each NimbusDb,** and no way to create it. See [Buckets](config.md#buckets).
- **Object size.** An object must fit into one NATS message. See [Sizes](api.md#sizes).
- **No access control of its own.** See the [trust model](config.md#trust-model).
- **Tested with MinIO only.** Another S3 compatible store must support `If-None-Match: *` on PUT.

## Releases

A push to `main` runs all checks and then publishes `connectionloops/nimbusdb` to Docker Hub for amd64 and arm64, as
`latest` and under a new version. The version comes from the commit messages, see the
[Style Guide](style_guide.md#commit-messages).
