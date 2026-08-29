# My prompt: 
```
Implementation is complete through M6. Do not add new features, change the architecture, or create another milestone.

I now need the final `DECISIONS.md`.

IMPORTANT: I have attached the company's official `DECISIONS.template.md`. Follow that template's exact structure and terminology.

The final document must:

* Keep exactly these four sections:

  1. `## Conflict resolution`
  2. `## Technical design`
  3. `## Verification`
  4. `## If I had four more hours`
* Stay within one page.
* Replace the template comments/prompts with concise final content.
* Do not add extra major sections.

Use only decisions, evidence, and limitations established in our previous sessions. Do not invent facts, approvals, benchmarks, or capabilities.

### Conflict resolution

Explain:

* CTO: hard quota enforcement; never allow a customer to exceed its effective quota.
* Support Lead: Northwind should never receive 429s during the batch.
* Why these requirements conflict when Northwind's traffic exceeds its contracted 300 RPM.
* Our decision: one common rate-limiting path for all customers with a configuration-driven, auditable, time-bounded effective-limit override rather than a hidden customer-specific bypass.
* Explain that Northwind's `1200 RPM` value is illustrative only and marked `PENDING_COMMERCIAL_APPROVAL`.
* Make clear that the actual production/commercial limit was not decided by engineering.

### Technical design

Explain concisely:

* Sliding-window log.
* PostgreSQL shared state.
* Database `now()` as authoritative time.
* Transaction-scoped per-customer `pg_advisory_xact_lock`, acquired immediately after `BEGIN` and before counting.
* Why this makes check-and-consume atomic across the three stateless nodes.
* Rejected requests do not consume quota.
* `Retry-After` is based on the oldest retained admission.
* Why PostgreSQL was chosen for the prototype instead of assuming Redis availability.
* Main tradeoffs accepted: per-customer serialization, PostgreSQL as a single point of failure, unbounded audit-table growth.
* Mention `lib/pq` as a prototype dependency choice if there is room.

### Verification

Summarize the strongest actual evidence from M1–M6:

* Three-node Docker topology.
* Configuration and override validation.
* M3 race reproduced without the lock.
* M4 lock removed over-admission across repeated concurrent bursts.
* M5 proved aggregate correctness across single-node, even, and skewed routing.
* Customer isolation.
* Node-loss behavior.
* M6 sliding-window boundary test.
* Retry-After.
* Northwind override timing/expiry.
* PostgreSQL outage fail-closed behavior.

State the core invariant precisely:

`At no instant may a customer have more than L admissions in the preceding W seconds.`

Include only established evidence such as:

* 450 concurrent bursts with zero over-admission after the lock.
* Multi-node peak remained 300.
* Boundary test: 300 before the boundary, 0 after while the first batch remained within the window.
* PostgreSQL outage: 30 x 503, 0 x 429, 0 admitted.

Also state what the verification does NOT prove:

* production capacity at ~1200 RPM
* sustained 90–120 minute Northwind batch behavior
* real network partitions
* PostgreSQL HA/failover
* field clock skew testing
* final commercial approval of Northwind's effective limit
* production readiness

### If I had four more hours

Keep this prioritized and practical. Focus on:

1. capacity testing at Northwind's expected peak
2. sustained 90–120 minute batch testing
3. PostgreSQL HA/failover and partition testing
4. audit retention and lock-timeout behavior
5. more realistic retry modeling

Use the exact official template headings. Keep the whole result to one page.

Return only the final contents of `DECISIONS.md`, ready to paste into the official template.

```

# Claude Output:
