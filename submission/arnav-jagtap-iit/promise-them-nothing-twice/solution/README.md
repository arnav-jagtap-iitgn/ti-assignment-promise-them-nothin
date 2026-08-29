# RelayAPI rate limiter — Milestones M1–M6

**`/api/v1/ping` is metered and concurrency-safe on a single node.**

- **M1** proved the deployment shape: three identical stateless app nodes, a
  shared Postgres, and a round-robin load balancer.
- **M2** added customer configuration, strict startup validation, and the
  override evaluation function.
- **M3** made `/api/v1/ping` metered by a Postgres-backed sliding window log,
  single node, deliberately without the per-customer lock — so the race was
  demonstrable.
- **M4** closes that race with a transaction-scoped per-customer advisory lock.
- **M5** proves the same limiter stays correct across all three nodes.
- **M6** is the final verification layer: window boundary, stress, Retry-After,
  override behaviour, and fail-closed under a state-store outage.

## Counting semantics (M3)

> RelayAPI counts requests using a **sliding window log**. For each customer we
> retain the timestamp of every **admitted** request in the last 60 seconds.
> When a request arrives we discard timestamps older than 60 seconds, count
> what remains, and admit the request only if that count is **strictly below**
> the customer's effective limit. Admitted requests are recorded; **rejected
> requests are not counted against the customer** and receive `429` with a
> `Retry-After` header derived from when the oldest retained timestamp falls
> out of the window.
>
> A customer's **effective limit** comes from configuration and may differ from
> their **contracted limit** while a time-bounded commercial exception is in
> force. Both values are recorded on every decision. The counting method is
> identical for all customers; only the configured limit varies.

Timestamps come from the database clock (`now()`), never from an app node, so
node clock differences cannot affect counting. The window is a service-level
setting (`WINDOW_SECONDS`, default 60), not per-customer.

### Status codes

| Code | Meaning |
| --- | --- |
| 200 | Admitted |
| 400 | No `X-Customer-Id` header |
| 403 | Customer not in configuration — no default limit is invented |
| 429 | Rate limited, with `Retry-After` |
| 503 | Limiter could not reach its state store — **fail closed** |

The 503 is deliberately not a 429. A 429 asserts "you exceeded your quota",
which would be a lie when the real cause is that we could not count.

## Final verification (M6)

```bash
make up
make verify-m6      # ~3-4 minutes; restores the 60s window when done
```

`scripts/verify-m6.sh` runs two phases. Phase 1 uses the production 60-second
window for stress, override and fail-closed. Phase 2 restarts the app nodes with
a short window for the boundary-sensitive checks, then restores 60s. Nothing
about the limiter changes between phases — `WINDOW_SECONDS` is a configuration
value on the same code path.

The discriminating check is **sliding-window-boundary**. It computes the next
clock-aligned boundary from database time, places a full budget just before it
and another full batch just after:

| | Admitted |
| --- | --- |
| batch 1, before the boundary | 300 |
| batch 2, after the boundary | **0** |
| what a fixed-window limiter would have admitted | ~600 |

The test calibrates its own lead time by timing a batch first, and asserts that
batch 1 genuinely landed before the boundary — so a mis-timed run reports itself
inconclusive rather than passing by luck.

Run `cd harness && go run . -suite m6 -report` for the closing statement of what
is verified, what is a known limitation, and what remains an unvalidated
production assumption.

## Multi-node correctness (M5)

`harness/` is a standalone stdlib-only Go program that drives the running stack
over HTTP. It counts admissions from the status codes it observed itself, never
from a counter the service reports, and reads `X-Node-Id` only for attribution.

```bash
make up
make verify-m5
```

All assertions are on the **peak admissions in any trailing window**, never on a
lifetime total. Those are different claims: over a run longer than 60s a correct
limiter admits far more than L in total, because old timestamps age out of the
window and free capacity. The harness stamps each admission with the database
time the limiter itself used and computes a rolling maximum.

The scenario that matters most is **distribution-independence**: the same
customer, the same offered load, three routings.

| Routing | Actual admitted | A per-node counter would admit |
| --- | --- | --- |
| all to app1 | 300 | ~300 |
| even across app1/2/3 | 300 | ~600 |
| skewed 70/20/10 | 300 | ~480 |

The harness prints that counterfactual from its own observed routing. Note the
first row: a per-node limiter looks correct when all traffic goes to one node,
which is why testing only that routing proves nothing.

## Concurrency: the advisory lock (M4)

The admit decision is a read-modify-write — count the window, compare, insert.
In M3 nothing serialised those steps, so two concurrent transactions could both
count `n-1`, both conclude there was room, and both insert.

M4 takes a **transaction-scoped, per-customer advisory lock immediately after
`BEGIN`**, before any state is read:

```sql
SELECT pg_advisory_xact_lock(hashtext($1))
```

- **Before the count**, not after. Acquiring it later would leave the race
  intact — both transactions would already have read the same count.
- **Transaction-scoped** (`pg_advisory_xact_lock`, not `pg_advisory_lock`), so
  it is released on `COMMIT` or `ROLLBACK`. A session-scoped lock would survive
  the transaction, ride along on the pooled connection, and block that customer
  forever.
- **Keyed on the customer**, so customers do not block each other. A hash
  collision costs unnecessary serialisation, never correctness.

Measured, same burst, same machine, same process:

| | worst admitted (limit 20) | rounds over-admitting |
| --- | --- | --- |
| without the lock | 31 | 30 of 30 |
| with the lock | 20 | 0 of 30 |

450 further bursts across 15 independent process runs produced zero
over-admission.

Each milestone is proved on its own rather than debugged tangled up with the
limiter logic that comes later.

## Configuration and overrides (M2)

`config/customers.json` is mounted read-only into all three nodes and loaded
once at startup. There is no dynamic reload: a config change means a restart.

One counting method applies to every customer. The only thing that varies per
customer is the configured limit, so there is no customer-specific code path
anywhere in the service. Two customers carry overrides with different limits
and different windows, which is the evidence for that claim.

### Override evaluation rules

`EvaluateLimit(customer, T)` is a pure function — no clock, no database, no
side effects. From M3, `T` is the authoritative timestamp read from Postgres
inside the request transaction, never the app node's own clock.

1. No override configured → **contracted limit**.
2. `expires_at <= T` → **contracted limit**. Checked *before* the window, so an
   expired exception can never apply regardless of time of day.
3. Window configured and `T` outside it → **contracted limit**.
4. Otherwise → **effective limit**, override active.

Windows are UTC, half-open `[start, end)`: a 02:00–04:00 window includes
02:00:00 and excludes 04:00:00. Only non-wrapping windows are supported;
a wrapping window (22:00–02:00) is rejected at startup rather than silently
evaluated wrong.

### The Northwind limit is deliberately unset

`northwind-demo` carries `effective_limit: 1200` marked `illustrative: true`
with `approved_by: PENDING_COMMERCIAL_APPROVAL`. That number is a placeholder
for the prototype. The production value needs commercial approval of the
contract-vs-enforced gap and a capacity test proving three nodes can serve it.
Engineering has not set it and should not. The service warns loudly about this
on every startup.

### Inspecting configuration

```bash
curl -s localhost:8081/debug/config
curl -s "localhost:8081/debug/config?customer=northwind-demo&at=2026-03-20T03:00:00Z"
```

The `at` parameter evaluates the override at any instant, so window transitions
and expiry are inspectable without waiting for 02:00 UTC. When `at` is omitted
this endpoint uses the node's wall clock, which is **not** the authoritative
clock for enforcement — the response labels which clock produced the answer.

## Topology

```
                    ┌─────────────┐
   :8080 ──────────▶│  nginx (lb) │  round-robin
                    └──────┬──────┘
              ┌────────────┼────────────┐
              ▼            ▼            ▼
          ┌───────┐    ┌───────┐    ┌───────┐
          │ app1  │    │ app2  │    │ app3  │   identical images,
          │ :8081 │    │ :8082 │    │ :8083 │   NODE_ID differs
          └───┬───┘    └───┬───┘    └───┬───┘
              └────────────┼────────────┘
                           ▼
                    ┌─────────────┐
                    │  postgres   │  :5432
                    └─────────────┘
```

Host ports 8081–8083 are published so the harness can address individual nodes
directly. That is required later for the "all traffic to one node vs.
distributed" test, which is what falsifies a per-node-counter design.

## Requirements

Docker with Compose v2 (`docker compose`, not `docker-compose`), `curl`, and
`bash`. Nothing else — no Go toolchain needed on the host.

## Run it

```bash
cd solution
make up        # builds the image, starts 5 containers, waits for health
make test      # unit tests: override evaluation + config validation (no DB)
make test-db   # full suite incl. limiter integration tests (needs `make up`)
make verify    # runs verify-m1, verify-m2, verify-m3 and verify-m5
make verify-m5 # multi-node correctness (needs the stack up)
make down      # tears down, including the Postgres volume
```

`make up` uses `--wait`, so it does not return until Postgres is accepting
connections and all three nodes report healthy. Expect roughly 30–60 seconds
on a cold build, a few seconds afterwards.

## Manual verification

If you would rather check by hand than trust the script:

**1. Every container is up and healthy**

```bash
docker compose ps
```

All five services should show `running`; `postgres`, `app1`, `app2` and `app3`
should show `(healthy)`.

**2. Each node is individually reachable and knows its own identity**

```bash
curl -s localhost:8081/api/v1/ping
curl -s localhost:8082/api/v1/ping
curl -s localhost:8083/api/v1/ping
```

Each returns `{"node_id":"app1"...}`, `app2`, `app3` respectively. If two nodes
report the same ID, the compose environment block is wrong.

**3. Each node can reach Postgres**

```bash
curl -s localhost:8081/healthz
```

Expect `"status":"ok"` and `"tcp_reachable":true`. See the caveat below on what
this check actually proves.

**4. The load balancer spreads traffic across all three nodes**

```bash
for i in $(seq 30); do
  curl -s -D - -o /dev/null localhost:8080/api/v1/ping | grep -i '^x-node-id'
done | sort | uniq -c
```

Expect all three node IDs present, roughly 10 each.

**5. The scripted version of all of the above**

```bash
./scripts/verify-m1.sh
```

Exits non-zero on any failure.

### Expected output

```
M1 topology verification
========================

[1/3] Direct node reachability and identity
  PASS  port 8081 -> app1
  PASS  port 8082 -> app2
  PASS  port 8083 -> app3

[2/3] Postgres reachability from each node
  PASS  app1 can reach postgres:5432
  PASS  app2 can reach postgres:5432
  PASS  app3 can reach postgres:5432

[3/3] Load-balancer distribution over 30 requests
  ....  responses received: 30/30
  ....  app1    11 requests
  ....  app2    10 requests
  ....  app3     9 requests
  PASS  all 3 nodes served traffic through the load balancer
  PASS  distribution is plausibly even (no node below 5)

M1 VERIFIED — topology is sound. Ready for M2.
```

Exact per-node counts vary by a request or two; that is round-robin plus
connection timing, not a fault.

## Endpoints

| Endpoint | Purpose |
| --- | --- |
| `GET /api/v1/ping` | The endpoint that becomes metered in M3. **Unmetered today.** |
| `GET /healthz` | Liveness plus TCP reachability to Postgres. Used by the container healthcheck. |
| `GET /debug/config` | Parsed config and resolved limits. Accepts `?customer=` and `?at=`. |
| `POST /admin/reset` | Truncates limiter state. Gated by `ALLOW_ADMIN_RESET`, off by default. |

Every response carries `X-Node-Id`.

## What M1 proves, and what it does not

**Proves:** compose wiring and startup ordering; three genuinely separate
processes; nginx distributing across all three; each node able to open a TCP
connection to Postgres; the load balancer refusing to silently retry a failed
request onto a second node.

**Does not prove:**

- **Window-boundary behaviour.** No test yet fires bursts either side of a
  window edge. That is the assertion distinguishing a sliding window from a
  fixed one, and it needs the boundary synchronisation planned for M8.
- **Lock-wait behaviour under sustained load.** No `lock_timeout` is set, so a
  pathologically slow transaction would queue its customer rather than fail
  fast. Not exercised.
- **Postgres credentials, database existence, or schema.** `/healthz` dials the
  port and hangs up. It deliberately does not authenticate. The first real
  query lands in M3, and that is when credentials get verified. Calling this
  check "database healthy" would overstate it.
- **Behaviour under concurrency.** The verification script is closed-loop, one
  request at a time. The open-loop harness arrives in M7; M1 has no
  concurrency-sensitive behaviour worth testing.
- **Even distribution as a guarantee.** The distribution check is a sanity
  signal with a generous floor, not an invariant. Later milestones deliberately
  test *uneven* distribution, because the limiter must be correct regardless of
  how traffic lands.

## Notes for later milestones

- `proxy_next_upstream off` is set in `nginx.conf` on purpose. By default nginx
  retries a failed request against the next upstream, which would let one
  client request consume quota on two nodes once the limiter exists. It is off
  now so the decision is recorded before it can cause a subtle miscount.
- nginx applies passive health checking by default: after a connection failure
  it drops that upstream from rotation for `fail_timeout` (10s). A harness test
  that kills a node will therefore see traffic redistribute rather than fail.
  That is realistic behaviour, but it needs accounting for when interpreting
  per-node counts in node-failure scenarios.
- The `decisions` table grows unbounded. Retention is out of scope for the
  prototype; only `request_log` is pruned, inline, as part of counting.
- Configuration uses JSON rather than YAML. YAML would need an external Go
  module, which means a network fetch during `docker build` and a dependency
  in an otherwise stdlib-only service. The cost is that JSON has no comments,
  so the explanatory text lives in an `_about` array at the top of the file.
