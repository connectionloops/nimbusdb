# Configuration

How to configure a NimbusDb instance: settings, command-line arguments, secrets and permissions. The words bucket,
shard and subject are explained in the [concepts](api.md#concepts) of the API.

## What you have to set

Most settings have a default. To start, NimbusDb needs to know:

- **Where the object store is, a key for it, and the bucket:** `blob.endpoint`, `blob.accessKeyID`, `blob.secretAccessKey` and
  `blob.bucket`. These have no default. The key needs [permissions](#minio-permissions) for the bucket.
- **Where NATS is, and how to log in:** `nats.url`, and `nats.creds` if your NATS server uses creds files.
- **Whether the object store uses HTTPS:** set `blob.useSSL: true` if it does. The default is plain HTTP.

You also have to [create the bucket](#buckets).

## Sources

Later sources win:

1. Defaults
2. YAML file: the path given with `-config`, otherwise `.config.yml` in the working directory if it exists
3. Environment variables

The rules:

- A path given with `-config` must exist. Only the default file is optional.
- Unknown keys in the YAML file are errors, so a typo cannot go unnoticed. Decimal numbers and a second
  document after `---` are errors too.
- An empty environment variable counts as unset. Variables that are not listed below are ignored.
- Whole numbers are written in decimal digits, and booleans as `true` or `false`. Do not rely on other spellings, even
  if one happens to work.
- Durations need a unit: `500ms`, `10s`, `1m30s`. The units are `h`, `m`, `s`, `ms`, `us` (or `µs`) and `ns`. Numbers
  can have decimals (`1.5s`), and there are no spaces.
- Every value is validated at startup. A problem in the file is reported first. After that, all invalid variables and
  values are reported together. NimbusDb then exits with code 1.
- An error about a value of the wrong type names the environment variable, or the line in the file, but does not repeat
  the value: a secret in the wrong place must not reach the log.
- The final configuration is logged at startup, without credentials.

Settings are read once. Changing one needs a restart.

## Settings

All instances that serve the same subject prefix must use the same `shardCount`, the same object store and the same bucket.

### General

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `shardCount` | `SHARD_COUNT` | `16` | 1 to 256 | Number of shards. Clients and server calculate the [shard of a key](api.md#how-to-calculate-the-shard) from it. See [Choosing the shard count](#choosing-the-shard-count). |
| `healthPort` | `HEALTH_PORT` | `8080` | 1 to 65535 | Port for `/health`, `/ready` and `/metrics`. In a container set it with `HEALTH_PORT`: the health check of the image reads only that variable, not the YAML file. |
| `logLevel` | `LOG_LEVEL` | `info` | `trace`, `debug`, `info`, `warn` or `error`, in any case | Logs go to stderr: readable text on a terminal, JSON otherwise |
| `shutdownTimeout` | `SHUTDOWN_TIMEOUT` | `25s` | at least `1ms` | Limit for the whole [shutdown](README.md#shutdown) |

#### Choosing the shard count

The rule is: **more shards than nodes you will ever run.** A node is one running NimbusDb process. 16 is fine to start, and 256
is the maximum. The rule matters for the planned [distributed mode](README.md#planned-shard-ownership), in which the nodes
divide the shards among themselves. NimbusDb does not check it.

You can change the shard count later:

- The stored objects do not move, and nothing has to be converted.
- Restart all instances with the new value. Do not let old and new values run side by side: an instance refuses
  most requests that were calculated with the other value.
- Clients that still use the old value get a 400 or "no responders", and then
  [ask for the new one](api.md#when-the-shard-count-changes).

### Object store

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `blob.endpoint` | `BLOB_ENDPOINT` | - | required | `host` or `host:port`, without scheme or path |
| `blob.accessKeyID` | `BLOB_ACCESS_KEY_ID` | - | required | Access key |
| `blob.secretAccessKey` | `BLOB_SECRET_ACCESS_KEY` | - | required | Secret key |
| `blob.bucket` | `BLOB_BUCKET` | - | required, [a valid name](#buckets) | The bucket with all data of this NimbusDb. It must exist. |
| `blob.useSSL` | `BLOB_USE_SSL` | `false` | boolean | Use HTTPS. While it is `false`, a warning is logged at startup. |

### NATS

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `nats.url` | `NATS_URL` | `nats://localhost:4222` | valid URLs | One URL, or several separated by commas. The scheme `nats://` can be left out (`nats:4222`), but from the second URL on, one with credentials needs it. For a login with user and password: `nats://user:password@host:4222` |
| `nats.creds` | `NATS_CREDS` | - | content of a creds file | Login for NATS servers that use [JWT authentication](https://docs.nats.io/learn/security/decentralized-auth). See [Secrets](#secrets). |
| `nats.subjectPrefix` | `NATS_SUBJECT_PREFIX` | `nimbus` | tokens of ASCII letters, digits, `_`, `-` and `:`, separated by single dots | Start of all [subjects](api.md) |

### Request processing

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `db.workerCount` | `DB_WORKER_COUNT` | `64` | 1 to 4096 | Number of workers, and so the most storage operations at the same time |
| `db.workerQueueSize` | `DB_WORKER_QUEUE_SIZE` | `16` | 1 to 65536 | Requests that can wait for each worker. When the queue is full, new ones are refused with 503. |
| `db.requestTimeout` | `DB_REQUEST_TIMEOUT` | `10s` | at least `1ms` | Time from receipt to reply, including the wait in the queue. A line read fetches no more files after half of this time, and ends its page. |
| `db.lineReaders` | `DB_LINE_READERS` | `16` | 1 to 256 | Line reads that run at the same time. As many again can wait. Further ones are refused with 503. |
| `db.maxConcurrentReads` | `DB_MAX_CONCURRENT_READS` | `8` | 1 to 64 | Files that one line read fetches at the same time |

A *worker* carries out one storage operation at a time, and has a queue for the requests that wait for it. See
[Why workers](README.md#why-workers). Things to keep in mind when you change these settings:

- More workers and longer queues need more [memory](#memory).
- `shutdownTimeout` should be longer than `db.requestTimeout`, or a shutdown can cut off running requests.
- Whatever stops the process should wait longer than `shutdownTimeout` before it kills it. The default fits the 30 s
  of Kubernetes.
- Clients should wait longer than `db.requestTimeout` for a reply.

### Caches

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `db.pointCacheMb` | `DB_POINT_CACHE_MB` | `256` | 0 to 1048576 | Memory for the objects of points, in MiB. `0` turns this cache off. |
| `db.pointCacheDelay` | `DB_POINT_CACHE_DELAY` | `1m` | `0s` to `1h` | Time after the start in which nothing is put into the point cache. `0s` fills it at once. |
| `db.manifestCacheMb` | `DB_MANIFEST_CACHE_MB` | `64` | 0 to 1048576 | Memory for the ends of lines, in MiB. `0` turns this cache off. |

- The **point cache** keeps whole objects, so that a repeated point read does not have to ask the object store. Its best size is
  the size of the points that you read again and again. Objects larger than 1/8 of the budget are never cached. It is
  only correct with [one instance](#one-instance).
- For the time of **`db.pointCacheDelay`** after a start, every point read goes to the object store. A write from before the restart
  may still arrive in this time, and the cache would [not notice it](README.md#when-a-point-is-not-cached).
- The **manifest cache** keeps the number of the last file for each line, so that a line write is a single request to the object
  store. An entry needs about 200 bytes plus the length of the key: the default is enough for about 200,000 lines with
  keys of 100 bytes. Without an entry NimbusDb has to look for the [end of the line](README.md#the-end-of-a-line) first.
- To choose a size, look at the share of hits in the [metrics](metrics.md#useful-queries). If it is low and there are
  many evictions, more memory helps. If there are no evictions, the cache is large enough.

### Memory

Add up what NimbusDb can need at the same time, with the defaults and messages of 1 MiB:

| What | How much | Default |
| --- | --- | --- |
| Requests in the queues and workers | `workerCount × (workerQueueSize + 1) × max_payload` | 1088 MiB |
| Files that line reads fetch | `lineReaders × maxConcurrentReads × max_payload` | 128 MiB |
| Caches | `pointCacheMb + manifestCacheMb` | 320 MiB |

This is the worst case, in which all queues are full of the largest messages. With objects of a few KiB the queues hardly
count, and the caches decide.

Go frees memory with a garbage collector, and by default the process grows to about twice of what is really in use. Two measurements:

- The cache code alone, with a budget of 256 MiB and constant replacing of entries: the process needed up to 545 MiB.
- Line reads of 1 MiB objects by 64 clients, with nearly empty caches: the container needed up to 169 MiB with 8 line readers,
  312 MiB with 16 and 589 MiB with 32.

So there are two ways to set the memory limit of the container:

- **Without more settings:** at least twice the budgets of the caches, plus twice the files of line reads, plus some 100 MiB. With
  the defaults that is about 1000 MiB. If your queues can fill with large messages, add those too.
- **With a smaller limit:** set [`GOMEMLIMIT`](https://pkg.go.dev/runtime#hdr-Environment_Variables), a variable of the Go runtime, to
  about 90% of the limit. The garbage collector then runs more often to stay below it. In the measurement of the cache the process needed
  about 445 MiB with `GOMEMLIMIT=460MiB`. With `350MiB` it needed about 340 MiB, and twice as many garbage collections. The value
  must be well above what is really in use.

### Measured speed

These numbers show the proportions. They are **not a promise**: your hardware, network and object store decide. The load client,
NATS, MinIO and NimbusDb shared one virtual machine with 8 cores. All objects had 4 KiB. The settings were the defaults, except
for the point cache: it worked right after the start (`db.pointCacheDelay: 0s`), and was off for the second row. The numbers are
medians of three runs of 10 seconds.

| Operation | Clients | Per second | Half within | 99% within |
| --- | --- | --- | --- | --- |
| Point read from the cache | 32 | 76,800 | 0.4 ms | 1.1 ms |
| Point read from the object store | 32 | 14,700 | 1.9 ms | 6.1 ms |
| Point write | 32 | 2,800 | 9.3 ms | 38 ms |
| Line write, many keys | 32 | 3,600 | 7.3 ms | 29 ms |
| Line write, one key | 16 | 1,060 | 13 ms | 27 ms |
| Line read, page of 1 object | 8 | 6,200 | 1.2 ms | 3.3 ms |
| Line read, page of 100 objects | 8 | 194 | 40 ms | 64 ms |

- **Point writes** were almost as fast as MinIO alone, which reached 2,900 per second.
- **Line writes to one key** run one after another, so more clients do not make them faster.
- **Line readers:** the table was measured when the default of `db.lineReaders` was 8, but none of its rows needs more than 8. With 32
  clients that repeated refused requests at once, 8 readers refused 38% of the requests for pages of 1 object, and 98% for pages of
  100 objects. 16 readers refused none, and served 9,600 instead of 7,000 pages of 1 object per second, and 210 instead of 142 pages
  of 100 objects. 32 readers were not faster.

To measure your own setup, see [Stress and performance](testing.md#stress-and-performance).

### Example

[`.config.yml`](../.config.yml) holds every setting and works with the local stack.

## Command-line arguments

`-name` and `--name` are the same.

| Long | Short | Default | Meaning |
| --- | --- | --- | --- |
| `--config` | `-c` | `.config.yml`, if it exists | Path to the YAML file |
| `--mode` | `-m` | `single` | `single`, or `distributed`, which is not supported yet: NimbusDb logs an error and exits with code 1 |
| `--help` | `-h` | | Print the arguments and exit |
| `--version` | `-v` | | Print version, commit, build date and Go version, and exit |

## Secrets

Keep credentials in a secret store and pass them as environment variables. Use the YAML file for secrets only on your own
machine, and never commit them. The credentials in `.config.yml` and `compose.yaml` only work in the local stack.

**`NATS_CREDS` is the content of a creds file, not a path:**

```bash
export NATS_CREDS="$(cat nimbusdb.creds)"
```

A path is refused at startup. Watch out: the `nats` command line tool uses the same variable name for a path.

NimbusDb never logs `blob.accessKeyID`, `blob.secretAccessKey` or `nats.creds`. Credentials in `nats.url` are replaced by
`xxxxx`. Special characters in a user name or password inside the URL must be percent-encoded, a comma as `%2C`.

## One instance

**Run exactly one instance for a subject prefix and its bucket,** until the [distributed mode](README.md#planned-shard-ownership)
exists. The point cache only knows the writes that go through its own instance. With a second one, or when something else writes to
the bucket, it returns old objects.

- Replace the instance on an update, do not overlap: stop the old one, then start the new one. In Kubernetes that is
  `replicas: 1` with `strategy: { type: Recreate }`. The default, `RollingUpdate`, runs two for a moment.
- If you need several instances, set `db.pointCacheMb` to `0` on all of them. Line operations are correct with several
  instances. Then only the [order across instances](api.md#ordering) is missing.

NimbusDb does not check this.

## Permissions

### Trust model

NimbusDb does not know who sends a request and has no permissions of its own. **Whoever may publish to the shard subjects
can read and overwrite everything in its bucket.** Only the NATS permissions decide who that is.

A request cannot reach another bucket. If two groups of clients must not see each other's data, give each its own NimbusDb with its
own bucket, its own subject prefix, its own NATS permissions and its own MinIO key. The policy of the key should allow that
one bucket only, so that a wrong `blob.bucket` cannot open the data of another NimbusDb.

[`deploy/compose/`](../deploy/compose) contains working examples of everything below: `nats.conf` and `storage-policy.json`.

### NATS permissions

| Who | Subscribe | Publish |
| --- | --- | --- |
| NimbusDb | `{prefix}.config.getShardCount` and `{prefix}.shards.*.op` | the inboxes of the clients: `_INBOX.>` |
| Client | its own inbox | `{prefix}.config.getShardCount` and `{prefix}.shards.*.op` |

- The subscriptions can be narrowed to the queue groups in [the API](api.md):
  `"nimbus.shards.*.op shard-owners"`.
- An *inbox* is the private subject on which a client gets its replies. NATS client libraries create it.
- **NimbusDb may publish to inboxes only.** So no client can make it send a reply to another subject, such as `{prefix}.>`. If the
  reply subject of a request is not allowed, the client gets no reply, and NimbusDb logs an error and
  [counts it](metrics.md#reference).
- **Do not use `allow_responses` for NimbusDb.** NATS counts these replies for each reply subject, not for each request, so a client
  that uses one inbox for many requests would lose replies after a while.
- A client must not be able to subscribe to the shard subjects, or it can answer in place of NimbusDb.
- By default every client uses inboxes below `_INBOX.`, and a client that may subscribe to `_INBOX.>` can read the replies
  meant for others. Give each application its own inbox prefix, and add `<prefix>.>` to what NimbusDb may publish.
- If NATS denies one of its subscriptions, NimbusDb does not start.

### MinIO permissions

| Action | On | Why |
| --- | --- | --- |
| `s3:GetObject` | the objects of the bucket | Reads, and finding the end of a line |
| `s3:PutObject` | the objects of the bucket | Writes |
| `s3:ListBucket` | the bucket itself | Without it an object store may answer "access denied" instead of "not found" for a missing object |

For the bucket `my-bucket` the policy is:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": ["s3:GetObject", "s3:PutObject"], "Resource": ["arn:aws:s3:::my-bucket/*"] },
    { "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": ["arn:aws:s3:::my-bucket"] }
  ]
}
```

**AWS S3 needs `s3:ListBucket`.** Without it, a missing object looks like a forbidden one: point reads could not answer 404, and line
operations could not find the end of a line, because they ask for a file that does not exist. So NimbusDb does not start with such a
key. MinIO answers "not found" without this permission. That is why the `storage-policy.json` of the local stack can leave it out.
Checked with the MinIO release in `compose.yaml`.

Not needed: `s3:GetBucketLocation` (the MinIO library asks for the region of the bucket and assumes `us-east-1` when that
is refused), deleting, listing all buckets, creating buckets, admin rights.

### Buckets

One NimbusDb serves one [bucket](api.md#bucket), the one in `blob.bucket`. Create it yourself before the first start. NimbusDb
cannot do it. [`storage-setup.sh`](../deploy/compose/storage-setup.sh) shows how to create a bucket and the restricted key with `mc`.

**Names** follow the strict S3 rules. A name that breaks them is refused at startup:

- 3 to 63 characters: lowercase letters, digits, dots and hyphens
- starts and ends with a letter or digit
- no `..`, `.-` or `-.`
- not an IP address

**Several databases** are several NimbusDb deployments, each with its own bucket and its own `nats.subjectPrefix`. They can share the NATS
server and the object store. Two deployments must never share a bucket: see [One instance](#one-instance).

**NimbusDb checks the bucket [at startup](README.md#startup).** If the bucket is missing, or the access is denied, NimbusDb does not
start. The check only reads. A key that may not write is noticed at the first write, which is then answered with 500.

**Leave object versioning off.** NimbusDb does not need it, see [Why no versioning](README.md#why-no-versioning). With versioning the
old content of overwritten points stays in the bucket until something deletes it.
