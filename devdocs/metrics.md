# Metrics

NimbusDb serves metrics in the classic Prometheus text format (`text/plain; version=0.0.4`) at `/metrics` on `healthPort`
(default 8080). It is not OpenMetrics, not even for a scraper that asks for that.

[Prometheus](https://prometheus.io/docs/introduction/overview/) is a monitoring system: it asks each instance for these numbers
every few seconds and stores them. If counter, gauge and histogram are new to you, read about its
[metric types](https://prometheus.io/docs/concepts/metric_types/) first.

## Scraping

Tell Prometheus where your instances are:

```yaml
scrape_configs:
  - job_name: nimbusdb
    static_configs:
      - targets: ["nimbusdb:8080"]
```

The local stack includes Prometheus as an option:

```bash
COMPOSE_PROFILES=metrics make up
curl -s http://localhost:18080/metrics    # what NimbusDb serves
open http://localhost:19090               # Prometheus (Linux: xdg-open)
```

## Reference

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `nimbusdb_requests_total` | counter | `operation`, `status` | Requests answered |
| `nimbusdb_request_duration_seconds` | histogram | `operation` | Time from receipt to reply, including the wait in the queue |
| `nimbusdb_storage_operation_duration_seconds` | histogram | `operation`, `result` | Time of one call to the object store, including repeated tries of reads by the MinIO library |
| `nimbusdb_payload_bytes` | histogram | `operation` (`write`, `read`, `line_write`, `line_read`) | Size of each object written or sent to a client |
| `nimbusdb_queued_requests` | gauge | | Requests waiting in the queues of the workers. Line reads that wait for a line reader are not counted. |
| `nimbusdb_in_flight_requests` | gauge | | Requests that a worker or a line reader is processing. Never more than `db.workerCount + db.lineReaders`. |
| `nimbusdb_line_read_pages_total` | counter | | Line reads that a line reader has answered. Each is one page, also if it failed. |
| `nimbusdb_line_read_objects_total` | counter | | Objects that line reads have sent |
| `nimbusdb_line_end_searches_total` | counter | | How often NimbusDb had to look for the [end of a line](README.md#the-end-of-a-line) in the object store, mostly because the manifest cache did not know it |
| `nimbusdb_manifest_write_failures_total` | counter | | Manifests that could not be written. Nothing is lost, but the next search for the end takes longer. |
| `nimbusdb_cache_hits_total` | counter | `cache` | Lookups that found an entry |
| `nimbusdb_cache_misses_total` | counter | `cache` | Lookups that found none |
| `nimbusdb_cache_evictions_total` | counter | `cache` | Entries removed to make room for others |
| `nimbusdb_cache_bytes` | gauge | `cache` | Memory that the entries of the cache need |
| `nimbusdb_uncacheable_keys_total` | counter | | Keys that are [never cached again](README.md#when-a-point-is-not-cached), because the outcome of a write is unknown |
| `nimbusdb_reply_permission_errors_total` | counter | | Replies that NATS refused, because the reply subject is not in the publish permission of NimbusDb. The client gets no reply. Should stay 0, see [NATS permissions](config.md#nats-permissions). |
| `nimbusdb_dropped_messages_total` | counter | | Requests that the NATS client dropped because a subscription was too slow. They get no reply. Should stay 0. |
| `nimbusdb_nats_connected` | gauge | | 1 while connected to NATS, otherwise 0 |
| `nimbusdb_nats_reconnects_total` | counter | | Successful reconnects to NATS |
| `nimbusdb_build_info` | gauge | `version`, `commit`, `goversion` | Always 1. The labels describe the running binary. `goversion` is specific to this implementation. |

The standard Go (`go_*`) and process (`process_*`) metrics are included. The `go_*` metrics are specific to this
implementation, which is written in Go: another implementation does not have them, so do not build dashboards or alerts
that must work for every implementation on them. Of the process metrics, every implementation has
`process_resident_memory_bytes` (gauge) and `process_cpu_seconds_total` (counter).

### Labels

- `operation` of requests: `write`, `read`, `line_write` and `line_read` for the
  [four operations](api.md#the-four-operations), `get_shard_count`, or `unknown` when the `type` header is missing or invalid.
- `cache`: `point` for the objects of points, or `manifest` for the ends of lines. See [Caches](README.md#caches).
- `status`: the [status codes](api.md#status-codes) of the API.
- `operation` of storage calls:
  - `read`: reads the file of a point, a file of a line or a manifest
  - `write`, and `write_if_absent` for writes with `overwrite: false`: writes a point
  - `create`: writes the next file of a line
  - `head`: asks whether a file of a line exists
  - `replace`: writes a manifest
- `result` of storage calls: `ok`, `not_found`, `already_exists`, `too_large`, `access_denied` (the policy of the
  storage key does not allow the call), `invalid_name` (the object store does not accept the name), `unavailable` (unreachable,
  timed out, too busy, shutting down or a server error) or `error` (everything else, also a missing
  bucket and refused credentials). For lines, `not_found` is normal: it is how
  NimbusDb sees where a line ends.

Keys, clients and error texts are never labels. Clients could create any number of series with them.

The common series exist from the start with the value 0, so `rate()` and alerts work before the first request:

- `nimbusdb_requests_total`: the four operations with every status, and `get_shard_count` with 200
- `nimbusdb_request_duration_seconds`: every operation
- `nimbusdb_payload_bytes`: the four operations
- `nimbusdb_storage_operation_duration_seconds`: every operation with every result
- all metrics without labels, and those with the label `cache`

### Buckets

- Durations in seconds: 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10. With the default request
  timeout of 10 s, timed-out requests land just above the last one.
- Sizes: 256 B, 1 KiB, 4 KiB, 16 KiB, 64 KiB, 256 KiB, 1 MiB, 4 MiB, 8 MiB

## Useful queries

Requests per second by operation:

```promql
sum by (operation) (rate(nimbusdb_requests_total[5m]))
```

Share of requests that failed on the server side:

```promql
sum(rate(nimbusdb_requests_total{status=~"500|503"}[5m])) / sum(rate(nimbusdb_requests_total[5m]))
```

99th percentile latency of point reads and point writes. A line read is a whole page, so look at it on its own:

```promql
histogram_quantile(0.99, sum by (le, operation) (rate(nimbusdb_request_duration_seconds_bucket{operation=~"read|write"}[5m])))
```

The same for the object store alone. If this is low and the one above is high, requests are waiting in queues:

```promql
histogram_quantile(0.99, sum by (le, operation) (rate(nimbusdb_storage_operation_duration_seconds_bucket[5m])))
```

Storage calls that went wrong:

```promql
sum by (operation, result) (rate(nimbusdb_storage_operation_duration_seconds_count{result=~"unavailable|error"}[5m]))
```

Point writes refused or expired before they reached the object store (queue full or too late), as opposed to 503s caused by the
object store. This works for point writes only, because each of them is exactly one storage call:

```promql
sum(rate(nimbusdb_requests_total{operation="write",status="503"}[5m]))
  - sum(rate(nimbusdb_storage_operation_duration_seconds_count{operation=~"write|write_if_absent",result="unavailable"}[5m]))
```

Share of lookups that found an entry in the cache. A low share together with many evictions means that the cache is
[too small](config.md#caches):

```promql
sum by (cache) (rate(nimbusdb_cache_hits_total[5m]))
  / (sum by (cache) (rate(nimbusdb_cache_hits_total[5m])) + sum by (cache) (rate(nimbusdb_cache_misses_total[5m])))
```

Objects per page of a line read:

```promql
sum(rate(nimbusdb_line_read_objects_total[5m])) / sum(rate(nimbusdb_line_read_pages_total[5m]))
```

## Alert ideas

The thresholds are starting points. Adjust them to your traffic.

| Alert | Expression | For | What it means |
| --- | --- | --- | --- |
| Instance down | `up{job="nimbusdb"} == 0` | 2m | The process is gone or cannot be scraped |
| NATS disconnected | `nimbusdb_nats_connected == 0` | 1m | The instance gets no requests |
| Unstable NATS connection | `increase(nimbusdb_nats_reconnects_total[15m]) > 3` | - | Network or NATS trouble |
| Object store unavailable | `sum(rate(nimbusdb_storage_operation_duration_seconds_count{result="unavailable"}[5m])) > 0` | 5m | Reads and writes fail with 503. `/ready` does not show this. |
| Object store refuses requests | `sum(rate(nimbusdb_storage_operation_duration_seconds_count{result=~"access_denied\|error"}[5m])) > 0` | 5m | Requests fail with 500. `access_denied`: the [policy](config.md#minio-permissions) of the MinIO key. `error`: for example a missing bucket. The log has the details. |
| Too many failures | the failure share above `> 0.01` | 5m | Clients see errors |
| Overload | `sum(nimbusdb_queued_requests) > 100` | 5m | The object store is too slow for the load, or there are too few workers |
| Dropped messages | `increase(nimbusdb_dropped_messages_total[5m]) > 0` | - | Clients wait for replies that never come |
| Replies not allowed | `increase(nimbusdb_reply_permission_errors_total[5m]) > 0` | - | A reply subject is not in the publish permission of NimbusDb, for example the inbox prefix of a new application. Its clients get no reply. |
