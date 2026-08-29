#!/usr/bin/env bash
#
# M2 verification — configuration loading and override evaluation.
#
# The unit tests (`go test ./service/...`) are the primary proof of the
# evaluation rules. This script checks the things unit tests cannot: that all
# three running nodes actually loaded the same file and resolve identical
# limits, and that /api/v1/ping is still unmetered.
#
# Pure bash tallying, no `sort`/`find` — see the portability note in
# verify-m1.sh.

set -uo pipefail

if [[ -z "${BASH_VERSINFO:-}" || "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "ERROR: this script needs bash 4 or newer (found: ${BASH_VERSION:-unknown})." >&2
  exit 2
fi

LB="${LB:-http://127.0.0.1:8080}"
NODES=(8081 8082 8083)
FAILURES=0

pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAILURES=$((FAILURES + 1)); }
info() { printf '  ....  %s\n' "$1"; }

# field <json> <key>  -> value of a scalar JSON field (numbers, bools, strings)
field() {
  printf '%s' "$1" | sed -n "s/.*\"$2\":\"\{0,1\}\([^,\"}]*\)\"\{0,1\}.*/\1/p" | head -1
}

# resolve <port> <customer> <rfc3339>  -> "<effective_limit> <override_active>"
resolve() {
  local body
  body=$(curl -sf --max-time 5 "http://127.0.0.1:$1/debug/config?customer=$2&at=$3" 2>/dev/null) || return 1
  printf '%s %s' "$(field "$body" effective_limit)" "$(field "$body" override_active)"
}

echo
echo "M2 configuration verification"
echo "============================="

# ---------------------------------------------------------------------------
echo
echo "[1/6] Every node loaded the configuration"
for port in "${NODES[@]}"; do
  body=$(curl -sf --max-time 5 "http://127.0.0.1:${port}/debug/config" 2>/dev/null)
  node=$(field "$body" node_id)
  missing=""
  for id in acme-corp globex northwind-demo hooli initech; do
    printf '%s' "$body" | grep -q "\"$id\"" || missing+="$id "
  done
  if [[ -n "$body" && -z "$missing" ]]; then
    pass "${node:-port $port} loaded all 5 customers"
  else
    fail "${node:-port $port} missing customer(s): ${missing:-<no response>}"
  fi
done

# ---------------------------------------------------------------------------
echo
echo "[2/6] All nodes resolve identical limits for the same instant"
# If nodes disagreed here, every later distributed-correctness claim would be
# built on sand.
for at in "2026-03-20T03:00:00Z" "2026-03-20T12:00:00Z" "2026-06-01T03:00:00Z"; do
  first=""
  agree=1
  for port in "${NODES[@]}"; do
    got=$(resolve "$port" northwind-demo "$at") || { agree=0; break; }
    if [[ -z "$first" ]]; then first="$got"
    elif [[ "$got" != "$first" ]]; then agree=0; fi
  done
  if [[ "$agree" -eq 1 && -n "$first" ]]; then
    pass "at ${at}: all nodes agree (limit=${first% *}, override_active=${first#* })"
  else
    fail "at ${at}: nodes disagree or did not respond"
  fi
done

# ---------------------------------------------------------------------------
echo
echo "[3/6] Override window transitions (northwind-demo, 02:00-04:00 UTC)"
check() { # check <customer> <at> <want_limit> <want_active> <label>
  local got want="$3 $4"
  got=$(resolve 8081 "$1" "$2") || { fail "$5 — no response"; return; }
  if [[ "$got" == "$want" ]]; then
    pass "$5 -> limit=$3 active=$4"
  else
    fail "$5 -> got '$got', want '$want'"
  fi
}
check northwind-demo 2026-03-20T01:59:59Z 300  false "before window start"
check northwind-demo 2026-03-20T02:00:00Z 1200 true  "exactly at window start (inside)"
check northwind-demo 2026-03-20T03:00:00Z 1200 true  "mid-window"
check northwind-demo 2026-03-20T04:00:00Z 300  false "exactly at window end (outside)"
check northwind-demo 2026-03-20T12:00:00Z 300  false "outside window"

# ---------------------------------------------------------------------------
echo
echo "[4/6] Expiry is enforced by the service"
check northwind-demo 2027-06-01T03:00:00Z 300 false "past expiry, inside window"

# hooli's override lapsed in the past, so this holds against REAL current time
# with no ?at parameter — the expiry guard is not just a test-time construct.
body=$(curl -sf --max-time 5 "http://127.0.0.1:8081/debug/config?customer=hooli" 2>/dev/null)
lim=$(field "$body" effective_limit); act=$(field "$body" override_active)
if [[ "$lim" == "300" && "$act" == "false" ]]; then
  pass "hooli's lapsed override is inactive at current wall time (limit=300)"
else
  fail "hooli's lapsed override should be inactive now; got limit=${lim:-?} active=${act:-?}"
fi

# ---------------------------------------------------------------------------
echo
echo "[5/6] Override is configuration, not a customer-specific branch"
check initech 2026-03-20T10:00:00Z 600 true  "initech inside its own 09:00-11:00 window"
check initech 2026-03-20T03:00:00Z 300 false "initech outside its window (northwind's window does not apply)"
check acme-corp 2026-03-20T03:00:00Z 300 false "acme-corp has no override"
check globex    2026-03-20T03:00:00Z 300 false "globex has no override"

code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://127.0.0.1:8081/debug/config?customer=who-dis")
if [[ "$code" == "404" ]]; then
  pass "unknown customer returns 404 (no default limit invented)"
else
  fail "unknown customer returned HTTP ${code}, expected 404"
fi

# ---------------------------------------------------------------------------
echo
echo "[6/6] /api/v1/ping is still unmetered"
# Far more requests than any configured limit. A 429 here would mean a limiter
# leaked into M2.
codes_429=0
responses=0
for ((i = 0; i < 50; i++)); do
  c=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 \
        -H 'X-Customer-Id: acme-corp' "${LB}/api/v1/ping")
  [[ "$c" == "200" ]] && responses=$((responses + 1))
  [[ "$c" == "429" ]] && codes_429=$((codes_429 + 1))
done
info "50 requests as acme-corp -> ${responses} x 200, ${codes_429} x 429"
if [[ "$responses" -eq 50 && "$codes_429" -eq 0 ]]; then
  pass "no rate limiting present, as expected at M2"
else
  fail "expected 50x200 and 0x429; got ${responses}x200 and ${codes_429}x429"
fi

# ---------------------------------------------------------------------------
echo
if [[ "$FAILURES" -eq 0 ]]; then
  printf '\033[32mM2 VERIFIED\033[0m — configuration and override evaluation are sound.\n\n'
  exit 0
else
  printf '\033[31mM2 FAILED\033[0m — %d check(s) failed.\n\n' "$FAILURES"
  exit 1
fi
