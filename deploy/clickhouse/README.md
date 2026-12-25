# ClickHouse Durable Observability (Staged)

These files stage a loopback-only native Debian 13 `clickhouse-server` configuration for `OBS-01`.
They are not activated automatically.

## Key Guardrails

- Listens only on `127.0.0.1` (`8123` HTTP, `9000` native TCP).
- `max_server_memory_usage`: 1.5 GiB (`1610612736`).
- `max_concurrent_queries`: `16`.
- ClickHouse internal trace tables (`query_log`, `trace_log`, `metric_log`, `asynchronous_metric_log`, `part_log`, `text_log`, `session_log`, `processors_profile_log`, `opentelemetry_span_log`) are disabled so `system.*` cannot exhaust the root disk.
- Dedicated local user `cliproxy_obs` is limited to `127.0.0.1`/`::1` and granted only `cliproxy_obs.*` plus read-only `system.parts`.

## Activation

1. Run `CLIPROXY_OBS_PASSWORD='<secret>' sudo bash deploy/clickhouse/install-clickhouse.sh` on the host.
2. Enable in CLIProxyAPI config:
   ```yaml
   observability:
     enabled: true
     clickhouse:
       endpoint: "http://127.0.0.1:8123"
       database: "cliproxy_obs"
       username: "cliproxy_obs"
       password: "<secret>"
       max-disk-bytes: 17179869184
       min-free-disk-bytes: 10737418240
   ```
3. Verify via owner-only `GET /v8/management/observability/history/health`.
