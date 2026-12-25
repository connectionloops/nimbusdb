# NimbusDb

A lean, high-performance distributed database that uses object storage (MinIO, S3, Azure Blob Storage) as its storage layer. Built for massive scale at minimal cost.

> Azure blob storage support is upcoming!
> Terms blob storage and object storage are used interchangeably.

## Advantages

- **Cost-efficient at scale**: Leverage object storage economics to store petabytes at a fraction of traditional database costs
- **Inherited durability**: Built-in fault tolerance, redundancy, and geographic distribution from object storage providers
- **Zero infrastructure overhead**: No sharding, replication, or cluster management required—object storage handles it all
- **Global distribution**: Deploy instances worldwide with NATS providing seamless, location-transparent connectivity

## Functionality

### Lightweight & Performant

Built from scratch in Go with minimal resource footprint. Uses NATS as the communication layer for effortless global deployment—hundreds of instances, zero load balancers, no DNS complexity.

### Optimized Access Patterns

**Ideal use cases**: Event sourcing, audit trails, time-series logs, collection of objects, single object, and any workload where data is append-heavy with lookups by a parition key.

> Don't be discouraged by lookup by single parition key. The patition key is actually a path (`part1/part2/part3`) and you'd be surprised how many workloads can be modeled to look up by a single parition key. e.g. `{tenantId}/vists/{visitId}/bills/{billId}`

Nimbus excels for workloads matching these patterns:

1. **Point lookups by ID**: Fast, direct retrieval of individual objects. i.e. get object with some id. e.g. getting medical results by visit id. or getting full information of a medical diagnosis test by test id etc.

   - People often underestimate this usecase. It is quite versatile and many workloads can be fit into this.
   - Individual objects doesn't mean literally a single object, you can insert an array. What it means is there is only one insert against a particular partition key. Of course you can overwrite, but you can't really have a collection created out of two separate insert operations and expect to retrieve what you wrote in both of these inserts. Use `Temporal Streaming` for that.

2. **Temporal streaming**: Stream objects from collections. e.g. get all activities performed by a user by timestamp

   - This is quite powerful. Think about use cases where you will be inserting multiple objects against an entity (parition key)
   - You can decide what field to sort on and objects are physically stored in order.
   - You can retrieve a stream (i.e. objects are sent to your app one by one) by partition key
   - This is extremely useful in cases where you need to process objects one by one.

If you have a workload that can fit into these criteria, you can benefit by using Nimbus to achieve massive scale at extremely low cost.

## API

See [API Doc](/devdocs/api.md)

## Development

- For running the project locally, see [Local Setup](/devdocs/local_setup.md)
- If you are interested in contributing, coding standards and style guidelines, see the [Contribution Guide](/devdocs/style_guide.md).
- For Nimbus architecture, please see [Architecture & Dev Docs](/devdocs/README.md)

## Credits

🏗️ Architected by Gaurav Kalele, <br />
💫 Vibe coded with Cursor <br />
👮 Thoroughly Reviewed by: Gaurav (Human), Cursor (self review), Copilot (PR Review)

© Connection Loops
