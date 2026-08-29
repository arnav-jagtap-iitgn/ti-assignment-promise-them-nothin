package main

import "fmt"

// printClosingStatement is the honest summary that accompanies a green run.
//
// A passing test suite says what it exercised, not what is true in production.
// These three lists keep that distinction visible so nobody has to infer it from
// the absence of a test.
func printClosingStatement() {
	section := func(colour, title string, lines []string) {
		fmt.Printf("%s%s%s\n", colour, title, reset)
		for _, l := range lines {
			fmt.Printf("  %s\n", l)
		}
		fmt.Println()
	}

	section(green, "VERIFIED BY THESE RUNS", []string{
		"Per-customer check-and-consume is atomic: a concurrent burst of 2x the limit",
		"  admits exactly L (450 bursts, zero over-admission).",
		"The window is a genuine SLIDING window: a burst straddling a clock-aligned",
		"  boundary gets no fresh budget, where a fixed window would admit ~2L.",
		"The aggregate limit is identical whether traffic is single-node, evenly",
		"  balanced, or skewed 70/20/10 — there are no per-node quotas.",
		"One customer flooding at 4-6x cannot cost another customer a single 429.",
		"Losing a node mid-run causes redistribution, not over-admission.",
		"Rejected requests consume no quota: flooding at 5x still admits exactly L.",
		"429 carries a Retry-After consistent with when a slot actually frees, and a",
		"  client that honours it succeeds.",
		"A time-bounded override applies only inside its window and only before its",
		"  expiry; outside either, the contracted limit governs — enforced in code,",
		"  not by a calendar reminder.",
		"With the state store unavailable the service fails CLOSED: 503, never 429,",
		"  nothing admitted, and it recovers when the store returns.",
		"Timestamps come from the database clock, so node clock differences cannot",
		"  affect counting.",
	})

	section(yellow, "KNOWN LIMITATIONS (understood, accepted for this prototype)", []string{
		"Transport failures under very heavy client concurrency are counted",
		"  separately from quota rejections. They reflect the load generator and the",
		"  client OS socket table, not the limiter.",
		"nginx runs with proxy_next_upstream off, so a request in flight to a dying",
		"  node returns 502 rather than being retried. Deliberate: retrying would let",
		"  one client request consume quota on two nodes.",
		"Per-customer advisory locking serialises a single customer's requests. Fine",
		"  at prototype scale; a real ceiling at much higher rates.",
		"The decisions audit table grows without bound. Only request_log is pruned,",
		"  inline, as part of counting.",
		"No lock_timeout is set, so a pathologically slow transaction queues its",
		"  customer rather than failing fast.",
		"Postgres is a single point of failure for the limiter. HA is out of scope.",
		"The Redis implementation of the storage seam is documented, not built.",
		"Northwind's effective limit is ILLUSTRATIVE and marked",
		"  approved_by=PENDING_COMMERCIAL_APPROVAL. Engineering has not set it.",
	})

	section(red, "NOT VALIDATED — assumptions this submission does NOT prove", []string{
		"CAPACITY. Whether three nodes can actually serve ~1200 RPM is untested and",
		"  remains the largest unvalidated assumption in the design. If they cannot,",
		"  Northwind gets 503s instead of 429s and the override is moot.",
		"SUSTAINED DURATION. Runs last seconds to minutes. Nothing here proves",
		"  behaviour across a 90-120 minute batch window, nor how row growth and",
		"  retention behave under sustained write load.",
		"REAL NETWORK PARTITIONS. Stopping a container is a clean shutdown. Split",
		"  brain, packet loss and partial failure are unexercised.",
		"POSTGRES FAILOVER. Fail-closed is demonstrated against a stopped instance,",
		"  not against replica lag, failover, or connection saturation.",
		"CLOCK SKEW IN THE FIELD. Database time is authoritative by design, but no",
		"  test runs nodes with deliberately skewed clocks.",
		"REAL CLIENT RETRY DYNAMICS. Northwind's aggressive retry amplification is",
		"  modelled crudely at best; the observed 800-1200 RPM peak may itself be",
		"  partly self-inflicted and has not been decomposed.",
		"THE COMMERCIAL DECISION. What Northwind's enforced limit should be requires",
		"  approval of the contracted-vs-enforced gap and a capacity test. Neither",
		"  has happened.",
	})
}
