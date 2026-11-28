# Ghostwire

> **Status: unverified source drop.** This repository was written without access to a Go toolchain, Docker or the network. It has not been compiled, vetted or tested. Read [VALIDATION.md](VALIDATION.md) and run the listed commands before relying on any statement below. Output samples in this README are hand-written illustrations, not captured runs.

Ghostwire is a developer tool that sits between an API client and an upstream HTTP server. It captures traffic, stores it in SQLite, replays it against another version of the API and reports behavioural regressions.

## Problem

Changing an API implementation (new version, refactor, framework upgrade, database migration) is risky because the existing test suite rarely covers what real clients actually send. Ghostwire records real requests and responses, then answers one question: *if I send the same requests to the new version, what changes?*

Differences are classified so that noise does not drown signal: key order and whitespace are *formatting* differences, a missing or changed field is a *semantic* difference, and fields that legitimately vary (timestamps, request IDs) can be ignored by path.

## Key capabilities

- **Reverse proxy** with configurable upstream and listen address, concurrent connections, request IDs, request/upstream timeouts, request body limits and graceful shutdown.
- **Asynchronous capture** through a bounded worker pool. Persistence never blocks the client response. When the queue is full, new events are dropped and counted (explicit `drop-newest` policy).
- **Sampling** of captured traffic by rate.
- **Redaction** of headers, JSON/form body fields and query parameters before anything is stored.
- **SQLite storage** with migrations and indexed queries.
- **Replay** against any target with concurrency, rate limiting, filtering, timeouts and cancellation. Safe methods only by default; credentials are never forwarded.
- **Live shadow mode**: while proxying, every captured request is also replayed to a shadow upstream and compared, continuously.
- **Structural JSON comparison** independent of key order, with missing/added/changed field detection, ignorable paths, header comparison, status comparison and latency comparison.
- **Regression reports** with p50/p95/p99, per-endpoint summaries and JSON export.
- **Metrics API** exposing capture counters and the live shadow report.

## Architecture

```mermaid
flowchart TD
    A[API Client] --> B[Ghostwire Proxy]
    B --> C[Production API]
    B --> D[Traffic Capture]
    D --> E[Redaction and Sampling]
    E --> F[Bounded Worker Pool]
    F --> G[Shadow API]
    C --> H[Response Comparator]
    G --> H
    H --> I[Regression Engine]
    I --> J[(SQLite Reports)]
    I --> K[Metrics API]
```

How each box maps to code:

| Diagram node | Implementation |
|---|---|
| Ghostwire Proxy | `internal/proxy` (`Handler`, `Serve`) |
| Production API | the `--upstream` server |
| Traffic Capture | `proxy.Handler` records request/response into a `capture.Event` and calls `capture.Pipeline.Submit` |
| Redaction and Sampling | sampling in `Pipeline.Submit`; redaction (`internal/redaction`) in the worker before persistence |
| Bounded Worker Pool | `capture.Pipeline` workers and bounded queue |
| Shadow API | the `--shadow` server, called by `replay.Shadow` from the same workers |
| Response Comparator | `internal/compare`, invoked by `replay.Replayer` |
| Regression Engine | `internal/report` (`Aggregator`, `Build`) |
| SQLite Reports | `runs` and `results` tables in `internal/storage` |
| Metrics API | `GET /metrics` on the admin listener (`proxy.NewAdmin`) |

The "production response" used as comparison baseline is the one captured (and redacted) by the proxy, not a second live call to production.

Package layout:

```
cmd/ghostwire        CLI entry point and commands
internal/config      defaults, environment loading, flag binding, validation
internal/proxy       reverse proxy, admin handler, graceful Serve
internal/capture     bounded pipeline, sampling, overflow policy, stats
internal/redaction   header, body and query redaction
internal/replay      replayer, shadow observer
internal/compare     status, header, JSON and latency comparison
internal/storage     SQLite persistence and migrations
internal/report      aggregation, percentiles, text and JSON rendering
internal/integration end-to-end test with two HTTP servers
examples/servers     two demo HTTP servers (v1 baseline, v2 candidate)
scripts/demo.sh      reproducible local demo
```

## Installation

Requires Go 1.22 or newer and a C-free build (the SQLite driver is the pure-Go `modernc.org/sqlite`).

```bash
git clone <repository> ghostwire && cd ghostwire
go mod tidy
go build -o bin/ghostwire ./cmd/ghostwire
```

`go.sum` is not included in this drop; `go mod tidy` generates it. Commit the generated `go.sum` afterwards (the Dockerfile requires it).

## Quick start

Local demo with two real HTTP servers (v1 as baseline, v2 as candidate):

```bash
sh scripts/demo.sh
```

The script builds both binaries into a temporary directory, starts the servers on `127.0.0.1:9001` and `127.0.0.1:9002`, starts the proxy on `127.0.0.1:8080`, sends traffic through it, stops the proxy, lists the captures, replays them against v2 and writes `demo-report.json`. It needs `curl`.

Manual equivalent:

```bash
go run ./examples/servers &
ghostwire serve --upstream http://127.0.0.1:9001 --db demo.db &
curl -H 'Authorization: Bearer secret' http://127.0.0.1:8080/users/1
ghostwire capture list --db demo.db
ghostwire replay --db demo.db --target http://127.0.0.1:9002 --ignore-path generated_at
```

## CLI usage

```
ghostwire serve                    run the capturing reverse proxy
ghostwire capture list             list captured requests
ghostwire capture show <id>        show one captured request and response
ghostwire replay                   replay captures against a target and compare
ghostwire report <id|list>         show a stored regression report
ghostwire version
```

Examples:

```bash
ghostwire serve --upstream http://localhost:9001 --listen :8080 --db traffic.db

ghostwire serve --upstream http://localhost:9001 --shadow http://localhost:9002 \
  --shadow-header "Authorization: Bearer $SHADOW_TOKEN" --sample-rate 0.2

ghostwire capture list --method GET --path '/users/*' --status 200 --since 1h --limit 20
ghostwire capture show 42 --json

ghostwire replay --target http://localhost:9002 --path '/users/*' \
  --concurrency 8 --rate 50 --ignore-path 'meta.updated_at,items[].id' \
  --header "Authorization: Bearer $STAGING_TOKEN" \
  --out report.json --fail-on-regression

ghostwire report list
ghostwire report 3 --json
```

`replay --fail-on-regression` exits with status 1 when any request failed, any status or response differs semantically, or any latency regression was flagged, which makes it usable as a CI gate.

Mutating methods (`POST`, `PUT`, `PATCH`, `DELETE`) are skipped unless `--allow-unsafe` is given. Captured credentials are never sent to the target; supply target credentials explicitly with `--header`.

### JSON paths

Ignore paths are dot-separated field names. Array elements are written `[]` (or `[*]`) to match every index, or `[2]` to match one: `meta.updated_at`, `items[].id`, `data.users[0].token`. A leading `$` or `$.` is accepted. An ignored path also ignores everything below it.

## Configuration reference

Every setting can be given as a flag or as an environment variable; flags win.

| Flag | Environment variable | Default | Meaning |
|---|---|---|---|
| `--listen` | `GHOSTWIRE_LISTEN` | `127.0.0.1:8080` | proxy listen address |
| `--admin` | `GHOSTWIRE_ADMIN` | `127.0.0.1:9090` | admin listener (`/healthz`, `/metrics`) |
| `--upstream` | `GHOSTWIRE_UPSTREAM` | required | upstream base URL |
| `--shadow` | `GHOSTWIRE_SHADOW` | empty | shadow base URL; enables live comparison |
| `--shadow-header` | `GHOSTWIRE_SHADOW_HEADERS` | empty | headers for the shadow, `Name: value`; env uses `;` as separator |
| `--shadow-allow-unsafe` | `GHOSTWIRE_SHADOW_ALLOW_UNSAFE` | `false` | also send mutating methods to the shadow |
| `--db` | `GHOSTWIRE_DB` | `ghostwire.db` | SQLite file |
| `--workers` | `GHOSTWIRE_WORKERS` | `4` | capture/shadow workers |
| `--queue-size` | `GHOSTWIRE_QUEUE_SIZE` | `1024` | queue capacity; overflow drops new events |
| `--sample-rate` | `GHOSTWIRE_SAMPLE_RATE` | `1` | fraction of requests captured |
| `--max-request-bytes` | `GHOSTWIRE_MAX_REQUEST_BYTES` | `10485760` | larger request bodies get 413 |
| `--max-capture-bytes` | `GHOSTWIRE_MAX_CAPTURE_BYTES` | `1048576` | bytes stored per body; excess is truncated |
| `--read-timeout` | `GHOSTWIRE_READ_TIMEOUT` | `30s` | client read timeout |
| `--write-timeout` | `GHOSTWIRE_WRITE_TIMEOUT` | `60s` | client write timeout |
| `--upstream-timeout` | `GHOSTWIRE_UPSTREAM_TIMEOUT` | `30s` | total budget per proxied request (504 when exceeded) |
| `--shadow-timeout` | `GHOSTWIRE_SHADOW_TIMEOUT` | `10s` | timeout per shadow request |
| `--shutdown-timeout` | `GHOSTWIRE_SHUTDOWN_TIMEOUT` | `15s` | graceful shutdown and queue drain budget |
| `--redact-header` | `GHOSTWIRE_REDACT_HEADERS` | Authorization, Proxy-Authorization, Cookie, Set-Cookie, X-Api-Key, X-Auth-Token | headers masked |
| `--redact-field` | `GHOSTWIRE_REDACT_FIELDS` | password, passwd, secret, token, access_token, refresh_token, id_token, api_key, apikey, client_secret, authorization | JSON/form fields masked |
| `--redact-query` | `GHOSTWIRE_REDACT_QUERY` | token, access_token, api_key, apikey, key, signature, password | query parameters masked |
| `--ignore-path` | `GHOSTWIRE_IGNORE_PATHS` | empty | JSON paths ignored in comparison |
| `--compare-header` | `GHOSTWIRE_COMPARE_HEADERS` | `Content-Type` | response headers compared |
| `--latency-ratio` | `GHOSTWIRE_LATENCY_RATIO` | `2` | candidate/baseline ratio that flags a regression; `0` disables |
| `--latency-floor` | `GHOSTWIRE_LATENCY_FLOOR` | `50ms` | minimum absolute slowdown to flag |

Replay-only flags: `--target`, `--method`, `--path`, `--status`, `--since`, `--limit`, `--concurrency`, `--rate`, `--timeout`, `--max-response-bytes`, `--allow-unsafe`, `--header`, `--out`, `--json`, `--fail-on-regression`, `--quiet`.

Replacing a list setting on the command line replaces the default list; it does not extend it.

## Admin endpoints

- `GET /healthz` returns 200 `{"status":"ok"}` when the database answers, 503 otherwise.
- `GET /metrics` returns JSON: uptime, capture counters (`received`, `sampled_out`, `enqueued`, `dropped`, `stored`, `store_errors`, `shadow_observed`, `shadow_errors`, queue length/capacity) and, when a shadow is configured, the live regression report.

## Example capture and replay session (illustrative)

The following is a hand-written example of what a session looks like. It is not output from a real run.

```
$ ghostwire serve --upstream http://127.0.0.1:9001 --db demo.db
ghostwire dev
  proxy    http://127.0.0.1:8080 -> http://127.0.0.1:9001
  admin    http://127.0.0.1:9090 (/healthz, /metrics)
  storage  demo.db
  capture  4 workers, queue 1024, sample rate 1
^C
stopped: 9 requests seen, 9 stored, 0 dropped, 0 sampled out, 0 store errors

$ ghostwire capture list --db demo.db --limit 3
ID  TIME                 METHOD  STATUS  LATENCY  PATH
9   2026-11-29 10:00:03  POST    201     1.2ms    /orders
8   2026-11-29 10:00:03  GET     200     1.1ms    /legacy
7   2026-11-29 10:00:03  GET     200     1.4ms    /stamp

showing 3 of 9 matching captures (newest first)
```

## Sample regression report (illustrative)

Hand-written example; numbers are not measurements.

```
Run #1 (replay) against http://127.0.0.1:9002
Generated 2026-11-29T10:01:00Z

Requests            8 total, 8 succeeded, 0 failed, 1 skipped
Status mismatches   1
Response diffs      2
Formatting only     1
Latency regressions 1

LATENCY (ms)  P50   P95    P99
baseline      1.3   5.9    5.9
candidate     1.5   150.8  150.8

ENDPOINT         REQ  FAIL  STATUS  DIFF  FMT  SLOW  P95 BASE  P95 CAND
GET /health      1    0     0       0     0    0     1.1       1.2
GET /legacy      1    0     1       0     0    0     1.4       1.5
GET /orders      1    0     0       1     0    0     1.6       1.8
GET /slow        1    0     0       0     0    1     5.9       150.8
GET /users/{id}  3    0     0       1     1    0     1.3       1.5

Findings (4 of 4 recorded)
  #3 GET /users/2  status 200 -> 200
      - body removed email: was "user2@example.com"
      - body added display_name: now "User 2"
  #5 GET /orders  status 200 -> 200
      - body changed orders[1].total: 5 -> 5.5

Result: REGRESSIONS DETECTED
```

## Testing

```bash
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Coverage by area: HTTP forwarding, concurrent traffic, timeouts, body limits, truncation and graceful shutdown (`internal/proxy`); capture persistence, redaction on the persistence path, queue overflow, sampling and close semantics (`internal/capture`); redaction rules (`internal/redaction`); structural JSON comparison, ignored paths, headers and latency (`internal/compare`); replay safety, credential stripping, concurrency, rate limiting, cancellation and timeouts (`internal/replay`); migrations, filters and concurrent writes (`internal/storage`); percentiles and endpoint grouping (`internal/report`); configuration parsing (`internal/config`); and a full proxy + shadow + replay scenario with two `httptest` servers (`internal/integration`).

## Docker

```bash
go mod tidy
export GHOSTWIRE_UPSTREAM=http://host.docker.internal:9001
docker compose up --build
```

The image is a multi-stage build that produces a static binary and runs as a non-root `ghostwire` user. SQLite data lives on the `ghostwire-data` named volume mounted at `/data`. The container health check calls `/healthz` on the admin port. The admin port is published on `127.0.0.1` only by default in `docker-compose.yml`.

## Design decisions and trade-offs

- **Pure-Go SQLite, one connection.** `modernc.org/sqlite` avoids cgo. The pool is limited to one connection, so writes are serialized and safe; throughput is bounded by a single writer, which is adequate for a capture tool.
- **Drop, never block.** The capture queue is bounded and overflow drops the newest event and increments a counter. The client path only does a non-blocking channel send.
- **Redaction in the worker, before storage and before shadowing.** Raw events live briefly in memory in the queue; nothing unredacted reaches disk or the shadow. JSON bodies are rewritten only when a field was actually redacted, so untouched bodies keep their original bytes and formatting differences stay detectable.
- **Unparseable JSON with a JSON content type is replaced by the mask**, because partial redaction of malformed data cannot be guaranteed.
- **Credentials never travel.** Replay strips authentication headers, anything redacted, and hop-by-hop headers unconditionally; target credentials must be given explicitly.
- **Compressed bodies are not stored.** The proxy asks the upstream for an uncompressed response (Go's transport then decodes transparently); bodies that still carry a `Content-Encoding` are stored as a placeholder.
- **Baseline is what the proxy saw.** Comparison uses the captured response, not a fresh call to production, which keeps shadow mode from doubling production load.
- **Reservoir sampling for percentiles.** Each latency series keeps at most 50,000 samples; beyond that, percentiles are approximate.
- **Latency numbers are indicative.** Baseline latency is proxy-measured to full response write; candidate latency is replay-client-measured to full body read. They are comparable, not identical measurements.

## Current limitations and future improvements

- Not compiled or run in the environment where it was written; see VALIDATION.md.
- Redacted request bodies are replayed as stored, so requests whose bodies contained redacted secrets will not behave like the originals.
- Only JSON bodies get structural comparison; other bodies compare byte for byte.
- No WebSocket or streaming-body capture; large bodies are truncated and truncated bodies are not compared.
- Request replay ordering and session state (login flows, dependent requests) are not modelled.
- Shadow mode samples are processed per event with no batching; `ghostwire report` for a shadow run is only finalised on clean shutdown.
- Ideas: Prometheus exposition format, body retention policies, per-endpoint ignore rules, HAR import/export, TLS upstream client certificates.
# spookwire
