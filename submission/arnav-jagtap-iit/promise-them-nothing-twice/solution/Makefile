.PHONY: up down test test-db verify verify-m1 verify-m2 verify-m3 verify-m5 verify-m6 logs ps rebuild

# Bring up the full topology and wait for every service to report healthy.
# --wait makes this synchronous, so `make up && make verify` is safe.
up:
	docker compose up -d --build --wait

# Unit tests only: override evaluation and config validation. No database needed.
test:
	cd service && go test ./...

# Full test suite including limiter integration tests. Needs the stack running
# (`make up`), and uses the Postgres published on localhost:5432.
test-db:
	cd service && TEST_DATABASE_URL="postgres://relay:relay@localhost:5432/relayapi?sslmode=disable" \
		go test -p 1 -v ./...

# Prove the topology: node identity, Postgres reachability, LB distribution.
verify-m1:
	./scripts/verify-m1.sh

# Prove config loading and override evaluation across all three nodes.
verify-m2:
	./scripts/verify-m2.sh

# Prove the limiter over HTTP on a single node, incl. concurrent burst.
verify-m3:
	./scripts/verify-m3.sh

# Prove multi-node correctness across app1/app2/app3. Needs the stack running.
# The node-kill scenario runs `docker compose stop/start app2`; override with
# KILL_CMD / RESTART_CMD, or pass -skip-kill.
verify-m5:
	cd harness && go run . $(ARGS)

# Final verification. Restarts the app nodes with a short window for the
# boundary-sensitive checks, then restores the 60s production window.
verify-m6:
	./scripts/verify-m6.sh

verify: verify-m1 verify-m2 verify-m3 verify-m5 verify-m6

down:
	docker compose down -v

logs:
	docker compose logs -f --tail=50

ps:
	docker compose ps

rebuild:
	docker compose build --no-cache
