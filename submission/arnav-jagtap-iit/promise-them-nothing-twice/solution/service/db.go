package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	_ "github.com/lib/pq"
)

// openDB connects to Postgres and waits for it to be usable.
//
// The compose healthcheck already gates startup on pg_isready, but that only
// proves the port answers. This retries briefly so a node started by hand
// against a slow database does not die on the first attempt.
func openDB(ctx context.Context) (*sql.DB, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable",
			env("PGUSER", "relay"), env("PGPASSWORD", "relay"),
			env("PGHOST", "postgres"), env("PGPORT", "5432"),
			env("PGDATABASE", "relayapi"))
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Pool sizing is deliberately modest. Large enough not to be the
	// bottleneck at prototype scale (~20 rps), small enough that exhaustion
	// shows up as an observable symptom rather than being masked.
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)

	deadline := time.Now().Add(30 * time.Second)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = db.PingContext(pingCtx)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			db.Close()
			return nil, fmt.Errorf("database not reachable after 30s: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Fail fast if the schema is missing rather than discovering it on the
	// first request, where it would surface as a 503 to a customer.
	var ok bool
	err = db.QueryRowContext(ctx,
		`SELECT to_regclass('public.request_log') IS NOT NULL
		    AND to_regclass('public.decisions')   IS NOT NULL`).Scan(&ok)
	if err != nil || !ok {
		db.Close()
		return nil, fmt.Errorf("schema not present: run db/001_schema.sql (err=%v)", err)
	}

	return db, nil
}
