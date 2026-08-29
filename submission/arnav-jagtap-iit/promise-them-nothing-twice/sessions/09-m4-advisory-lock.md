# My Prompt: 

```
M3 is complete and verified locally.
Move to M4 only.
The purpose of M4 is to fix the concurrency race demonstrated in M3 by adding the PostgreSQL advisory lock.
Current M3 behavior:

* PostgreSQL-backed sliding window log
* Database time is authoritative
* Sequential behavior is correct
* Concurrent check-then-act is deliberately racy
* The race occurs between counting the current window and inserting the admitted request

Implement only the M4 change:

```sql
SELECT pg_advisory_xact_lock(hashtext($1))

```

It must execute immediately after `BEGIN` and before any rate-limit state is read.
Requirements:

1. Use a transaction-scoped advisory lock.
2. Lock by customer ID so requests for the same customer serialize.
3. Different customers must not unnecessarily block each other except for possible hash collisions.
4. Keep the existing sliding-window logic unchanged.
5. Keep PostgreSQL/database time as the authoritative clock.
6. Keep rejected requests out of `request_log`.
7. Keep the audit record in the same transaction.
8. Keep `Retry-After` behavior unchanged unless the lock introduces a concrete issue.
9. Keep the existing HTTP API unchanged.
10. Do not build the full multi-node harness yet.
11. Do not add new features unrelated to concurrency correctness.

Testing is the main purpose of this milestone.
Please:
A. Convert the existing M3 concurrency diagnostic into a hard correctness test:

* fire 2× the limit concurrently
* assert admitted <= limit
* also retain a useful liveness assertion so a limiter that rejects everything does not pass trivially

B. Run the same concurrency parameters that exposed the M3 race.
C. Add a test that demonstrates customer isolation under concurrent traffic:

* customer A floods concurrently
* customer B sends traffic concurrently
* B's quota must remain independent

D. Run the test repeatedly enough to show that the old race is actually gone rather than merely failing to reproduce on one run.
E. Explain why the advisory lock closes the race:

* exactly what was racing in M3
* what the lock serializes
* why the lock must be acquired before the count
* why transaction scope matters

F. Explicitly test that an error/rollback releases the transaction-scoped lock and does not leave a customer permanently blocked.
At the end provide:

* complete final repository tree
* every new/modified file
* tests run and their results
* before/after concurrency numbers
* what M4 proves
* what M4 still does NOT prove

Do not move to M5.
```

# Claude Output:
M3 verified. Adding the lock now.Lock sits immediately after `BEGIN`, before `SELECT now()`. Now the tests:Isolation test failed — 33 of 200 aggressor requests errored. That's a real finding, so let me get the actual error rather than guess:Confirmed: `pq: sorry, too many clients already`. 220 concurrent goroutines, Postgres `max_connections=100`. My `testDB` helper never set pool limits, while production `openDB` caps at 20 — the test harness diverged from the service it's testing. Note that safety still held throughout (admitted was exactly 20 despite 46 errors). Fixing the harness:Isolation clean: victim gets 20/20 while the aggressor floods at 10× its limit. Full suite:All 26 pass. Now requirement D — proving the race is gone rather than failing to reproduce once:450 bursts, zero over-admission. Now updating the HTTP probe — it currently says over-admission is expected, which is no longer true:HTTP probe now exact: **300/300**, was 302 at M3. The final banner didn't get replaced — fixing:# M4 complete

All 21 files presented above, as promised.

## Repository tree

```
solution/
├── .dockerignore              .gitattributes
├── Makefile                   README.md              (modified)
├── docker-compose.yml         nginx.conf
├── config/customers.json
├── db/001_schema.sql
├── scripts/
│   ├── verify-m1.sh           verify-m2.sh
│   └── verify-m3.sh                                  (modified)
└── service/
    ├── Dockerfile             go.mod                 go.sum
    ├── config.go              config_test.go
    ├── db.go                  debug.go               main.go
    ├── limiter.go                                    (modified)
    └── limiter_test.go                               (modified)
```

**Modified:** `service/limiter.go`, `service/limiter_test.go`, `scripts/verify-m3.sh`, `README.md`. Nothing else changed — confirmed by checksum against the M3 inventory.

## The change

```go
if _, err := tx.ExecContext(ctx,
    `SELECT pg_advisory_xact_lock(hashtext($1))`, customerID); err != nil {
    return Outcome{}, fmt.Errorf("acquire customer lock: %w", err)
}
```

Immediately after `BEGIN`, before `SELECT now()`. The sliding-window logic, clock source, rejection handling, audit write, `Retry-After`, and HTTP API are byte-identical to M3.

Two unexported test hooks were added to `Limiter`, both safe at their zero value so `NewLimiter` can never produce an unlocked limiter: `skipLockForRaceComparison` (used only by the A/B test) and `afterLockHook` (used only by the lock-release test).

## E. Why the lock closes the race

**What was racing.** Steps 3–6 are a read-modify-write: delete expired rows, count survivors, compare against the limit, insert. Under `READ COMMITTED`, two transactions both run `SELECT count(*)` before either inserts. Both see `n-1`, both conclude there is room, both insert. Neither blocks the other, because `INSERT` takes no lock that conflicts with a concurrent count. The window between reading and writing is the whole bug.

**What the lock serializes.** Everything from acquisition to commit becomes a critical section for one customer. A second transaction for the same customer blocks at the lock statement and does not proceed until the first commits — by which time the first's `INSERT` is visible, so the second counts `n` and correctly rejects.

**Why before the count.** A lock taken after the count would be useless: both transactions would already hold stale counts by the time they reached it. They'd serialize the insert and still both insert. The lock must cover the read *and* the write, which means acquiring it before the first read.

**Why transaction scope.** `pg_advisory_xact_lock` releases automatically on `COMMIT` or `ROLLBACK`. `pg_advisory_lock` is session-scoped: it survives the transaction and lives on the connection. With a pool, that connection returns to the pool still holding the lock, and every subsequent request for that customer waits on it forever — one poisoned connection per leak until the service stops serving that customer entirely. This is the failure mode `TestRollbackReleasesLock` exists to rule out.

## B & D. Before/after numbers

Identical parameters to the M3 diagnostic — limit 20, burst 40 — run in one process against the same database:

| | worst admitted | rounds over-admitting |
| --- | --- | --- |
| **without** the lock | 31 (55% over) | 30 of 30 |
| **with** the lock | 20 (exact) | 0 of 30 |

Then 15 independent process runs × 30 rounds = **450 concurrent bursts**, worst-case admitted 20, zero violations.

The A/B test is what makes this evidence rather than luck: the unlocked run over-admits on the same machine, in the same process, seconds earlier. A locked run alone couldn't distinguish "correct" from "didn't interleave today."

## Tests

26 tests, all passing:

| Test | Result |
| --- | --- |
| `TestConcurrentBurstNeverOverAdmits` | limit 20, burst 40 → admitted **20**, rejected 20, errors 0 |
| `TestConcurrentBurstRepeated` | 30 rounds → worst-case admitted **20** |
| `TestAdvisoryLockClosesTheRace` | unlocked 31/20 in 10/10 rounds; locked 20/20 in 0/10 |
| `TestConcurrentPerCustomerIsolation` | victim **20/20**, aggressor 20/200 |
| `TestRollbackReleasesLock` | lock held at failure, released on rollback, 40 rollbacks leak nothing |
| 21 tests from M1–M3 | unchanged, passing |

`verify-m3.sh` step 6 converted from diagnostic to assertion: primed to 280/300, 60 concurrent into 20 slots → **300/300 exactly**. Was 302 at M3.

Both concurrency assertions are paired — safety (`admitted ≤ limit`) and liveness (`admitted == limit`) are separate, so a limiter that rejected everything would fail rather than pass trivially.

## F. Lock release on failure

`TestRollbackReleasesLock` injects an error while the lock is held and verifies four things: the lock **is** actually held at the moment of failure (checked from a separate connection via `pg_locks`, so the test can't pass vacuously by never taking a lock); `pg_locks` shows zero advisory locks after rollback; a subsequent request for the same customer completes rather than hanging (with a 10s timeout as the real assertion); and after 40 consecutive rolled-back transactions the pool is still healthy and a 40-request burst runs with zero errors.

## A finding worth recording

The isolation test failed on first run — 46 of 200 aggressor requests errored with `pq: sorry, too many clients already`.

Not a limiter bug. My `testDB` helper never set pool limits, so `database/sql` defaulted to an unbounded pool and 220 concurrent goroutines opened 220 connections against Postgres's `max_connections=100`. The test harness had diverged from the service it was testing — production `openDB` caps at 20.

Fixed by mirroring the production pool settings in `testDB`. Two things stand out: safety held throughout even while the harness was falling over (admitted was exactly 20 despite 46 errors), and it's the third time in this project that the *test* was wrong rather than the code. Worth carrying into M7 — a harness that fails on its own connection handling can't tell you anything about the system.

## What M4 proves

Per-customer check-and-consume is atomic. Concurrent bursts at 2× the limit admit exactly the limit, across 450 trials. One customer flooding at 10× cannot cost another customer a single request. A transaction that fails while holding the lock releases it, and repeated failures don't degrade the pool.

## What M4 does NOT prove

- **Multi-node correctness.** One node only. Three nodes share one Postgres and one advisory-lock namespace, so it *should* hold — but "should" is not a measurement. **M5.**
- **Window-boundary behavior.** Nothing yet fires bursts either side of a window edge. That's the assertion separating a sliding window from a fixed one. **M8.**
- **Lock-wait behavior under sustained load.** No `lock_timeout` is set, so a pathologically slow transaction queues its customer rather than failing fast. Deliberately not added — it's a new failure mode, and M4 was scoped to the race.
- **Hash-collision behavior.** Argued to be a performance effect only; not demonstrated.
- **Throughput ceiling.** Per-customer serialization caps single-customer throughput. Fine at ~20 rps, a real limit higher up. Unmeasured.
- **Sustained load, real partitions, capacity, Postgres failover.** Unchanged from earlier milestones.

## Commands

```powershell
cd solution
docker compose build --no-cache
docker compose up -d --wait

make test-db
bash .\scripts\verify-m3.sh

cd service
go test -count=15 -p 1 -run "TestConcurrentBurst" ./...
go test -count=1 -p 1 -v -run TestAdvisoryLockClosesTheRace ./...
```

The last command is the one worth reading — it prints both the unlocked and locked numbers side by side. On multi-core hardware I'd expect the unlocked over-admission to be larger than the 31/20 I measured on a single core.

Compare your tree against `M4-FILE-INVENTORY.txt` before running, and we're set for M5.


# My verification: 
```
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose up -d --wait
[+] up 6/6
 ✔ Network relayapi_default      Created                                                                                                           0.0s
 ✔ Container relayapi-postgres-1 Healthy                                                                                                          12.2s
 ✔ Container relayapi-app3-1     Healthy                                                                                                          12.1s
 ✔ Container relayapi-app2-1     Healthy                                                                                                          12.1s
 ✔ Container relayapi-app1-1     Healthy                                                                                                          12.1s
 ✔ Container relayapi-lb-1       Healthy                                                                                                          12.1s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> $env:TEST_DATABASE_URL="postgres://relay:relay@localhost:5432/relayapi?sslmode=disable"
>> cd service
>> go test ./...
>> cd ..
ok      relayapi/service        18.639s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> bash .\scripts\verify-m3.sh

M3 limiter verification (single node: http://127.0.0.1:8081)
==================================================

[1/6] Request identity contract
  PASS  missing X-Customer-Id -> 400
  PASS  unknown customer -> 403 (no default limit invented)

[2/6] Exactly at the limit
  ....  sent 300 requests: 300 x 200, 0 x 429, 0 x other
  PASS  all 300 requests admitted, none rejected

[3/6] One over the limit
  PASS  request 301 -> 429
  PASS  Retry-After present and plausible (41s, window is 60s)

[4/6] Rejected requests do not consume quota
  ....  sent 420 requests: 300 x 200, 120 x 429
  PASS  exactly 300 admitted despite 120 extra rejections

[5/6] Per-customer isolation
  ....  globex sent 25 requests while acme-corp is exhausted: 25 x 200, 0 x 429
  PASS  globex unaffected by acme-corp's flood

[6/6] Concurrent burst across the quota boundary
  ....  primed sequentially to 280/300 (20 slots left)
  ....  fired 60 concurrent requests into 20 remaining slots
  ....  burst admitted: 20 (want exactly 20)
  ....  total admitted: 300 against a limit of 300
  PASS  no over-admission: 300 <= 300
  PASS  budget filled exactly: 300/300

M3/M4 VERIFIED — sequential AND concurrent limiting are correct
on one node. Multi-node distribution is still unproven (M5).

(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> 
```