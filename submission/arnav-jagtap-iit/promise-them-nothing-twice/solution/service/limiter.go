package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

// ---------------------------------------------------------------------------
// M4 — READ BEFORE CHANGING THIS FILE
//
// The count-and-insert below is a read-modify-write. It is made atomic per
// customer by a transaction-scoped advisory lock taken immediately after
// BEGIN, before any state is read.
//
// In M3 that lock was deliberately absent, and the sequence over-admitted
// under concurrency: two transactions both counted n-1 rows, both concluded
// there was room, and both inserted. That is the error direction the CTO memo
// rules out, and how the previous production limiter failed.
//
// DO NOT move the lock below the count, and do not switch it to a
// session-scoped lock (pg_advisory_lock). Either change silently reintroduces
// the M3 race or leaks locks across pooled connections. See the comments at
// the acquisition site.
// ---------------------------------------------------------------------------

// Outcome is the result of one limiter decision.
type Outcome struct {
	Admitted        bool
	ContractedLimit int
	EffectiveLimit  int
	OverrideActive  bool
	Explanation     string

	// WindowCount is how many admitted requests were already inside the
	// trailing window when the decision was made -- the number the comparison
	// ran against.
	WindowCount int

	// RetryAfter is meaningful only when Admitted is false. It is derived from
	// when the oldest retained timestamp falls out of the window, i.e. when a
	// slot actually frees.
	RetryAfter time.Duration

	// DecidedAt is the authoritative database timestamp for this decision.
	DecidedAt time.Time
}

// ErrUnknownCustomer is returned when the X-Customer-Id header names a
// customer that is not in configuration. No default limit is invented: an
// unmetered hole is worse than a rejected request.
var ErrUnknownCustomer = errors.New("unknown customer")

// Limiter enforces a per-customer sliding window log backed by Postgres.
type Limiter struct {
	db     *sql.DB
	cfg    *Config
	window time.Duration
	nodeID string

	// ---- test-only hooks -------------------------------------------------
	// Both are unexported, so nothing outside this package can reach them, and
	// both are SAFE AT THEIR ZERO VALUE: a Limiter built by NewLimiter always
	// takes the lock and never injects a failure. They exist so the tests can
	// measure the lock's effect and its release behaviour directly rather than
	// asserting it on faith.

	// skipLockForRaceComparison disables the advisory lock. Set ONLY by
	// TestAdvisoryLockClosesTheRace, which runs the same burst with and
	// without it to produce a before/after measurement in a single run.
	// Production code must never set this.
	skipLockForRaceComparison bool

	// afterLockHook runs immediately after the lock is acquired and before any
	// state is read. If it returns an error the transaction is rolled back.
	// Used to prove that a failure while HOLDING the lock still releases it.
	afterLockHook func(ctx context.Context) error
}

// NewLimiter builds a limiter. window is the trailing interval over which
// requests are counted (60s in production; short values are used by boundary
// tests, which run the same code path with a different config value).
func NewLimiter(db *sql.DB, cfg *Config, window time.Duration, nodeID string) *Limiter {
	return &Limiter{db: db, cfg: cfg, window: window, nodeID: nodeID}
}

// Allow evaluates one request.
//
// COUNTING RULE (stated once, here, and mirrored in the README):
//
//	At database time T, discard this customer's admitted timestamps older than
//	T - window, count the remainder as N, and admit iff N < effective_limit.
//	Admitted requests insert a timestamp; REJECTED REQUESTS DO NOT.
//
// The comparison is strictly less-than, so the Nth request of a limit-N budget
// sees a count of N-1 and is admitted, and the (N+1)th sees N and is rejected.
func (l *Limiter) Allow(ctx context.Context, customerID string) (Outcome, error) {
	cust, ok := l.cfg.Customer(customerID)
	if !ok {
		return Outcome{}, ErrUnknownCustomer
	}

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Outcome{}, fmt.Errorf("begin: %w", err)
	}
	// Rollback is a no-op after a successful commit.
	defer tx.Rollback()

	// (0) Serialize this customer.
	//
	// This must come BEFORE any state is read. The admit decision is a
	// read-modify-write -- count the window, compare, insert -- and holding
	// the lock across all of it is what makes the whole sequence atomic.
	// Acquiring it after the count would leave exactly the M3 race intact:
	// two transactions would have already read the same count before either
	// reached the lock.
	//
	// pg_advisory_XACT_lock, not pg_advisory_lock: transaction-scoped locks are
	// released automatically on COMMIT or ROLLBACK. A session-scoped lock would
	// survive the transaction, ride along on the pooled connection, and
	// eventually block every request for that customer forever.
	//
	// hashtext(customer_id) maps the customer to a lock key. Different
	// customers hash to different keys and do not block each other. A hash
	// collision would serialize two unrelated customers -- a performance
	// effect, never a correctness one.
	if !l.skipLockForRaceComparison {
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock(hashtext($1))`, customerID); err != nil {
			return Outcome{}, fmt.Errorf("acquire customer lock: %w", err)
		}
	}

	if l.afterLockHook != nil {
		if err := l.afterLockHook(ctx); err != nil {
			return Outcome{}, fmt.Errorf("injected failure while holding lock: %w", err)
		}
	}

	// (1) Authoritative clock. Read from the database, never from this node.
	//
	// now() returns the transaction start time, which is stable for the whole
	// transaction. That is what we want: every step below reasons about one
	// consistent instant rather than a moving target.
	var t time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&t); err != nil {
		return Outcome{}, fmt.Errorf("read database time: %w", err)
	}

	// (2) Resolve which limit applies at T. Pure function, no clock of its own
	// -- see config.go. Expiry is checked before the active window.
	decision := EvaluateLimit(cust, t)

	cutoff := t.Add(-l.window)

	// (3) Discard timestamps that have fallen out of the trailing window.
	// Cleanup and counting are the same operation's setup: what survives the
	// delete is exactly what counts.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM request_log WHERE customer_id = $1 AND admitted_at < $2`,
		customerID, cutoff); err != nil {
		return Outcome{}, fmt.Errorf("cleanup window: %w", err)
	}

	// (4) Count what remains, and grab the oldest survivor in the same query.
	// The oldest timestamp is what Retry-After is derived from, so fetching it
	// here avoids a second round trip on the rejection path.
	var count int
	var oldest sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*), min(admitted_at) FROM request_log WHERE customer_id = $1`,
		customerID).Scan(&count, &oldest); err != nil {
		return Outcome{}, fmt.Errorf("count window: %w", err)
	}

	out := Outcome{
		ContractedLimit: decision.ContractedLimit,
		EffectiveLimit:  decision.EffectiveLimit,
		OverrideActive:  decision.OverrideActive,
		Explanation:     decision.Explanation,
		WindowCount:     count,
		DecidedAt:       t,
	}

	// (5) The decision itself.
	//
	// Steps (3) through (6) are a critical section for this customer: the
	// advisory lock taken at step (0) guarantees no other transaction can read
	// or modify this customer's window between the count and the insert. In M3,
	// without that lock, this is exactly where over-admission happened.
	out.Admitted = count < decision.EffectiveLimit

	if out.Admitted {
		// (6) Consume a slot. Only admitted requests are recorded, so a 429
		// costs the customer nothing and a retry storm cannot feed itself.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO request_log (customer_id, admitted_at) VALUES ($1, $2)`,
			customerID, t); err != nil {
			return Outcome{}, fmt.Errorf("record admission: %w", err)
		}
	} else {
		out.RetryAfter = retryAfter(oldest, t, l.window, decision.EffectiveLimit)
	}

	// (7) Audit every decision, admitted or not, in the same transaction as
	// the counter update. There is therefore no admitted request without a
	// matching audit row, and no audit row for a request that was not counted.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO decisions
		   (customer_id, decided_at, admitted, contracted_limit, effective_limit,
		    override_active, explanation, window_count, window_seconds, node_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		customerID, t, out.Admitted, out.ContractedLimit, out.EffectiveLimit,
		out.OverrideActive, out.Explanation, out.WindowCount,
		int(l.window.Seconds()), l.nodeID); err != nil {
		return Outcome{}, fmt.Errorf("record decision: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Outcome{}, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// retryAfter computes how long the caller should wait before a slot frees.
//
// The oldest retained timestamp expires at oldest+window, so that is the
// earliest moment a slot becomes available. Floored at one second, because the
// HTTP header carries integer seconds and a value of 0 invites an immediate
// retry that would fail again.
//
// Honest limitation: this says when ONE slot frees, not when the caller's
// whole backlog clears. If many clients wake at the same advertised moment
// they will contend for that single slot.
func retryAfter(oldest sql.NullTime, t time.Time, window time.Duration, limit int) time.Duration {
	// A zero limit has no oldest row to reason about, and no slot will ever
	// free. Advertise the full window rather than dividing by nothing.
	if limit <= 0 || !oldest.Valid {
		return window
	}
	wait := oldest.Time.Add(window).Sub(t)
	if wait < time.Second {
		return time.Second
	}
	return time.Duration(math.Ceil(wait.Seconds())) * time.Second
}
