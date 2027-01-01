#!/bin/sh
# Run the server's tests that need a real PostgreSQL: the move of a SQLite
# database into one (ADR 26-12-09-704 §7), the row-lock races, the leases of
# servers sharing one database (ADR 26-12-08-417), and the reconcile engine's
# claim and renewal SQL.
#
# Usage: scripts/test-postgres.sh
#
# With DISCOBOX_TEST_POSTGRES_DSN set, the tests use that database, each on a
# schema of its own that it drops. Without it, a throwaway PostgreSQL is
# started in Docker (server/internal/containertest's postgresImage, pinned by
# digest), published on a free loopback port, and removed when the tests end.
# Either way the same command runs locally and in CI.
set -eu

# The containertest fixture's image, read from its one home, so both test
# targets run the same pinned PostgreSQL.
fixture=server/internal/containertest/container_test.go
image="$(sed -n 's/^const postgresImage = "\(.*\)"$/\1/p' "$fixture")"
if [ -z "$image" ]; then
	echo "no postgresImage constant in $fixture" >&2
	exit 1
fi

if [ -z "${DISCOBOX_TEST_POSTGRES_DSN:-}" ]; then
	docker pull --quiet "$image" >/dev/null
	container="$(docker run --detach --rm --publish 127.0.0.1::5432 \
		--env POSTGRES_PASSWORD=discobox-test --env POSTGRES_DB=discobox "$image")"
	trap 'docker rm --force "$container" >/dev/null 2>&1 || true' EXIT INT TERM
	tries=0
	until docker exec "$container" pg_isready --quiet -U postgres -d discobox -h 127.0.0.1; do
		tries=$((tries + 1))
		if [ "$tries" -ge 60 ]; then
			echo "PostgreSQL did not become ready" >&2
			docker logs "$container" >&2 || true
			exit 1
		fi
		sleep 1
	done
	port="$(docker port "$container" 5432/tcp | head -n 1)"
	DISCOBOX_TEST_POSTGRES_DSN="postgres://postgres:discobox-test@${port}/discobox?sslmode=disable"
	export DISCOBOX_TEST_POSTGRES_DSN
fi

# The packages whose tests read DISCOBOX_TEST_POSTGRES_DSN. Everywhere else
# they skip, so ci:test passes no DSN.
go test -count=1 \
	./server/internal/cluster \
	./server/internal/database \
	./server/internal/reconcile \
	./server/internal/store \
	./server/internal/store/lockrace \
	./server/internal/resources/gateways \
	./server/internal/resources/providers \
	./server/internal/resources/secrets
