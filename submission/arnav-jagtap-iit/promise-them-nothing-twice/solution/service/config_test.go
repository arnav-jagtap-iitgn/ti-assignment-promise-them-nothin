package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

// mustParse is for fixtures that are expected to be valid.
func mustParse(t *testing.T, body string) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(body))
	if err != nil {
		t.Fatalf("expected valid config, got error: %v", err)
	}
	return cfg
}

// ---------------------------------------------------------------------------
// Override evaluation
// ---------------------------------------------------------------------------

func TestEvaluateLimit(t *testing.T) {
	noOverride := Customer{ID: "acme-corp", ContractedLimit: 300}

	windowed := Customer{
		ID:              "northwind-demo",
		ContractedLimit: 300,
		Override: &Override{
			EffectiveLimit: 1200,
			Window:         &Window{StartSec: 2 * 3600, EndSec: 4 * 3600, StartTxt: "02:00", EndTxt: "04:00"},
			ExpiresAt:      utc("2026-05-01T00:00:00Z"),
			Reason:         "batch window",
			ApprovedBy:     "PENDING_COMMERCIAL_APPROVAL",
		},
	}

	// Second customer with an override: different limit, different window.
	// If either of these behaves differently from northwind-demo, something is
	// special-casing a customer ID.
	second := Customer{
		ID:              "initech",
		ContractedLimit: 300,
		Override: &Override{
			EffectiveLimit: 600,
			Window:         &Window{StartSec: 9 * 3600, EndSec: 11 * 3600, StartTxt: "09:00", EndTxt: "11:00"},
			ExpiresAt:      utc("2026-06-15T00:00:00Z"),
			Reason:         "second override",
			ApprovedBy:     "PENDING_COMMERCIAL_APPROVAL",
		},
	}

	// Expiry falls INSIDE the active window (03:00, within 02:00-04:00).
	//
	// This fixture exists because of a gap found by mutation testing. The
	// windowed customer above expires at midnight, which is outside its own
	// window — so at the exact expiry instant the window check rejects the
	// override before the expiry check is ever reached, and an off-by-one in
	// the expiry comparison (`After` instead of `!Before`) went undetected.
	// Here only the expiry check can reject, so that mutation is observable.
	expiresInsideWindow := Customer{
		ID:              "expiry-inside-window",
		ContractedLimit: 300,
		Override: &Override{
			EffectiveLimit: 1200,
			Window:         &Window{StartSec: 2 * 3600, EndSec: 4 * 3600, StartTxt: "02:00", EndTxt: "04:00"},
			ExpiresAt:      utc("2026-05-01T03:00:00Z"),
			Reason:         "expiry lands mid-window",
			ApprovedBy:     "someone",
		},
	}

	// Override with no time-of-day window: active at any hour, until expiry.
	alwaysOn := Customer{
		ID:              "always",
		ContractedLimit: 100,
		Override: &Override{
			EffectiveLimit: 500,
			Window:         nil,
			ExpiresAt:      utc("2026-05-01T00:00:00Z"),
			Reason:         "no window",
			ApprovedBy:     "someone",
		},
	}

	cases := []struct {
		name       string
		cust       Customer
		at         time.Time
		wantLimit  int
		wantActive bool
	}{
		{"no override configured", noOverride, utc("2026-03-20T03:00:00Z"), 300, false},
		{"no override, limit is time-independent", noOverride, utc("2026-03-20T13:37:00Z"), 300, false},

		{"active override inside window", windowed, utc("2026-03-20T03:00:00Z"), 1200, true},

		{"before window start", windowed, utc("2026-03-20T01:59:59Z"), 300, false},
		{"after window end", windowed, utc("2026-03-20T04:00:01Z"), 300, false},

		// Half-open [start, end) semantics, stated explicitly in Window's doc.
		{"exactly at window start is inside", windowed, utc("2026-03-20T02:00:00Z"), 1200, true},
		{"exactly at window end is outside", windowed, utc("2026-03-20T04:00:00Z"), 300, false},
		{"last second inside window", windowed, utc("2026-03-20T03:59:59Z"), 1200, true},

		// Expiry precedence: inside the window, but past expiry.
		{"expired override inside window", windowed, utc("2026-06-01T03:00:00Z"), 300, false},
		{"expired override at exact expiry instant", windowed, utc("2026-05-01T00:00:00Z"), 300, false},
		{"one second before expiry, inside window", windowed, utc("2026-04-30T03:59:59Z"), 1200, true},

		// Expiry boundary observable in isolation (window cannot mask it).
		{"exact expiry instant, inside window, is expired", expiresInsideWindow, utc("2026-05-01T03:00:00Z"), 300, false},
		{"one second before mid-window expiry", expiresInsideWindow, utc("2026-05-01T02:59:59Z"), 1200, true},
		{"one second after expiry, inside window", expiresInsideWindow, utc("2026-05-01T03:00:01Z"), 300, false},

		// Second customer with an override.
		{"second customer inside its own window", second, utc("2026-03-20T10:00:00Z"), 600, true},
		{"second customer outside its own window", second, utc("2026-03-20T03:00:00Z"), 300, false},
		{"second customer expired", second, utc("2026-07-01T10:00:00Z"), 300, false},

		// Windowless override.
		{"windowless override active at any hour", alwaysOn, utc("2026-03-20T17:00:00Z"), 500, true},
		{"windowless override still respects expiry", alwaysOn, utc("2026-05-02T17:00:00Z"), 100, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateLimit(tc.cust, tc.at)
			if got.EffectiveLimit != tc.wantLimit {
				t.Errorf("effective limit = %d, want %d (%s)", got.EffectiveLimit, tc.wantLimit, got.Explanation)
			}
			if got.OverrideActive != tc.wantActive {
				t.Errorf("override active = %v, want %v (%s)", got.OverrideActive, tc.wantActive, got.Explanation)
			}
			if got.ContractedLimit != tc.cust.ContractedLimit {
				t.Errorf("contracted limit = %d, want %d — both limits must always be reported",
					got.ContractedLimit, tc.cust.ContractedLimit)
			}
		})
	}
}

// Requirement: expiry takes precedence over the active window.
//
// When an override is both expired AND outside its window, the limit outcome
// is the same either way, so outcome alone cannot prove the ordering. The
// audit explanation can: it must report the expiry, because "this exception is
// over" is the fact that matters commercially, and because no future change to
// the window logic should be able to let an expired override through.
func TestExpiryIsCheckedBeforeWindow(t *testing.T) {
	cust := Customer{
		ID: "c", ContractedLimit: 300,
		Override: &Override{
			EffectiveLimit: 1200,
			Window:         &Window{StartSec: 2 * 3600, EndSec: 4 * 3600, StartTxt: "02:00", EndTxt: "04:00"},
			ExpiresAt:      utc("2026-05-01T00:00:00Z"),
			Reason:         "r", ApprovedBy: "a",
		},
	}

	// Expired and outside the window at the same time.
	got := EvaluateLimit(cust, utc("2026-06-01T12:00:00Z"))
	if got.OverrideActive {
		t.Fatal("expired override must never be active")
	}
	if !strings.Contains(got.Explanation, "expired") {
		t.Errorf("explanation should report expiry first, got %q", got.Explanation)
	}
	if strings.Contains(got.Explanation, "outside active window") {
		t.Errorf("window was evaluated before expiry; explanation was %q", got.Explanation)
	}
}

// The clock the function is handed may be in any zone; windows are UTC.
// 03:00 UTC is 08:30 in Asia/Kolkata — if evaluation used the wall zone
// instead of UTC, this would fall outside the 02:00-04:00 window.
func TestEvaluateLimitUsesUTCRegardlessOfInputZone(t *testing.T) {
	cust := Customer{
		ID: "northwind-demo", ContractedLimit: 300,
		Override: &Override{
			EffectiveLimit: 1200,
			Window:         &Window{StartSec: 2 * 3600, EndSec: 4 * 3600, StartTxt: "02:00", EndTxt: "04:00"},
			ExpiresAt:      utc("2026-05-01T00:00:00Z"),
			Reason:         "r", ApprovedBy: "a",
		},
	}
	zone := time.FixedZone("IST", 5*3600+1800)
	local := utc("2026-03-20T03:00:00Z").In(zone)

	got := EvaluateLimit(cust, local)
	if !got.OverrideActive || got.EffectiveLimit != 1200 {
		t.Fatalf("override should be active for 03:00 UTC expressed as %s; got limit=%d active=%v",
			local.Format(time.RFC3339), got.EffectiveLimit, got.OverrideActive)
	}
}

// EvaluateLimit must be pure: same inputs, same output, no hidden clock.
func TestEvaluateLimitIsDeterministic(t *testing.T) {
	cust := Customer{ID: "x", ContractedLimit: 10, Override: &Override{
		EffectiveLimit: 20, ExpiresAt: utc("2030-01-01T00:00:00Z"), Reason: "r", ApprovedBy: "a",
	}}
	at := utc("2026-03-20T03:00:00Z")
	first := EvaluateLimit(cust, at)
	for i := 0; i < 100; i++ {
		if EvaluateLimit(cust, at) != first {
			t.Fatalf("EvaluateLimit is not deterministic")
		}
	}
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

func TestParseConfigRejectsInvalid(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantInErr string
	}{
		{
			name:      "effective limit below contracted",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":100,"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "below contracted_limit",
		},
		{
			name:      "wrapping active window",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"active_window_utc":{"start":"22:00","end":"02:00"},"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "wraps midnight",
		},
		{
			name:      "empty window (start equals end)",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"active_window_utc":{"start":"02:00","end":"02:00"},"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "wraps midnight or is empty",
		},
		{
			name:      "malformed clock",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"active_window_utc":{"start":"2:00","end":"04:00"},"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "want HH:MM",
		},
		{
			name:      "hour out of range",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"active_window_utc":{"start":"25:00","end":"26:00"},"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "out of range",
		},
		{
			name:      "malformed expiry",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"expires_at":"next tuesday","reason":"r","approved_by":"p"}}]}`,
			wantInErr: "not valid RFC3339",
		},
		{
			name:      "override without expiry is not time-bounded",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"reason":"r","approved_by":"p"}}]}`,
			wantInErr: "expires_at is required",
		},
		{
			name:      "override without reason",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"expires_at":"2030-01-01T00:00:00Z","approved_by":"p"}}]}`,
			wantInErr: "reason is required",
		},
		{
			name:      "override without approved_by",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"expires_at":"2030-01-01T00:00:00Z","reason":"r"}}]}`,
			wantInErr: "approved_by is required",
		},
		{
			name:      "missing contracted limit",
			body:      `{"customers":[{"customer_id":"a"}]}`,
			wantInErr: "contracted_limit is required",
		},
		{
			name:      "negative contracted limit",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":-5}]}`,
			wantInErr: "must be >= 0",
		},
		{
			name:      "missing customer id",
			body:      `{"customers":[{"contracted_limit":300}]}`,
			wantInErr: "customer_id is required",
		},
		{
			name:      "duplicate customer id",
			body:      `{"customers":[{"customer_id":"a","contracted_limit":300},{"customer_id":"a","contracted_limit":60}]}`,
			wantInErr: "duplicate customer_id",
		},
		{
			name:      "typo in field name is not silently ignored",
			body:      `{"customers":[{"customer_id":"a","contracted_limt":300}]}`,
			wantInErr: "unknown field",
		},
		{
			name:      "no customers",
			body:      `{"customers":[]}`,
			wantInErr: "no customers defined",
		},
		{
			name:      "not json",
			body:      `this is not json`,
			wantInErr: "parse config",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected config to be rejected, but it loaded")
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.wantInErr)
			}
		})
	}
}

// An expired override must LOAD (with a warning) so that it can be evaluated
// and ignored. Rejecting it at startup would make the expiry path untestable.
func TestExpiredOverrideLoadsWithWarning(t *testing.T) {
	cfg := mustParse(t, `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"expires_at":"2020-01-01T00:00:00Z","reason":"r","approved_by":"p"}}]}`)

	cust, ok := cfg.Customer("a")
	if !ok {
		t.Fatal("customer a should be present")
	}
	if cust.Override == nil {
		t.Fatal("expired override should still be loaded, so it can be evaluated and ignored")
	}
	got := EvaluateLimit(cust, utc("2026-03-20T03:00:00Z"))
	if got.OverrideActive || got.EffectiveLimit != 300 {
		t.Fatalf("expired override must not apply; got limit=%d active=%v", got.EffectiveLimit, got.OverrideActive)
	}

	if !hasWarning(cfg.Warnings, "already expired") {
		t.Errorf("expected an 'already expired' warning, got %v", cfg.Warnings)
	}
}

func TestUnapprovedOverrideWarns(t *testing.T) {
	cfg := mustParse(t, `{"customers":[{"customer_id":"a","contracted_limit":300,"override":{"effective_limit":900,"illustrative":true,"expires_at":"2030-01-01T00:00:00Z","reason":"r","approved_by":"PENDING_COMMERCIAL_APPROVAL"}}]}`)
	if !hasWarning(cfg.Warnings, "NOT commercially approved") {
		t.Errorf("expected an approval warning, got %v", cfg.Warnings)
	}
	if !hasWarning(cfg.Warnings, "illustrative") {
		t.Errorf("expected an illustrative-value warning, got %v", cfg.Warnings)
	}
}

// All validation problems should be reported together, not one per restart.
func TestParseConfigReportsAllProblems(t *testing.T) {
	_, err := ParseConfig([]byte(`{"customers":[{"customer_id":"a"},{"contracted_limit":10},{"customer_id":"c","contracted_limit":-1}]}`))
	if err == nil {
		t.Fatal("expected rejection")
	}
	for _, want := range []string{"contracted_limit is required", "customer_id is required", "must be >= 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("combined error should mention %q; got:\n%s", want, err.Error())
		}
	}
}

func TestUnknownCustomerIsNotInvented(t *testing.T) {
	cfg := mustParse(t, `{"customers":[{"customer_id":"a","contracted_limit":300}]}`)
	if _, ok := cfg.Customer("nobody"); ok {
		t.Fatal("unknown customer must not resolve to a default limit")
	}
}

// ---------------------------------------------------------------------------
// The shipped configuration file
// ---------------------------------------------------------------------------

func TestShippedConfigIsValid(t *testing.T) {
	b, err := os.ReadFile("../config/customers.json")
	if err != nil {
		t.Skipf("shipped config not readable from test working dir: %v", err)
	}
	cfg, err := ParseConfig(b)
	if err != nil {
		t.Fatalf("shipped config must be valid: %v", err)
	}

	for _, id := range []string{"acme-corp", "globex", "northwind-demo", "initech"} {
		if _, ok := cfg.Customer(id); !ok {
			t.Errorf("shipped config is missing required customer %q", id)
		}
	}

	// Two customers carry overrides. That is the evidence that the mechanism
	// is configuration rather than a branch for one account.
	withOverride := 0
	for _, id := range cfg.IDs() {
		c, _ := cfg.Customer(id)
		if c.Override != nil {
			withOverride++
			if c.Override.ApprovedBy != "PENDING_COMMERCIAL_APPROVAL" {
				t.Errorf("%s: shipped overrides must remain unapproved; engineering does not set this number", id)
			}
			if !c.Override.Illustrative {
				t.Errorf("%s: shipped override limits must be marked illustrative", id)
			}
		}
	}
	if withOverride < 2 {
		t.Errorf("expected at least 2 customers with overrides, got %d", withOverride)
	}

	// One shipped customer carries a lapsed override, so that expiry
	// enforcement is observable against real current time without passing an
	// ?at parameter. If this stops being true the live demo silently loses a
	// check.
	hooli, ok := cfg.Customer("hooli")
	if !ok {
		t.Fatal("shipped config should include a customer with a lapsed override")
	}
	if hooli.Override == nil {
		t.Fatal("hooli should have an override configured (an expired one)")
	}
	if !time.Now().UTC().After(hooli.Override.ExpiresAt) {
		t.Errorf("hooli's override should already be expired against current time; expires_at=%s",
			hooli.Override.ExpiresAt.Format(time.RFC3339))
	}
	live := EvaluateLimit(hooli, time.Now().UTC())
	if live.OverrideActive || live.EffectiveLimit != hooli.ContractedLimit {
		t.Errorf("lapsed override must not apply at current time; got limit=%d active=%v",
			live.EffectiveLimit, live.OverrideActive)
	}

	// The two live overrides must NOT be expired, or the demo cannot show an
	// override activating at all.
	for _, id := range []string{"northwind-demo", "initech"} {
		c, _ := cfg.Customer(id)
		if c.Override != nil && !time.Now().UTC().Before(c.Override.ExpiresAt) {
			t.Errorf("%s: override is already expired (%s) — the demo window will never activate",
				id, c.Override.ExpiresAt.Format(time.RFC3339))
		}
	}

	// northwind-demo behaves per its configured window, nothing more.
	nw, _ := cfg.Customer("northwind-demo")
	inside := EvaluateLimit(nw, utc("2026-03-20T03:00:00Z"))
	outside := EvaluateLimit(nw, utc("2026-03-20T12:00:00Z"))
	if !inside.OverrideActive {
		t.Error("northwind-demo override should be active at 03:00 UTC")
	}
	if outside.OverrideActive || outside.EffectiveLimit != nw.ContractedLimit {
		t.Error("northwind-demo should fall back to its contracted limit at 12:00 UTC")
	}
}

func hasWarning(warns []string, substr string) bool {
	for _, w := range warns {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}
