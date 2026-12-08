BINARY := server

.PHONY: all vet test test-integration build generate sql migrate seed fakes lint clean

all: build

vet:
	go vet ./...

# Unit tests only: no database, network or env vars needed.
test: vet
	go test -race ./...

# Integration tests on a real MySQL 8.4. REWARDS_TEST_DATABASE_URL is a go-sql-driver DSN
# whose user may create and drop databases, e.g. root:pw@tcp(127.0.0.1:3306)/
test-integration:
	@test -n "$$REWARDS_TEST_DATABASE_URL" || (echo "set REWARDS_TEST_DATABASE_URL"; exit 1)
	go test -race -count=1 ./internal/migrate/... ./internal/repository/... ./internal/jobs/... ./internal/sqlscripts/... ./cmd/seed/...

build: test
	go build -o $(BINARY) ./cmd/server

# Regenerates internal/store from migrations/ and queries/. The output is committed.
generate:
	sqlc generate

# Writes the SQL files for DevOps into resources/ from migrations/ and the starting catalog. The output is
# committed; run it in the same change as a new migration or a catalog edit (make test fails while they differ).
sql:
	go run ./cmd/sqlscripts

# Applies migrations/*.sql not yet in rw_applied_migrations. Needs schema-owner rights.
# Reads DATABASE_URL, or DB_HOST, DB_PORT, DB_USER, DB_PASSWORD, DB_NAME (DB_TLS=false locally).
migrate:
	go run ./cmd/migrate

# Loads the activity catalog (design §4) by slug. Idempotent; run it after migrate. Same database settings.
seed:
	go run ./cmd/seed

# Local fakes of transaction-service, HR entity and a token endpoint on 127.0.0.1:8081.
fakes:
	go run ./cmd/fakes

lint:
	go vet ./...
	gosec -fmt=text ./...
	govulncheck ./...

clean:
	rm -f $(BINARY)
