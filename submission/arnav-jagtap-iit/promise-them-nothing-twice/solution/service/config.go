package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Runtime types
// ---------------------------------------------------------------------------

// Customer is the validated, in-memory form of one configuration entry.
// Configuration is read once at startup and never reloaded — dynamic reload is
// deliberately out of scope, so a config change means a restart.
type Customer struct {
	ID              string
	Tier            string
	ContractedLimit int
	Override        *Override // nil when the customer has no exception
}

// Override is a time-bounded, audited commercial exception.
type Override struct {
	EffectiveLimit int
	Illustrative   bool
	Window         *Window // nil means "active at any time of day, until expiry"
	ExpiresAt      time.Time
	Reason         string
	ApprovedBy     string
}

// Window is a UTC time-of-day range with half-open semantics: [Start, End).
//
// Half-open is a deliberate choice, and it mirrors the `count < limit`
// comparison the limiter will use in M3. For a 02:00–04:00 window, 02:00:00.000
// is inside and 04:00:00.000 is outside. Stating it here means the boundary is
// decided once rather than rediscovered during testing.
type Window struct {
	StartSec int // seconds since UTC midnight, inclusive
	EndSec   int // seconds since UTC midnight, exclusive
	StartTxt string
	EndTxt   string
}

// Config is the whole validated configuration set.
type Config struct {
	byID  map[string]Customer
	order []string // stable iteration order, for reproducible output
	// Warnings are conditions that are legal but worth shouting about — an
	// unapproved override, an already-expired exception. They do not stop
	// startup.
	Warnings []string
}

// Customer returns the configured customer and whether it exists. Callers must
// not invent a default limit for an unknown ID: an unmetered hole is worse
// than a rejected request. How unknown customers are handled on the request
// path is an M3 decision.
func (c *Config) Customer(id string) (Customer, bool) {
	cust, ok := c.byID[id]
	return cust, ok
}

// IDs returns configured customer IDs in file order.
func (c *Config) IDs() []string { return append([]string(nil), c.order...) }

// ---------------------------------------------------------------------------
// Override evaluation — the pure function
// ---------------------------------------------------------------------------

// LimitDecision is the outcome of resolving which limit applies. Both limits
// are always populated: the audit trail records the contracted number
// alongside the enforced one, which is what lets us explain the gap rather
// than hide it.
type LimitDecision struct {
	ContractedLimit int
	EffectiveLimit  int
	OverrideActive  bool
	// Explanation is human-readable and intended for audit records and
	// debugging, not for parsing.
	Explanation string
}

// EvaluateLimit resolves the limit that applies to a customer at instant t.
//
// It is a pure function of (customer, t). It reads no clock, touches no
// database, and has no side effects — which is what makes the whole override
// mechanism testable without infrastructure. From M3 onward, t is the
// authoritative timestamp read from Postgres inside the request transaction,
// never the app node's own clock.
//
// Evaluation order (expiry first, deliberately):
//
//  1. No override configured        -> contracted limit.
//  2. expires_at <= t               -> contracted limit. Checked BEFORE the
//     window, so an expired exception can never
//     apply regardless of time of day.
//  3. Window set and t outside it   -> contracted limit.
//  4. Otherwise                     -> effective limit, override active.
func EvaluateLimit(c Customer, t time.Time) LimitDecision {
	d := LimitDecision{
		ContractedLimit: c.ContractedLimit,
		EffectiveLimit:  c.ContractedLimit,
		OverrideActive:  false,
	}

	if c.Override == nil {
		d.Explanation = "no override configured; contracted limit applies"
		return d
	}

	ut := t.UTC()

	// (2) Expiry wins over everything. The realistic failure mode of a
	// "temporary" commercial exception is that it quietly becomes permanent.
	// This check is the only mechanical guard against that, so it goes first.
	if !ut.Before(c.Override.ExpiresAt) {
		d.Explanation = fmt.Sprintf("override expired at %s; contracted limit applies",
			c.Override.ExpiresAt.Format(time.RFC3339))
		return d
	}

	// (3) Time-of-day window, if one is configured.
	if w := c.Override.Window; w != nil {
		sec := ut.Hour()*3600 + ut.Minute()*60 + ut.Second()
		if sec < w.StartSec || sec >= w.EndSec {
			d.Explanation = fmt.Sprintf("outside active window %s-%s UTC; contracted limit applies",
				w.StartTxt, w.EndTxt)
			return d
		}
	}

	// (4) Override applies.
	d.EffectiveLimit = c.Override.EffectiveLimit
	d.OverrideActive = true
	window := "any time"
	if c.Override.Window != nil {
		window = c.Override.Window.StartTxt + "-" + c.Override.Window.EndTxt + " UTC"
	}
	d.Explanation = fmt.Sprintf("override active (%s, expires %s, approved_by=%s)",
		window, c.Override.ExpiresAt.Format(time.RFC3339), c.Override.ApprovedBy)
	return d
}

// ---------------------------------------------------------------------------
// On-disk shapes
// ---------------------------------------------------------------------------

type rawFile struct {
	About     json.RawMessage `json:"_about"`
	Customers []rawCustomer   `json:"customers"`
}

type rawCustomer struct {
	CustomerID      string       `json:"customer_id"`
	Tier            string       `json:"tier"`
	ContractedLimit *int         `json:"contracted_limit"`
	Override        *rawOverride `json:"override"`
}

type rawOverride struct {
	EffectiveLimit *int       `json:"effective_limit"`
	Illustrative   bool       `json:"illustrative"`
	ActiveWindow   *rawWindow `json:"active_window_utc"`
	ExpiresAt      string     `json:"expires_at"`
	Reason         string     `json:"reason"`
	ApprovedBy     string     `json:"approved_by"`
}

type rawWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// ---------------------------------------------------------------------------
// Loading and validation
// ---------------------------------------------------------------------------

// LoadConfig reads and validates configuration from path.
//
// Validation is strict and fails startup. A service that boots with a
// misconfigured limit is worse than one that refuses to boot: the first
// silently mis-meters a customer, the second is obvious.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig validates raw configuration bytes. Split out from LoadConfig so
// tests can exercise validation without touching the filesystem.
func ParseConfig(b []byte) (*Config, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	// Unknown fields are rejected. A typo like "contracted_limt" would
	// otherwise parse cleanly and silently leave the limit at zero.
	dec.DisallowUnknownFields()

	var raw rawFile
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if len(raw.Customers) == 0 {
		return nil, fmt.Errorf("config invalid: no customers defined")
	}

	cfg := &Config{byID: make(map[string]Customer, len(raw.Customers))}

	// Collect every problem rather than stopping at the first. Fixing five
	// config errors one restart at a time is miserable.
	var problems []string
	seen := map[string]int{}

	for i, rc := range raw.Customers {
		where := fmt.Sprintf("customers[%d]", i)
		if rc.CustomerID != "" {
			where = fmt.Sprintf("customers[%d] (%s)", i, rc.CustomerID)
		}

		if strings.TrimSpace(rc.CustomerID) == "" {
			problems = append(problems, where+": customer_id is required")
			continue
		}
		if prev, dup := seen[rc.CustomerID]; dup {
			problems = append(problems, fmt.Sprintf("%s: duplicate customer_id (first seen at customers[%d])", where, prev))
			continue
		}
		seen[rc.CustomerID] = i

		if rc.ContractedLimit == nil {
			problems = append(problems, where+": contracted_limit is required")
			continue
		}
		if *rc.ContractedLimit < 0 {
			problems = append(problems, fmt.Sprintf("%s: contracted_limit must be >= 0, got %d", where, *rc.ContractedLimit))
			continue
		}

		cust := Customer{
			ID:              rc.CustomerID,
			Tier:            rc.Tier,
			ContractedLimit: *rc.ContractedLimit,
		}

		if rc.Override != nil {
			ov, warns, errs := validateOverride(where, *rc.Override, cust.ContractedLimit)
			problems = append(problems, errs...)
			cfg.Warnings = append(cfg.Warnings, warns...)
			if len(errs) == 0 {
				cust.Override = ov
			}
		}

		cfg.byID[cust.ID] = cust
		cfg.order = append(cfg.order, cust.ID)
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("config invalid:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return cfg, nil
}

func validateOverride(where string, ro rawOverride, contracted int) (*Override, []string, []string) {
	var errs, warns []string
	ov := &Override{Illustrative: ro.Illustrative}

	// effective_limit
	switch {
	case ro.EffectiveLimit == nil:
		errs = append(errs, where+": override.effective_limit is required")
	case *ro.EffectiveLimit < contracted:
		// An override that lowers the limit is almost certainly a mistake, and
		// silently enforcing it would under-serve a customer who negotiated an
		// exception. Refuse rather than guess.
		errs = append(errs, fmt.Sprintf(
			"%s: override.effective_limit (%d) is below contracted_limit (%d); an override must not reduce a customer's limit",
			where, *ro.EffectiveLimit, contracted))
	default:
		ov.EffectiveLimit = *ro.EffectiveLimit
	}

	// expires_at — required. An override with no end date is not time-bounded,
	// which is the whole point of the mechanism.
	if strings.TrimSpace(ro.ExpiresAt) == "" {
		errs = append(errs, where+": override.expires_at is required (an override must be time-bounded)")
	} else {
		exp, err := time.Parse(time.RFC3339, ro.ExpiresAt)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: override.expires_at %q is not valid RFC3339 (want e.g. 2026-05-01T00:00:00Z)", where, ro.ExpiresAt))
		} else {
			ov.ExpiresAt = exp.UTC()
		}
	}

	// active_window_utc — optional, but if present both bounds are required
	// and the window must not wrap midnight.
	if ro.ActiveWindow != nil {
		start, serr := parseClock(ro.ActiveWindow.Start)
		end, eerr := parseClock(ro.ActiveWindow.End)
		switch {
		case serr != nil:
			errs = append(errs, fmt.Sprintf("%s: override.active_window_utc.start %q invalid: %v", where, ro.ActiveWindow.Start, serr))
		case eerr != nil:
			errs = append(errs, fmt.Sprintf("%s: override.active_window_utc.end %q invalid: %v", where, ro.ActiveWindow.End, eerr))
		case start >= end:
			// Wrapping windows (22:00-02:00) are refused outright rather than
			// half-supported. A naive start<=t<=end comparison silently
			// evaluates them wrong, so it is better to reject the config than
			// to accept it and behave incorrectly.
			errs = append(errs, fmt.Sprintf(
				"%s: override.active_window_utc %s-%s wraps midnight or is empty; only non-wrapping windows are supported (start must be before end)",
				where, ro.ActiveWindow.Start, ro.ActiveWindow.End))
		default:
			ov.Window = &Window{
				StartSec: start, EndSec: end,
				StartTxt: ro.ActiveWindow.Start, EndTxt: ro.ActiveWindow.End,
			}
		}
	}

	// reason / approved_by — required for auditability. An unexplained
	// exception is exactly the thing the CTO memo rules out.
	if strings.TrimSpace(ro.Reason) == "" {
		errs = append(errs, where+": override.reason is required")
	} else {
		ov.Reason = ro.Reason
	}
	if strings.TrimSpace(ro.ApprovedBy) == "" {
		errs = append(errs, where+": override.approved_by is required")
	} else {
		ov.ApprovedBy = ro.ApprovedBy
	}

	// Warnings: legal configuration that should still be loud.
	if ov.ApprovedBy == "PENDING_COMMERCIAL_APPROVAL" {
		warns = append(warns, fmt.Sprintf("%s: override is NOT commercially approved (approved_by=PENDING_COMMERCIAL_APPROVAL)", where))
	}
	if ov.Illustrative {
		warns = append(warns, fmt.Sprintf("%s: override.effective_limit=%d is marked illustrative — a placeholder for the prototype, not an agreed commercial value", where, ov.EffectiveLimit))
	}
	if !ov.ExpiresAt.IsZero() && !time.Now().UTC().Before(ov.ExpiresAt) {
		// Loadable on purpose: an expired override must parse so it can be
		// evaluated (and ignored). Rejecting it here would make the expiry
		// path untestable.
		warns = append(warns, fmt.Sprintf("%s: override already expired at %s; contracted limit will apply", where, ov.ExpiresAt.Format(time.RFC3339)))
	}

	return ov, warns, errs
}

// parseClock parses a strict "HH:MM" 24-hour UTC time-of-day into seconds
// since midnight. Strict on purpose: "9:00" or "0900" are rejected rather than
// guessed at.
func parseClock(s string) (int, error) {
	if len(s) != 5 || s[2] != ':' {
		return 0, fmt.Errorf("want HH:MM (24-hour, zero-padded)")
	}
	h, err := strconv.Atoi(s[0:2])
	if err != nil {
		return 0, fmt.Errorf("hour is not a number")
	}
	m, err := strconv.Atoi(s[3:5])
	if err != nil {
		return 0, fmt.Errorf("minute is not a number")
	}
	if h < 0 || h > 23 {
		return 0, fmt.Errorf("hour %d out of range 00-23", h)
	}
	if m < 0 || m > 59 {
		return 0, fmt.Errorf("minute %d out of range 00-59", m)
	}
	return h*3600 + m*60, nil
}
