#!/usr/bin/env bash
#
# M6 — final verification.
#
# Runs the checks that need different stack configurations, in the right order,
# and leaves the stack back in its production configuration afterwards.
#
#   phase 1  WINDOW_SECONDS=60  stress, override, fail-closed
#   phase 2  WINDOW_SECONDS=5   sliding-window boundary, Retry-After
#
# Phase 2 restarts the app nodes with a shorter window. Nothing about the
# limiter changes — WINDOW_SECONDS is a configuration value on the same code
# path. A 60-second boundary test would take minutes per assertion and tell us
# nothing extra.
#
# Requires: docker compose, go, bash 4+. Run from solution/.

set -uo pipefail

if [[ -z "${BASH_VERSINFO:-}" || "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "ERROR: needs bash 4 or newer (found ${BASH_VERSION:-unknown})." >&2
  exit 2
fi

cd "$(dirname "$0")/.." || exit 2

GREEN=$'\033[32m'; RED=$'\033[31m'; YELLOW=$'\033[33m'; RESET=$'\033[0m'
FAILURES=0

banner() {
  echo
  echo "══════════════════════════════════════════════════════════════════════════"
  echo "  $1"
  echo "══════════════════════════════════════════════════════════════════════════"
}

restack() { # restack <window-seconds>
  echo "  bringing app nodes up with WINDOW_SECONDS=$1 ..."
  WINDOW_SECONDS="$1" docker compose up -d --force-recreate --wait app1 app2 app3 >/dev/null 2>&1
  local rc=$?
  if [[ $rc -ne 0 ]]; then
    echo "${RED}  failed to restart app nodes with WINDOW_SECONDS=$1${RESET}"
    return 1
  fi
  sleep 2
}

run_suite() { # run_suite <label> <window> <extra args...>
  local label="$1"; shift
  local window="$1"; shift
  echo
  echo "── ${label} ─────────────────────────────────────────────"
  ( cd harness && go run . -suite m6 -window "$window" "$@" )
  local rc=$?
  [[ $rc -ne 0 ]] && FAILURES=$((FAILURES + 1))
  return 0
}

banner "M6 phase 1 — production window (60s)"
restack 60 || exit 1
run_suite "stress / override / fail-closed" 60 -only stress-burst
run_suite "" 60 -only override-window
run_suite "" 60 -only fail-closed

banner "M6 phase 2 — short window (12s) for boundary-sensitive checks"
restack 12 || exit 1
run_suite "sliding-window boundary" 12 -only sliding-window-boundary
run_suite "Retry-After under load" 12 -only retry-after

banner "restoring the production window (60s)"
restack 60 || exit 1

banner "closing statement"
( cd harness && go run . -suite m6 -window 60 -only override-window -report ) \
  | sed -n '/VERIFIED BY THESE RUNS/,$p'

echo
if [[ "$FAILURES" -eq 0 ]]; then
  printf '%sM6 VERIFIED%s — all final checks passed. Stack is back on the 60s window.\n\n' "$GREEN" "$RESET"
  exit 0
else
  printf '%sM6 FAILED%s — %d check group(s) failed.\n\n' "$RED" "$RESET" "$FAILURES"
  exit 1
fi
