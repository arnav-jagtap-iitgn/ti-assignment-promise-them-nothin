# My prompt:
```
```

# Claude Output:
M4 verified. M5 requires **zero service code changes** — the limiter is already correct; what's missing is proof across processes. So this milestone is purely a harness.

Bash can't drive 600 concurrent requests with precise per-node attribution, so I'm writing the M5 verifier in Go as a standalone stdlib-only module.Now standing up the full three-node stack locally to run it:First four scenarios pass. One weakness in my own test though: in the skewed run, app1 admitted all 300 and app2/app3 admitted zero — because `skewedPlan` emits requests in blocks, so app1's share all ran first and consumed the budget. The aggregate is right, but the per-node picture is an artifact of my plan ordering, not of the limiter. Fixing that:All five pass. Two improvements to make before I hand this over — one cosmetic bug in my reporting, and one that makes the adversarial test much more concrete:The counterfactual makes the point vividly: a per-node counter would admit 300 / **600** / **480** where the real limiter admits 300 / 300 / 300 — and note the single-node case reads 300, so testing only that routing would make a broken implementation look correct.

Finalizing:# M5 complete

**Zero changes to service code.** The limiter was already correct; what was missing was proof across processes. M5 is entirely new verification.

## Repository tree

```
solution/
├── .dockerignore  .gitattributes  docker-compose.yml  nginx.conf
├── Makefile                                            (modified)
├── README.md                                           (modified)
├── config/customers.json
├── db/001_schema.sql
├── harness/                                            (NEW MODULE)
│   ├── go.mod  client.go  scenarios.go  main.go
├── scripts/verify-m1.sh  verify-m2.sh  verify-m3.sh
└── service/  (Dockerfile, go.mod, go.sum, config.go, config_test.go,
               db.go, debug.go, limiter.go, limiter_test.go, main.go)
```

**New:** `harness/go.mod`, `harness/client.go`, `harness/scenarios.go`, `harness/main.go`
**Modified:** `Makefile`, `README.md`
**Unchanged:** all 8 files under `service/` — verified by checksum against the M4 inventory.

The harness is a separate stdlib-only module. It talks HTTP only, holds no database credentials, counts admissions from status codes it observed itself, and reads `X-Node-Id` for attribution only — never to decide whether a request was admitted. The limit is read from `/debug/config` rather than hardcoded.

## Results — L = 300

### 1. `distributed-limit`

| | |
|---|---|
| Offered | 600 via LB |
| Admitted | **300** |
| Rejected | 300 |
| Per node | app1 100/200, app2 100/200, app3 100/200 |
| Expected | admitted == 300 |
| **PASS** | safety, liveness, all three nodes served, 0 transport failures |

Proves the aggregate quota holds when nginx spreads one customer's traffic across three processes.

### 2. `concurrent-burst-2L`

| | |
|---|---|
| Offered | 600, all released from one barrier, addressed **directly** to the three nodes |
| Admitted | **300** |
| Rejected | 300 |
| Per node | app1 101/200, app2 98/200, app3 101/200 |
| **PASS** | safety, liveness, three nodes |

Sent to nodes directly rather than through nginx, so the burst genuinely hits three processes simultaneously instead of being serialized by the balancer.

### 3 + 4. `distribution-independence` — the adversarial test

| Routing | Offered | Admitted | Per node (admitted/served) | **A per-node counter would admit** |
|---|---|---|---|---|
| all to app1 | 600 | **300** | app1 300/600 | ~300 |
| even across 3 | 600 | **300** | 100/200 each | **~600** |
| skewed 70/20/10 | 600 | **300** | app1 207/420, app2 63/120, app3 30/60 | **~480** |

**PASS** — 7 checks including `NO PER-NODE QUOTAS: single=300 even=300 skewed=300`.

The counterfactual column is computed by the harness from the routing it actually observed, and it's the point of the scenario. A per-node counter would admit 2× the quota under even distribution and a third number again under skew. Note the first row reads ~300 — **a per-node limiter looks correct when all traffic goes to one node**, so testing only that routing would certify a broken implementation.

### 5. `multi-node-isolation`

| | Offered | Admitted | Rejected | Per node |
|---|---|---|---|---|
| globex (victim) | 300 | **300** | 0 | 100/100 each |
| acme-corp (aggressor) | 1200 | **300** | 900 | 108/400, 93/400, 99/400 |

**PASS** — victim receives its full budget while the aggressor floods at 4× across all three nodes concurrently.

### 6. `node-kill`

| Phase | Offered | Admitted | Rejected | Transport | Per node |
|---|---|---|---|---|---|
| 1 — three alive | 150 | 150 | 0 | 0 | 50/50/50 |
| kill app2 | | | | | |
| 2 — app2 down | 600 | 150 | 446 | 4 | app1 75/298, app3 75/298 |
| **Total** | 750 | **300** | 446 | 4 | |

**PASS** — 5 checks: aggregate ≤ L, survivors filled the budget exactly, all three served before the kill, app2 served **0** after it, survivors kept serving.

**Redistribution vs. correctness failure.** The harness counts three categories, not two. Redistribution — nginx marking the dead upstream down after one failure (`max_fails=1`, `fail_timeout=10s`) and sending its share to survivors — is expected and shows up as app1/app3 absorbing app2's traffic. Over-admission would mean the survivors admitted more than L in aggregate. The 4 transport failures are 502s from requests in flight to the dying node; because `proxy_next_upstream off` is set, nginx returns 502 rather than retrying elsewhere. They're counted separately and are neither admissions nor quota rejections — collapsing them into either bucket is exactly how a node-loss test gets misread.

## Two bugs I found in my own harness

**Blocked skew plan.** The first version emitted all of app1's share, then app2's, then app3's. The aggregate assertion passed, but app1 consumed the entire budget before app2 or app3 sent anything, so the output showed `app2=0 app3=0` admissions and told a reviewer nothing about skew. Now interleaved with a fixed-seed shuffle, so the plan is reproducible and the per-node picture is meaningful.

**Failure wording on a passing check.** `survivors kept serving` printed `PASS ... (no requests served by app1 or app3 after the kill)` — the failure message, on a pass. Added `assertf` so passing checks report what was measured.

## Commands

```powershell
cd solution
docker compose up -d --wait
docker compose ps           # 5 services, apps healthy

make verify-m5              # all five scenarios, ~30-60s

# variants
cd harness
go run . -skip-kill
go run . -only distribution-independence
```

The node-kill scenario runs `docker compose stop app2` / `start app2`. Override with `KILL_CMD` / `RESTART_CMD` if your setup differs.

## What M5 proves

One customer's budget is global across three independent processes. Aggregate admission is identical under single-node, even, and skewed routing — no per-node quotas exist. Concurrent bursts across three processes admit exactly L. Two customers stay isolated under simultaneous multi-node load. Losing a node causes redistribution, not over-admission.

## What M5 does NOT prove

- **Window-boundary behavior.** Nothing yet fires bursts either side of a window edge. That's the assertion separating a sliding window from a fixed one, and it's the bug the wiki's staging incident describes. Needs boundary synchronization.
- **Open-loop load generation.** The harness is closed-loop within each worker. It hides coordinated omission and cannot measure behavior under sustained overload. The real open-loop harness is still ahead.
- **Sustained duration.** Runs last seconds; Northwind's batch lasts two hours.
- **Capacity.** Whether three nodes can serve 1200 RPM remains the largest unvalidated assumption in the whole design.
- **Real network partitions.** A stopped container is a clean shutdown, not a partition. Split-brain and packet loss are unexercised.
- **Postgres failure.** Fail-closed is implemented (503, not 429) but never tested against an actual outage.
- **Clock skew in the field.** Database time is authoritative by design, but no test runs nodes with deliberately skewed clocks to prove node time never leaks into a decision.

Compare your tree against `M5-FILE-INVENTORY.txt` — 25 files — before running.


# My verification 
```
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution\harness> go run .

M5 multi-node verification
==========================

limit under test: L = 300 (read from config, not hardcoded)
trailing window: W = 1m0s (pass -window to match WINDOW_SECONDS)
admissions are counted from HTTP status codes observed by this program,
never from a counter reported by the service. The instant of each
admission is read from the database clock the limiter itself used.
assertions are on the PEAK in any trailing window, never on a lifetime total.

--------------------------------------------------------------------------
SCENARIO  distributed-limit
  proves: A customer cannot exceed L when traffic flows through the LB across all three nodes.

  offered=600  admitted=300  rejected=300
  offered=600 admitted=300 rejected=300 transport=0 other=0
  distribution: app1=104/204  app2=91/191  app3=105/205   (admitted/served)

  PASS  SAFETY: peak admissions in any trailing window <= L  (peak 300 in any 1m0s window, limit 300 (lifetime total was 300 over 717ms))
  PASS  LIVENESS: the budget was filled  (peak 300, want exactly 300 (offered 600))
  PASS  all three nodes served traffic  (saw 3 distinct nodes)
  PASS  no transport failures  (0 transport failures, 0 other)

--------------------------------------------------------------------------
SCENARIO  concurrent-burst-2L
  proves: Simultaneous requests spread across three processes still admit at most L in total.

  offered=600  admitted=300  rejected=300
  offered=600 admitted=300 rejected=300 transport=0 other=0
  distribution: app1=101/200  app2=99/200  app3=100/200   (admitted/served)

  PASS  SAFETY: peak admissions in any trailing window <= L  (peak 300 in any 1m0s window, limit 300 (lifetime total was 300 over 756ms))
  PASS  LIVENESS: the budget was filled  (peak 300, want exactly 300 (offered 600))
  PASS  all three nodes served traffic  (saw 3 distinct nodes)

--------------------------------------------------------------------------
SCENARIO  distribution-independence
  proves: Aggregate budget is identical whether traffic is single-node, even, or skewed. A per-node counter admits 3L in the even case and fails here.

  offered=1800  admitted=900  rejected=900
  all to app1            offered=600 admitted=300 rejected=300 transport=0 other=0  app1=300/600   (admitted/served)
                           a per-node counter would have admitted ~300 (limit is 300)
  even across app1/2/3   offered=600 admitted=300 rejected=300 transport=0 other=0  app1=100/200  app2=100/200  app3=100/200   (admitted/served)
                           a per-node counter would have admitted ~600 (limit is 300)
  skewed 70/20/10        offered=600 admitted=300 rejected=300 transport=0 other=0  app1=207/420  app2=63/120  app3=30/60   (admitted/served)
                           a per-node counter would have admitted ~480 (limit is 300)

  PASS  SAFETY (all to app1)  (peak 300 in any 1m0s window, limit 300)
  PASS  LIVENESS (all to app1)  (peak 300, want 300)
  PASS  SAFETY (even across app1/2/3)  (peak 300 in any 1m0s window, limit 300)
  PASS  LIVENESS (even across app1/2/3)  (peak 300, want 300)
  PASS  SAFETY (skewed 70/20/10)  (peak 300 in any 1m0s window, limit 300)
  PASS  LIVENESS (skewed 70/20/10)  (peak 300, want 300)
  PASS  NO PER-NODE QUOTAS: all three routings reach the same peak  (single=300 even=300 skewed=300 (rolling peaks))

--------------------------------------------------------------------------
SCENARIO  multi-node-isolation
  proves: An aggressor flooding across all three nodes cannot take quota from another customer: the victim receives zero 429s.

  offered=1500  admitted=600  rejected=900
  globex (victim)        offered=300 admitted=300 rejected=0 transport=0 other=0  app1=100/100  app2=100/100  app3=100/100   (admitted/served)
  acme-corp (aggressor)  offered=1200 admitted=300 rejected=900 transport=0 other=0  app1=100/400  app2=110/400  app3=90/400   (admitted/served)

  PASS  ISOLATION: victim received ZERO quota rejections  (victim got 0 x 429 while the aggressor flooded at 4x its limit)
  PASS  ISOLATION: every victim request that reached the limiter was admitted  (victim admitted 300 of 300 that got a limiter decision (0 never reached it))
  PASS  NOT VACUOUS: enough victim traffic actually reached the limiter  (100% of victim requests got a limiter decision (300/300); below 90% this scenario proves nothing. A failure here is a load-generation problem, not an isolation problem)
  PASS  SAFETY: victim peak <= its own limit  (victim peak 300 in any 1m0s window, limit 300)
  PASS  SAFETY: aggressor peak <= its own limit  (aggressor peak 300 in any 1m0s window, limit 300)
  PASS  LIVENESS: aggressor fills its budget  (aggressor peak 300, want 300)

--------------------------------------------------------------------------
SCENARIO  node-kill
  proves: Losing a node mid-run causes redistribution, not over-admission. The trailing-window budget still holds across the loss.

  offered=750  admitted=300  rejected=378
  phase 1 (3 nodes alive)  offered=150 admitted=150  app1=50/50  app2=50/50  app3=50/50   (admitted/served)
  killed app2 via: docker compose stop app2  (took 433ms)
  phase 2 (app2 down)      offered=600 admitted=150 rejected=378 transport=72  app1=74/264  app3=76/264   (admitted/served)
  gap between phases: 2.461s < window 1m0s — phase 1's admissions still occupied the window, so phase 2 could only add what was left of L.
  NOTE: 72 transport failures during phase 2. Expected — nginx runs with proxy_next_upstream off, so a request in flight to a dying node returns 502 rather than being retried elsewhere. Counted separately; neither an admission nor a quota rejection.
  restarted app2 via: docker compose start app2

  PASS  SAFETY: peak admissions in any trailing window <= L, across the node loss  (peak 300 in any 1m0s window, limit 300 (lifetime total 300 over 47s — a total above L is expected on a run longer than the window))
  PASS  LIVENESS: the budget was filled at some instant  (peak 300, want exactly 300 — offered 750 in total)
  PASS  all three nodes were serving before the kill  (phase 1 saw 3 nodes)
  PASS  REDISTRIBUTION (expected): app2 served nothing after the kill  (app2 served 0 requests after being stopped)
  PASS  survivors kept serving  (app1 served 264, app3 served 264 after the kill)
  PASS  NO FRESH QUOTA: post-kill admissions still inside phase 1's window fit the remaining headroom  (150 phase-2 admissions landed within 1m0s of phase 1's last admission; headroom was 150)

==========================================================================
M5 VERIFIED — the limiter is correct across three independent nodes.

(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution\harness> 
```