package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	green  = "\033[32m"
	red    = "\033[31m"
	dim    = "\033[2m"
	yellow = "\033[33m"
	reset  = "\033[0m"
)

func main() {
	skipKill := flag.Bool("skip-kill", false, "skip the node-kill scenario (useful when docker is not driving the stack)")
	only := flag.String("only", "", "run a single scenario by name")
	windowSec := flag.Int("window", 60, "the limiter's trailing window in seconds; must match WINDOW_SECONDS in docker-compose.yml")
	timeout := flag.Duration("timeout", 15*time.Second, "per-request HTTP timeout; lower it to deliberately induce transport failures")
	suite := flag.String("suite", "m5", "which scenarios to run: m5, m6 or all")
	showReport := flag.Bool("report", false, "print the closing statement of what is and is not verified")
	flag.Parse()

	clientTimeout = *timeout
	client.Timeout = clientTimeout

	window := time.Duration(*windowSec) * time.Second

	fmt.Println()
	title := map[string]string{"m5": "M5 multi-node verification", "m6": "M6 final verification", "all": "M5 + M6 full verification"}[*suite]
	fmt.Println(title)
	fmt.Println(strings.Repeat("=", len(title)))
	fmt.Println()

	limit, err := effectiveLimit("acme-corp")
	if err != nil {
		fatalf("could not read the limit for acme-corp: %v\n"+
			"  Is the stack up?  docker compose up -d --wait", err)
	}
	victimLimit, err := effectiveLimit("globex")
	if err != nil {
		fatalf("could not read the limit for globex: %v", err)
	}
	if limit != victimLimit {
		fatalf("this run assumes acme-corp and globex share a tier; got %d and %d", limit, victimLimit)
	}
	if off, _, err := dbClockOffset("globex"); err == nil {
		dbLocalSkew = off
	}

	fmt.Printf("limit under test: L = %d (read from config, not hardcoded)\n", limit)
	fmt.Printf("trailing window: W = %s (pass -window to match WINDOW_SECONDS)\n", window)
	fmt.Printf("admissions are counted from HTTP status codes observed by this program,\n")
	fmt.Printf("never from a counter reported by the service. The instant of each\n")
	fmt.Printf("admission is read from the database clock the limiter itself used.\n")
	fmt.Printf("assertions are on the PEAK in any trailing window, never on a lifetime total.\n\n")

	type runner struct {
		name string
		fn   func(int, time.Duration) *scenario
	}
	all := map[string][]runner{
		"m5": {
			{"distributed-limit", scenarioDistributedLimit},
			{"concurrent-burst-2L", scenarioConcurrentBurst},
			{"distribution-independence", scenarioDistributionIndependence},
			{"multi-node-isolation", scenarioMultiNodeIsolation},
		},
		"m6": {
			{"stress-burst", scenarioStress},
			{"override-window", scenarioOverride},
			{"retry-after", scenarioRetryAfter},
			{"sliding-window-boundary", scenarioWindowBoundary},
		},
	}

	var runners []runner
	switch *suite {
	case "m5":
		runners = all["m5"]
		if !*skipKill {
			runners = append(runners, runner{"node-kill", scenarioNodeKill})
		}
	case "m6":
		runners = all["m6"]
		if !*skipKill {
			runners = append(runners, runner{"fail-closed", scenarioFailClosed})
		}
	case "all":
		runners = append(append([]runner{}, all["m5"]...), all["m6"]...)
		if !*skipKill {
			runners = append(runners, runner{"node-kill", scenarioNodeKill}, runner{"fail-closed", scenarioFailClosed})
		}
	default:
		fatalf("unknown -suite %q (want m5, m6 or all)", *suite)
	}

	failures := 0
	ran := 0
	for _, r := range runners {
		if *only != "" && *only != r.name {
			continue
		}
		ran++
		s := r.fn(limit, window)
		report(s)
		if !s.ok() {
			failures++
		}
	}

	if ran == 0 {
		fatalf("no scenario matched -only=%q", *only)
	}

	fmt.Println(strings.Repeat("=", 74))
	label := strings.ToUpper(*suite)
	if failures == 0 {
		fmt.Printf("%s%s VERIFIED%s — %d scenario(s) passed.\n", green, label, reset, ran)
		if *skipKill {
			fmt.Println("(disruptive scenarios were skipped)")
		}
	} else {
		fmt.Printf("%s%s FAILED%s — %d of %d scenario(s) failed.\n", red, label, reset, failures, ran)
	}
	fmt.Println()

	if *showReport {
		printClosingStatement()
	}
	if failures != 0 {
		os.Exit(1)
	}
	os.Exit(0)
}

func report(s *scenario) {
	fmt.Printf("%s\n", strings.Repeat("-", 74))
	fmt.Printf("SCENARIO  %s\n", s.name)
	fmt.Printf("%s  proves: %s%s\n", dim, s.proves, reset)
	fmt.Println()
	fmt.Printf("  offered=%d  admitted=%d  rejected=%d\n", s.offered, s.admitted, s.rejected)
	for _, e := range s.extra {
		fmt.Printf("  %s\n", e)
	}
	fmt.Println()
	for _, c := range s.checks {
		if c.passed {
			fmt.Printf("  %sPASS%s  %s  (%s)\n", green, reset, c.label, c.detail)
		} else {
			fmt.Printf("  %sFAIL%s  %s  (%s)\n", red, reset, c.label, c.detail)
		}
	}
	fmt.Println()
}
