# My prompt: 
```
M2 is now verified locally.
Move to M3 only. Do not implement M4 or the advisory lock yet.
Implement the first real rate-limiter version using our agreed design:

* Sliding window log
* PostgreSQL as the state store
* PostgreSQL database time as the authoritative clock
* Customer configuration loaded from the existing config system
* `/api/v1/ping` becomes metered
* Unknown customer returns 403
* Accepted request returns 200
* Rate-limited request returns 429 with Retry-After
* Rejected requests must NOT be inserted into the request log

For M3, deliberately implement the transaction without the per-customer advisory lock. The purpose is to create a baseline that is correct for sequential requests but vulnerable to the concurrent check-then-act race.
Implement:

1. PostgreSQL schema for the rate-limiter state and decision/audit records.
2. PostgreSQL connection from the service.
3. Sliding-window cleanup and counting.
4. Effective-limit evaluation using the existing `EvaluateLimit(customer, T)` function.
5. The basic transaction flow:
BEGIN
get database time
resolve customer/config
evaluate effective limit
delete expired timestamps
count existing timestamps
if count < limit:
insert admitted timestamp
insert decision record
COMMIT
6. 429 + Retry-After behavior.
7. Appropriate handling of database errors.
8. Keep the implementation focused on one app node for this milestone.

Important:

* Do NOT add pg_advisory_xact_lock yet.
* Do NOT build the full load harness yet.
* Do NOT implement multi-node correctness yet.
* Do NOT add unnecessary production features.

Tests for M3 should include:

* exactly at the limit
* one over the limit
* rejected requests do not consume quota
* Retry-After behavior
* per-customer isolation at the sequential level

Also add a small concurrency test or diagnostic that can expose the expected check-then-act race.
After implementing M3, explain:

* the exact transaction flow
* what is intentionally unsafe about concurrent requests
* what M3 proves
* what M3 does NOT prove
* how M4 will fix the race

Do not implement M4.
```

# Claude Output:
M3 needs a Postgres driver — the first external dependency. Let me check whether I can fetch it and stand up a real Postgres to test against.`lib/pq` fetched cleanly with no transitive dependencies. Now standing up a real Postgres to test against:Real Postgres 16 running. Now the schema:Now the HTTP layer:Race reproduced — 21 admitted against a limit of 20. Only over by one, which is a weak demonstration. Let me check how reliably it reproduces:Reproduces on every run, 21–24 admitted against a limit of 20 — on a **single-core** machine, which strengthens the point: this is transaction interleaving in Postgres, not a multicore artifact. Now wiring the schema and limiter into Compose:Step 6 is a dud — 100 concurrent requests can't cross a limit of 300, so it proves nothing. That's the vacuous-assertion problem I've been policing elsewhere. Fixing it to actually reach the boundary:Probe now genuinely crosses the boundary: **302 admitted against a limit of 300**. Finalizing the build files:# M3 complete

No advisory lock. Single node. Everything below was run against a real Postgres 16.

## Files

**New:** `db/001_schema.sql`, `service/limiter.go`, `service/db.go`, `service/limiter_test.go`, `scripts/verify-m3.sh`
**Modified:** `service/main.go` (metered ping, DB wiring, status codes), `service/debug.go` (gated `/admin/reset`), `docker-compose.yml` (schema init mount, PG env, `WINDOW_SECONDS`), `service/Dockerfile` (cached dep layer), `go.mod`/`go.sum`, `Makefile`, `README.md`

## Exact transaction flow

```
BEGIN
  ── M4 INSERTS pg_advisory_xact_lock(hashtext($customer)) HERE ──
  SELECT now()                                    -> T, the authoritative clock
  EvaluateLimit(customer, T)                      -> effective_limit  (pure fn)
  DELETE FROM request_log
    WHERE customer_id = $1 AND admitted_at < T - window
  SELECT count(*), min(admitted_at)
    FROM request_log WHERE customer_id = $1        -> N, oldest
  admitted := N < effective_limit                  <<< RACE LIVES BETWEEN
  if admitted: INSERT INTO request_log (…, T)      <<< THE COUNT AND THE INSERT
  else:        Retry-After := ceil(oldest + window - T), floor 1s
  INSERT INTO decisions (…)                        -- always, admitted or not
COMMIT
```

`now()` is transaction start time, so every step reasons about one consistent instant. Cleanup and counting are the same operation's setup: what survives the `DELETE` is exactly what counts. The audit row commits in the same transaction as the counter update, so no admitted request exists without its audit record.

## What is intentionally unsafe

Steps 4→6 are a read-modify-write with no mutual exclusion. Under Postgres's default `READ COMMITTED`, two concurrent transactions both `SELECT count(*)` before either inserts, both see `N-1`, both conclude there is room, both insert. Neither is blocked, because `INSERT` takes no lock that conflicts with a concurrent count.

This over-admits — the error direction the CTO memo explicitly rules out, and how the previous production limiter failed.

## What M3 proves

`make test-db` — 22 tests, all passing against real Postgres:

| | |
| --- | --- |
| Exactly at limit | 10 sent, 10 admitted, 0 rejected |
| One over | 11 sent, 10 admitted, 1 rejected |
| Boundary is exact | request *n* sees `window_count = n-1`; request *N+1* sees `N` and is refused |
| Rejected requests are free | 60 sent at limit 10 → `request_log` holds 10 rows, `decisions` holds 60 (10 admitted) |
| Full budget after window | 40 rejected in phase 1, still 5/5 admitted after the window passes |
| Retry-After honest | a client that sleeps the advertised duration is admitted on retry |
| Zero-limit customer | advertises the full window rather than dividing by nothing |
| Isolation (sequential) | acme floods 100 at limit 10; globex still gets 10/10 |
| Unknown customer | `ErrUnknownCustomer`, no default limit |
| Audit carries both limits | contracted 5 / effective 20 / override_active true |
| Timestamps are database time | stored value equals reported decision time, within seconds of `now()` |

`verify-m3.sh` over HTTP — 8 checks, ~6 seconds: 400 without header, 403 unknown customer, 300/300 admitted at the limit, 429 + `Retry-After: 59` at 301, 300 admitted despite 120 extra rejections, globex unaffected.

## The race, measured

Go diagnostic, limit 20, burst 40, five consecutive runs:

```
admitted=24  admitted=22  admitted=23  admitted=22  admitted=21
```

Over-admission every run, 5–20% above the limit — on a **single-core** machine, which matters: this is transaction interleaving in Postgres, not a multicore artifact.

HTTP probe (`verify-m3.sh` step 6): primed to 280/300 sequentially, then 60 concurrent into 20 remaining slots → **302 admitted against a limit of 300**.

Both are diagnostics that report rather than fail, since over-admission is the expected M3 result. M4 converts both into hard assertions.

**A note on my own first attempt:** step 6 originally fired 100 concurrent requests against a limit of 300 — arithmetically incapable of over-admitting. It printed a number and proved nothing. Priming to just below the limit first is what makes the burst actually straddle the boundary. Same vacuous-assertion failure I hit in `verify-m1.sh`; worth watching for again in M7.

## What M3 does NOT prove

- **Concurrent correctness** — knowingly broken.
- **Multi-node correctness** — verified on one node only. Running the racy limiter on three would compound the problem, not reveal anything new.
- **Window-boundary behavior** — no test yet fires bursts either side of a window edge. That's the assertion distinguishing sliding-window from fixed-window, and it needs the boundary synchronization planned for M8.
- **Sustained load, real partitions, capacity** — unchanged from earlier milestones.
- **Postgres failure behavior** — fail-closed is implemented (503, not 429) but not tested under an actual outage.

## How M4 fixes it

One statement immediately after `BEGIN`:

```sql
SELECT pg_advisory_xact_lock(hashtext($1))
```

Acquired **before any read**, so the count-then-insert becomes a per-customer critical section. Transaction-scoped, so it releases on commit or rollback — a session-scoped lock would leak across a pooled connection and eventually deadlock the service. Different customers hash to different keys, so isolation is preserved and one customer's flood cannot serialize another. Hash collisions cause unnecessary serialization, never incorrectness.

The comment block marking the insertion point is already in `limiter.go`.

## Issues and assumptions

**`lib/pq`, not `pgx`.** The plan said pgx. Current pgx requires Go 1.25, and pinning an older version pulls transitive dependencies I couldn't fetch here. `lib/pq` has **zero** transitive dependencies, works with `database/sql`, and keeps the Docker build simple. It's in maintenance mode rather than actively developed — fine for a prototype, worth naming in `DECISIONS.md`. Say the word if you'd rather bump the toolchain to Go 1.25 and use pgx.

**Integration tests skip without a database.** They need `TEST_DATABASE_URL`; without it they skip so `make test` still works for config tests on a machine with no Postgres. Run `make test-db` after `make up`.

**`/admin/reset` is enabled in Compose.** Off by default in code, gated by `ALLOW_ADMIN_RESET`. It's on in the prototype so verification scripts stay pure HTTP rather than holding DB credentials.

**`decisions` grows unbounded.** Only `request_log` is pruned, inline as part of counting. Retention is out of scope.

**Pool sized at 20 connections per node.** Large enough not to bottleneck at ~20 rps, small enough that exhaustion is observable rather than masked. Three nodes × 20 is well within Postgres's default 100.

## Before M4

`make up && make test-db && make verify-m3` on your machine. I'd expect the race to reproduce there too, likely more strongly on multiple cores.

Worth deciding before M4: whether `TestConcurrentBurstRaceDiagnostic` should be *renamed* and flipped to an assertion in place, or kept alongside a new asserting test. Keeping both means the session export shows the same probe going from "RACE OBSERVED" to "PASS" against identical parameters, which is the cleaner before/after evidence.


# My verification: 
```
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin> cd .\submission\
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission> cd .\solution\
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose down
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose up --build -d
#1 [internal] load local bake definitions
#1 reading from stdin 1.90kB done
#1 DONE 0.0s

#2 [app2 internal] load build definition from Dockerfile
#2 transferring dockerfile: 1.27kB done
#2 DONE 0.0s

#3 [app3 internal] load metadata for docker.io/library/alpine:3.20
#3 DONE 1.9s

#4 [app3 internal] load metadata for docker.io/library/golang:1.22-alpine
#4 DONE 2.3s

#5 [app2 internal] load .dockerignore
#5 transferring context: 2B done
#5 DONE 0.0s

#6 [app1 stage-1 1/3] FROM docker.io/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
#6 resolve docker.io/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc 0.0s done
#6 DONE 0.0s

#7 [app2 build 1/6] FROM docker.io/library/golang:1.22-alpine@sha256:1699c10032ca2582ec89a24a1312d986a3f094aed3d5c1147b19880afe40e052
#7 resolve docker.io/library/golang:1.22-alpine@sha256:1699c10032ca2582ec89a24a1312d986a3f094aed3d5c1147b19880afe40e052 0.0s done
#7 DONE 0.0s

#8 [app1 build 2/6] WORKDIR /src
#8 CACHED

#9 [app1 internal] load build context
#9 transferring context: 5.37kB done
#9 DONE 0.0s

#10 [app2 build 3/6] COPY go.mod go.sum ./
#10 DONE 0.0s

#11 [app2 build 4/6] RUN go mod download && go mod verify
#11 0.584 all modules verified
#11 DONE 0.6s

#12 [app3 build 5/6] COPY *.go ./
#12 DONE 0.0s

#13 [app2 build 6/6] RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/service .
#13 DONE 4.5s

#13 [app1 build 6/6] RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/service .
#13 DONE 4.5s

#14 [app1 stage-1 2/3] RUN adduser -D -u 10001 relay
#14 CACHED

#15 [app2 stage-1 3/3] COPY --from=build /out/service /usr/local/bin/service
#15 DONE 0.1s

#16 [app3] exporting to image
#16 exporting layers
#16 exporting layers 0.2s done
#16 exporting manifest sha256:9bbfa2c40c39f6572367c567ef447ae825b6e7c77b6443588d69bd7559547978 0.0s done
#16 exporting config sha256:acb8c2cf8ecb56251d1fa64c9112aee494828f0a30cf5e7ed72ccfcd8ccd12b3 0.0s done
#16 exporting attestation manifest sha256:2c61d31a56293bd548c95ff4625bed20472c3ddbf0482b55aa6eb76e8632cee1 0.0s done
#16 exporting manifest list sha256:a582b9a7a5b3221f44e57ca126881ee9b4936726ee8b977986bd79b357923892 0.0s done
#16 naming to docker.io/library/relayapi-service:m1 done
#16 unpacking to docker.io/library/relayapi-service:m1
#16 unpacking to docker.io/library/relayapi-service:m1 0.1s done
#16 DONE 0.4s

#17 [app1] exporting to image
#17 exporting layers 0.2s done
#17 exporting manifest sha256:7effd612de9b3b8d260fff335670b536aebf250a0ba5d9a2c18ebcef0e884feb 0.0s done
#17 exporting config sha256:9f0b0da16ee59a75efe38b10efe86a1548420a1cabd6beab3df9b5e99631b24b 0.0s done
#17 exporting attestation manifest sha256:cb7e453cccef1e62a444562c0cf9d07b8019008d7b59fb2eb290fc47816f1a54 0.0s done
#17 exporting manifest list sha256:0e736e89e76dd2f0f65c17f357763786b000310d454de2662048cd55d504e683 0.0s done
#17 naming to docker.io/library/relayapi-service:m1 done
#17 unpacking to docker.io/library/relayapi-service:m1 0.0s done
#17 DONE 0.4s

#18 [app2] exporting to image
#18 exporting layers 0.2s done
#18 exporting manifest sha256:4fcab623b38823cf3d8280420e2dcbc2607982ac0d71355d2837d708adfc3e44 0.0s done
#18 exporting config sha256:a66f73a9afeac164a4c314c9f63827490bbf88459da0131bdda2715bc71d1717 0.0s done
#18 exporting attestation manifest sha256:4b66c8d84b248af7a879a5bf9396a2571175ff8eb7863cff9bf6a70afa958d4d 0.0s done
#18 exporting manifest list sha256:b403bc3a04a823573261030428fd718af50bbeba950805ad7b6f59fcb752cfe1 0.0s done
#18 naming to docker.io/library/relayapi-service:m1 done
#18 unpacking to docker.io/library/relayapi-service:m1 0.1s done
#18 DONE 0.4s

#19 [app3] resolving provenance for metadata file
#19 DONE 0.0s

#20 [app1] resolving provenance for metadata file
#20 DONE 0.0s

#21 [app2] resolving provenance for metadata file
#21 DONE 0.0s
[+] up 7/7
 ✔ Image relayapi-service:m1     Built                                                                                                             9.0s
 ✔ Network relayapi_default      Created                                                                                                           0.0s
 ✔ Container relayapi-postgres-1 Healthy                                                                                                           5.9s
 ✔ Container relayapi-app2-1     Healthy                                                                                                          11.5s
 ✔ Container relayapi-app1-1     Healthy                                                                                                          11.5s
 ✔ Container relayapi-app3-1     Healthy                                                                                                          11.0s
 ✔ Container relayapi-lb-1       Started                                                                                                          11.6s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> $env:TEST_DATABASE_URL="postgres://relay:relay@localhost:5432/relayapi?sslmode=disable"
>> cd service
>> go test ./...
>> cd ..
ok      relayapi/service        8.114s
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

[6/6] Concurrency probe — EXPECTED TO SHOW OVER-ADMISSION AT M3
  ....  primed sequentially to 280/300 (20 slots left)
  ....  fired 60 concurrent requests into 20 remaining slots
  ....  burst admitted: 20 (correct would be 20)
  ....  total admitted: 300 against a limit of 300
  NOTE  race did not reproduce on this run. NOT evidence of correctness — the
  NOTE    transactions simply did not interleave. Re-run, or see the Go
  NOTE    diagnostic TestConcurrentBurstRaceDiagnostic, which reproduces reliably.

M3 VERIFIED — sequential limiting is correct on one node.
Concurrency is knowingly unsafe until M4.

```