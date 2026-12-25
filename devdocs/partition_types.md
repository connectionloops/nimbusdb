# Supported Storage Types and Patterns

In this document we'll talk about the two flavours of storing objects in NimbusDb.

Before we do that, It's important we clear out some terminologies in NimbusDb world.

## Foundational Terminologies in NimbusDb

### Object

This is the meat. This is what you store and retrieve in NimbusDb.

- It can be anything serializable by MessagePack:
  - Literally a single object (class objects, atomic types, even functions to some extent)
  - A collection (e.g. list, array etc.)
- Objects are typically stored in a partition identified by partition key.

### Partition

A partition is just a path on blob storage under which objects are stored. You'd typically use hundreds of thousands of
partitions. Think about partition as a way to store related objects together.The definition of "related" is defined by
the application rather than NimbusDb. A `partitionKey` identifies a partition and its path.

There are two types of partitions:

**1. Point Partition**

Stores exactly one object (point). If you write another object at the same partitionKey , the original object will get overwritten. The objects stored this way are called as `point objects`. Please note that a single object could also be an array. Remember An array is still a single object, it can have multiple items but array itself is still a single object. Both of the below examples are valid objects to be stored in a point partition.

e.g. literally a single object

```json
{
  "id": "id1",
  "name": "Gaurav Kalele"
}
```

e.g. An array of objects

```json
[
  {
    "id": "id1",
    "name": "Gaurav Kalele"
  },
  {
    "id": "id2",
    "name": "Samuel Jackson"
  }
]
```

Important behavioural details

- Point object storage and retrieval is extremely fast and lean in Nimbus. It is literally writing a single file to given location. There is no manifest lookup involved.
- If you can model your workload to fit into this (and you'd be surprised how many workloads can be modeled this way since it's essentially a key value storage if you think about it)
- Doing multiple writes against same point partition key will result in overwrites, you cannot retrieve multiple objects from a point partition.

**2. Line Partition**

Stores multiple objects under the partition (It's called as line is made up of several points). Each of the objects is a point object so it can store one object or an array of objects just like we discussed in point partitions and point objects. The only way line partition is different is it maintains a manifest of all the points, and lets you read multiple points under a partition. All the objects inside a line partition must have a common schema. Schema can be loose, and you can change schema as your app evolves however you need to handle backward compatibility during deserialization.

Important behavioural details

- Each partition maintains a manifest which is just a list of files stored in that partition. Of course manifest is cached in memory on NimbusDb nodes. We use [Ristretto](https://github.com/dgraph-io/ristretto) - a high performance concurrent cache.
- Every write updates the manifest
- Every read refers the manifest to get list of files to read, and then reads them in parallel while continuously streaming the outputs back
- After certain threshold conditions, NimbusDb automatically triggers [online compaction](./devdocs/online-compaction.md) to merge several files into one to maintain performance.
- Both reads and writes for line partition are inherently slower than point partition for below reasons -
  - It has to update manifest on write path
  - It has to read manifest and potentially do several reads (although parallel)
- However, that's just relative comparison, it's still pretty fast, and if your workload is natively a collection (e.g. audit events), go for line partition , it's great, and It's still very fast for the vast majority of the use cases.
- Since we are reading multiple files in parallel, it's quite natural to stream those objects back to client enabling you to take advantage of real time flow of data. **I cannot emphasize enough** how useful this is.

To know more about how parallel reads work in line partitions, see [Parallel reads in line partitions]()

Below table gives some
practical examples of partitions -

| Partition Key                | Partition Type | Partition Usage                                                                            |
| ---------------------------- | -------------- | ------------------------------------------------------------------------------------------ |
| `/audits/users/{userid}`     | Line           | Each user activity is stored as an object                                                  |
| `/visists/{visitId}/results` | Point          | A medical test result of a patient for the specific visitId                                |
| `/transactions/{tranid}`     | Point          | A transaction object (often metadata) for a transaction which may be stored in TigerBeetle |
