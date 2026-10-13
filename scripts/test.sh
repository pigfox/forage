#!/usr/bin/env bash
# Runs the full suite locally: vet, then every test under the race detector
# with per-package coverage.
#
# The Postgres queue tests need a database. When Docker is available this
# starts a throwaway postgres:16-alpine on a random local port, points
# FORAGE_TEST_PG_DSN at it, and removes it on exit. Without Docker those
# tests skip and say so. The browser tests run when Chrome or Chromium is
# installed and skip otherwise.
#
# CI runs `go test -short`, which skips both groups.
set -euo pipefail
cd "$(dirname "$0")/.."

container=""
cleanup() {
	if [ -n "$container" ]; then
		docker rm -f "$container" >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT

if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
	container="forage-test-pg-$$"
	docker run -d --rm --name "$container" \
		-e POSTGRES_PASSWORD=forage -e POSTGRES_DB=forage \
		-p 127.0.0.1::5432 postgres:16-alpine >/dev/null
	port="$(docker port "$container" 5432/tcp | head -n1 | sed 's/.*://')"
	# The image runs a socket-only server while it initialises, so wait
	# for TCP, which only the final server listens on.
	ready=""
	for _ in $(seq 1 120); do
		if docker exec "$container" pg_isready -h 127.0.0.1 -U postgres -d forage >/dev/null 2>&1; then
			ready=1
			break
		fi
		sleep 0.5
	done
	if [ -z "$ready" ]; then
		echo "test.sh: Postgres did not become ready" >&2
		exit 1
	fi
	export FORAGE_TEST_PG_DSN="postgres://postgres:forage@127.0.0.1:${port}/forage?sslmode=disable"
	echo "test.sh: Postgres ready on 127.0.0.1:${port}"
else
	echo "test.sh: Docker is not available; the Postgres queue tests will skip" >&2
fi

go vet ./...
go test -race -count=1 -cover ./...
