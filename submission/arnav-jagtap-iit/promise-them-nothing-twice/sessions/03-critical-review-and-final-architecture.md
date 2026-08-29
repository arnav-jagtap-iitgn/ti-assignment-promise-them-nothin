# My Prompt: 
```
Before we commit to implementation, I want to critically review your recommendation rather than accept it automatically.
Please challenge the proposed design: Redis + atomic Lua + sliding window log.
Focus on these questions:

1. The platform context says Redis may or may not be available and we should not assume new infrastructure will be provisioned for a prototype. Is Redis therefore a defensible dependency for this assignment? Compare this honestly against using Postgres, which already exists.
2. You recommend fail-closed when Redis is unavailable. How does that interact with the Support Lead's requirement that Northwind should not see rate-limiting 429s during the batch window?
3. Our CTO prefers under-limiting rather than over-limiting. Therefore, should the core correctness invariant be "exactly L requests are admitted" or "never more than L requests are admitted"? Explain how the harness should distinguish a correctness failure from acceptable conservative rejection.
4. For the Northwind override, what should the prototype demonstrate without inventing an unjustified production limit? Should we use a configurable example effective limit and clearly state that the real value requires commercial approval and capacity validation?
5. Based on this review, either defend the Redis recommendation or change the recommendation. I want an explicit final architecture decision with the assumptions and limitations clearly stated.

Do not write implementation code yet.
```

# Claude Output: 

## 1. Is Redis defensible here?

Reviewing my own reasoning: my strongest stated argument for Redis was reviewer setup time, and that argument does not survive scrutiny. Both stores are one container in a compose file. A Postgres schema can be applied by an init script or on service startup. The realistic difference is a minute or two, not the five I implied. I overweighted it.

Once that falls away, the comparison looks different:

| | Redis | Postgres |
|---|---|---|
| Stated availability | "may or may not be available" | already a hard platform dependency |
| Failure adds a new outage mode | Yes — a store the platform doesn't currently require | No — if it's down, billing and config are down too |
| Counter durability | In-memory; restart silently grants everyone a fresh budget | Durable; restart preserves state |
| Audit consistency | Decision log is written separately from the counter update, so they can diverge | Counter update and decision record commit in the same transaction |
| Atomicity mechanism | Lua, single-threaded, one round trip | Per-customer advisory lock in one transaction, or a single guarded statement |

The durability row matters more than I gave it credit for. A Redis restart mid-window is an **over-admission path**, and over-admission is precisely the error direction Priya ruled out. It is also exactly the failure mode of the deprecated limiter described in the wiki. Building a limiter whose counters vanish on restart, in a company that already decommissioned a limiter for over-admitting, is a bad look you'd have to explain.

The audit row matters too. Priya's requirement 4 is "explain to an enterprise prospect exactly how we counted their requests." A decision log that commits atomically with the count it describes supports a much stronger claim than one written on a best-effort basis alongside an ephemeral counter. You can say: *there is no admitted request without a corresponding audit record, by construction.*

And the wiki line about Redis reads like a planted constraint. The assignment says ambiguity in the memos is the assignment; the platform context goes out of its way to say Redis may not exist and that ops won't provision infrastructure for a prototype. Reaching for Redis anyway is the default move, and defaults are what this rubric is testing.

The honest case for Redis, which I still think is real: the atomicity story needs no discussion of isolation levels, and it's the idiomatic answer a reviewer will recognize instantly. But Postgres advisory locks are nearly as easy to explain, and "we used the datastore we already had" is a stronger sentence than "we added a cache dependency the wiki told us not to assume."

**I'm revising my recommendation to Postgres.**

## 2. Fail-closed versus Marcus

Switching stores partly dissolves this question, which is itself an argument for switching.

With Redis: Redis dies at 02:30, the app is otherwise healthy, and you must choose between fail-open (over-admit, violating Priya, repeating the decommissioned limiter's failure) and fail-closed (Northwind sees 429s, violating Marcus). A live dilemma created by a dependency you chose to add.

With Postgres: if Postgres is unreachable, the platform can't serve authenticated, metered traffic at all. Northwind sees 5xx, not 429. The rate limiter is no longer the component making a policy decision during the outage.

Two caveats I don't want to paper over. First, this is not a complete dissolution — an app node could plausibly serve a cached-config request path with Postgres down, so the fail-open/fail-closed question narrows rather than disappears. Second, "fewer 429s because you get 503s instead" is not a customer-facing win. It is an honest *architectural* win: the failure is attributed to platform availability rather than to a quota decision, which puts it where it belongs.

The substantive answer to Marcus stands regardless of store: **no rate limiter design can guarantee zero errors against infrastructure failure.** The commitment engineering can make is "no 429 caused by rate limiting under normal operation, conditional on capacity." Anything stronger is a promise about availability, which is an SLA and redundancy problem, not a limiter problem. Carving Northwind out at the failure layer — letting them through when the store is down — would reintroduce exactly the hidden bypass we rejected in stage one, at the worst possible moment for correctness.

The principled degraded mode remains the local-fallback design: each node falls back to a local sliding window at L/N, bounding aggregate admission at L and degrading toward under-limiting. That respects Priya's error direction while preserving partial availability. It belongs in "what I'd build with another four hours," not in the slice.

## 3. The core invariant

**Safety invariant: never more than L.** "Exactly L" is not a correctness property. Under concurrent arrivals across three nodes, an implementation that biases toward under-limiting will admit at most L, and admitting L−2 is not a bug. Priya explicitly accepts that direction.

But the safety invariant alone is **vacuously satisfiable** — a limiter that rejects everything passes it. So it must be paired:

- **Safety (hard failure):** admitted count in any trailing 60s window exceeds L. This is a correctness bug. Full stop.
- **Liveness (separate assertion):** given offered load ≥ 2L, admitted count must be ≥ some threshold of L. This catches the trivially-conservative implementation and any accidental over-rejection.
- **Utilization (reported, not asserted):** admitted / L, with the shortfall quantified.

Reporting these as three distinct lines is what lets a reviewer see at a glance that you understood the asymmetry rather than just picking a number.

On distinguishing legitimate conservatism from a bug, the useful move is to make specific under-admission *causes* individually testable, so an unexplained shortfall is a signal rather than a shrug:

- **Rejected requests must not consume budget.** If a 429'd request writes a timestamp, under-admission compounds and the customer is silently penalized for retrying. Testable directly: flood at 5×L, then verify that a customer who backs off to exactly L still receives L admissions.
- **No double-counting** on retry, redirect, or middleware re-entry.
- **Distribution independence.** If utilization drops when traffic is skewed toward one node, that's static division leaking in, not conservatism.
- **Window arithmetic.** A consistent shortfall of exactly one request across every run is an off-by-one in the `<` versus `≤` comparison, not timing noise.

A useful heuristic for the harness output: shortfall that varies run to run is timing; shortfall that is constant is a bug.

On Priya's "exactly their budget" phrasing — she wrote that in a success criterion, and it's in mild tension with her own stated error preference. Address it in one line in DECISIONS.md: under contention the guarantee is *at most* L, we measure how close to L we get, and here is the measured utilization.

## 4. What the override should demonstrate

Do not invent a production number. Nothing in the memos authorizes engineering to set Northwind's effective limit, and picking 1500 RPM because it clears their observed peak would be exactly the unilateral commercial decision we said engineering shouldn't make.

**Demonstrate the mechanism, at demo scale, with the real value explicitly withheld.**

Concretely, the prototype should show:

- A **scaled-down configuration** — say a 100 RPM tier with a 400 RPM override — so the reviewer can run boundary tests in seconds rather than minutes. State plainly that these are illustrative values chosen for demo runtime, and that the ratio, not the magnitude, is what's being demonstrated.
- Config fields that make the pending decision visible rather than hidden: `contracted_limit`, `effective_limit`, `active_window`, `expires_at`, `reason`, `approved_by`. In the shipped config, `approved_by` should read something like `PENDING_COMMERCIAL_APPROVAL` and `effective_limit` should carry a comment marking it as illustrative. A reviewer opening that file should immediately see that a human decision is outstanding.
- **Expiry enforced by code**, not by calendar. A config entry with a past `expires_at` falls back to the contracted limit, and there's a test for it. This is the single most valuable property in the whole override design, because the realistic failure mode is that the temporary exception quietly becomes permanent.
- **Window boundary transitions** observed in both directions — override applies inside, contracted limit applies outside.
- **No customer-specific code branch**, demonstrable by the fact that a second customer with an override in config behaves identically.
- **Both limits on every decision record**, differing only when an override is live.

Then state the derivation you *would* use, without asserting the output as a decision: effective limit = observed peak, plus headroom sized to absorb the under-limiting bias, minus whatever the retry-amplification analysis says is self-inflicted load — all gated on a capacity test proving three nodes can actually serve it. Showing the derivation and naming the two open inputs (commercial approval, capacity validation) is a stronger artifact than a confident number.

## 5. Final architecture decision

**Postgres-backed sliding window log, per-customer serialization via transaction-scoped advisory lock, decision record committed in the same transaction, behind a thin storage interface with Redis documented as an alternative implementation.**

**Mechanism.** Per request: acquire a transaction-scoped advisory lock keyed on a hash of the customer ID; delete timestamps older than the window for that customer; count what remains; if below the effective limit, insert the new timestamp and the decision record; commit. Serialization is per-customer, so customers do not block each other, which is the isolation property stated as a hard requirement. Timestamps come from the database's clock, so node clock skew cannot affect counting.

**What changed from my previous recommendation and why.** Setup-time advantage for Redis was smaller than I claimed. Counter durability turns out to matter because a Redis restart is an over-admission path in the same class as the failure that got the previous limiter decommissioned. Transactional audit consistency materially strengthens the compliance answer. And the wiki's Redis caveat is a stated constraint that a default-reaching answer would walk straight past.

**Assumptions, stated so they can be falsified:**

- Postgres is reachable from all app nodes and writes go to the primary, not a replica.
- ~20 writes/second aggregate is negligible for Postgres. It is, by roughly three orders of magnitude, but the design would need revisiting at 10k+ rps.
- Advisory lock hold time stays sub-millisecond. If it doesn't, connection pool exhaustion becomes the bottleneck and the failure looks like latency rather than incorrectness — worth watching in the harness.
- Per-customer serialization is acceptable. It caps single-customer throughput at whatever one lock-holder sequence sustains. Fine at this scale; a real ceiling at higher ones.
- Hash collisions in advisory lock keys cause unnecessary serialization between unrelated customers, never incorrectness.

**Limitations to state in DECISIONS.md rather than let a reviewer find:**

- Row per admitted request needs a retention sweep. Bounded deletion happens inline; a periodic sweep handles abandoned customers. Not free, and not built in the slice beyond the inline delete.
- Postgres is a single point of failure for the limiter. HA is out of scope; fail-closed is the default and Marcus's absolute guarantee is not satisfiable against it.
- The local-fallback degraded mode is designed and documented but not implemented.
- The Redis implementation of the interface is documented, not built. If I build it, it's to prove the seam is real, not because the slice needs it — and I'd rather spend that time on harness assertions.
- The interface exists for a specific stated reason (the wiki says Redis may or may not be available), not as speculative abstraction. Keep it to one narrow method so that claim stays honest.

Everything from the previous session's invariant list carries over unchanged — the store swap doesn't alter what needs proving, only how atomicity is achieved. The two additions are the paired liveness assertion from question 3 and the override-expiry test from question 4.

One open item before implementation: whether the harness drives against wall-clock windows or an injectable time source. The window-edge burst test — L requests just before the boundary, L just after, expecting L total — is the assertion most likely to distinguish your design from a fixed-window implementation, and it's also the one most likely to be flaky under wall clock. Worth deciding deliberately rather than discovering during a reviewer's single run.

