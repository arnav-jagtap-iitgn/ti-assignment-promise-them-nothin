// Command service is the RelayAPI application node.
//
// MILESTONES M1-M3.
//
// M1 proved the multi-node topology. M2 added configuration and override
// evaluation. M3 makes /api/v1/ping metered by a Postgres-backed sliding
// window log.
//
// The M3 limiter has NO per-customer advisory lock: it is correct for
// sequential traffic and deliberately racy under concurrency, so that adding
// the lock in M4 has something to prove. See limiter.go.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// nodeID identifies which of the three app instances served a request. It is
// the whole point of M1: the harness and a human reviewer both need to see
// that traffic actually lands on more than one process.
var nodeID string

// cfg is loaded once at startup and never mutated. Dynamic reload is out of
// scope: a config change means a restart. All three nodes mount the same file,
// so they resolve identical limits by construction.
var cfg *Config

// db and limiter are set up once at startup and shared by all handlers.
var db *sql.DB
var limiter *Limiter

func main() {
	nodeID = env("NODE_ID", "unknown")
	addr := ":" + env("PORT", "8080")

	// Fail fast on bad configuration. A node that boots with a misconfigured
	// limit silently mis-meters a customer; a node that refuses to boot is
	// obvious. Prefer obvious.
	configPath := env("CONFIG_PATH", "/etc/relayapi/customers.json")
	var err error
	cfg, err = LoadConfig(configPath)
	if err != nil {
		log.Fatalf("node=%s FATAL invalid configuration at %s:\n%v", nodeID, configPath, err)
	}
	log.Printf("node=%s loaded %d customers from %s", nodeID, len(cfg.IDs()), configPath)
	for _, w := range cfg.Warnings {
		log.Printf("node=%s WARNING %s", nodeID, w)
	}

	// Window duration is a service-level setting, not per-customer. Tiers are
	// quoted in RPM so 60s is the production value; boundary tests run the
	// same code path with a shorter window.
	windowSec := 60
	if v := os.Getenv("WINDOW_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Fatalf("node=%s FATAL WINDOW_SECONDS must be a positive integer, got %q", nodeID, v)
		}
		windowSec = n
	}

	dbCtx, dbCancel := context.WithTimeout(context.Background(), 45*time.Second)
	db, err = openDB(dbCtx)
	dbCancel()
	if err != nil {
		log.Fatalf("node=%s FATAL %v", nodeID, err)
	}
	defer db.Close()

	limiter = NewLimiter(db, cfg, time.Duration(windowSec)*time.Second, nodeID)
	log.Printf("node=%s limiter active: sliding window log, window=%ds, NO advisory lock (M3)", nodeID, windowSec)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ping", handlePing)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/debug/config", handleDebugConfig)
	mux.HandleFunc("/admin/reset", handleAdminReset)

	srv := &http.Server{
		Addr:              addr,
		Handler:           withNodeHeader(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Graceful shutdown keeps `docker compose down` fast; without it every
	// container waits out the 10s SIGTERM grace period.
	idleClosed := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("node=%s shutdown error: %v", nodeID, err)
		}
		close(idleClosed)
	}()

	log.Printf("node=%s listening on %s", nodeID, addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("node=%s listen error: %v", nodeID, err)
	}
	<-idleClosed
	log.Printf("node=%s stopped", nodeID)
}

// withNodeHeader stamps every response with the serving node's identity. The
// harness reads this for per-node attribution in later milestones. Note that
// the harness must still tally outcomes from status codes it observed itself —
// this header is diagnostic, not the source of truth.
func withNodeHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Node-Id", nodeID)
		next.ServeHTTP(w, r)
	})
}

// handlePing is the metered endpoint.
//
// Status codes:
//
//	200  admitted
//	400  no X-Customer-Id header
//	403  customer is not in configuration (no default limit is invented)
//	429  rate limited, with Retry-After
//	503  the limiter could not reach its state store -- FAIL CLOSED
//
// The 503 is deliberately not a 429. A 429 asserts "you exceeded your quota",
// which would be a lie when the real cause is that we could not count. Keeping
// them distinct means the failure is attributed to platform availability
// rather than to a quota decision.
func handlePing(w http.ResponseWriter, r *http.Request) {
	customerID := r.Header.Get("X-Customer-Id")
	if customerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"node_id": nodeID,
			"error":   "X-Customer-Id header is required",
		})
		return
	}

	out, err := limiter.Allow(r.Context(), customerID)
	if errors.Is(err, ErrUnknownCustomer) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"node_id":     nodeID,
			"customer_id": customerID,
			"error":       "unknown customer",
		})
		return
	}
	if err != nil {
		// Fail closed. Serving traffic we cannot count would be
		// over-admission, which is the error direction we are least willing to
		// accept.
		log.Printf("node=%s limiter error customer=%s: %v", nodeID, customerID, err)
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"node_id": nodeID,
			"error":   "rate limiter unavailable; request not counted",
		})
		return
	}

	// Diagnostic headers. The harness reads X-Node-Id for attribution but
	// always tallies outcomes from status codes it observed itself -- these
	// are for humans, not the source of truth.
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(out.EffectiveLimit))
	w.Header().Set("X-RateLimit-Contracted", strconv.Itoa(out.ContractedLimit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(max0(out.EffectiveLimit-out.WindowCount-boolToInt(out.Admitted))))
	w.Header().Set("X-Override-Active", strconv.FormatBool(out.OverrideActive))

	if !out.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(int(out.RetryAfter.Seconds())))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"node_id":          nodeID,
			"customer_id":      customerID,
			"error":            "rate limit exceeded",
			"effective_limit":  out.EffectiveLimit,
			"contracted_limit": out.ContractedLimit,
			"window_count":     out.WindowCount,
			"retry_after":      int(out.RetryAfter.Seconds()),
			"explanation":      out.Explanation,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"node_id":          nodeID,
		"customer_id":      customerID,
		"effective_limit":  out.EffectiveLimit,
		"contracted_limit": out.ContractedLimit,
		"override_active":  out.OverrideActive,
		"decided_at":       out.DecidedAt.UTC().Format(time.RFC3339Nano),
	})
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// handleHealthz reports liveness plus TCP reachability to Postgres.
//
// This is a deliberately shallow check: it dials the port and hangs up. It
// proves compose networking and startup ordering, which is what M1 is for. It
// does NOT prove credentials, database existence, or schema — those are
// verified in M3 when the first real query runs. Calling this "database
// healthy" would overstate what it tests.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	host := env("PGHOST", "postgres")
	port := env("PGPORT", "5432")

	status := http.StatusOK
	reachable := true
	detail := "tcp connect ok"

	if err := dialTCP(r.Context(), host, port, 2*time.Second); err != nil {
		status = http.StatusServiceUnavailable
		reachable = false
		detail = err.Error()
	}

	writeJSON(w, status, map[string]any{
		"node_id": nodeID,
		"status":  map[bool]string{true: "ok", false: "degraded"}[reachable],
		"postgres": map[string]any{
			"target":        net.JoinHostPort(host, port),
			"tcp_reachable": reachable,
			"detail":        detail,
			"checks":        "tcp only; credentials and schema verified in M3",
		},
	})
}

func dialTCP(ctx context.Context, host, port string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return fmt.Errorf("dial postgres: %w", err)
	}
	return conn.Close()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
