# Rewards backend

Go service for WSO2 Rewards: the activity catalog, coin claims with evidence, and claim tracking. One WSO2
is its only client. It runs on Choreo and owns its own MySQL database. Approving a claim queues its coins to be paid, within a minute, from Rewards' own treasury wallet, through transaction-service (see "Payout"), which must have transfer references (wso2-coin #56).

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
| `cmd/fakes` | `make fakes`: local fakes of transaction-service (`/wallets/me`, and the treasury wallet: `/wallets/master/balance`, `/wallets/master/transfer`, `/transactions/{reference}`, `PUT /fake/treasury-balance`), HR Entity GraphQL, email-service (`POST /send-email`, and `GET /sent` for the last 50 emails it was given) and a token endpoint, on `127.0.0.1:8081` |
| `cmd/seed` | `make seed`: loads the 16 activities of design §4 into a catalog that never had an item, and does nothing to a catalog that has any category row, a retired one included, or any catalog audit row (it prints `catalog: has or had items, seed skipped`), so it never undoes a manager's edit or gives a new item a deleted one's slug; with a local Azurite (`EVIDENCE_ACCOUNT_KEY`) it also creates the evidence container, on every run |
| `internal/middleware` | Gin middleware chain and per-user rate limits |
| `internal/handler` | The access guard (permissions, roles and the approvals `Viewer`, all read from the token's groups), request/response helpers, health, `GET /catalog`, `GET /users/me`, `GET /users/me/limits`, `GET /wallets`, `GET /employees`, `POST /evidence`, `DELETE /evidence/{id}`, `POST /claims`, `GET /claims`, `GET /claims/{claimNo}`, `POST /claims/{claimNo}/withdrawal`, `GET /approvals/queue`, `GET /approvals/waiting`, `GET /approvals/decided`, `GET /approvals/claims/{claimNo}`, `POST /approvals/claims/{claimNo}/rejection`, `POST /approvals/claims/{claimNo}/approval`, the catalog management routes under `/admin` (`AdminCatalogHandler`) and the People Operations payments under `/admin` (`PaymentsHandler`: the list, a retry by hand, which queues the payment for the retry job, and the treasury); `NoStore` |
| `internal/coins` | transaction-service client: the caller's own wallets (`Wallets`), the treasury's `Transfer` (idempotent on its reference), `Transaction` (a lookup by reference), `MasterBalance` and `Treasury` (the master wallet's address), and `Health` |
| `internal/hr` | HR Entity GraphQL client (status, lead, House) and its per-email cache (`Lookup`, and `Refresh`, which asks HR whatever the cache holds); the paged list of active employees (`Employees`) and the `Directory` behind the organizer search (`Search`, `Find`) |
| `internal/repository` | MySQL access over the sqlc queries: the catalog read, the seed's `SeedCatalog` (`SyncCatalog` is the same writes without the empty check, for test fixtures), the catalog management (`AdminCatalog`, `CatalogAudit`, `CreateCategory` and its two siblings, `UpdateCategory` and its two siblings, `MoveCatalogItem`, `RetireCatalogItem`, `RestoreCatalogItem`, `DeleteCatalogItem`), the evidence uploads (`CreateUpload`, `CountUnattached`, `DeleteUnattached`), the send transaction (`InsertClaim`, `ClaimByRequest`), the withdrawal transaction (`WithdrawClaim`), the reads (`ListClaims`, `ClaimDetail`), the approver's reads (`IsNamedApprover`, `RoutedQueue`, `WaitingQueue`, `DecidedBy`, `ClaimForApproval`) the rejection transaction (`RejectClaim`, over `decide` and `releaseHolds`, which `WithdrawClaim` shares), the approval transaction (`ApproveClaim`: the same `decide`, then the claim's payment row, due at once) and the payments (`rw_payments`: `DuePayments`, `QueuePayment`, `MarkPaid`, `MarkFailed`, `PaymentsForClaims`, `ListPayments`, `FailedPaymentsSince`), the yearly limits (`Limits`), the email outbox (`QueueEmail`, and the sender's `ClaimDueEmails`, `ReleaseEmails`, `EmailSent`, `EmailRetry`, `EmailFailed`, and the retention's `DeleteSettledEmails` and `DeleteUnsentEmails`; nothing is queued until `EnableEmail`), and what the jobs need: the job lock and state (`WithJobLock`, `GetJobState`, `SaveJobState`) and the cleanup's reads and deletes (`OrphanUploads`, `DeleteUpload`, `KnownBlobPaths`) |
| `internal/catalog` | Catalog rules that need no database (the `Approver` kinds, `ResolveApprover`, `ValidSlug`, the field rules `CheckCategory`, `CheckSubcategory` and `CheckActivity`, and the id slugs `Slug` and `SlugCandidate`) |
| `internal/approvals` | Approver rules that need no database (`Viewer`, `RoutedTo`, `MayDecide`, `MayView`, `MayOpenEvidence` and its `EvidenceWindow`, `CheckReason`) and the `Service` that opens a claim for its approver (`Detail`), rejects one (`Reject`) and approves one (`Approve`: it reads the employee's HR status fresh and rejects the claim instead when they have left; otherwise it writes the payment, and the retry job pays it) |
| `internal/payout` | Pays an approved claim from the treasury, once per claim: the transfer reference (`Reference`), the pinned-wallet check (`TreasuryGuard`), one attempt (`Pay`), the due payments (`RunDue`, what the `payment_retry` job runs and the only place a payment is paid), and the failure codes and their back-off |
| `internal/claims` | Claim rules that need no database: dates, note, evidence and links, organizer, hackathon name and its key, claim numbers |
| `internal/submit` | Sending a claim: the rules, HR (status, lead, House), the organizer directory, the wallets, then `InsertClaim` |
| `internal/evidence` | Azure Blob client for evidence files: `Put` (never overwrites; the content type and download name's extension come from the path's), `Delete`, `List` (the cleanup's view of its own `claims/{installId}/`), `EnsureContainer` (the local seed), 15-minute read SAS from a user-delegation key, `Health`; and the file rules (`SniffType`, over the one table of accepted types, `CleanFileName`, `DownloadName`, `BlobPath`, `Prefix`, `ValidInstallID`) |
| `internal/jobs` | The job runner (one goroutine per job, a MySQL `GET_LOCK` per job so one replica runs it), `Outbox`, the email sender every 15 seconds, `OutboxRetention`, the hourly delete of settled emails, `EvidenceCleanup`, the hourly cleanup, and `FailedPaymentsDigest`, the daily email about payments that keep failing (see Background jobs) |
| `internal/notifications` | The email-service client (`NewEmailClient`, `SendEmail`, `Health`), the debug redirect (`WithDebugRedirect`) and Rewards' four email templates (`Render`); copied from the Swag Store, with Rewards' changes (see CLAUDE.md) |
| `internal/reqctx`, `apierror`, `httpsec`, `dbconn`, `migrate`, `testdb` | Shared plumbing, copied from the Swag Store backend |

## Developer guide

Requires Go 1.27.5 (the toolchain downloads it), MySQL 8.4 and `openssl` (for the test token).

```bash
cp .env.example .env
docker run -d --name rewards-mysql -e MYSQL_ROOT_PASSWORD=pw -e MYSQL_DATABASE=hris_rewards \
  -e MYSQL_USER=rewards -e MYSQL_PASSWORD=change-me -p 127.0.0.1:3306:3306 mysql:8.4   # the user and password .env.example uses; this machine only
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make migrate
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make seed   # fills a catalog that never had an item; one with a category or an audit row is left as it is
make fakes            # in another terminal: fakes on 127.0.0.1:8081
go run ./cmd/server   # or: make build && ./server
curl http://localhost:8080/health/dependencies
```

`.env.example` already points the server at the fakes, so no further setup is needed:
`TRANSACTION_SERVICE_BASE_URL=http://127.0.0.1:8081`, `HR_ENTITY_BASE_URL=http://127.0.0.1:8081/graphql`,
`OAUTH2_TOKEN_URL=http://127.0.0.1:8081/token` (any client id and secret are accepted),
`AUTH_TOKEN_VALIDATOR_ENABLED=false`, `REWARDS_ENVIRONMENT=local` (no email rule; see "Configuration reference"), `REWARDS_LAUNCH_DATE=2026-01-01` (a past date, so today's claims pass) and `REWARDS_TREASURY_WALLET_ADDRESS`, the fakes' treasury wallet (see "The local fakes").
With `REWARDS_PRODUCTION_HOSTS` unset, startup logs one WARN that the upstreams and the database cannot be checked against production's; locally that is expected.
Without the fakes running, `/users/me` reports `hrAvailable: false`, `/wallets` answers 503, and `GET /employees` and an approval answer 503 `hr_unavailable` (an approval reads the employee's HR status first, so without HR nothing is stored).
A local database migrated before `rw_install` was added to `0001` has no install id, so the server refuses to start
("rw_install has no row") and `make migrate` does not run `0001` again: drop and recreate the database, then
migrate and seed again.

### Evidence files with Azurite

Evidence files go to a private Blob container. To try uploads locally, run Azurite, Microsoft's Blob emulator,
and point the service at it with its published development key (the commented block in `.env.example`). Without
`EVIDENCE_ACCOUNT_URL` the service still runs: uploads answer 503 `evidence_not_configured` and a claim can be
sent with links only.

```bash
docker run -d --name rewards-azurite -p 127.0.0.1:10000:10000 \
  mcr.microsoft.com/azure-storage/azurite azurite-blob --blobHost 0.0.0.0 --skipApiVersionCheck
# the server reads .env (uncomment EVIDENCE_ACCOUNT_URL and EVIDENCE_ACCOUNT_KEY there); make seed reads only the
# environment, so export the same two for it:
export EVIDENCE_ACCOUNT_URL=http://127.0.0.1:10000/devstoreaccount1 EVIDENCE_ACCOUNT_KEY=<Azurite's key>
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_rewards' make seed   # also creates the rewards-evidence container
go run ./cmd/server
curl -H "x-jwt-assertion: $JWT" -F file=@receipt.pdf http://localhost:8080/evidence     # 201 {"id": ...}
```

`make seed` creates the container only when `EVIDENCE_ACCOUNT_KEY` is set, which the service accepts only for a
loopback account URL; in Azure, ops create it (see Deployment). The evidence cleanup job runs hourly (its first run
two minutes after the start) whenever evidence storage is set up, the email outbox job every 15 seconds whenever
`EMAIL_BASE_URL` is set, and the outbox retention job hourly always (see Emails and Background jobs);
`JOBS_ENABLED=false` turns them all off for a local run, the payment retry too, so with it no payment is made: an approved claim
stays `PENDING` and a retry by hand only queues (see Payout).

To call an endpoint, mint an unsigned token. With `AUTH_TOKEN_VALIDATOR_ENABLED=false` the server decodes any JWT
without checking its signature, and it needs the `email` and `userid` (or, without it, `sub`) claims:

```bash
b64() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }   # base64url, no padding
JWT="$(printf '{"alg":"none"}' | b64).$(printf '{"email":"you@wso2.com","userid":"u-1","given_name":"Ada","family_name":"Lovelace"}' | b64)."
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/users/me
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/wallets
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/catalog
```

Startup refuses `AUTH_TOKEN_VALIDATOR_ENABLED=false` outside `REWARDS_ENVIRONMENT=local`, and unless every upstream and the evidence storage are loopback, and
the server then listens on `127.0.0.1` only and answers 403 to a request whose `Host` is not `localhost`, `127.0.0.1`
or `[::1]` (a web page that rebinds its own name to 127.0.0.1 cannot reach it), so a hand-made token works only from
your machine. The database may be
elsewhere, for a run that debugs against Stage data: startup then warns that any token made on this machine can read
and change that database's data. To act as another
employee, change `email`; the fakes' special names are listed under "API surface".

### Postman

`postman/collections/Rewards API` is a Postman v3 collection that covers the employee routes, every catalog
management route and the payout routes (77 requests, with a test on each). Use it with the `Rewards local`
environment in `postman/environments`. With `mintLocalToken=true` and an empty `jwtAssertion`, the collection builds
an unsigned token from `userEmail`, `userId`, `userFirstName`, `userLastName` and `userGroups` (a comma list, the
token's `groups` claim: the Catalog management folder needs a group of the service's `AUTH_CATALOG_MANAGER_GROUPS`
and the Payments folder one of `AUTH_PEOPLE_OPS_GROUPS`; the environment's `rewards-catalog-managers,rewards-people-ops`
are the values of `.env.example`), so it works only against a service started with `AUTH_TOKEN_VALIDATOR_ENABLED=false`.
The Approvals folder decides a claim as the lead the fakes give every employee (`approverEmail`, no group needed) with
a token of its own, minted the same way; `approverJwtAssertion` takes a real one. It mints only
when `baseUrl` is `localhost`, `127.0.0.1` or `[::1]`: any other host stops the request with an error.
The collection sends only `x-jwt-assertion`: use it against a local service, or one reached directly with a real
`jwtAssertion` and `mintLocalToken=false`. Through the Choreo gateway the client must send a bearer access token,
which the collection does not.
The folders are in end-to-end order: catalog, wallets, an evidence upload (`postman/fixtures/evidence-sample.pdf`,
553 bytes), a claim for `external-certification` and its replay, the claim listed, read and withdrawn (twice, the
second is 409 `state_conflict`), the rule refusals (`date_before_launch`, `event_name_required`,
`event_already_claimed`, a malformed claim number) and the yearly limits. The Catalog management folder (after Catalog)
makes two categories, two sub-categories and two activities of its own, with names that carry a new suffix on every
run, edits, moves, retires, restores and deletes them, reads their history and checks that the seeded catalog is as
it was; a run leaves nothing behind but the history, so it can be repeated. The Approvals folder (after Claims) sends
one more claim, with a link and no file, has its lead read and approve it, and tries the refusals (the claimant's own
claim is 403 `own_claim`, a second approval 409 `already_decided`); the Payments folder follows the payment that approval
queued (`GET /admin/payments`, a retry by hand, which meets 409 if the retry job, every 30 seconds, has already paid or
is sending it) and reads `GET /admin/treasury`, which needs the local server to run with the treasury pin of
`.env.example`. Responses fill the ids the next requests need
(the collection variables `claimNo`, `evidenceId`, `walletAddress` and others; the environment holds only the inputs,
so a run leaves the tracked environment file unchanged), so a full run passes on a freshly seeded database with the
fakes and Azurite running, and can be repeated.

```bash
# run from apps/rewards/backend: the upload's file path is relative to the shell's current directory
# (the CLI's --working-dir does not change it)
postman collection run "postman/collections/Rewards API" -e "postman/environments/Rewards local.environment.yaml"
postman collection lint "postman/collections/Rewards API"
```

Sending and withdrawing a claim share a limit of 10 a minute per user and one run uses 10; the catalog writes and the
decisions share the admin limit of 60 a minute, which the Catalog management folder (33) and the Approvals and Payments
folders (a few more) stay under, and the reads share 120 a minute, well above the run's: wait a minute between runs.
Without Azurite the two uploads answer 503 `evidence_not_configured` and the claim requests that follow fail.
When a route changes, update `openapi.yaml` and the matching request file.
`.postman/` is git-ignored: linking the folder to a Postman workspace writes your own workspace id there.

| Command | What it does |
|---|---|
| `make test` | `go vet` + unit tests with `-race`. No services needed |
| `make test-integration` | Integration tests on real MySQL (`REWARDS_TEST_DATABASE_URL`, a user that may create databases) |
| `make generate` | `sqlc generate` (output in `internal/store` is committed) |
| `make migrate` | Applies new migrations. Needs schema-owner rights |
| `make seed` | Fills an activity catalog that never had an item only: a catalog that has any category, or any catalog audit row, is left as it is. With `EVIDENCE_ACCOUNT_URL` and `EVIDENCE_ACCOUNT_KEY` set (Azurite) it also creates the evidence container, whether or not it seeded |
| `make fakes` | Serves the local upstream fakes on `127.0.0.1:8081` (what `.env.example` points at). Loopback only, no verification |
| `make lint` | `go vet`, `gosec`, `govulncheck` |

## Database scripts for DevOps

`resources/dbscripts/` holds plain SQL for a DevOps engineer who sets up or updates a database with the `mysql`
client, without Go or `make` (`make migrate` and `make seed` are for local work: these scripts apply the same
migrations and the same starting catalog). Use the scripts of the release you deploy. Run them as the schema owner (a
user that may create tables), in one session and without `--force`, before the deploy that needs them. The service
refuses to start until the newest migration of its code is recorded in `rw_applied_migrations` (and `rw_install` holds
the install id). Each script sets its own session character set and time zone, so the client's default does not
matter.

- **New environment (an empty database):** run `resources/dbscripts/schema.sql` once,
  `mysql -u <schema owner> -p <database> < resources/dbscripts/schema.sql`. It creates every table, records each
  migration in `rw_applied_migrations` and loads the starting activity catalog (what `make seed` loads, and only when the database has no category yet; it
  reads the categories only, where `make seed` also reads the catalog audit, which a new database has none of). Run
  it on a new database only: a second run changes nothing while the catalog still has a category.
- **Existing environment (made from an earlier `schema.sql`):** run the files of `resources/dbscripts/migrations/` that
  are not applied yet, in the order of their numbers, each once,
  `mysql -u <schema owner> -p <database> < resources/dbscripts/migrations/<file>.sql`. A file is
  `NNNN_<short-feature-description>_<YYYYMMDD>.sql`: its number counts the files of that folder (from `0001`), not the
  Go migrations, and the date is the feature's. The header of a file names the Go migration it carries and its last
  statement records that name in `rw_applied_migrations`, so
  `SELECT filename FROM rw_applied_migrations ORDER BY filename;` tells which files are applied: skip a file whose
  Go migration is listed. If a file stops with an error, fix the cause and run the same file again. MySQL commits each
  `CREATE TABLE` on its own, so the tables before the error stay, and a second run adds only what is missing: a file
  that holds only `CREATE TABLE IF NOT EXISTS` and the `INSERT IGNORE` of its tracking row can be run any number of
  times, and a file that holds anything else (an `ALTER TABLE`, an `INSERT`) says in its header how to run it again.
  The folder appears with the first database change after `schema.sql`'s first version.

After an update, and before the deploy, run `SELECT filename FROM rw_applied_migrations ORDER BY filename;` and
check that it lists the name of every Go migration in the release's `migrations/` folder, not only the newest: the service checks only the newest
one, so a skipped migration goes unnoticed until something needs its table (a missing `rw_email_outbox` fails every
claim and rejection once email is on).

Every PR that changes the database updates `schema.sql` and, after the first one, adds a file to `dbscripts/migrations`,
besides the Go migration in `migrations/` (CLAUDE.md, "Gotchas").

## Configuration reference

Env vars only; real environment variables win over `.env`. **Required** means startup exits, naming the variable,
when it is unset or empty. A malformed value stops startup too, and every problem is named at once.

| Var | Required | Default | Description |
|---|---|---|---|
| `REWARDS_ENVIRONMENT` | Yes | none | The deployment this is: `local`, `dev`, `stage` or `production`, in lower case. Anything else stops startup, naming the values allowed. It decides what startup enforces (see "What each environment enforces" below) and is the first field of `security_settings` |
| `REWARDS_PRODUCTION_HOSTS` | No (warns) | none | Outside production: the host names of production's upstreams and database, comma separated, with no scheme, port or path (an IP address is allowed, IPv6 without brackets), for example `transactions.prod.example,hr.prod.example,db.prod.example`. Startup stops when the host of `TRANSACTION_SERVICE_BASE_URL`, `HR_ENTITY_BASE_URL`, `OAUTH2_TOKEN_URL`, `HR_ENTITY_TOKEN_URL`, `EMAIL_BASE_URL`, `EVIDENCE_ACCOUNT_URL` or the database (`DB_HOST`, or the address in `DATABASE_URL`; a Unix socket has none) is one of them (case-insensitive, exact: a subdomain is not a match), naming the variable but not the URL or the DSN. `AUTH_JWKS_ENDPOINT` and `REWARDS_WEB_URL` are not checked: production and Stage may share the identity provider's host. A malformed item, or a value with no host in it (`,`), stops startup. Unset outside production: one startup WARN that the upstreams and the database cannot be checked. Ignored in production. `security_settings` logs whether the check is on and how many hosts it has, not the hosts. The database stays out of the `AUTH_TOKEN_VALIDATOR_ENABLED=false` loopback rule: a local run may use a Stage database |
| `PORT` | No | `8080` | Listen port |
| `REST_READ_TIMEOUT` | No | `60s` | HTTP server read timeout |
| `REST_WRITE_TIMEOUT` | No | `60s` | HTTP server write timeout |
| `UPSTREAM_TIMEOUT` | No | `25s` | Every upstream call, and each Blob call; the email client's timeout is this or 30 seconds, whichever is less (a send must end inside the last minute of the outbox lease) |
| `CORS_ALLOWED_ORIGINS` | No | none | Comma list; local only (the gateway does CORS) |
| `JOBS_ENABLED` | No | `true` | `false` (or `0`, `no`) turns the background jobs off on this replica: the email outbox (`email_outbox`, which runs only with `EMAIL_BASE_URL` set), its retention (`email_outbox_retention`, which runs whenever jobs are on), the evidence cleanup and retention (`evidence_cleanup` and `evidence_retention`, which run only with `EVIDENCE_ACCOUNT_URL` set), the payment retry (`payment_retry`) and the failed-payments digest (`payments_failed_digest`), both of which run whenever jobs are on. **`payment_retry` is the only thing that pays a payment**, so with jobs off on every replica no payment is made: approvals stay `PENDING` ("coins on the way"), a retry by hand only queues, and nothing is lost or paid twice; the payments are paid by the next run once any replica has jobs on again. With `EMAIL_BASE_URL` set, a replica with jobs off still queues emails, and when no replica has jobs on nothing sends them (they go out together once jobs are on). A replica with jobs off logs one `jobs_disabled` WARN at startup (the payouts), and with email on one `email_jobs_disabled` WARN too (the emails). Anything but a boolean stops startup |
| `AUTH_JWKS_ENDPOINT` | Yes | none | JWKS URL the token signature is checked against (`https`) |
| `AUTH_ISSUER` | Yes | none | Expected token issuer |
| `AUTH_AUDIENCE` | Yes | none | Expected audience; a comma list |
| `AUTH_TOKEN_VALIDATOR_ENABLED` | No | `true` | `false` = decode only, no signature check. Allowed only with `REWARDS_ENVIRONMENT=local`: `dev`, `stage` and `production` refuse it at startup. Startup also refuses it unless every upstream and the evidence storage are loopback; the server then listens on `127.0.0.1` only. A remote database is allowed, with a warning |
| `AUTH_ALLOWED_EMAIL_DOMAINS` | No | `wso2.com` | Comma list; other domains get 403 `not_wso2` |
| `AUTH_PEOPLE_OPS_GROUPS` | No (warns) | none | Comma list of token `groups` values that make a caller People Operations (`people_ops`). Exact match, nothing cached. Unset: nobody holds the role |
| `AUTH_CATALOG_MANAGER_GROUPS` | No (warns) | none | Comma list of token `groups` values that make a caller a Catalog Manager (`catalog_manager`). Unset: nobody holds the role |
| `REWARDS_HOUSE_APPROVER_GROUPS` | No (warns) | none | `houseId:group` pairs, comma separated, for example `3:house-phoenix-organizers,4:house-griffin-organizers`. A House id may repeat to give it several groups. A member of a House's group is a House organizer (`house_organizer`) for it. The id is a whole number of at least 1; anything else stops startup. Unset: no House has a group |
| `REWARDS_PEOPLE_OPS_EMAIL` | No (warns) | none | People Operations' mailing list: it gets the emails for the claims People Operations decides, the daily digest of payments that keep failing and the catalog notices (`catalog_changed`: each new activity, and each edit of an activity's coins, yearly limit, hackathon switch or approver; `catalog_removed`: each retire or delete of a category, a sub-category or an activity), is copied (CC) on the `evidence_deleted` emails, and is the Reply-To and the "Something wrong?" contact of every email. One plain ASCII address (no list, bracket, quote or colon characters), at most 320 characters, lower-cased; anything else stops startup. Unset: those emails are not sent (the digest and the catalog notices included), `evidence_deleted` goes to the employee without a copy, and no contact is shown; startup warns, and with `REWARDS_ENVIRONMENT=production` and `EMAIL_BASE_URL` set it stops |
| `REWARDS_HOUSE_APPROVER_EMAILS` | No (warns) | none | `houseId:address` pairs, comma separated, one address per House, for example `3:house-phoenix@wso2.com`. A claim of a House emails its House's address; a House that has an approver group (`REWARDS_HOUSE_APPROVER_GROUPS`) and no address emails the People Operations address instead (startup warns). An address is one plain ASCII address (no list, bracket, quote or colon characters), at most 320 characters, and is lower-cased. A House named twice, or an entry without a House id of 1 or more and such an address, stops startup. An address for a House that has no approver group is never used (People Operations decides that House's claims); startup warns, naming the House |
| `DATABASE_URL` | One of the two | none | go-sql-driver DSN for MySQL. Wins over the `DB_*` set |
| `DB_HOST` | With `DB_*` | none | MySQL host name or IP address (an IPv6 address bracketed or not); a port goes in `DB_PORT`, and one in `DB_HOST` stops startup |
| `DB_PORT` | No | `3306` | MySQL port |
| `DB_USER` | With `DB_*` | none | MySQL user (DML only in Choreo) |
| `DB_PASSWORD` | With `DB_*` | none | MySQL password (a Choreo secret) |
| `DB_NAME` | With `DB_*` | none | Database name |
| `DB_TLS` | No | `true` | TLS to MySQL; `false` for a local database. `false` also clears a `tls=` in `DATABASE_URL`, and startup warns then |
| `DB_CA_CERT` | No | none | PEM of a private CA for the MySQL server; `\n` is allowed in a one-line value |
| `DB_MAX_OPEN_CONNS` | No | `10` | Pool size; idle is half. The job locks use a small pool of their own. A claim send holds a connection while it waits for its sender's lock (up to 10 s), so one person's burst of parallel sends (the `claims` bucket allows 10) can hold that many connections at once; give the pool headroom above that burst |
| `OAUTH2_CLIENT_ID` | Yes | none | Rewards' own client-credentials app |
| `OAUTH2_CLIENT_SECRET` | Yes | none | Its secret (a Choreo secret) |
| `OAUTH2_TOKEN_URL` | Yes | none | Its token endpoint (`https`) |
| `TRANSACTION_SERVICE_BASE_URL` | Yes | none | wso2-coin transaction-service (`https`) |
| `TRANSACTION_SERVICE_SCOPES` | No | none | Scopes asked for it; a comma list |
| `HR_ENTITY_BASE_URL` | Yes | none | HR Entity GraphQL endpoint, ending in `/graphql` (`https`) |
| `HR_ENTITY_SCOPES` | No | none | Scopes asked for HR; a comma list |
| `HR_ENTITY_TOKEN_URL` | No | `OAUTH2_TOKEN_URL` | HR's own token endpoint, if HR needs its own app |
| `HR_ENTITY_CLIENT_ID` | No | the shared app | HR's own client id. Needs `HR_ENTITY_CLIENT_SECRET` |
| `HR_ENTITY_CLIENT_SECRET` | With `HR_ENTITY_CLIENT_ID` | none | HR's own client secret |
| `HR_CACHE_TTL` | No | `1h` | One employee's status and lead (an approval reads the claimant's status from HR, never from this cache) |
| `HR_DIRECTORY_TTL` | No | `24h` | The active-employee list behind the organizer search; an older copy is served while HR is down |
| `REWARDS_LAUNCH_DATE` | Yes | none | `YYYY-MM-DD`. The earliest date a claim may name. Malformed stops startup |
| `REWARDS_TREASURY_WALLET_ADDRESS` | Yes | none | The address of the wallet Rewards pays from: its master wallet in transaction-service. A payment goes out only while transaction-service reports this very wallet as Rewards' own (a case-insensitive match, checked at the first payment and every 10 minutes, 30 seconds after a failed check); otherwise it waits and `GET /admin/treasury` shows `pinState` `mismatch` (as does `/health/dependencies`, on the container). Requires transaction-service with transfer references (wso2-coin #56). Startup does not call it. Unset stops startup |
| `REWARDS_TREASURY_LOW_BALANCE` | No | `1000` | A whole number of coins, 0 or more. The treasury balance under which People Operations is warned that it is low; `0` turns the warning off. A negative or non-numeric value stops startup |
| `REWARDS_CLAIM_WINDOW_DAYS` | No | `0` | How many days back a claim may name. `0` = no limit. Negative stops startup |
| `REWARDS_MAX_WAITING_CLAIMS` | No | `20` | How many claims one person may have waiting for a decision at once. Every waiting claim emails the approver it names, so the cap keeps one person from filling an inbox. A send by someone who already has this many `WAITING` claims is 409 `waiting_limit_reached` and stores and emails nothing; a withdrawal, a rejection or an approval frees a place. The count is the database's, so it holds across replicas. A whole number of at least 1; anything else (`0` included: there is no "off") stops startup |
| `REWARDS_READS_PER_MINUTE` | No | `120` | How many reads one user may make a minute: the `reads` rate limit that every `GET` shares but `GET /employees` (which keeps its own 60), over which the answer is 429 `rate_limited`. `GET /wallets` calls transaction-service on every request, so the reads are limited too. Like every rate limit it is kept in each replica's memory, so with several replicas a user gets it once per replica. A whole number of at least 1; anything else stops startup |
| `EVIDENCE_ACCOUNT_URL` | No | none | `https://<account>.blob.core.windows.net`, or a loopback `http` URL for Azurite (a path is allowed only there). Unset = uploads answer 503 `evidence_not_configured` and the cleanup and retention jobs are off |
| `EVIDENCE_CONTAINER` | No | `rewards-evidence` | The private evidence container (Azure naming rules) |
| `EVIDENCE_MAX_UPLOAD_BYTES` | No | `5242880` | The largest file accepted (5 MiB) |
| `EVIDENCE_ORPHAN_TTL` | No | `24h` | A send refuses an upload older than this, and the cleanup job deletes unattached uploads older than this plus one hour. Change it only with the job paused (see Background jobs) |
| `REWARDS_EVIDENCE_RETENTION_DAYS` | No | `30` | How many days after a claim is approved, rejected or withdrawn its evidence files are deleted, by the `evidence_retention` job (hourly, only with `EVIDENCE_ACCOUNT_URL` set; see Background jobs). The claimant is emailed (`evidence_deleted`), with `REWARDS_PEOPLE_OPS_EMAIL` in CC. Links stay, and so do the claim and, for an approved one, its coins; a waiting claim keeps its files. A whole number from 1 to 3650; there is no "off", and anything else stops startup |
| `AZURE_TENANT_ID` | No | none | Entra tenant of the app registration for Blob |
| `AZURE_CLIENT_ID` | No | none | The app registration's client id, or a user-assigned managed identity's |
| `AZURE_CLIENT_SECRET` | No | none | The app registration's secret (a Choreo secret). Without it the managed identity is used. Needs the two above |
| `EVIDENCE_ACCOUNT_KEY` | No | none | Local emulator only; refused with any non-loopback account URL. Required with an `http` account URL |
| `EMAIL_BASE_URL` | No | none | The infra email-service (`https`, or loopback `http`). Unset = email is off: nothing is queued and the outbox job does not run, so an event while it is off never gets an email (no backlog is built to go out when it is switched on); emails queued while it was on stay PENDING and go out when it is on again, unless they are 30 days old by then: the sender never sends an email queued more than 30 days ago, and the retention job deletes every row 30 days after it was queued, sent or not. Startup logs that once. It uses the shared OAuth2 app |
| `EMAIL_SCOPES` | No | none | Scopes asked for the email service; a comma list |
| `EMAIL_FROM_ADDRESS` | With `EMAIL_BASE_URL` | none | The fixed From address of every email. One plain ASCII address (the rule of the recipient settings: no list, bracket, quote or colon characters); anything else stops startup, naming the variable but not the address. It is sent as written |
| `EMAIL_DEBUG_RECIPIENTS` | No | none | A comma list of plain addresses, the same rule as the other recipient settings (anything else stops startup, naming the variable but not the address). A value with no address in it (`,`) also stops startup, since it would turn the redirect off. `security_settings` logs how many there are. When set, every email goes only to these addresses, marked "[Test copy]" and with the intended recipients in a notice. Required with `EMAIL_BASE_URL` when `REWARDS_ENVIRONMENT` is `dev` or `stage`, and refused (set or not with email) in `production`; startup stops otherwise. Blank counts as unset |
| `REWARDS_WEB_URL` | With `EMAIL_BASE_URL` | none | One WSO2's address, the base of the links in emails (`https`; loopback `http` is allowed). A link is this value plus a path, so it takes no query or fragment. A value that is not a secure URL, or that carries a query or a fragment, stops startup |

Every base URL, `REWARDS_WEB_URL` included, must be `https` (loopback `http` is allowed). With
`AUTH_TOKEN_VALIDATOR_ENABLED=false` every upstream, `EMAIL_BASE_URL` and `EVIDENCE_ACCOUNT_URL` included, must be
loopback, and the server listens on `127.0.0.1` only. Startup never calls
Azure or the email service: an outage or a missing role cannot stop the service from starting.

**What each environment enforces.** Nothing else ties a component to its environment, so `REWARDS_ENVIRONMENT` lets
startup refuse a setting that is wrong for the environment it names (a Stage component given production values would
otherwise pay real coins and email real employees). Each problem is named with the other config errors.

| `REWARDS_ENVIRONMENT` | `AUTH_TOKEN_VALIDATOR_ENABLED=false` | `EMAIL_DEBUG_RECIPIENTS` | `REWARDS_PEOPLE_OPS_EMAIL` | `REWARDS_PRODUCTION_HOSTS` |
|---|---|---|---|---|
| `local` | Allowed, with the loopback rule above | No rule: a local run talks to the fakes (`make fakes`), which send nothing | Optional; unset warns when email is on | Checked when set; unset warns |
| `dev`, `stage` | Refused: unchecked tokens are for local runs only | Required when `EMAIL_BASE_URL` is set; the error says to set it or to unset `EMAIL_BASE_URL` | Optional; unset warns when email is on | Checked when set; unset warns |
| `production` | Refused, as in `dev` and `stage` | Refused: it would send every employee's email to the debug addresses | Required when `EMAIL_BASE_URL` is set: without it no email reaches People Operations and emails name no contact | Ignored |

Startup logs one `security_settings` INFO line with what the environment runs with, so a value that differs from
what you expect shows at once: the environment (`REWARDS_ENVIRONMENT`), whether the production-host check is on and
how many hosts it checks (not the hosts), the listener, the token validator, issuer, audiences and JWKS host, the
allowed domains and the approver group names, the database host, name and TLS mode (`off`, `on` or `custom-ca`), the OAuth2
client id and the hosts of the token endpoint (HR's too when it differs), the upstreams and `REWARDS_WEB_URL`, the
last four characters of the treasury wallet, whether jobs, email and evidence storage are on, the evidence container
and how many days after a claim is approved, rejected or withdrawn its evidence files are deleted, how many debug
recipients get every email (0 = none, real recipients), the claim window and the cap on waiting claims
(`maxWaitingClaims`) and the reads limit (`readsPerMinute`). It holds no secret, no person's address and no whole
wallet address. A `DB_TLS=false` that clears a `tls=` asked for
in `DATABASE_URL` is a WARN.

## Authentication

Accounts come only from the company directory (there is no self sign-up), so the `email` in the gateway's
`x-jwt-assertion` is authoritative. A token whose `email_verified` claim is false (JSON `false`, or the string
`"false"` in any case) is refused with 401, and the log says only `email not verified`. A token without the claim
is accepted, because the gateway may leave it out, and the first one after each process start logs a WARN (once,
with no email, user id or token). Any other value (`null`, `true`, a number, an object) counts as not false, and a
`null` counts as sent, so it logs no WARN. The same 401 message is used for every refusal, and no log line holds an
email.

## Roles

A role comes from the token's `groups` claim and nowhere else: each group is matched exactly against the lists in
the configuration, and nothing about a person's roles is stored or cached between requests. Every approver and
admin endpoint reads the token again; the roles `GET /users/me` returns are a convenience for the page, never a gate.
`groups` may be an array of strings or a single string.

| Role (`roles` in `/users/me`) | Held by a member of | What it reaches |
|---|---|---|
| `people_ops` | a group of `AUTH_PEOPLE_OPS_GROUPS` | `GET /approvals/waiting`; any claim but their own to open and reject; the queue holds the People Operations claims and the House claims of a House with no group; the payments: `GET /admin/payments`, `POST /admin/payments/{claimNo}/retry` and `GET /admin/treasury` |
| `catalog_manager` | a group of `AUTH_CATALOG_MANAGER_GROUPS` | The `manage_catalog` permission: `GET /admin/catalog`, its audit, and the catalog writes under `/admin` (see Catalog management) |
| `house_organizer` | a group of a House in `REWARDS_HOUSE_APPROVER_GROUPS` | That House's claims in their queue (`organizedHouseIds` lists the House ids) |

Two kinds of approver hold no group: the lead a Lead claim goes to and the organizer the employee picked. A claim
names them by address, so they see it in their queue whatever their groups, and `namedApprover` in `/users/me` is
true while any claim names them. Nobody sees or decides their own claim, whatever they hold. A claim a caller may
not open is 404, never 403, except the caller's own claim, which is 403 `own_claim`. A setting left unset means
nobody holds that role, and startup logs a warning naming it.

To try a role locally, set the group in `.env` (the commented lines hold examples), restart the server, and put the
same group in the token's `groups` claim (`b64` is the function from the Developer guide):

```bash
# .env: AUTH_PEOPLE_OPS_GROUPS=rewards-people-ops   and   REWARDS_HOUSE_APPROVER_GROUPS=3:house-phoenix-organizers
JWT_PO="$(printf '{"alg":"none"}' | b64).$(printf '{"email":"po@wso2.com","userid":"u-9","groups":["rewards-people-ops"]}' | b64)."
curl -H "x-jwt-assertion: $JWT_PO" http://localhost:8080/users/me             # "roles":["people_ops"]
curl -H "x-jwt-assertion: $JWT_PO" http://localhost:8080/approvals/waiting    # every waiting claim but theirs
```

The lead of the fakes, `lead.manager@wso2.com`, needs no group: send a Lead claim as `you@wso2.com` (`POST /claims`,
with a wallet address from `GET /wallets` and a link), then `GET /approvals/queue` as the lead lists it, and
`POST /approvals/claims/{claimNo}/rejection` with `{"version": 1, "reason": "…"}` rejects it, and `POST /approvals/claims/{claimNo}/approval` with `{"version": 1}` approves it (the answer's `payment` is `PENDING`; within a minute the `payment_retry` job pays it from the fakes' treasury and the claim reads `PAID`).

## API surface

`openapi.yaml` documents every route but `GET /health/dependencies`, and the Choreo gateway publishes only what it
documents; `TestEveryRegisteredRouteIsInOpenAPI` keeps it complete and keeps that route out,
`TestRoutePermissionMatrix` checks every route for a missing token, a foreign email domain, a valid user, and People
Operations and Catalog Manager tokens against the row's `Perm`, and `TestReadmeListsEveryRoute` keeps this table
complete. There is no `/api` prefix and no version segment. Every
route but the two health checks needs a valid WSO2 token (`x-jwt-assertion`); a row in the third column is a
per-user rate limit, over which the answer is 429 `rate_limited`. Routes that name the same bucket share it. Every
`GET` but the organizer search shares the `reads` bucket, `REWARDS_READS_PER_MINUTE` a minute (120 by default; the table
gives the defaults). The limits are kept in memory per replica: with several replicas a user gets each limit once per
replica, and a restart starts them again.

| Route | What it does | Limit |
|---|---|---|
| `GET /health` | Liveness; skips auth | |
| `GET /health/dependencies` | `database`, `transactionService`, `treasury` (`ok`, `mismatch`, `error` or `unknown`; anything but `ok` is a 503), `hrEntity`, `evidence`, `email`; skips auth. On the container only: it is not in `openapi.yaml`, so the gateway does not publish it (it answers without a token) | |
| `GET /catalog` | The launch date, the claim window and the active activity tree | 120 a minute (`reads`) |
| `GET /users/me` | The caller, their `canClaim`, lead name and House, and their roles; never fails because of HR | 120 a minute (`reads`) |
| `GET /users/me/limits` | Every limited activity with the caller's count for a year (`?year=`) | 120 a minute (`reads`) |
| `GET /wallets` | The caller's own wallets, default first | 120 a minute (`reads`) |
| `GET /employees` | Organizer search over active employees (`?q=`, at least 3 characters) | 60 a minute |
| `POST /evidence` | Uploads one file (`multipart/form-data`, part `file`): 201 `{id, fileName, sizeBytes, contentType}` | 20 a minute |
| `DELETE /evidence/{id}` | Removes an own upload no claim has taken: 204; 404 if it is not the caller's, was sent or is unknown; 503 `evidence_not_configured` or `evidence_unavailable` if the file cannot be deleted (the row is put back, so it can be retried); 500 on a database error | 20 a minute |
| `POST /claims` | Sends a claim: 201 `Claim`, or 200 with the first claim for a repeated `clientRequestId`; 409 `waiting_limit_reached` when the caller already has `REWARDS_MAX_WAITING_CLAIMS` claims waiting; 503 `claim_busy` when another send of the caller's held their lock for 10 seconds (nothing stored; try again) | 10 a minute |
| `GET /claims` | The caller's claims, newest first (`?status=&limit=&offset=`), as `{items, total, counts}` | 120 a minute (`reads`) |
| `GET /claims/{claimNo}` | One claim with its evidence (each file with a 15-minute read URL) and history | 120 a minute (`reads`) |
| `POST /claims/{claimNo}/withdrawal` | Withdraws a waiting claim; answers the whole `Claim` | 10 a minute, shared with `POST /claims` |
| `GET /approvals/queue` | The waiting claims routed to the caller, oldest first (`?activityId=&categoryId=&limit=&offset=`), as `{items, total}` | 120 a minute (`reads`) |
| `GET /approvals/waiting` | Every waiting claim but the caller's, oldest first, same filters; People Operations only (403 without the group) | 120 a minute (`reads`) |
| `GET /approvals/decided` | The claims the caller approved or rejected, newest decision first (`?limit=&offset=`), as `{items, total}` | 120 a minute (`reads`) |
| `GET /approvals/claims/{claimNo}` | One claim for its approver: the `Claim` with `employee`, `version`, `canDecide` and read URLs (only while it waits or for 30 days after its decision, never for a withdrawn claim, and only for a caller who may decide it); 403 `own_claim` for the caller's own, 404 for a claim they may not open | 120 a minute (`reads`) |
| `POST /approvals/claims/{claimNo}/rejection` | Rejects a waiting claim the caller may decide, with `{version, reason}`; answers the `ApprovalClaim` as REJECTED; 400 `reason_required` or `reason_too_long`; 403 `own_claim`; 404; 409 `already_decided`, `claim_withdrawn` or `state_conflict` | 60 a minute (`admin`) |
| `POST /approvals/claims/{claimNo}/approval` | Approves a waiting claim the caller may decide, with `{version}`; answers the `ApprovalClaim` as APPROVED at once, with its `payment` `PENDING` (the `payment_retry` job pays it within a minute, see Payout); 403 `own_claim`; 404; 409 `already_decided`, `claim_withdrawn` or `state_conflict`; 409 `claimant_left` (HR no longer lists the employee as `Active` or `Marked leaver`, so the claim was rejected instead); 409 `claimant_not_found` (HR has no record of the employee; nothing written, the claim stays waiting); 503 `hr_unavailable` | 60 a minute (`admin`) |
| `GET /admin/catalog` | The whole catalog for the manager, retired items too, in shelf order, each with its `version`: `{categories}`; Catalog Manager only (403 without the group) | 120 a minute (`reads`) |
| `GET /admin/catalog/audit` | The change history, newest first (`?entityType=&entityId=&limit=&offset=`; `entityType` is `CATEGORY`, `SUBCATEGORY` or `ACTIVITY`), as `{items, total}`; 400 for another type or a bad id | 120 a minute (`reads`) |
| `POST /admin/categories` | Adds a category at the end of the shelf with `{name, caption, icon?}` (`icon` left out or `null`: none): 201 `AdminCategory`; 400 `name_required`, `name_too_long`, `caption_too_long` or `icon_invalid` | 60 a minute (`admin`) |
| `PUT /admin/categories/{id}` | Replaces a category's `{version, name, caption}`, and its `icon` when the body has one (left out: kept; `null`: cleared): 200 `AdminCategory`; 400 as for a create; 404; 409 `version_conflict` | 60 a minute (`admin`) |
| `POST /admin/categories/{id}/move` | Swaps a category with its neighbour, `{direction: "up" \| "down"}`: 204; 404 | 60 a minute (`admin`) |
| `POST /admin/categories/{id}/retirement` | Takes a category off the claim form, `{version}`: 204; 404; 409 `version_conflict` or `has_active_children` | 60 a minute (`admin`) |
| `POST /admin/categories/{id}/restoration` | Puts a retired category back, `{version}`: 204; 404; 409 `version_conflict` | 60 a minute (`admin`) |
| `DELETE /admin/categories/{id}` | Removes a category with no child at all, `?version=`: 204; 404; 409 `version_conflict` or `has_children` | 60 a minute (`admin`) |
| `POST /admin/subcategories` | Adds a sub-category at the end of its category with `{categoryId, name}`: 201 `AdminSubcategory`; 404 unknown category; 409 `parent_retired` | 60 a minute (`admin`) |
| `PUT /admin/subcategories/{id}` | Replaces a sub-category's `{version, name}`: 200 `AdminSubcategory`; 404; 409 `version_conflict` | 60 a minute (`admin`) |
| `POST /admin/subcategories/{id}/move` | Swaps a sub-category with its neighbour in its category, `{direction}`: 204; 404 | 60 a minute (`admin`) |
| `POST /admin/subcategories/{id}/retirement` | Takes a sub-category off the claim form, `{version}`: 204; 404; 409 `version_conflict` or `has_active_children` | 60 a minute (`admin`) |
| `POST /admin/subcategories/{id}/restoration` | Puts a retired sub-category back, `{version}`: 204; 404; 409 `version_conflict` or `parent_retired` | 60 a minute (`admin`) |
| `DELETE /admin/subcategories/{id}` | Removes a sub-category with no activity at all, `?version=`: 204; 404; 409 `version_conflict` or `has_children` | 60 a minute (`admin`) |
| `POST /admin/activities` | Adds an activity at the end of its sub-category with `{subcategoryId, name, hint, coins, maxPerYear, limitText, approver, hackathon}`: 201 `AdminActivity`; 400 `approver_not_allowed` (and the other field codes); 404 unknown sub-category; 409 `parent_retired` | 60 a minute (`admin`) |
| `PUT /admin/activities/{id}` | Replaces an activity's `{version, …}` fields: 200 `AdminActivity`; 404; 409 `version_conflict` or `automatic_activity` | 60 a minute (`admin`) |
| `POST /admin/activities/{id}/move` | Swaps an activity with its neighbour in its sub-category, `{direction}`: 204; 404; 409 `automatic_activity` | 60 a minute (`admin`) |
| `POST /admin/activities/{id}/retirement` | Takes an activity off the claim form, `{version}`: 204; 404; 409 `version_conflict` or `automatic_activity` | 60 a minute (`admin`) |
| `POST /admin/activities/{id}/restoration` | Puts a retired activity back, `{version}`: 204; 404; 409 `version_conflict`, `parent_retired` or `automatic_activity` | 60 a minute (`admin`) |
| `DELETE /admin/activities/{id}` | Removes an activity no claim used, `?version=`: 204; 404; 409 `version_conflict`, `in_use` or `automatic_activity` | 60 a minute (`admin`) |
| `GET /admin/payments` | The payments, for People Operations only (403 without the group): the open ones (`PENDING` and `FAILED`) oldest first, or `?status=PENDING`, `FAILED` or `PAID` (newest first), with `?limit=&offset=`, as `{items, total, counts}` (`counts` has the three statuses); 400 for another status | 120 a minute (`reads`) |
| `POST /admin/payments/{claimNo}/retry` | Queues the claim's payment for the `payment_retry` job, People Operations only; answers at once with the `AdminPayment` as it now stands (200: its status and `failureCode` are what they were, its `nextAttemptAt` is about now; a repeat before the job runs is the same 200); 400 for a bad claim number; 404; 409 `already_paid` or `payment_in_progress` (the job is sending it: try again in a minute) | 60 a minute (`admin`) |
| `GET /admin/treasury` | The treasury wallet, People Operations only: `{walletAddress, balance, lowBalanceThreshold, low, pinState}`; `balance` is null unless `pinState` is `ok`; 503 `coins_unavailable` | 120 a minute (`reads`) |

### Details

`GET /catalog` returns the launch date, the claim window and the active activity tree
(`Cache-Control: private, max-age=300`); it never calls HR or the wallet service.
`GET /users/me` returns `{email, firstName, lastName, hrAvailable, employeeStatus, canClaim, leadName, house, roles,
organizedHouseIds, namedApprover}`; it never fails because of HR (`hrAvailable: false` and four nulls when the
caller's own lookup fails) and never returns the lead's email. `roles` (in the order `people_ops`, `catalog_manager`,
`house_organizer`) and `organizedHouseIds` come from the token's groups and are empty arrays for a plain employee;
`namedApprover` is true when any claim names the caller as its lead or organizer (false when the database cannot be
read). All three are filled when HR is down, and are a convenience: every approver and admin endpoint checks the
token again. `GET /wallets` proxies the caller's own wallets, default first, `Cache-Control: no-store`; 503
`coins_unavailable` when transaction-service fails.
`GET /employees?q=` is the organizer search: `q` of at least 3 characters (else 400), at most 10 active employees
`[{email, firstName, lastName}]` whose first name, last name, full name or email starts with `q`, sorted by name, the
caller left out, rate limited to 60 a minute. The list of active employees is read from HR once per
`HR_DIRECTORY_TTL`, shared by every request, and an older copy is served while HR is down; with no copy yet it is
503 `hr_unavailable`. `hr.Directory.Find` checks one email against the same list (used to validate an organizer).
`POST /evidence` takes one `file` part of `multipart/form-data` (at most `EVIDENCE_MAX_UPLOAD_BYTES`, PDF, JPEG or PNG
judged from the bytes, at most 10 not yet sent per user) and answers 201 `{id, fileName, sizeBytes, contentType}`;
`DELETE /evidence/{id}` removes an own upload no claim has taken (204; 404 for someone else's, a sent or an unknown
upload; 503 `evidence_not_configured` or `evidence_unavailable` when the blob cannot be deleted, with the row put back so
the delete can be retried; 500 on a database error). Both share the `evidence` rate limit of 20 a minute. Unset `EVIDENCE_ACCOUNT_URL` makes uploads answer 503 `evidence_not_configured`.
`POST /claims` sends a claim (201 `Claim`; 200 with the first claim for a repeated `clientRequestId`), rate limited
to 10 a minute. It runs the claim rules first, then HR (status `Active` or `Marked leaver`, the lead for a Lead
activity, the House for a House activity; HR down is 503 `hr_unavailable`; a Lead activity for an employee with no
lead, a lead who is the employee, a lead HR has no record of, or a lead who has left is 409 `no_lead`), the organizer
directory (and HR again for the organizer: one HR no longer lists as `Active` or `Marked leaver` is 400
`organizer_not_found`), the caller's own wallets, and stores the claim in one transaction with its yearly-limit
slot, links, uploads, `SUBMITTED` event and hackathon name. A caller who already has `REWARDS_MAX_WAITING_CLAIMS` (20
by default) claims `WAITING` is refused there with 409 `waiting_limit_reached` ("You have 20 claims waiting for a
decision. Withdraw one or wait for a decision, then send this claim.", the number being the setting), and nothing is
stored or emailed. One person's sends take a database lock of their own (a MySQL user lock named by a hash of the
email, never the address) for the transaction, so parallel sends are counted one after the other and cannot pass
the cap together; a repeat of a request already stored is still its replay (200). A send that cannot get the lock
within 10 seconds is 503 `claim_busy` ("Another claim of yours is still being sent. Try again in a moment.") and
stored nothing. `GET /users/me/limits?year=` lists every active limited activity with the caller's count for the
year (the current UTC year by default).
`GET /claims?status=&limit=&offset=` lists the caller's claims, newest first, as `{items, total, counts}`: an item is
the `Claim` without `note`, `evidence`, `links`, `history` and `evidenceDeletedAt`, and `counts` has all four states whatever `status` says
(`status` takes `WAITING`, `APPROVED`, `REJECTED` or `WITHDRAWN`, in either case; anything else is 400).
`GET /claims/{claimNo}` is the whole `Claim`, each file with a 15-minute read URL (`null` when evidence storage is off
or has no signing key). A read URL downloads the file, as the type its bytes are: it is saved under its name with that
type's extension appended unless the name already ends with it (`claim.hta` holding a PDF is saved as `claim.hta.pdf`),
and served with that content type; read URLs come from `GET /claims/{claimNo}` and the withdrawal response; `POST /claims` and lists answer `url: null`.
Each URL signed is one `evidence_url_signed` INFO line with the request's `correlationID` and `userID`, the evidence id
and the expiry; in Azure (a user-delegation key) the URL also carries its own id, `scid`, which the line holds and the
storage account's read logs record, so a download can be traced to the request that was given the link (no file name
or URL is logged). A claim number
that is not `RW-` and four or more digits is 400; someone else's claim is 404. Both answer `Cache-Control: no-store`.
Every `Claim`, a list item included, carries `payment`: `null` unless the claim is `APPROVED`, then `{status, paidAt}` with
`status` `PENDING` (the coins are on the way) or `PAID` (`paidAt` is when they arrived). A payment that failed is
`PENDING` too; nothing else of it (its wallets, reference, attempts or failure code) is returned.
`POST /claims/{claimNo}/withdrawal` withdraws a waiting claim (no body, 10 a minute with `POST /claims`) and answers the
whole `Claim` as GET does, `Cache-Control: no-store`. One transaction moves it to `WITHDRAWN` (only while it is still
`WAITING` at the version read), gives back its yearly slot if it took one (`counts_toward_limit`), frees its hackathon
name and adds a `WITHDRAWN` event. A claim that is not waiting is 409 `state_conflict`; of two parallel withdrawals one is
200 and the other 409. Someone else's or an unknown claim is 404.

The approver side lives under `/approvals`. Every answer of a route whose path starts with `/approvals/` or `/admin/`,
the guard's 401 and 403 and the limiter's 429 included, carries `Cache-Control: no-store`: `mount` puts
`handler.NoStore()` first in the chain of such a route, and its handler sets no header of its own
(`TestPrivateRoutesAreNotCached`). The auth middleware's 401 (no token, or one that fails) and Gin's 404 and 405 run
before the route chain and carry none. Nothing about who the caller approves for is remembered between requests: the
`approvals.Viewer` is built from the token's groups on each call (`AccessGuard.Viewer`), and the queue is a SQL
filter that mirrors `approvals.RoutedTo` (`TestQueueMatchesRoutingRule` keeps the two equal). A claim is in the
caller's queue when it is waiting, is not the caller's own, and is sent to them by name (lead or organizer), to a House
whose group they are in, or, for People Operations, to People Operations or to a House that has no group.
An item of the three lists is `{claimNo, status, employee: {name, email}, activity, coins, dateCompleted, eventName,
approver, decision, sentAt, version}`; `approver` is a kind and a name and never an address, and `employee.name` is the
`actor_name` of the claim's `SUBMITTED` event (`null` when the token gave none). `activityId` and `categoryId` take a
catalog slug (anything else is 400 before the database is asked); a retired activity or category still filters, because
its claims still wait. `GET /approvals/claims/{claimNo}` answers who may open it: People Operations (any claim but
their own), the approver it is routed to, and whoever decided it. The caller's own claim is 403 `own_claim`; a claim
they may not open and an unknown number are the same 404, never a 403. `canDecide` is true when the claim is waiting
and the caller may decide it. Its files carry read URLs only while the claim waits or for 30 days after its decision
(`approvals.EvidenceWindow`), never once it is withdrawn, and only for a caller who may decide it now: a decider who has
lost the role still opens the claim, but its files are listed without a URL (`approvals.MayOpenEvidence`). The rejection
and approval answers follow the same rule. The employee's own `GET /claims/{claimNo}` is not limited.
Once a claim's files are deleted at the end of the retention (`REWARDS_EVIDENCE_RETENTION_DAYS`, see
evidence_retention under Background jobs), both reads answer `evidence: []`, `evidenceDeletedAt` (the time; `null` for
a claim that keeps its files) and an `EVIDENCE_DELETED` line, `by` empty, at the end of `history`; the links stay.

`POST /approvals/claims/{claimNo}/rejection` takes `{version, reason}` (`version` of 1 or more, as `GET` returned it; an
unknown field is 400) and is rate limited to 60 a minute in the `admin` bucket, which the catalog writes share. The
reason is trimmed and must be 1 to 500 characters (`reason_required`, `reason_too_long`: 400, checked before the claim is
read). The caller's own claim is 403 `own_claim`, whatever their roles; a claim they may not decide, even one they may
still view because they decided it, and an unknown number are the same 404. One transaction (`RejectClaim`) moves the
claim to `REJECTED` with its reason, decider and decision time in the one `UPDATE` (`ck_claims_decided`), only while it is
still `WAITING` at the version sent, gives back its yearly slot if it took one and frees its hackathon name (the same
`releaseHolds` a withdrawal uses), and adds a `REJECTED` event by the caller. Of two decisions at once the first wins:
the second is 409 `already_decided` with the first decider's name in the message when the token gave one ("This claim was
already rejected by Nimal Perera."), a claim the employee withdrew meanwhile is 409 `claim_withdrawn`, and a claim still
waiting at another version is 409 `state_conflict`. The answer is the claim as `GET /approvals/claims/{claimNo}` returns it,
with `decision` and `canDecide: false`. The decision is final.

`POST /approvals/claims/{claimNo}/approval` takes `{version}` (the same rules and refusals as the rejection, and no
reason; an unknown field is 400) and is rate limited in the same `admin` bucket. Before it writes anything it reads the
employee's HR status from HR, never from the `HR_CACHE_TTL` cache (`hr.Cache.Refresh`, which keeps the answer for later
reads; security review TM-15), because the coins go to the employee's wallet. HR down is 503 `hr_unavailable` and nothing
is stored: an approval fails closed. No HR record is 409 `claimant_not_found` ("HR has no record of this employee, so the
claim can't be approved now. It is still waiting; check with People Operations.") and nothing is stored either, because no
record is not proof that the employee left (an email or alias change, a gap in HR); the service logs
`claim_approval_refused_no_hr_record`. A status other than `Active` or `Marked leaver` rejects the claim
instead, as the caller, with the reason "The employee has left WSO2, so this claim can't be paid." (the same `RejectClaim`
as a rejection: the slot and the hackathon name are given back and the `claim_rejected` email is queued), writes no
payment and answers 409 `claimant_left` ("This employee has left WSO2, so the claim was rejected and no coins will be
paid."); the service logs `claim_rejected_claimant_left` with the claim number and the activity, never the status. A
refusal of that rejection (`already_decided`, `claim_withdrawn`, `state_conflict`, 404) is answered as it is. With a status
that allows claiming, one transaction (`ApproveClaim`) moves
the claim to `APPROVED` through the same `decide`, adds an `APPROVED` event by the caller and writes the claim's payment
row, `PENDING`, for the claim's coins to its wallet, due at once and held by nobody; the claim keeps its yearly slot and its
hackathon name. Of two decisions at once, an approval and a rejection included, the first wins and the other is 409
`already_decided`. The request pays nothing: it answers 200 as soon as the transaction commits, with the claim as
`GET /approvals/claims/{claimNo}` returns it, `decision.outcome` `APPROVED` and `payment` `{status: "PENDING", paidAt: null}`,
and the `payment_retry` job pays the payment within a minute (see "Payout"). So a slow transaction-service never holds the
approver's request, and no payout error can reach it. The service logs `claim_approved` with the claim number and the
activity, never a name, address or wallet.

The catalog routes under `/admin/catalog` and `/admin/{categories,subcategories,activities}` need the Catalog Manager
group (`AUTH_CATALOG_MANAGER_GROUPS`, `PermManageCatalog`); People Operations alone is 403. A create answers 201 with
the item and a `PUT` 200 with the item as it is now, both with an empty list of children (read the tree again for
those); a move, retirement, restoration and delete answer 204 and no body, and a retire of a retired item or a restore
of an active one is 204 too, as a change is. A `PUT`, retirement, restoration or delete names the `version` it read
(0 for a seeded item no one has written; missing or negative is 400, in the body or, for a delete, in `?version=`),
and a move names none. A path id or a parent id in a body that is not a catalog id is 400 before the database is asked.
A create or `PUT` that leaves out a field the contract requires (an activity's `hint`, `maxPerYear`, `limitText` or
`hackathon`, a category's `caption`) is 400 with no code and names the field; the first three take `null` for none. A
category's `icon` is the one field a body may leave out (see Catalog management). A
field a rule refuses is 400 with its own code (`name_required`, `name_too_long`, `caption_too_long`, `icon_invalid`,
`hint_too_long`, `limit_text_too_long`, `coins_out_of_range`, `max_per_year_out_of_range`, `approver_not_allowed`); an
unknown item or parent is 404; a stale version is 409 `version_conflict`, and the other refusals are 409 with their codes
(`parent_retired`, `automatic_activity`, `in_use`, `has_children`, `has_active_children`). A write that takes the
database's category lock (a create or a delete of any item, or a move, retire or restore of a category) and cannot
get it within 10 seconds is 503 `catalog_busy` ("The catalog is busy. Try again in a moment."); nothing was written. Each write that changes something logs `catalog_changed` with the item's
`kind`, `id` and the audit `action`, never a name or an address; a write that changed nothing logs none (see Catalog
management).

### Payout

Rewards pays from one wallet, its master wallet in transaction-service, pinned by `REWARDS_TREASURY_WALLET_ADDRESS`.
`payout.TreasuryGuard` asks transaction-service which wallet it reports as Rewards' own (`GET /wallets/master/balance`)
at the first payment and every 10 minutes after, and again 30 seconds after a failed check; no coins move unless it is
the pinned one (`ok`). People Operations see the state as `pinState` on `GET /admin/treasury` (the payments page).
On the container, `/health/dependencies` shows it as `treasury`: `ok`, `unknown` (not checked yet), `mismatch` (another
wallet) or `error` (the check failed); the last three make it a 503, as the Swag Store's does. That route is not
published through the gateway.

**Treasury setup (once per environment, outside this code).** Rewards has its own OAuth client and master wallet in
transaction-service, set up as the Swag Store's treasury is: a wallet created in the WSO2 Wallet app, a
`client_master_wallet` row in transaction-service that maps Rewards' client id to that wallet, and the wallet's address
pinned here as `REWARDS_TREASURY_WALLET_ADDRESS`. Someone must fund the wallet before the first approval (who funds it,
and with how much, is decided outside this code); `GET /admin/treasury` shows its balance and
`REWARDS_TREASURY_LOW_BALANCE` sets when the page warns that it is low. Payout also needs transaction-service with transfer
references (wso2-coin #56) merged and deployed. Without it the transfer is refused: the older service rejects the unknown
`reference` field with a 400, which is `rejected` (no coins move, and it is never retried by itself), so payments approved
before #56 is deployed stay `FAILED` with `rejected` until People Operations retries each one by hand after it is. See
"Deployment checklist".

A payment is one attempt at a time: the transfer (`POST /wallets/master/transfer`) carries the reference
`rewards:claim:` and the claim's id (one per claim, 50 characters), which transaction-service records, so a repeat of the
same transfer is answered as a replay and coins never move twice. An attempt sends nothing unless the payment's reference
is exactly its claim's (the table refuses any other, and `Pay` checks it again: a payment that somehow holds another is
`FAILED` with `rejected`, logged as `payout_bad_reference` with the claim number, and sends nothing, since an empty
reference would make transaction-service invent its own and so make the transfer not idempotent). The first attempt sends the
transfer; an attempt that follows a recorded attempt first looks the reference up (`GET /transactions/{reference}`), because
the recorded one may have moved the coins without Rewards hearing of it; a lookup that fails stops the attempt (nothing is
sent) and is recorded with the same code a transfer's failure gets (a 403 is `not_registered`, a 400 `rejected`, a timeout, a 5xx
or a 401 `service_unavailable`). An attempt that died before it recorded anything
is not counted, so the next one sends the transfer straight away, which is safe: transaction-service resolves a used
reference first and answers it as a replay. A transfer found, or answered, under the reference is accepted only if it was
answered under the reference that was sent, is from the treasury, to the claim's wallet and for the claim's coins; any
other transfer under that reference is `reference_conflict` (never paid, never retried by itself). A `reference_conflict`
can also hide a payment that was made: if transaction-service's mapping of Rewards' client to its master wallet changes
between two treasury checks, a transfer can leave from the new wallet, and the payment is recorded as
`reference_conflict` although the employee was paid. That first transfer from another wallet also pauses every payment
at once, as a mismatched check does (`treasury_mismatch`, an ERROR with no address), so no second one leaves from it;
the pause lifts when a check finds the pin again (the next regular one, 10 minutes later, or a re-check by hand). Only
a transfer the attempt made counts: a lookup or a replay that finds an older transfer from another wallet (one made
before the pin was changed on purpose) is `reference_conflict` without the pause.
Before paying one outside Rewards, look its reference up in
transaction-service (`GET /transactions/{reference}`). An attempt that does not pay leaves the payment `FAILED` with a code, never what transaction-service said:
`insufficient_funds`, `wallet_not_found`, `not_registered`, `reference_conflict`, `service_unavailable` or `rejected`.
`wallet_not_found`, `reference_conflict` and `rejected` wait for a person; the rest are tried again after 1 minute,
5 minutes, 15 minutes, 1 hour, 3 hours, 6 hours, then every 12 hours (the `payment_retry` job, below).

**A treasury that is not confirmed holds a payment; it does not fail an attempt.** While the guard reports `mismatch`
(another wallet than the pinned one) or has no good check (`error`, or `unknown`: not checked yet), `Pay` sends and looks
up nothing, and writes a hold (`Store.MarkHeld`): the payment is `FAILED` with `treasury_mismatch` or
`treasury_unavailable`, so People Operations sees why it waits, its `attempts` stay as they were, its next try is a
fixed minute away (no growing back-off: a mismatch that lasted hours would otherwise put every payment on the 6 or 12
hour step), and its `failedSince` is set, or kept if the payment was already failing, so a hold that lasts a day is in
the daily digest like any other failing payment. The job pays the payment as soon as the guard passes, within about a
minute of it, so nobody has to retry the payments by hand after a treasury outage or after the pin is corrected. A
payment that was attempted before still looks its reference up first, as any such payment does. Every outcome is logged
as `payout_result` with the claim number, the result (`paid`, `replayed`, `failed` or `held`), the attempts (a hold
shows them as they were) and the failure code, never a wallet address, a balance or a body. A hold is a WARN, as a
failed attempt is.

**The job pays; the requests do not.** An approval writes the payment, due at once, and answers; a retry by hand makes a payment
due now and answers (see below). Both are one short database write, so neither waits for transaction-service and neither can be
cut by a gateway while the backend finishes. The `payment_retry` job (every 30 seconds, below) picks the payment up, so an approved
claim reads `PAID` within about a minute: up to 30 seconds for the next run, plus the attempt, whose slowest parts are the treasury
check (up to 10 seconds when one is due), the lookup (up to `UPSTREAM_TIMEOUT`, 25 seconds), the transfer (10 seconds) and the mark
(10 seconds). A run pays up to 10 payments, one after another, so a backlog behind a slow transaction-service takes more than one
run. A repeated approval is 409 `already_decided` (it names the caller); a repeated retry before the job runs is the same 200.
This holds only while some replica runs the jobs: with `JOBS_ENABLED=false` on every replica nothing pays, so approvals stay `PENDING`
and a retry by hand answers 200 but only queues, until jobs run again (see Background jobs). Nothing is lost or paid twice by the wait.

**Payments for People Operations.** `GET /admin/payments` lists the payments for People Operations: the open ones oldest first, with each one's
claimant, wallet, coins, status, failure code, attempts, next attempt and when the current run of failures began; `counts` has the three
statuses whatever the list is narrowed to. `POST /admin/payments/{claimNo}/retry` queues the payment for the job: it sets the payment's `next_attempt_at` to now and changes
nothing else (a `FAILED` payment stays `FAILED` with its failure code, no attempt is counted), so the job pays it at its next
run, within the minute, and answers the payment as it now stands, 200, `nextAttemptAt` about now. That also takes a payment that
waits for a person (no retry planned) or sits in a back-off of hours. A repeat before the job runs is the same 200. The retry
refuses a payment that was paid (409 `already_paid`) and one the job is sending (409 `payment_in_progress`, "This payment is being
sent. Try again in a minute."): the job leases a payment as it begins to pay it, `PENDING` or `FAILED`, for 2 minutes
(`leased_until`, `payout.Lease`), and a retry that queued it meanwhile would make a second attempt on a reference that is being
sent. The lease is its own column: `next_attempt_at` is only the back-off, so a `FAILED` payment waiting out a back-off, which nobody
holds, is queued by a retry, and one the job is sending is not. An outcome ends the lease; a job that died leaves it to lapse.
`GET /admin/treasury` shows the pinned wallet, its balance and `low` (the balance is under
`REWARDS_TREASURY_LOW_BALANCE`; always false for 0), and `pinState` (the guard's state). The balance is returned only while the guard is `ok`
and transaction-service reports the pinned wallet; if it reports another one, `pinState` is `mismatch` and there is no balance. The page
reads the wallet itself, so when what it sees disagrees with the guard (another wallet while the guard was `ok`, or the pinned wallet
while it was `mismatch`, `error` or `unknown`) it makes the guard check again at once (`TreasuryGuard.Refresh`): the payments stop, or go
on, then and not at the guard's next check, up to 10 minutes later. The page's routes are `permPeopleOps`; the retry shares the `admin` bucket. The email link to the page is `/people-ops/rewards/payments`.

**Locally.** Run `make fakes` and the server with the treasury pin of the fakes (`.env.example` sets it), as in the Developer
guide. Send a claim as `you@wso2.com`, approve it as `lead.manager@wso2.com` (Roles section): the answer's `payment` is `PENDING` at
once, and within a minute (the job runs every 30 seconds) the claim reads `PAID`, and `GET http://127.0.0.1:8081/sent` lists the
emails the fake was given, each as `{subject, to, html}`: "Rewards claim RW-000N is waiting for your decision" and "Your Rewards
claim RW-000N was paid" once the outbox job has run (up to 15 seconds more; email needs `EMAIL_BASE_URL`, `EMAIL_FROM_ADDRESS` and
`REWARDS_WEB_URL`). To see a failure, `PUT http://127.0.0.1:8081/fake/treasury-balance` with `{"balance":"1"}` and approve another
claim: its `payment` is `PENDING` for the employee, and for People Operations (`AUTH_PEOPLE_OPS_GROUPS` and a token with that group)
`GET /admin/payments` shows it `FAILED` with `insufficient_funds` after the job's run. Put the balance back (`{"balance":"5000"}`)
and `POST /admin/payments/{claimNo}/retry` answers at once (still `FAILED`, its next attempt now); within a minute the job pays it
(`PAID`), and a retry after that is 409 `already_paid`. The job also pays a `FAILED` payment when its next attempt comes, a minute
after the failure, so a payment that is queued by hand may already have been paid by then.

### The local fakes

The fakes (`make fakes`) treat any `@wso2.com` email as an employee: `Active` by default, `leaver…` is `Marked leaver`,
`left…` is `Left`. Every employee has the lead `lead.manager@wso2.com` and House 3 (Phoenix), except `nolead…` (no lead)
and `nohouse…` (no House). `nolead…` and the lead themselves (who has no lead of their own) get 409 `no_lead` on a Lead
activity; a House activity for `nohouse…` goes to People Operations. Everyone has two wallets, except `nowallet…`, who
has none. The directory query behind `GET /employees` lists ten people of every status (`jane.doe`, `john.smith`, `alex.kim`, `priya.shah`,
`sam.taylor`, the lead, and others), and honours the `Active` filter, so `GET /employees?q=jane` finds someone.
The treasury of the fakes is the wallet `0x7265776172647374726561737572790000000001` (set it as
`REWARDS_TREASURY_WALLET_ADDRESS`; `.env.example` does), which starts with 5000 coins. A transfer from it is idempotent
on its reference as transaction-service's is (a repeat of the same recipient and amount is a 200 replay, another
recipient or amount under the same reference a 409), `GET /transactions/{reference}` finds it, a recipient wallet
that starts with `0x0000` is refused ("Recipient wallet not found."), and a transfer over the balance is refused
("Insufficient funds."). Recipients are not credited, so `/wallets/me` keeps its fixed balances.
`PUT http://127.0.0.1:8081/fake/treasury-balance` with `{"balance":"10"}` sets the treasury's balance, to see a payment
fail with `insufficient_funds`.
The email fake (set `EMAIL_BASE_URL=http://127.0.0.1:8081`, `EMAIL_FROM_ADDRESS` and `REWARDS_WEB_URL` in `.env`) accepts
`POST /send-email` and sends nothing: `GET /sent` returns the last 50 emails it was given, oldest first, as
`{subject, to, cc, html}` (`cc` only for an email that has copies).

## Catalog management

Catalog Managers (`AUTH_CATALOG_MANAGER_GROUPS`) change the catalog through the `/admin` routes above; nothing else
writes it after the first seed. `make seed` fills a catalog that **never had an item** only: a database with any category
row, a retired one included, or any row in the catalog audit, is left exactly as it is and the run prints
`catalog: has or had items, seed skipped`, so it can never undo a manager's edit, retire what they added, or give a new
item the slug of one a manager deleted (it would start with that item's history, at its version). A catalog whose items
were all deleted has no category but still has its audit rows, so it is not seeded again. A change to the seed in `cmd/seed` therefore does not reach a catalog that
already has rows; the manager makes it.

**Items.** A category holds sub-categories and a sub-category holds activities, each in a shelf order that the claim
form follows. An item's id is the slug of its name when it is made (lower-case ASCII, accents dropped, other characters
as hyphens, at most 55 characters; a slug that is taken, or that a deleted item had, gets `-2` to `-20`, then eight hex
digits; a name with no Latin letter gets `category-`, `subcategory-` or `activity-` and eight hex digits), and it never
changes: a rename keeps the id. A deleted item's id is never given to another item.
An item never changes its parent either; to move an activity, retire it and add it again. The fields and their limits:
a name of 1 to 120 characters (200 for an activity), a category's caption of at most 200, an activity's hint of at most
300, its limit wording of at most 60, coins from 1 to 10,000, a yearly limit from 1 to 127 or none, an approver of any
kind but `AUTOMATIC`, and `hackathon`. A create and a `PUT` carry every one of them (a `PUT` replaces them all): a field
left out is 400, and `hint`, `maxPerYear` and `limitText` take `null` for none.
A category also has an optional `icon`, the name of a Lucide icon the webapp draws (such as `graduation-cap`), or `null`
for none, when the webapp shows its default icon; it is decorative only. The webapp holds the list of icons a manager
can pick, so the backend checks the name's form only, never the list (a new icon needs no backend change): 1 to 64
characters, lower-case letters and digits in runs split by single hyphens, not trimmed; anything else, `""` included, is
400 `icon_invalid`. Because only the form is checked, a well-formed name the webapp does not know is stored and served
as it is, `constructor` included (the one key every plain JavaScript object inherits that has this form). A client
must look the name up as an own key (a `Map`, or `Object.hasOwn` on a plain object, never `icons[name]` alone) and
show its default icon for a name it does not know; the webapp uses a `Map` with a default. It is the one field a body
may leave out: a create without it makes no icon, and a `PUT` without it keeps the icon the category has (`null`
clears it). Every category object the API answers carries `icon`, `null` for
none: `GET /catalog`, `GET /admin/catalog` and the answers to a create and an edit. Categories made before icons came
have none (no backfill). Sub-categories and activities have no icon. The icons are kept in `rw_category_icons`, one row
for each category that has one (no row is no icon), so `rw_categories` is not altered; a category's delete takes its
row with it (`ON DELETE CASCADE`), also when an older binary that knows no icons deletes it. Tenure activities are `AUTOMATIC`: the
system adds them, and every write to one is 409 `automatic_activity`. A change never touches a claim already sent: a
claim keeps the name, coins, approver and limit it was sent with. A yearly limit added to an activity (or the hackathon
switch turned on) counts claims from the day it is set: claims already sent that year are not counted against it.

**Versions and the audit.** Every write adds one row to `rw_catalog_audit` (who, when, the item's fields before and
after as JSON, a category's `icon` among them, so an edit that changes only the icon is audited like any other; rows
written before icons came have no `icon` key), in the same transaction as the write, so a change to an item exists exactly when its audit row does (a
move is the one write that also touches other rows, below). The number of
an item's rows is its version: a seeded item no one has written is at 0, and a `PUT`, retirement, restoration or delete
names the version it read, so a write made since is 409 `version_conflict` and nobody overwrites a change they did not
see. A move names none. A `PUT` that gives the item the values it already has changes nothing: it is the same 200 with
the item at its current version, writes no audit row, spends no version and is not logged. The history outlives the
items it describes: a deleted item's rows stay, and since its slug is never given again, a new item always starts at
version 1 with a history of its own. `GET /admin/catalog/audit` lists it, newest first. The table holds the history to
its shape: `action` is one of the seven words the code writes, and `before` is NULL exactly for a create and `after`
exactly for a delete (the checks `ck_catalog_audit_action`, `ck_catalog_audit_before_json` and
`ck_catalog_audit_after_json`).

**What a write does, in order.** One transaction, in this order: take the locks (below), read the item, check the
version, check the rules that need the rows (a retire needs no active child, a restore needs an active parent, a delete
needs no child at all, or for an activity no claim), write, audit. A move locks the whole sibling set, renumbers it 1 to
N in its current order and swaps places: an active item with the nearest **active** sibling before it or after it, so
the retired rows between them stay where they are (they show only under "Show retired", and one click should be one
visible step), a retired item with the sibling next to it. An item with no sibling to swap with (the first moved up, the
last moved down, an active one with only retired rows beyond it) changes nothing, writes no audit row and is not logged,
and the answer is the same 204. A move is audited on the moved item only: one `moved_up` or `moved_down` row. The
renumbering of its siblings (the swap partner and every row whose place changes, an AUTOMATIC activity's included) is
not a change to them: they get no audit row and their version does not change. Their name, fields and active flag are
as they were; the place belongs to the shelf. So when a delete left a gap, the moved item's own row can show the same
place before and after, since the renumbering closed the gap, and the history of the siblings does not show their
change of place. A retire of a retired item and a restore of an active one are the same, whatever the
version. Retire from the bottom up and restore from the top down; delete only what has nothing under it.

**Locks.** Writes take their locks in one order, so two of them never wait for each other in a circle: the category set's
named lock, then the parent's row (`FOR UPDATE`), then the siblings (a move), then the item's own row. A write skips a
step it has no use for and never reorders them. The named lock is a MySQL user lock,
`rewards:<the first 16 hex characters of SHA2(DATABASE(), 256)>:catalog-categories` (43 characters, so one database does
not hold up another on the same server), taken by a move, retire or restore of a **category** (categories have no parent
row to lock, so it serialises the set) and by every **create and every delete, of any kind**. The creates and deletes
take it because a new item's id is checked against the audit (a deleted item's id is never given to another) and a
create and a delete of the same id under two parents lock different rows: without the lock the create could count no
audit row, wait for the delete, succeed when it commits and start above version 1 with the old item's history. An edit
of any item's fields, and the move, retire and restore of a sub-category or an activity, do not take it. A
write that cannot get it within 10 seconds is 503 `catalog_busy` and wrote nothing; the caller tries again. `make seed`
takes it too, so it cannot read an empty catalog while a manager creates the first category and then seed over it. The
lock belongs to the connection, which is dropped, not pooled, if its release fails.

**A delete, a retire or an edit and a claim at the same moment.** The service reads the activity before it stores a
claim, so a write to the activity can commit in between. The send's transaction therefore reads the activity again, first
of all, under a shared lock (`SELECT ... FOR SHARE`), and a retire, an edit and a delete hold the row exclusively, so
each is either before the send, which sees it, or waits until the send has committed. The send then applies the
activity as it is now, with the rules a send made just after the change would meet and so with the answers they already
have: a retired or deleted activity is 409 `activity_inactive`; a yearly limit that was added, changed or removed is the
one the claim is counted under (409 `limit_reached` when it is used up, no slot when there is none any more); a hackathon
switch turned on needs an event name (400 `event_name_required`; 409 `event_already_claimed` when the name is held), and
one turned off takes none (400 `event_name_not_allowed`). Nothing is stored for a refusal, and the same claim can be sent
again. A change to the name, coins, hint or approver is not applied: the claim keeps the snapshot it was sent with. A delete looks for claims while it holds the row exclusively, and the claim's foreign key holds it shared, so the
two are serial too: either the claim got there first and the delete is 409 `in_use`, or the row is gone and the send is
409 `activity_inactive`. None is a 500, and nothing is left behind. An activity a claim used can only be retired, which
leaves its claims in the queues and decidable.

**Logs.** A write that changed something logs one `catalog_changed` line with the item's `kind`, `id` and the audit
`action`, and never a name, a field or the actor; a refusal and a write that changed nothing (an edge move, a retire of
a retired item, a `PUT` of the values the item has) log none.

**People Operations is told.** Only Catalog Managers can read the history, so a manager could raise an activity's
coins and a friend's claim would be paid within a minute with nobody else seeing it. A security review asked for an
independent check, and the application owner chose an email to People Operations: a new activity, and an edit that
changes an activity's coins, yearly limit, hackathon switch or approver, queue one `catalog_changed` email to
`REWARDS_PEOPLE_OPS_EMAIL` (see Emails) in the write's own transaction, so it exists exactly when the write committed
and a refused write (a version conflict, a retired parent) leaves none. The hackathon switch counts because it puts
the activity under the once-per-hackathon rule, which changes what can be claimed as a yearly limit does. The email
names the activity, its category and sub-category, each of the four terms (its value for a create, before and after for
each one an edit changed), who made the write and when. A retire or a delete of a category, a sub-category or an
activity queues one `catalog_removed` email the same way: it names the item, where it sat (its category, and for an
activity its sub-category), an activity's four terms as they stood, who made the write and when, and says what the
change means (a retired activity is no longer on the claim form, and the claims already sent for it stay decidable; a
retired category or sub-category had nothing active under it, so the claim form was already not showing it; a deleted
activity had no claim; a deleted category or sub-category had nothing under it). A retire of a retired item (no
change), a refused retire or delete (`in_use`, `has_children`, `has_active_children`, a version conflict) and a
rolled-back one send none. An edit of the name, hint or limit wording alone, a `PUT` that changes nothing, a move, a
restore and every create or edit of a category or a sub-category send none. Neither email has a button, since the
catalog's pages need the Catalog Manager permission; each says the change is in the catalog history. It is not a
review step: the write stands whatever People Operations does, and nobody gets new read access.

## Emails

Rewards sends seven emails through the infra email-service (`POST /send-email`). They are plain and short, carry no
attachment, and carry no evidence content: no note, no link, no file. The only part of a wallet in one is the last four
characters in `claim_paid`, and the outbox row of that email holds the same four characters, not the address. The links in
them are `REWARDS_WEB_URL` plus a path.

| Template | When | To | What it says |
|---|---|---|---|
| `claim_waiting` | A claim is sent | The approver it is routed to | The claim number, the employee, the activity, the coins and the date completed; why this approver got it (their lead, named organizer, People Operations or a House claim); a link to review it |
| `claim_rejected` | A claim is rejected | The employee who sent it | The claim, the decider's name and the reason; a link to the claim |
| `claim_paid` | A payment is recorded as paid | The employee who sent the claim | The claim, its coins and the last four characters of the wallet they went to ("We paid 10 coins … to your wallet …8F3A"); a link to the claim |
| `payments_failed` | Daily at 03:00 UTC, when payments have been failing for over a day (`payments_failed_digest`) | `REWARDS_PEOPLE_OPS_EMAIL` | Each such payment's claim number, coins, failure code and the time its failures began (the first 50, and a count of the rest), and a link to `/people-ops/rewards/payments`; no name, address or wallet |
| `catalog_changed` | A Catalog Manager creates an activity, or changes an activity's coins, yearly limit, hackathon switch or approver (see Catalog management) | `REWARDS_PEOPLE_OPS_EMAIL` | "created" or "changed", the activity with its category and sub-category, the coins, the yearly limit ("No yearly limit", "Once a year", …), the hackathon switch (Yes or No) and the approver in words (Lead, People Operations, House organizer or People Operations, Organizer, Organizer or People Operations): each value for a create, "before → after" for each one an edit changed; who made the change (their name, or their email when the token has none) and when, in UTC. No button: it says the change is in the catalog history. No claim or evidence |
| `catalog_removed` | A Catalog Manager retires or deletes a category, a sub-category or an activity (see Catalog management) | `REWARDS_PEOPLE_OPS_EMAIL` | "Rewards activity retired: Blood donation" (or deleted, and category or sub-category): who did it (their name, or their email when the token has none) and when, in UTC; one line on what it means ("It is no longer on the claim form. Claims already sent for it are not affected: waiting ones can still be approved or rejected." for a retired activity, "No claim had used it, so no claim is affected." for a deleted one, "Nothing under it was still active, so it was already off the claim form; it stays off until it is restored." for a retired category or sub-category, "It had nothing under it, so no activity or claim is affected." for a deleted one); its category and sub-category, and for an activity its coins, yearly limit, hackathon switch and approver as they stood. No button: it says the change is in the catalog history. No claim or evidence |
| `evidence_deleted` | The evidence files of an approved, rejected or withdrawn claim are deleted at the end of the retention (`evidence_retention`) | The employee who sent the claim, with `REWARDS_PEOPLE_OPS_EMAIL` in CC (no copy when it is unset) | "For privacy, the evidence files of your Rewards claim RW-0012 (activity) were deleted after the retention period, which ends 30 days after it was approved. Your claim and its coins are not affected." For a rejected claim "after it was rejected", for a withdrawn one "after you withdrew it", each followed by "Your claim is not affected." It says when the period ends, not that the files went that day: a claim already past it at the deploy has its files deleted later (the number is `REWARDS_EVIDENCE_RETENTION_DAYS`; the payload carries the claim's `status` for the wording); a link to the claim; no file name |

**Recipients.** A claim to a lead or a named organizer is emailed to that person. A People Operations claim goes to
`REWARDS_PEOPLE_OPS_EMAIL`. A House claim goes to its House's address in `REWARDS_HOUSE_APPROVER_EMAILS` when the
House has an approver group, and to the People Operations address otherwise. The rejection, the payment and the evidence deletion go to the employee, the digest and the catalog notices (`catalog_changed`, `catalog_removed`) to People Operations. The evidence deletion is the one email with a copy: `REWARDS_PEOPLE_OPS_EMAIL` in CC.
Every email is sent from `EMAIL_FROM_ADDRESS`, with `REWARDS_PEOPLE_OPS_EMAIL` as its Reply-To and as the "Something
wrong?" contact (left out when unset). Addresses are stored trimmed and lower-cased. An address that is missing or
not one plain ASCII address of at most 320 characters is skipped: the claim, the rejection or the catalog write still goes through, and
the log says so (`email_skipped`, naming the template and the problem, never the address). A mailing-list member
who sends a People Operations or House claim that is routed to their own list gets its `claim_waiting` email,
because the backend cannot list a group's members to leave them out; they still cannot see or decide their own
claim.

**Nothing is queued without `EMAIL_BASE_URL`.** With it unset, email is off: no row is written, the outbox job does
not run, `GET /health/dependencies` shows `email` as `not_configured` and startup logs that once. An event while
email is off never gets an email, and no backlog is built to go out when it is switched on. With it set,
`EMAIL_FROM_ADDRESS` and `REWARDS_WEB_URL` are required, and startup warns about a missing
`REWARDS_PEOPLE_OPS_EMAIL` or a House with an approver group and no address. Queueing does not depend on the
background jobs: with `JOBS_ENABLED=false` (a local run, or every replica but one) a replica still queues, and the
replica that has jobs on sends what all of them queued. When no replica has jobs on, the emails wait and are all sent
together once jobs are on again, so startup logs one `email_jobs_disabled` WARN (no address) on a replica with email on
and jobs off.

**Delivery.** An email is a row in `rw_email_outbox`, written in the transaction of the change that causes it (a new
claim, a rejection, a payment recorded as paid, an activity created or its terms changed, a catalog item retired or
deleted, an evidence deletion), so it exists exactly when the change was committed and a refused change leaves none; a dedupe
key (`claim_waiting:<claim id>`, `claim_rejected:<claim id>`, `claim_paid:<claim id>`, `payments_failed:<UTC date>`,
`catalog_changed:<activity id>:<version the write made>`, `catalog_removed:<kind>:<item id>:<version the write made>`, with
the kind `category`, `subcategory` or `activity`, `evidence_deleted:<claim id>`) keeps a replayed step from queuing it twice.
A deleted item's audit rows stay, so its version never goes back and an activity retired and then deleted gets one
`catalog_removed` email for each write.
A copy (CC) is a row of `rw_email_outbox_cc` written with its email (stored trimmed and lower-cased; a copy that is
blank, not a usable address or the recipient's own is left out, and the email still goes to its recipient), and it
goes when its email's row is deleted (a foreign key with `ON DELETE CASCADE`). The payment's email is queued only by the
call that changed the row to `PAID`, so a second settlement of one payment (two replicas finishing one transfer) queues none. The `email_outbox` job sends the rows
(see Background jobs): a failed send is retried after 1 minute, 5 minutes, 30 minutes, 2 hours and 12 hours, and the
sixth failure is final (`FAILED`, with its reason: an HTTP status, a MySQL error number or the transport error text,
never the service's reply). Only a send that was made counts as a failure: a row the job did not get to in a run (or
whose send a shutdown cut off) keeps its tries. The outbox is at-least-once: an email may very rarely arrive twice (a
replica that stops between the send and the mark), and one is not lost without a `FAILED` row. A `SENT` or `FAILED`
row is never changed again. A `claim_waiting` email says the claim waits for a decision, so just before it is sent the
job checks that the claim still does: a row whose claim was withdrawn, rejected or decided in the meantime (an outage
can last hours) is settled `FAILED` with the reason `skipped: the claim is no longer waiting`, and is not sent.
The `email_outbox_retention` job deletes the rows created more than 30 days ago (they hold an address and a name; their copies go with them),
`PENDING` ones included, whether email is on or not: an email that has not gone out in 30 days is dropped unsent, and
the sender never sends one that old, even before the retention gets to it. No log line holds an address, a subject or a body; the jobs log the
outbox id and the template, or a count.

**After a long email outage.** The backoff covers about 15 hours, so an outage longer than that leaves its emails
`FAILED` and they are not tried again. That includes an email queued shortly before the outage that used up its six
tries during it. Once the email service is back, queue them again by hand, with a database user that may `UPDATE` the
table (look at them with the same `WHERE` in a `SELECT` first). Replace the date with the start of the outage, in UTC:

```sql
UPDATE rw_email_outbox
SET status = 'PENDING', attempts = 0, next_attempt_at = UTC_TIMESTAMP(6)
WHERE status = 'FAILED' AND next_attempt_at >= '2026-12-10 00:00:00'
  AND (last_error IS NULL OR (last_error NOT LIKE 'render:%' AND last_error NOT LIKE 'skipped:%'));
```

The rows are picked by their last attempt, not by when they were queued (`created_at` does not change while an email
is retried, so it would leave out an email queued before the outage). A `FAILED` row keeps in `next_attempt_at` the
end of the lease its last attempt took, five minutes after that attempt began, so the statement takes every email
whose last attempt began at the start of the outage or later, and, because of the five minutes, one whose last attempt
began just before it. The `render:` rows are left out: an email that cannot be rendered fails again whatever the
service does. So are the `skipped:` rows, the "waiting for your decision" emails that were not sent because their
claim had been decided meanwhile (see Delivery): they would be skipped again. Do this within 30 days of the outage:
the retention deletes a `FAILED` row 30 days after it was created, and it is gone then.

**Debug mode.** `EMAIL_DEBUG_RECIPIENTS` sends every email only to the addresses it lists: the subject gets
"[Test copy] " in front, Cc and Bcc are dropped, the Reply-To is replaced by the same addresses (a reply to a test
copy never reaches the real People Operations list), the "Something wrong? Contact" line of the body names the same
addresses instead of the People Operations address, and a notice at the top of the body names the people it was
meant for and the Reply-To it had (as text, not a link). Production emails are not changed. Set it in every
environment but production, so real claims can be tried without writing to real people: startup enforces both
halves (`REWARDS_ENVIRONMENT` `dev` or `stage` with email on needs it, `production` refuses it).

**Locally.** Run `make fakes` and set `EMAIL_BASE_URL=http://127.0.0.1:8081`, `EMAIL_FROM_ADDRESS` and
`REWARDS_WEB_URL` in `.env`. The fake sends nothing: `GET http://127.0.0.1:8081/sent` returns the last 50 emails it
was given, oldest first, as `{subject, to, cc, html}` (`cc` only for an email that has copies). Send a claim and reject it as in the Roles section, wait up to 15
seconds, and read them there.

## Background jobs

Six jobs run in the server process. `email_outbox` runs every 15 seconds, where email is set up (`EMAIL_BASE_URL`
is set, so there is a sender). `email_outbox_retention` runs hourly, whenever jobs are on, with or without email.
`evidence_cleanup` and `evidence_retention` run hourly, where evidence storage is set up. `payment_retry` runs every 30 seconds and
`payments_failed_digest` daily at 03:00 UTC, whenever jobs are on. The three hourly jobs make their first run two minutes
after the replica starts (Stage redeploys more often than hourly, so an hourly first tick might never come; that run
takes the job's lock too). So with `JOBS_ENABLED` on there is always at least the retention and the two payment jobs, and `JOBS_ENABLED=false`
turns all of them off on a replica. That includes `payment_retry`, the only thing that pays a payment: while no replica runs the jobs, no
payment is made (approvals stay `PENDING`, a retry by hand only queues), and the next run after any replica runs them again pays what is due.
Keep at least one replica's jobs on in every environment that pays. A MySQL `GET_LOCK` per job, taken on a connection from a small pool of its own,
lets one replica run it at a time; `rw_job_state` keeps the last run and its status. MySQL user locks belong to the
server, so the lock name carries the database (`rewards:<16 hex of SHA2(DATABASE())>:job:<name>`): environments
whose databases share one MySQL server never block each other's jobs.

On a shutdown the server stops starting runs and waits for the ones in progress until its 15-second deadline (shared
with the draining of requests). Runs still going then are cancelled, and it waits up to eleven seconds more for them
(a cancelled outbox run can still write twice in a row, the mark of an email it had just delivered and the hand-back of
the rows it did not try, five seconds each, and a cancelled payout run records a payment's outcome, which has ten), so
the database is not closed under a write that is still landing, and the 15 seconds and these 11 stay inside the 30 a pod
is given; a run that does not stop in that time is given up on and logged.

### email_outbox

Each run claims up to 20 due rows, the one due longest ago first (`FOR UPDATE SKIP LOCKED`), and leases them for five
minutes, counting the attempt, so a replica that stops mid-send leaves rows that come due again. It renders and sends
each, marks it `SENT`, and retries or fails as described under Emails; those writes, and the hand-back below, run on a
context of their own, so a shutdown does not leave a delivered row pending or lose a retry. A render failure (an
unknown template, a payload that is not JSON) is `FAILED` at once, and so, without a send, is a `claim_waiting` email
whose claim is no longer waiting (see Delivery). No send starts in the last minute of a lease, so a batch that runs
long (a slow email service) does not reach the time its rows can be claimed again. A run that ends early, for that
reason, because the server is shutting down or because the database fails, hands back every row it did not try, in one
statement, with the attempt the lease counted returned, and they come due at once. A row goes back only while it
still holds the lease that run took, so a run that resumes after its lease ran out, when another run has claimed the
row, changes nothing. A send that the shutdown cut off
was not refused by the email service, so it is not a try either and goes back with them. The email client's own
timeout is `UPSTREAM_TIMEOUT` but at most 30 seconds, so a send ends inside that last minute whatever
`UPSTREAM_TIMEOUT` says, and it covers the call for the client-credentials token too; that call also stops when the
send is cancelled, so a shutdown does not wait for a token endpoint that does not answer. The HR and
transaction-service clients fetch their token the same way, inside their own timeout and on the call's context. The log lines carry the outbox id and the template: `outbox_sent`; `outbox_send_retry` and
`outbox_failed`, which also carry `err`, the reason kept on the row; `outbox_lease_nearly_over` and
`outbox_run_cancelled`, which carry `left`, the number of rows it did not start; and `outbox_skipped`, which carries
`reason` (`claim_not_waiting`). Nothing else.

### email_outbox_retention

Each run deletes up to 500 `SENT` and `FAILED` rows created more than 30 days ago, oldest first, because a row holds
an address and a name and nothing reads it once the email is settled (the claim's history is the record), and then up
to 500 `PENDING` rows created more than 30 days ago: an email that has waited that long (queued before email was
turned off, or while every replica had jobs off) is stale, so it is dropped unsent. The sender already stops taking a
row once it is 30 days old, so a stale backlog never goes out; unsent rows are deleted 5 minutes (one send lease) after
that, so none is deleted while a send holds it. It is a job of its own, with its own
lock, so the 30 days hold whether email is on, off or down. 500 an hour is 12,000 a day, far more than Rewards queues.
It scans the table once an hour and needs no index for that. Its log lines carry `deleted`, a count, and are written
only when something was deleted: `outbox_pruned` (INFO) for settled rows and `outbox_expired` (WARN: someone never got
an email) for unsent ones.

### payment_retry

Every 30 seconds (its first run 30 seconds after the start), `RunDue` pays up to 10 due payments, one at a time. It is the only
place a payment is paid: an approval writes its payment due at once, and a retry by hand only makes a payment due now, so this job
is what pays them, within a minute of the request. It takes the payment that is due, `PENDING` or `FAILED` with its
`next_attempt_at` (the back-off) come and no lease running (`leased_until` empty or past; the longest overdue first, `FOR UPDATE
SKIP LOCKED`), leases it for 2 minutes, pays it as `Pay` does (the treasury check, a lookup of the reference when the payment has
a recorded attempt, then the transfer) and records the outcome, and only then takes the next. Every attempt thus starts under a
full lease and ends inside it (a slow attempt is under a minute: the check, the lookup, the transfer and the mark are each
bounded), where a batch leased in one go would leave the later payments waiting after their lease ended. The batch is 10 so that
a run stays short when transaction-service is slow; payouts are low volume. Runs never overlap: a replica runs a
job's ticks in turn, and a second replica takes the database lock (`GET_LOCK`) for the whole run or skips the tick. A payment that does not go through is `FAILED` with its code and its next attempt (1
minute, 5 minutes, 15 minutes, 1 hour, 3 hours, 6 hours, then every 12 hours; a `wallet_not_found`, `reference_conflict` or
`rejected` waits for a person, who retries it by hand, which makes it due now). A payment the treasury guard holds
(`treasury_mismatch`, `treasury_unavailable`) is not an attempt: it keeps its attempts, is due again in a minute whatever
it had before, and is paid at the first run after the guard passes (see Payout). A payment whose outcome could not be recorded is
logged (`payout_unsettled`, by claim number) and keeps its lease, so it comes due after the lease; the run then ends failed. The
outcomes are logged by `payout` (`payout_result`), never with a wallet, a balance or a body.

### payments_failed_digest

Daily at 03:00 UTC (a replica that starts after 03:00 and has not run it today runs it once), it reads the `FAILED` payments whose
current run of failures began 24 hours ago or earlier (`failed_since`) and queues one `payments_failed` email to
`REWARDS_PEOPLE_OPS_EMAIL`, with the dedupe key `payments_failed:<UTC date>`, so a second run the same day (or another replica) queues
no second one. It queues nothing when no payment has been failing that long, when `REWARDS_PEOPLE_OPS_EMAIL` is unset, and (as for every
email) while email is off. A payment that is paid, or that fails for the first time, is not in it. A payment the treasury guard has held for a day is
in it (a hold sets `failed_since` and keeps it), with `treasury_mismatch` or `treasury_unavailable` as its code. The log line `payments_failed_digest`
carries the number of payments and is written only when a row was queued: not while email is off, not for an address the outbox
cannot take, and not for a day's digest that is already there.

### evidence_cleanup

Each run takes the cutoff `EVIDENCE_ORPHAN_TTL` plus one hour (a send refuses an upload older than
the TTL, so nothing older can still be attached) and does two things, at most 500 of each:

1. **Unattached uploads** older than the cutoff, oldest first: the row first (`WHERE claim_id IS NULL`), then the
   blob. A blob that is already gone counts as deleted. A blob that cannot be deleted is left with no row, and
   step 2 deletes it, in this run or the next. A row a claim took in between keeps its blob (see below).
2. **Blobs under this database's `claims/{installId}/` with no row** (a crash between the upload and its insert
   leaves one, and so does a failed delete in step 1 or in `evidence_retention`), older than the same cutoff and named like an upload. Any
   other name, and anything under another install id, is never touched.

Every upload's blob is `claims/{installId}/{yyyy}/{mm}/{uploadId}.{ext}`. The install id is this database's, made
once by the migration (`rw_install`, MySQL's `UUID()`); the server reads it at startup and refuses to start
without it.

The log line `evidence_cleanup` carries counts only (`rows`, `rowsDeleted`, `rowsFailed`, `rowsAttached`,
`blobsListed`, `blobsDeleted`, `blobsFailed`). A run with a failed delete ends as failed: a `job_run` line with
`status=failed` and the cause, and `rw_job_state.last_status = 'failed'`.

**Two things the job takes for granted, and what happens when they are false.**

- *Every replica has the same `EVIDENCE_ORPHAN_TTL`, and the clocks agree to within the one-hour margin.* Then a
  send can never attach an upload the job has chosen. If a replica's TTL is shorter than another's, the job on
  the shorter one chooses uploads (25 h to 72 h old, say) that the longer one still accepts. Because the row goes
  first, and only while unattached, a claim that took one keeps its file: the row delete finds the row attached,
  and the blob is left alone. The job still says so: it logs a warning naming the upload id, counts it in
  `rowsAttached`, and the run ends failed. Treat any `rowsAttached` above 0 as a sign of a mismatched replica. To
  change the TTL cleanly, set `JOBS_ENABLED=false` on every replica, roll out the new `EVIDENCE_ORPHAN_TTL` until
  every replica runs it, then turn the jobs back on; a rolling deploy without that costs nothing but failed runs. The pause has a
  price: `JOBS_ENABLED=false` stops every job, `payment_retry` included, so no payment is made while it lasts (approvals stay
  `PENDING`, a retry by hand only queues; the payments are paid by the next run once jobs are on again). Keep the pause short, or skip
  it and accept the failed runs, where payouts matter more.
- *Each database keeps to its own install id.* Two databases pointed at one container (another environment's
  settings, a database recreated next to an old container) have different install ids, so neither job lists or
  deletes the other's files. A point-in-time restore keeps the install id, so after a restore the job deletes the
  old blobs of uploads the restore lost (up to 500 an hour, claims' files included if their claims were lost
  too). Blob soft delete is the safety net. See "Evidence storage" below.

### evidence_retention

An approved, rejected or withdrawn claim keeps its uploaded evidence files for `REWARDS_EVIDENCE_RETENTION_DAYS` (30
unless set) after it reached that state; then, for privacy, they are deleted. A waiting claim keeps them. Each run takes
the claims that are `APPROVED`, `REJECTED` or `WITHDRAWN`, reached that state more than that many days ago and still
have an uploaded file, oldest first, at most 50 a run. An approval or a rejection counts from its decision
(`decided_at`); a withdrawal has no `decided_at`, so it counts from its `WITHDRAWN` event in `rw_claim_events`, which
the withdrawal writes and nothing changes afterwards (not from `updated_at`, which any later update of the row would
move). The query reads the files that are left (`idx_evidence_files_claim_created`), each claim by its primary key and a
withdrawn claim's events by `idx_claim_events_claim`, so it needs no new index. The batch is small because each claim
queues an email: the first run after the deploy (or after the setting is shortened) does not email hundreds of people
at once, and the hourly runs that follow catch up. For each claim, one transaction locks and
deletes its `rw_evidence_files` rows, records the time in `rw_claim_evidence_deletions` and queues the
`evidence_deleted` email to the employee with `REWARDS_PEOPLE_OPS_EMAIL` in CC (dedupe key
`evidence_deleted:<claim id>`; nothing is queued while email is off, and the files go all the same); then the job
deletes the claim's blobs. The row goes before its blob, as in `evidence_cleanup`: a crash, or a blob that cannot be
deleted, leaves a blob with no row, and `evidence_cleanup`'s sweep deletes it within the hour (it is far older than the
orphan TTL). A second replica, or a second run, that reaches the same claim finds no file and does nothing, so the email
goes once. The links, the claim, its state, its payment and its coins are not touched. The states are listed in one
place (`retentionStatuses` in `internal/repository/retention.go`), and the store refuses a claim in any other. The email
says the files went after the retention period and when that period ends, counted from the approval, rejection or
withdrawal (see Emails); it does not claim they went that very day, since the first runs after the deploy reach older
claims late.

The claim then reads, for the employee (`GET /claims/{claimNo}`) and the approvers (`GET /approvals/claims/{claimNo}`),
with `evidence` empty, `evidenceDeletedAt` set and an `EVIDENCE_DELETED` line (`by` empty: no person made it) at the end
of its history. The line is made from `rw_claim_evidence_deletions`; `rw_claim_events` is an M1 table and its event
types are not changed.

Blob soft delete (see "Evidence storage" under the Deployment checklist) keeps a deleted file recoverable for the soft
delete retention, 7 days or more, so a file is gone for good that long after the email says so; keep the soft delete
retention short enough for that promise. A shorter `REWARDS_EVIDENCE_RETENTION_DAYS` makes the next runs delete the
files of every claim now past it, 50 an hour; a longer one stops deleting until claims reach it, and never brings back
deleted files.

The log carries claim numbers and counts only: `evidence_deleted` (INFO, a claim number and `files`) for each claim
cleared, a WARN with the claim number for a claim that could not be cleared (the next run tries it again) and for blobs
left to the sweep, and `evidence_retention` with `claims`, `claimsDeleted`, `claimsFailed`, `files`, `blobsDeleted` and
`blobsFailed`. A run with a failure ends as failed (`job_run` with `status=failed`, and `rw_job_state.last_status`).

## Deployment checklist

Where this checklist says `make migrate` or `make seed`, DevOps run the scripts of "Database scripts for DevOps" instead
(`make` is for local work). The service's database user needs DML on the Rewards tables, as the bullets below list; a
grant on the whole database covers them all.

Choreo Service `rewards-api`, Go buildpack, port 8080, `schemaFilePath: openapi.yaml`; see `.choreo/`. Before the
first deploy, and again for each environment:

- **Build variable `GOOGLE_BUILDABLE=./cmd/server`.** Without it the buildpack builds `.`, which has no Go files.
- **Environment marker (each environment).** Set `REWARDS_ENVIRONMENT` to the environment's name (`dev`, `stage` or
  `production`); the service refuses to start without it. Outside production, set `REWARDS_PRODUCTION_HOSTS` to the
  host names of production's upstreams (transaction-service, HR Entity, the token endpoints, the email service and
  the evidence storage account) and of production's database, so a production URL or database given to this
  environment stops startup; check that the `security_settings` line shows `productionHostCheck=true` and the
  expected `productionHostCount`. In production with email on, set `REWARDS_PEOPLE_OPS_EMAIL`, or startup stops.
- **Endpoint security on.** The gateway sets `x-jwt-assertion` only for a secured endpoint; without it every call is 401.
- **transaction-service audience (each environment, and whenever transaction-service's settings change).** It reads
  `JWT_AUDIENCE` (and `USER_JWT_AUDIENCE`, which defaults to it) and checks it only when set. Confirm it is unset, or
  that it accepts Rewards' assertion: set to another app's client id, Rewards' `GET /wallets/me` gets 401, which
  surfaces as 503 `coins_unavailable`, and nobody can claim.
- **`X-User-Assertion` pass-through.** Confirm the transaction-service gateway passes it and accepts Rewards'
  assertion, as for the Swag Store.
- **Migrations.** M2 treats `0001` as applied: every change is a new numbered file, and no M2 migration alters an
  M1 table (the category icon has a table of its own, `rw_category_icons`, made by `0005`; the evidence retention's
  deletion time and an email's copies have theirs, `rw_claim_evidence_deletions` and `rw_email_outbox_cc`, made by `0006`). An applied migration is
  never edited: `rw_applied_migrations` records file names, not contents, so a
  changed file that was already applied would not run again and nothing would notice.
- **Database grants (once per environment; confirm them in each).** `make migrate` runs before each deploy with
  schema-owner rights (`0003` creates `rw_catalog_audit`, `0005` `rw_category_icons`, `0006` `rw_claim_evidence_deletions` and `rw_email_outbox_cc`), and the service refuses to start unless the newest migration
  is applied and `rw_install` holds the install id (`0001` makes it). The service's own database user has DML only:
  `SELECT` on `rw_install`; `SELECT`, `INSERT`, `UPDATE` and `DELETE` on the catalog tables `rw_categories`,
  `rw_subcategories` and `rw_activities` (it only read them before the catalog was managed here, because the seed ran
  as the schema owner; without the writes a catalog write is a 500); `SELECT`, `INSERT`, `UPDATE` and `DELETE` on
  `rw_category_icons` (`0005`): `SELECT` for every catalog read and write (they join the table; `LockCategory` locks
  only the category's row, `FOR UPDATE OF c`, so no lock privilege is needed there), `INSERT` and `UPDATE` to give a
  category an icon or change it (an upsert), `DELETE` to take one away (`icon: null` on a category that has one; a
  category's delete takes its icon by the foreign key's cascade, which needs no privilege there). A write that leaves
  the icon as it is makes no statement on the table, so with
  `SELECT` alone only those icon changes fail, as a 500 (`TestCatalogWritesNeedOnlySelectOnIconsWhenNoIconChanges`);
  and `SELECT` and `INSERT` on `rw_catalog_audit` (it
  never updates or deletes an audit row). `SELECT` on `rw_activities` is also what lets a send read its activity again
  under a shared lock (`FOR SHARE`, which MySQL allows with `SELECT` and one of `UPDATE`, `DELETE` or `LOCK TABLES`; the
  user has the first two there) and tell a deleted activity (409 `activity_inactive`, as when a catalog delete races a
  first claim for the same activity) from any other foreign key failure: without it MySQL leaves the constraint name out
  of the error, the send cannot recognise the foreign key and the answer is a 500. Confirm the grants of each environment
  (`SHOW GRANTS`) before the first catalog write or send there. The email outbox's grants
  are under Email, the payments' (`rw_payments`) under Payout, and the evidence retention's here: `SELECT`,
  `INSERT` and `DELETE` on `rw_evidence_files` (the uploads already need them) and `SELECT` and `INSERT` on
  `rw_claim_evidence_deletions` (`0006`; a claim detail reads it, the job writes it, nothing updates or deletes a row).
  A whole-database DML grant (`SELECT`, `INSERT`, `UPDATE` and `DELETE` on every table of the database)
  covers every table, the ones a later migration creates included, so none of the per-table grants listed here and
  under Email and Payout needs making then; the lists say what each table must at least have. `make seed` is for a new, empty
  database only; on one that has, or had, a catalog it does nothing. The category lock needs no privilege (see Catalog
  management: 10 second wait, 503 `catalog_busy`).
- **Request body size.** The gateway must pass a 5 MiB body for `POST /evidence`; confirm it in each environment.
- **HR entity URL.** `HR_ENTITY_BASE_URL` is the GraphQL endpoint, so it ends in `/graphql`.
- **HR entity fields (checked against the HR entity source, 2026-12-07).** `employee(email: String!)` returns an
  `Employee` or null, and `workEmail`, `firstName`, `lastName`, `employeeStatus`, `managerEmail`, `houseId` (an
  `Int`) and `house` are all fields of it (the House comes from a join on HR's `house` table). An email HR has no
  record of answers `employee: null`, not `errors[]`, so `GetEmployee` returns no employee and no error; `errors[]`
  comes only from a failure inside HR, which Rewards treats as HR being down. The local fakes accept any query, so
  only a call to the real service proves the fields: after the first deploy, check that `/users/me` shows
  `hrAvailable: true` with a lead and a House for an employee who has both.
- **Evidence storage (once per environment).** A private container `rewards-evidence`; the backend identity needs
  Storage Blob Data Contributor on the container (it writes, lists and deletes blobs: the cleanup and retention jobs
  do the last two) and Storage Blob Delegator on the account (it signs the read URLs). Use one container per
  environment. Each database writes and sweeps only under its own `claims/{installId}/`, so a container shared by
  mistake loses nothing, but a restored database keeps its install id and sweeps the blobs of uploads the restore
  lost. **Turn on blob soft delete** on the storage account (a retention of 7 days or more) as the safety
  net: a deleted blob can then be undeleted, for the soft delete retention; the `evidence_deleted` email tells the
  employee their files were deleted, so keep that retention short (the default 7 days). No lifecycle rule is needed:
  `evidence_retention` deletes an approved, rejected or withdrawn claim's files after `REWARDS_EVIDENCE_RETENTION_DAYS`, and `evidence_cleanup`
  removes what no claim took. **Keep blob versioning off** on the account: the jobs delete a blob's current version
  only, so with versioning on every earlier version of a deleted file would stay.
- **Evidence retention (the first deploy of the version that has it).** Run the DevOps script
  `0004_evidence_retention_20261217.sql` (or `make migrate`) and confirm the grants (above). The job first runs 2
  minutes after a new replica starts. A replica of the previous version that is still running then can take its
  `evidence_deleted` emails from the outbox; it does not know the template, so it marks them `FAILED` (`render: ...`)
  for good, and their dedupe key never queues them again. Let the rollout finish within those 2 minutes, or, after it,
  queue those emails again by hand with a user that may `UPDATE` the outbox (they keep their copies, so People
  Operations is still in CC):

  ```sql
  UPDATE rw_email_outbox
  SET status = 'PENDING', attempts = 0, next_attempt_at = UTC_TIMESTAMP(6)
  WHERE template = 'evidence_deleted' AND status = 'FAILED' AND last_error LIKE 'render:%';
  ```

  The first runs also work through every claim already past the retention, 50 an hour, each with its email.
- **Catalog removal notice (the first deploy of the version that has it).** No migration and no DevOps script:
  `catalog_removed` fits the outbox's template column. A replica of the previous version that is still running can take
  a `catalog_removed` email from the outbox; it does not know the template, so it marks it `FAILED` (`render: ...`) for
  good, and its dedupe key never queues it again. Retires and deletes are rare, so check after the rollout, and queue
  any such email again by hand with a user that may `UPDATE` the outbox:

  ```sql
  UPDATE rw_email_outbox
  SET status = 'PENDING', attempts = 0, next_attempt_at = UTC_TIMESTAMP(6)
  WHERE template = 'catalog_removed' AND status = 'FAILED' AND last_error LIKE 'render:%';
  ```
- **Email (once per environment).** Run `make migrate` before the deploy: `0002` creates `rw_email_outbox`, and the
  service refuses to start until the newest migration is applied. The service's database user needs DML on
  `rw_email_outbox`, `DELETE` included (`email_outbox_retention` deletes settled rows after 30 days), and `UPDATE` if ops will re-queue failed emails by hand,
  and `SELECT` and `INSERT` on `rw_email_outbox_cc` (`0006`, an email's copies; they go with their email by the foreign
  key's cascade, which needs no `DELETE` there). Set `EMAIL_BASE_URL`,
  `EMAIL_FROM_ADDRESS` (the email service accepts one pre-approved sender), `REWARDS_WEB_URL`,
  `REWARDS_PEOPLE_OPS_EMAIL` and `REWARDS_HOUSE_APPROVER_EMAILS`; the shared OAuth2 app must be allowed to call the
  email service (`EMAIL_SCOPES` if it needs one). Set `EMAIL_DEBUG_RECIPIENTS` in every environment but production:
  with `REWARDS_ENVIRONMENT` `dev` or `stage` the service refuses to start with email on and no debug list, and with
  `production` it refuses to start with one. Without `EMAIL_BASE_URL` the service runs with email off (see Emails).
- **Payout (once per environment).** Run `make migrate` before the deploy: `0004` creates `rw_payments`. The service's
  database user needs `SELECT`, `INSERT` and `UPDATE` on `rw_payments` (an approval inserts the payment and the payout
  updates it; nothing deletes one), or an approval is a 500 and a payment is never recorded as paid. The payments page,
  the retry job and the digest need no more than that (`SELECT` and `UPDATE`); the paid email needs `INSERT` on
  `rw_email_outbox`, which the email setup above already gives. Confirm the grants (`SHOW GRANTS`) in each environment
  before the first approval there. Run the jobs (`JOBS_ENABLED` on) on at least one replica: `payment_retry` is the only thing that
  pays, so no payment is made while every replica has jobs off.
  **Treasury.** Create Rewards' master wallet in the WSO2 Wallet app, add the `client_master_wallet` row in
  transaction-service that maps the client id of Rewards' OAuth2 app (`OAUTH2_CLIENT_ID`) to it, and fund it. Set
  `REWARDS_TREASURY_WALLET_ADDRESS` to that wallet's address (the pin; the service refuses to start without it) and
  `REWARDS_TREASURY_LOW_BALANCE`. `GET /admin/treasury` (the payments page) must show `pinState` `ok` before the first
  approval: `mismatch` means the address is not the wallet transaction-service maps to Rewards' client, and the payments
  wait. (`GET /health/dependencies` says the same as `treasury`, but only on the container: the gateway does not
  publish it.)
  **Payout requires transaction-service with transfer references (wso2-coin #56) merged and deployed**: without it the
  transfer is refused (the older service rejects the unknown `reference` field with a 400, recorded as `rejected`: no coins
  move and nothing retries it by itself), so deploy this only after it. Payments approved before #56 is deployed each need a
  manual Retry by People Operations after it is.
- **Unknown `managerEmail`.** A Lead activity looks up the claimant's lead by `managerEmail`. No `managerEmail`, the
  claimant's own email, one HR does not know, or a lead whose HR status is not `Active` or `Marked leaver` (a lead
  who has left) refuses the claim with 409 `no_lead` (nothing is stored; the employee asks People Operations to
  add a lead and sends again). HR answers an unknown email with `employee: null` (see the HR entity
  fields above), so a stale `managerEmail` gives `no_lead`. An `errors[]` answer is a failure inside HR and gives
  503 `hr_unavailable`; it is never read as "no lead".
