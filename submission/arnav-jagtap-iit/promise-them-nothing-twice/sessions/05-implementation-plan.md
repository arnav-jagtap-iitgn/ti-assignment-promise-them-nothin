# My Prompt: 

```
We have now completed the problem framing, architecture decision, critical review, and verification strategy.
Our current design is:

* 3 stateless application nodes
* PostgreSQL as the shared coordination store
* Sliding window log
* Per-customer transaction-scoped PostgreSQL advisory lock
* PostgreSQL/database time as the authoritative clock
* Config-driven, time-bounded customer overrides
* Rejected requests do not consume quota
* Fail-closed behavior for unavailable shared state
* Separate open-loop HTTP load harness
* Docker Compose for PostgreSQL + 3 app nodes + load balancer

Before writing implementation code, produce a concrete implementation plan for a small, reviewable repository.
Break the work into small sequential milestones that can each be implemented and tested independently.
The plan should cover:

1. Repository and directory structure.
2. Technology/language/framework choice, with justification for this assignment.
3. Docker Compose topology for:
   * PostgreSQL
   * three application nodes
   * load balancer
4. PostgreSQL schema for:
   * customer configuration
   * admitted request timestamps
   * decision/audit records
5. Exact transaction flow for one incoming request.
6. Advisory-lock key strategy and how customer isolation is maintained.
7. Sliding-window cleanup and counting semantics.
8. Retry-After calculation.
9. Time-bounded override evaluation and expiry behavior.
10. HTTP API and response format.
11. Configuration for at least:
   * two normal fake customers
   * one Northwind stand-in
12. How node identity is exposed for harness diagnostics.
13. Harness architecture and how it will interact with the three nodes/LB.
14. The order in which the code should be implemented.
15. The smallest useful test to write after each milestone.
16. What should intentionally remain out of scope.

Keep the implementation intentionally narrow. Do not add unnecessary production features.
Most importantly, identify any remaining design ambiguities before coding and resolve them explicitly rather than silently inventing behavior.
Do not write the implementation yet. I want the plan first.
```

# Claude Output: 
## Implementation plan

## 0. Ambiguities to resolve first

These are the places where I'd otherwise silently invent behavior. Taking them in order, with proposed resolutions you should accept or override before any code is written.

**A. Does the audit record log rejections, or only admissions?**
Two different tables are implied by our design: admitted timestamps (the counting state) and decision records (the audit trail). If the audit table logs every decision including rejections, then at 5× flood you write 5 rows per admitted request, and the audit table becomes the hot path rather than the counter. **Proposed:** log every decision, because Priya's requirement is to explain how we counted, and "we rejected you at 14:03:22 because 300 timestamps were in your trailing window" is the sentence that satisfies an enterprise reviewer. Accept the write cost at prototype scale, and note in DECISIONS.md that production would sample or batch rejection records.

**B. What is the window unit — 60 seconds fixed, or configurable per customer?**
Tiers are stated in RPM, which implies 60s universally. But the boundary tests need short windows. **Proposed:** window duration is a service-level config value, not per-customer. Default 60s; boundary scenarios run the same binary with `WINDOW_SECONDS=3`. Per-customer windows are unnecessary complexity.

**C. Is `X-Customer-Id` validated against config, or trusted blindly?**
The wiki says it's trusted from the gateway. **Proposed:** trust it for authentication, but require the customer to exist in config. Unknown customer → `403`, not a default limit. A default limit for unknown IDs is an unmetered hole, and it's the kind of thing that looks fine until someone typos a header in production.

**D. Where does override evaluation happen — SQL or application code?**
The active-window check ("is now between 02:00 and 04:00 UTC?") is awkward in SQL and easy in code, but the clock must be database time. **Proposed:** the transaction's first statement fetches `now()` from the database along with the customer's config row, in one query. Application code then evaluates the override against *that* timestamp. Database time stays authoritative; the logic stays readable. This is a real design decision and belongs in DECISIONS.md.

**E. Does the override active-window wrap midnight?**
Northwind's real window is 02:00–04:00, which doesn't wrap. But a naive `start <= now <= end` comparison silently breaks for any window that does. **Proposed:** support non-wrapping windows only, and reject wrapping config at startup with a clear error rather than accepting it and behaving incorrectly. Explicit refusal beats silent wrongness.

**F. Timezone of the active window.**
**Proposed:** UTC only. Store as `TIME` values, compare against `now() AT TIME ZONE 'UTC'`. State it in the README.

**G. What does `Retry-After` say when the limit is zero, or when the window is longer than the header's useful range?**
Edge case, but a zero-limit customer has no oldest timestamp to derive from. **Proposed:** if limit is 0, return the full window duration. Guard it explicitly.

**H. Do we count the request being evaluated before or after comparison?**
This is the off-by-one that tests 1 and 2 exist to catch. **Proposed, stated unambiguously:** count existing timestamps in the trailing window; admit if `count < effective_limit`; then insert. So the L-th request sees a count of L−1 and is admitted. Write this sentence into the code as a comment and into the README as the counting rule.

**I. Advisory lock scope — session or transaction?**
`pg_advisory_lock` persists until explicitly released or the session ends; `pg_advisory_xact_lock` releases on commit or rollback. With connection pooling, a session-scoped lock that isn't released poisons the pooled connection permanently. **Proposed:** transaction-scoped, always. This was already in our architecture but it's worth calling out as a decision with a failure mode rather than a detail.

**J. Does the harness reset state between scenarios, and how?**
**Proposed:** an explicit admin endpoint (`POST /admin/reset`) that truncates the timestamp and decision tables, guarded by an env flag that's off by default. The harness calls it between scenarios and asserts it succeeded. Cleaner than the harness holding database credentials, and it keeps the harness pure-HTTP.

**K. Fail-closed — what status code?**
**Proposed:** `503` with `Retry-After`, not `429`. A 429 says "you exceeded your quota," which would be a lie. This distinction is exactly the point we made to Marcus: the failure is attributed to platform availability, not to a quota decision.

---

## 1. Technology choice

**Go, standard library `net/http`, `pgx` for Postgres, `golang-migrate` or plain SQL init scripts.**

Justification tied to this assignment:

- **Concurrency is the thing under test.** Test 3 requires many genuinely simultaneous in-flight requests on both sides. Go gives you that in the service and the harness without an async framework or a thread-pool discussion.
- **Static binary, trivial container.** Multi-stage build, ~15MB image, three identical containers. Directly serves the 15-minute reviewer budget.
- **The harness and service share a language.** One toolchain, one `go build`, no Python-plus-Node split.
- **Minimal framework surface.** The rubric explicitly doesn't grade framework fashion, and `net/http` means a reviewer reads the limiter logic without first learning your framework.

Reasonable alternatives and why not: Python is faster to write but the open-loop harness needs real concurrency and you'd be reaching for asyncio anyway; Node is fine for the harness but weaker for the service; Rust is more setup time for no assignment-relevant benefit.

Nginx as the load balancer — a 15-line config, round-robin across three upstreams.

---

## 2. Repository structure

```
solution/
├── README.md
├── docker-compose.yml
├── Makefile                    # make up, make demo, make down
├── nginx.conf
├── config/
│   └── customers.yaml
├── db/
│   └── 001_schema.sql
├── service/
│   ├── main.go
│   ├── handler.go              # HTTP layer, headers, status codes
│   ├── limiter.go              # the transaction — the file that matters
│   ├── config.go               # load, validate, override evaluation
│   └── limiter_test.go
└── harness/
    ├── main.go
    ├── scenarios.go            # declarative definitions
    ├── generator.go            # open-loop traffic
    ├── analyzer.go             # rolling-window, assertions
    └── report.go               # stdout table + JSON
```

Roughly a dozen files. A reviewer should be able to find `limiter.go` and read the whole enforcement path in one sitting — that's the design goal for the layout.

---

## 3. Docker Compose topology

Five services:

- `postgres` — official image, healthcheck on `pg_isready`, schema applied via `/docker-entrypoint-initdb.d`.
- `app1`, `app2`, `app3` — identical image, `NODE_ID` differing, `depends_on: postgres` with `condition: service_healthy`. Each exposed on a distinct host port (8081/8082/8083) so the harness can target nodes directly for tests 4 and 5.
- `lb` — nginx on 8080, round-robin over the three.

Config file mounted read-only into all three app containers, so all nodes see identical config by construction. Connection pool sized modestly (10–20 per node) — large enough not to be the bottleneck, small enough that pool exhaustion under the isolation test is observable rather than hidden.

---

## 4. Schema

Three tables. Keep them boring.

**`customers`** — id, name, contracted_limit, override fields (effective_limit, window_start_utc, window_end_utc, expires_at, reason, approved_by). Seeded from the config file at startup, or loaded directly from YAML with the table used only for reference. **Decide this:** I'd load config from YAML into memory at startup and *not* put it in Postgres. Reading config from the database on every request adds a query to the hot path for data that changes rarely, and the assignment scopes dynamic config UI out. State the tradeoff: config changes require a restart, which is acceptable for a prototype and noted as such.

**`request_log`** — the counting state. `(customer_id, admitted_at timestamptz, id bigserial)`. Index on `(customer_id, admitted_at)` — this is the index every count and cleanup depends on, so it's not optional. Only admitted requests appear here. That's not just an optimization; it's the mechanism behind invariant 8.

**`decisions`** — the audit trail. `(id, customer_id, decided_at, admitted bool, contracted_limit, effective_limit, override_active bool, override_reason, window_count, node_id)`. Both limit values on every row is what makes the compliance paragraph true.

Retention: inline delete of expired timestamps happens per request (it's part of the counting step anyway). `decisions` grows unbounded in the prototype — say so, don't build a sweeper.

---

## 5. Transaction flow for one request

Single transaction, in this order:

1. `BEGIN`
2. `SELECT pg_advisory_xact_lock(hashtext($customer_id))` — serialize this customer. Blocks only requests for the same customer.
3. `SELECT now()` — the authoritative timestamp, call it `T`. Everything downstream uses `T`, never Go's clock.
4. Evaluate override in application code against `T` and in-memory config → produces `effective_limit` and `override_active`.
5. `DELETE FROM request_log WHERE customer_id = $1 AND admitted_at < T - window` — cleanup and counting are the same operation's setup.
6. `SELECT count(*), min(admitted_at) FROM request_log WHERE customer_id = $1` — count what remains, and grab the oldest for `Retry-After`. One query, both values.
7. If `count < effective_limit`: `INSERT INTO request_log`. Otherwise skip.
8. `INSERT INTO decisions` — always, admitted or not.
9. `COMMIT`

The lock is acquired before any read, which is the entire point — steps 5 through 7 are a read-modify-write that would race without it. If the lock came after the count, you'd have a check-then-act bug that passes every sequential test and fails test 3.

Any error at any step → rollback, return `503`. Fail-closed, as decided.

---

## 6. Advisory lock strategy

`pg_advisory_xact_lock(hashtext(customer_id))`, transaction-scoped, released automatically on commit or rollback.

Isolation properties to state explicitly:

- Different customers hash to different keys, so they don't block each other. Customer A's flood cannot serialize customer B. This is the mechanism behind the isolation invariant.
- Hash collisions cause unnecessary serialization between unrelated customers — a performance effect, never a correctness one. Worth one line in DECISIONS.md so a reviewer knows you considered it.
- Transaction scope is load-bearing. Session-scoped locks with a connection pool would leak and eventually deadlock the service. Call this out.
- Lock wait is bounded by `lock_timeout`; on timeout, fail-closed with 503 rather than proceeding unlocked.

---

## 7. Counting semantics — the exact rule

To be stated identically in code comments, README, and DECISIONS.md:

> For each customer we retain the timestamp of every **admitted** request. On each request, at database time `T`, we delete timestamps older than `T − W`, count the remainder as `N`, and admit if `N < effective_limit`. Admitted requests insert a timestamp; rejected requests do not. The guarantee: for any customer, at any instant, admitted requests in the preceding `W` seconds never exceed the effective limit — for every trailing interval, not only clock-aligned ones.

The `<` versus `≤` in that sentence is the whole off-by-one question. Fix it here, once.

---

## 8. Retry-After

On rejection, we already have `min(admitted_at)` from step 6. The oldest timestamp expires at `min + W`, which is when a slot frees.

`Retry-After = ceil((min + W - T).seconds)`, floor of 1 second (the header is integer seconds; 0 would invite an immediate retry that fails).

If `effective_limit == 0` or there's no oldest row, return `W`.

Note the limitation honestly: this tells the client when *one* slot frees, not when their whole backlog clears. Under Northwind's retry behavior, many clients waking at the same moment will contend for that single slot. That's a known property of the approach, worth a line rather than a pretense of precision.

---

## 9. Override evaluation

Pure function of `(customer_config, T)`:

1. No override configured → `effective = contracted`.
2. `expires_at <= T` → `effective = contracted`, override inactive. **The expiry check comes first**, before the window check, so an expired override can never apply regardless of time of day.
3. Active window configured and `T`'s UTC time-of-day outside `[start, end)` → `effective = contracted`.
4. Otherwise → `effective = override.effective_limit`, `override_active = true`.

Startup validation: reject wrapping windows, reject `effective_limit < contracted_limit` (probably a config error), warn loudly if `approved_by` is unset. That last one is deliberate — the config we ship has `approved_by: PENDING_COMMERCIAL_APPROVAL`, and a startup warning makes the outstanding human decision visible every time the service boots.

---

## 10. HTTP API

- `GET /api/v1/ping` — the metered endpoint. `200` with a trivial body when admitted.
- `429` when rate-limited, with `Retry-After`.
- `403` for unknown customer.
- `503` with `Retry-After` on store failure or lock timeout.
- `GET /healthz` — liveness, unmetered.
- `GET /debug/window` — returns `now()` and the current window edge from database time. This is what the harness uses to synchronize boundary tests (test 7). Unmetered, and worth explaining in the README as a test affordance rather than leaving a reviewer to wonder.
- `POST /admin/reset` — truncates counting tables, gated behind `ALLOW_ADMIN_RESET=true`, off by default.

Diagnostic headers on every metered response: `X-Node-Id`, `X-RateLimit-Limit` (effective), `X-RateLimit-Remaining`, `X-RateLimit-Contracted`, `X-Override-Active`. The harness reads `X-Node-Id` for per-node attribution, but **tallies admissions from status codes it observed, not from these headers** — the independence property we established.

---

## 11. Customer configuration

Four entries in `customers.yaml`:

- `acme-corp` — Growth tier, 300 RPM, no override. Normal customer.
- `globex` — Growth tier, 300 RPM, no override. Second normal customer, for the isolation test and the same-tier-same-treatment assertion.
- `northwind-demo` — contracted 300, override to a **clearly-labelled illustrative** effective limit, active window, `expires_at` set, `reason` describing the commercial exception, `approved_by: PENDING_COMMERCIAL_APPROVAL`. Comment in the file stating the real value requires commercial approval and capacity validation.
- `initech` — a second customer *with* an override. This exists solely to demonstrate the override is a config feature, not a Northwind branch. Cheap, and it's the evidence for Priya's "no `if (customerId === ...)`" requirement.

Boundary scenarios override limits and window via environment rather than editing this file, so demo runs stay fast.

---

## 12. Node identity

`NODE_ID` env var per container (`app1`/`app2`/`app3`), returned in `X-Node-Id` and written to every decision record. That gives you per-node attribution in the harness output and lets you verify distribution skew from the audit table independently.

---

## 13. Harness interaction model

Pure HTTP client, separate binary, no database access. Targets either the LB (`:8080`) or individual nodes (`:8081-3`) per scenario. Between scenarios: calls `/admin/reset`, asserts success, waits for a clean window.

Open-loop generation: pre-establish connections, release goroutines from a barrier, record dispatch and receipt timestamps per request. Report achieved concurrency so a reviewer can tell whether test 3 actually exercised the race.

Analyzer computes rolling-window maxima from recorded receipt times and evaluates assertions offline, separately from generation — so a failed run can be re-analyzed without re-running.

---

## 14. Milestone sequence

Each milestone is independently runnable and testable.

**M1 — Compose skeleton.** Postgres with schema, three trivial Go services returning `X-Node-Id`, nginx round-robin. *Smallest test:* `curl` the LB 9 times, observe three distinct node IDs. Proves topology before any logic exists.

**M2 — Config loading and validation.** YAML → memory, startup validation, `/debug/config` echoing parsed config. *Smallest test:* a unit test on the override evaluation function — expired override with an active window returns the contracted limit. Pure function, no database, fast.

**M3 — Single-node limiter, no lock.** Full transaction flow minus the advisory lock. *Smallest test:* tests 1 and 2 sequentially against one node. This deliberately still has the race — proving it in M4 is more convincing than never having had it.

**M4 — Add the advisory lock.** One line, enormous consequence. *Smallest test:* concurrent burst against a single node, 2L requests, assert exactly L admitted. Run M3's code and M4's code against the same test to show the difference. That contrast is a strong artifact for the session export.

**M5 — Multi-node correctness.** Same code, three nodes, via the LB. *Smallest test:* 2L burst through the LB, assert ≤ L admitted, all three node IDs present in results.

**M6 — Retry-After and rejection semantics.** *Smallest test:* test 9 (honor the header, retry succeeds) and test 8 (flood then verify full budget available).

**M7 — Harness proper.** Scenarios, open-loop generator, analyzer, report. *Smallest test:* the harness reproduces M4 and M5's results with PASS/FAIL output.

**M8 — Boundary synchronization and test 7.** `/debug/window`, short-window config, edge-aligned bursts. *Smallest test:* the fixed-window falsifier — assert ~L not ~2L across the boundary.

**M9 — Override scenarios.** Tests 10, 11, 12. *Smallest test:* test 11 first (expiry), since it's deterministic and needs no timing.

**M10 — README, DECISIONS.md, `make demo`.** *Smallest test:* fresh clone, `make demo`, timed. If it exceeds 15 minutes, that's a bug in this milestone.

If time runs short, M8 and M9 are the ones to compress — but M8's test 7 is the one that proves your algorithm choice was real, so cut M9's test 12 before M8.

---

## 15. Out of scope — state deliberately

Dynamic config reload. Redis implementation (documented, not built). Local-fallback degraded mode. Postgres HA or failover handling. `decisions` table retention. Metrics/Prometheus. Structured logging beyond basic. Auth beyond the trusted header. Multiple endpoints. Billing integration. Dashboard. Per-customer window durations. Wrapping override windows. Anything resembling a plugin architecture for algorithms — one algorithm, chosen and defended.

The storage interface should stay to a single narrow method. It exists because the wiki says Redis may not be available, and that's the only justification; broaden it and the claim stops being honest.

---

Two things I'd flag before you start. First, the M3→M4 sequence is worth doing deliberately rather than skipping straight to the locked version — demonstrating the race and then closing it is exactly the "critical review" signal the rubric describes, and it's cheap. Second, ambiguity D (where override evaluation happens) is the one I'd most want your explicit sign-off on, because it's the only place where logic leaves SQL, and a reviewer could reasonably ask why.