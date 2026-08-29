# My Prompt: 
```
I am working on an engineering take-home assignment called “Promise Them Nothing Twice.” I want you to act as a technical thinking partner, not immediately implement the solution.
I will provide the assignment and stakeholder memos. First, carefully analyze them and help me understand the problem before proposing code.
Please do the following:

1. Identify every important technical and business constraint.
2. Clearly explain the conflict between the CTO and the Head of Customer Support.
3. Determine which requirements can coexist and which requirements directly contradict each other.
4. List the realistic options for resolving the conflict.
5. For each option, explain:
   * benefits
   * risks
   * whether it violates either stakeholder's stated requirements
   * implications for fairness, auditability, and distributed correctness
6. Recommend a resolution, but do not assume the recommendation is automatically correct. Explain the reasoning and assumptions behind it.
7. Identify the key technical decisions we will need to make later, including:
   * rate-limiting algorithm
   * distributed state/coordination
   * multi-node correctness
   * boundary testing
   * load harness design
8. Do not write implementation code yet.

I want this first session to focus on problem framing and decision-making. Be explicit about uncertainty and point out anything in the assignment that is ambiguous or impossible to satisfy simultaneously.
Here are the assignment materials:
[assignment.md, cto-memo.md, support-lead-memo.md, and platform-context.md here]
```

# Claude Output:
## 1. Constraint inventory

**Commercial and organizational**

- Northwind is ~60% of ARR; renewal in six weeks with the CEO involved. Losing them is existential.
- Legal has signed SLA language on RPM quotas. Billing is already wired to per-customer RPM tiers.
- Northwind's contracted rate is 300 RPM (Enterprise, "custom/negotiated").
- Observed batch traffic is 800–1200 RPM sustained for 90–120 minutes, nightly, 02:00–04:00 UTC.
- Northwind will not change their scheduler before renewal. Their ERP owns the schedule.
- Their client retries aggressively on 429, so rejection amplifies load rather than shedding it.
- Enterprise prospects want a one-paragraph, plain-language description of counting semantics.
- GA is two sprints away. Neither stakeholder has authority over the other.
- Marcus goes on PTO next week and escalates to engineering leadership if unresolved.

**Technical**

- Three stateless nodes, round-robin LB, no session affinity, no shared memory.
- Postgres exists. Redis "may or may not" be available, and you may not assume ops will provision new infrastructure for a prototype.
- Customer identity arrives as a trusted `X-Customer-Id` header.
- Priya accepts eventual consistency, but only with the error biased toward **under-limiting**.
- No bespoke algorithms without proof. No `if (customerId === ...)` branches. Commercial exceptions must live in config with audit.
- Two prior failures set the bar: a limiter that over-admitted under load balancing, and a prototype with boundary correctness bugs at Northwind scale.
- Demo bar: two customers on a 100 RPM tier each get their exact budget while traffic is hammered randomly across all three nodes.

**Assignment-imposed**

- Reviewer must run it in ≤15 minutes with free tools. Multi-instance must be real, not simulated in-process.
- The harness is a graded deliverable, not a test script.
- Session exports are the primary artifact; DECISIONS.md is one page.

---

## 2. The conflict, stated precisely

The useful move is to stop treating "quota" as one number. There are three:

1. **Contracted quota** — a commercial artifact. 300 RPM on paper.
2. **Enforced limit** — the configuration value the limiter actually applies.
3. **Offered traffic** — what Northwind actually sends. 800–1200 RPM.

Priya's position is that (2) must always equal (1), for everyone, with no exceptions in code. Marcus's position is that for Northwind, during a specific window, (2) must be greater than or equal to (3).

Since (3) is roughly 3–4× (1), no implementation choice reconciles them. Engineering cannot make 1200 requests fit inside a 300-request budget without either dropping requests or misrepresenting the count. Somebody has to change a number, and the only real question is whether that change is recorded honestly or hidden.

Two things follow that are easy to miss.

**Both memos already contain the mechanism.** Priya wrote: "If we ever grant a commercial exception, it goes through config and audit." Marcus wrote: "If you need a temporary exception mechanism, fine." They have independently described the same feature. What neither of them supplies is the *authority to set the number*, and the assignment tells you neither outranks the other. So part of your deliverable is an escalation with a named decider, not just a technical pick.

**"Invisible to the customer" does not mean "invisible to us."** Marcus needs Northwind's client to receive no 429s. That says nothing about audit logs, config review, or the account team knowing. Reading "invisible" as "concealed" is what turns a legitimate override into the hidden bypass Priya forbids. Say this out loud in DECISIONS.md.

---

## 3. What coexists, what contradicts

**Coexists cleanly**

| Requirement pair | Why it works |
|---|---|
| Hard 429 + `Retry-After` (CTO 1) with Northwind seeing no 429 | The mechanism is identical for everyone. Only the configured number differs. |
| Per-customer isolation (CTO 2) with a Northwind override | Isolation is what *makes* the override tolerable. Northwind's 1200 RPM cannot consume anyone else's budget. |
| Auditability (CTO 4) with an override | A config-driven override that logs `contracted_limit` and `effective_limit` separately is strictly more auditable than today. |
| Distributed correctness with either resolution | Orthogonal. You need it regardless of who wins. |
| Strict fairness (CTO 3) with a different Northwind number | Enterprise tier is already documented as "custom, negotiated." Different numbers are already the norm; hidden numbers are not. |

**Genuinely contradictory**

- "Never exceed contracted quota" and "Northwind sends 4× contract with no errors." Irreducible. Resolvable only by changing the contract, or by letting the enforced limit diverge from the contract and saying so.
- "Never see a 429" as an absolute. Engineering cannot promise never. Deploys, process restarts, Redis loss, and capacity exhaustion all produce customer-visible errors. The honest counter-offer is: no 429 *caused by rate limiting*, conditional on capacity.

**A subtle interaction worth flagging early:** Priya's preferred error direction makes Marcus's guarantee harder. If the system is designed to occasionally reject slightly below the limit rather than slightly above it, then setting Northwind's override to exactly their peak will produce sporadic 429s. The override needs headroom above observed peak specifically to absorb the under-limiting bias. That's a design consequence of taking the CTO seriously, and it's the kind of thing that reads well in a decisions note.

---

## 4–5. Options

**A. Enforce literally at 300. Northwind gets 429s.**
Satisfies Priya completely, including auditability and fairness. Cheapest to build and easiest to explain. Violates Marcus outright, and the retry amplification means you don't even get the load relief you paid for: their client hammers harder, so you burn capacity rejecting traffic. Distributed correctness and fairness are clean. This is defensible only if paired with an explicit statement that you are accepting a 60%-of-ARR commercial risk, which is not engineering's call to accept unilaterally.

**B. Bypass Northwind (hardcoded or effectively unlimited).**
Satisfies Marcus. Violates Priya on requirements 3 and 4 and on her explicit prohibition of `if (customerId === ...)`. Destroys the compliance story: you cannot tell an enterprise prospect how you count if the answer is "except for one customer, where we don't." Also removes the isolation guarantee, because an unlimited customer can exhaust shared capacity. This is the trap option, and the fact that it *is* the fastest path to making Marcus's ticket go away is exactly why it needs naming and rejecting in writing.

**C. Config-driven, time-bounded, audited per-customer override.**
The limiter has one code path. Config carries, per customer: `contracted_limit`, `effective_limit`, an optional active window, an expiry date, and a reason field. Every decision logs which limit applied and why. Northwind gets an effective limit above peak plus headroom during 02:00–04:00, and their contracted limit outside it. No customer-specific branch exists in code.
Benefits: satisfies the letter of Priya's exception clause, gives Marcus his outcome, keeps one auditable counting story ("we count identically for everyone; the configured limit is per-customer and logged"), preserves isolation and fairness-as-treatment.
Risks: temporary exceptions become permanent unless the expiry is enforced by something other than good intentions; the config becomes a place to hide commercial decisions if reason fields go unfilled; capacity for 1200 RPM is assumed and unverified; and the gap between contracted and effective limits is now a documented liability if anyone reads the SLA carefully.
Violations: does not violate either memo as written, but it does not resolve the underlying commercial mismatch. It buys time.

**D. Change the contract.**
Renegotiate Northwind to a tier that matches their actual usage. This is the only option where all three numbers agree. Not engineering's decision, but engineering can force it onto the table by making the override expire before renewal. Slow, requires Legal and the account team, but the CEO is already involved.

**E. Shape rather than reject (queue/leaky bucket, latency injection instead of 429).**
Superficially attractive: no 429, no limit raised. Fails on arithmetic. At 4× sustained for two hours you accumulate an unbounded backlog, and their client's timeouts turn into retries anyway. Works for short bursts, not for a 120-minute plateau. Worth mentioning and rejecting with the number attached.

**F. Reframe the quota as volume with a burst ceiling.**
300 RPM sustained is ~432k requests/day. Northwind's batch is roughly 120k requests. Under a daily-volume interpretation they are comfortably inside their commitment, and a token bucket that accrues credit during their 22 idle hours would admit the batch without any per-customer exception at all. This is the most principled long-term design, because it's a *tier* feature rather than a customer feature. But it changes the SLA wording Legal already signed, and it weakens the "never exceed" property Priya wants for everyone. Surface it as the recommended v2 tier model, not as this week's fix.

---

## 6. Recommendation, with its assumptions exposed

**Build C, framed explicitly as a bridge to D, with F named as the intended long-term tier model.**

The reasoning: the conflict is commercial, not technical, and the correct engineering response to a commercial conflict is to build the mechanism that makes the commercial decision explicit, reversible, and logged, then hand the number to whoever has authority. Priya's own memo authorizes exactly this mechanism. Marcus's memo accepts exactly this mechanism. What neither can do is set the number, so your DECISIONS.md should name the decider (realistically the CEO, since the two stakeholders are peers) and state that the override ships with a default expiry tied to the renewal date.

Assumptions that would invalidate this if wrong:

- **Three nodes can actually serve 1200 RPM.** Nobody in these memos addresses capacity. If they can't, Northwind gets 503s instead of 429s and every option above is moot. This is the single biggest unstated risk and should be the first question you ask back.
- **The observed 800–1200 RPM is real offered load, not retry-inflated.** They saw 429s and retry aggressively. Some fraction of that peak may be self-inflicted amplification that disappears once you stop rejecting. Unmeasured; worth instrumenting.
- **"Invisible" means no customer-visible errors, not concealment.** If Marcus actually means concealment, the recommendation collapses and needs escalation immediately.
- **An expiry date will be honored.** Organizationally this is the weakest link. Temporary exceptions have a strong tendency to become permanent, and there's nothing in a rate limiter that can enforce it.
- **Enterprise being "custom" means differing numbers don't violate fairness.** This reading is well supported by the wiki but is an interpretation, not a quote.

One more honest note: Priya's own success criterion ("each get *exactly* their budget") is in mild tension with her preference for under-limiting. Under contention across three nodes, an under-limiting design admits *at most* the budget, not exactly it. Decide which you're demonstrating and label it.

---

## 7. Decisions deferred to the next session

**Algorithm.** Fixed window is the easiest to explain to compliance and has the 2× boundary burst that already burned them once. Sliding window log is exact and maximally auditable but stores per-request state. Sliding window counter approximates well but is harder to describe in one paragraph. Token bucket expresses tiers as rate plus burst and is the natural fit if you ever want option F. My lean is token bucket, with sliding window log as the auditability-first alternative. Decide *after* the Redis question, since the algorithm choice is partly downstream of what atomic primitives you have.

**Distributed state.** The fork that determines everything else. Redis with an atomic Lua script gives you single-round-trip correctness but introduces a dependency you were told not to assume, plus a fail-open/fail-closed decision that resurfaces this exact political conflict at the failure layer. Postgres works but has write amplification at 1200 RPM. Local counters with periodic sync are what failed in production before. And **static division** (limit ÷ 3 per node) is the subtly-wrong design the rubric is fishing for: it survives perfect round-robin and breaks under uneven distribution, node loss, and retry clustering.

**Multi-node correctness.** Atomicity of check-and-decrement, clock source (Redis server time, never node time), what counts as a request (rejected ones? retries?), behavior when a node dies mid-window, and what happens at the 02:00 override boundary.

**Boundary tests.** At minimum: exactly-at-limit, one-over, simultaneous burst of 2× limit fired concurrently across all three nodes (this is where naive implementations over-admit), window-edge burst, per-customer isolation under flood, all-traffic-to-one-node versus round-robin producing the same effective limit, `Retry-After` actually being correct when honored, and the override activating and deactivating at its boundaries.

**Harness design.** Open-loop rate control, not closed-loop, or you'll hide overload behind coordinated omission. Black-box tallying rather than trusting the service's own headers. Per-node attribution so distribution skew is visible. Explicit pass/fail assertions rather than a table of numbers a reviewer has to interpret. And a written list of what it does *not* prove: real network partitions, two-hour sustained behavior, real client retry dynamics, and capacity ceilings.

Happy to go deeper on any of these. The Redis-or-not question is the one I'd settle first, since the algorithm and most of the harness assertions hang off it.

