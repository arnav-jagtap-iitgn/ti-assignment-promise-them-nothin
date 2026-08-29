# My prompt:
```
M1 is now verified on my machine.
Proceed to M2 only. Do not implement the rate limiter yet.
Implement configuration loading and validation according to our agreed design.
Requirements:

1. Add the customer configuration file.
2. Support:
   * customer ID
   * contracted limit
   * optional effective override limit
   * override active window
   * override expiry
   * reason
   * approved_by
3. Include at least:
   * acme-corp
   * globex
   * northwind-demo
   * initech
4. Keep configuration in memory after startup; do not add dynamic config reload.
5. Use UTC for override windows.
6. Support non-wrapping active windows only.
7. Reject invalid configuration at startup, including:
   * effective limit less than contracted limit
   * invalid time windows
   * malformed values
8. Implement override evaluation as a pure/testable function of:
   * customer configuration
   * authoritative timestamp T
9. Expiry must take precedence: if expires_at <= T, the override is inactive.
10. Outside the active window, use the contracted limit.
11. Inside the active window and before expiry, use the effective override limit.
12. Keep the real Northwind production effective limit intentionally unspecified/illustrative. Do not invent a commercial decision.
13. Add unit tests for:

* no override
* active override
* before start
* after end
* expired override
* second customer with an override
* invalid configuration

14. Keep /api/v1/ping unmetered. No limiter yet.
15. Do not implement PostgreSQL schema or advisory locks yet.

After implementation, explain:

* files changed
* how configuration is loaded
* exact override evaluation rules
* tests run and their results
* any assumptions or issues

Do not proceed to M3.

```


# Claude Output: 
M1 verified — moving to M2. Config loading, validation, and the override evaluation function, with no limiter.

One deviation from the plan I need to flag up front: the plan said `customers.yaml`, but YAML needs an external module, which means a network fetch during `docker build` and a dependency I can't compile or test in my sandbox. I'm using JSON with `encoding/json` instead — zero dependencies, fully testable. I'll explain the tradeoff at the end.All pass. Now let me verify the tests can actually fail — mutation testing on the two boundary decisions:Mutation testing found a real gap. Mutation 1 (**expiry off-by-one at the exact expiry instant**) was **not** caught — my test case for it is masked, because the expiry timestamp `2026-05-01T00:00:00Z` falls at midnight, which is already outside the 02:00–04:00 window. The window check catches it before the expiry check can. Fixing that:Now a test that makes the expiry-before-window precedence itself observable:All three mutations now caught. Wiring config into the service:All checks pass — but the startup log surfaced something I should not paper over:

```
WARNING customers[2] (northwind-demo): override already expired at 2026-05-01T00:00:00Z
WARNING customers[3] (initech): override already expired at 2026-06-15T00:00:00Z
```

I picked expiry dates from the memo timeline (renewal in six weeks from 2026-03-14), but today is 2026-08-29. **Both shipped overrides are already expired against real current time.** The tests pass because they evaluate at explicit past timestamps. A reviewer running the demo today would see overrides that never activate. Fixing:All green. Final check — does an invalid config actually stop the service from booting?The unknown-field error short-circuits at JSON decode, before validation runs — so "report all problems" only applies to validation errors, not structural ones. Confirming that distinction:# M2 complete

No limiter. `/api/v1/ping` is still unmetered, and `verify-m2.sh` asserts that by sending 50 requests as one customer and requiring zero 429s.

## Files changed

**New:** `config/customers.json`, `service/config.go`, `service/config_test.go`, `service/debug.go`, `scripts/verify-m2.sh`
**Modified:** `service/main.go` (load config at startup, register debug route), `docker-compose.yml` (mount config read-only into all three nodes), `Makefile` (`make test`, split `verify-m1`/`verify-m2`), `README.md`

## How configuration is loaded

`config/customers.json` is mounted read-only into all three containers at `/etc/relayapi/customers.json` and loaded once at startup into an in-memory `*Config`. No reload path exists — a config change means a restart. Because all three nodes mount the same file, identical limits across nodes is structural rather than something we hope holds.

Invalid config is fatal. A node that boots with a bad limit silently mis-meters a customer; a node that refuses to boot is obvious.

Validation rejects: missing or duplicate `customer_id`, missing or negative `contracted_limit`, `effective_limit` below `contracted_limit`, missing `expires_at` (an override must be time-bounded), malformed RFC3339, malformed `HH:MM`, out-of-range hours, wrapping or empty windows, missing `reason` or `approved_by`, and unknown field names. That last one catches `contracted_limt` — a typo that would otherwise parse cleanly and leave the limit at zero.

Validation errors are collected and reported together rather than one per restart:

```
config invalid:
  - customers[0] (a): override.active_window_utc 22:00-02:00 wraps midnight or is empty...
  - customers[0] (a): override.effective_limit (100) is below contracted_limit (300)...
  - customers[0] (a): override.expires_at "nope" is not valid RFC3339...
  - customers[1] (a): duplicate customer_id (first seen at customers[0])
  - customers[2] (c): contracted_limit is required
```

## Override evaluation rules

`EvaluateLimit(customer, T)` — pure, no clock, no database, no side effects. From M3, `T` is the Postgres timestamp read inside the request transaction.

1. No override → contracted limit
2. `expires_at <= T` → contracted limit *(checked before the window)*
3. Window set and `T` outside it → contracted limit
4. Otherwise → effective limit, override active

Windows are UTC, half-open `[start, end)` — 02:00:00 inside, 04:00:00 outside. This mirrors the `count < limit` comparison the limiter will use, so the boundary convention is decided once.

## Tests

`go test ./service/...` — 9 top-level tests, 41 subtests, all passing. Covers every case you listed plus UTC-independence (a timestamp expressed in `+05:30` still resolves against UTC windows), determinism, and the shipped config itself.

**Mutation testing found a real gap in my own tests.** I introduced three deliberate bugs to check the tests could fail:

| Mutation | First run | After fix |
| --- | --- | --- |
| `ut.After(exp)` instead of `!ut.Before(exp)` | **not caught** | caught |
| `sec > EndSec` instead of `sec >= EndSec` | caught | caught |
| Window checked before expiry | **not caught** | caught |

The expiry off-by-one slipped through because my "exact expiry instant" case used a midnight expiry against a 02:00–04:00 window — the window check rejected the override before the expiry check ran, so the bug was masked. Fixed by adding a fixture whose expiry lands *inside* its window, where only the expiry check can reject.

The precedence mutation was invisible because both orderings return the contracted limit; the outcomes are identical. Requirement 9 is only observable through the audit explanation, so `TestExpiryIsCheckedBeforeWindow` asserts the explanation reports the expiry rather than the window.

`verify-m2.sh` against three live nodes: 20/20 checks pass, including all three nodes resolving identical limits at the same instant.

## Issues and assumptions

**JSON, not YAML.** YAML needs an external module, which means a network fetch during `docker build` and a dependency in an otherwise stdlib-only service. JSON has no comments, so the explanatory text lives in an `_about` array. Say the word if you'd rather have YAML and I'll add the dependency.

**My first shipped config was already expired.** I set expiry dates from the memo timeline (renewal six weeks after 2026-03-14), but today is 2026-08-29 — so both overrides were lapsed against real time. Unit tests passed anyway, because they evaluate at explicit past timestamps. A reviewer running the demo today would have seen an override that never activates. Live expiries moved to 2027-03-01, and there's now a test asserting they are *not* expired, so this can't regress silently.

**Added a fifth customer, `hooli`, with a deliberately lapsed override.** Requirement 3 said "at least" those four. `hooli` demonstrates expiry enforcement against real wall-clock time with no `?at` parameter — the most important organizational safeguard in the design, visible without arguments. Tell me if you'd rather drop it.

**`/debug/config` uses the node's wall clock when `?at` is omitted.** That is explicitly not the authoritative clock. The response labels which clock produced the answer so this endpoint can never be mistaken for evidence about enforcement.

**Unknown-field errors short-circuit multi-error reporting.** `DisallowUnknownFields` fails during JSON decode, before validation runs, so a typo'd field name is reported alone. Structural errors and validation errors are different phases; only the latter are batched.

**Unknown customers get no default limit.** `cfg.Customer("nobody")` returns `false`, and `/debug/config?customer=nobody` returns 404. How the *request path* treats unknown IDs is still an M3 decision (ambiguity C — my proposal was 403).

## Before M3

Run `make up && make test && make verify` to confirm on Docker.

Ambiguity D is still open and M3 is where it lands: my proposal is that the transaction's first statement fetches `now()` and the customer config together, then application code evaluates the override against that database timestamp. `EvaluateLimit` is already built for exactly that — it takes `T` as a parameter and reads no clock — but I'd rather have your explicit sign-off than assume it. 

# My verification: 

```
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin> go version
go version go1.27.0 windows/amd64
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin> cd .\submission\
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission> cd .\solution\
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose down
[+] down 6/6
 ✔ Container relayapi-lb-1       Removed                                                                                                           0.3s
 ✔ Container relayapi-app1-1     Removed                                                                                                           0.4s
 ✔ Container relayapi-app2-1     Removed                                                                                                           0.3s
 ✔ Container relayapi-app3-1     Removed                                                                                                           0.5s
 ✔ Container relayapi-postgres-1 Removed                                                                                                           0.3s
 ✔ Network relayapi_default      Removed                                                                                                           0.2s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose up --build -d
#1 [internal] load local bake definitions
#1 reading from stdin 1.90kB done
#1 DONE 0.0s

#2 [app1 internal] load build definition from Dockerfile
#2 transferring dockerfile: 671B done
#2 DONE 0.0s

#3 [app3 internal] load metadata for docker.io/library/alpine:3.20
#3 DONE 1.6s

#4 [app3 internal] load metadata for docker.io/library/golang:1.22-alpine
#4 DONE 1.9s

#5 [app1 internal] load .dockerignore
#5 transferring context: 2B done
#5 DONE 0.0s

#6 [app2 stage-1 1/3] FROM docker.io/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
#6 resolve docker.io/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc 0.0s done
#6 DONE 0.0s

#7 [app1 build 1/5] FROM docker.io/library/golang:1.22-alpine@sha256:1699c10032ca2582ec89a24a1312d986a3f094aed3d5c1147b19880afe40e052
#7 resolve docker.io/library/golang:1.22-alpine@sha256:1699c10032ca2582ec89a24a1312d986a3f094aed3d5c1147b19880afe40e052 0.0s done
#7 DONE 0.0s

#8 [app1 internal] load build context
#8 transferring context: 146B done
#8 DONE 0.0s

#9 [app3 build 3/5] COPY go.mod ./
#9 CACHED

#10 [app3 build 2/5] WORKDIR /src
#10 CACHED

#11 [app3 build 5/5] RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/service .
#11 CACHED

#12 [app3 stage-1 2/3] RUN adduser -D -u 10001 relay
#12 CACHED

#13 [app3 build 4/5] COPY *.go ./
#13 CACHED

#14 [app3 stage-1 3/3] COPY --from=build /out/service /usr/local/bin/service
#14 CACHED

#15 [app2] exporting to image
#15 exporting layers done
#15 exporting manifest sha256:db20936145c2797f73463a55168ee17bb92ca7b56f1a278635f9432e59014e67 done
#15 exporting config sha256:71cc2dcc954b4cedce1798d18583e6aa9ff294309b06370b9ffdac3acecc4835 done
#15 exporting attestation manifest sha256:ec933a83240e8996f0595cade538fe8c79423300e6e41cdde79aa1e229228099 0.0s done
#15 exporting manifest list sha256:9124a97be9de963dc5c4591729857280c0d1924d33e583f399799aa2336083f4
#15 exporting manifest list sha256:9124a97be9de963dc5c4591729857280c0d1924d33e583f399799aa2336083f4 0.0s done
#15 naming to docker.io/library/relayapi-service:m1 done
#15 unpacking to docker.io/library/relayapi-service:m1 0.0s done
#15 DONE 0.1s

#16 [app1] exporting to image
#16 exporting layers done
#16 exporting manifest sha256:5c197632fb697d108b1814cd8e4b303b88e22d30e7e7d50b84a800d6c993542d done
#16 exporting config sha256:f3a0726deefe9f05a9d166b069b3a268b512b8f7a8bc1c9656231c49e7b0debe 0.0s done
#16 exporting attestation manifest sha256:0b1644c9757d8a7a51196c46e4ff3aa11af6920e1f2c0d8ba024cc26540eb90c 0.0s done
#16 exporting manifest list sha256:4c0aff337d41221c47e20cbe3435753c24bfc88b0ffe14b03048d6fecdaba618 0.0s done
#16 naming to docker.io/library/relayapi-service:m1 done
#16 unpacking to docker.io/library/relayapi-service:m1 0.0s done
#16 DONE 0.1s

#17 [app3] exporting to image
#17 exporting layers done
#17 exporting manifest sha256:2d583af85f336518e949a9e592f75ea27f45455fe6ed344b68a3abbd09e7c071 done
#17 exporting config sha256:6c67cc903490a751f9bac51b0da823444da4c95ba79aabcb558d4dad6875e53b 0.0s done
#17 exporting attestation manifest sha256:b24b0d119bc9c001618bc7b93eedd5da9776bc63f91d499348f529d85d537fca 0.0s done
#17 exporting manifest list sha256:b6e27c7d49acf4549e6665dc961ecadece95e40a51783c971432b47f8ba77e2e 0.0s done
#17 naming to docker.io/library/relayapi-service:m1 done
#17 unpacking to docker.io/library/relayapi-service:m1 0.0s done
#17 DONE 0.1s

#18 [app2] resolving provenance for metadata file
#18 DONE 0.0s

#19 [app1] resolving provenance for metadata file
#19 DONE 0.0s

#20 [app3] resolving provenance for metadata file
#20 DONE 0.0s
[+] up 7/7
 ✔ Image relayapi-service:m1     Built                                                                                                             3.0s
 ✔ Network relayapi_default      Created                                                                                                           0.0s
 ✔ Container relayapi-postgres-1 Healthy                                                                                                           5.9s
 ✔ Container relayapi-app2-1     Healthy                                                                                                          11.1s
 ✔ Container relayapi-app1-1     Healthy                                                                                                          11.6s
 ✔ Container relayapi-app3-1     Healthy                                                                                                          11.1s
 ✔ Container relayapi-lb-1       Started                                                                                                          11.7s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose ps
NAME                  IMAGE                 COMMAND                  SERVICE    CREATED          STATUS                    PORTS
relayapi-app1-1       relayapi-service:m1   "/usr/local/bin/serv…"   app1       16 seconds ago   Up 9 seconds (healthy)    0.0.0.0:8081->8080/tcp, [::]:8081->8080/tcp
relayapi-app2-1       relayapi-service:m1   "/usr/local/bin/serv…"   app2       16 seconds ago   Up 9 seconds (healthy)    0.0.0.0:8082->8080/tcp, [::]:8082->8080/tcp
relayapi-app3-1       relayapi-service:m1   "/usr/local/bin/serv…"   app3       16 seconds ago   Up 9 seconds (healthy)    0.0.0.0:8083->8080/tcp, [::]:8083->8080/tcp
relayapi-lb-1         nginx:1.27-alpine     "/docker-entrypoint.…"   lb         16 seconds ago   Up 3 seconds              0.0.0.0:8080->80/tcp, [::]:8080->80/tcp
relayapi-postgres-1   postgres:16-alpine    "docker-entrypoint.s…"   postgres   16 seconds ago   Up 15 seconds (healthy)   0.0.0.0:5432->5432/tcp, [::]:5432->5432/tcp
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> docker compose exec app1 go test ./...
OCI runtime exec failed: exec failed: unable to start container process: exec: "go": executable file not found in $PATH

What's next:
    Debug this Compose error with Gordon → docker ai "help me fix this compose error"
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> go version
go version go1.27.0 windows/amd64
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> cd service
>> go test ./...
ok      relayapi/service        1.387s
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution\service> cd ..
(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> bash .\scripts\verify-m2.sh

M2 configuration verification
=============================

[1/6] Every node loaded the configuration
  PASS  app1 loaded all 5 customers
  PASS  app2 loaded all 5 customers
  PASS  app3 loaded all 5 customers

[2/6] All nodes resolve identical limits for the same instant
  PASS  at 2026-03-20T03:00:00Z: all nodes agree (limit=1200, override_active=true)
  PASS  at 2026-03-20T12:00:00Z: all nodes agree (limit=300, override_active=false)
  PASS  at 2026-06-01T03:00:00Z: all nodes agree (limit=1200, override_active=true)

[3/6] Override window transitions (northwind-demo, 02:00-04:00 UTC)
  PASS  before window start -> limit=300 active=false
  PASS  exactly at window start (inside) -> limit=1200 active=true
  PASS  mid-window -> limit=1200 active=true
  PASS  exactly at window end (outside) -> limit=300 active=false
  PASS  outside window -> limit=300 active=false

[4/6] Expiry is enforced by the service
  PASS  past expiry, inside window -> limit=300 active=false
  PASS  hooli's lapsed override is inactive at current wall time (limit=300)

[5/6] Override is configuration, not a customer-specific branch
  PASS  initech inside its own 09:00-11:00 window -> limit=600 active=true
  PASS  initech outside its window (northwind's window does not apply) -> limit=300 active=false
  PASS  acme-corp has no override -> limit=300 active=false
  PASS  globex has no override -> limit=300 active=false
  PASS  unknown customer returns 404 (no default limit invented)

[6/6] /api/v1/ping is still unmetered
  ....  50 requests as acme-corp -> 50 x 200, 0 x 429
  PASS  no rate limiting present, as expected at M2

M2 VERIFIED — configuration and override evaluation are sound.

(base) PS A:\Internship assignments\trilogy_intern_assignment\ti-assignment-promise-them-nothin\submission\solution> 
```