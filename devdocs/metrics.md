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
| `nimbusdb_storage_operation_duration_seconds` | histogram | `operation`, `result` | Time of one call to the object store, including retries of the MinIO library |
| `nimbusdb_payload_bytes` | histogram | `operation` (`read`, `write`) | Size of objects written or returned. Only successful requests. |
| `nimbusdb_queued_requests` | gauge | | Requests waiting in worker queues |
| `nimbusdb_in_flight_requests` | gauge | | Requests that a worker is processing. Never more than `db.workerCount`. |
| `nimbusdb_dropped_messages_total` | counter | | Requests that the NATS client dropped because a subscription was too slow. They get no reply. Should stay 0. |
| `nimbusdb_nats_connected` | gauge | | 1 while connected to NATS, otherwise 0 |
| `nimbusdb_nats_reconnects_total` | counter | | Successful reconnects to NATS |
| `nimbusdb_build_info` | gauge | `version`, `commit`, `goversion` | Always 1. The labels describe the running binary. `goversion` is specific to this implementation. |

The standard Go (`go_*`) and process (`process_*`) metrics are included. The `go_*` metrics are specific to this
implementation, which is written in Go: another implementation does not have them, so do not build dashboards or alerts
that must work for every implementation on them. Of the process metrics, every implementation has
`process_resident_memory_bytes` (gauge) and `process_cpu_seconds_total` (counter).

### Labels

- `operation` of requests: `write`, `read`, `collection_write` and `collection_read` for the
  [four operations](api.md#the-four-operations), `get_shard_count`, or `unknown` when the `type` header is missing or invalid.
- `status`: the [status codes](api.md#status-codes) of the API.
- `operation` of storage calls: `read`, `write`, or `write_if_absent` for writes with `overwrite: false`.
- `result` of storage calls: `ok`, `not_found`, `already_exists`, `too_large`, `access_denied` (the storage key may not
  use the bucket or object), `invalid_name` (the object store does not accept the name), `unavailable` (unreachable,
  timed out, too busy or a server error) or `error` (everything else).

Bucket names, file names and error texts are never labels. Clients could create any number of series with them.

The common series exist from the start with the value 0, so `rate()` and alerts work before the first request:

- `nimbusdb_requests_total`: `write` and `read` with every status they can have, and `get_shard_count` with 200
- `nimbusdb_request_duration_seconds`: every operation
- `nimbusdb_payload_bytes`: `write` and `read`
- `nimbusdb_storage_operation_duration_seconds`: every operation with every result it can have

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

99th percentile latency of reads and writes:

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

Requests refused or expired before they reached the object store (queue full or too late), as opposed to 503s caused by the
object store:

```promql
sum(rate(nimbusdb_requests_total{status="503"}[5m]))
  - sum(rate(nimbusdb_storage_operation_duration_seconds_count{result="unavailable"}[5m]))
```

## Alert ideas

The thresholds are starting points. Adjust them to your traffic.

| Alert | Expression | For | What it means |
| --- | --- | --- | --- |
| Instance down | `up{job="nimbusdb"} == 0` | 2m | The process is gone or cannot be scraped |
| NATS disconnected | `nimbusdb_nats_connected == 0` | 1m | The instance gets no requests |
| Unstable NATS connection | `increase(nimbusdb_nats_reconnects_total[15m]) > 3` | - | Network or NATS trouble |
| Object store unavailable | `sum(rate(nimbusdb_storage_operation_duration_seconds_count{result="unavailable"}[5m])) > 0` | 5m | Reads and writes fail with 503. `/ready` does not show this. |
| Object store refuses requests | `sum(rate(nimbusdb_storage_operation_duration_seconds_count{result=~"access_denied\|error"}[5m])) > 0` | 5m | `access_denied`: the policy of the MinIO key, or clients asking for buckets they should not. `error`: the log has the details. |
| Too many failures | the failure share above `> 0.01` | 5m | Clients see errors |
| Overload | `sum(nimbusdb_queued_requests) > 100` | 5m | The object store is too slow for the load, or there are too few workers |
| Dropped messages | `increase(nimbusdb_dropped_messages_total[5m]) > 0` | - | Clients wait for replies that never come |
