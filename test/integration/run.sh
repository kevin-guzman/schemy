#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
compose="$root/test/integration/docker-compose.yml"
project=$(mktemp -d "${TMPDIR:-/tmp}/schemy-integration.XXXXXX")

cleanup() {
  docker compose -f "$compose" down -v --remove-orphans
  rm -rf "$project"
}
trap cleanup EXIT

docker compose -f "$compose" down -v --remove-orphans
docker compose -f "$compose" up -d --wait
cp -R "$root/test/integration/fixture/." "$project/"

export DATABASE_URL='postgres://postgres:postgres@localhost:55432/schemy_test?sslmode=disable'
export DEV_DATABASE_URL='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'
export SCHEMY_TEST_DATABASE_URL="$DATABASE_URL"
export GOCACHE="${TMPDIR:-/tmp}/schemy-go-cache"

schemy() {
  (cd "$root" && go run ./cmd/schemy --config "$project/schemy.yaml" "$@")
}

psql_test() {
  docker compose -f "$compose" exec -T postgres \
    psql -v ON_ERROR_STOP=1 -U postgres -d schemy_test "$@"
}

update_sum() {
  (cd "$root" && go run ./test/integration/update_sum.go "$project/migrations")
}

schemy up --env runtime | tee "$project/first-up.out"
grep -F 'Applied 1 migration(s).' "$project/first-up.out"
schemy status --env runtime | tee "$project/status.out"
grep -F $'applied\t20260101000000\tinit' "$project/status.out"
schemy validate --env runtime
schemy diff --env local | grep -F 'is in sync.'
schemy up --env runtime | grep -F 'Applied 0 migration(s).'

perl -0pi -e 's/email text NOT NULL/email text NOT NULL,\n    schemy_generated_probe text/' "$project/schema/contact.sql"
schemy generate add_generated_probe --env local
generated=$(find "$project/migrations" -name '*_add_generated_probe.sql' -type f)
test -n "$generated"
test -f "$project/.schemy/down/$(basename "$generated")"
test -f "$project/migrations/atlas.sum"
schemy up --env runtime
psql_test -Atc "SELECT attname FROM pg_attribute WHERE attrelid = 'contact'::regclass AND attname = 'schemy_generated_probe' AND NOT attisdropped" | grep -Fx schemy_generated_probe
schemy down --env runtime
test "$(psql_test -Atc "SELECT count(*) FROM pg_attribute WHERE attrelid = 'contact'::regclass AND attname = 'schemy_generated_probe' AND NOT attisdropped")" = 0
schemy up --env runtime

perl -0pi -e 's/schemy_generated_probe text/schemy_generated_probe text,\n    schemy_concurrent_probe text/' "$project/schema/contact.sql"
schemy generate add_concurrent_probe --env local
schemy up --env runtime >"$project/concurrent-a.out" 2>"$project/concurrent-a.err" &
pid_a=$!
schemy up --env runtime >"$project/concurrent-b.out" 2>"$project/concurrent-b.err" &
pid_b=$!
wait "$pid_a"
wait "$pid_b"
grep -F 'Applied 1 migration(s).' "$project"/concurrent-*.out
grep -F 'Applied 0 migration(s).' "$project"/concurrent-*.out

cat >"$project/migrations/20990101000000_transactional_failure.sql" <<'SQL'
-- Statement 1
CREATE TABLE schemy_should_rollback (id integer);

-- Statement 2
ALTER TABLE object_that_does_not_exist ADD COLUMN broken integer;
SQL
update_sum
if schemy up --env runtime; then
  echo 'transactional failure unexpectedly succeeded' >&2
  exit 1
fi
test "$(psql_test -Atc "SELECT to_regclass('schemy_should_rollback') IS NULL")" = t
rm "$project/migrations/20990101000000_transactional_failure.sql"
update_sum

psql_test -c 'CREATE INDEX idx_contact_schemy_atomic_probe ON contact (email)'
cat >"$project/migrations/20990201000000_nontransactional_resume.sql" <<'SQL'
-- Statement 1
ALTER TABLE contact ADD COLUMN schemy_atomic_probe text;

-- Statement 2
CREATE INDEX CONCURRENTLY idx_contact_schemy_atomic_probe ON contact (schemy_atomic_probe);
SQL
update_sum
if schemy up --env runtime; then
  echo 'non-transactional collision unexpectedly succeeded' >&2
  exit 1
fi
schemy status --env runtime | tee "$project/partial-status.out"
grep -F $'failed(1/2)\t20990201000000\tnontransactional_resume' "$project/partial-status.out"
if schemy validate --env runtime; then
  echo 'validate accepted a partial migration' >&2
  exit 1
fi
psql_test -Atc "SELECT attname FROM pg_attribute WHERE attrelid = 'contact'::regclass AND attname = 'schemy_atomic_probe' AND NOT attisdropped" | grep -Fx schemy_atomic_probe
psql_test -c 'DROP INDEX idx_contact_schemy_atomic_probe'
schemy up --env runtime | grep -F 'Applied 1 migration(s).'
schemy validate --env runtime
psql_test -Atc "SELECT a.attname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey) WHERE c.relname = 'idx_contact_schemy_atomic_probe'" | grep -Fx schemy_atomic_probe

(cd "$root" && go test ./...)

echo 'PostgreSQL 18 integration test passed.'
