package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// M5 verifier — multi-node correctness.
//
// Everything here is measured from OUTSIDE the service. Admissions are counted
// from the HTTP status codes this program observed, never from a counter the
// service reports. If the harness tally and the service's own view ever
// disagree, that disagreement is a finding, and it can only be seen by keeping
// the two independent.
//
// X-Node-Id is read for attribution only — to show WHERE traffic landed. It is
// never used to decide whether a request was admitted.
// ---------------------------------------------------------------------------

// target is one place requests can be sent: the load balancer, or a single node
// addressed directly (bypassing nginx).
type target struct {
	name string
	url  string
}

var (
	lb    = target{"lb", "http://127.0.0.1:8080"}
	node1 = target{"app1", "http://127.0.0.1:8081"}
	node2 = target{"app2", "http://127.0.0.1:8082"}
	node3 = target{"app3", "http://127.0.0.1:8083"}
	nodes = []target{node1, node2, node3}
)

// result is one observed HTTP outcome.
type result struct {
	status int    // 0 means the request never completed
	node   string // from X-Node-Id, "" if absent
	err    error

	// at is when this admission was decided. Taken from the service's
	// decided_at field, which is the DATABASE timestamp the limiter itself used;
	// falls back to client receipt time if absent.
	//
	// Using database time here is not a shortcut, it is the correct instrument.
	// The invariant under test is "at most L admissions in any trailing W of
	// DATABASE time". Measuring with client receipt times would test a
	// different property and would flake: latency jitter can compress a set of
	// admissions that legitimately spanned slightly more than W into an
	// apparent sub-W window, producing false failures.
	//
	// Note the separation of concerns. WHETHER a request was admitted is
	// decided solely by the HTTP status code this program observed. WHEN it was
	// admitted is read from the authoritative clock. The service is never
	// trusted for the count.
	at        time.Time
	clockFrom string // "database" or "client"
}

// tally aggregates results. Admissions are counted only from status 200.
type tally struct {
	offered   int
	admitted  int
	rejected  int // 429
	transport int // connection failures, 502s — NOT admissions, NOT rejections
	other     int
	byNode    map[string]int // admissions per node
	seenNodes map[string]int // every response, per node

	// admittedAt holds one timestamp per admission, used for the rolling-window
	// analysis. Without this the harness can only compare lifetime totals, which
	// is the wrong property for a sliding window.
	admittedAt  []time.Time
	clientClock int // admissions whose timestamp fell back to client time

	// byStatus keeps the raw status histogram. The bucket classification above
	// is a judgement about MEANING; this is the unedited fact. The fail-closed
	// test needs to distinguish 503 (we could not count) from 429 (you exceeded
	// quota), and collapsing both into "transport" would erase exactly the
	// distinction under test.
	byStatus map[int]int
	errs     []string
}

func newTally() *tally {
	return &tally{byNode: map[string]int{}, seenNodes: map[string]int{}, byStatus: map[int]int{}}
}

// merge folds another tally into this one. Used where a scenario spans several
// phases and the invariant applies to the combined timeline.
func (t *tally) merge(o *tally) {
	t.offered += o.offered
	t.admitted += o.admitted
	t.rejected += o.rejected
	t.transport += o.transport
	t.other += o.other
	t.clientClock += o.clientClock
	t.admittedAt = append(t.admittedAt, o.admittedAt...)
	for k, v := range o.byNode {
		t.byNode[k] += v
	}
	for k, v := range o.seenNodes {
		t.seenNodes[k] += v
	}
	for k, v := range o.byStatus {
		t.byStatus[k] += v
	}
}

// statusHistogram renders the raw status counts, lowest first. Status 0 means
// the request never completed.
func (t *tally) statusHistogram() string {
	keys := make([]int, 0, len(t.byStatus))
	for k := range t.byStatus {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		label := fmt.Sprintf("%d", k)
		if k == 0 {
			label = "no-response"
		}
		parts = append(parts, fmt.Sprintf("%s=%d", label, t.byStatus[k]))
	}
	return strings.Join(parts, " ")
}

// rollingMax returns the largest number of admissions falling inside ANY
// trailing window of the given width.
//
// This is the property the limiter actually guarantees. A lifetime total is a
// different and stricter claim: over a long enough run a correct limiter will
// admit far more than L in total, because old timestamps legitimately age out
// of the window and free capacity.
//
// The window is treated as inclusive at both ends, matching the limiter, which
// discards timestamps strictly older than T-W and therefore counts anything at
// exactly T-W.
func (t *tally) rollingMax(window time.Duration) int {
	if len(t.admittedAt) == 0 {
		return 0
	}
	times := append([]time.Time(nil), t.admittedAt...)
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })

	max, j := 0, 0
	for i := range times {
		for times[i].Sub(times[j]) > window {
			j++
		}
		if n := i - j + 1; n > max {
			max = n
		}
	}
	return max
}

// span is the wall time between the first and last admission.
func (t *tally) span() time.Duration {
	if len(t.admittedAt) < 2 {
		return 0
	}
	first, last := t.admittedAt[0], t.admittedAt[0]
	for _, ts := range t.admittedAt {
		if ts.Before(first) {
			first = ts
		}
		if ts.After(last) {
			last = ts
		}
	}
	return last.Sub(first)
}

// firstAdmission / lastAdmission bound the admitted timeline.
func (t *tally) firstAdmission() (time.Time, bool) {
	if len(t.admittedAt) == 0 {
		return time.Time{}, false
	}
	f := t.admittedAt[0]
	for _, ts := range t.admittedAt {
		if ts.Before(f) {
			f = ts
		}
	}
	return f, true
}

func (t *tally) lastAdmission() (time.Time, bool) {
	if len(t.admittedAt) == 0 {
		return time.Time{}, false
	}
	l := t.admittedAt[0]
	for _, ts := range t.admittedAt {
		if ts.After(l) {
			l = ts
		}
	}
	return l, true
}

func (t *tally) add(r result) {
	t.offered++
	t.byStatus[r.status]++
	if r.err != nil && len(t.errs) < 3 {
		t.errs = append(t.errs, r.err.Error())
	}
	if r.node != "" {
		t.seenNodes[r.node]++
	}
	switch {
	case r.err != nil, r.status == 0, r.status == 502, r.status == 503:
		// A node that died mid-request, or nginx failing to reach one, is a
		// transport failure. It is neither an admission nor a quota rejection,
		// and conflating it with either would hide real behaviour during the
		// node-kill scenario.
		t.transport++
	case r.status == 200:
		t.admitted++
		t.admittedAt = append(t.admittedAt, r.at)
		if r.clockFrom == "client" {
			t.clientClock++
		}
		if r.node != "" {
			t.byNode[r.node]++
		}
	case r.status == 429:
		t.rejected++
	default:
		t.other++
	}
}

// completed is the number of requests that actually reached the limiter and got
// a decision from it: admissions plus quota rejections. Anything else never got
// an answer from the limiter and says nothing about its behaviour.
func (t *tally) completed() int { return t.admitted + t.rejected }

// summary renders every bucket. Transport and other are always shown, even when
// zero.
//
// An earlier version printed only offered/admitted/rejected. When 25 victim
// requests failed at the transport layer the output showed
// "offered=300 admitted=275 rejected=0" with no explanation of the missing 25,
// which made a harness problem look like a limiter problem. A bucket that is
// counted but never printed is a bucket that will mislead someone.
func (t *tally) summary() string {
	return fmt.Sprintf("offered=%d admitted=%d rejected=%d transport=%d other=%d",
		t.offered, t.admitted, t.rejected, t.transport, t.other)
}

// distribution renders admissions per node in a stable order.
func (t *tally) distribution() string {
	if len(t.seenNodes) == 0 {
		return "(no node attribution)"
	}
	keys := make([]string, 0, len(t.seenNodes))
	for k := range t.seenNodes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d/%d", k, t.byNode[k], t.seenNodes[k]))
	}
	return strings.Join(parts, "  ") + "   (admitted/served)"
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

// clientTimeout is settable via -timeout. Lowering it is a way to deliberately
// induce transport failures and confirm they are classified separately from
// quota rejections rather than being read as an isolation fault.
var clientTimeout = 15 * time.Second

var client = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 200,
		DisableCompression:  true,
	},
}

func newPingRequest(t target, customer string) (*http.Request, error) {
	req, err := http.NewRequest("GET", t.url+"/api/v1/ping", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Customer-Id", customer)
	return req, nil
}

func ping(t target, customer string) result {
	req, err := newPingRequest(t, customer)
	if err != nil {
		return result{err: err}
	}

	resp, err := client.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	received := time.Now()

	res := result{status: resp.StatusCode, node: resp.Header.Get("X-Node-Id")}
	if resp.StatusCode == 200 {
		// decided_at is the database timestamp the limiter used for this
		// decision. Prefer it; fall back to client receipt time so a missing
		// field degrades the measurement rather than breaking the run.
		var parsed struct {
			DecidedAt string `json:"decided_at"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.DecidedAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, parsed.DecidedAt); err == nil {
				res.at, res.clockFrom = ts.UTC(), "database"
			}
		}
		if res.at.IsZero() {
			res.at, res.clockFrom = received.UTC(), "client"
		}
	}
	return res
}

// resetState clears limiter state. Any node will do — they share one database.
func resetState() error {
	resp, err := client.Post(node1.url+"/admin/reset", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("reset returned %d (is ALLOW_ADMIN_RESET=true?)", resp.StatusCode)
	}
	return nil
}

// effectiveLimit asks a node what limit currently applies to a customer.
//
// Read once, before traffic starts, so the harness does not hardcode a number
// that could drift from config. It is used only to compute what the harness
// EXPECTS — never to decide whether an individual request was admitted.
func effectiveLimit(customer string) (int, error) {
	resp, err := client.Get(node1.url + "/debug/config?customer=" + customer)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("config lookup for %q returned %d", customer, resp.StatusCode)
	}
	var parsed struct {
		Customer struct {
			EffectiveLimit int `json:"effective_limit"`
		} `json:"customer"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, err
	}
	if parsed.Customer.EffectiveLimit <= 0 {
		return 0, fmt.Errorf("could not read an effective limit for %q", customer)
	}
	return parsed.Customer.EffectiveLimit, nil
}

// custConfig is the subset of /debug/config the verification needs.
type custConfig struct {
	Contracted    int
	OverrideLimit int
	Illustrative  bool
	ApprovedBy    string
	ExpiresAt     string
	WindowStart   string
	WindowEnd     string
}

func customerConfig(customer string) (custConfig, error) {
	resp, err := client.Get(node1.url + "/debug/config?customer=" + customer)
	if err != nil {
		return custConfig{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return custConfig{}, fmt.Errorf("config for %q returned %d", customer, resp.StatusCode)
	}
	var p struct {
		Customer struct {
			ContractedLimit int `json:"contracted_limit"`
			Override        *struct {
				ConfiguredEffectiveLimit int    `json:"configured_effective_limit"`
				Illustrative             bool   `json:"illustrative"`
				ApprovedBy               string `json:"approved_by"`
				ExpiresAt                string `json:"expires_at"`
				ActiveWindow             *struct {
					Start string `json:"start"`
					End   string `json:"end"`
				} `json:"active_window_utc"`
			} `json:"override"`
		} `json:"customer"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return custConfig{}, err
	}
	c := custConfig{Contracted: p.Customer.ContractedLimit}
	if o := p.Customer.Override; o != nil {
		c.OverrideLimit = o.ConfiguredEffectiveLimit
		c.Illustrative = o.Illustrative
		c.ApprovedBy = o.ApprovedBy
		c.ExpiresAt = o.ExpiresAt
		if o.ActiveWindow != nil {
			c.WindowStart, c.WindowEnd = o.ActiveWindow.Start, o.ActiveWindow.End
		}
	}
	return c, nil
}

// resolveAt asks the service which limit applies to a customer at an arbitrary
// instant. This is the deterministic path for verifying window and expiry
// behaviour without waiting for 02:00 UTC.
func resolveAt(customer, at string) (int, bool, error) {
	resp, err := client.Get(node1.url + "/debug/config?customer=" + customer + "&at=" + at)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return 0, false, fmt.Errorf("resolve %q at %s returned %d", customer, at, resp.StatusCode)
	}
	var p struct {
		Customer struct {
			EffectiveLimit int  `json:"effective_limit"`
			OverrideActive bool `json:"override_active"`
		} `json:"customer"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return 0, false, err
	}
	return p.Customer.EffectiveLimit, p.Customer.OverrideActive, nil
}

// ---------------------------------------------------------------------------
// Traffic generation
// ---------------------------------------------------------------------------

// plan describes where each request in a run should be sent. Building the plan
// up front makes skewed distributions exact rather than probabilistic.
func evenPlan(n int, ts []target) []target {
	out := make([]target, n)
	for i := 0; i < n; i++ {
		out[i] = ts[i%len(ts)]
	}
	return out
}

func singlePlan(n int, t target) []target {
	out := make([]target, n)
	for i := range out {
		out[i] = t
	}
	return out
}

// skewedPlan distributes n requests across ts according to integer weights,
// INTERLEAVED rather than blocked.
//
// An earlier version emitted all of app1's share, then app2's, then app3's. The
// aggregate assertion still held, but app1 consumed the entire budget before
// app2 or app3 sent anything, so the per-node output showed app2=0 and app3=0
// admissions and told a reviewer nothing about skew. The shuffle uses a fixed
// seed, so the plan is reproducible run to run.
func skewedPlan(n int, ts []target, weights []int) []target {
	total := 0
	for _, w := range weights {
		total += w
	}
	out := make([]target, 0, n)
	for i, t := range ts {
		for j := 0; j < n*weights[i]/total; j++ {
			out = append(out, t)
		}
	}
	for len(out) < n { // rounding remainder goes to the heaviest target
		out = append(out, ts[0])
	}
	out = out[:n]

	deterministicShuffle(out, skewSeed)
	return out
}

// skewSeed fixes the routing plan. Changing it changes which node each request
// is sent to, so it stays constant: two runs of the harness must exercise the
// same plan or the skew scenario is no longer reproducible.
const skewSeed uint64 = 42

// deterministicShuffle performs a Fisher-Yates shuffle driven by the local
// generator below.
//
// This is ORDERING FOR A TEST PLAN, not randomness with any security meaning,
// and it must be reproducible run to run. crypto/rand would be both wrong for
// the purpose and non-deterministic, so the generator is implemented here
// rather than pulled from a package.
func deterministicShuffle(out []target, seed uint64) {
	rng := newSplitMix64(seed)
	for i := len(out) - 1; i > 0; i-- {
		j := rng.intn(i + 1)
		out[i], out[j] = out[j], out[i]
	}
}

// splitMix64 is a small, well-known deterministic generator: one 64-bit state,
// one addition and three mixing steps per value. It carries no external
// dependency and produces identical output on every platform and every run,
// which is the only property this harness needs from it.
type splitMix64 struct{ state uint64 }

func newSplitMix64(seed uint64) *splitMix64 { return &splitMix64{state: seed} }

func (g *splitMix64) next() uint64 {
	g.state += 0x9E3779B97F4A7C15
	z := g.state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// intn returns a value in [0, n). The modulo introduces a negligible bias that
// is irrelevant for shuffling a request plan; it is not used for anything where
// distribution uniformity carries meaning.
func (g *splitMix64) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(g.next() % uint64(n))
}

// runConcurrent fires every request in the plan from its own goroutine, all
// released from a shared barrier so they contend rather than trickle.
func runConcurrent(plan []target, customer string) *tally {
	results := make([]result, len(plan))
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i, t := range plan {
		wg.Add(1)
		go func(i int, t target) {
			defer wg.Done()
			<-start
			results[i] = ping(t, customer)
		}(i, t)
	}
	close(start)
	wg.Wait()

	tl := newTally()
	for _, r := range results {
		tl.add(r)
	}
	return tl
}

// runConcurrentCapped fires the plan with at most maxInFlight requests
// outstanding at once, still releasing every worker from a shared barrier.
//
// Uncapped, the isolation scenario opens 1500 simultaneous sockets from one
// process. On Windows that can exhaust the ephemeral port range and produce
// connection failures that have nothing to do with the limiter. Capping keeps
// contention high enough to exercise the property while staying inside limits
// the client OS can actually service.
func runConcurrentCapped(plan []target, customer string, maxInFlight int) *tally {
	if maxInFlight <= 0 || maxInFlight >= len(plan) {
		return runConcurrent(plan, customer)
	}
	results := make([]result, len(plan))
	sem := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i, t := range plan {
		wg.Add(1)
		go func(i int, t target) {
			defer wg.Done()
			<-start
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = ping(t, customer)
		}(i, t)
	}
	close(start)
	wg.Wait()

	tl := newTally()
	for _, r := range results {
		tl.add(r)
	}
	return tl
}

// runPaced sends the plan with bounded concurrency. Used where the point is
// aggregate correctness rather than maximum contention.
func runPaced(plan []target, customer string, workers int) *tally {
	results := make([]result, len(plan))
	jobs := make(chan int)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = ping(plan[i], customer)
			}
		}()
	}
	for i := range plan {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	tl := newTally()
	for _, r := range results {
		tl.add(r)
	}
	return tl
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "harness error: "+format+"\n", args...)
	os.Exit(2)
}
