# NimbusDb

A lean, high-performance database that uses object storage as its storage layer. Built for massive scale at minimal cost.

Your application sends a message over [NATS](https://nats.io) to save or read an object by its id. NimbusDb keeps the
object in a bucket of your object store, such as MinIO.

> NimbusDb works with MinIO today. Other S3 compatible stores should work but are not tested yet. Azure Blob Storage support is upcoming!

## Status

NimbusDb is young. Saving and reading single objects works and is tested, also under overload and during outages. Not there yet:

- collections, for reading many objects in the order in which they were inserted (temporal streaming)
- distributed mode, in which each [shard](devdocs/api.md#shard) has one owner, so that several instances
  keep the order of requests too
- client libraries: until then you need a NATS library and [a few steps](devdocs/api.md#writing-a-client)

See [Known limits](devdocs/README.md#known-limits) for the details.

## Advantages

- **Cost-efficient at scale**: Leverage object storage economics to store petabytes at a fraction of traditional database costs
- **Inherited durability**: NimbusDb keeps no data of its own. Fault tolerance, redundancy, and geographic distribution are those of your object storage
- **Little infrastructure overhead**: One stateless binary next to NATS and an object store. No replication or disks to manage in the database itself
- **Location transparency**: Clients only need to reach NATS. They don't have to know where NimbusDb runs

## Functionality

### Lightweight & Performant

Built from scratch in Go with minimal resource footprint. Uses NATS as the communication layer: no load balancers, no DNS complexity. You can run several instances, and NATS spreads the requests over them. Until distributed mode exists, the [order of requests](devdocs/api.md#ordering) is only kept within one instance.

### Optimized Access Patterns

Nimbus is made for workloads matching these patterns:

1. **Point lookups by ID**: Fast, direct retrieval of one object by its id, e.g. getting medical results by visit id, or getting full information of a medical diagnosis test by test id.

   - People often underestimate this usecase. It is quite versatile and many workloads can be fit into this.

2. **Temporal streaming** (planned): Stream objects from collections in insertion timestamp order. e.g. get all activities performed by a user.

**Ideal use cases**: Event sourcing, audit trails, time-series logs, document stores, and any workload where data is append-heavy with lookups by a single Id. Where you need to read many objects in order, as event sourcing often does, you have to wait for temporal streaming.

If you have a workload that can fit into these criteria, you can benefit by using Nimbus to achieve massive scale at extremely low cost.

## Quick start

You need `make`, `curl` and Podman or Docker. In a clone of this repository, start NATS, MinIO and NimbusDb on your machine:

```bash
make up
curl http://localhost:18080/ready
```

The answer `Ready` means that NimbusDb takes requests. Now save and read your first object with the examples in the
[API Doc](devdocs/api.md#trying-it-out). `make down` removes everything again. If something does not work, see
[Local Setup](devdocs/local_setup.md).

## API

See [API Doc](devdocs/api.md). It starts with the [concepts](devdocs/api.md#concepts): what a bucket, a file name and a
shard are, and why a request needs them.

## Operation

- [Configuration](devdocs/config.md): settings, secrets, permissions. Read the [trust model](devdocs/config.md#trust-model) before you deploy.
- [Metrics](devdocs/metrics.md)

## Development

- For running the project locally, see [Local Setup](devdocs/local_setup.md)
- If you are interested in contributing, coding standards and style guidelines, see the [Contribution Guide](devdocs/style_guide.md).
- For running the tests, see [Testing](devdocs/testing.md)
- For Nimbus architecture, please see [Architecture & Dev Docs](devdocs/README.md)

## Credits

🏗️ Architected by Gaurav Kalele, <br />
💫 Vibe coded with Cursor <br />
👮 Thoroughly Reviewed by: Gaurav (Human), Cursor (self review), Copilot (PR Review)

© Connection Loops
