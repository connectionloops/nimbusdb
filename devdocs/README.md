# Nimbus Architecture and Development Documents

- [API](api.md): concepts, examples, and the wire contract for clients and other server implementations
- [Configuration](config.md): settings, secrets and permissions
- [Metrics](metrics.md): what is measured, queries and alerts
- [Local Setup](local_setup.md): run Nimbus on your machine
- [Testing](testing.md): unit tests, benchmarks, end-to-end suites
- [Style Guide](style_guide.md): conventions for contributors

The rest of this page explains how the server works. It uses the words from the [concepts](api.md#concepts) of the
API, such as bucket, file name and shard.

## Overview

NimbusDb is a stateless process between NATS and an S3 compatible object store. It keeps no data of its own: every
acknowledged write is in the object store. You can run one instance or several.

Inside an instance, two kinds of code work on a request. A *callback* is the function that receives the messages of a NATS
subscription. A *worker* is a goroutine that calls the object store. Between them are queues in memory:

```
client ── NATS ──> subscription callback ──> worker queue ──> worker ──> object store
                   (one per shard)           (one per worker)   │
                     │ 400, 501, 503 (queue full)               │ 200, 400, 403, 404, 409, 413, 500, 503
client <── NATS ─────┴──────────────────────────────────────────┘
```

## Request path

1. NATS delivers the message to the callback of its shard subscription. The callback notes the time, then checks headers and
   names. Invalid requests and line operations are answered right there.
2. The callback calculates the shard of the file name, the same way the client did
   ([XXH64 mod shardCount](api.md#how-to-calculate-the-shard), in `db/shard.go`). A request that arrived on another
   shard is answered with 400.
3. The callback picks a worker by hashing the bucket and the file name (FNV-1a), and puts the request into the queue of that
   worker without ever waiting. This hash is internal and has nothing to do with the shard.
4. The worker takes requests from its queue one at a time and calls the object store. The deadline is the time of receipt
   plus `db.requestTimeout`. A request that is already late is answered with 503 without touching the object store.
5. The worker sends the reply and records the metrics.

`getShardCount` is answered in its own callback, so it keeps working while the workers are busy.

A panic while a worker handles a request is logged with its stack and answered with 500. The worker goes on.

### Why workers

- **Limited concurrency.** At most `db.workerCount` storage operations run at the same time.
- **Order.** The same object always goes to the same worker, so two requests for one object never overlap and keep the
  order in which their shard subscription received them. [Ordering](api.md#ordering) lists the limits.

### Backpressure

Backpressure means telling clients to slow down when there is too much to do. When the queue of a worker is full, the
request is refused with 503 at once. Overload is visible to clients right away instead of turning into growing latency
and memory. One very busy object fills only the queue of its own worker, which it shares with the other objects that
hash to it.

As a last resort the NATS library, nats.go, drops messages when callbacks cannot keep up with a subscription. Those
requests get no reply. Callbacks never block, so this should not happen. `nimbusdb_dropped_messages_total` shows if it
does.

### Object store access

- A read is one GET. The size is known before the content, so an object that is too large is refused without downloading it.
- A write is one PUT, never a multipart upload. A create-only write is a PUT with `If-None-Match: *`, which the object store
  checks atomically.
- The MinIO library tries reads and plain writes up to three times, always within the deadline. A create-only write is
  sent once: a retry could find the object its own first attempt created and report a conflict that is none. See
  [the API](api.md#409-on-a-create-only-write).

## Startup

In this order, and each failure ends the process with exit code 1:

1. Read arguments and [configuration](config.md).
2. Connect to NATS.
3. Check that the object store answers and accepts the key (at most 10 s).
4. Start the workers and subscribe. NimbusDb waits for the NATS server to confirm, so a denied subscription is a failure.
5. Start the HTTP server.

NimbusDb does not wait for NATS or the object store to appear. Whatever runs it has to restart it.

## Shutdown

SIGINT and SIGTERM start a graceful shutdown. A second SIGINT or SIGTERM during the shutdown ends the process at once:
nothing more is answered or flushed, and the exit status is not 0. The order of a graceful shutdown matters:

1. `/ready` turns to 503.
2. Drain all subscriptions: NATS sends nothing new, and the callbacks finish what was delivered.
3. Close the worker queues. This must come after step 2, because a callback that sends to a closed queue would panic.
4. Wait until the workers have answered everything that was queued.
5. Drain the NATS connection, so the last replies reach the NATS server.
6. Stop the HTTP server. `/health` answers until then.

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
| `db` | The API: subscriptions, validation, the shard of a file name (`shard.go`), workers, replies |
| `blob` | Object store access. Turns storage errors into a few typed errors. |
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

There are always more shards than nodes. A node is one running NimbusDb process. In distributed mode a metadata cluster, a group of processes that agree with each other by the
[Raft](https://raft.github.io) protocol, assigns each shard to exactly one data node, the **shard owner**. Only the
owner subscribes to `{prefix}.shards.{shardId}.op`, so all requests of a shard are processed by one node, and those
for one object in the order in which they arrive. That closes the gap that several instances leave today:
[order across instances](api.md#ordering).

When nodes join, leave or fail, the metadata cluster assigns shards again. The list of shards a node serves therefore
changes while it runs. It is runtime state, not configuration: it starts empty, is filled by the assignment, and is not
stored anywhere on the node.

What is already in place for this:

- Clients send every request to the subject of one shard, calculated from the
  [file name](api.md#how-to-calculate-the-shard), and the server checks it. Clients will not have to change.
- The server subscribes per shard, with the shard ids from `configurations.State`. In single mode that state holds all
  shards from the start and never changes.
- The queue group of the shard subscriptions is already called `shard-owners`.

What is missing: the metadata cluster, the assignment, and subscribing and unsubscribing while requests are running.

## Known limits

- **No order across instances.** Several instances can share the load, but then requests for one object can overtake each
  other. Fixing this needs distributed mode, see [Planned: shard ownership](#planned-shard-ownership).
- **No cache.** Every read goes to the object store.
- **Only saving and reading single objects.** There is no request to delete, list or search files. [Line write and
  line read](api.md#the-four-operations) (types 2 and 3) are the next thing to be built. Until then they are answered with 501.
- **No way to create buckets.** `CreateBucket` in `blob` sets up versioning and cleanup, but no request reaches it. The two
  cleanup settings therefore have no effect. See [Buckets](config.md#buckets).
- **Object size.** An object must fit into one NATS message. See [Sizes](api.md#sizes).
- **No access control of its own.** See the [trust model](config.md#trust-model).
- **Tested with MinIO only.** Another S3 compatible store must support `If-None-Match: *` on PUT.

## Releases

A push to `main` runs all checks and then publishes `connectionloops/nimbusdb` to Docker Hub for amd64 and arm64, as
`latest` and under a new version. The version comes from the commit messages, see the
[Style Guide](style_guide.md#commit-messages).
