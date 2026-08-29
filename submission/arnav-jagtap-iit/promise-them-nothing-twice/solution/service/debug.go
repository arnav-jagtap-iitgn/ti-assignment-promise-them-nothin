package main

import (
	"log"
	"net/http"
	"os"
	"time"
)

// handleAdminReset truncates the limiter's state so a test scenario can start
// from a known point. Gated behind ALLOW_ADMIN_RESET, which is off by default:
// this must never be reachable on anything real.
//
// It exists so the verification scripts stay pure HTTP and never need database
// credentials of their own.
func handleAdminReset(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("ALLOW_ADMIN_RESET") != "true" {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"node_id": nodeID,
			"error":   "admin reset disabled; set ALLOW_ADMIN_RESET=true to enable",
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"node_id": nodeID, "error": "use POST",
		})
		return
	}
	if _, err := db.ExecContext(r.Context(), `TRUNCATE request_log, decisions`); err != nil {
		log.Printf("node=%s admin reset failed: %v", nodeID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"node_id": nodeID, "error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"node_id": nodeID, "reset": true})
}

// handleDebugConfig exposes the parsed configuration and the resolved limit for
// each customer at a given instant.
//
// It exists so a reviewer can verify override windows and expiry without
// waiting for 02:00 UTC: pass ?at=2026-03-20T03:00:00Z to evaluate at any
// timestamp. That makes window transitions and expiry inspectable by hand.
//
//	GET /debug/config
//	GET /debug/config?at=2026-03-20T03:00:00Z
//	GET /debug/config?customer=northwind-demo&at=2026-06-01T03:00:00Z
//
// IMPORTANT: when ?at is omitted this falls back to the NODE'S OWN CLOCK, which
// is explicitly NOT the authoritative clock for enforcement. From M3 the
// limiter reads its timestamp from Postgres inside the request transaction, so
// that three nodes cannot disagree about what time it is. The response labels
// which clock produced the answer so this endpoint is never mistaken for
// evidence about enforcement.
func handleDebugConfig(w http.ResponseWriter, r *http.Request) {
	at := time.Now().UTC()
	clockSource := "node wall clock (NOT authoritative; M3 uses database time)"

	if raw := r.URL.Query().Get("at"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"node_id": nodeID,
				"error":   "at must be RFC3339, e.g. 2026-03-20T03:00:00Z",
				"got":     raw,
			})
			return
		}
		at = parsed.UTC()
		clockSource = "caller-supplied ?at parameter"
	}

	wanted := r.URL.Query().Get("customer")
	if wanted != "" {
		cust, ok := cfg.Customer(wanted)
		if !ok {
			// No default limit is invented for an unknown customer. How the
			// request path treats unknown IDs is an M3 decision.
			writeJSON(w, http.StatusNotFound, map[string]any{
				"node_id": nodeID,
				"error":   "unknown customer; no default limit is assumed",
				"got":     wanted,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"node_id":      nodeID,
			"evaluated_at": at.Format(time.RFC3339),
			"clock_source": clockSource,
			"customer":     describe(cust, at),
		})
		return
	}

	out := make([]map[string]any, 0, len(cfg.IDs()))
	for _, id := range cfg.IDs() {
		cust, _ := cfg.Customer(id)
		out = append(out, describe(cust, at))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"node_id":      nodeID,
		"evaluated_at": at.Format(time.RFC3339),
		"clock_source": clockSource,
		"warnings":     cfg.Warnings,
		"customers":    out,
		"note":         "configuration only; /api/v1/ping is unmetered until M3",
	})
}

func describe(c Customer, at time.Time) map[string]any {
	d := EvaluateLimit(c, at)

	m := map[string]any{
		"customer_id":      c.ID,
		"tier":             c.Tier,
		"contracted_limit": c.ContractedLimit,
		"effective_limit":  d.EffectiveLimit,
		"override_active":  d.OverrideActive,
		"explanation":      d.Explanation,
	}

	if c.Override != nil {
		// Named distinctly from the top-level "effective_limit", which is the
		// RESOLVED value at the evaluated instant. This one is what the config
		// file asks for; they differ whenever the override is not active.
		ov := map[string]any{
			"configured_effective_limit": c.Override.EffectiveLimit,
			"illustrative":               c.Override.Illustrative,
			"expires_at":      c.Override.ExpiresAt.Format(time.RFC3339),
			"reason":          c.Override.Reason,
			"approved_by":     c.Override.ApprovedBy,
		}
		if c.Override.Window != nil {
			ov["active_window_utc"] = map[string]string{
				"start": c.Override.Window.StartTxt,
				"end":   c.Override.Window.EndTxt,
				"note":  "half-open [start, end): start is inside, end is outside",
			}
		} else {
			ov["active_window_utc"] = nil
		}
		m["override"] = ov
	}
	return m
}