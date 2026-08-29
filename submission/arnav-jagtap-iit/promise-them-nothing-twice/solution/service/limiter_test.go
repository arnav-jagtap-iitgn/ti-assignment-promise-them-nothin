package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// These are integration tests: they need a real Postgres, because the whole
// point of the design is that correctness lives in the database transaction.
// Mocking the store here would test nothing that matters.
//
//	TEST_DATABASE_URL=postgres://relay:relay@localhost:5432/relayapi?sslmode=disable go test ./service/...
//
// Without that variable the tests skip rather than fail, so `go test` still
// works for the config unit tests on a machine with no database.

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping limiter integration tests")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	// Mirror the pool limits the service actually uses (see openDB). Without
	// this, database/sql defaults to an unbounded pool, and a 200-goroutine
	// burst opens 200 connections -- past Postgres's default max_connections of
	// 100 -- so requests fail with "sorry, too many clients already" before the
	// limiter ever sees them.
	//
	// That is a property of the TEST HARNESS, not of the limiter, and it was
	// worth fixing rather than tolerating: a test whose failures come from its
	// own connection handling cannot tell you anything about concurrency
	// correctness. With the cap in place, excess goroutines queue on the pool
	// exactly as they would in the service.
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`TRUNCATE request_log, decisions`); err != nil {
		t.Fatalf("reset tables (is the schema loaded?): %v", err)
	}
	return db
}

// testConfig builds an in-memory config so tests do not depend on the shipped
// customer file.
func testConfig(t *testing.T, limits map[string]int) *Config {
	t.Helper()
	cfg := &Config{byID: map[string]Customer{}}
	for id, lim := range limits {
		cfg.byID[id] = Customer{ID: id, ContractedLimit: lim}
		cfg.order = append(cfg.order, id)
	}
	return cfg
}

func newTestLimiter(t *testing.T, limits map[string]int, window time.Duration) *Limiter {
	t.Helper()
	return NewLimiter(testDB(t), testConfig(t, limits), window, "test-node")
}

// drive sends n sequential requests and returns (admitted, rejected).
func drive(t *testing.T, l *Limiter, customer string, n int) (int, int) {
	t.Helper()
	var admitted, rejected int
	for i := 0; i < n; i++ {
		out, err := l.Allow(context.Background(), customer)
		if err != nil {
			t.Fatalf("request %d for %s: %v", i+1, customer, err)
		}
		if out.Admitted {
			admitted++
		} else {
			rejected++
		}
	}
	return admitted, rejected
}

// ---------------------------------------------------------------------------
// Boundary behaviour
// ---------------------------------------------------------------------------

func TestExactlyAtLimit(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 10}, 60*time.Second)

	admitted, rejected := drive(t, l, "acme", 10)
	if admitted != 10 || rejected != 0 {
		t.Fatalf("exactly at limit: got %d admitted / %d rejected, want 10/0", admitted, rejected)
	}
}

func TestOneOverLimit(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 10}, 60*time.Second)

	admitted, rejected := drive(t, l, "acme", 11)
	if admitted != 10 || rejected != 1 {
		t.Fatalf("one over limit: got %d admitted / %d rejected, want 10/1", admitted, rejected)
	}
}

// The Nth request of a limit-N budget must be the last admitted one. This pins
// the `count < limit` comparison from both sides in a single test, so an
// off-by-one in either direction is visible.
func TestLimitBoundaryIsExact(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 5}, 60*time.Second)

	for i := 1; i <= 5; i++ {
		out, err := l.Allow(context.Background(), "acme")
		if err != nil {
			t.Fatal(err)
		}
		if !out.Admitted {
			t.Fatalf("request %d of 5 should be admitted (window_count=%d)", i, out.WindowCount)
		}
		if out.WindowCount != i-1 {
			t.Errorf("request %d saw window_count=%d, want %d", i, out.WindowCount, i-1)
		}
	}
	out, err := l.Allow(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	if out.Admitted {
		t.Fatal("request 6 of a 5-request budget must be rejected")
	}
	if out.WindowCount != 5 {
		t.Errorf("rejected request saw window_count=%d, want 5", out.WindowCount)
	}
}

// ---------------------------------------------------------------------------
// Rejected requests are free
// ---------------------------------------------------------------------------

// This is the single most consequential behaviour for a customer whose client
// retries aggressively. If a 429 consumed quota, a retry storm would feed
// itself and the customer could never recover within the window.
func TestRejectedRequestsDoNotConsumeQuota(t *testing.T) {
	db := testDB(t)
	l := NewLimiter(db, testConfig(t, map[string]int{"acme": 10}), 60*time.Second, "test-node")

	// Flood well past the limit.
	admitted, rejected := drive(t, l, "acme", 60)
	if admitted != 10 {
		t.Fatalf("flood admitted %d, want exactly 10", admitted)
	}
	if rejected != 50 {
		t.Fatalf("flood rejected %d, want 50", rejected)
	}

	// The counting table must hold ONLY the admitted requests.
	var logged int
	if err := db.QueryRow(`SELECT count(*) FROM request_log WHERE customer_id = 'acme'`).Scan(&logged); err != nil {
		t.Fatal(err)
	}
	if logged != 10 {
		t.Fatalf("request_log holds %d rows, want 10 — rejected requests are consuming quota", logged)
	}

	// The audit table must hold every decision, admitted or not.
	var audited, auditedAdmitted int
	if err := db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE admitted) FROM decisions WHERE customer_id = 'acme'`).
		Scan(&audited, &auditedAdmitted); err != nil {
		t.Fatal(err)
	}
	if audited != 60 || auditedAdmitted != 10 {
		t.Fatalf("decisions: %d rows (%d admitted), want 60 (10 admitted)", audited, auditedAdmitted)
	}
}

// After the window passes, a customer who was rejected 50 times still gets a
// full fresh budget. Uses a short window so the test runs in seconds.
func TestFullBudgetAvailableAfterWindow(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 5}, 2*time.Second)

	if a, _ := drive(t, l, "acme", 40); a != 5 {
		t.Fatalf("phase 1 admitted %d, want 5", a)
	}
	time.Sleep(2100 * time.Millisecond)

	admitted, rejected := drive(t, l, "acme", 5)
	if admitted != 5 || rejected != 0 {
		t.Fatalf("phase 2 after window: got %d/%d, want 5/0 — the earlier flood is still counting against the customer",
			admitted, rejected)
	}
}

// ---------------------------------------------------------------------------
// Retry-After
// ---------------------------------------------------------------------------

func TestRetryAfterIsHonest(t *testing.T) {
	window := 3 * time.Second
	l := newTestLimiter(t, map[string]int{"acme": 3}, window)

	if a, _ := drive(t, l, "acme", 3); a != 3 {
		t.Fatal("setup: expected the budget to be consumed")
	}

	out, err := l.Allow(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	if out.Admitted {
		t.Fatal("expected rejection")
	}
	if out.RetryAfter < time.Second {
		t.Fatalf("Retry-After must be at least 1s, got %v", out.RetryAfter)
	}
	if out.RetryAfter > window {
		t.Fatalf("Retry-After %v exceeds the window %v; it can never take longer than that for a slot to free",
			out.RetryAfter, window)
	}

	// A client that obeys the header must succeed. This is the property that
	// makes the header worth sending: if it lies, an honest client is punished
	// for compliance.
	time.Sleep(out.RetryAfter + 150*time.Millisecond)

	retry, err := l.Allow(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	if !retry.Admitted {
		t.Fatalf("a client honouring Retry-After=%v was still rejected (window_count=%d)",
			out.RetryAfter, retry.WindowCount)
	}
}

func TestRetryAfterWithZeroLimitAdvertisesWindow(t *testing.T) {
	window := 4 * time.Second
	l := newTestLimiter(t, map[string]int{"suspended": 0}, window)

	out, err := l.Allow(context.Background(), "suspended")
	if err != nil {
		t.Fatal(err)
	}
	if out.Admitted {
		t.Fatal("a zero-limit customer must never be admitted")
	}
	if out.RetryAfter != window {
		t.Fatalf("zero-limit Retry-After = %v, want the full window %v", out.RetryAfter, window)
	}
}

// ---------------------------------------------------------------------------
// Isolation and configuration
// ---------------------------------------------------------------------------

func TestPerCustomerIsolationSequential(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 10, "globex": 10}, 60*time.Second)

	// acme floods far past its limit.
	if a, _ := drive(t, l, "acme", 100); a != 10 {
		t.Fatalf("acme admitted %d, want 10", a)
	}

	// globex must be entirely unaffected.
	admitted, rejected := drive(t, l, "globex", 10)
	if admitted != 10 || rejected != 0 {
		t.Fatalf("globex got %d/%d, want 10/0 — one customer's flood is consuming another's budget",
			admitted, rejected)
	}
}

func TestUnknownCustomerIsRejectedNotDefaulted(t *testing.T) {
	l := newTestLimiter(t, map[string]int{"acme": 10}, 60*time.Second)

	_, err := l.Allow(context.Background(), "not-a-customer")
	if err == nil {
		t.Fatal("unknown customer must not be admitted under a default limit")
	}
	if err != ErrUnknownCustomer {
		t.Fatalf("want ErrUnknownCustomer, got %v", err)
	}
}

// Both limits must appear on every audit row, which is what supports the
// compliance answer about the contracted-vs-enforced gap.
func TestAuditRecordsCarryBothLimits(t *testing.T) {
	db := testDB(t)
	cfg := &Config{byID: map[string]Customer{
		"nw": {
			ID: "nw", ContractedLimit: 5,
			Override: &Override{
				EffectiveLimit: 20,
				ExpiresAt:      time.Now().UTC().Add(24 * time.Hour),
				Reason:         "test", ApprovedBy: "test",
			},
		},
	}, order: []string{"nw"}}
	l := NewLimiter(db, cfg, 60*time.Second, "test-node")

	if a, _ := drive(t, l, "nw", 6); a != 6 {
		t.Fatalf("override should raise the limit to 20; admitted %d of 6", a)
	}

	var contracted, effective int
	var overrideActive bool
	if err := db.QueryRow(
		`SELECT contracted_limit, effective_limit, override_active
		   FROM decisions WHERE customer_id='nw' ORDER BY id DESC LIMIT 1`).
		Scan(&contracted, &effective, &overrideActive); err != nil {
		t.Fatal(err)
	}
	if contracted != 5 || effective != 20 || !overrideActive {
		t.Fatalf("audit row = contracted %d / effective %d / active %v; want 5 / 20 / true",
			contracted, effective, overrideActive)
	}
}

// The limiter must use database time, not the node's clock. If the timestamp
// came from Go, this value would drift from now() by the process's clock skew.
func TestTimestampsComeFromTheDatabase(t *testing.T) {
	db := testDB(t)
	l := NewLimiter(db, testConfig(t, map[string]int{"acme": 5}), 60*time.Second, "test-node")

	out, err := l.Allow(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}

	var stored, dbNow time.Time
	if err := db.QueryRow(`SELECT admitted_at, now() FROM request_log WHERE customer_id='acme'`).
		Scan(&stored, &dbNow); err != nil {
		t.Fatal(err)
	}
	if !stored.Equal(out.DecidedAt) {
		t.Errorf("stored timestamp %v differs from the reported decision time %v", stored, out.DecidedAt)
	}
	if d := dbNow.Sub(stored); d < 0 || d > 10*time.Second {
		t.Errorf("stored timestamp is %v away from database now(); it does not look like database time", d)
	}
}

// ---------------------------------------------------------------------------
// Concurrency — hard assertions (M4)
// ---------------------------------------------------------------------------

// burstResult is the tally from one concurrent burst.
type burstResult struct {
	admitted, rejected, errs int
}

// concurrentBurst fires n requests for one customer as simultaneously as the
// runtime allows: every goroutine is created up front and released from a
// shared barrier, so they contend rather than trickle.
func concurrentBurst(l *Limiter, customer string, n int) burstResult {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var r burstResult

	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := l.Allow(context.Background(), customer)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				r.errs++
			case out.Admitted:
				r.admitted++
			default:
				r.rejected++
			}
		}()
	}
	close(start)
	wg.Wait()
	return r
}

// TestConcurrentBurstNeverOverAdmits is the M3 diagnostic turned into an
// assertion, with the SAME parameters that exposed the race (limit 20,
// burst 40).
//
// Two assertions, deliberately separate:
//
//	SAFETY   admitted <= limit. Over-admission is a correctness failure.
//	LIVENESS admitted == limit. Offered load is 2x the limit and every request
//	         contends for the same window, so there is no legitimate reason to
//	         admit fewer. Without this, a limiter that rejected everything
//	         would pass the safety assertion trivially.
func TestConcurrentBurstNeverOverAdmits(t *testing.T) {
	const limit = 20
	const burst = 40

	l := newTestLimiter(t, map[string]int{"acme": limit}, 60*time.Second)
	r := concurrentBurst(l, "acme", burst)

	t.Logf("limit=%d offered=%d admitted=%d rejected=%d errors=%d",
		limit, burst, r.admitted, r.rejected, r.errs)

	if r.errs != 0 {
		t.Fatalf("SAFETY: %d requests errored; the tally is not trustworthy", r.errs)
	}
	if r.admitted > limit {
		t.Fatalf("SAFETY VIOLATED: admitted %d against a limit of %d (over by %d)",
			r.admitted, limit, r.admitted-limit)
	}
	if r.admitted != limit {
		t.Fatalf("LIVENESS: admitted %d, want exactly %d — offered load was %d, so under-admission is a fault, not conservatism",
			r.admitted, limit, burst)
	}
	if r.admitted+r.rejected != burst {
		t.Fatalf("accounting: %d admitted + %d rejected != %d offered",
			r.admitted, r.rejected, burst)
	}
}

// TestConcurrentBurstRepeated runs the same burst many times. A race that
// merely fails to reproduce once proves nothing; a race that cannot reproduce
// across many rounds is evidence.
func TestConcurrentBurstRepeated(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping repeated concurrency test in -short mode")
	}
	const limit = 20
	const burst = 40
	const rounds = 30

	db := testDB(t)
	l := NewLimiter(db, testConfig(t, map[string]int{"acme": limit}), 60*time.Second, "test-node")

	worst := 0
	for i := 1; i <= rounds; i++ {
		if _, err := db.Exec(`TRUNCATE request_log, decisions`); err != nil {
			t.Fatalf("round %d: reset: %v", i, err)
		}
		r := concurrentBurst(l, "acme", burst)
		if r.errs != 0 {
			t.Fatalf("round %d: %d errors", i, r.errs)
		}
		if r.admitted > worst {
			worst = r.admitted
		}
		if r.admitted > limit {
			t.Fatalf("round %d: SAFETY VIOLATED — admitted %d against limit %d", i, r.admitted, limit)
		}
		if r.admitted != limit {
			t.Fatalf("round %d: LIVENESS — admitted %d, want %d", i, r.admitted, limit)
		}
	}
	t.Logf("%d rounds of %d concurrent requests at limit %d: worst-case admitted = %d",
		rounds, burst, limit, worst)
}

// TestAdvisoryLockClosesTheRace runs the identical burst twice against the same
// code path -- once with the lock disabled, once with it enabled -- and reports
// both numbers. This is the before/after measurement: it removes any doubt
// about whether the locked run merely got lucky, because the unlocked run in
// the same process, on the same machine, at the same moment, over-admits.
//
// If the unlocked run does NOT over-admit, the test says so rather than
// claiming success: a race that fails to reproduce is not evidence.
func TestAdvisoryLockClosesTheRace(t *testing.T) {
	const limit = 20
	const burst = 40
	const rounds = 10

	db := testDB(t)
	cfg := testConfig(t, map[string]int{"acme": limit})

	run := func(skipLock bool) (worstAdmitted int, overRounds int) {
		l := NewLimiter(db, cfg, 60*time.Second, "test-node")
		l.skipLockForRaceComparison = skipLock
		for i := 0; i < rounds; i++ {
			if _, err := db.Exec(`TRUNCATE request_log, decisions`); err != nil {
				t.Fatalf("reset: %v", err)
			}
			r := concurrentBurst(l, "acme", burst)
			if r.admitted > worstAdmitted {
				worstAdmitted = r.admitted
			}
			if r.admitted > limit {
				overRounds++
			}
		}
		return
	}

	unlockedWorst, unlockedOver := run(true)
	lockedWorst, lockedOver := run(false)

	t.Logf("WITHOUT lock: worst admitted %d/%d, over-admitted in %d of %d rounds",
		unlockedWorst, limit, unlockedOver, rounds)
	t.Logf("WITH    lock: worst admitted %d/%d, over-admitted in %d of %d rounds",
		lockedWorst, limit, lockedOver, rounds)

	if lockedOver != 0 || lockedWorst > limit {
		t.Fatalf("SAFETY VIOLATED with the lock enabled: worst %d, over in %d rounds",
			lockedWorst, lockedOver)
	}
	if lockedWorst != limit {
		t.Fatalf("LIVENESS with the lock enabled: worst admitted %d, want %d", lockedWorst, limit)
	}
	if unlockedOver == 0 {
		t.Logf("NOTE: the unlocked run did not over-admit on this machine. The locked")
		t.Logf("  result is still a pass, but this run provides no before/after contrast.")
	}
}

// TestConcurrentPerCustomerIsolation runs two customers concurrently: an
// aggressor flooding far past its limit, and a victim sending exactly its
// budget. The victim must receive every request.
//
// This is where the per-customer lock key earns its place. A single global lock
// would also be safe, but the victim's latency would collapse behind the
// aggressor's flood; a shared counter would cost the victim its quota outright.
func TestConcurrentPerCustomerIsolation(t *testing.T) {
	const victimLimit = 20
	const aggressorLimit = 20
	const aggressorBurst = 200

	l := newTestLimiter(t, map[string]int{
		"aggressor": aggressorLimit,
		"victim":    victimLimit,
	}, 60*time.Second)

	var wg sync.WaitGroup
	var aggressor, victim burstResult

	wg.Add(2)
	go func() { defer wg.Done(); aggressor = concurrentBurst(l, "aggressor", aggressorBurst) }()
	go func() { defer wg.Done(); victim = concurrentBurst(l, "victim", victimLimit) }()
	wg.Wait()

	t.Logf("aggressor: offered=%d admitted=%d rejected=%d errors=%d",
		aggressorBurst, aggressor.admitted, aggressor.rejected, aggressor.errs)
	t.Logf("victim:    offered=%d admitted=%d rejected=%d errors=%d",
		victimLimit, victim.admitted, victim.rejected, victim.errs)

	if victim.errs != 0 || aggressor.errs != 0 {
		t.Fatalf("errors during the run: victim=%d aggressor=%d", victim.errs, aggressor.errs)
	}
	if victim.admitted != victimLimit {
		t.Fatalf("ISOLATION VIOLATED: victim admitted %d of %d while the aggressor flooded at %dx its limit",
			victim.admitted, victimLimit, aggressorBurst/aggressorLimit)
	}
	if aggressor.admitted > aggressorLimit {
		t.Fatalf("SAFETY VIOLATED: aggressor admitted %d against a limit of %d",
			aggressor.admitted, aggressorLimit)
	}
	if aggressor.admitted != aggressorLimit {
		t.Fatalf("LIVENESS: aggressor admitted %d, want %d", aggressor.admitted, aggressorLimit)
	}
}

// ---------------------------------------------------------------------------
// Lock release on failure
// ---------------------------------------------------------------------------

// countAdvisoryLocks reports how many advisory locks are currently held across
// the whole server. Read on a separate connection so it never sees its own.
func countAdvisoryLocks(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'`).Scan(&n); err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return n
}

// TestRollbackReleasesLock proves that a failure while HOLDING the lock does
// not leave the customer permanently blocked.
//
// This is the failure mode that makes session-scoped advisory locks dangerous:
// a leaked lock rides along on a pooled connection and every later request for
// that customer waits on it forever. Transaction scope is what prevents it, and
// this test verifies the behaviour rather than trusting the documentation.
//
// The hook also asserts, from a SEPARATE connection, that the lock really is
// held at the moment of failure -- otherwise the test could pass simply because
// no lock was ever taken.
func TestRollbackReleasesLock(t *testing.T) {
	db := testDB(t)
	l := NewLimiter(db, testConfig(t, map[string]int{"acme": 10}), 60*time.Second, "test-node")

	if n := countAdvisoryLocks(t, db); n != 0 {
		t.Fatalf("expected no advisory locks before the test, found %d", n)
	}

	lockSeen := false
	injected := errors.New("injected failure while holding the lock")
	l.afterLockHook = func(ctx context.Context) error {
		// Separate connection: this must observe the lock held by the
		// in-flight transaction.
		if countAdvisoryLocks(t, db) >= 1 {
			lockSeen = true
		}
		return injected
	}

	_, err := l.Allow(context.Background(), "acme")
	if err == nil {
		t.Fatal("expected the injected failure to surface as an error")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("unexpected error: %v", err)
	}
	if !lockSeen {
		t.Fatal("the advisory lock was not held when the failure was injected; this test would prove nothing")
	}

	// Remove the hook: subsequent requests are normal.
	l.afterLockHook = nil

	// The lock must be gone now that the transaction rolled back.
	if n := countAdvisoryLocks(t, db); n != 0 {
		t.Fatalf("advisory lock leaked after rollback: %d still held", n)
	}

	// And the customer must not be blocked. A leaked lock would make this hang,
	// so the timeout is the real assertion.
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := l.Allow(ctx, "acme")
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("request after rollback failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("request after rollback blocked — the advisory lock was not released")
	}

	// Repeated failures must not degrade the pool either. A session-scoped lock
	// would poison one pooled connection per failure until nothing worked.
	l.afterLockHook = func(ctx context.Context) error { return injected }
	for i := 0; i < 40; i++ {
		if _, err := l.Allow(context.Background(), "acme"); err == nil {
			t.Fatalf("iteration %d: expected the injected failure", i)
		}
	}
	l.afterLockHook = nil

	if n := countAdvisoryLocks(t, db); n != 0 {
		t.Fatalf("%d advisory locks leaked after 40 failed transactions", n)
	}

	r := concurrentBurst(l, "acme", 40)
	if r.errs != 0 {
		t.Fatalf("after 40 rolled-back transactions the limiter errors: %d failures", r.errs)
	}
	t.Logf("after 40 rolled-back transactions: admitted=%d rejected=%d errors=%d, no locks leaked",
		r.admitted, r.rejected, r.errs)
}
