# Configuration

How to configure a NimbusDb instance: settings, command-line arguments, secrets and permissions. The words bucket,
shard and subject are explained in the [concepts](api.md#concepts) of the API.

## What you have to set

Most settings have a default. To start, NimbusDb needs to know:

- **Where the object store is, and a key for it:** `blob.endpoint`, `blob.accessKeyID` and `blob.secretAccessKey`. These have no
  default. The key needs [permissions](#minio-permissions) for your buckets.
- **Where NATS is, and how to log in:** `nats.url`, and `nats.creds` if your NATS server uses creds files.
- **Whether the object store uses HTTPS:** set `blob.useSSL: true` if it does. The default is plain HTTP.

You also have to [create the buckets](#buckets).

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

All instances that serve the same subject prefix must use the same `shardCount` and should use the same object store.

### General

| YAML | Environment variable | Default | Rule | Meaning |
| --- | --- | --- | --- | --- |
| `shardCount` | `SHARD_COUNT` | `16` | 1 to 256 | Number of shards. Clients and server calculate the [shard of a file name](api.md#how-to-calculate-the-shard) from it. See [Choosing the shard count](#choosing-the-shard-count). |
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
| `blob.useSSL` | `BLOB_USE_SSL` | `false` | boolean | Use HTTPS. While it is `false`, a warning is logged at startup. |
| `blob.deleteMarkerCleanupDelayDays` | `BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS` | `1` | 1 to 365 | Days until delete markers are removed |
| `blob.nonCurrentVersionCleanupDelayDays` | `BLOB_NON_CURRENT_VERSION_CLEANUP_DELAY_DAYS` | `1` | 1 to 365 | Days until overwritten versions are removed |

The two cleanup settings are for buckets with *versioning*. Such a bucket keeps the old version when an object is overwritten.
When an object is deleted, it only gets a *delete marker*, and its versions stay.

> The two cleanup settings have no effect yet. They are applied when NimbusDb creates a bucket, and no request does that so
> far. See [Buckets](#buckets) for what to do until then.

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
| `db.requestTimeout` | `DB_REQUEST_TIMEOUT` | `10s` | at least `1ms` | Time from receipt to reply, including the wait in the queue |

A *worker* carries out one storage operation at a time, and has a queue for the requests that wait for it. See
[Why workers](README.md#why-workers). Things to keep in mind when you change these settings:

- The workers hold at most `workerCount × (workerQueueSize + 1)` requests, 1088 by default. In the worst case each is as
  large as a NATS message can be (`max_payload`), so the defaults with 1 MiB messages can need about 1.1 GiB.
- `shutdownTimeout` should be longer than `db.requestTimeout`, or a shutdown can cut off running requests.
- Whatever stops the process should wait longer than `shutdownTimeout` before it kills it. The default fits the 30 s
  of Kubernetes.
- Clients should wait longer than `db.requestTimeout` for a reply.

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

## Permissions

### Trust model

NimbusDb does not know who sends a request and has no permissions of its own. **Whoever may publish to the shard subjects
can read and overwrite every object in every bucket that the MinIO key of NimbusDb can reach.** Access is controlled in
two places only:

- NATS permissions decide who can send requests.
- The policy of the MinIO key decides which buckets those requests can reach.

If two groups of clients must not see each other's data, give each its own NimbusDb with its own subject prefix, its own NATS
permissions and its own MinIO key.

[`deploy/compose/`](../deploy/compose) contains working examples of everything below: `nats.conf` and `storage-policy.json`.

### NATS permissions

| Who | Subscribe | Publish |
| --- | --- | --- |
| NimbusDb | `{prefix}.config.getShardCount` and `{prefix}.shards.*.op` | nothing, plus `allow_responses` for one reply per request |
| Client | its own inbox | `{prefix}.config.getShardCount` and `{prefix}.shards.*.op` |

- The subscriptions can be narrowed to the queue groups in [the API](api.md):
  `"nimbus.shards.*.op shard-owners"`.
- NATS lets `allow_responses` expire after 2 minutes by default. Set a longer `ttl` if `db.requestTimeout` is longer.
- An *inbox* is the private subject on which a client gets its replies. NATS client libraries create it.
- A client must not be able to subscribe to the shard subjects, or it can answer in place of NimbusDb.
- By default every client uses inboxes below `_INBOX.`, and a client that may subscribe to `_INBOX.>` can read the replies
  meant for others. Give each application its own inbox prefix.
- If NATS denies one of its subscriptions, NimbusDb does not start.

### MinIO permissions

| Action | On | Why |
| --- | --- | --- |
| `s3:GetObject` | objects | Reads |
| `s3:PutObject` | objects | Writes |

That is all MinIO needs, and all `storage-policy.json` grants: with these two actions on `arn:aws:s3:::nimbus-*/*` MinIO
answers "not found" for a missing object and for a missing `nimbus-*` bucket, and "access denied" (403) for every other
bucket. Checked with the MinIO release in `compose.yaml`.

AWS S3 needs one more: `s3:ListBucket` on the buckets. Without it S3 answers a read of a missing object with
"access denied", which becomes a 403 instead of a 404.

Not needed: `s3:GetBucketLocation` (the MinIO library asks for the region once per bucket and assumes `us-east-1` when that
is refused), deleting, listing all buckets, creating buckets, admin rights. At startup NimbusDb tries to list the buckets
to check the connection and the key, but a plain "access denied" counts as success.

Restrict the resources to the buckets of this instance, for example `arn:aws:s3:::nimbus-*`.

### Buckets

Create [buckets](api.md#bucket) yourself, before the first write. NimbusDb cannot do it yet. Turn on versioning if you want to
keep overwritten data for a while. With versioning, also set lifecycle rules, which delete old versions after some days.
Otherwise they stay forever.
[`storage-setup.sh`](../deploy/compose/storage-setup.sh) does all of this with `mc`, with the same rules that NimbusDb will use.
