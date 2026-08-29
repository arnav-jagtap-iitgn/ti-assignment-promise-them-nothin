package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// A. Sliding-window boundary — the fixed-window falsifier
// ---------------------------------------------------------------------------

// dbClockOffset measures how far this machine's clock sits from the database's,
// by sending one request and comparing its decided_at against local time.
//
// The offset is used only to decide WHEN to send traffic. Every assertion is
// made against database timestamps. Without this, "just before the boundary"
// would be computed on the wrong clock.
func dbClockOffset(probeCustomer string) (time.Duration, time.Time, error) {
	local := time.Now()
	r := ping(lb, probeCustomer)
	if r.status != 200 || r.clockFrom != "database" {
		return 0, time.Time{}, fmt.Errorf("clock probe failed (status %d, clock %q)", r.status, r.clockFrom)
	}
	return r.at.Sub(local), r.at, nil
}

// scenarioWindowBoundary distinguishes a sliding window from a fixed window.
//
// # WHY A BOUNDARY IS NEEDED AT ALL
//
// A sliding window has no boundaries; a fixed window resets at clock-aligned
// multiples of W. Both implementations reject a second burst that arrives soon
// after the first — UNLESS a fixed window's reset falls between them. Straddling
// that reset is the only way to tell the two apart, so this test computes the
// next clock-aligned boundary from DATABASE time and places traffic either side
// of it.
//
//	batch 1 at B - lead   -> fills the budget
//	batch 2 at B + lag    -> a fixed window would admit ALL of it (fresh window)
//	                         a sliding window admits NONE of it (batch 1 is still
//	                         inside the trailing W)
//
// The sleeps are computed from the authoritative clock, not guessed. The test
// also checks its own setup: if batch 1 did not entirely land before the
// boundary, the run is reported inconclusive rather than passed or failed on a
// coin flip.
func scenarioWindowBoundary(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "sliding-window-boundary",
		proves: "The limiter is a genuine sliding window: a burst straddling a clock-aligned boundary does NOT get a fresh budget, which is exactly what a fixed-window limiter would wrongly allow.",
	}

	if window > 30*time.Second {
		s.assertf("window is short enough for a boundary test", false,
			"window is %s; re-run the stack with a short WINDOW_SECONDS and pass -window to match "+
				"(scripts/verify-m6.sh does this automatically)", window)
		return s
	}

	// Probe the database clock using a DIFFERENT customer, so the probe does
	// not consume any of the budget under test.
	offset, dbNow, err := dbClockOffset("globex")
	if err != nil {
		s.assertf("database clock probe", false, "%v", err)
		return s
	}
	s.extra = append(s.extra, fmt.Sprintf("database clock is %s from local clock; db now = %s",
		offset.Round(time.Millisecond), dbNow.Format(time.RFC3339Nano)))

	// Next clock-aligned boundary in database time. This is where a fixed-window
	// implementation would reset.
	w := int64(window / time.Second)
	boundaryUnix := ((dbNow.Unix() / w) + 1) * w
	boundary := time.Unix(boundaryUnix, 0).UTC()

	// Calibrate the lead time by timing one full batch first, instead of
	// guessing. A fixed lead is a bet on machine speed: on a slow host the batch
	// overruns the boundary and the comparison becomes meaningless. The SETUP
	// assertion below catches that, but it is better not to need catching.
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}
	calStart := time.Now()
	cal := runConcurrentCapped(evenPlan(limit, nodes), "acme-corp", 150)
	batchDur := time.Since(calStart)
	s.extra = append(s.extra, fmt.Sprintf("calibration: a full %d-request batch takes %s on this machine (%d admitted)",
		limit, batchDur.Round(time.Millisecond), cal.admitted))

	lead := batchDur + 800*time.Millisecond
	if lead < time.Second {
		lead = time.Second
	}
	lag := 400 * time.Millisecond

	if lead+lag+500*time.Millisecond > window {
		s.assertf("window is long enough to place both batches around a boundary", false,
			"a batch takes %s, so this test needs a window of at least %s; re-run with a larger WINDOW_SECONDS",
			batchDur.Round(time.Millisecond), (lead + lag + time.Second).Round(time.Second))
		return s
	}

	// Recompute the boundary against a fresh reading, now that calibration has
	// consumed some wall time, and make sure there is enough runway.
	if _, dbNow2, err := dbClockOffset("globex"); err == nil {
		dbNow = dbNow2
		boundaryUnix = ((dbNow.Unix() / w) + 1) * w
		boundary = time.Unix(boundaryUnix, 0).UTC()
	}
	for boundary.Sub(dbNow) < lead+500*time.Millisecond {
		boundary = boundary.Add(window)
	}
	s.extra = append(s.extra, fmt.Sprintf("targeting boundary at %s (batch 1 at B-%s, batch 2 at B+%s)",
		boundary.Format("15:04:05.000"), lead.Round(time.Millisecond), lag))

	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	sleepUntilDBTime(boundary.Add(-lead), offset)
	batch1 := runConcurrentCapped(evenPlan(limit, nodes), "acme-corp", 150)

	sleepUntilDBTime(boundary.Add(lag), offset)
	batch2 := runConcurrentCapped(evenPlan(limit, nodes), "acme-corp", 150)

	combined := newTally()
	combined.merge(batch1)
	combined.merge(batch2)
	peak := combined.rollingMax(window)

	s.offered = combined.offered
	s.admitted = combined.admitted
	s.rejected = combined.rejected
	s.extra = append(s.extra, fmt.Sprintf("batch 1 (before boundary)  %s", batch1.summary()))
	s.extra = append(s.extra, fmt.Sprintf("batch 2 (after boundary)   %s", batch2.summary()))

	// --- setup check: did batch 1 really land before the boundary? ----------
	late := 0
	for _, ts := range batch1.admittedAt {
		if !ts.Before(boundary) {
			late++
		}
	}
	s.assertf("SETUP: batch 1 landed entirely before the boundary",
		late == 0 && batch1.admitted > 0,
		"%d of %d batch-1 admissions fell at or after the boundary; without this the comparison is meaningless",
		late, batch1.admitted)

	// --- the discriminating assertion ---------------------------------------
	fixedWouldAdmit := batch1.admitted + batch2.completed()
	s.extra = append(s.extra, fmt.Sprintf(
		"a FIXED-window limiter would have admitted ~%d here (batch 2 lands in a fresh clock-aligned window); this limiter admitted %d",
		fixedWouldAdmit, combined.admitted))

	s.assertf("SLIDING NOT FIXED: the post-boundary batch got no fresh budget",
		batch2.admitted == 0,
		"batch 2 admitted %d after the boundary; a sliding window must admit 0 while batch 1 is still inside the trailing %s",
		batch2.admitted, window)

	s.assertf("SAFETY: peak admissions in any trailing window <= L",
		peak <= limit, "peak %d in any %s window, limit %d", peak, window, limit)

	s.assertf("LIVENESS: batch 1 filled the budget",
		batch1.admitted == limit, "batch 1 admitted %d, want %d", batch1.admitted, limit)

	s.assertf("batch 2 was refused for QUOTA, not lost in transport",
		batch2.rejected > 0 && batch2.rejected >= batch2.completed(),
		"batch 2: %d x 429, %d transport, %d other", batch2.rejected, batch2.transport, batch2.other)

	return s
}

// sleepUntilDBTime sleeps until the local clock corresponds to the given
// database instant, using the measured offset.
func sleepUntilDBTime(dbTarget time.Time, offset time.Duration) {
	localTarget := dbTarget.Add(-offset)
	if d := time.Until(localTarget); d > 0 {
		time.Sleep(d)
	}
}

// ---------------------------------------------------------------------------
// B. Stress
// ---------------------------------------------------------------------------

// scenarioStress runs a heavier burst than M5 across several rounds, with a
// second customer generating traffic throughout.
//
// The extra load is in TOTAL REQUESTS and ROUNDS, not in simultaneous sockets.
// Raising socket count further would mostly measure the client machine's
// ephemeral port range, which is not the property under test.
func scenarioStress(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "stress-burst",
		proves: "Under sustained heavy concurrency the trailing-window cap holds, the budget is still reachable, and one customer cannot take another's quota.",
	}

	const rounds = 3
	worstPeak, worstVictimRejected := 0, 0

	for i := 1; i <= rounds; i++ {
		if err := resetState(); err != nil {
			fatalf("%v", err)
		}

		type outcome struct {
			who string
			t   *tally
		}
		res := make(chan outcome, 2)
		go func() {
			res <- outcome{"aggressor", runConcurrentCapped(evenPlan(limit*6, nodes), "acme-corp", 400)}
		}()
		go func() {
			res <- outcome{"victim", runConcurrentCapped(evenPlan(limit, nodes), "globex", 150)}
		}()

		var agg, vic *tally
		for k := 0; k < 2; k++ {
			o := <-res
			if o.who == "aggressor" {
				agg = o.t
			} else {
				vic = o.t
			}
		}

		peak := agg.rollingMax(window)
		if peak > worstPeak {
			worstPeak = peak
		}
		if vic.rejected > worstVictimRejected {
			worstVictimRejected = vic.rejected
		}

		s.offered += agg.offered + vic.offered
		s.admitted += agg.admitted + vic.admitted
		s.rejected += agg.rejected + vic.rejected
		s.extra = append(s.extra, fmt.Sprintf("round %d  aggressor %s peak=%d | victim %s",
			i, agg.summary(), peak, vic.summary()))

		s.assertf(fmt.Sprintf("SAFETY (round %d): peak <= L", i),
			peak <= limit, "peak %d in any %s window, limit %d", peak, window, limit)
		s.assertf(fmt.Sprintf("LIVENESS (round %d): budget filled", i),
			peak == limit, "peak %d, want %d", peak, limit)
		s.assertf(fmt.Sprintf("ISOLATION (round %d): victim got zero 429s", i),
			vic.rejected == 0, "victim got %d x 429", vic.rejected)
	}

	s.extra = append(s.extra, fmt.Sprintf("%d rounds, %d requests offered in total; worst peak %d/%d; worst victim 429s %d",
		rounds, s.offered, worstPeak, limit, worstVictimRejected))
	return s
}

// ---------------------------------------------------------------------------
// C. Retry-After
// ---------------------------------------------------------------------------

// pingFull returns the status, the Retry-After header and the decided_at time.
func pingRetryAfter(t target, customer string) (int, int, bool) {
	req, _ := newPingRequest(t, customer)
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	ra := resp.Header.Get("Retry-After")
	if ra == "" {
		return resp.StatusCode, 0, false
	}
	var secs int
	if _, err := fmt.Sscanf(ra, "%d", &secs); err != nil {
		return resp.StatusCode, 0, false
	}
	return resp.StatusCode, secs, true
}

// scenarioRetryAfter checks the header at HTTP level under real load.
func scenarioRetryAfter(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "retry-after",
		proves: "A 429 carries a Retry-After consistent with when a slot actually frees, and a client that honours it succeeds.",
	}
	if window > 30*time.Second {
		s.assertf("window is short enough for a Retry-After test", false,
			"window is %s; this test waits out a Retry-After, so re-run with a short "+
				"WINDOW_SECONDS (scripts/verify-m6.sh does this automatically)", window)
		return s
	}
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	// Flood well past the limit. This doubles as the "rejections are free" check:
	// no matter how many 429s pile up, admissions must total exactly L.
	flood := runConcurrentCapped(evenPlan(limit*5, nodes), "acme-corp", 300)
	s.offered, s.admitted, s.rejected = flood.offered, flood.admitted, flood.rejected
	s.extra = append(s.extra, "flood: "+flood.summary())

	s.assertf("REJECTIONS ARE FREE: exactly L admitted despite 4L rejections",
		flood.admitted == limit,
		"admitted %d of %d offered, want exactly %d", flood.admitted, flood.offered, limit)

	oldest, ok := flood.firstAdmission()
	if !ok {
		s.assertf("had at least one admission to reason about", false, "no admissions recorded")
		return s
	}

	status, retryAfter, hadHeader := pingRetryAfter(lb, "acme-corp")
	s.assertf("a rate-limited request returns 429", status == 429, "got HTTP %d", status)
	s.assertf("429 carries a Retry-After header", hadHeader,
		"header present=%v, value=%ds", hadHeader, retryAfter)
	if !hadHeader {
		return s
	}

	// The oldest retained admission expires at oldest+W, so that is when a slot
	// frees. Compare the advertised value against that, allowing 1s for the
	// header's integer-second rounding.
	expected := time.Until(oldest.Add(window).Add(-dbLocalSkew))
	s.extra = append(s.extra, fmt.Sprintf("Retry-After advertised %ds; oldest admission frees a slot in ~%s",
		retryAfter, expected.Round(100*time.Millisecond)))

	s.assertf("Retry-After is within [1, window]",
		retryAfter >= 1 && time.Duration(retryAfter)*time.Second <= window,
		"advertised %ds, window %s", retryAfter, window)

	drift := time.Duration(retryAfter)*time.Second - expected
	if drift < 0 {
		drift = -drift
	}
	s.assertf("Retry-After is consistent with the oldest retained admission",
		drift <= 1500*time.Millisecond,
		"advertised %ds vs computed %s (drift %s; 1s of that is integer-second rounding)",
		retryAfter, expected.Round(100*time.Millisecond), drift.Round(100*time.Millisecond))

	// A client that obeys the header must succeed. If the header lies, an honest
	// client is punished for complying.
	time.Sleep(time.Duration(retryAfter)*time.Second + 300*time.Millisecond)
	r := ping(lb, "acme-corp")
	s.assertf("HONOURING Retry-After succeeds",
		r.status == 200, "retry after waiting %ds returned HTTP %d", retryAfter, r.status)

	return s
}

// dbLocalSkew is set once per run so Retry-After arithmetic compares like with
// like. Database timestamps and local sleeps otherwise differ by the clock
// offset between this machine and Postgres.
var dbLocalSkew time.Duration

// ---------------------------------------------------------------------------
// D. Northwind-style override
// ---------------------------------------------------------------------------

// scenarioOverride verifies the time-bounded override at four instants using the
// deterministic ?at= mechanism, and confirms with LIVE traffic that customers
// currently outside their window (or past expiry) are held to the contracted
// limit.
//
// The override number itself is illustrative and unapproved. This scenario
// verifies the MECHANISM, never the commercial value.
func scenarioOverride(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "override-window",
		proves: "A time-bounded override applies only inside its window and only before expiry; outside either, the contracted limit governs.",
	}

	nw, err := customerConfig("northwind-demo")
	if err != nil {
		s.assertf("read northwind-demo config", false, "%v", err)
		return s
	}
	s.extra = append(s.extra, fmt.Sprintf(
		"northwind-demo: contracted=%d override=%d illustrative=%v approved_by=%q expires=%s window=%s-%s UTC",
		nw.Contracted, nw.OverrideLimit, nw.Illustrative, nw.ApprovedBy, nw.ExpiresAt, nw.WindowStart, nw.WindowEnd))

	s.assertf("the override limit is flagged ILLUSTRATIVE, not an approved value",
		nw.Illustrative && nw.ApprovedBy == "PENDING_COMMERCIAL_APPROVAL",
		"illustrative=%v approved_by=%q — engineering must not present this as an agreed commercial number",
		nw.Illustrative, nw.ApprovedBy)

	// Four instants, evaluated deterministically against the authoritative rules.
	day := strings.Split(nw.ExpiresAt, "T")[0]
	cases := []struct {
		label string
		at    string
		want  int
		live  bool
	}{
		{"before the batch window (01:00 UTC)", "2026-09-01T01:00:00Z", nw.Contracted, false},
		{"during the window, before expiry (03:00 UTC)", "2026-09-01T03:00:00Z", nw.OverrideLimit, false},
		{"after the window (12:00 UTC)", "2026-09-01T12:00:00Z", nw.Contracted, false},
		{"after expiry, inside the window (" + day + " +1y, 03:00)", "2028-03-01T03:00:00Z", nw.Contracted, false},
	}
	for _, c := range cases {
		got, active, err := resolveAt("northwind-demo", c.at)
		if err != nil {
			s.assertf(c.label, false, "%v", err)
			continue
		}
		s.assertf("OVERRIDE "+c.label,
			got == c.want,
			"effective limit %d (override_active=%v), want %d", got, active, c.want)
	}

	// Live traffic: northwind-demo is outside its 02:00-04:00 window at any
	// normal working hour, so real requests must be held to the contracted limit.
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}
	live := runConcurrentCapped(evenPlan(nw.Contracted*2, nodes), "northwind-demo", 300)
	peak := live.rollingMax(window)
	s.extra = append(s.extra, "live traffic (outside batch window): "+live.summary())
	s.assertf("LIVE: outside its window, northwind-demo is held to the contracted limit",
		peak == nw.Contracted,
		"peak %d, want %d (contracted)", peak, nw.Contracted)

	// hooli carries a deliberately lapsed override; live traffic must see the
	// contracted limit, proving expiry is enforced by the service rather than by
	// a calendar reminder.
	if h, err := customerConfig("hooli"); err == nil {
		if err := resetState(); err == nil {
			liveH := runConcurrentCapped(evenPlan(h.Contracted*2, nodes), "hooli", 300)
			peakH := liveH.rollingMax(window)
			s.extra = append(s.extra, fmt.Sprintf("live traffic (hooli, lapsed override expiring %s): %s",
				h.ExpiresAt, liveH.summary()))
			s.assertf("LIVE: a lapsed override is not applied",
				peakH == h.Contracted,
				"peak %d, want %d (contracted); the expired override must not raise the limit", peakH, h.Contracted)
		}
	}

	s.offered = live.offered
	s.admitted = live.admitted
	s.rejected = live.rejected
	return s
}

// ---------------------------------------------------------------------------
// E. Fail-closed when Postgres is unavailable
// ---------------------------------------------------------------------------

// scenarioFailClosed stops the shared state store and checks that the service
// refuses traffic rather than guessing.
//
// The distinction that matters: 503 says "we could not count", 429 says "you
// exceeded your quota". Returning 429 here would be a lie to the customer and
// would corrupt any downstream analysis of quota behaviour.
func scenarioFailClosed(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "fail-closed",
		proves: "With the shared store unavailable, requests are refused with 503 (not 429) and never falsely admitted; service recovers when the store returns.",
	}

	if err := resetState(); err != nil {
		fatalf("%v", err)
	}
	before := runPaced(evenPlan(20, []target{lb}), "acme-corp", 5)
	s.extra = append(s.extra, "before stopping postgres: "+before.summary())
	s.assertf("baseline: traffic is being admitted before the outage",
		before.admitted == 20, "admitted %d of 20", before.admitted)

	if out, err := runCompose(composeStop, servicePostgres); err != nil {
		s.assertf("stop the state store", false, "%s: %v (%s)",
			describeCompose(composeStop, servicePostgres), err, out)
		return s
	}
	s.extra = append(s.extra, "stopped postgres via: "+describeCompose(composeStop, servicePostgres))
	time.Sleep(2 * time.Second)

	during := runPaced(evenPlan(30, []target{lb}), "acme-corp", 5)
	s.extra = append(s.extra, "during outage: "+during.summary()+"  statuses: "+during.statusHistogram())
	if len(during.errs) > 0 {
		s.extra = append(s.extra, "sample error: "+during.errs[0])
	}

	s.assertf("FAIL CLOSED: nothing was admitted while the store was down",
		during.admitted == 0, "%d requests admitted with no state store", during.admitted)
	s.assertf("NOT MISLABELLED: no 429s during the outage",
		during.byStatus[429] == 0,
		"%d requests got 429; a quota rejection would be a lie when the real cause is that we could not count",
		during.byStatus[429])
	s.assertf("503 is the response used for an unavailable store",
		during.byStatus[503] > 0,
		"saw %d x 503 (statuses: %s)", during.byStatus[503], during.statusHistogram())

	// Retry-After on a 503 should be present and short: the client should come
	// back soon, because the outage is not a quota condition with a known
	// expiry.
	if status, ra, ok := pingRetryAfter(lb, "acme-corp"); status == 503 {
		s.assertf("503 carries a short Retry-After",
			ok && ra >= 1 && ra <= 30, "Retry-After present=%v value=%ds", ok, ra)
	}

	if out, err := runCompose(composeStart, servicePostgres); err != nil {
		s.extra = append(s.extra, fmt.Sprintf("WARNING: could not restart postgres (%s): %v (%s)",
			describeCompose(composeStart, servicePostgres), err, out))
		return s
	}
	s.extra = append(s.extra, "restarted postgres via: "+describeCompose(composeStart, servicePostgres))

	// Wait for recovery. database/sql reopens pooled connections on its own.
	deadline := time.Now().Add(60 * time.Second)
	recovered := false
	recoveryStart := time.Now()
	var recoveryTook time.Duration
	for time.Now().Before(deadline) {
		if r := ping(lb, "acme-corp"); r.status == 200 || r.status == 429 {
			recovered = true
			recoveryTook = time.Since(recoveryStart)
			break
		}
		time.Sleep(time.Second)
	}
	if recovered {
		s.assertf("RECOVERY: the service serves again once the store returns",
			true, "recovered %s after the store came back, with no restart of the app nodes",
			recoveryTook.Round(100*time.Millisecond))
	} else {
		s.assertf("RECOVERY: the service serves again once the store returns",
			false, "no successful decision within 60s of restarting postgres")
	}

	s.offered = before.offered + during.offered
	s.admitted = before.admitted + during.admitted
	s.rejected = before.rejected + during.rejected
	return s
}
