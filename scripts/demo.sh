#!/usr/bin/env sh
set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(mktemp -d)
PIDS=""

cleanup() {
	for pid in $PIDS; do
		kill "$pid" 2>/dev/null || true
	done
	wait 2>/dev/null || true
	rm -rf "$WORK"
}
trap cleanup EXIT INT TERM

wait_for() {
	i=0
	until curl -fsS -o /dev/null "$1" 2>/dev/null; do
		i=$((i + 1))
		if [ "$i" -gt 100 ]; then
			echo "timed out waiting for $1" >&2
			exit 1
		fi
		sleep 0.1
	done
}

cd "$ROOT"
go build -o "$WORK/ghostwire" ./cmd/ghostwire
go build -o "$WORK/servers" ./examples/servers

"$WORK/servers" &
PIDS="$PIDS $!"
wait_for http://127.0.0.1:9001/health
wait_for http://127.0.0.1:9002/health

GHOSTWIRE_DB="$WORK/demo.db" "$WORK/ghostwire" serve \
	--upstream http://127.0.0.1:9001 \
	--listen 127.0.0.1:8080 \
	--admin 127.0.0.1:9090 &
PROXY_PID=$!
PIDS="$PIDS $PROXY_PID"
wait_for http://127.0.0.1:9090/healthz

echo "== sending traffic through the proxy"
for path in /health /users/1 /users/2 /users/3 /orders /slow /stamp /legacy; do
	curl -fsS -o /dev/null -H "Authorization: Bearer demo-token" "http://127.0.0.1:8080$path"
done
curl -fsS -o /dev/null -X POST -H "Content-Type: application/json" \
	-d '{"item":"widget","password":"hunter2"}' http://127.0.0.1:8080/orders

echo "== proxy metrics"
curl -fsS http://127.0.0.1:9090/metrics
echo

kill -TERM "$PROXY_PID"
wait "$PROXY_PID" || true

export GHOSTWIRE_DB="$WORK/demo.db"

echo "== captured traffic"
"$WORK/ghostwire" capture list

echo "== the captured POST (credentials and password are redacted)"
POST_ID=$("$WORK/ghostwire" capture list --method POST --json | sed -n 's/^ *"id": \([0-9]*\),*$/\1/p' | head -n 1)
"$WORK/ghostwire" capture show "$POST_ID"

echo "== replay against v2"
"$WORK/ghostwire" replay --target http://127.0.0.1:9002 --ignore-path generated_at --latency-floor 30ms --out "$ROOT/demo-report.json"

echo "== stored runs"
"$WORK/ghostwire" report list
echo "JSON report written to $ROOT/demo-report.json"
