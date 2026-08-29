# My prompt: 
```
We now have a provisional architecture:

* Three stateless application nodes behind a load balancer.
* PostgreSQL as the shared coordination store.
* Sliding window log for exact per-customer rate limiting.
* Per-customer transaction-scoped advisory locks for atomic serialization.
* Database time as the authoritative clock.
* Config-driven, time-bounded customer overrides with expiry enforcement.
* Safety invariant: never admit more than the effective limit in any trailing 60-second window.

Before implementation, I want to design the verification strategy and load harness.
Please help me design a harness that can prove or falsify the important claims of this system.
I want to test at minimum:

1. Exactly-at-limit behavior.
2. One request over the limit.
3. Concurrent burst of 2× the limit across all three nodes.
4. All traffic going to one node versus traffic distributed across three nodes.
5. Uneven distribution across nodes.
6. Per-customer isolation.
7. Sliding-window boundary behavior that would expose a fixed-window 2× burst bug.
8. Rejected requests not consuming quota.
9. Correct Retry-After behavior.
10. Override activation.
11. Override expiration.
12. Override window transitions.

For each test, specify:

* The setup
* The offered traffic
* The expected invariant
* What result would indicate a bug
* What data the harness should collect
* Whether the test can be deterministic

I also want you to answer an open design question:
Should the harness rely entirely on wall-clock time, or should the application have an injectable clock/test mode?
Analyze the tradeoffs carefully. We must still demonstrate realistic behavior across real processes/nodes, but I do not want the boundary tests to be flaky.
Finally, propose:

1. The harness architecture.
2. The output format.
3. Explicit PASS/FAIL assertions.
4. A minimal set of tests that gives strong coverage without turning this into a huge project.
5. What the harness explicitly does NOT prove.

Do not implement the code yet.
```

# Claude Output:

## Verification strategy

Let me start with the clock question, since it determines the shape of nearly every test below.

---

## The clock decision

**Recommendation: hybrid. Injectable clock for the *limiter's* time source, wall clock for the harness and transport.**

The tension is real. Wall clock gives you honest end-to-end behavior across real processes; a fully virtualized clock gives you determinism but risks proving that your test double works rather than that your limiter does.

### Why pure wall clock fails

Test 7 is the sharpest case. To expose a fixed-window bug you need L requests landing just before a window boundary and L just after. With a 60-second window and network jitter, "just before" is a target you hit by luck. Shrink the window to one second and the jitter becomes proportionally larger — you're now trying to place bursts within ~50ms of a boundary while HTTP round trips vary by more than that. A reviewer running this once, on a laptop, under container overhead, will see intermittent failures on your most important assertion. Intermittent failure on a correctness test is worse than no test: it teaches the reviewer to ignore red.

### Why pure virtual time also fails

You already made the correct architectural call that **database time is authoritative**. Virtualizing it means either mocking `now()` inside Postgres or passing timestamps from the app — and passing app timestamps is exactly the node-clock-skew bug you designed the system to avoid. If the test mode changes the clock source rather than just its value, the tested code path stops being the production code path, and the test proves nothing about what ships.

### The hybrid

Make the *window* injectable, not the clock. The limiter always reads `now()` from Postgres. Configuration supplies the window duration. Then:

- **Long-window tests** (1, 2, 3, 4, 5, 6, 8, 10): use a window long enough that the entire burst completes well inside it — 60 seconds is fine. These tests never touch a boundary, so wall clock introduces no flakiness. Everything is real: real processes, real LB, real Postgres, real clock.
- **Boundary tests** (7, 9, 11, 12): use a short configured window (2–5 seconds) so boundaries arrive quickly, and have the harness **align to the boundary using the server's own clock**. Expose a tiny diagnostic endpoint returning `now()` and the current window edge, or return the window edge in a response header. The harness reads it, sleeps until edge − δ, fires. That's not virtualized time; it's synchronized measurement against the authoritative clock.

This gives determinism where you need it without ever swapping the clock source. It also means the boundary tests exercise identical code to production, only parameterized differently.

**Second lever, worth having:** an override config that accepts either absolute timestamps or offsets relative to service start. Tests 11 and 12 need an override that expires *during the run*. Absolute UTC times make the test unreproducible; offsets ("active from +2s to +6s, expires at +10s") make it deterministic without any clock trickery. The expiry comparison still uses real database time.

**One thing to guard:** if the harness can set the window, a reviewer will reasonably ask whether the short window hides a bug that only appears at 60s. Answer it by running one long-window variant of test 3 and stating that window duration is a config value on the same code path.

---

## Test specifications

Notation: **L** = effective limit, **W** = configured window.

### 1. Exactly at limit

- **Setup:** one customer, L = 100, W = 60s, three nodes, round-robin.
- **Traffic:** exactly 100 requests, paced (~10/s) so ordering is unambiguous.
- **Invariant:** all 100 admitted, zero rejected.
- **Bug signal:** any 429. A single rejection at request 100 is an off-by-one — `<` where `≤` belongs, or counting the incoming request before comparing.
- **Collect:** per-request status, sequence number, node ID, latency, server timestamp.
- **Deterministic:** yes.

### 2. One over

- **Setup:** same.
- **Traffic:** 101 paced requests.
- **Invariant:** first 100 admitted, 101st rejected with 429 and a `Retry-After` header.
- **Bug signal:** 101 admitted (off-by-one in the permissive direction — the more dangerous one). Or a 429 with no `Retry-After`, violating the CTO's stated requirement.
- **Collect:** as above, plus response headers on the rejection.
- **Deterministic:** yes.

Tests 1 and 2 are a pair. Together they pin the boundary exactly; either alone leaves the other direction untested.

### 3. Concurrent burst of 2L across three nodes

**The most important test in the suite.**

- **Setup:** L = 100, W = 60s, three nodes.
- **Traffic:** 200 requests dispatched as simultaneously as the harness can manage — all connections pre-established, all fired from a released barrier, distributed round-robin. Concurrency must exceed L substantially so that many requests are genuinely in flight at once.
- **Invariant:** admitted ≤ 100 (**safety, hard fail**) and admitted ≥ 95 (**liveness, separate assertion**).
- **Bug signal:** admitted > 100 means the check-and-consume is not atomic — advisory lock missing, wrong scope, or a read outside the lock. Admitted far below 100 means over-serialization or rejected requests consuming budget.
- **Collect:** total admitted, total rejected, per-node admitted counts, wall-clock spread of the burst, p50/p99 latency, count of requests genuinely concurrent (in-flight overlap), any DB errors or lock timeouts.
- **Deterministic:** the *assertion* is deterministic; the *degree of concurrency achieved* is not. Report achieved concurrency alongside the result, so a pass under weak concurrency isn't mistaken for a strong pass. If the harness can't get more than a handful of requests in flight simultaneously, the test didn't actually exercise the race — say so in the output rather than showing a green check.

This test is the one that distinguishes a real distributed limiter from a plausible-looking one, and it's the assertion a reviewer will look for first.

### 4. Single node vs. distributed

- **Setup:** run twice. Run A sends all traffic to node 1 directly. Run B round-robins across all three via the LB. Reset state between runs.
- **Traffic:** 2L requests, moderately concurrent, in both runs.
- **Invariant:** admitted counts in A and B are identical (both = L, or within a stated tolerance).
- **Bug signal:** run B admits ~3L, or run A admits ~L/3. Either shape means per-node counters or static division — the design the memos explicitly ruled out.
- **Collect:** admitted/rejected per run, per-node attribution in run B.
- **Deterministic:** yes.

### 5. Uneven distribution

- **Setup:** three nodes, weighted dispatch — 70% / 20% / 10%.
- **Traffic:** 2L requests at that skew.
- **Invariant:** admitted ≤ L, and utilization comparable to the even-distribution case.
- **Bug signal:** admitted materially below L. Under static division, node 1 would exhaust its L/3 while nodes 2 and 3 leave budget unused — the signature is *under*-admission with idle capacity, which is easy to misread as acceptable conservatism if you aren't looking for it.
- **Collect:** per-node offered vs. admitted, aggregate utilization compared against test 3's baseline.
- **Deterministic:** yes.

Tests 4 and 5 are the pair that falsifies static division from two directions. Worth saying so in the output.

### 6. Per-customer isolation

- **Setup:** customer A at L=100, customer B at L=100, both interleaved across all nodes.
- **Traffic:** A floods at 10L (1000 requests); B sends exactly 100 paced.
- **Invariant:** B receives 100 admissions — A's flood costs B nothing. A receives ≤ 100.
- **Bug signal:** B gets fewer than 100 (shared pool, or lock contention starving B). B's *latency* degrading under A's flood is a separate, softer finding worth reporting: advisory locks are per-customer, so cross-customer latency coupling suggests connection pool exhaustion rather than a correctness bug.
- **Collect:** per-customer admitted/rejected, B's latency distribution with and without A's flood.
- **Deterministic:** yes for the count assertion.

### 7. Sliding-window boundary — the fixed-window falsifier

- **Setup:** short window (W = 3s), L = 50. Harness queries the service's window-edge endpoint to synchronize.
- **Traffic:** L requests at edge − 200ms; L more at edge + 200ms.
- **Invariant:** across any trailing W-second interval, admitted ≤ L. The second burst should be almost entirely rejected, because the first burst's timestamps are still inside the trailing window. Total admitted over the ~400ms span ≈ L, **not 2L**.
- **Bug signal:** ~2L admitted, i.e. the second burst fully accepted. That is a fixed-window implementation wearing a sliding-window label — precisely the boundary bug the wiki's staging incident describes.
- **Collect:** every admitted timestamp (server-side), so the harness can compute a rolling maximum over all trailing W-windows offline rather than trusting any single aggregate. Also collect the harness's actual offset from the boundary, so a near-miss is visible.
- **Deterministic:** yes, with boundary synchronization. Without it, no.

Report this one prominently. It's the test that makes your algorithm choice mean something.

### 8. Rejected requests do not consume quota

- **Setup:** one customer, L = 100, W = 60s.
- **Traffic:** phase 1 — flood 500 requests (400 will be rejected). Wait for the window to clear. Phase 2 — send exactly 100 paced requests.
- **Invariant:** phase 2 admits all 100.
- **Bug signal:** phase 2 admits fewer. That means rejected requests wrote timestamps, which silently penalizes customers for retrying — catastrophic for Northwind specifically, whose client retries aggressively. Under that bug, a 429 storm becomes self-sustaining.
- **Variant worth adding:** within a single window, flood 5L then verify the admitted count is exactly L rather than degrading as rejections accumulate.
- **Collect:** admitted counts per phase, and a direct query of stored timestamp rows after phase 1 — the row count should equal admitted, not offered.
- **Deterministic:** yes.

### 9. Retry-After honesty

- **Setup:** short window (W = 5s), L = 20.
- **Traffic:** exhaust the limit, capture the `Retry-After` on the first rejection, sleep exactly that long, retry once.
- **Invariant:** the retry is admitted. `Retry-After` should be derived from the age of the oldest retained timestamp — i.e. when a slot actually frees — not a fixed constant.
- **Bug signal:** retry still rejected (value too small — the header lies, and an honest client gets punished for obeying it). Or a value substantially larger than the true wait (needlessly conservative, and under Northwind's retry semantics, wasted capacity).
- **Collect:** advertised value, measured actual wait until a slot frees, retry outcome, and the delta between advertised and actual.
- **Deterministic:** mostly. Add a small margin (advertised + 100ms) to absorb scheduling jitter, and report the raw delta separately so the margin doesn't hide a systematically wrong value.

### 10. Override activation

- **Setup:** customer NW with `contracted_limit = 100`, `effective_limit = 400`, active window covering now, `expires_at` in the future.
- **Traffic:** 500 requests.
- **Invariant:** admitted ≤ 400 and ≥ ~380. Every decision record carries both 100 and 400.
- **Bug signal:** admitted ≈ 100 (override not read), or unbounded (override interpreted as a bypass rather than a different number).
- **Collect:** admitted/rejected, plus a sample of decision records showing both limit fields populated.
- **Deterministic:** yes.
- **Companion assertion:** a *second* customer configured with an override behaves identically. That's the evidence there's no customer-specific branch — the thing Priya explicitly prohibited. Cheap to add, disproportionately valuable.

### 11. Override expiry

- **Setup:** customer NW with `effective_limit = 400` and `expires_at` in the past.
- **Traffic:** 500 requests.
- **Invariant:** admitted ≤ 100. The expired override is not applied; the contracted limit governs.
- **Bug signal:** admitted ≈ 400. The expiry field is decorative and the temporary exception is permanent in practice — the single most likely long-term failure of this whole design.
- **Collect:** admitted count, and decision records showing `effective_limit = contracted_limit` with the expired override noted.
- **Deterministic:** yes, trivially — no timing involved, just a past timestamp in config.

This test is small and boring and it is the one I'd point a reviewer at, because it's the only mechanical guard against organizational drift.

### 12. Window transitions

- **Setup:** short windows. Override active from service start +3s to +7s, using relative offsets. L_contracted = 50, L_effective = 200.
- **Traffic:** steady load at ~200 RPM-equivalent spanning t=0 through t=10s.
- **Invariant:** three phases. Before +3s, admitted rate tracks 50. Between +3s and +7s, tracks 200. After +7s, back to 50. Transitions occur at the boundaries within a small tolerance.
- **Bug signal:** override persisting past +7s (state cached rather than evaluated per request), or activating late (config polled on an interval rather than read per decision). Also worth checking: at the moment the override *drops*, previously-admitted timestamps are still in the trailing window — the customer should be immediately over the contracted limit and correctly rejected, not granted a fresh budget.
- **Collect:** admitted/rejected bucketed by second, with the configured boundaries marked, and the observed transition times.
- **Deterministic:** yes with relative offsets; the transition tolerance should be stated explicitly (e.g. ±1 window).

---

## Harness architecture

**Separate process from the service.** Not a test suite inside the app. It talks HTTP only, and it counts what *it* received — never what the service claims. If the harness tally and the service's decision records disagree, that disagreement is a finding, and you can only surface it by keeping the two independent.

Structure:

- **Scenario definitions** — declarative: customer config, limit, window, traffic pattern, node targeting, assertions. Adding a test should mean adding a definition, not writing a new script.
- **Traffic generator** — **open-loop**. This matters more than anything else in the harness. A closed-loop generator that waits for each response before sending the next cannot produce the simultaneous burst test 3 requires, and it hides overload behind coordinated omission. Pre-establish connections, release from a barrier, record dispatch and receipt timestamps per request.
- **Node targeting** — the ability to address nodes individually (tests 4, 5) and via the LB (everything else).
- **Recorder** — one row per request: sequence, customer, target node, dispatch time, receipt time, status, `Retry-After`, any server-supplied request/decision ID.
- **Analyzer** — computes rolling-window maxima from recorded timestamps, evaluates assertions, produces output. Keep this separate from the generator so you can re-analyze a recorded run without re-running it. That separation pays for itself the first time a test fails and you want to know why.
- **Orchestration** — docker-compose brings up Postgres, three app nodes, and a load balancer. `make demo` runs everything. Reset state between scenarios explicitly, and assert the reset worked.

**Rolling-window analysis is a first-class piece of this.** For the safety invariant, don't just compare a final count to L. Take all admitted timestamps, and for each one, count admissions in the preceding W. The maximum of that series is your measured peak. Report it. That's what actually proves "never more than L in any trailing window" rather than "not more than L in the window we happened to look at."

---

## Output format

Emit both: a stdout table for the reviewer, and a JSON report for machine consumption and your own debugging. The assignment says correct or incorrect behavior should be obvious without reading the implementation, so the stdout view should be legible in one screen.

Per scenario, show: name, one-line description of what it falsifies, offered, admitted, rejected, limit, measured rolling-window peak, utilization percentage, and PASS/FAIL — with safety and liveness on separate lines so the asymmetry is visible. Failures should print the specific expected-vs-actual, not just red.

Two things worth surfacing in the summary that most harnesses omit:

- **Achieved concurrency** for the burst tests, so a reviewer can tell whether the race was actually exercised.
- **A distinction between FAIL (safety violated) and WARN (liveness below threshold, or a soft finding like latency coupling).** Under-admission is not the same class of problem as over-admission, and your output should reflect the CTO's stated error preference rather than flattening both into "red."

Exit non-zero on any safety failure.

---

## Assertion classes

- **SAFETY — hard fail.** Rolling-window admitted count ≤ L, for every customer, in every scenario. This is the one that must never be yellow.
- **LIVENESS — assert with a stated threshold.** Given offered ≥ 2L, admitted ≥ 0.95L. Prevents the vacuous pass where a broken limiter rejects everything.
- **DISTRIBUTION INDEPENDENCE — hard fail.** Admitted counts equal across single-node, even, and skewed targeting.
- **ISOLATION — hard fail.** Victim customer's admitted count unaffected by an aggressor's flood.
- **SEMANTIC — hard fail.** `Retry-After` present on every 429 and honest when honored; rejected requests leave no stored timestamps.
- **CONFIG — hard fail.** Override applies inside its window, expires when told, and both limit values appear on every decision record.
- **DIAGNOSTIC — report only.** Utilization, latency distribution, per-node skew, achieved concurrency, advertised-vs-actual `Retry-After` delta.

---

## Minimal strong-coverage set

If time compresses, five scenarios carry most of the signal:

1. **Test 3** (concurrent 2L burst) — proves atomicity. Non-negotiable.
2. **Test 7** (window boundary) — proves the algorithm is actually sliding. This is what makes your design choice real rather than claimed.
3. **Test 4 or 5** (distribution) — falsifies static division and per-node counters.
4. **Test 6** (isolation) — the CTO's explicit requirement.
5. **Test 11** (override expiry) — the guard against the temporary exception becoming permanent, and the smallest test with the largest organizational payoff.

Tests 1, 2, 8, and 9 are cheap once the harness exists and should go in if the infrastructure is already built. Tests 10 and 12 are the demo narrative — 12 in particular makes a compelling visual if you bucket admissions by second. If you cut anything, cut 12 before 11.

---

## What the harness does not prove

State this plainly in DECISIONS.md rather than letting a reviewer find it:

- **Sustained behavior.** Runs last seconds; Northwind's batch lasts two hours. Nothing here proves the system holds up over 120 minutes, or that row growth and retention sweeps behave under sustained write load.
- **Capacity.** Whether three nodes can actually serve 1200 RPM is untested and remains the largest unvalidated assumption in the whole design. If they can't, the override is moot and Northwind gets 503s instead of 429s.
- **Real network partitions.** Clean container stops are not partitions. Split-brain, packet loss, and connection-pool exhaustion under partial failure are unexercised.
- **Postgres failure behavior.** Failover, primary/replica lag, and connection saturation are out of scope. Fail-closed is the stated default, not a demonstrated one.
- **Real client retry dynamics.** The harness's retry behavior is scripted; Northwind's aggressive retry amplification is modeled crudely at best.
- **Clock skew resistance in the field.** Database time is the authoritative clock by design, but nothing here runs nodes with deliberately skewed clocks to prove app-node time never leaks into a decision. That would be a good addition and is worth naming as such.
- **Multi-second precision at production window length.** Boundary tests use short configured windows; the argument that this generalizes to 60s rests on it being the same code path with a different config value, not on direct measurement.
- **Load beyond prototype scale.** Advisory-lock serialization per customer is fine at 20 rps and would need rework at 10k.

That list is a deliverable, not an apology. A reviewer reading it learns more about your judgment than another passing test would tell them.