# Validation

Validation was run against the current repository checkout on Linux with Go 1.27.4 and Docker 29.10.1.

## Passed

```text
go test ./...
go test -race ./...
go vet ./...
go build ./...
gofmt -l .
docker build -t spookwire:day2-check .
```

The full unit and integration test suites passed, including capture shutdown races, SQLite guarantees, replay response failures, and proxy behavior with a blocked shadow observer. The formatting check printed no files.

Focused checks also passed for the changed areas:

```text
go test ./internal/redaction -run 'TestMalformedJSONLookingBodyFailsClosedForAnyContentType|TestUnparseableJSONIsFullyMasked|TestNonJSONBodyIsUnchanged' -count=1
go test -race ./internal/capture -count=1
go test -race ./internal/storage -run '^TestConcurrentReadsAndWrites$' -count=1
go test -race ./internal/proxy -run '^TestBlockedShadowDoesNotDelayLiveResponse$' -count=1
go test ./internal/replay -count=1
```

The full `go test -race ./...` suite passed across all packages on Linux.

## Not Completed

`sh scripts/demo.sh` could not complete because its fixed listeners on `127.0.0.1:8080` and `127.0.0.1:9090` were already occupied. Those existing listeners were not stopped or modified. The demo's curl request consequently received HTTP 504. The script does not currently support alternate ports.

Docker image build succeeded. `docker compose up` and live container health checks were not run.

## Shutdown Contract

`capture.Pipeline.Close` closes submissions and drains queued events until its context is canceled. At the deadline it cancels in-flight work and returns without waiting indefinitely. Workers and observers must honor the context they receive to terminate promptly. Go cannot forcibly terminate an arbitrary goroutine; an uncooperative worker may finish after `Close` has returned.

## Final release verification

The final checkout passed:

```text
gofmt -l .
go test ./...
go test -race ./...
go vet ./...
go build ./...
docker build -t spookwire:final-check .
CLI help and version smoke checks
```

The Docker image built successfully. CLI help and version smoke checks passed against the source checkout.

## Day 4 verification summary

The implementation now verifies configurable listener addresses and port `0`, bounded capture truncation, secret placeholders with runtime environment resolution, structural JSON comparison, incremental HTTP streaming, and explicit rejection of WebSocket upgrades. WebSocket frame forwarding is not implemented or claimed.

`go vet ./...`, `go build ./...`, `go run ./cmd/spookwire --help`, `go run ./cmd/spookwire version`, and `docker build -t spookwire:day4-check .` passed.

Final gate passed: `gofmt -l .` (no output), `go test ./...`, `go test -race ./...`, `go vet ./...`, and `go build ./...`.
