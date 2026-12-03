#!/bin/sh
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$repo_root"

fail() {
  printf 'docker runtime resources test failed: %s\n' "$1" >&2
  exit 1
}

assert_line() {
  file=$1
  line=$2
  tr -d '\r' < "$file" | grep -Fqx -- "$line" || fail "$file is missing: $line"
}

assert_pattern() {
  file=$1
  pattern=$2
  tr -d '\r' < "$file" | grep -Eq -- "$pattern" || fail "$file is missing a line matching: $pattern"
}

assert_count() {
  file=$1
  line=$2
  expected=$3
  actual=$(tr -d '\r' < "$file" | grep -Fxc -- "$line" || true)
  [ "$actual" -eq "$expected" ] || fail "$file has $actual occurrences of '$line', expected $expected"
}

test -s backend/resources/model-pricing/model_prices_and_context_window.json || \
  fail 'fallback pricing data is missing or empty'

for dockerfile in Dockerfile Dockerfile.goreleaser; do
  assert_pattern "$dockerfile" '^FROM postgres:[^[:space:]@]+@sha256:[0-9a-f]{64} AS pg-client$'
  assert_pattern "$dockerfile" '^FROM alpine:[^[:space:]@]+@sha256:[0-9a-f]{64}$'
done

assert_line Dockerfile.goreleaser 'COPY --chown=sub2api:sub2api backend/resources /app/resources'
assert_line Dockerfile.goreleaser 'COPY migration-preflight /app/migration-preflight'
assert_line Dockerfile 'COPY --from=backend-builder --chown=sub2api:sub2api /app/backend/resources /app/resources'
assert_line Dockerfile 'COPY --from=backend-builder --chown=sub2api:sub2api /app/migration-preflight /app/migration-preflight'
assert_count .goreleaser.yaml '      - backend/resources' 4
assert_count .goreleaser.simple.yaml '      - backend/resources' 1
assert_line deploy/docker-compose.yml '    shm_size: ${POSTGRES_SHM_SIZE:-1gb}'
assert_line deploy/docker-compose.local.yml '    shm_size: ${POSTGRES_SHM_SIZE:-1gb}'
assert_line deploy/docker-compose.dev.yml '    shm_size: ${POSTGRES_SHM_SIZE:-1gb}'
assert_line deploy/.env.example 'POSTGRES_SHM_SIZE=1GB'

printf 'docker runtime resources test passed\n'
