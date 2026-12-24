# NimbusDb API

Nimbus uses NATS request-reply to accept read, write and other requests. This document is the complete wire contract:
everything a client, or another server implementation, has to agree on. The end-to-end tests
([e2e/README.md](/e2e/README.md)) check it against a running server.

`{prefix}` is the setting `nats.subjectPrefix`, by default `nimbus`.

| Subject | Queue group | Purpose |
| --- | --- | --- |
| `{prefix}.config.getShardCount` | `common_config_qg` | [Get shard count](#get-shard-count) |
| `{prefix}.shards.{shardId}.op` | `shard-owners` | [Operations on objects](#operation-types), `shardId` from 0 to shardCount - 1 |

All instances subscribe with these queue groups, so NATS gives each request to exactly one of them.

## Trying it out

The examples run against the local stack (`make up`, see [Local Setup](/devdocs/local_setup.md)) and need the
[NATS CLI](https://github.com/nats-io/natscli). Define this helper first:

```bash
nimbus() {
  nats --no-context --server nats://nimbusdb-client:throwaway-client-password@localhost:14222 --timeout 15s req "$@"
}
```

`--no-context` matters: without it the CLI uses the context you selected last, which may be a real cluster.

The CLI is fine for trying things, but not for exact bytes: it treats the body as a Go template, prints an empty reply as
`nil body` and adds line breaks to the output.

## Get Shard Count

**Requester**: NimbusDb client<br />
**Responder**: Any NimbusDb instance

```bash
nimbus nimbus.config.getShardCount ""
```

```
nimbusStatus: 200

{"shardCount":16}
```

- Headers and body of the request are ignored.
- Clients should cache the value. It changes only when the server configuration changes.

## Shards

Clients are expected to be shard aware: they calculate the shard id from the partition key with the formula
**hash(partitionKey) mod shardCount** and send the request to the subject of that shard.

> **The hash algorithm is not fixed yet.** It must be decided, and written down here with test vectors, before the first
> client is built. Two clients with different hashes would send requests for the same object to different shards.

What the server does today:

- It does not check that an object belongs to the shard it was requested on. Every shard subject reaches every object.
- The shard only decides which subscription delivers the request, and so the [order](#ordering) of requests.
- A shard id outside the range has no subscriber. NATS answers "no responders".

The shard numbers in the examples below are arbitrary.

## Requests

### Operation Types

| `type` | Operation | State |
| --- | --- | --- |
| `0` | [Save an object (point write)](#0-save-an-object-point-write) | available |
| `1` | [Read an object (point read)](#1-read-an-object-point-read) | available |
| `2` | Collection write | [reserved](#2-and-3-collection-operations) |
| `3` | Collection read | [reserved](#2-and-3-collection-operations) |

### Headers

Header names are case-sensitive. If a header occurs more than once, the first value counts. Unknown headers are ignored.

| Header | Required | Value |
| --- | --- | --- |
| `type` | yes | exactly `0`, `1`, `2` or `3` |
| `bucketName` | for types 0 and 1 | see [Bucket names](#bucket-names) |
| `fileName` | for types 0 and 1 | see [File names](#file-names) |
| `overwrite` | no, only used by writes | exactly `true` (default) or `false` |

An empty value counts as missing. Values are compared byte by byte: any other spelling is refused with 400. That holds
for `01`, `+1` and `1.0` as a type, and for `True`, `TRUE`, `T`, `1`, `0` and `f` as `overwrite`. Every implementation of
this API must refuse them too. A read does not look at `overwrite` at all.

### Bucket names

The strict S3 rules:

- 3 to 63 characters: lowercase letters, digits, dots and hyphens
- starts and ends with a letter or digit
- no `..`, `.-` or `-.`
- not an IP address

The bucket must exist. NimbusDb has no request to create one.

### File names

One leading slash is removed: `/visits/42` and `visits/42` are the same object, and the object store holds it as
`visits/42`. What is left must be:

- not empty, not made of white space only (Unicode property White_Space), and at most 1024 bytes
- valid UTF-8, without control characters (Unicode category Cc) and without backslashes
- free of empty, `.` and `..` path segments. This also forbids `a//b`, a second leading slash and a trailing slash.

Names are compared byte by byte. There is no Unicode normalisation, percent-decoding or case folding.

A name that breaks one of these rules is refused with 400, and so is a name the object store itself does not accept.
On MinIO that is a name with a path segment of more than 255 bytes.

One thing to avoid although it passes these rules: spaces at the start or end of a name. NATS clients trim header
values, so the name would change on the way.

### Sizes

NATS counts headers and body towards its `max_payload` (1 MiB by default in NATS).

- **Write**: headers and body together must fit into `max_payload`. NATS, not NimbusDb, enforces this: client libraries
  usually refuse to send the message, and the NATS server closes the connection of a client that sends it anyway.
- **Read**: the largest object that can be returned is `max_payload` minus 31 bytes for the reply header (1,048,545 bytes
  with 1 MiB). Larger objects are answered with 413.

Everything written through NimbusDb fits into a reply. A 413 only happens for objects that were put into the bucket
directly, or after `max_payload` was lowered.

## Replies

Every reply has exactly one header `nimbusStatus` with one of the [status codes](#status-codes). **Decide by this header,
never by the body**: a stored object can look exactly like an error.

On the wire the header block of a reply is exactly these 31 bytes, with the status code of the reply in place of `200`:
`NATS/1.0\r\nnimbusStatus: 200\r\n\r\n`. The read limit under [Sizes](#sizes) depends on this length.

| Reply | Body |
| --- | --- |
| Successful read | exactly the stored bytes |
| Successful write | `{"error":"","status":200}` |
| Successful getShardCount | `{"shardCount":16}` |
| Any failure | `{"error":"<text>","status":<code>}`, with the same code as in the header |

The error text is for humans. It can change at any time, so do not parse it.

An error text never contains an error of the storage or NATS library, and never a hostname, address or URL of the
infrastructure. Those details only go to the log of the server. The texts are fixed and do not repeat header values.

A message without a reply subject is processed like any other, but the result goes nowhere. Do not write that way.

### Status codes

| Code | Meaning | Retry? |
| --- | --- | --- |
| 200 | Done | - |
| 400 | A header is missing or invalid, or the object store does not accept the object name (for example a path segment of more than 255 bytes on MinIO) | No, fix the request |
| 403 | The storage key of the server may not use this bucket or object | No |
| 404 | The object or the bucket does not exist (for writes: the bucket) | No |
| 409 | `overwrite` is `false` and the object exists | No, but see [below](#409-on-a-create-only-write) |
| 413 | The object is too large for one reply | No |
| 500 | Unexpected failure | At most a few times |
| 501 | Collection operations are not implemented | No |
| 503 | The server is busy, the request took too long, or the object store is unreachable or too busy itself | Yes, with growing, randomised pauses |

Two outcomes come from NATS and have no `nimbusStatus`:

| Outcome | Meaning | Retry? |
| --- | --- | --- |
| No responders | Nobody is subscribed: no instance is running, or the prefix or shard id is wrong. The request was not processed. | Yes, with pauses |
| No reply in time | The request or the reply was lost, or the client did not wait long enough | As for 503 |

Wait longer for a reply than `db.requestTimeout` on the server (default 10 s), otherwise you give up on requests that
would still be answered.

### 503 on a write

**After a 503, or without a reply, the outcome of a write is unknown.** The object store may have applied it, or may still
apply it shortly after the reply. "Busy" alone would mean that nothing happened, but the code does not tell the reasons
apart. For a write with `overwrite: true`, send the same write again until you get another answer.

### 409 on a create-only write

The first reply to a create-only write is never a false 409: NimbusDb sends such a write to the object store once and
does not retry it. If the answer of the object store gets lost, you get a 503, and the outcome is unknown as for any
other write.

A 409 on your **retry** can still be caused by your own first attempt: you got a 503 or no reply, although the object
was stored, and the retry finds it.

If you have to know who created the object, put something unique into it (such as a request id), read it back after a 409
and compare.

## Ordering

Guaranteed:

- One instance never works on two requests for the same object at the same time.
- One instance processes requests for the same object in the order in which they arrive **on the same shard subject**.
- A create-only write (`overwrite: false`) has exactly one winner, also across instances. The object store enforces it.
- A read never returns half a write.

Not guaranteed:

- **Order across instances.** With more than one instance, NATS spreads the requests of a shard over all of them.
- **Order across shard subjects.** Requests for one object must always use the same shard.
- **Order of refused requests.** If you send A and then B without waiting, A can be refused as busy while B succeeds.
  A retry of A then overwrites B.
- **Order after a 503.** A timed-out write can still reach the object store after a later write.

If order matters, wait for the reply to one request before you send the next one for the same object. This also works
with several instances: a read sent after a successful write sees that write or a newer one.

## Operations

### 0. Save an object (point write)

**Requester**: NimbusDb client<br />
**Responder**: Shard owner (today every instance owns all shards)

This is a point write: only one object ever lives under this path, and no metadata is involved. The object can still be an
array. It just means that it is a single file on the object store.

- The body is the data, typically the MsgPack value of the object. The server stores the bytes and never parses them.
  An empty body is valid and creates an empty object.
- By default an existing object is replaced. With `overwrite: false` the write only succeeds if there is no object.

```bash
nimbus nimbus.shards.12.op -H type:0 -H bucketName:nimbus-data -H fileName:/visits/42 "some-data"
```

```
nimbusStatus: 200

{"error":"","status":200}
```

Send it again with `overwrite: false`:

```bash
nimbus nimbus.shards.12.op -H type:0 -H bucketName:nimbus-data -H fileName:/visits/42 -H overwrite:false "other-data"
```

```
nimbusStatus: 409

{"error":"object already exists","status":409}
```

### 1. Read an object (point read)

**Requester**: NimbusDb client<br />
**Responder**: Shard owner (today every instance owns all shards)

Returns the latest version of one object. The request body is ignored.

```bash
nimbus nimbus.shards.12.op -H type:1 -H bucketName:nimbus-data -H fileName:visits/42 ""
```

```
nimbusStatus: 200

some-data
```

An object that does not exist:

```bash
nimbus nimbus.shards.12.op -H type:1 -H bucketName:nimbus-data -H fileName:visits/43 ""
```

```
nimbusStatus: 404

{"error":"object or bucket does not exist","status":404}
```

### 2. and 3. Collection operations

Reserved for writing to and streaming from collections. They are not implemented: every request with type 2 or 3 is
answered with 501, whatever its other headers say. Those headers have no defined meaning yet.

```bash
nimbus nimbus.shards.12.op -H type:3 ""
```

```
nimbusStatus: 501

{"error":"collection operations are not implemented","status":501}
```

## For server implementers

How this server processes requests is described in the [architecture](/devdocs/README.md). Apart from the rules above, a
second implementation also has to match the [configuration](/devdocs/config.md), the HTTP endpoints and the
[metrics](/devdocs/metrics.md). The process exits with code 1 on every failure: invalid arguments or configuration, a
failed start, a NATS connection that is closed for good, and a shutdown that did not finish in time. It exits with code 0
after a clean shutdown and after `--help` and `--version`. See [Testing](/devdocs/testing.md#test-another-implementation) for how to check it.
