#!/usr/bin/env bash
# Copyright (C) 2026 Carl-Philip Haensch
# SPDX-License-Identifier: GPL-3.0-or-later
# EXTRA pinned source-definition profile. Universal upgrade-run.sh is unchanged.
set -euo pipefail
OLD=0b7f4bfd4794241faebc377c1ca51b57b4205e15
PIN=upgrade-release-before-sql-permission-declarations-2026-12-01
ROOT=${GITHUB_WORKSPACE:?CI workspace required}
FIXTURE="$ROOT/candidate/tests/storage/persistence"
DATA="$ROOT/upgrade-source-definition-data"
ORACLES="$ROOT/upgrade-source-definition-oracles"
LOGS="$ROOT/upgrade-source-definition-logs"
API_PORT=14531
MYSQL_PORT=14532
PID=
# Refuse an absent/moved checkpoint before either binary or data is opened.
test "$(git -C "$ROOT/base" rev-parse HEAD)" = "$OLD"
test "$(git -C "$ROOT/candidate" rev-parse "$PIN^{commit}")" = "$OLD"
test ! -e "$DATA"
mkdir -p "$DATA" "$ORACLES" "$LOGS"
mysql_args=(timeout --foreground --kill-after=5s 30 mysql --skip-comments --connect-timeout=5 -h 127.0.0.1 -P "$MYSQL_PORT" -u root -padmin)
cleanup() {
  if [ -n "$PID" ]; then kill -TERM "$PID" 2>/dev/null || true; wait "$PID" || true; fi
}
trap cleanup EXIT
start_server() {
  local tree="$1" phase="$2"
  echo "source definition phase: $phase"
  (cd "$ROOT/$tree" && exec ./memcp -data "$DATA" --api-port="$API_PORT" --mysql-port="$MYSQL_PORT" --no-repl lib/main.scm) >"$LOGS/$phase.log" 2>&1 &
  PID=$!
  for attempt in $(seq 1 60); do
    kill -0 "$PID" || { cat "$LOGS/$phase.log"; return 1; }
    if "${mysql_args[@]}" -e 'SELECT 1' >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  cat "$LOGS/$phase.log"; return 1
}
stop_server() {
  "${mysql_args[@]}" -D memcp-tests -e SHUTDOWN
  if kill -0 "$PID" 2>/dev/null; then kill -TERM "$PID"; fi
  wait "$PID"; PID=
}
request() {
  curl --max-time 30 -fsS "http://127.0.0.1:$API_PORT/scm" -u root:admin --data-binary @"$FIXTURE/upgrade-source-definition-$1.scm" >"$ORACLES/$2.json"
}
check() { python3 "$FIXTURE/upgrade-source-definition-oracle.py" "$@"; }
start_server base old-fill
"${mysql_args[@]}" -e 'CREATE DATABASE `memcp-tests`'
request fill old-fill
check true "$ORACLES/old-fill.json"
request observe old-reference
check old "$ORACLES/old-reference.json"
stop_server
start_server base old-restart
request observe old-restarted
check same "$ORACLES/old-restarted.json" "$ORACLES/old-reference.json"
stop_server
# The exact same data is opened normally; no candidate preparation or repair.
start_server candidate candidate-read
request observe candidate-first
check same "$ORACLES/candidate-first.json" "$ORACLES/old-reference.json"
request epochs candidate-initial
check epochs-initial "$ORACLES/candidate-initial.json"
request epochs candidate-initial-repeat
check epochs-initial-same "$ORACLES/candidate-initial-repeat.json" "$ORACLES/candidate-initial.json"
request adopt candidate-identities
check epochs-adopted "$ORACLES/candidate-identities.json" "$ORACLES/candidate-initial.json"
request observe candidate-adopted
check adopted "$ORACLES/candidate-adopted.json" "$ORACLES/old-reference.json" "$ORACLES/candidate-identities.json"
request alter candidate-alter
check true "$ORACLES/candidate-alter.json"
request observe candidate-altered
check altered "$ORACLES/candidate-altered.json" "$ORACLES/old-reference.json" "$ORACLES/candidate-identities.json"
request epochs candidate-altered-identities
check epochs-same "$ORACLES/candidate-altered-identities.json" "$ORACLES/candidate-identities.json"
stop_server
start_server candidate candidate-restart
request observe candidate-restarted
check altered "$ORACLES/candidate-restarted.json" "$ORACLES/old-reference.json" "$ORACLES/candidate-identities.json"
request epochs candidate-restarted-identities
check epochs-same "$ORACLES/candidate-restarted-identities.json" "$ORACLES/candidate-identities.json"
stop_server
