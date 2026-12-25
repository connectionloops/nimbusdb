# NimbusDb API

Nimbus uses NATS request-reply to accept read, write and other requests. This document is the complete wire contract:
everything a client, or another server implementation, has to agree on. The end-to-end tests
([e2e/README.md](/e2e/README.md)) check it against a running server.

`{prefix}` is the setting `nats.subjectPrefix`, by default `nimbus`.

| Subject | Queue group | Purpose |
| --- | --- | --- |
| `{prefix}.config.getShardCount` | `common_config_qg` | [Get shard count](#get-shard-count) |
| `{prefix}.shards.{shardId}.op` | `shard-owners` | [Operations on objects](#operation-types), on the shard of their [partition key](#shards-and-partition-keys) |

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
- Clients need the value to [calculate the shard](#how-to-calculate-the-shard) of a request, and should cache it. It
  changes only when the server configuration changes; see [When the shard count changes](#when-the-shard-count-changes).

## Shards and partition keys

NimbusDb spreads requests over a fixed number of shards, 16 by default. Each shard has its own subject,
`{prefix}.shards.{shardId}.op`, with shard ids from 0 to shardCount - 1. **The client chooses the shard**: it sends every
request with a partition key, calculates the shard of that key, and publishes to the subject of that shard. The server
repeats the calculation and refuses a request that arrives on the wrong shard.

### What a partition key is

A partition key is a text you pick for a request. It says which requests belong together: all requests with the same key
go to the same shard. Good keys are the id of whatever your objects belong to, such as a tenant, a customer or a device,
or simply the name of the object.

How to choose one:

- **Use the same key for the same object, always, for reads and for writes.** The [order](#ordering) of requests for an
  object is only kept within one shard. The easiest way to get this right is a fixed rule in your client that derives
  the key from the object, for example "the key is the tenant id" or "the key is the file name".
- **Requests with the same key share a shard.** Group what should stay together and in order. Objects that have nothing
  to do with each other are better off with different keys.
- **One very busy key is one very busy shard.** A shard cannot be split. Requests spread evenly over the shards only
  when there are many different keys with a similar load. A key like `"all"` puts everything on one shard.

The partition key is not part of the name of an object. An object is its bucket and file name, and the key only chooses
the way a request takes.

### Rules for the key

- 1 to 1024 bytes of valid UTF-8, without control characters (Unicode category Cc). Everything else is allowed.
- The key is hashed exactly as sent, byte by byte. There is no Unicode normalisation, no trimming and no case folding:
  `Tenant-7` and `tenant-7` are different keys, and so are `/visits/42` and `visits/42`.
- Avoid spaces at the start or end. NATS clients trim header values, so the server would see another key than the one
  you hashed, and refuse the request.

### How to calculate the shard

```
shardId = XXH64(partitionKey, seed 0) mod shardCount
```

- XXH64 is the 64-bit variant of [xxHash](https://xxhash.com). Use a library; there is one for every common language.
- The input is the UTF-8 bytes of the key, the seed is 0.
- **The hash is an unsigned 64-bit number. Calculate the remainder unsigned!** In languages without unsigned 64-bit
  integers (Java, JavaScript, some SQL dialects) the usual `%` gives a wrong or negative shard for about half of all keys.
  Use what the language offers for this, such as `Long.remainderUnsigned` in Java or `BigInt` in JavaScript.
- `shardCount` comes from [Get Shard Count](#get-shard-count).

In Go:

```go
import "github.com/cespare/xxhash/v2"

func shardOf(partitionKey string, shardCount uint64) uint64 {
	return xxhash.Sum64String(partitionKey) % shardCount
}

subject := fmt.Sprintf("nimbus.shards.%d.op", shardOf("tenant-8", 16)) // nimbus.shards.12.op
```

In Python, with the package `xxhash`:

```python
import xxhash

def shard_of(partition_key: str, shard_count: int) -> int:
    return xxhash.xxh64(partition_key.encode("utf-8"), seed=0).intdigest() % shard_count
```

### Test vectors

Check your implementation against these before you use it. They were made with the C reference library of xxHash. The
table has keys of more than 32 bytes, which XXH64 treats differently, and hashes with the highest bit set, for which
signed arithmetic gives another result in the column for 10 shards.

| partitionKey | XXH64 (hex) | 16 shards | 10 shards | 256 shards |
| --- | --- | --- | --- | --- |
| `a` | `d24ec4f1a98c6e5b` | 11 | 5 | 91 |
| `42` | `6de6f5d076d742b9` | 9 | 1 | 185 |
| `tenant-7` | `bbca4da734d085ff` | 15 | 1 | 255 |
| `tenant-8` | `3184859a4d8f6dbc` | 12 | 0 | 188 |
| `visits/42` | `5cf1f2e7cf359361` | 1 | 5 | 97 |
| `Zürich` | `85f1debcbb1a8279` | 9 | 3 | 121 |
| `東京` | `954cd0c831e41454` | 4 | 4 | 84 |
| `3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90` | `8cb4d84f6624c81a` | 10 | 4 | 26 |
| `customers/3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90/orders/2026-12-24/000042` | `ac1db7229685b76c` | 12 | 2 | 108 |

`Zürich` is in the composed form (NFC): 7 bytes, with `ü` as `c3 bc`.

### What the server checks, and what it cannot notice

For every point write and point read the server checks that

- the header `partitionKey` is there and follows the [rules](#rules-for-the-key), and
- the key belongs to the shard on whose subject the request arrived.

If not, the reply is 400 and nothing is read or written. A client with a wrong hash, a wrong seed, signed arithmetic or
an old shard count therefore fails at once, for most of its keys, instead of quietly using other shards than everybody
else.

The server **cannot** notice that two clients use different keys for the same object. Both keys are valid, each request
is on the shard of its own key, and both reach the object. Within one instance the two requests still never overlap, but
their order is no longer defined. Keeping to one key per object is your job.

A shard id outside the range has no subscriber. NATS answers "no responders".

### When the shard count changes

The shard count is a setting of the server, and it should not change while clients are running: with another count most
keys belong to another shard. If it does change, a client that still uses the old count gets a 400 for the keys whose
shard has moved, or "no responders" for a shard that no longer exists. So after a 400 or "no responders", ask for the
[shard count](#get-shard-count) again. If it has changed, calculate the shard again and retry once. If it has not, the 400
has another cause and a retry will not help.

### Shard owners

Today every instance serves all shards. The plan is that each shard gets exactly one owner; see
[Planned: shard ownership](/devdocs/README.md#planned-shard-ownership). Nothing in this contract changes for clients when
that happens.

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
| `partitionKey` | for types 0 and 1 | see [Rules for the key](#rules-for-the-key). It must belong to the shard of the subject. |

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
| 400 | A header is missing or invalid, the partition key does not belong to the shard the request was sent to, or the object store does not accept the object name (for example a path segment of more than 255 bytes on MinIO) | No, fix the request. After a change of the shard count see [above](#when-the-shard-count-changes). |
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
- **Order across shard subjects.** Requests for one object must always carry the same partition key, which puts them
  on the same shard. The server does not check this, see
  [what it cannot notice](#what-the-server-checks-and-what-it-cannot-notice).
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

The examples use the partition key `tenant-8`. With the 16 shards of the local stack it belongs to shard 12, see the
[test vectors](#test-vectors).

```bash
nimbus nimbus.shards.12.op -H type:0 -H partitionKey:tenant-8 -H bucketName:nimbus-data -H fileName:/visits/42 "some-data"
```

```
nimbusStatus: 200

{"error":"","status":200}
```

Send it again with `overwrite: false`:

```bash
nimbus nimbus.shards.12.op -H type:0 -H partitionKey:tenant-8 -H bucketName:nimbus-data -H fileName:/visits/42 \
  -H overwrite:false "other-data"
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
nimbus nimbus.shards.12.op -H type:1 -H partitionKey:tenant-8 -H bucketName:nimbus-data -H fileName:visits/42 ""
```

```
nimbusStatus: 200

some-data
```

An object that does not exist:

```bash
nimbus nimbus.shards.12.op -H type:1 -H partitionKey:tenant-8 -H bucketName:nimbus-data -H fileName:visits/43 ""
```

```
nimbusStatus: 404

{"error":"object or bucket does not exist","status":404}
```

The same request on another shard than the one of its key:

```bash
nimbus nimbus.shards.3.op -H type:1 -H partitionKey:tenant-8 -H bucketName:nimbus-data -H fileName:visits/42 ""
```

```
nimbusStatus: 400

{"error":"wrong shard for this 'partitionKey' header: the shard id is XXH64(partitionKey) modulo the shard count, calculated with unsigned numbers","status":400}
```

### 2. and 3. Collection operations

Reserved for writing to and streaming from collections. They are not implemented: every request with type 2 or 3 is
answered with 501, whatever its other headers say. Those headers have no defined meaning yet, and a partition key is
neither required nor checked.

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
