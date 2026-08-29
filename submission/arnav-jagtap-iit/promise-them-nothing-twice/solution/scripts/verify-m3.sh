#!/usr/bin/env bash
#
# M3/M4 verification — the limiter over HTTP, against ONE node.
#
# Still single-node on purpose: distribution is M5's job.
#
# The Go integration tests (`make test-db`) are the primary proof of the
# counting rules. This script proves the HTTP contract — status codes, headers,
# and that metering is live — and asserts that a concurrent burst across the
# quota boundary does not over-admit.
#
# Step 6 was a DIAGNOSTIC at M3, where over-admission was expected. With the
# advisory lock in place it is now a hard assertion.
#
# Pure bash tallying, no `sort`/`find` — see the portability note in
# verify-m1.sh.

set -uo pipefail

if [[ -z "${BASH_VERSINFO:-}" || "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "ERROR: this script needs bash 4 or newer (found: ${BASH_VERSION:-unknown})." >&2
  exit 2
fi

NODE="${NODE:-http://127.0.0.1:8081}"   # one node, on purpose
LIMIT="${LIMIT:-300}"                   # acme-corp / globex contracted limit
FAILURES=0

pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAILURES=$((FAILURES + 1)); }
info() { printf '  ....  %s\n' "$1"; }

reset_state() {
  local code
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST --max-time 10 "${NODE}/admin/reset")
  if [[ "$code" != "200" ]]; then
    fail "could not reset limiter state (HTTP ${code}); is ALLOW_ADMIN_RESET=true?"
    return 1
  fi
  return 0
}

# ping <customer> -> HTTP status code
ping_code() {
  curl -s -o /dev/null -w '%{http_code}' --max-time 10 \
    -H "X-Customer-Id: $1" "${NODE}/api/v1/ping"
}

# burst <customer> <n>  -> sets globals: g_ok g_429 g_other
burst() {
  local customer="$1" n="$2" c
  g_ok=0; g_429=0; g_other=0
  for ((i = 0; i < n; i++)); do
    c=$(ping_code "$customer")
    case "$c" in
      200) g_ok=$((g_ok + 1)) ;;
      429) g_429=$((g_429 + 1)) ;;
      *)   g_other=$((g_other + 1)) ;;
    esac
  done
}

echo
echo "M3 limiter verification (single node: ${NODE})"
echo "=================================================="

# ---------------------------------------------------------------------------
echo
echo "[1/6] Request identity contract"
code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "${NODE}/api/v1/ping")
[[ "$code" == "400" ]] && pass "missing X-Customer-Id -> 400" \
                       || fail "missing X-Customer-Id -> ${code}, want 400"

code=$(ping_code "not-a-real-customer")
[[ "$code" == "403" ]] && pass "unknown customer -> 403 (no default limit invented)" \
                       || fail "unknown customer -> ${code}, want 403"

# ---------------------------------------------------------------------------
echo
echo "[2/6] Exactly at the limit"
reset_state || exit 1
burst acme-corp "$LIMIT"
info "sent ${LIMIT} requests: ${g_ok} x 200, ${g_429} x 429, ${g_other} x other"
if [[ "$g_ok" -eq "$LIMIT" && "$g_429" -eq 0 && "$g_other" -eq 0 ]]; then
  pass "all ${LIMIT} requests admitted, none rejected"
else
  fail "expected ${LIMIT}x200 and 0x429; got ${g_ok}x200, ${g_429}x429, ${g_other}x other"
fi

# ---------------------------------------------------------------------------
echo
echo "[3/6] One over the limit"
# The budget is already exhausted from step 2 — one more must be refused.
headers=$(curl -s -o /dev/null -D - --max-time 10 -H 'X-Customer-Id: acme-corp' "${NODE}/api/v1/ping")
status=$(printf '%s' "$headers" | head -1)
retry=""
while IFS= read -r line; do
  line="${line%$'\r'}"
  case "$line" in
    [Rr]etry-[Aa]fter:*) retry="${line#*:}"; retry="${retry//[[:space:]]/}" ;;
  esac
done <<< "$headers"

if [[ "$status" == *"429"* ]]; then
  pass "request $((LIMIT + 1)) -> 429"
else
  fail "request $((LIMIT + 1)) -> ${status}, want 429"
fi

if [[ -n "$retry" && "$retry" =~ ^[0-9]+$ && "$retry" -ge 1 && "$retry" -le 60 ]]; then
  pass "Retry-After present and plausible (${retry}s, window is 60s)"
else
  fail "Retry-After = '${retry:-<absent>}'; want an integer between 1 and 60"
fi

# ---------------------------------------------------------------------------
echo
echo "[4/6] Rejected requests do not consume quota"
# Flood far past the limit, then confirm the admitted total is still exactly
# LIMIT. If 429s consumed budget, the extra rejections would push the stored
# count higher and this number would drift.
reset_state || exit 1
burst acme-corp $((LIMIT + 120))
info "sent $((LIMIT + 120)) requests: ${g_ok} x 200, ${g_429} x 429"
if [[ "$g_ok" -eq "$LIMIT" && "$g_429" -eq 120 ]]; then
  pass "exactly ${LIMIT} admitted despite 120 extra rejections"
else
  fail "expected ${LIMIT}x200 and 120x429; got ${g_ok}x200 and ${g_429}x429"
fi

# ---------------------------------------------------------------------------
echo
echo "[5/6] Per-customer isolation"
# acme-corp is exhausted from step 4. globex must be untouched.
burst globex 25
info "globex sent 25 requests while acme-corp is exhausted: ${g_ok} x 200, ${g_429} x 429"
if [[ "$g_ok" -eq 25 && "$g_429" -eq 0 ]]; then
  pass "globex unaffected by acme-corp's flood"
else
  fail "globex got ${g_ok}x200 and ${g_429}x429; want 25x200"
fi

# ---------------------------------------------------------------------------
echo
echo "[6/6] Concurrent burst across the quota boundary"
reset_state || exit 1

# Fill the budget to just below the limit SEQUENTIALLY, then fire a concurrent
# burst across the boundary. Priming this way is what makes the burst actually
# straddle the limit: firing 100 concurrent requests at a limit of 300 could
# never over-admit and would prove nothing.
headroom=20
prime=$((LIMIT - headroom))
burst_size=$((headroom * 3))

burst acme-corp "$prime"
if [[ "$g_ok" -ne "$prime" ]]; then
  fail "priming failed: admitted ${g_ok} of ${prime}"
else
  info "primed sequentially to ${prime}/${LIMIT} (${headroom} slots left)"
fi

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

for ((i = 0; i < burst_size; i++)); do
  ( ping_code acme-corp > "$tmpdir/$i" ) &
done
wait

burst_admitted=0
for f in "$tmpdir"/*; do
  [[ "$(cat "$f")" == "200" ]] && burst_admitted=$((burst_admitted + 1))
done
total=$((prime + burst_admitted))

info "fired ${burst_size} concurrent requests into ${headroom} remaining slots"
info "burst admitted: ${burst_admitted} (want exactly ${headroom})"
info "total admitted: ${total} against a limit of ${LIMIT}"

# SAFETY: over-admission is a correctness failure.
if [[ "$total" -gt "$LIMIT" ]]; then
  fail "SAFETY VIOLATED: over-admitted by $((total - LIMIT)) under concurrency"
else
  pass "no over-admission: ${total} <= ${LIMIT}"
fi

# LIVENESS: the burst offered 3x the remaining headroom, so filling the budget
# exactly is the only correct outcome. Without this a limiter that rejected
# everything would pass the safety check trivially.
if [[ "$total" -eq "$LIMIT" ]]; then
  pass "budget filled exactly: ${total}/${LIMIT}"
else
  fail "LIVENESS: total admitted ${total}, want exactly ${LIMIT} (offered ${burst_size} into ${headroom} slots)"
fi

# ---------------------------------------------------------------------------
echo
if [[ "$FAILURES" -eq 0 ]]; then
  printf '\033[32mM3/M4 VERIFIED\033[0m — sequential AND concurrent limiting are correct\n'
  printf 'on one node. Multi-node distribution is still unproven (M5).\n\n'
  exit 0
else
  printf '\033[31mM3/M4 FAILED\033[0m — %d check(s) failed.\n\n' "$FAILURES"
  exit 1
fi
