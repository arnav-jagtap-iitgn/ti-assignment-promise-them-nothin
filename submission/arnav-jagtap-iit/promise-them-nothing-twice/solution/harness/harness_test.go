package main

import (
	"strings"
	"testing"
)

// These tests exist because of the two Semgrep findings. Each replacement had a
// property the original provided, and each property is now pinned so a future
// edit cannot quietly lose it.

// ---------------------------------------------------------------------------
// skewedPlan: determinism, weights, interleaving
// ---------------------------------------------------------------------------

func planCounts(plan []target) map[string]int {
	out := map[string]int{}
	for _, t := range plan {
		out[t.name]++
	}
	return out
}

func planNames(plan []target) string {
	names := make([]string, len(plan))
	for i, t := range plan {
		names[i] = t.name
	}
	return strings.Join(names, ",")
}

// The routing plan must be identical on every run, or the skew scenario is not
// reproducible and two runs are not comparable.
func TestSkewedPlanIsDeterministic(t *testing.T) {
	first := planNames(skewedPlan(600, nodes, []int{70, 20, 10}))
	for i := 0; i < 20; i++ {
		if got := planNames(skewedPlan(600, nodes, []int{70, 20, 10})); got != first {
			t.Fatalf("plan differs between runs on iteration %d; the shuffle is not deterministic", i)
		}
	}
}

// The 70/20/10 split is the point of the scenario. Shuffling must reorder the
// plan without changing how many requests each node receives.
func TestSkewedPlanPreservesWeights(t *testing.T) {
	plan := skewedPlan(600, nodes, []int{70, 20, 10})
	if len(plan) != 600 {
		t.Fatalf("plan has %d entries, want 600", len(plan))
	}
	counts := planCounts(plan)
	for name, want := range map[string]int{"app1": 420, "app2": 120, "app3": 60} {
		if counts[name] != want {
			t.Errorf("%s got %d requests, want %d", name, counts[name], want)
		}
	}
}

// The shuffle must interleave. A blocked plan (all app1, then app2, then app3)
// still satisfies the weight test, but lets the first node consume the whole
// budget before the others send anything, which makes the per-node output
// meaningless. Interleaving is checked by requiring that the first sixth of the
// plan already contains every node.
func TestSkewedPlanInterleaves(t *testing.T) {
	plan := skewedPlan(600, nodes, []int{70, 20, 10})
	head := planCounts(plan[:100])
	for _, name := range []string{"app1", "app2", "app3"} {
		if head[name] == 0 {
			t.Fatalf("%s absent from the first 100 requests; the plan is blocked, not interleaved (head: %v)", name, head)
		}
	}
}

// An even plan must stay exactly even; only the skewed plan is shuffled.
func TestEvenPlanUnchanged(t *testing.T) {
	counts := planCounts(evenPlan(600, nodes))
	for _, name := range []string{"app1", "app2", "app3"} {
		if counts[name] != 200 {
			t.Errorf("%s got %d, want 200", name, counts[name])
		}
	}
}

// The generator itself must be reproducible from a seed.
func TestSplitMix64IsReproducible(t *testing.T) {
	a, b := newSplitMix64(skewSeed), newSplitMix64(skewSeed)
	for i := 0; i < 1000; i++ {
		if x, y := a.next(), b.next(); x != y {
			t.Fatalf("two generators seeded identically diverged at step %d: %d != %d", i, x, y)
		}
	}
	if newSplitMix64(1).next() == newSplitMix64(2).next() {
		t.Error("different seeds produced the same first value")
	}
	if v := newSplitMix64(skewSeed).intn(0); v != 0 {
		t.Errorf("intn(0) = %d, want 0 (must not panic or divide by zero)", v)
	}
	g := newSplitMix64(skewSeed)
	for i := 0; i < 500; i++ {
		if v := g.intn(7); v < 0 || v >= 7 {
			t.Fatalf("intn(7) returned %d, outside [0,7)", v)
		}
	}
}

// ---------------------------------------------------------------------------
// composeCmd: the command surface is a closed set of literals
// ---------------------------------------------------------------------------

// Every permitted operation must build exactly the intended argv. Asserting on
// Args rather than executing means this runs anywhere, with or without docker.
func TestComposeCmdBuildsExactArgv(t *testing.T) {
	cases := []struct {
		action  composeAction
		service composeService
		want    string
	}{
		{composeStop, serviceApp2, "docker compose stop app2"},
		{composeStart, serviceApp2, "docker compose start app2"},
		{composeStop, servicePostgres, "docker compose stop postgres"},
		{composeStart, servicePostgres, "docker compose start postgres"},
	}
	for _, c := range cases {
		cmd, err := composeCmd(c.action, c.service)
		if err != nil {
			t.Fatalf("%s %s: unexpected error %v", c.action, c.service, err)
		}
		if got := strings.Join(cmd.Args, " "); got != c.want {
			t.Errorf("argv = %q, want %q", got, c.want)
		}
		if got := describeCompose(c.action, c.service); got != c.want {
			t.Errorf("describeCompose = %q, want %q — the report must say what actually ran", got, c.want)
		}
	}
}

// Nothing outside the closed set may produce a command. This is what stops the
// generic execution surface from creeping back in.
func TestComposeCmdRejectsAnythingElse(t *testing.T) {
	if _, err := composeCmd(composeAction(99), composeService(99)); err == nil {
		t.Fatal("an unrecognised operation must not produce a command")
	}
}

// The harness must not read commands from the environment. Setting the variables
// the old implementation honoured must have no effect on what is built.
func TestComposeIgnoresEnvironment(t *testing.T) {
	for _, key := range []string{"KILL_CMD", "RESTART_CMD", "PG_STOP_CMD", "PG_START_CMD"} {
		t.Setenv(key, "touch /tmp/pwned")
	}
	cmd, err := composeCmd(composeStop, serviceApp2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cmd.Args, " "); got != "docker compose stop app2" {
		t.Fatalf("argv = %q; the environment must not influence the command", got)
	}
}
