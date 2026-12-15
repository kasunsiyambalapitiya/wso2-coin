# Swag Store backend

Go service for the WSO2 Swag Store: catalog, cart, coin checkout, office pickup, stock alerts and
admin. One WSO2 is its only client. It runs on Choreo, owns the MySQL database `hris_swag_store`
and runs its background jobs in-process.

Spec: `wso2-coin/apps/swag-store/docs/backend-spec.md`. Conventions: [CLAUDE.md](CLAUDE.md).
Pre-PR checklist: [review.md](review.md).

## Architecture

```
One WSO2 ──► Choreo gateway ──x-jwt-assertion──► Gin router
                                                   │  SecurityHeaders → CORS → CorrelationID → Auth → Logger → Recovery
                                                   │  route(method, path, Perm*, [rate limit], handler)
                                                   ▼
                       handler ──► checkout ──► coins (transaction-service: wallets, payments, ledger)
                          │           │
                          │           └──► repository ──► MySQL (sqlc in internal/store)
                          └──► hr (HR Entity GraphQL: employee status and office, 1 h cache; office list)
jobs (GET_LOCK per job): outbox → notifications (email-service), payment reconciler, treasury check
and reconcile, pickup reminders, uncollected flag, stats, low-stock digest, photo cleanup
```

| Package | Role |
|---|---|
| `cmd/server` | Composition root: config, DB, clients, handlers, route table, jobs, shutdown |
| `cmd/migrate` | `make migrate`: applies `migrations/*.sql` and records them |
| `cmd/seed` | The 7 launch rewards and the pickup office, with no HR office id (idempotent) |
| `cmd/fakes` | Local fakes of transaction-service, HR entity, email-service and a token endpoint |
| `internal/middleware` | Gin middleware chain and per-user rate limits |
| `internal/handler` | One file per resource, the access guard, request/response helpers |
| `internal/checkout` | Quote, place order, retry, payment reconciliation, treasury guard |
| `internal/repository` | Transactions over sqlc; stock via conditional UPDATEs; admin audit rows |
| `internal/catalog`, `internal/orders` | Pure rules: availability, line checks, state machine |
| `internal/coins`, `internal/hr`, `internal/notifications` | Upstream clients |
| `internal/jobs` | Runner and jobs |

### Payments and the treasury

transaction-service accepts any payee, so the store guarantees it (spec §8.7):

- `checkout.payRequest` is the only code that builds a payment; `toAddress` is always
  `STORE_TREASURY_WALLET_ADDRESS`. No request type has a payee field and the decoder refuses unknown fields.
- The pin is checked against `GET /wallets/master/balance` before the first payment and every 10 minutes.
  A mismatch or a failed check pauses payments (`503 payments_paused`, `canPlace: false`,
  `/health/dependencies` → `treasury`).
- An order confirms only when the reply's `toAddress`, `amount` and `reference` match. Otherwise it fails
  with `attention_reason = payment_mismatch`.

### Email outbox

Emails are queued in `swag_notification_outbox` in the same transaction as the change that causes them. The
`outbox` job (every 15 s, under its job lock) claims up to 20 due rows, leases them for 5 minutes, and sends
them one at a time.

- **At-least-once.** A row is marked `SENT` after its send. A replica that dies between the send and the
  mark, or whose mark fails, leaves the row leased, and it goes out again once the lease is over. Rarely, an
  email arrives twice; one is never lost without a trace (a `FAILED` row keeps its reason).
- **Shutdown.** On SIGTERM the jobs stop starting runs and the runs in progress finish. If they outlast the
  15 s shutdown deadline, they are cancelled and the process waits up to 11 s more, so both writes a
  cancelled run can still make land before the database is closed: the outcome of a send (the mark of a
  delivered email, or the retry or failure of one that failed) and, right after it, the hand-back of the rows
  it did not try (each on its own context, 5 s limit). That is 26 s in all, inside the 30 s a pod is given.
- **Retries.** The claim counts a try for every row it leases. A failed send is retried after 1 min, 5 min,
  30 min, 2 h and 12 h; the sixth failure is final. No send starts in the last minute of the lease: the rows
  the run did not reach are handed back at once with the try the lease counted, so a slow or hung
  email-service cannot spend the tries of emails that were never sent. A send that the shutdown cut off before
  the email-service answered is not a try either: it is handed back with the rows after it, and no retry is
  written for it. A send the email-service answered with an error keeps its retry or failure, even when the
  shutdown came at the same moment. A store error ends the run the same way: the rows it had not tried are
  handed back, with their tries as they were, and the error is still the run's. A send takes at
  most 30 s: the email client's timeout is `UPSTREAM_TIMEOUT` but never more than 30 s, which keeps it inside
  that last minute whatever `UPSTREAM_TIMEOUT` says.
- **Late outcomes.** A run can outlive its lease (a replica that stalls), so its writes may reach a row another
  run has claimed since. The retry, the failure and the hand-back change a `PENDING` row only while it still
  holds the lease the run took (the claim returns it): a run that comes back late leaves such a row as it is,
  with the other run's lease, try and outcome. The mark of a delivered email takes no lease: it changes a
  `PENDING` or a `FAILED` row, so a late send that went through replaces a failure (the email did arrive), but a
  `SENT` row is never moved.

## Developer guide

Requires Go 1.27.5 (the toolchain downloads it) and MySQL 8.4.

```bash
cp .env.example .env
docker run -d --name swag-mysql -e MYSQL_ROOT_PASSWORD=pw -e MYSQL_DATABASE=hris_swag_store \
  -e MYSQL_USER=swag -e MYSQL_PASSWORD=change-me -p 3306:3306 mysql:8.4   # the user and password .env.example uses
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_swag_store' make migrate
DATABASE_URL='root:pw@tcp(127.0.0.1:3306)/hris_swag_store' make seed
make fakes            # in another terminal: fakes on 127.0.0.1:8081
go run ./cmd/server   # or: make build && ./server
curl -H "x-jwt-assertion: $JWT" http://localhost:8080/users/me
```

The token needs `email`, `userid` (or, without it, `sub`) and (for admin) `groups` claims. With
`AUTH_TOKEN_VALIDATOR_ENABLED=false` any JWT shape is decoded without a signature check; startup refuses
that unless every upstream is loopback.

### Migrations

`migrations/NNNN_*.sql` are applied in order by `make migrate` and recorded in `swag_applied_migrations`.
An applied file is never edited (Stage's schema is live); a change is a new numbered file. At startup the
server checks that the newest file is recorded and refuses to start otherwise (`database schema is behind;
run make migrate`). **Run `make migrate` on each environment before deploying a build that adds a migration.**

`0003_email_columns_no_pad.sql` moves the three `user_email` columns (cart lines, orders, stock alerts) from
`utf8mb4_bin` to `utf8mb4_0900_bin`. Both compare byte for byte, but `utf8mb4_bin` is PAD SPACE in MySQL 8.4
(`'a@x.com' = 'a@x.com '`) and `utf8mb4_0900_bin` is NO PAD. MySQL copies each of the three tables for this
change, so writes to them wait while it runs; they are small. Existing rows cannot collide on a unique key
because values only become more distinct. So run `make migrate` first when deploying this change.

`0004_pickup_offices_from_hr.sql` adds `hr_office_id` to the pickup offices and stops using `hr_locations_json`,
but leaves that column in place with an empty list as its default: the build that is running when `make migrate`
runs still reads and writes it, and so does a rollback to that build. This build never names it. A later migration
drops it once this build runs everywhere. It also drops the unique key on the office name: HR's id is the key now,
and two HR offices may share a name. Offices added by hand before it keep a NULL `hr_office_id` until Fulfilment
Ops pick the HR office of the same name, which links them (see API surface).

### Database scripts for DevOps

`resources/dbscripts/schema.sql` builds a **new, empty** Swag Store database with the `mysql` client, without Go or
`make`. It holds every table as the migrations leave them (0001 to the newest) and records each migration in
`swag_applied_migrations`, so the service starts on it and a later `make migrate` finds nothing to do. Run it once,
as the schema owner (a user that may create tables and temporary tables), in one session and without `--force`,
before the first deploy:

```sh
mysql -u <schema owner> -p <database> < resources/dbscripts/schema.sql
```

Then `SELECT filename FROM swag_applied_migrations ORDER BY filename;` must list every file of `migrations/`.

Every table is `CREATE TABLE IF NOT EXISTS` and every tracking row is `INSERT IGNORE`, so a second run changes
nothing. Unlike replaying the migrations by hand, it never runs 0002's `DROP TABLE swag_product_images`. Don't run
the migration files one by one without recording them: `make migrate` re-runs any file that
`swag_applied_migrations` doesn't list, and 0002 would then drop every product photo row. The launch catalog and
the pickup offices are not in the script; they come from `make seed`.

A database that already exists (Stage, made by `make migrate`) keeps using `make migrate`. The script refuses one: a
guard at its top stops it, before it creates any other table or records anything, when the database has a `swag_`
table but doesn't record the script's newest migration. The error reads
`Check constraint 'schema_sql_needs_a_new_database' is violated`. Without the guard, `CREATE TABLE IF NOT EXISTS`
would leave the old tables as they are while the script marked the migrations applied. If a run of the script stops
with an error on a new database, drop the `swag_` tables it created, fix the cause, and run it again.

Every PR that adds a migration also updates `schema.sql`. Each table the migration changes gets its final form in the
script's `CREATE TABLE` (a migration that adds a column or key, changes a default or drops an index means editing that
statement, not only adding a row), the guard names the new migration, and its `INSERT IGNORE` row goes at the end.
`TestSchemaScriptRecordsEveryMigration`, a unit test, checks only the rows and the guard's name.
`TestSchemaScriptMatchesTheMigrations` compares every table's `SHOW CREATE TABLE` with a database the migrations
built, but it is an integration test: it runs only with `make test-integration` against a MySQL server, and no CI job
runs it (without `SWAG_TEST_DATABASE_URL`, `go test` skips it). Run it by hand whenever `schema.sql` or `migrations/`
changes.

### Product photos

Photos go to a private Blob container; the API returns each one with a signed, read-only URL for that blob
that lasts at least 24 hours. To try uploads locally, run Azurite, Microsoft's Blob emulator, and point the
store at it with its published development key (the commented block in `.env.example`):

```bash
docker run -d --name swag-azurite -p 127.0.0.1:10000:10000 \
  mcr.microsoft.com/azure-storage/azurite azurite-blob --blobHost 0.0.0.0 --skipApiVersionCheck
export ASSETS_ACCOUNT_URL=http://127.0.0.1:10000/devstoreaccount1 ASSETS_ACCOUNT_KEY=<Azurite's key>
make seed             # also creates the photo container
curl -H "x-jwt-assertion: $JWT" -F view=front -F file=@photo.jpg \
  http://localhost:8080/admin/products/$PRODUCT_ID/images
```

In Azure, ops create the container and give the backend identity **Storage Blob Data Contributor** on the
container and **Storage Blob Delegator** on the account; no key or SAS is configured.

Every upload is a new blob, so a photo that a save replaces or removes, or that is never saved, stays in the
container. The nightly `photo-cleanup` job (04:00 UTC, only when photos are set up) deletes photos under
`products/` that no product uses and that are more than 7 days old. The 7 days cover an editor left open
without saving. Contributor already allows the deletes.

### Postman

`postman/collections/Swag Store API` is a Postman v3 collection that covers every route (53 requests).
Use it with the `Swag Store local` environment in `postman/environments`. With `mintLocalToken=true` and
an empty `jwtAssertion`, the collection builds an unsigned token from `userEmail`, `userId` and
`userGroups`, so it works only against a store started with `AUTH_TOKEN_VALIDATOR_ENABLED=false`. It mints
that token only when `baseUrl` is `localhost`, `127.0.0.1` or `[::1]`: any other `baseUrl` stops the request before
it is sent, so a forged token never reaches Stage or Choreo.
The folders are in end-to-end order: the Catalog Manager creates, publishes and stocks a product, the
shopper buys it, and Fulfilment Ops hands it over. Responses fill the ids the next requests need, so a
full run passes on a freshly seeded database (with the fakes) and can be repeated.

```bash
postman collection run "postman/collections/Swag Store API" -e "postman/environments/Swag Store local.environment.yaml"
postman collection lint "postman/collections/Swag Store API"
```

When a route changes, update `openapi.yaml` and the matching request file.
`.postman/` is git-ignored: linking the folder to a Postman workspace writes your own workspace id there.

| Command | What it does |
|---|---|
| `make test` | `go vet` + unit tests with `-race`. No services needed |
| `make test-integration` | Integration tests on real MySQL (`SWAG_TEST_DATABASE_URL`, a user that may create databases) |
| `make generate` | `sqlc generate` (output in `internal/store` is committed) |
| `make lint` | `go vet`, `gosec`, `govulncheck` |

## Configuration reference

| Var | Required | Default | Description |
|---|---|---|---|
| `PORT` | No | `8080` | Listen port |
| `REST_READ_TIMEOUT` · `REST_WRITE_TIMEOUT` | No | `60s` | Server timeouts |
| `UPSTREAM_TIMEOUT` | No | `25s` | Every upstream call; `POST /payments` also has a 10 s limit; an email send is cut off at 30 s at most |
| `CORS_ALLOWED_ORIGINS` | No | none | Comma list; local only (the gateway does CORS) |
| `JOBS_ENABLED` | No | `true` | `false` turns the jobs off on this replica |
| `AUTH_JWKS_ENDPOINT` · `AUTH_ISSUER` · `AUTH_AUDIENCE` | Yes | — | Token checks. Audience is a comma list |
| `AUTH_TOKEN_VALIDATOR_ENABLED` | No | `true` | `false` = decode only; loopback upstreams only |
| `AUTH_ALLOWED_EMAIL_DOMAINS` | No | `wso2.com` | Other domains get 403 `not_wso2` |
| `AUTH_CATALOG_MANAGER_GROUPS` · `AUTH_FULFILMENT_OPS_GROUPS` | No (warns) | none | Token `groups` that grant each role |
| `DATABASE_URL` or `DB_HOST` · `DB_PORT` · `DB_USER` · `DB_PASSWORD` · `DB_NAME` | Yes | port `3306` | MySQL. **(confirm)** the names Choreo injects for a database connection |
| `DB_TLS` · `DB_CA_CERT` | No | `true` · none | TLS to MySQL; PEM for a private CA (`\n` allowed) |
| `DB_MAX_OPEN_CONNS` | No | `10` | Pool size; idle = half. Job locks use a second pool of one connection per job (8) |
| `OAUTH2_CLIENT_ID` · `OAUTH2_CLIENT_SECRET` · `OAUTH2_TOKEN_URL` | Yes | — | Shared client-credentials app (secret in a Choreo secret) |
| `TRANSACTION_SERVICE_BASE_URL` · `_SCOPES` | URL yes | — | wso2-coin transaction-service |
| `HR_ENTITY_BASE_URL` · `_SCOPES` | URL yes | — | HR Entity GraphQL endpoint |
| `HR_ENTITY_TOKEN_URL` · `_CLIENT_ID` · `_CLIENT_SECRET` | No | shared app | HR's own app, if it needs one |
| `EMAIL_BASE_URL` · `EMAIL_SCOPES` | No | none | email-service; unset = emails wait in the outbox |
| `EMAIL_FROM_ADDRESS` | With `EMAIL_BASE_URL` | — | Fixed From address |
| `EMAIL_DEBUG_RECIPIENTS` | Outside production | unset = live | Debug mode (see below): every email goes only here as "[Test copy]". Comma list of addresses; set but blank, or with an entry that is not an address, stops startup. Set in every non-production environment |
| `STORE_TREASURY_WALLET_ADDRESS` | Yes | — | The only payee a payment can name |
| `STORE_CONTACT_EMAIL` · `STORE_WEB_URL` | Yes | — | Reply-To and "Something wrong?" · base URL for email links |
| `HR_CACHE_TTL` | No | `1h` | HR answer cache |
| `LOW_STOCK_THRESHOLD` · `PICKUP_REMINDER_DAYS` · `UNCOLLECTED_FLAG_DAYS` | No | `5` · `7` · `30` | Store rules |
| `STORE_TIMEZONE` | No | `Asia/Colombo` | Digest schedule and dates in emails |
| `ASSETS_ACCOUNT_URL` | No | none | `https://<account>.blob.core.windows.net`. Unset = photos off: uploads 503, photo URLs null. No path or query (a path only for the loopback emulator) |
| `ASSETS_CONTAINER` | No | `swag-store-assets` | The private photo container. The backend identity's role is scoped to it |
| `ASSETS_MAX_UPLOAD_BYTES` | No | `5242880` | The largest photo accepted |
| `AZURE_TENANT_ID` · `AZURE_CLIENT_ID` · `AZURE_CLIENT_SECRET` | No | managed identity | An app registration (secret in a Choreo secret). Without a secret the managed identity is used; `AZURE_CLIENT_ID` alone picks a user-assigned one |
| `ASSETS_ACCOUNT_KEY` | No | none | Local emulator only; refused with any non-loopback account URL |

Every base URL must be `https` (loopback `http` is allowed). Malformed values stop startup and are named.

**Debug mode.** `EMAIL_DEBUG_RECIPIENTS` sends every email only to the addresses it lists: the subject gets
"[Test copy] " in front, Cc and Bcc are dropped, the Reply-To is replaced by the same addresses (a reply to a test
copy never reaches the real store contact), the "Something wrong? Contact" line of the body names the same addresses
instead of `STORE_CONTACT_EMAIL`, and a notice at the top of the body names the people it was meant for, the
Reply-To it had and the contact it had (as text, not a link: a zero-width space after each `@` keeps mail clients
from linking the address). Production emails are not changed. Set it in every environment but production, so real
orders can be tried without writing to real people.

Unset means production: emails go to their real recipients, and when `EMAIL_BASE_URL` is set the start logs a WARN
saying so. Set means present in the environment, even empty (an `EMAIL_DEBUG_RECIPIENTS=` line in `.env` sets it):
then it must list at least one address and nothing else. A value that is empty or only spaces and commas (`" , "`),
or an entry that is not an address (`name@domain`), stops startup with an error that names the variable, so a slip
in a test environment's config can never turn debug mode off.

## Authentication

Accounts come only from the company directory (there is no self sign-up), so the `email` in the gateway's
`x-jwt-assertion` is authoritative. A token whose `email_verified` claim is false (JSON `false`, or the string
`"false"` in any case) is refused with 401, and the log says only `email not verified`. A token without the claim
is accepted, because the gateway may leave it out, and the first one after each process start logs a WARN (once, with
no email, user id or token). Any other value (`null`, `true`, a number, an object) counts as not false. The same
401 message is used for every refusal, and no log line holds an email.

## API surface

`openapi.yaml` documents every route; `TestEveryRegisteredRouteIsInOpenAPI` keeps it complete and
`TestRoutePermissionMatrix` checks every route against every role.

- **Shopper** (`PermAuthenticated`): `/users/me`, `/wallets`, `/categories`, `/products`, `/products/{slug}`,
  `/cart`, `/cart/summary`, `/cart/lines`, `/pickup-offices`, `/quotes`, `/orders`, `/orders/{orderNo}`,
  `/orders/{orderNo}/payments`, `/stock-alerts`.
- **Admin, either role**: `/admin/dashboard`, `/admin/audit-events`. Both are filtered by role: the dashboard
  holds only the counts for the caller's roles, and the audit log lists report runs (entity type `report`) only for
  Fulfilment Ops, since a user-purchases run holds the e-mail looked up. For a Catalog Manager they are left out
  of the page and the total.
- **Catalog Manager**: `/admin/products…`, `/admin/variants/{id}/stock-movements`, `/admin/categories…`,
  `/admin/demand`.
- **Fulfilment Ops**: `/admin/orders/search` (JSON or CSV), `/admin/orders/{orderNo}` (+ `/notes`),
  `/admin/pickup-offices…`, `/admin/hr-offices`, and the CSV reports over paid orders (`/admin/reports/…`). Pickup
  offices are picked from the HR Entity's office list (`companies { offices }`). A pick always answers 200 with the
  office, open: the first adds it, a later one refreshes its name, address and country from HR, and when no office has
  the HR id yet, an office added by hand (no HR id) with the same name in any case is linked instead of a new one
  being added (audit `office_linked`). Edited here is only what HR doesn't supply: collection point (default
  Reception), hours, lead time (0 to 60 days), sort, and open/closed. `cmd/seed` adds its Colombo office without an HR
  id (it can't know HR's ids); picking Colombo Office links it. The shopper's default office is the last order's while
  it is open, else the office picked from their HR office (from the cached employee record, so HR is asked only then).
  A CSV export of `/admin/orders/search` (up to 5,000 orders, with each shopper's e-mail and name) writes a
  `swag_admin_actions` row after the search and before the CSV is sent: action `orders_exported`, entity type
  `orders`, entity id `csv`. The detail holds the filters used (`status`, `pickupOfficeId`, `from` and `to` in UTC,
  and `searchQuery: true` when a search query was given, never its text, which may be an e-mail), `rows` (orders in
  the CSV) and `total` (orders that matched). If that row can't be written, the answer is 500 and no CSV is sent. The
  row holds no shopper's e-mail, so `/admin/audit-events` shows it to both admin roles.
  The reports: `/admin/reports/product-sales` and `/admin/reports/top-spenders` (a time window),
  `/admin/reports/user-purchases` (one person, by e-mail). Failed orders stay out of them, including
  `payment_mismatch` ones whose coins may have moved, until they are resolved.
  - Each run writes a `swag_admin_actions` row before the report is read (action `report_product_sales`,
    `report_user_purchases` or `report_top_spenders`, entity type `report`; the detail holds the window, the limit
    and, for user purchases, the e-mail in lower case). If that row can't be written, the answer is 500 and no
    report is sent. `/admin/audit-events` shows these rows to Fulfilment Ops only.
  - A window is at most 366 days, counted after a date-only `to` takes in its day (400 `The window can be at most
    366 days.`).
  - Product sales columns: `product,slug,unitsSold,orders,coins`. The slug tells apart products of the same name.
  - User purchases stop at 5,000 lines on an order boundary: an order that doesn't fit is left out whole. When
    anything was left out, the response has `X-Report-Truncated: true`; the header is absent otherwise. The store's
    CORS exposes it (`Access-Control-Expose-Headers`), and so must the gateway's CORS settings, or the webapp can't
    read it.
  - Top spenders are named by the latest non-blank name on their orders.
- `GET /health` and `GET /health/dependencies` skip auth.

## Open items (confirm with the platform teams)

- The Choreo assertion for One WSO2 carries `email`, `userid` and `groups`. Without `userid`, the store uses `sub`; confirm it is the Asgardeo user id there too.
- The transaction-service gateway passes `X-User-Assertion`, and its `USER_JWT_*` config accepts the store's assertion.
- The shared app's client id is mapped to the treasury wallet in `client_master_wallet`.
- Choreo builds the backend with the Go buildpack and the build variable `GOOGLE_BUILDABLE=./cmd/server` (without it the buildpack builds `.`, which has no Go files).
- email-service answers `GET /health` (used by `/health/dependencies`).
- Launch catalog sizes, restock policies and the office list in `cmd/seed` (design Q11).
- Choreo components can use a managed identity for Blob (else an app registration), and can reach
  `login.microsoftonline.com` and `*.blob.core.windows.net`.
