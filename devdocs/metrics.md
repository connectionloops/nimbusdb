# Metrics emitted by NimbusDb

This document outlines metrics tracked by NimbusDb

## Metrics

| Metric Name                     | Type               | Description                           |
| ------------------------------- | ------------------ | ------------------------------------- |
| manifest_cache_size_bytes       | monotonous counter |                                       |
| write_latency_ms                | histogram          | can also be used for total counts     |
| read_latency_ms                 | histogram          | can also be used for total counts     |
| read_file_count_per_request     | monotonous counter | number of files read per read request |
| total_bytes_read_per_request    | monotonous counter | bytes read per read request           |
| total_bytes_written_per_request | monotonous counter | bytes written per write request       |

## Common Labels

These are the labels present on every metric

| Label        | Purpose                                                                                |
| ------------ | -------------------------------------------------------------------------------------- |
| partitionKey | what partition key the oepration belong to. for system operations, it will be "system" |
| bucketName   | what bucket name the partition is on. for system operations, it will be "system"       |
| clientName   | name of the client. set by client sdk.                                                 |
