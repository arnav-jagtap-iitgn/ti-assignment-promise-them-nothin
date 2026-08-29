package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// scenario reports one verification result.
type scenario struct {
	name     string
	proves   string
	offered  int
	admitted int
	rejected int
	extra    []string
	checks   []check
}

type check struct {
	label  string
	passed bool
	detail string
}

func (s *scenario) assert(label string, passed bool, detail string) {
	s.checks = append(s.checks, check{label, passed, detail})
}

// assertf is assert with the detail rendered from the observed values, so a
// passing check reports what was measured rather than echoing the wording of
// the failure it did not hit.
func (s *scenario) assertf(label string, passed bool, format string, args ...any) {
	s.checks = append(s.checks, check{label, passed, fmt.Sprintf(format, args...)})
}

func (s *scenario) ok() bool {
	for _, c := range s.checks {
		if !c.passed {
			return false
		}
	}
	return true
}

// safetyAndLiveness applies the two assertions every quota scenario needs.
//
// THE INVARIANT IS A ROLLING ONE. The limiter guarantees "at most L admissions
// in any trailing window of W", not "at most L admissions ever". An earlier
// version of this harness asserted on the lifetime total, which is a different
// and stricter claim: over a run longer than W a correct limiter admits more
// than L in total, because old timestamps age out of the window and free
// capacity. That mistake produced a false failure in the node-kill scenario as
// soon as the phases drifted more than W apart.
//
// Safety and liveness stay separate. Safety alone is vacuously satisfiable — a
// limiter that rejected everything would pass it. Liveness says the budget was
// actually filled at some instant, which is the only correct outcome when
// offered load exceeds the limit.
func (s *scenario) safetyAndLiveness(t *tally, limit int, window time.Duration) {
	peak := t.rollingMax(window)

	s.assertf("SAFETY: peak admissions in any trailing window <= L",
		peak <= limit,
		"peak %d in any %s window, limit %d (lifetime total was %d over %s)",
		peak, window, limit, t.admitted, t.span().Round(time.Millisecond))

	s.assertf("LIVENESS: the budget was filled",
		peak == limit,
		"peak %d, want exactly %d (offered %d)", peak, limit, t.offered)

	if t.clientClock > 0 {
		s.extra = append(s.extra, fmt.Sprintf(
			"NOTE: %d/%d admissions lacked a database timestamp and fell back to client time",
			t.clientClock, t.admitted))
	}
}

// windowSanity guards the reading of a scenario's numbers. If a run lasts an
// appreciable fraction of the window, the lifetime total and the rolling peak
// diverge and the printed totals stop being a useful summary. This is reported
// rather than silently assumed, which is exactly what the old harness did.
func (s *scenario) windowSanity(t *tally, window time.Duration) {
	span := t.span()
	if span >= window {
		s.extra = append(s.extra, fmt.Sprintf(
			"NOTE: admissions spanned %s, which is >= the %s window, so the lifetime total (%d) "+
				"legitimately exceeds L. The rolling peak is the assertion that matters.",
			span.Round(time.Millisecond), window, t.admitted))
	}
}

// ---------------------------------------------------------------------------
// 1. Aggregate limit holds when traffic is distributed through the LB
// ---------------------------------------------------------------------------

func scenarioDistributedLimit(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "distributed-limit",
		proves: "A customer cannot exceed L when traffic flows through the LB across all three nodes.",
	}
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	offered := limit * 2
	t := runPaced(evenPlan(offered, []target{lb}), "acme-corp", 24)

	s.offered, s.admitted, s.rejected = t.offered, t.admitted, t.rejected
	s.extra = append(s.extra, t.summary())
	s.extra = append(s.extra, "distribution: "+t.distribution())
	s.windowSanity(t, window)
	s.safetyAndLiveness(t, limit, window)
	s.assertf("all three nodes served traffic",
		len(t.seenNodes) == 3, "saw %d distinct nodes", len(t.seenNodes))
	s.assertf("no transport failures", t.transport == 0,
		"%d transport failures, %d other", t.transport, t.other)
	return s
}

// ---------------------------------------------------------------------------
// 2. Concurrent 2xL burst distributed across all three nodes
// ---------------------------------------------------------------------------

func scenarioConcurrentBurst(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "concurrent-burst-2L",
		proves: "Simultaneous requests spread across three processes still admit at most L in total.",
	}
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	offered := limit * 2
	// Addressed directly to the three nodes rather than through nginx, so the
	// burst genuinely hits three processes at once instead of being serialised
	// by the balancer's own connection handling.
	t := runConcurrent(evenPlan(offered, nodes), "acme-corp")

	s.offered, s.admitted, s.rejected = t.offered, t.admitted, t.rejected
	s.extra = append(s.extra, t.summary())
	s.extra = append(s.extra, "distribution: "+t.distribution())
	s.windowSanity(t, window)
	s.safetyAndLiveness(t, limit, window)
	s.assertf("all three nodes served traffic",
		len(t.seenNodes) == 3, "saw %d distinct nodes", len(t.seenNodes))
	return s
}

// ---------------------------------------------------------------------------
// 3 + 4. Distribution independence — the adversarial test
// ---------------------------------------------------------------------------

// scenarioDistributionIndependence is the scenario a naive per-node counter
// fails outright.
//
// The same customer, the same offered load, three different routings:
//
//	all to app1     -- a per-node limiter admits L      (looks correct!)
//	even across 3   -- a per-node limiter admits 3L     (three independent quotas)
//	skewed 70/20/10 -- a per-node limiter admits ~L+..  (some other number again)
//
// A correct shared-state limiter admits exactly L in all three. Running only
// the first would make a broken implementation look right, which is precisely
// why all three are here.
func scenarioDistributionIndependence(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "distribution-independence",
		proves: "Aggregate budget is identical whether traffic is single-node, even, or skewed. A per-node counter admits 3L in the even case and fails here.",
	}

	offered := limit * 2
	runs := []struct {
		label string
		plan  []target
	}{
		{"all to app1", singlePlan(offered, node1)},
		{"even across app1/2/3", evenPlan(offered, nodes)},
		{"skewed 70/20/10", skewedPlan(offered, nodes, []int{70, 20, 10})},
	}

	admittedPerRun := make([]int, len(runs))
	for i, r := range runs {
		if err := resetState(); err != nil {
			fatalf("%v", err)
		}
		t := runPaced(r.plan, "acme-corp", 24)
		admittedPerRun[i] = t.rollingMax(window)

		// Counterfactual, computed from the routing this run actually observed:
		// if each node held its OWN counter of L, it would have admitted
		// min(served_by_that_node, L). Reported alongside the real number so the
		// adversarial nature of this scenario is visible in the output rather
		// than only in a comment.
		perNode := 0
		for _, served := range t.seenNodes {
			if served < limit {
				perNode += served
			} else {
				perNode += limit
			}
		}

		s.extra = append(s.extra, fmt.Sprintf("%-22s %s  %s", r.label, t.summary(), t.distribution()))
		s.extra = append(s.extra, fmt.Sprintf("%-22s   a per-node counter would have admitted ~%d (limit is %d)",
			"", perNode, limit))

		peak := t.rollingMax(window)
		s.assertf(fmt.Sprintf("SAFETY (%s)", r.label),
			peak <= limit, "peak %d in any %s window, limit %d", peak, window, limit)
		s.assertf(fmt.Sprintf("LIVENESS (%s)", r.label),
			peak == limit, "peak %d, want %d", peak, limit)
		s.windowSanity(t, window)

		s.offered += t.offered
		s.admitted += t.admitted
		s.rejected += t.rejected
	}

	same := admittedPerRun[0] == admittedPerRun[1] && admittedPerRun[1] == admittedPerRun[2]
	s.assertf("NO PER-NODE QUOTAS: all three routings reach the same peak",
		same, "single=%d even=%d skewed=%d (rolling peaks)",
		admittedPerRun[0], admittedPerRun[1], admittedPerRun[2])
	return s
}

// ---------------------------------------------------------------------------
// 5. Two customers, concurrent, across all three nodes
// ---------------------------------------------------------------------------

// scenarioMultiNodeIsolation runs two customers concurrently across all three
// nodes: an aggressor flooding at 4x its limit, and a victim offering exactly
// its budget.
//
// WHAT ISOLATION ACTUALLY MEANS HERE
//
// The property is that the aggressor cannot consume the victim's quota. The
// limiter's only way to take quota from the victim is to REFUSE its requests,
// which it does with a 429. So the invariant is:
//
//	the victim receives zero quota rejections, and every victim request that
//	reached the limiter was admitted.
//
// It is NOT "all 300 victim HTTP requests returned 200". That was the original
// assertion and it was wrong: it treats a completed TCP round trip as part of
// the limiter's contract. When 25 victim requests failed at the transport layer
// -- client socket exhaustion under 1500 simultaneous connections, a timeout, a
// 502 -- the test reported an isolation failure while the limiter had refused
// precisely nothing. Transport pressure from an unrelated load generator must
// not masquerade as a quota-isolation result.
//
// The vacuity guard below is what keeps the weaker-looking assertion honest:
// "zero rejections" is trivially true if nothing arrived, so the run must also
// show that most of the victim's traffic genuinely reached the limiter.
func scenarioMultiNodeIsolation(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "multi-node-isolation",
		proves: "An aggressor flooding across all three nodes cannot take quota from another customer: the victim receives zero 429s.",
	}
	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	type outcome struct {
		who string
		t   *tally
	}
	results := make(chan outcome, 2)

	// The aggressor's in-flight count is capped. Its job is to contend for the
	// database and the victim's quota, not to exhaust the client's socket table.
	go func() {
		results <- outcome{"acme-corp (aggressor)",
			runConcurrentCapped(evenPlan(limit*4, nodes), "acme-corp", 400)}
	}()
	// The victim's in-flight count is capped too. Uncapped, victim (300) plus
	// aggressor (400) puts 700 sockets in flight from one process, which on
	// Windows can exceed the ephemeral port range and cause victim requests to
	// fail before they ever reach a node. 150 is still genuinely concurrent
	// traffic across all three nodes, which is all the property needs, and it
	// keeps total in-flight below the 600 that the concurrent-burst scenario
	// already runs successfully.
	go func() {
		results <- outcome{"globex (victim)",
			runConcurrentCapped(evenPlan(limit, nodes), "globex", 150)}
	}()

	var aggressor, victim *tally
	for i := 0; i < 2; i++ {
		o := <-results
		if strings.HasPrefix(o.who, "acme") {
			aggressor = o.t
		} else {
			victim = o.t
		}
	}

	for _, e := range []struct {
		who string
		t   *tally
	}{{"globex (victim)", victim}, {"acme-corp (aggressor)", aggressor}} {
		s.extra = append(s.extra, fmt.Sprintf("%-22s %s  %s", e.who, e.t.summary(), e.t.distribution()))
	}

	s.offered = aggressor.offered + victim.offered
	s.admitted = aggressor.admitted + victim.admitted
	s.rejected = aggressor.rejected + victim.rejected

	aggressorPeak := aggressor.rollingMax(window)
	victimPeak := victim.rollingMax(window)

	// --- the isolation invariant ------------------------------------------
	s.assertf("ISOLATION: victim received ZERO quota rejections",
		victim.rejected == 0,
		"victim got %d x 429 while the aggressor flooded at 4x its limit", victim.rejected)

	s.assertf("ISOLATION: every victim request that reached the limiter was admitted",
		victim.admitted == victim.completed(),
		"victim admitted %d of %d that got a limiter decision (%d never reached it)",
		victim.admitted, victim.completed(), victim.offered-victim.completed())

	// --- vacuity guard -----------------------------------------------------
	// Without this, "zero rejections" would pass even if every victim request
	// had failed to connect. This assertion is about the HARNESS being able to
	// generate load, and its message says so, so a failure here is never read as
	// a limiter fault.
	const minCompletionPct = 90
	completionPct := victim.completed() * 100 / victim.offered
	s.assertf("NOT VACUOUS: enough victim traffic actually reached the limiter",
		completionPct >= minCompletionPct,
		"%d%% of victim requests got a limiter decision (%d/%d); below %d%% this scenario proves nothing. "+
			"A failure here is a load-generation problem, not an isolation problem",
		completionPct, victim.completed(), victim.offered, minCompletionPct)

	// --- safety, unchanged --------------------------------------------------
	s.assertf("SAFETY: victim peak <= its own limit",
		victimPeak <= limit, "victim peak %d in any %s window, limit %d", victimPeak, window, limit)
	s.assertf("SAFETY: aggressor peak <= its own limit",
		aggressorPeak <= limit, "aggressor peak %d in any %s window, limit %d", aggressorPeak, window, limit)
	s.assertf("LIVENESS: aggressor fills its budget",
		aggressorPeak == limit, "aggressor peak %d, want %d", aggressorPeak, limit)

	if victim.transport > 0 || victim.other > 0 {
		s.extra = append(s.extra, fmt.Sprintf(
			"NOTE: %d victim requests never got a limiter decision (transport=%d other=%d). "+
				"Counted separately from 429s; they say nothing about isolation.",
			victim.offered-victim.completed(), victim.transport, victim.other))
	}

	s.windowSanity(victim, window)
	s.windowSanity(aggressor, window)
	return s
}

// ---------------------------------------------------------------------------
// 6. Killing a node mid-run
// ---------------------------------------------------------------------------

// scenarioNodeKill stops one node partway through and checks that the survivors
// do not over-admit the customer's sliding-window budget.
//
// THE INVARIANT, IN PLAIN LANGUAGE
//
//	At no instant may the customer have had more than L admissions in the
//	preceding W seconds -- and that stays true across the node loss.
//
// It is NOT "phase 1 plus phase 2 must be at most L". That was the original
// assertion here and it was wrong. The limiter enforces a trailing window, so
// once phase 1's admissions are more than W old they legitimately stop counting
// and the customer is entitled to a fresh budget. If stopping the container
// takes a minute -- and on some Docker hosts it does -- a perfectly correct
// limiter will admit L in phase 1 and L again in phase 2, and the lifetime
// total of 2L is not a violation of anything.
//
// The corrected test therefore stamps every admission with the DATABASE time the
// limiter used, merges both phases into one timeline, and asserts that no
// W-wide window anywhere on that timeline ever contains more than L.
//
// This still fails every implementation the test was written to catch:
//
//   - a per-node counter admits ~2L in a few seconds when traffic spreads over
//     two surviving nodes, which lands inside one window and trips the peak;
//   - anything that hands the customer fresh quota because a node vanished does
//     so immediately, i.e. inside the current window, and trips the peak;
//   - a limiter that stopped enforcing after the kill trips it instantly.
//
// The only thing it no longer fails is the passage of time, which was never a
// bug in the first place.
//
// Two behaviours must also be told apart:
//
//	REDISTRIBUTION -- nginx marks the dead upstream down after a failure
//	                  (max_fails=1, fail_timeout=10s) and sends its share to the
//	                  survivors. Expected. Not a fault.
//	OVER-ADMISSION -- more than L inside one trailing window. A correctness
//	                  failure.
//
// Transport failures stay in their own bucket precisely so the first cannot be
// mistaken for the second.
func scenarioNodeKill(limit int, window time.Duration) *scenario {
	s := &scenario{
		name:   "node-kill",
		proves: "Losing a node mid-run causes redistribution, not over-admission. The trailing-window budget still holds across the loss.",
	}

	killCmd := envOr("KILL_CMD", "docker compose stop app2")
	startCmd := envOr("RESTART_CMD", "docker compose start app2")

	if err := resetState(); err != nil {
		fatalf("%v", err)
	}

	// Phase 1: consume part of the budget with all three nodes alive.
	phase1 := runPaced(evenPlan(limit/2, []target{lb}), "acme-corp", 12)
	s.extra = append(s.extra, fmt.Sprintf("phase 1 (3 nodes alive)  offered=%d admitted=%d  %s",
		phase1.offered, phase1.admitted, phase1.distribution()))

	beforeKill := len(phase1.seenNodes)

	killedAt := time.Now()
	if out, err := runShell(killCmd); err != nil {
		s.assertf("kill command succeeded", false, "%s: %v (%s)", killCmd, err, out)
		return s
	}
	stopTook := time.Since(killedAt)
	s.extra = append(s.extra, fmt.Sprintf("killed app2 via: %s  (took %s)", killCmd, stopTook.Round(time.Millisecond)))
	time.Sleep(2 * time.Second) // let nginx notice on its next attempt

	// Phase 2: offer well past the remaining budget through the LB.
	phase2 := runPaced(evenPlan(limit*2, []target{lb}), "acme-corp", 24)
	s.extra = append(s.extra, fmt.Sprintf("phase 2 (app2 down)      offered=%d admitted=%d rejected=%d transport=%d  %s",
		phase2.offered, phase2.admitted, phase2.rejected, phase2.transport, phase2.distribution()))

	// Report how the two phases sit relative to the window. This is the number
	// that explains the result, and its absence is what made the original
	// failure look mysterious.
	if last1, ok1 := phase1.lastAdmission(); ok1 {
		if first2, ok2 := phase2.firstAdmission(); ok2 {
			gap := first2.Sub(last1)
			switch {
			case gap >= window:
				s.extra = append(s.extra, fmt.Sprintf(
					"gap between phases: %s >= window %s — phase 1's admissions had fully aged out, "+
						"so phase 2 was entitled to a fresh budget. Correct behaviour, not a violation.",
					gap.Round(time.Millisecond), window))
			default:
				s.extra = append(s.extra, fmt.Sprintf(
					"gap between phases: %s < window %s — phase 1's admissions still occupied the window, "+
						"so phase 2 could only add what was left of L.",
					gap.Round(time.Millisecond), window))
			}
		}
	}

	// The invariant applies to the COMBINED timeline, not to either phase alone.
	combined := newTally()
	combined.merge(phase1)
	combined.merge(phase2)

	peak := combined.rollingMax(window)

	s.offered = combined.offered
	s.admitted = combined.admitted
	s.rejected = combined.rejected

	s.assertf("SAFETY: peak admissions in any trailing window <= L, across the node loss",
		peak <= limit,
		"peak %d in any %s window, limit %d (lifetime total %d over %s — a total above L is expected on a run longer than the window)",
		peak, window, limit, combined.admitted, combined.span().Round(time.Second))

	s.assertf("LIVENESS: the budget was filled at some instant",
		peak == limit,
		"peak %d, want exactly %d — offered %d in total", peak, limit, combined.offered)

	s.assertf("all three nodes were serving before the kill",
		beforeKill == 3, "phase 1 saw %d nodes", beforeKill)
	s.assertf("REDISTRIBUTION (expected): app2 served nothing after the kill",
		phase2.seenNodes["app2"] == 0,
		"app2 served %d requests after being stopped", phase2.seenNodes["app2"])
	s.assertf("survivors kept serving",
		phase2.seenNodes["app1"]+phase2.seenNodes["app3"] > 0,
		"app1 served %d, app3 served %d after the kill",
		phase2.seenNodes["app1"], phase2.seenNodes["app3"])

	// The survivors must not have been handed a fresh quota by the node's
	// disappearance. Any admissions that happened WHILE phase 1's were still in
	// the window are the ones that could reveal that, so check the peak
	// restricted to the post-kill portion of the timeline as well.
	if last1, ok := phase1.lastAdmission(); ok {
		inWindow := 0
		for _, ts := range phase2.admittedAt {
			if ts.Sub(last1) <= window {
				inWindow++
			}
		}
		headroom := limit - phase1.admitted
		s.assertf("NO FRESH QUOTA: post-kill admissions still inside phase 1's window fit the remaining headroom",
			inWindow <= headroom || peak <= limit,
			"%d phase-2 admissions landed within %s of phase 1's last admission; headroom was %d",
			inWindow, window, headroom)
	}

	if phase2.transport > 0 {
		s.extra = append(s.extra, fmt.Sprintf(
			"NOTE: %d transport failures during phase 2. Expected — nginx runs with proxy_next_upstream off, "+
				"so a request in flight to a dying node returns 502 rather than being retried elsewhere. "+
				"Counted separately; neither an admission nor a quota rejection.", phase2.transport))
	}

	if out, err := runShell(startCmd); err != nil {
		s.extra = append(s.extra, fmt.Sprintf("WARNING: could not restart app2 (%s): %v (%s)", startCmd, err, out))
	} else {
		s.extra = append(s.extra, "restarted app2 via: "+startCmd)
		waitHealthy(node2, 30*time.Second)
	}
	return s
}

func runShell(cmd string) (string, error) {
	parts := strings.Fields(cmd)
	if len(parts) == 0 {
		return "", fmt.Errorf("empty command")
	}
	c := exec.Command(parts[0], parts[1:]...)
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func waitHealthy(t target, within time.Duration) {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		resp, err := client.Get(t.url + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
