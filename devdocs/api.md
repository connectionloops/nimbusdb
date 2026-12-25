# NimbusDb API

Nimbus uses NATS to accept read, write and other requests

## Configuration APIs

### Get Shard Count

**Requester**: NimbusDb Client
**Responder**: Any healthy NimbusDb data node
**Description**:

- Clients are expected to be shard aware
- Meaning clients calculate shard id from partition key, using formula - hash(partitionKey) mod shardCount.
- For this shard aware behaviour clients need to know shard count.

> Clients are expected to cache this value to avoid repeated requests.

```bash
nats req nimbus.config.getShardCount
```

**Server side implementation Notes**

- All available data nodes are listening for request on this subject line through a common queue group called "common_config_qg".
- Data nodes use normal goroutine callback based subscription.

### 0. Save an object (point write)

For more details on point partitions and point writes, see [Point Partition](./partition_types.md#1-point-partition).

**Requester**: NimbusDb Client
**Responder**: Shard Owner.
**Description**:

- This is a point write: meaning only object lives under this path ever. No metadata involvement at all.
  - Note that this doesn't mean the object can't be an array. It just means, its a single file on object store.
- Shard owner is the data node that is assigned by raft metadata cluster to be owner of the shard in question.
- Shard owner has a NATS subject `nimbus.shards.{shardId}.op` subscribed on.
- Client sends the point write request to this subject
  - Headers identify file path and operation type
  - Data is just byte[] -> typically MsgPack value of object(s) getting stored
- Shard owner writes to blob
- Shard owner never parses msg body it just directly writes byte[] to blob.
- Upon success, shard owner returns json with { "errors": "", status: 200 } . If there are errors, error (string) is returned along with appropriate status.

**Example Requests**

```bash
nats req \
  -H "type: 0" \
  -H "bucketName: gk-test" \
  -H "fileName: /ts-id-2/p" \
  -H "overwrite: true" \
  nimbus.shards.12.op \
  "some-random-data"
```

> Please note: In reality the nats message is byte[] corresponding to msgpack data that client will send.

**Server side implementation Notes**

- Data node starts channel subscriber for all its shard ids.
- Channel is needed here as blob operations are much more expensive compared to nats and not using channel would lead to goroutine explosion.
- Channel provides backpressure in case too many requests start coming in.
- one subscription per shard
- one channel per subscription
- one goroutine to dequeue from channel and process write operation.

### 1. Read an object (point read)

For more details on point partitions and point reads, see [Point Partition](./partition_types.md#1-point-partition).

**Requester**: NimbusDb Client
**Responder**: Shard Owner.
**Description**:

- This is a point read: meaning only one object lives under this path ever. No metadata involvement.
  - Note that this doesn't mean the object can't be an array. It just means, its a single file on object store.
- Shard owner is the data node that is assigned by raft metadata cluster to be owner of the shard in question.
- Shard owner has a NATS subject `nimbus.shards.{shardId}.op` subscribed on.
- Client sends the point read request to this subject
  - Headers identify file path and operation type
  - The Data returned is just byte[] -> typically MsgPack value of object(s) being returned
- Shard owner reads from db at exact path. Nothing fancy.
- Shard owner never parses data it just directly writes byte[] back to nats response.
- **Example Requests**

```bash
nats req \
  -H "type: 1" \
  -H "bucketName: gk-test" \
  -H "fileName: /ts-id-2/p" \
  nimbus.shards.12.op
```

**Server side implementation Notes**

- Channel subscription and message processing techniques are same as point write or any other data operation.

### 2. Append objects to a line partition (line write)

For more details on line partitions, see [Line Partition](./partition_types.md#2-line-partition).

**Requester**: NimbusDb Client  
**Responder**: Shard Owner

**Description**:

- A line write stores a new object (or batch) under a partition that can contain many files.
- The client sends raw MsgPack bytes (or any opaque payload) for the object(s) being appended.
- Shard owner writes the payload to blob storage under `/{partitionKey}/{ULID}`.
- After writing, shard owner records the file path + version ID in the partition manifest so future reads can find the file.
- Overwrites are not allowed; each request always creates a new file.

**Required Headers**

- `type: 2` — identifies a line write operation.
- `bucketName` — destination bucket.
- `fileName` — logical partition key. The server appends a generated ULID file name under this path.

**Example Request**

```bash
# write operation 1
nats req \
  -H "type: 2" \
  -H "bucketName: gk-test" \
  -H "fileName: /audits/users/123" \
  nimbus.shards.7.op \
  "opaque-msgpack-payload-1"

# write operation 2
nats req \
  -H "type: 2" \
  -H "bucketName: gk-test" \
  -H "fileName: /audits/users/123" \
  nimbus.shards.7.op \
  "opaque-msgpack-payload-2"
```

**Server side implementation Notes**

- Same channel-per-shard pattern as point writes to provide backpressure.
- Handler generates a ULID, writes data to blob storage, then calls manifest helper to append the file entry.
- On partial failures (blob write succeeds but manifest update fails), the handler returns an error so clients can retry with idempotency logic of their choice.

### 3. Read objects from a line partition (line read)

For more details on line partitions, see [Line Partition](./partition_types.md#2-line-partition).

**Requester**: NimbusDb Client  
**Responder**: Shard Owner

**Description**:

- A line read loads the manifest for a partition and then issues parallel reads for every file listed there.
- The handler streams raw file bytes back verbatim; it never tries to interpret MsgPack or any higher-level schema.
- Results are returned as a JSON document so metadata (path + version) can accompany each payload.

**Response format**

```json
{
  "status": 200,
  "error": "",
  "files": [
    {
      "path": "/audits/users/123/01J6RZQ4SS7J3S4Y4TZ9X5138E",
      "versionId": "version-101",
      "data": "YmFzZTY0LWVuY29kZWQtYnl0ZXM="
    }
  ]
}
```

> `data` is the raw byte[] array that client had stored during write line operation.

**Example Request**

```bash
nats req \
  -H "type: 3" \
  -H "bucketName: gk-test" \
  -H "fileName: /audits/users/123" \
  nimbus.shards.7.op \
  | jq .
```

**Server side implementation Notes**

- The shard handler uses the cached manifest (loading from blob on first access) to know which files to fetch.
- Files are read concurrently and then marshalled into a JSON response once all reads finish.
- Any failure to read a blob returns `{ "status": 500, "error": "..." }` so clients can retry or alert.
