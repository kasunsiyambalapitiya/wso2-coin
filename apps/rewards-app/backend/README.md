# Rewards backend

Go service for WSO2 Rewards: the activity catalog, coin claims with evidence, and claim tracking. One WSO2
is its only client. It runs on Choreo and owns its own MySQL database. In milestone 1 it moves no coins.

Conventions: [CLAUDE.md](CLAUDE.md). Pre-PR checklist: [review.md](review.md).

## Architecture

```
One WSO2 ──► Choreo gateway ──x-jwt-assertion──► Gin router
                                                   │  SecurityHeaders → CorrelationID → Logger → Recovery → CORS → Auth
                                                   │  route(method, path, Perm*, [rate limit], handler)
                                                   ▼
                                          handler ──► repository ──► MySQL (sqlc in internal/store)
```

| Package | Role |
|---|---|
| `cmd/server` | Composition root: config, DB, handlers, route table, shutdown |
| `cmd/migrate` | `make migrate`: applies `migrations/*.sql` and records them in `rw_applied_migrations` |
| `cmd/fakes` | `make fakes`: local fakes of transaction-service (`/wallets/me`), HR Entity GraphQL and a token endpoint, on `127.0.0.1:8081` |
| `cmd/seed` | `make seed`: the 16 activities of design §4, upserted by slug (idempotent; a slug no longer listed is set inactive, never deleted) |
| `internal/middleware` | Gin middleware chain and per-user rate limits |
| `internal/handler` | The access guard, request/response helpers, health, `GET /catalog`, `GET /users/me`, `GET /wallets` |
| `internal/coins` | transaction-service client: the caller's own wallets (`Wallets`) and `Health` |
| `internal/hr` | HR Entity GraphQL client (status, lead, House) and its per-email cache |
| `internal/repository` | MySQL access over the sqlc queries: the catalog read and the seed's `SyncCatalog` |
| `internal/catalog` | Catalog rules that need no database (the `Approver` kinds) |
| `internal/reqctx`, `apierror`, `httpsec`, `dbconn`, `migrate`, `testdb` | Shared plumbing, copied from the Swag Store backend |

The packages for claims and evidence arrive with their features.

## Developer guide

Requires Go 1.27.4 (the toolchain downloads it) and MySQL 8.4.

```bash
cp .env.example .env
docker run -d --name rewards-mysql -e MYSQL_ROOT_PASSWORD=pw -e MYSQL_DATABASE=hris_rewards \
  -e MYSQL_USER=rewards -e MYSQL_PASSWORD=change-me -p 3306:3306 mysql:8.4   # the user and password .env.example uses
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make migrate
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make seed   # the catalog; safe to run again
go run ./cmd/server   # or: make build && ./server
curl http://localhost:8080/health/dependencies
```

The token needs `email` and `userid` (or, without it, `sub`) claims. With `AUTH_TOKEN_VALIDATOR_ENABLED=false`
any JWT shape is decoded without a signature check; startup refuses that unless every upstream is loopback.

| Command | What it does |
|---|---|
| `make test` | `go vet` + unit tests with `-race`. No services needed |
| `make test-integration` | Integration tests on real MySQL (`REWARDS_TEST_DATABASE_URL`, a user that may create databases) |
| `make generate` | `sqlc generate` (output in `internal/store` is committed) |
| `make migrate` | Applies new migrations. Needs schema-owner rights |
| `make seed` | Loads or updates the activity catalog. Idempotent |
| `make fakes` | Serves the local upstream fakes on `127.0.0.1:8081` (what `.env.example` points at). Loopback only, no verification |
| `make lint` | `go vet`, `gosec`, `govulncheck` |

## Configuration reference

| Var | Required | Default | Description |
|---|---|---|---|
| `PORT` | No | `8080` | Listen port |
| `REST_READ_TIMEOUT` · `REST_WRITE_TIMEOUT` | No | `60s` | Server timeouts |
| `UPSTREAM_TIMEOUT` | No | `25s` | Every upstream call |
| `CORS_ALLOWED_ORIGINS` | No | none | Comma list; local only (the gateway does CORS) |
| `JOBS_ENABLED` | No | `true` | `false` turns the background jobs off on this replica |
| `AUTH_JWKS_ENDPOINT` · `AUTH_ISSUER` · `AUTH_AUDIENCE` | Yes | — | Token checks. Audience is a comma list |
| `AUTH_TOKEN_VALIDATOR_ENABLED` | No | `true` | `false` = decode only; loopback upstreams only |
| `AUTH_ALLOWED_EMAIL_DOMAINS` | No | `wso2.com` | Other domains get 403 `not_wso2` |
| `DATABASE_URL` or `DB_HOST` · `DB_PORT` · `DB_USER` · `DB_PASSWORD` · `DB_NAME` | Yes | port `3306` | MySQL |
| `DB_TLS` · `DB_CA_CERT` | No | `true` · none | TLS to MySQL; PEM for a private CA (`\n` allowed) |
| `DB_MAX_OPEN_CONNS` | No | `10` | Pool size; idle = half |
| `OAUTH2_CLIENT_ID` · `OAUTH2_CLIENT_SECRET` · `OAUTH2_TOKEN_URL` | Yes | — | Rewards' own client-credentials app (secret in a Choreo secret) |
| `TRANSACTION_SERVICE_BASE_URL` · `_SCOPES` | URL yes | — | wso2-coin transaction-service |
| `HR_ENTITY_BASE_URL` · `_SCOPES` | URL yes | — | HR Entity GraphQL endpoint |
| `HR_ENTITY_TOKEN_URL` · `_CLIENT_ID` · `_CLIENT_SECRET` | No | shared app | HR's own app, if it needs one |
| `HR_CACHE_TTL` | No | `1h` | One employee's status and lead |
| `HR_DIRECTORY_TTL` | No | `24h` | The active-employee list behind the organizer search |
| `REWARDS_LAUNCH_DATE` | Yes | — | `YYYY-MM-DD`. The earliest date a claim may name |
| `REWARDS_CLAIM_WINDOW_DAYS` | No | `0` | How many days back a claim may name. `0` = no limit. Negative stops startup |
| `EVIDENCE_ACCOUNT_URL` | No | none | `https://<account>.blob.core.windows.net`. Unset = uploads off. No path or query (a path only for the loopback emulator) |
| `EVIDENCE_CONTAINER` | No | `rewards-evidence` | The private evidence container (Azure naming rules) |
| `EVIDENCE_MAX_UPLOAD_BYTES` | No | `5242880` | The largest file accepted |
| `EVIDENCE_ORPHAN_TTL` | No | `24h` | Unattached uploads older than this are deleted |
| `AZURE_TENANT_ID` · `AZURE_CLIENT_ID` · `AZURE_CLIENT_SECRET` | No | managed identity | An app registration for Blob (secret in a Choreo secret). Without a secret the managed identity is used |
| `EVIDENCE_ACCOUNT_KEY` | No | none | Local emulator only; refused with any non-loopback account URL |

Every base URL must be `https` (loopback `http` is allowed). Malformed values stop startup and are named.

## API surface

`openapi.yaml` documents every route; `TestEveryRegisteredRouteIsInOpenAPI` keeps it complete and
`TestRoutePermissionMatrix` checks every route for a missing token, a foreign email domain and a valid user.
`GET /health` and `GET /health/dependencies` skip auth (dependencies: `database`, `transactionService`, `hrEntity`).
`GET /catalog` returns the launch date, the claim window and the active activity tree
(`Cache-Control: private, max-age=300`); it never calls HR or the wallet service.
`GET /users/me` returns `{email, firstName, lastName, hrAvailable, employeeStatus, canClaim, leadName, house}`; it
never fails because of HR (`hrAvailable: false` and four nulls when the caller's own lookup fails) and never returns
the lead's email. `GET /wallets` proxies the caller's own wallets, default first, `Cache-Control: no-store`; 503
`coins_unavailable` when transaction-service fails.

The fakes (`make fakes`) treat any `@wso2.com` email as an employee: `Active` by default, `leaver…` is `Marked leaver`,
`left…` is `Left`. Every employee has the lead `lead.manager@wso2.com` and House 3 (Phoenix), except `nolead…` (no lead)
and `nohouse…` (no House). Everyone has two wallets, except `nowallet…`, who has none.
