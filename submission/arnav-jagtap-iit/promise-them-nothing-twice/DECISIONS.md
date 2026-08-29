# Decisions

## Conflict resolution

The CTO requires hard enforcement: a customer must never exceed its effective quota, with `429` and `Retry-After`, no bypasses in code paths that production traffic hits. The Head of Customer Support requires that Northwind never sees a `429` during its 02:00–04:00 UTC batch.

These cannot both hold literally. Northwind is contracted at 300 RPM and sends a sustained 800–1200 RPM for 90–120 minutes. No implementation fits 1200 requests into a 300-request budget. Either requests are refused or the enforced limit is raised — the only real question is whether that change is recorded honestly or hidden.

Both memos already describe the same mechanism. The CTO wrote that a commercial exception "goes through config and audit"; Support wrote that a temporary exception mechanism is acceptable. Neither has the authority to set the number, and the assignment states neither outranks the other.

**Decision:** one common rate-limiting code path for every customer, with a configuration-driven, auditable, time-bounded **effective limit** that may differ from the **contracted limit**. Both values are written to the audit record on every decision. No `if (customerId === ...)` branch exists anywhere.

**Rejected:** a hardcoded Northwind bypass (violates fairness and auditability, and destroys the compliance answer); enforcing 300 literally (accepts a 60%-of-ARR risk that engineering cannot accept unilaterally); queueing instead of rejecting (a 4× overload sustained for two hours produces an unbounded backlog).

**On the number:** `northwind-demo` ships with `effective_limit: 1200`, `illustrative: true`, `approved_by: PENDING_COMMERCIAL_APPROVAL`. The service warns loudly at every startup. This is a placeholder for the prototype. Engineering did not set Northwind's production limit and should not: that requires commercial approval of the contracted-versus-enforced gap and a capacity test that has not been run. A second customer, `initech`, carries a different override with a different window, which is the evidence that this is configuration rather than a special case.

## Technical design

**Sliding window log over PostgreSQL.** For each customer we retain the timestamp of every *admitted* request. At database time `T` we discard timestamps older than `T − W`, count the remainder as `N`, and admit iff `N < effective_limit`. The usual objection to a log — memory — does not bind at ~20 rps: Northwind's peak is roughly 1200 rows per customer. Exactness is effectively free here, and it is the only algorithm whose guarantee matches the word "never".

**Database `now()` is the authoritative clock**, read inside the transaction. App-node clocks never enter a decision, so three nodes cannot disagree about what time it is.

**Atomicity** comes from `pg_advisory_xact_lock(hashtext($customer))`, executed immediately after `BEGIN` and before any state is read. The admit decision is a read-modify-write; holding the lock across the count *and* the insert is what makes it atomic. Acquiring it after the count would leave the race intact. Transaction scope matters: a session-scoped lock would survive on a pooled connection and block that customer permanently. Different customers hash to different keys, so isolation is preserved; a collision costs unnecessary serialisation, never correctness.

**Rejected requests are never written to `request_log`**, so a 429 costs nothing and a retry storm cannot feed itself — critical for a client that retries aggressively. **`Retry-After`** is derived from when the oldest retained admission leaves the window, i.e. when a slot actually frees.

**Why PostgreSQL, not Redis.** The wiki says Redis may or may not be available and that ops will not provision infrastructure for a prototype. Postgres is already a hard dependency, so it adds no new outage mode and collapses the fail-open/fail-closed dilemma: if it is down, the platform is down. It also lets the audit record commit in the same transaction as the counter, so no admitted request can exist without its audit row. The limiter sits behind a narrow storage interface; a Redis implementation is documented, not built.

**Tradeoffs accepted:** per-customer serialisation caps single-customer throughput (fine at this scale, a real ceiling higher up); Postgres is a single point of failure and HA is out of scope; the `decisions` table grows unbounded (only `request_log` is pruned, inline); `lib/pq` was chosen over `pgx` because it has zero transitive dependencies and keeps the Docker build simple, at the cost of using a driver in maintenance mode.

## Verification

**Core invariant: at no instant may a customer have more than L admissions in the preceding W seconds.** Assertions are on the rolling peak, never a lifetime total — over a run longer than W a correct limiter admits more than L in total.

M1 proved the three-node topology; M2 the config validation and override evaluation (41 unit assertions). M3 shipped the limiter *without* the lock and reproduced the check-then-act race on every run. M4 added the lock: the same burst, in the same process, over-admitted in 30 of 30 rounds unlocked (worst 31/20) and 0 of 30 locked; **450 concurrent bursts produced zero over-admission**. M5 proved aggregate correctness across three nodes — peak 300 under single-node, even, and 70/20/10 skewed routing, where a per-node counter would have admitted ~600 and ~480; a customer flooding at 4–6× cost another customer zero 429s; losing a node mid-run caused redistribution, not over-admission. M6 added the boundary test: **300 admitted before a clock-aligned boundary, 0 after**, while a fixed-window limiter would have admitted ~600. `Retry-After` advertised 9s against a computed 8.7s and a compliant client succeeded; flooding at 5× still admitted exactly 300. The override resolved to 300 / 1200 / 300 / 300 before, during, after, and past expiry. With Postgres stopped: **30 × 503, 0 × 429, 0 admitted**, recovering without an app restart.

**Not proven:** production capacity at ~1200 RPM — the largest unvalidated assumption; sustained 90–120 minute batch behaviour; real network partitions; PostgreSQL HA and failover; field clock skew; commercial approval of Northwind's effective limit. This is not production-ready.

## If I had four more hours

1. **Capacity at Northwind's peak.** Nothing else matters if three nodes cannot serve ~1200 RPM — the customer gets 503s instead of 429s and the override is pointless.
2. **A sustained 90–120 minute run**, watching `request_log` growth, index behaviour, and lock-wait latency over the real batch duration.
3. **PostgreSQL failover and a real partition**, plus the local-fallback degraded mode: each node falls back to a local sliding window at L/N, bounding aggregate admission at L so it degrades toward under-limiting.
4. **Audit retention and `lock_timeout`**, so a slow transaction fails fast rather than queueing its customer.
5. **Realistic retry modelling** to decompose how much of the observed 800–1200 RPM is genuine load versus self-inflicted amplification — that number may change what limit Northwind actually needs.
