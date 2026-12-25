# NimbusDb API

Clients talk to NimbusDb by sending messages over [NATS](https://nats.io). Each request saves or reads one object, and gets
one reply.

- [Concepts](#concepts): the words you need, with one example
- [Trying it out](#trying-it-out): real requests to copy
- [Writing a client](#writing-a-client): the steps
- [Exact rules](#exact-rules): the complete contract, for client authors and for other server implementations

## Concepts

The examples in this document use the same objects: a laboratory stores the results of medical visits, one object per visit.
For visit 42:

| Part | In the example | Closest thing you may know |
| --- | --- | --- |
| [Bucket](#bucket) | `nimbus-data` | a database |
| [File name](#object-and-file-name) | `visits/42` | a primary key |
| [Object](#object-and-file-name) | `some-data` | a row or a document |
| [Shard](#shard) | 1, calculated from `visits/42` | a partition of a database or of a Kafka topic |

This is the whole message that saves the object:

```
Subject   nimbus.shards.1.op          the address: shard 1, calculated from the file name
Headers   type: 0                     what to do: save
          bucketName: nimbus-data     which object: the bucket ...
          fileName: visits/42         ... and the name in it
Body      some-data                   the object itself
```

### Bucket

A bucket is a named container for objects, the closest thing to a database. A file name exists only once in a bucket. The
same name in another bucket is another object. Every request names its bucket, so one NimbusDb can serve many.

- **Who creates it?** You do, in the object store, before the first write. NimbusDb has no request for that. See
  [Buckets](config.md#buckets). The [local stack](local_setup.md#first-run) comes with the bucket `nimbus-data`.
- **One or several?** Start with one. Different kinds of objects can share it, because their file names tell them apart.
  Use another bucket for data that the object store should treat differently, for example with its own versioning or its own
  access policy.
- **Where the comparison stops:** a bucket has no tables, no schema, no queries and no transactions. It also does not keep
  clients apart: whoever may send requests can name every bucket that NimbusDb itself can reach. See the
  [trust model](config.md#trust-model).

### Object and file name

An object is a piece of data that you save and read as a whole, for example one document. NimbusDb stores its bytes and
never looks inside. You cannot read or change a part of it, and no request covers more than one object.

The file name is the id of the object in its bucket, like a primary key. You choose it. In the object store the object has
the same name, so other S3 tools can find it too.

- **How to build one:** from ids that you will know when you want to read the object, for example `{kind}/{id}`, as in
  `visits/42`. NimbusDb cannot list or search objects: without the name you do not find the object again.
- **It must be unique in the bucket.** If two customers can both have a visit 42, put the customer into the name:
  `customer-8/visits/42`.
- **It also decides the [shard](#shard).** For readers who know other databases: in NimbusDb the file name is the partition key.
- **Where the comparison stops:** there are no other indexes, and no reading of ranges or in sorted order. There is no
  request to delete an object either.

### Shard

A shard is one of several numbered lanes for requests. There are 16 by default. The file name decides which lane a request
takes, so all requests for one object use the same shard. The client calculates the number, because it has to send the request
to the subject of that shard. See [How to calculate the shard](#how-to-calculate-the-shard).

- **Why is it needed?** It spreads the requests over many subjects, and still keeps those for one object together and
  [in order](#ordering). In the [planned](README.md#planned-shard-ownership) distributed mode, the shard also decides which
  node does the work.
- **What about hot spots?** All requests for one file name go to one shard, and in an instance to one
  [worker](README.md#why-workers), which handles one request at a time. A shard cannot be split. Different file names spread
  over the shards by themselves.
- **How many do I need?** 16 is fine to start, and you can change it later. See [Choosing the shard count](config.md#choosing-the-shard-count).
- **Where the comparison stops:** a partition holds data, a shard does not. All shards lead to the same buckets.

### The four operations

An object is always one whole file. NimbusDb creates, replaces or reads whole files. It never changes a part of a file, and
it never adds anything to a file.

| `type` | Name | What it does | State |
| --- | --- | --- | --- |
| `0` | **Point write** | Creates one file, or replaces it as a whole | available |
| `1` | **Point read** | Reads one file | available |
| `2` | **Line write** | Saves the next object of a series as a new file of its own. The files written before are not touched. | planned |
| `3` | **Line read** | Reads the files of a series one after another, in the order in which they were written | planned |

"Line" means one object after another, like people waiting in a line. It does not mean a line of text in a file. In the
laboratory, the result of a visit is a point, and the activities of a patient are a line:

```
Point   visit 42                    [file]                      one name, one file

Line    activities of patient 7     [file 1] [file 2] [file 3]  a series of files
                                                      [file 4]  the next line write adds a new file
```

- **Create-only:** a point write with the header `overwrite: false` never replaces a file. Like an SQL `INSERT`, it fails with
  409 if the object exists. Use it when an object must never change, such as an entry of an audit trail, or when only one of
  several clients may win.
- **Collection:** the series of files that line operations work on. The code, the metrics and the text of the 501 reply call
  the line operations "collection write" and "collection read".
- **Planned, not built:** line write and line read are the next thing to be built. Today they are answered with 501. NimbusDb
  will keep a list of the files of each collection, the *manifest*, so that a line read knows the files and their order.

### NATS: subject, reply and queue group

[NATS](https://docs.nats.io/concepts/what-is-nats) is a messaging server. Clients and NimbusDb connect to NATS, and
never to each other.

- A **subject** is the address of a message, for example `nimbus.shards.1.op`. A receiver subscribes to a subject and gets
  the messages sent to it.
- With **request-reply** a client sends a message and waits for one answer. NATS client libraries have a function for this,
  usually called `request`.
- The answer of NimbusDb has a header **`nimbusStatus`** with a code as in HTTP: 200 for success, 404 if the object does not
  exist, and so on. For a successful read the body is the object itself, so the code cannot be in the body.
- A **queue group** is a name that several receivers share. NATS then gives each message to only one of them. This is how
  several instances of NimbusDb divide the work. Clients do not have to know it.

An **instance**, also called a node, is one running NimbusDb process. Today every instance serves all shards.

## Trying it out

The examples run against the local stack (`make up`, see [Local Setup](local_setup.md)) and need the
[NATS CLI](https://github.com/nats-io/natscli). Define this helper first:

```bash
nimbus() {
  nats --no-context --server nats://nimbusdb-client:throwaway-client-password@localhost:14222 --timeout 15s req "$@"
}
```

`--no-context` matters: without it the CLI uses the context you selected last, which may be a real cluster.

The CLI is fine for trying things, but not for exact bytes: it treats the body as a Go template, prints an empty reply as
`nil body` and adds line breaks to the output.

The CLI also prints a time in front of some lines, and lines about sending and receiving. The replies below leave that out.

**Ask for the number of shards:**

```bash
nimbus nimbus.config.getShardCount ""
```

```
nimbusStatus: 200

{"shardCount":16}
```

With 16 shards the file names `visits/42` and `visits/43` both belong to shard 1.
[This is how to calculate it](#how-to-calculate-the-shard).

**Save an object:**

```bash
nimbus nimbus.shards.1.op -H type:0 -H bucketName:nimbus-data -H fileName:visits/42 "some-data"
```

```
nimbusStatus: 200

{"error":"","status":200}
```

**Save it again, but only if it does not exist yet:**

```bash
nimbus nimbus.shards.1.op -H type:0 -H bucketName:nimbus-data -H fileName:visits/42 \
  -H overwrite:false "other-data"
```

```
nimbusStatus: 409

{"error":"object already exists","status":409}
```

**Read it:**

```bash
nimbus nimbus.shards.1.op -H type:1 -H bucketName:nimbus-data -H fileName:visits/42 ""
```

```
nimbusStatus: 200

some-data
```

**Read an object that does not exist:**

```bash
nimbus nimbus.shards.1.op -H type:1 -H bucketName:nimbus-data -H fileName:visits/43 ""
```

```
nimbusStatus: 404

{"error":"object or bucket does not exist","status":404}
```

**Send a request to the wrong shard,** here 3 instead of 1:

```bash
nimbus nimbus.shards.3.op -H type:1 -H bucketName:nimbus-data -H fileName:visits/42 ""
```

```
nimbusStatus: 400

{"error":"wrong shard for this 'fileName' header: the shard id is XXH64 of the file name, without its leading slash, modulo the shard count, calculated with unsigned numbers","status":400}
```

**Try a line read,** which does not exist yet:

```bash
nimbus nimbus.shards.1.op -H type:3 ""
```

```
nimbusStatus: 501

{"error":"collection operations are not implemented","status":501}
```

## Writing a client

There are no client libraries yet. With a NATS library and an xxHash library a client is small:

1. **Connect to NATS** with a user that may send requests. See [Permissions](config.md#nats-permissions).
2. **Ask for the [shard count](#get-shard-count)** and keep it.
3. For each request, **[calculate the shard](#how-to-calculate-the-shard)** from the file name.
4. **Send the request** to `{prefix}.shards.{shardId}.op` with the [headers](#headers). Wait longer for the reply than the
   server may take, which is 10 seconds by default. See [Status codes](#status-codes).
5. **Look at the header `nimbusStatus`** of the reply, and only then at the body.
6. **Retry only what the table of [status codes](#status-codes) allows**, with pauses. After a 503 or without a reply, a write
   [may have happened or not](#503-on-a-write).

If the order of two requests for one object matters, wait for the first reply before you send the second. See
[Ordering](#ordering).

## Exact rules

From here on, this document is the complete wire contract: everything a client, or another server implementation, has to
agree on. The [end-to-end tests](../e2e/README.md) check it against a running server.

`{prefix}` is the setting `nats.subjectPrefix`, by default `nimbus`.

| Subject | Queue group | Purpose |
| --- | --- | --- |
| `{prefix}.config.getShardCount` | `common_config_qg` | [Get shard count](#get-shard-count) |
| `{prefix}.shards.{shardId}.op` | `shard-owners` | [Operations on objects](#operations), on the [shard](#shards) of their file name |

All instances subscribe with these queue groups, so NATS gives each request to exactly one of them.

### Get Shard Count

**Requester**: NimbusDb client<br />
**Responder**: Any NimbusDb instance

The answer is `{"shardCount":16}`, with the number of shards of the server.

- Headers and body of the request are ignored.
- Clients need the value to [calculate the shard](#how-to-calculate-the-shard) of a request, and should cache it. It
  changes only when the server configuration changes; see [When the shard count changes](#when-the-shard-count-changes).

### Shards

The number of shards is a setting of the server, 16 by default, with shard ids from 0 to shardCount - 1. Each shard has its own subject. **The client
chooses the shard**: for every point write and point read it calculates the shard of the file name, and publishes to the
subject of that shard. The server repeats the calculation and refuses a request that arrives on the wrong shard.

#### How to calculate the shard

```
shardId = XXH64(fileName without its one leading slash, seed 0) mod shardCount
```

- XXH64 is the 64-bit variant of [xxHash](https://xxhash.com). Use a library; there is one for every common language.
- The input is the UTF-8 bytes of the file name, the seed is 0. The bucket name is not part of it.
- **Remove one leading slash before you hash.** `/visits/42` and `visits/42` are the same object, so they are on the same shard.
  With the slash you get another number.
- Nothing else is changed: no Unicode normalisation, no trimming and no case folding. `Visits/42` and `visits/42` are different
  objects and have different hashes.
- **The hash is an unsigned 64-bit number. Calculate the remainder unsigned!** In languages without unsigned 64-bit
  integers (Java, JavaScript, some SQL dialects) the usual `%` gives a wrong or negative shard for about half of all names.
  Use what the language offers for this, such as `Long.remainderUnsigned` in Java or `BigInt` in JavaScript.
- `shardCount` comes from [Get Shard Count](#get-shard-count).

In Go:

```go
import (
	"strings"

	"github.com/cespare/xxhash/v2"
)

func shardOf(fileName string, shardCount uint64) uint64 {
	return xxhash.Sum64String(strings.TrimPrefix(fileName, "/")) % shardCount
}

// shardOf("visits/42", 16) is 1, so the subject is nimbus.shards.1.op
```

In Python, with the package `xxhash`:

```python
import xxhash

def shard_of(file_name: str, shard_count: int) -> int:
    return xxhash.xxh64(file_name.removeprefix("/").encode("utf-8"), seed=0).intdigest() % shard_count
```

#### Test vectors

Check your implementation against these before you use it. They were made with the C reference library of xxHash. The
table has names of more than 32 bytes, which XXH64 treats differently, and hashes with the highest bit set, for which
signed arithmetic gives another result in the column for 10 shards.

| File name | XXH64 (hex) | 16 shards | 10 shards | 256 shards |
| --- | --- | --- | --- | --- |
| `a` | `d24ec4f1a98c6e5b` | 11 | 5 | 91 |
| `42` | `6de6f5d076d742b9` | 9 | 1 | 185 |
| `tenant-7` | `bbca4da734d085ff` | 15 | 1 | 255 |
| `tenant-8` | `3184859a4d8f6dbc` | 12 | 0 | 188 |
| `visits/42` | `5cf1f2e7cf359361` | 1 | 5 | 97 |
| `visits/43` | `1c1c9f7da1f459b1` | 1 | 1 | 177 |
| `Zürich` | `85f1debcbb1a8279` | 9 | 3 | 121 |
| `東京` | `954cd0c831e41454` | 4 | 4 | 84 |
| `3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90` | `8cb4d84f6624c81a` | 10 | 4 | 26 |
| `customers/3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90/orders/2026-12-24/000042` | `ac1db7229685b76c` | 12 | 2 | 108 |

`Zürich` is in the composed form (NFC): 7 bytes, with `ü` as `c3 bc`.

`/visits/42` must give the same shards as `visits/42`. If you get 15, 3 and 111, you have hashed the slash too.

#### What the server checks

For every point write and point read the server checks that the file name belongs to the shard on whose subject the request
arrived. If not, the reply is 400 and nothing is read or written. A client with a wrong hash, a wrong seed, signed arithmetic
or an old shard count therefore fails at once, for most of its file names.

A shard id outside the range has no subscriber. NATS answers "no responders".

#### When the shard count changes

The [shard count](config.md#choosing-the-shard-count) can be changed later. With another count most file names belong to
another shard. The stored objects are not affected.

After a change, a client that still uses the old count gets a 400 for the names whose shard has moved, or "no responders"
for a shard that no longer exists. So after a 400 or "no responders", ask for the [shard count](#get-shard-count) again. If it
has changed, calculate the shard again and retry once. If it has not, the 400 has another cause and a retry will not help.

#### Shard owners

Today every instance serves all shards. The plan is that each shard gets exactly one owner; see
[Planned: shard ownership](README.md#planned-shard-ownership). Nothing in this contract changes for clients when
that happens.

### Requests

#### Operation Types

| `type` | Operation | State |
| --- | --- | --- |
| `0` | [Point write](#0-point-write): save one object | available |
| `1` | [Point read](#1-point-read): read one object | available |
| `2` | [Line write](#2-and-3-line-write-and-line-read) | reserved |
| `3` | [Line read](#2-and-3-line-write-and-line-read) | reserved |

#### Headers

Header names are case-sensitive. If a header occurs more than once, the first value counts. Unknown headers are ignored.

| Header | Required | Value |
| --- | --- | --- |
| `type` | yes | exactly `0`, `1`, `2` or `3` |
| `bucketName` | for types 0 and 1 | see [Bucket names](#bucket-names) |
| `fileName` | for types 0 and 1 | see [File names](#file-names). It must belong to the [shard](#shards) of the subject. |
| `overwrite` | no, only used by writes | exactly `true` (default) or `false` |

An empty value counts as missing. Values are compared byte by byte: any other spelling is refused with 400. That holds
for `01`, `+1` and `1.0` as a type, and for `True`, `TRUE`, `T`, `1`, `0` and `f` as `overwrite`. Every implementation of
this API must refuse them too. A read does not look at `overwrite` at all.

#### Bucket names

The strict S3 rules:

- 3 to 63 characters: lowercase letters, digits, dots and hyphens
- starts and ends with a letter or digit
- no `..`, `.-` or `-.`
- not an IP address

The bucket must exist. NimbusDb has no request to create one.

#### File names

One leading slash is removed: `/visits/42` and `visits/42` are the same object, and the object store holds it as
`visits/42`. What is left must be:

- not empty, not made of white space only (Unicode property White_Space), and at most 1024 bytes
- valid UTF-8, without control characters (Unicode category Cc) and without backslashes
- free of empty, `.` and `..` path segments. This also forbids `a//b`, a second leading slash and a trailing slash.

Names are compared byte by byte. There is no Unicode normalisation, percent-decoding or case folding.

A name that breaks one of these rules is refused with 400, and so is a name the object store itself does not accept.
On MinIO that is a name with a path segment of more than 255 bytes.

One thing to avoid although it passes these rules: spaces at the start or end of a name. NATS clients trim header
values, so the name changes on the way. Usually it then no longer belongs to the shard you calculated, and the request is
refused. By chance it can still fit, and then you use an object with another name.

#### Sizes

NATS limits the size of a message with its setting `max_payload` (1 MiB by default), and counts headers and body
towards it.

- **Write**: headers and body together must fit into `max_payload`. NATS, not NimbusDb, enforces this: client libraries
  usually refuse to send the message, and the NATS server closes the connection of a client that sends it anyway.
- **Read**: the largest object that can be returned is `max_payload` minus 31 bytes for the reply header (1,048,545 bytes
  with 1 MiB). Larger objects are answered with 413.

Everything written through NimbusDb fits into a reply. A 413 only happens for objects that were put into the bucket
directly, or after `max_payload` was lowered.

### Operations

**Requester**: NimbusDb client<br />
**Responder**: Shard owner (today every instance owns all shards)

[The four operations](#the-four-operations) explains the idea, and [Trying it out](#trying-it-out) has examples.

#### 0. Point write

Saves one object. Only one object ever lives under this path, and no metadata is involved. The object can still be an
array. It just means that it is a single file on the object store.

- The body is the data, typically the MsgPack value of the object. The server stores the bytes and never parses them.
  An empty body is valid and creates an empty object.
- By default an existing object is replaced. With `overwrite: false` the write only succeeds if there is no object.

#### 1. Point read

Returns the latest version of one object. The request body is ignored.

#### 2. and 3. Line write and line read

Reserved for writing to and reading from collections. They are not implemented: every request with type 2 or 3 is
answered with 501, whatever its other headers say. Those headers have no defined meaning yet, and the shard is
not checked.

### Replies

Every reply has exactly one header `nimbusStatus` with one of the [status codes](#status-codes). **Decide by this header,
never by the body**: a stored object can look exactly like an error.

| Reply | Body |
| --- | --- |
| Successful read | exactly the stored bytes |
| Successful write | `{"error":"","status":200}` |
| Successful getShardCount | `{"shardCount":16}` |
| Any failure | `{"error":"<text>","status":<code>}`, with the same code as in the header |

The error text is for humans. It can change at any time, so do not parse it. The texts are fixed and do not repeat header
values.

An error text never contains an error of the storage or NATS library, and never a hostname, address or URL of the
infrastructure. Those details only go to the log of the server.

On the wire the header block of a reply is exactly these 31 bytes, with the status code of the reply in place of `200`:
`NATS/1.0\r\nnimbusStatus: 200\r\n\r\n`. The read limit under [Sizes](#sizes) depends on this length.

A message without a reply subject is processed like any other, but the result goes nowhere. Do not write that way.

#### Status codes

| Code | Meaning | Retry? |
| --- | --- | --- |
| 200 | Done | - |
| 400 | A header is missing or invalid, the file name does not belong to the shard the request was sent to, or the object store does not accept the object name (for example a path segment of more than 255 bytes on MinIO) | No, fix the request. After a change of the shard count see [above](#when-the-shard-count-changes). |
| 403 | The storage key of the server may not use this bucket or object | No |
| 404 | The object or the bucket does not exist (for writes: the bucket) | No |
| 409 | `overwrite` is `false` and the object exists | No, but see [below](#409-on-a-create-only-write) |
| 413 | The object is too large for one reply | No |
| 500 | Unexpected failure | At most a few times |
| 501 | Line operations are not implemented | No |
| 503 | The server is busy, the request took too long, or the object store is unreachable or too busy itself | Yes, with growing, randomised pauses |

Two outcomes come from NATS and have no `nimbusStatus`:

| Outcome | Meaning | Retry? |
| --- | --- | --- |
| No responders | Nobody is subscribed: no instance is running, or the prefix or shard id is wrong. The request was not processed. | Yes, with pauses |
| No reply in time | The request or the reply was lost, or the client did not wait long enough | As for 503 |

Wait longer for a reply than `db.requestTimeout` on the server (default 10 s), otherwise you give up on requests that
would still be answered.

#### 503 on a write

**After a 503, or without a reply, the outcome of a write is unknown.** The object store may have applied it, or may still
apply it shortly after the reply. "Busy" alone would mean that nothing happened, but the code does not tell the reasons
apart. For a write with `overwrite: true`, send the same write again until you get another answer.

#### 409 on a create-only write

The first reply to a create-only write is never a false 409: NimbusDb sends such a write to the object store once and
does not retry it. If the answer of the object store gets lost, you get a 503, and the outcome is unknown as for any
other write.

A 409 on your **retry** can still be caused by your own first attempt: you got a 503 or no reply, although the object
was stored, and the retry finds it.

If you have to know who created the object, put something unique into it (such as a request id), read it back after a 409
and compare.

### Ordering

Guaranteed:

- One instance never works on two requests for the same object at the same time.
- One instance processes requests for the same object in the order in which they arrive.
- A create-only write (`overwrite: false`) has exactly one winner, also across instances. The object store enforces it.
- A read never returns half a write.

Not guaranteed:

- **Order across instances.** With more than one instance, NATS spreads the requests of a shard over all of them.
- **Order between different objects**, also on the same shard. One instance works on several objects at
  the same time.
- **Order of refused requests.** If you send A and then B without waiting, A can be refused as busy while B succeeds.
  A retry of A then overwrites B.
- **Order after a 503.** A timed-out write can still reach the object store after a later write.

If order matters, wait for the reply to one request before you send the next one for the same object. This also works
with several instances: a read sent after a successful write sees that write or a newer one.

### For server implementers

How this server processes requests is described in the [architecture](README.md). Apart from the rules above, a
second implementation also has to match the [configuration](config.md), the HTTP endpoints and the
[metrics](metrics.md). The process exits with code 1 on every failure: invalid arguments or configuration, a
failed start, a NATS connection that is closed for good, and a shutdown that did not finish in time. It exits with code 0
after a clean shutdown and after `--help` and `--version`. See [Testing](testing.md#test-another-implementation) for how to
check it.
