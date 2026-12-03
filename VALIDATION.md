# Validation

**This ZIP is unverified.** The environment that produced it had no Go toolchain, no Docker and no network access. Nothing in it has been compiled, vetted, tested, run or rendered. No result is claimed.

## Commands to run, in order

```bash
unzip spookwire.zip && cd spookwire
go mod tidy
gofmt -l -w .
go build ./...
go vet ./...
go test ./...
go test -race ./...
sh scripts/demo.sh
docker build -t spookwire:local .
docker compose up --build
```

Then, with `docker compose up` running (and an upstream on `http://host.docker.internal:9001`, for example `go run ./examples/servers`):

```bash
curl -fsS http://127.0.0.1:9090/healthz
curl -fsS http://127.0.0.1:8080/health
curl -fsS http://127.0.0.1:9090/metrics
docker compose ps
```

## Expected first-run problems (not yet seen, but likely)

- `go.sum` is absent on purpose; `go mod tidy` creates it. The Dockerfile copies `go.sum`, so generate it before `docker build`.
- `go.mod` pins `modernc.org/sqlite v1.34.5`. If that version does not resolve, choose the nearest released version and rerun `go mod tidy`.
- Some struct and map literals in the Go files may not be in canonical `gofmt` alignment; `gofmt -l -w .` fixes that and CI checks it.
- The code has never been through a compiler: expect possible compile errors, unused imports or type mismatches.
- Several tests rely on timing (rate limiting, cancellation, timeouts, graceful shutdown, partial sampling bounds) and may need threshold adjustments on slow machines.

## Unverified

- Compilation of every package, `go vet` and `gofmt` cleanliness.
- All unit and integration tests, with and without `-race`.
- Clean startup of `spookwire serve` and graceful shutdown on SIGINT/SIGTERM.
- The two-server demo (`scripts/demo.sh`), including the `sed` extraction of the POST capture ID and the exact report contents.
- Behaviour of `modernc.org/sqlite` with the DSN pragmas used (`busy_timeout`, `journal_mode(WAL)`, `foreign_keys`, `synchronous`), and BLOB/NULL handling of nil byte slices.
- Docker image build, non-root runtime, volume permissions, the `wget` health check, and Compose networking via `host.docker.internal`.
- GitHub Actions workflow syntax and behaviour.
- Rendering of the README Mermaid diagram (it was copied verbatim from the specification).
- Every example output in the README, which is hand-written.
- Compatibility, performance and scalability: no measurements exist and none are claimed.

## What was checked without a toolchain

Only manual review and the lightweight static checks listed in the delivery message (import usage and brace balance heuristics, ZIP extraction). These are not substitutes for the commands above.
