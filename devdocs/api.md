# NimbusDb API

Clients talk to NimbusDb by sending messages over [NATS](https://nats.io). Each request saves one object, or reads one object
or several.

- [Concepts](#concepts): the words you need, with examples
- [Trying it out](#trying-it-out): real requests to copy
- [Writing a client](#writing-a-client): the steps, and how to read a line
- [Exact rules](#exact-rules): the complete contract, for client authors and for other server implementations

## Concepts

A laboratory stores the results of medical visits, and a log of what each of its users does. In NimbusDb this can be:

| Part | In the example | Closest thing you may know |
| --- | --- | --- |
| [Bucket](#bucket) | `nimbus-data` | a database |
| [Key](#key) | `visits/42` | a primary key |
| [Object](#object) | the result of visit 42 | a row or a document |
| [Point](#point-and-line) | under `visits/42` there is one object | a key-value store |
| [Line](#point-and-line) | under `audits/users/7` there is one object for each thing that user 7 did | a log |
| [Shard](#shard) | 1, calculated from `visits/42` | a partition of a database or of a Kafka topic |

This is the whole message that saves the result of the visit:

```
Subject   nimbus.shards.1.op          the address: shard 1, calculated from the key
Headers   type: 0                     what to do: point write
          partitionKey: visits/42     where: the key
Body      some-data                   the object itself
```

### Bucket

A bucket is a named container for objects in the object store, the closest thing to a database. **One NimbusDb serves exactly one
bucket.** Its name is a [setting of the server](config.md#buckets), so requests do not name it.

- **Who creates it?** Whoever runs NimbusDb, before the first start. There is no request for that. The
  [local stack](local_setup.md#first-run) comes with the bucket `nimbus-data`.
- **One or several?** Start with one. Different kinds of objects can share it, because their keys tell them apart. If you need
  several databases, run one NimbusDb for each, with its own subject prefix. A client chooses the database by the prefix.
- **Where the comparison stops:** a bucket has no tables, no schema, no queries and no transactions. It also does not keep
  clients apart: whoever may send requests can reach every object in it. See the [trust model](config.md#trust-model).

### Object

An object is a piece of data that you save and read as a whole, for example one document. It can also be an array: that is
still one object. NimbusDb stores its bytes and never looks inside. The clients agree on how an object becomes bytes: they
write it as [MessagePack](#object-encoding).

**An object is always one whole file** in the bucket, and the file holds exactly the bytes of the object. NimbusDb creates,
replaces or reads whole files. It never changes a part of a file, and it never adds anything to a file.

### Key

The partition key, short **key**, says where your objects are, like a primary key. You choose it, and send it in the header
`partitionKey`. It looks like a path, and in the bucket it is one: the files of your objects are below it.

- **How to build one:** from ids that you will know when you want to read, for example `visits/{visitId}`. NimbusDb cannot list
  or search keys: without the key you do not find the object again. A key can have several parts, such as
  `{tenantId}/visits/{visitId}/bills/{billId}`, and you would be surprised how many workloads can be modelled like this.
- **It must be unique in the bucket.** If two customers can both have a visit 42, put the customer into the key:
  `customer-8/visits/42`.
- **It also decides the [shard](#shard).** That is why it is called partition key: other databases call something like a shard
  a partition.
- **Where the comparison stops:** there are no other indexes, and no request to delete anything.

### Point and line

There are two ways to store objects under a key:

- A **point** is one object. Another write replaces it.
- A **line** is made up of several points, one after another, like people waiting in a line. Every write adds an object at the
  end, as a new file. It does not mean a line of text in a file.

This is what the bucket looks like after one point write to `visits/42` and three line writes to `audits/users/7`:

```
nimbus-data/
    visits/42/
        0.bin                 the one object of the point
    audits/users/7/
        0000000001.bin        the first object of the line
        0000000002.bin        the second
        0000000003.bin        the third; the next line write creates 0000000004.bin
```

The number of an object in its line is its **position**. A long line also has a small file `manifest.json`, which helps
NimbusDb to find the end of the line quickly.

The files of a line need no versions and no locks: a file never changes once it is there, so a reader cannot see it
half-changed. The object store creates each number only once, so two writers can never overwrite each other.

**Which one do I need?**

| Question | Point | Line |
| --- | --- | --- |
| How many objects are under one key? | one | as many as you write |
| What does another write do? | it replaces the object | it adds an object at the end |
| What do you get when you read? | the object | the objects in the order in which they were written, one by one |
| How fast is it? | fastest: one file | slower: a read fetches many files, although in parallel |

If a point can do it, use a point. You would be surprised how many workloads fit. Use a line when your data is a series by
nature, such as an audit trail, or when you want to process the objects one by one.

| Key | Use | Why |
| --- | --- | --- |
| `audits/users/{userId}` | line | each activity of the user is an object |
| `visits/{visitId}/results` | point | the test result for this visit |
| `transactions/{transactionId}` | point | what belongs to one transaction |

Use a key for one of the two only. Nothing breaks if you use both: a point and a line under one key do not see each other. A
point read never returns an object of the line, and a line read never returns the point.

### The four operations

The header `type` says what to do:

| `type` | Name | What it does |
| --- | --- | --- |
| `0` | **Point write** | Creates the file of the point, or replaces it as a whole |
| `1` | **Point read** | Reads the file of the point |
| `2` | **Line write** | Creates the next file of the line. The files written before are not touched. |
| `3` | **Line read** | Reads the files of the line one after another, in the order in which they were written, or a part of them |

A point write with the header `overwrite: false` is **create-only**: it never replaces a file. Like an SQL `INSERT`, it fails
with 409 if the object exists. Use it when an object must never change, or when only one of several clients may win.

### Shard

A shard is one of several numbered lanes for requests. There are 16 by default. The key decides which lane a request takes, so all
requests for one key use the same shard. The client calculates the number, because it has to send the request
to the subject of that shard. See [How to calculate the shard](#how-to-calculate-the-shard).

- **Why is it needed?** It spreads the requests over many subjects, and still keeps those for one key together and
  [in order](#ordering). In the [planned](README.md#planned-shard-ownership) distributed mode, the shard also decides which
  node does the work.
- **What about hot spots?** All requests for one key go to one shard, and in an instance to one
  [worker](README.md#why-workers), which handles one request at a time. A shard cannot be split. Different keys spread over
  the shards by themselves.
- **How many do I need?** 16 is fine to start, and you can change it later. See [Choosing the shard count](config.md#choosing-the-shard-count).
- **Where the comparison stops:** a partition holds data, a shard does not. All shards lead to the same bucket.

### NATS: subject, reply and queue group

[NATS](https://docs.nats.io/concepts/what-is-nats) is a messaging server. Clients and NimbusDb connect to NATS, and
never to each other.

- A **subject** is the address of a message, for example `nimbus.shards.1.op`. A receiver subscribes to a subject and gets
  the messages sent to it.
- With **request-reply** a client sends a message and waits for one answer. NATS client libraries have a function for this,
  usually called `request`.
- The answer of NimbusDb has a header **`nimbusStatus`** with a code as in HTTP: 200 for success, 404 if the object does not
  exist, and so on. For a successful read the body is the object itself, so the code cannot be in the body.
- A line read gets **several answers** to one request: one message for each object, and a final message.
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

The examples save plain text, so that you can read it. That works because NimbusDb takes any bytes. Real clients write
[MessagePack](#object-encoding) instead, and refuse to read such a text.

The CLI also prints a time in front of some lines, and lines about sending and receiving. The replies below leave that out.

**Ask for the number of shards:**

```bash
nimbus nimbus.config.getShardCount ""
```

```
nimbusStatus: 200

{"shardCount":16}
```

With 16 shards the keys `visits/42` and `visits/43` belong to shard 1, and `audits/users/7` to shard 14.
[This is how to calculate it](#how-to-calculate-the-shard).

**Save an object (point write):**

```bash
nimbus nimbus.shards.1.op -H type:0 -H partitionKey:visits/42 "some-data"
```

```
nimbusStatus: 200

{"error":"","status":200}
```

**Save it again, but only if it does not exist yet:**

```bash
nimbus nimbus.shards.1.op -H type:0 -H partitionKey:visits/42 \
  -H overwrite:false "other-data"
```

```
nimbusStatus: 409

{"error":"object already exists","status":409}
```

**Read it (point read):**

```bash
nimbus nimbus.shards.1.op -H type:1 -H partitionKey:visits/42 ""
```

```
nimbusStatus: 200

some-data
```

**Read an object that does not exist:**

```bash
nimbus nimbus.shards.1.op -H type:1 -H partitionKey:visits/43 ""
```

```
nimbusStatus: 404

{"error":"object does not exist","status":404}
```

**Send a request to the wrong shard,** here 3 instead of 1:

```bash
nimbus nimbus.shards.3.op -H type:1 -H partitionKey:visits/42 ""
```

```
nimbusStatus: 400

{"error":"wrong shard for this 'partitionKey' header: the shard id is XXH64 of the key, without its leading slash, modulo the shard count, calculated with unsigned numbers","status":400}
```

**Save objects to a line (line write):**

```bash
nimbus nimbus.shards.14.op -H type:2 -H partitionKey:audits/users/7 "logged in"
```

```
nimbusStatus: 200

{"error":"","status":200,"position":1}
```

The reply says where the object is in the line. Two more:

```bash
nimbus nimbus.shards.14.op -H type:2 -H partitionKey:audits/users/7 "opened visit 42"
```

```
nimbusStatus: 200

{"error":"","status":200,"position":2}
```

```bash
nimbus nimbus.shards.14.op -H type:2 -H partitionKey:audits/users/7 "logged out"
```

```
nimbusStatus: 200

{"error":"","status":200,"position":3}
```

**Read the line (line read).** A line read has at most 1001 replies: 1000 objects and a final message. With `--replies=1001` the
CLI takes all of them, and stops when no more arrive. The order of the headers can differ:

```bash
nimbus nimbus.shards.14.op -H type:3 -H partitionKey:audits/users/7 --replies=1001 ""
```

```
nimbusStatus: 200
nimbusPosition: 1

logged in

nimbusStatus: 200
nimbusPosition: 2

opened visit 42

nimbusStatus: 200
nimbusPosition: 3

logged out

nimbusStatus: 200

{"error":"","status":200,"next":4,"end":true}
```

**Read the line in pages,** here of two objects:

```bash
nimbus nimbus.shards.14.op -H type:3 -H partitionKey:audits/users/7 \
  -H limit:2 --replies=1001 ""
```

```
nimbusStatus: 200
nimbusPosition: 1

logged in

nimbusStatus: 200
nimbusPosition: 2

opened visit 42

nimbusStatus: 200

{"error":"","status":200,"next":3,"end":false}
```

`end` is `false`, so there is more. The next page starts at `next`:

```bash
nimbus nimbus.shards.14.op -H type:3 -H partitionKey:audits/users/7 \
  -H from:3 -H limit:2 --replies=1001 ""
```

```
nimbusStatus: 200
nimbusPosition: 3

logged out

nimbusStatus: 200

{"error":"","status":200,"next":4,"end":true}
```

## Writing a client

There are no client libraries yet. With a NATS library and an xxHash library, the client for points and line writes is small.
[Reading a line](#reading-a-line) needs a little more.

1. **Connect to NATS** with a user that may send requests. See [Permissions](config.md#nats-permissions).
2. **Ask for the [shard count](#get-shard-count)** and keep it.
3. **Encode each object** before you write it, and decode it after you have read it. See [Object encoding](#object-encoding).
4. For each request, **[calculate the shard](#how-to-calculate-the-shard)** from the key.
5. **Send the request** to `{prefix}.shards.{shardId}.op` with the [headers](#headers). Wait longer for the reply than the
   server may take, which is 10 seconds by default. See [Status codes](#status-codes).
6. **Look at the header `nimbusStatus`** of the reply, and only then at the body.
7. **Retry only what the table of [status codes](#status-codes) allows**, with pauses. After a 500, a 503 or without a reply, a
   write [may have happened or not](#unknown-outcome-of-a-write).

If the order of two requests for one key matters, wait for the first reply before you send the second. See
[Ordering](#ordering).

### Reading a line

A line read is one request with many replies. The usual `request` function takes only the first one. So create an inbox with
your NATS library, subscribe to it, and publish the request with this inbox as the reply subject. You can use one inbox for many
requests, but then receive the final message of a page before you send the next request. Otherwise you cannot tell the pages apart.
For each page:

1. **Take each message with a header `nimbusPosition`** as one object of the line. The body is the object. Its position must be
   the last position plus 1.
2. **The first message without `nimbusPosition` is the last one.** Look at its `nimbusStatus`. If it is 200, the body tells you
   how to go on, for example `{"error":"","status":200,"next":1001,"end":false}`. If not, the read has failed. The objects you have
   received are valid, and you can go on after them as the [status code](#status-codes) allows.
3. **If `end` is `false`, ask for the next page:** send the request again with the header `from` set to `next`. NimbusDb sends at
   most 1000 objects for one request, and fewer when they are large or slow to read.
4. **If `end` is `true`,** you have everything. To see later what is new, ask again from `next`.

**When something is missing.** NATS does not send a message again when it gets lost, for example because your client reads too
slowly. You notice it in two ways: a position is skipped, or the final message does not come in time. In both cases ask again,
with `from` set to the last position you have received without a gap, plus 1. Use a new inbox for that, because messages of the first
answer may still arrive. Asking twice is safe: files of a line never change.

**When a line write fails with 503, or gets no reply,** the object may be stored or not. If you send it again, it can be in the
line twice. If that matters, put an id of your own into each object, and ignore an id you have already seen when you read.

## Exact rules

From here on, this document is the complete wire contract: everything a client, or another server implementation, has to
agree on. The [end-to-end tests](../e2e/README.md) check it against a running server.

`{prefix}` is the setting `nats.subjectPrefix`, by default `nimbus`.

| Subject | Queue group | Purpose |
| --- | --- | --- |
| `{prefix}.config.getShardCount` | `common_config_qg` | [Get shard count](#get-shard-count) |
| `{prefix}.shards.{shardId}.op` | `shard-owners` | [Operations on objects](#operations), on the [shard](#shards) of their key |

All instances subscribe with these queue groups, so NATS gives each request to exactly one of them.

### Get Shard Count

**Requester**: NimbusDb client<br />
**Responder**: Any NimbusDb instance

The answer is `{"shardCount":16}`, with the number of shards of the server.

- Headers and body of the request are ignored.
- Clients need the value to [calculate the shard](#how-to-calculate-the-shard) of a request, and should cache it. It
  changes only when the server configuration changes; see [When the shard count changes](#when-the-shard-count-changes).

### Shards

The number of shards is a setting of the server, 16 by default, with shard ids from 0 to shardCount - 1. Each shard has
its own subject. **The client chooses the shard**: for every operation it calculates the shard of the key, and publishes to
the subject of that shard. The server repeats the calculation and refuses a request that arrives on the wrong shard.

#### How to calculate the shard

```
shardId = XXH64(key without its one leading slash, seed 0) mod shardCount
```

- XXH64 is the 64-bit variant of [xxHash](https://xxhash.com). Use a library; there is one for every common language.
- The input is the UTF-8 bytes of the [key](#keys), the seed is 0.
- **Remove one leading slash before you hash.** `/visits/42` and `visits/42` are the same key, so they are on the same shard.
  With the slash you get another number.
- Nothing else is changed: no Unicode normalisation, no trimming and no case folding. `Visits/42` and `visits/42` are different
  keys and have different hashes.
- **The hash is an unsigned 64-bit number. Calculate the remainder unsigned!** In languages without unsigned 64-bit
  integers (Java, JavaScript, some SQL dialects) the usual `%` gives a wrong or negative shard for about half of all keys.
  Use what the language offers for this, such as `Long.remainderUnsigned` in Java or `BigInt` in JavaScript.
- `shardCount` comes from [Get Shard Count](#get-shard-count).

In Go:

```go
import (
	"strings"

	"github.com/cespare/xxhash/v2"
)

func shardOf(key string, shardCount uint64) uint64 {
	return xxhash.Sum64String(strings.TrimPrefix(key, "/")) % shardCount
}

// shardOf("visits/42", 16) is 1, so the subject is nimbus.shards.1.op
```

In Python, with the package `xxhash`:

```python
import xxhash

def shard_of(key: str, shard_count: int) -> int:
    return xxhash.xxh64(key.removeprefix("/").encode("utf-8"), seed=0).intdigest() % shard_count
```

#### Test vectors

Check your implementation against these before you use it. They were made with the C reference library of xxHash. The
table has keys of more than 32 bytes, which XXH64 treats differently, and hashes with the highest bit set, for which
signed arithmetic gives another result in the column for 10 shards.

| Key | XXH64 (hex) | 16 shards | 10 shards | 256 shards |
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

For every operation the server checks that the key belongs to the shard on whose subject the request arrived. If not, the
reply is 400 and nothing is read or written. A client with a wrong hash, a wrong seed, signed arithmetic or an old shard count
therefore fails at once, for most of its keys.

A shard id outside the range has no subscriber. NATS answers "no responders".

#### When the shard count changes

The [shard count](config.md#choosing-the-shard-count) can be changed later. With another count most keys belong to
another shard. The stored objects are not affected.

After a change, a client that still uses the old count gets a 400 for the keys whose shard has moved, or "no responders"
for a shard that no longer exists. So after a 400 or "no responders", ask for the [shard count](#get-shard-count) again. If it
has changed, calculate the shard again and retry once. If it has not, the 400 has another cause and a retry will not help.

#### Shard owners

Today every instance serves all shards. The plan is that each shard gets exactly one owner; see
[Planned: shard ownership](README.md#planned-shard-ownership). Nothing in this contract changes for clients when
that happens.

### Requests

#### Operation Types

| `type` | Operation |
| --- | --- |
| `0` | [Point write](#0-point-write): save the object of a point |
| `1` | [Point read](#1-point-read): read the object of a point |
| `2` | [Line write](#2-line-write): save the next object of a line |
| `3` | [Line read](#3-line-read): read objects of a line |

#### Headers

Header names are case-sensitive. If a header occurs more than once, the first value counts. Unknown headers are ignored.

| Header | Required | Value |
| --- | --- | --- |
| `type` | yes | exactly `0`, `1`, `2` or `3` |
| `partitionKey` | yes | the [key](#keys). It must belong to the [shard](#shards) of the subject. |
| `overwrite` | no, only used by point writes | exactly `true` (default) or `false` |
| `from` | no, only used by line reads | the first position to read, 1 or more, by default `1` |
| `limit` | no, only used by line reads | the most objects to send, `1` to `1000`, by default `1000` |

An empty value counts as missing. Values are compared byte by byte: any other spelling is refused with 400. That holds
for `01`, `+1` and `1.0` as a type, and for `True`, `TRUE`, `T`, `1`, `0` and `f` as `overwrite`. `from` and `limit` are decimal
digits only, without a sign and without a leading zero. Every implementation of this API must refuse all others too.

An operation does not look at headers it does not use, whatever their value is: only a point write looks at `overwrite`, and
only a line read looks at `from` and `limit`.

#### Keys

The key is the value of the header `partitionKey`. One leading slash is removed: `/visits/42` and `visits/42` are the same key.
What is left must be:

- not empty, not made of white space only (Unicode property White_Space), and at most 1000 bytes
- valid UTF-8, without control characters (Unicode category Cc) and without backslashes
- free of empty, `.` and `..` path segments. This also forbids `a//b`, a second leading slash and a trailing slash.
- free of path segments with the names of [NimbusDb's own files](#files-in-the-bucket): `manifest.json`, and one or more ASCII
  digits followed by `.bin`, such as `0.bin` or `7.bin`. Only exactly these names: `x0.bin`, `0.bin2`, `0.BIN` and
  `Manifest.json` are allowed. With such keys a listing of the bucket would not show all files, and so a backup could miss some
  without a warning.

Keys are compared byte by byte. There is no Unicode normalisation, percent-decoding or case folding.

A key can be the beginning of another one: `a` and `a/b` are two independent keys.

A key that breaks one of these rules is refused with 400, and so is a key the object store itself does not accept.
On MinIO that is a key with a path segment of more than 255 bytes.

One thing to avoid although it passes these rules: spaces at the start or end of a key. NATS clients trim header
values, so the key changes on the way. Usually it then no longer belongs to the shard you calculated, and the request is
refused. By chance it can still fit, and then you use another key.

#### Sizes

NATS limits the size of a message with its setting `max_payload` (1 MiB by default), and counts headers and body
towards it.

- **Write**: headers and body together must fit into `max_payload`. NATS, not NimbusDb, enforces this: client libraries
  usually refuse to send the message, and the NATS server closes the connection of a client that sends it anyway.
- **Point read**: the largest object that can be returned is `max_payload` minus 31 bytes for the reply header (1,048,545 bytes
  with 1 MiB). Larger objects are answered with 413.
- **Line write**: the object can have at most `max_payload` minus 256 bytes (1,048,320 bytes with 1 MiB). Larger objects are
  answered with 413 and not stored. This leaves room for the headers when the line is read, where the same limit holds.

Everything written through NimbusDb fits into a reply. A read is only answered with 413 for objects that were put into the
bucket directly, or after `max_payload` was lowered.

### Operations

**Requester**: NimbusDb client<br />
**Responder**: Shard owner (today every instance owns all shards)

[The four operations](#the-four-operations) explains the idea, and [Trying it out](#trying-it-out) has examples.

#### 0. Point write

Saves the object of a point. Only one object ever lives in a point, and no metadata is involved. The object can still be an
array. It just means that it is a single file on the object store.

- The body is the object, [encoded by the client](#object-encoding). The server stores the bytes and never parses them.
  An empty body is valid for the server and creates an empty file.
- By default an existing object is replaced. With `overwrite: false` the write only succeeds if there is no object.

#### 1. Point read

Returns the object of a point as the last write left it, byte for byte. The client [decodes](#object-encoding) it. The request body is ignored.

#### 2. Line write

Saves the body as the next object of a line. As in a point write, the client [encodes](#object-encoding) it, the server never
parses it, and an empty body is valid.

- The first object of a line gets position 1, and each new one the next number. There are never gaps. The reply contains the
  position. Writing the first object is what creates a line.
- The file of an object never changes, and its position is never used again.
- The object is stored **at least once**: a client that repeats a write after a 503, or without a reply, can store its object
  twice, at two positions.

#### 3. Line read

Sends a part of a line, called a **page**: the objects from position `from` on, in order and without gaps. The request body is
ignored. All replies go to the reply subject of the request:

1. One message for each object. It has the headers `nimbusStatus: 200` and `nimbusPosition`, the position in decimal digits. The
   body is exactly the stored bytes, for the client to [decode](#object-encoding).
2. Then always exactly one **final message**, the only one without `nimbusPosition`. If all went well, it has status 200 and the
   body `{"error":"","status":200,"next":4,"end":true}`:
   - `end` is `true` if the page reached the end of the line. It is never `true` if there are more objects whose writes were
     answered before the read arrived. If a page stops for another reason exactly at the last object, `end` can also be `false`.
     The next page then has no objects, and `end` is `true`.
   - `next` is the value of `from` for the next page. At the end of the line, that is the position which the next write will get.

A page ends

- after `limit` objects,
- after about 8 MiB of objects: with the object that reaches this size, or with the one before it,
- at the end of the line,
- before `db.requestTimeout` runs out (this server fetches no more files after half of it), or
- when the server shuts down.

It has at least one object if there is one at `from`, however large. A page that is shorter than `limit` does not mean that the
line has ended. Only `end` says so.

Special cases:

- **`from` is behind the end of the line:** only the final message, with status 200, `end` is `true`, and `next` is the last
  position of the line plus 1. For a line with 5 objects, `from: 100` gives `next` 6.
- **The read fails before the first object,** for example with 404 because there is no line under the key: a
  single message like every other failure, `{"error":"<text>","status":<code>}`.
- **The read fails after at least one object:** the final message has the status of the failure and the body
  `{"error":"<text>","status":<code>,"next":n,"end":false}`. `next` is the first position that was not sent. Everything before
  it is valid.
- **A file of the line is too large for a reply:** status 413, by the two rules above. This only happens in the cases described
  under [Sizes](#sizes). To skip the object, go on with its position plus 1.
- **A file is missing in the middle of the line,** because somebody has deleted it from the bucket: status 500, if NimbusDb knows
  that the line goes on behind it. After a restart it can also take the gap for the end of the line. So never delete
  single files of a line.

The reader has to check that the positions have no gap, because NATS can lose messages: a client that receives more slowly than
the server sends is cut off by NATS. How to go on is described in [Reading a line](#reading-a-line).

### Object encoding

**What the server does: nothing.** It stores and returns the bytes of an object unchanged, and does not check how they are encoded.
A second server implementation must not check it either.

**What clients must do:** encode every object as [MessagePack](https://github.com/msgpack/msgpack/blob/master/spec.md) before they
write it, and decode it after they have read it. MessagePack is like JSON, but binary and smaller. With these rules a client in one
language can read what a client in another one has written:

1. **One object is exactly one MessagePack value,** with nothing before or after it. An empty body is not a value.
2. **Structures are maps with the field names as string keys,** never arrays, and never integer keys. All clients must use the same
   names, also in upper and lower case.
3. **Fields can be added later.** So a reader ignores fields it does not know, and takes a missing field for not set. A field can also be
   there with the value `nil`, which means the same.
4. **Times** use the timestamp extension of MessagePack (type -1), which is always UTC. A number of milliseconds is not a time.
5. **Decimal numbers,** such as amounts of money, are strings: `"19.90"`. Never use floating point for them.
6. **64-bit integers,** such as Snowflake ids, are integers, not strings and not floating point.
7. **Binary data,** such as a PDF or an image, is the type `bin`, not a string with base64.
8. **No extensions of a single library.** In MessagePack for C# that rules out the LZ4 mode and the typeless mode. Typeless puts .NET
   type names into the data, and is also a security risk when others have written it.
9. **The first byte `0xc1` is reserved.** MessagePack never uses it, so a later format, for example for compressed objects, can begin
   with it. A client that finds it, or anything else that breaks rule 1, must report an error and not guess.

Not every library does this by itself. Checked by writing in each language and reading in the others:

| | C#: `MessagePack` 4.1.2 and 2.5.302 | TypeScript: `@msgpack/msgpack` 3.1.3 | Go: `vmihailenco/msgpack` 5.4.1 |
| --- | --- | --- | --- |
| String keys | `[Key("visitId")]`. Also `keyAsPropertyName: true`, but then the C# names are the keys. **Not `[Key(0)]`:** it writes an array. | plain objects | tags such as `msgpack:"visitId"` |
| Optional fields | must be nullable, or `nil` is an error | - | - |
| Times | `DateTime` with `Kind` UTC. Not `Unspecified`, which is taken for UTC without a conversion, and not `DateTimeOffset`, which becomes an array. | `Date`, which keeps milliseconds only | `time.Time` |
| Decimals | `decimal` becomes a string | use a string | use a string: a decimal type can become an extension |
| 64-bit integers | `long` | `useBigInt64: true` for `encode` and `decode`, and always pass a `BigInt`. See below. | `int64` |
| Data after the value | is ignored. Set `RejectTrailingData = true` (version 4), or compare the number of bytes read with the length (version 2). | is an error | is ignored by `Unmarshal`. Use a `Decoder`: after `Decode`, `PeekCode` must return `io.EOF`. |

**64-bit integers in JavaScript:**

- Without `useBigInt64`, `decode` loses digits above 2^53: 1234567890123456789 becomes 1234567890123456800.
- With it, `encode` writes a `number` that does not fit into 32 bits as floating point, and C# and Go refuse to read that into an
  integer. So pass a `BigInt`.
- `decode` still returns a `number` if another client has written a small value in a short form. So convert the field: `BigInt(value)`.

The library `msgpackr` (2.1.6) needs `useRecords: false`, or it writes an extension that the others cannot read, and
`int64AsType: "bigint"` for reading. It does not report a body of the single byte `0xc1` as an error, so check for that yourself.

**The price:** you cannot read an object by eye any more, neither in the MinIO console nor with the `nats` CLI. To look at one, download
its file and decode it, for example with [Bun](https://bun.sh), which fetches the library by itself:

```bash
bun -e 'import { decode } from "@msgpack/msgpack"; console.log(decode(await Bun.stdin.bytes(), { useBigInt64: true }))' < 0.bin
```

The [size limits](#sizes) count the encoded bytes.

### Files in the bucket

A second server implementation must use the same files, so that it can take over a bucket. For the key `K`, without its leading
slash:

| File | Content |
| --- | --- |
| `K/0.bin` | the object of the point |
| `K/0000000001.bin`, `K/0000000002.bin`, ... | the objects of the line: the position with 10 digits, starting at 1, without gaps |
| `K/manifest.json` | the manifest of the line, see below |

- A `.bin` file holds exactly the bytes of one object.
- The last part of a path always belongs to NimbusDb, and everything before it is the key. So files of different keys never have
  the same path. The names of these files are not allowed inside a [key](#keys).
- A file of a line is created with a conditional write (`If-None-Match: *`), and number n + 1 is only tried when number n
  exists. This is why there are no gaps, and why two writers never overwrite each other.
- The bucket needs no object versioning.

**The manifest** is `{"format":1,"last":n}`. As the numbers have no gaps, `last` describes all files of the line. It is a
**hint**, and the files are the truth: it can be missing, and `last` can be too low. Whoever reads the manifest first checks that
file `last` exists, and starts at the beginning if it does not. From there it looks for the end of the line. NimbusDb writes the
manifest only now and then, so a short line has none. It is replaced with a compare-and-swap (`If-Match`). A manifest that is not
valid JSON counts as missing, and is replaced the next time. A manifest with another `format` is never overwritten. A server
that finds one when it looks for the end of the line answers the request with 500. While it still has the end of the line in
memory, it does not look. A manifest larger than 4096 bytes counts as one of another format.

### Replies

Every reply has exactly one header `nimbusStatus` with one of the [status codes](#status-codes). **Decide by this header,
never by the body**: a stored object can look exactly like an error. The only other header is `nimbusPosition`, in the objects of
a [line read](#3-line-read).

| Reply | Body |
| --- | --- |
| Successful point read, and each object of a line read | exactly the stored bytes |
| Successful point write | `{"error":"","status":200}` |
| Successful line write | `{"error":"","status":200,"position":3}` |
| Final message of a successful line read | `{"error":"","status":200,"next":4,"end":true}` |
| Successful getShardCount | `{"shardCount":16}` |
| Any failure | `{"error":"<text>","status":<code>}`, with the same code as in the header. If a [line read](#3-line-read) fails after its first object, also `next` and `end`. |

The error text is for humans. It can change at any time, so do not parse it. The texts are fixed and do not repeat header
values.

An error text never contains an error of the storage or NATS library, and never a hostname, address or URL of the
infrastructure. Those details only go to the log of the server.

On the wire the header block of every reply without `nimbusPosition` is exactly these 31 bytes, with the status code of the
reply in place of `200`:
`NATS/1.0\r\nnimbusStatus: 200\r\n\r\n`. The read limit under [Sizes](#sizes) depends on this length.

A message without a reply subject is processed like any other, but the result goes nowhere. Do not write that way. A line read
without a reply subject is not carried out.

The reply subject must be an inbox to which NimbusDb [may publish](config.md#nats-permissions). NATS refuses the reply to any other
subject, and the client gets nothing. NATS client libraries use such an inbox by default.

#### Status codes

| Code | Meaning | Retry? |
| --- | --- | --- |
| 200 | Done | - |
| 400 | A header is missing or invalid, the key does not belong to the shard the request was sent to, or the object store does not accept the key (for example a path segment of more than 255 bytes on MinIO) | No, fix the request. After a change of the shard count see [above](#when-the-shard-count-changes). |
| 404 | The object or the line does not exist. Only reads get this. | No |
| 409 | `overwrite` is `false` and the object exists | No, but see [below](#409-on-a-create-only-write) |
| 413 | The object is too large, see [Sizes](#sizes) | No |
| 500 | Unexpected failure, a damaged line, or the object store does not let the server use its bucket: it is missing, or the access is denied. The operator finds the cause in the log of the server. | At most a few times. For writes see [below](#unknown-outcome-of-a-write). |
| 503 | The server is busy, the request took too long, or the object store is unreachable or too busy itself | Yes, with growing, [random pauses](#pause-after-a-503). For writes see [below](#unknown-outcome-of-a-write). |

Two outcomes come from NATS and have no `nimbusStatus`:

| Outcome | Meaning | Retry? |
| --- | --- | --- |
| No responders | Nobody is subscribed: no instance is running, or the prefix or shard id is wrong. The request was not processed. | Yes, with pauses |
| No reply in time | The request or the reply was lost, or the client did not wait long enough | As for 503 |

Wait longer for a reply than `db.requestTimeout` on the server (default 10 s), otherwise you give up on requests that
would still be answered.

#### Pause after a 503

Wait before you repeat a request that got a 503. A random time of 5 to 15 ms is a good start. Make it longer each time. A busy
server refuses at once, so clients that ask again without a pause only create more work for it, and that slows down the
requests it has accepted. In a measurement with more line reads than the server had room for, it served 142 pages per second when the
clients repeated at once, and 171 with such a pause. Before you repeat a write, read the next section: its first attempt may have been
carried out.

#### Unknown outcome of a write

**After a 500, a 503, or without a reply, the outcome of a write is unknown.** The object store may have stored the object, or may
still store it after the reply. "Busy" alone would mean that nothing happened, but the code does not tell the reasons apart.

NimbusDb sends each write to the object store exactly once and never repeats it. You decide whether to send it again:

- **Point write with `overwrite: true`:** you can send the same write again until you get another answer. The first attempt can
  still arrive later. If you have written a newer object by then, the late one replaces it.
- **Create-only write:** see [below](#409-on-a-create-only-write).
- **Line write:** you can send it again, but then the object can be in the line twice. See
  [Reading a line](#reading-a-line) for what to do about it.

#### 409 on a create-only write

The first reply to a create-only write is never a false 409, because NimbusDb does not repeat it. If the answer of the object
store gets lost, you get a 503, and the outcome is unknown as for any other write.

A 409 on your **retry** can still be caused by your own first attempt: you got a 500, a 503 or no reply, although the object
was stored, and the retry finds it.

If you have to know who created the object, put something unique into it (such as a request id), read it back after a 409
and compare.

### Ordering

Guaranteed:

- One instance processes the writes and point reads for the same key one after another, in the order in which they arrive.
- With one instance, a point read returns the object of the last write that was answered with 200, or of a newer one, as long as no
  write to the key ended with 500, 503 or without a reply.
- A create-only write (`overwrite: false`) has exactly one winner, also across instances. The object store enforces it.
- A read never returns half a write.
- The positions of a line are the order in which its objects were stored, also across instances. If you wait for the reply to
  each line write, that is the order in which you sent them.
- A line read sees every object whose write was answered with 200 before the read was sent, unless its page ends earlier.

Not guaranteed:

- **Order across instances.** With more than one instance, NATS spreads the requests of a shard over all of them.
- **Order between different keys**, also on the same shard. One instance works on several keys at the same time.
- **Order of refused requests.** If you send A and then B without waiting, A can be refused as busy while B succeeds.
  A retry of A then overwrites B, or in a line comes after it.
- **Order after a write with an [unknown outcome](#unknown-outcome-of-a-write).** A point write that ended with 500, 503 or without
  a reply can still arrive later, and replace a newer object.
- **What a line read sees of writes that run at the same time.** It can include their objects or not.

If order matters, wait for the reply to one request before you send the next one for the same key. This also works
with several instances (without the [point cache](config.md#caches)): a read sent after a successful write sees that write
or a newer one, with the same exception for unknown outcomes.

### For server implementers

How this server processes requests is described in the [architecture](README.md). Apart from the rules above, a
second implementation also has to match the [configuration](config.md), the HTTP endpoints and the
[metrics](metrics.md). The process exits with code 1 on every failure: invalid arguments or configuration, a
failed start, a NATS connection that is closed for good, and a shutdown that did not finish in time. It exits with code 0
after a clean shutdown and after `--help` and `--version`. See [Testing](testing.md#test-another-implementation) for how to
check it.
