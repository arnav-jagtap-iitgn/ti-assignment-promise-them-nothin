#!/usr/bin/env bash
#
# M1 verification.
#
# Proves three things and nothing more:
#   1. Each app node is individually reachable and reports the NODE_ID it was
#      configured with (catches a copy-paste error in compose).
#   2. Requests through the load balancer reach all three nodes.
#   3. Every node can reach Postgres over the compose network.
#
# This is NOT a rate-limiter test. It is closed-loop (one request at a time)
# on purpose: M1 has no concurrency-sensitive behaviour, and the real
# open-loop harness arrives in M7.
#
# PORTABILITY NOTE
# ----------------
# The distribution tally is done in pure bash rather than
# `sort | uniq -c | sort -rn`. On Windows (Git Bash / WSL with the Windows PATH
# inherited) `sort` can resolve to C:\Windows\System32\sort.exe, which does not
# understand GNU options and reports "The system cannot find the file
# specified." The result was a silent miscount, not an obvious crash. `sort`
# and `find` are the coreutils names with native Windows counterparts, so this
# script avoids both.
#
# External commands required: bash 4+, curl, sed, grep. Nothing else.

set -uo pipefail

if [[ -z "${BASH_VERSINFO:-}" || "${BASH_VERSINFO[0]}" -lt 4 ]]; then
  echo "ERROR: this script needs bash 4 or newer (found: ${BASH_VERSION:-unknown})." >&2
  echo "       On macOS run it with a Homebrew bash, not /bin/bash 3.2." >&2
  exit 2
fi

LB="${LB:-http://127.0.0.1:8080}"
N="${N:-30}"
FAILURES=0

pass() { printf '  \033[32mPASS\033[0m  %s\n' "$1"; }
fail() { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; FAILURES=$((FAILURES + 1)); }
info() { printf '  ....  %s\n' "$1"; }

echo
echo "M1 topology verification"
echo "========================"

# ---------------------------------------------------------------------------
echo
echo "[1/3] Direct node reachability and identity"
for spec in "app1:8081" "app2:8082" "app3:8083"; do
  expected="${spec%%:*}"
  port="${spec##*:}"
  actual=$(curl -sf --max-time 5 "http://127.0.0.1:${port}/api/v1/ping" \
    | sed -n 's/.*"node_id":"\([^"]*\)".*/\1/p')
  if [[ "$actual" == "$expected" ]]; then
    pass "port ${port} -> ${actual}"
  else
    fail "port ${port} -> expected '${expected}', got '${actual:-<no response>}'"
  fi
done

# ---------------------------------------------------------------------------
echo
echo "[2/3] Postgres reachability from each node"
for port in 8081 8082 8083; do
  body=$(curl -sf --max-time 5 "http://127.0.0.1:${port}/healthz" || true)
  node=$(printf '%s' "$body" | sed -n 's/.*"node_id":"\([^"]*\)".*/\1/p')
  if printf '%s' "$body" | grep -q '"tcp_reachable":true'; then
    pass "${node:-port $port} can reach postgres:5432"
  else
    fail "${node:-port $port} cannot reach postgres (healthz: ${body:-<no response>})"
  fi
done

# ---------------------------------------------------------------------------
echo
echo "[3/3] Load-balancer distribution over ${N} requests"

declare -A node_counts=()
responses=0     # LB returned a 2xx
with_node=0     # ...and that response carried an X-Node-Id header

for ((i = 0; i < N; i++)); do
  headers=$(curl -sf --max-time 5 -o /dev/null -D - "${LB}/api/v1/ping" 2>/dev/null) || continue
  responses=$((responses + 1))

  node=""
  while IFS= read -r line; do
    line="${line%$'\r'}"                       # strip CR from HTTP line endings
    case "$line" in
      [Xx]-[Nn]ode-[Ii]d:*)
        node="${line#*:}"
        node="${node//[[:space:]]/}"           # trim, pure bash
        ;;
    esac
  done <<< "$headers"

  if [[ -n "$node" ]]; then
    node_counts["$node"]=$(( ${node_counts["$node"]:-0} + 1 ))
    with_node=$((with_node + 1))
  fi
done

info "responses received: ${responses}/${N}"
info "responses carrying X-Node-Id: ${with_node}/${responses}"

if [[ "$responses" -ne "$N" ]]; then
  fail "expected ${N} responses through the LB, got ${responses}"
fi

# Separating these two conditions matters. A response that arrives without the
# header is a different fault from a response that never arrives, and the
# earlier version of this script could not tell them apart.
if [[ "$responses" -gt 0 && "$with_node" -ne "$responses" ]]; then
  fail "$(( responses - with_node )) response(s) carried no X-Node-Id header"
fi

distinct=${#node_counts[@]}
for node in "${!node_counts[@]}"; do
  info "$(printf '%-6s %3d requests' "$node" "${node_counts[$node]}")"
done

if [[ "$distinct" -eq 3 ]]; then
  pass "all 3 nodes served traffic through the load balancer"
else
  fail "expected 3 distinct nodes, saw ${distinct}"
fi

# Round-robin should be close to even. This is a soft check: a sanity signal,
# not a correctness invariant.
#
# The guard below matters. An earlier version of this check reported PASS when
# zero responses had been collected, because "no node fell below the floor" is
# trivially true of an empty set. An assertion that passes when nothing
# happened is worse than no assertion.
min_expected=$((N / 6))
if [[ "$with_node" -ne "$N" || "$distinct" -ne 3 ]]; then
  fail "distribution check skipped — preconditions not met (need ${N} attributed responses across 3 nodes)"
else
  low=""
  for node in "${!node_counts[@]}"; do
    if [[ "${node_counts[$node]}" -lt "$min_expected" ]]; then
      low+="${node} "
    fi
  done
  if [[ -n "$low" ]]; then
    fail "node(s) served implausibly little traffic (<${min_expected}): ${low% }"
  else
    pass "distribution is plausibly even (no node below ${min_expected})"
  fi
fi

# ---------------------------------------------------------------------------
echo
if [[ "$FAILURES" -eq 0 ]]; then
  printf '\033[32mM1 VERIFIED\033[0m — topology is sound. Ready for M2.\n\n'
  exit 0
else
  printf '\033[31mM1 FAILED\033[0m — %d check(s) failed.\n\n' "$FAILURES"
  exit 1
fi
