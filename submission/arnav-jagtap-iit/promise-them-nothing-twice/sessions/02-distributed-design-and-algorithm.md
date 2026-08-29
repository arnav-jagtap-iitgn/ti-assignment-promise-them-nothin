# My Prompt: 
```
Good. I want to move to the next stage, but I do not want to start implementation yet.
We have a provisional product decision:

* Use one common rate-limiting code path for all customers.
* Resolve the Northwind conflict through a config-driven, auditable, time-bounded effective limit rather than a hardcoded customer bypass.
* Treat this as a temporary bridge to a commercial contract decision.

Now I want to decide the technical architecture for the distributed rate limiter.
Please compare realistic designs for this specific assignment:

1. Redis-backed limiter using an atomic Lua script or equivalent atomic operation.
2. Postgres-backed limiter using transactions/locking.
3. Any other realistic design that works with the constraints.

For each design, analyze:

* Distributed correctness across 3 stateless nodes
* Atomicity of checking and consuming quota
* Risk of over-admitting requests
* Failure behavior if the shared store is unavailable
* Performance at Northwind-scale traffic
* Ease of running the prototype within 15 minutes using free tools
* Auditability and ease of explaining the counting semantics
* Complexity of implementation and testing

Then compare these rate-limiting algorithms:

* Fixed window
* Sliding window log
* Sliding window counter
* Token bucket

For each algorithm, explain its exact boundary behavior and how it interacts with the distributed architecture.
I especially want you to challenge your own recommendations. Do not simply pick the most modern or convenient option. Identify subtle failure modes such as:

* check-then-act races
* fixed-window boundary bursts
* uneven traffic distribution across nodes
* node clock differences
* concurrent requests at the exact quota boundary
* failure of the shared coordination store

Finally:

1. Recommend one architecture + algorithm combination for the thin vertical slice.
2. Explain why it is the best choice specifically for this assignment.
3. Give a precise description of the counting semantics that could later be used in our README and DECISIONS.md.
4. List the exact invariants our implementation and harness must prove.

Do not write implementation code yet. I want to finish the design and verification plan before implementation.
```

# Claude Output:
