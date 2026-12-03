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
| `internal/handler` | The access guard, request/response helpers, health, `GET /catalog`, `GET /users/me`, `GET /users/me/limits`, `GET /wallets`, `GET /employees`, `POST /evidence`, `DELETE /evidence/{id}`, `POST /claims`, `GET /claims`, `GET /claims/{claimNo}`, `POST /claims/{claimNo}/withdrawal` |
| `internal/coins` | transaction-service client: the caller's own wallets (`Wallets`) and `Health` |
| `internal/hr` | HR Entity GraphQL client (status, lead, House) and its per-email cache; the paged list of active employees (`Employees`) and the `Directory` behind the organizer search (`Search`, `Find`) |
| `internal/repository` | MySQL access over the sqlc queries: the catalog read, the seed's `SyncCatalog`, the evidence uploads (`CreateUpload`, `CountUnattached`, `DeleteUnattached`), the send transaction (`InsertClaim`, `ClaimByRequest`), the reads (`ListClaims`, `ClaimDetail`) and the yearly limits (`Limits`) |
| `internal/catalog` | Catalog rules that need no database (the `Approver` kinds, `ResolveApprover`) |
| `internal/claims` | Claim rules that need no database: dates, note, evidence and links, organizer, hackathon name and its key, claim numbers |
| `internal/submit` | Sending a claim: the rules, HR (status, lead, House), the organizer directory, the wallets, then `InsertClaim` |
| `internal/evidence` | Azure Blob client for evidence files: `Put` (never overwrites), `Delete`, 15-minute read SAS from a user-delegation key, `Health`; and the file rules (`SniffType`, `CleanFileName`, `BlobPath`) |
| `internal/reqctx`, `apierror`, `httpsec`, `dbconn`, `migrate`, `testdb` | Shared plumbing, copied from the Swag Store backend |

## Developer guide

Requires Go 1.27.4 (the toolchain downloads it), MySQL 8.4 and `openssl` (for the test token).

```bash
cp .env.example .env
docker run -d --name rewards-mysql -e MYSQL_ROOT_PASSWORD=pw -e MYSQL_DATABASE=hris_rewards \
  -e MYSQL_USER=rewards -e MYSQL_PASSWORD=change-me -p 3306:3306 mysql:8.4   # the user and password .env.example uses
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make migrate
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make seed   # the catalog; safe to run again
make fakes            # in another terminal: fakes on 127.0.0.1:8081
go run ./cmd/server   # or: make build && ./server
curl http://localhost:8080/health/dependencies
```

`.env.example` already points the server at the fakes, so no further setup is needed:
`TRANSACTION_SERVICE_BASE_URL=http://127.0.0.1:8081`, `HR_ENTITY_BASE_URL=http://127.0.0.1:8081/graphql`,
`OAUTH2_TOKEN_URL=http://127.0.0.1:8081/token` (any client id and secret are accepted),
`AUTH_TOKEN_VALIDATOR_ENABLED=false` and `REWARDS_LAUNCH_DATE=2026-01-01` (a past date, so today's claims pass).
Without the fakes running, `/users/me` reports `hrAvailable: false`, `/wallets` answers 503 and `GET /employees` answers 503 `hr_unavailable`.

To call an endpoint, mint an unsigned token. With `AUTH_TOKEN_VALIDATOR_ENABLED=false` the server decodes any JWT
without checking its signature, and it needs the `email` and `userid` (or, without it, `sub`) claims:

```bash
b64() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }   # base64url, no padding
JWT="$(printf '{"alg":"none"}' | b64).$(printf '{"email":"you@wso2.com","userid":"u-1","given_name":"Ada","family_name":"Lovelace"}' | b64)."
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/users/me
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/wallets
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/catalog
```

Startup refuses `AUTH_TOKEN_VALIDATOR_ENABLED=false` unless every upstream is loopback. To act as another
employee, change `email`; the fakes' special names are listed under "API surface".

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
`GET /health` and `GET /health/dependencies` skip auth (dependencies: `database`, `transactionService`, `hrEntity`, `evidence`).
`GET /catalog` returns the launch date, the claim window and the active activity tree
(`Cache-Control: private, max-age=300`); it never calls HR or the wallet service.
`GET /users/me` returns `{email, firstName, lastName, hrAvailable, employeeStatus, canClaim, leadName, house}`; it
never fails because of HR (`hrAvailable: false` and four nulls when the caller's own lookup fails) and never returns
the lead's email. `GET /wallets` proxies the caller's own wallets, default first, `Cache-Control: no-store`; 503
`coins_unavailable` when transaction-service fails.
`GET /employees?q=` is the organizer search: `q` of at least 3 characters (else 400), at most 10 active employees
`[{email, firstName, lastName}]` whose first name, last name, full name or email starts with `q`, sorted by name, the
caller left out, rate limited to 60 a minute. The list of active employees is read from HR once per
`HR_DIRECTORY_TTL`, shared by every request, and an older copy is served while HR is down; with no copy yet it is
503 `hr_unavailable`. `hr.Directory.Find` checks one email against the same list (used to validate an organizer).
`POST /evidence` takes one `file` part of `multipart/form-data` (at most `EVIDENCE_MAX_UPLOAD_BYTES`, PDF, JPEG or PNG
judged from the bytes, at most 10 not yet sent per user) and answers 201 `{id, fileName, sizeBytes, contentType}`;
`DELETE /evidence/{id}` removes an own upload no claim has taken (204, otherwise 404). Both share the `evidence`
rate limit of 20 a minute. Unset `EVIDENCE_ACCOUNT_URL` makes uploads answer 503 `evidence_not_configured`.
`POST /claims` sends a claim (201 `Claim`; 200 with the first claim for a repeated `clientRequestId`), rate limited
to 10 a minute. It runs the claim rules first, then HR (status `Active` or `Marked leaver`, the lead for a Lead
activity, the House for a House activity; HR down is 503 `hr_unavailable`), the organizer directory and the caller's
own wallets, and stores the claim in one transaction with its yearly-limit slot, links, uploads, `SUBMITTED` event
and hackathon name. `GET /users/me/limits?year=` lists every active limited activity with the caller's count for the
year (the current UTC year by default).
`GET /claims?status=&limit=&offset=` lists the caller's claims, newest first, as `{items, total, counts}`: an item is
the `Claim` without `note`, `evidence`, `links` and `history`, and `counts` has all four states whatever `status` says
(`status` takes `WAITING`, `APPROVED`, `REJECTED` or `WITHDRAWN`, in either case; anything else is 400).
`GET /claims/{claimNo}` is the whole `Claim`, each file with a 15-minute read URL (`null` when evidence storage is off
or has no signing key); read URLs come from this route only, and a send or a list answers `url: null`. A claim number
that is not `RW-` and four or more digits is 400; someone else's claim is 404. Both answer `Cache-Control: no-store`.
`POST /claims/{claimNo}/withdrawal` withdraws a waiting claim (no body, 10 a minute with `POST /claims`) and answers the
whole `Claim` as GET does, `Cache-Control: no-store`. One transaction moves it to `WITHDRAWN` (only while it is still
`WAITING` at the version read), gives back its yearly slot if it took one (`counts_toward_limit`), frees its hackathon
name and adds a `WITHDRAWN` event. A claim that is not waiting is 409 `state_conflict`; of two parallel withdrawals one is
200 and the other 409. Someone else's or an unknown claim is 404.

The fakes (`make fakes`) treat any `@wso2.com` email as an employee: `Active` by default, `leaver…` is `Marked leaver`,
`left…` is `Left`. Every employee has the lead `lead.manager@wso2.com` and House 3 (Phoenix), except `nolead…` (no lead)
and `nohouse…` (no House). Everyone has two wallets, except `nowallet…`, who has none. The directory query behind
`GET /employees` lists ten people of every status (`jane.doe`, `john.smith`, `alex.kim`, `priya.shah`,
`sam.taylor`, the lead, and others), and honours the `Active` filter, so `GET /employees?q=jane` finds someone.

## Deployment and open items

Choreo Service `rewards-api`, Go buildpack, port 8080, `schemaFilePath: openapi.yaml`; see `.choreo/`. Before the
first deploy, and again for each environment:

- **Build variable `GOOGLE_BUILDABLE=./cmd/server`.** Without it the buildpack builds `.`, which has no Go files.
- **Endpoint security on.** The gateway sets `x-jwt-assertion` only for a secured endpoint; without it every call is 401.
- **transaction-service audience.** It reads `JWT_AUDIENCE` (and `USER_JWT_AUDIENCE`, which defaults to it) and
  checks it only when set. Check both in each Choreo environment. Unset: nothing to do. Set to another app's
  client id (the Swag Store's, say): Rewards' `GET /wallets/me` gets 401, which surfaces as 503
  `coins_unavailable`, and nobody can claim. Then transaction-service must accept a list of audiences and
  include Rewards' client id, a change to another service that needs its owners' agreement.
- **`X-User-Assertion` pass-through.** Confirm the transaction-service gateway passes it and accepts Rewards'
  assertion, as for the Swag Store.
- **Database.** `make migrate` runs before each deploy with schema-owner rights; the service's own database user
  has DML only. The service refuses to start unless the newest migration is applied.
- **Request body size.** The gateway must pass a 5 MiB body for `POST /evidence`; the Swag Store confirmed this
  for its own upload endpoint, so confirm it for this one.
- **HR entity URL.** `HR_ENTITY_BASE_URL` is the GraphQL endpoint, so it ends in `/graphql`.
- **Evidence storage (once per environment).** A private container `rewards-evidence`; the backend identity needs
  Storage Blob Data Contributor on the container and Storage Blob Delegator on the account.
