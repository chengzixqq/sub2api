#!/bin/sh
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$repo_root"

fail() {
  printf 'shutdown timeout test failed: %s\n' "$1" >&2
  exit 1
}

assert_compose_grace_period() {
  file=$1
  count=$(awk '
    $0 == "  sub2api:" {
      in_application = 1
      next
    }
    in_application && $0 ~ /^  [A-Za-z0-9_-]+:$/ {
      in_application = 0
    }
    in_application && $0 == "    stop_grace_period: 180s" {
      count++
    }
    END { print count + 0 }
  ' "$file")
  [ "$count" -eq 1 ] || fail "$file must set stop_grace_period: 180s for sub2api"
}

assert_systemd_value() {
  file=$1
  expected=$2
  count=$(awk -v expected="$expected" '
    $0 == "[Service]" {
      in_service = 1
      next
    }
    $0 ~ /^\[/ {
      in_service = 0
    }
    in_service && $0 == expected {
      count++
    }
    END { print count + 0 }
  ' "$file")
  [ "$count" -eq 1 ] || fail "$file must set $expected in its service section"
}

for compose_file in \
  deploy/docker-compose.yml \
  deploy/docker-compose.local.yml \
  deploy/docker-compose.standalone.yml \
  deploy/docker-compose.dev.yml
do
  assert_compose_grace_period "$compose_file"
done

for service_file in deploy/sub2api.service deploy/install.sh; do
  assert_systemd_value "$service_file" 'TimeoutStopSec=180'
  assert_systemd_value "$service_file" 'KillMode=mixed'
done

printf 'shutdown timeout test passed\n'
