# Swag Store backend — conventions

Go 1.27.4, Gin, slog, golang-jwt v5 + keyfunc v3, x/oauth2 client credentials, MySQL 8.4 with sqlc.
Style follows `cs-tools/apps/csm-portal/backend`, except the router (Gin, user decision B15) and the
store having its own database and in-process jobs. Spec: `wso2-coin/apps/swag-store/docs/backend-spec.md`.

## Layout and layering

`cmd/server` → `handler` → `checkout` / `repository` / `coins` / `hr` / `notifications` → `apierror`.
Handlers depend on small interfaces declared next to them, never on concrete clients. `catalog` and
`orders` are pure (no SQL, no HTTP). `reqctx` holds the user, correlation id and user assertion in the
request context so slog and the clients never import Gin.

## Rules that are easy to break

- **Auth.** Accounts come only from the company directory, so the token's `email` is authoritative. A token whose
  `email_verified` is false is refused (401, logged as `email not verified`); a token without the claim is
  accepted, because the gateway may leave it out, and the first one per process logs a WARN (`sync.Once`, no email
  or id). The claim's type never fails the parse (`emailVerified`).
- **Payee.** `checkout.payRequest` is the only code that builds a `coins.PayRequest`, and `toAddress` is
  always the treasury pin. Never add a payee field to a request type. A payment is confirmed only after the
  reply check (`Service.matches`).
- **References.** Every payment path uses `orders.PaymentReference(orderID)` (`swag:ord:<id>`), so retries
  are idempotent upstream.
- **Stock.** Change stock only through the conditional UPDATEs in `queries/catalog.sql`
  (`ReserveStock`, `CommitStock`, `ReleaseStock`, `AddStockOnHand`), each with a `swag_inventory_movements` row.
- **Admin writes** run in `inTx` together with an `audit(...)` row. Report runs, which read personal data, write
  theirs (`RecordReportRun`) before the read, and send nothing if it fails. Their rows (entity type
  `ReportEntityType`) hold the e-mail looked up, so `AuditEvents` lists them only for Fulfilment Ops. The orders CSV
  export writes its row (`RecordOrdersExport`, `orders_exported`) after the search, for the row count, and before the
  CSV, and sends nothing if it fails. Its detail holds the filters and counts, never a shopper's e-mail (the search
  query only as `searchQuery: true`), so both roles see it.
- **CORS** exposes only the headers in `corsExposeHeaders`. A response header the webapp must read (as
  `X-Report-Truncated`) goes there too, and in the gateway's CORS settings.
- **Emails** are queued with `enqueue` in the same transaction as the change, with a dedupe key. The outbox
  job sends them. No email shows a wallet balance or address.
- **The outbox is at-least-once.** `Outbox.Run` writes every outcome on a context of its own (`write`, with
  `markTimeout`, 5 s): the mark SENT, the retry, the failure and the hand-back, so a cancelled run still
  records a delivery or a failed try. A send that fails once the run's context is done, with no answer from the
  email service (`apierror.Status(err) == 0`, `cutOff`), was cut off, not refused: it is handed back with the rest,
  its try unchanged, never retried or failed. A send the service answered (4xx/5xx) keeps its retry or failure,
  even when the cancellation came at the same moment. One deferred hand-back on every exit after the claim (the
  lease running out, a cancellation, a store error) gives back every row the
  run did not try, on its own context, and its error is joined to the run's. A cancelled run lands at most two
  writes in a row (an outcome, then the hand-back), and `Runner.Stop` waits `StopGrace` (two mark
  timeouts plus 1 s, 11 s) after cancelling the runs, which with the 15 s drain (`shutdownDrain` in `main.go`)
  stays under the pod's 30 s (tests hold both, reading the constants). `main.go` closes the databases only after
  `Stop`: keep that order. A replica that dies before the mark sends the email again after the lease.
  The claim leases a batch for `OutboxLease` and counts a try per row; a run stops starting sends
  `OutboxLeaseMargin` before the lease ends and hands the rest back (`ReleaseEmails`: attempts - 1, due now), so
  a hung email-service cannot burn the six tries. The margin assumes a send ends inside it, so the email client's
  timeout is `min(UPSTREAM_TIMEOUT, 30s)` (`emailTimeout` in `cmd/server/main.go`): keep the cap under
  `OutboxLeaseMargin`. The claim returns the lease it set (`OutboxEmail.LeasedUntil`), and the hand-back
  (`ReleaseEmails`), the retry (`EmailRetry`, query `ScheduleEmailRetry`) and the failure (`EmailFailed`,
  `MarkEmailFailed`) name it: each changes a row only while it is PENDING and still holds that lease (the hand-back
  also needs an attempt to return), so a run whose lease ran out leaves a row another run has claimed since alone.
  The mark (`EmailSent`, `MarkEmailSent`) takes no lease and changes a PENDING or FAILED row, never a SENT one: a
  late delivery replaces a failure, because the email did go out. `MarkEmailRetry` is the claim's lease, not the
  retry of a send.
- **Errors.** Clients branch on `errorCode`. Messages are fixed `ErrMsg*` constants. Upstream bodies are
  logged, never returned (`mapUpstreamErrorGeneric`).
- **Logs.** Never log emails, names, balances, bodies or tokens. `userID` and `correlationID` are added
  by the slog handler.
- **SQL.** Every value is a parameter. Dynamic lists (`SearchProducts`, `SearchOrders`) build fixed
  fragments and pass values as `?`; sorts come from a whitelist.
- **Requests.** Decode with `readJSON` (1 MiB cap, unknown fields refused). Validate UUID params with
  `uuidParam`; order numbers with `orderNoParam`.
- **Another user's row** answers 404, never 403.
- **Pickup offices** come from HR: `hr_office_id` is the key, names aren't unique. `SelectHROffice` is the only
  way an admin adds one; a pick is idempotent (refreshes an office already picked, links a same-name office that
  has no HR id, and retries once when a concurrent pick wins the unique HR id). PATCH edits only what HR doesn't
  supply. The shopper's HR office comes from the cached `hr.Employee`, asked only when the last order doesn't
  settle the default.
- **Email columns** (`user_email`) use `utf8mb4_0900_bin`, never `utf8mb4_bin`: both compare byte for byte, but
  `utf8mb4_bin` is PAD SPACE in MySQL 8.4, so a trailing space would be the same address. The auth middleware
  already trims and lower-cases the email; MySQL must not fold anything further. Migration 0003 made the
  change; a new email column states its collation the same way.
- **Applied migrations are never edited** (Stage is live). A schema change is a new `NNNN_*.sql`, and the
  deploy runs `make migrate` before the new build, because the server refuses to start until the newest
  migration is applied.
- **A new migration also updates `resources/dbscripts/schema.sql`**, the script DevOps runs on a new database:
  write each changed table as the migration leaves it (no `DROP`, no `ALTER`: the script is the final schema, all
  `CREATE TABLE IF NOT EXISTS`), put the migration's name in the guard near the top, and add its
  `INSERT IGNORE INTO swag_applied_migrations` row. `TestSchemaScriptRecordsEveryMigration` checks only the names.
  The table check, `TestSchemaScriptMatchesTheMigrations`, is an integration test and no CI job runs it: run
  `make test-integration` against a MySQL before pushing.

## How to add an endpoint

1. Add the handler method (and its interface methods) in `internal/handler/<resource>.go`.
2. Add a row to `routeTable` in `cmd/server/routes.go` with the narrowest `Perm*` and a rate limit if it writes.
   Use the same Gin param name as neighbouring paths (Gin panics on `:id` vs `:slug` in one segment).
3. Add the row to `expectedPerms` in `cmd/server/routes_test.go` (backend-spec §6).
4. Document the operation in `openapi.yaml` with a `403` response.
5. If it writes, add the audit row and, where needed, the outbox row in the repository transaction.

## Gotchas

- sqlc with MySQL ignores `emit_pointers_for_null_types`; nullable columns are `sql.Null*`. Enum constants
  keep the `Swag…` prefix (`store.SwagOrdersStatusCONFIRMED`); compare with `string(x)` when simpler.
- `CURSOR` is a MySQL reserved word: the job cursor column is `job_cursor`.
- `swag_stock_alerts.pending_variant_id` is a generated column; the unique key on it allows one pending
  alert per user and variant.
- Upstream clients (`coins`, `hr`, `notifications`) are built with `httpsec.NewBearerClient`, never with x/oauth2's
  `Config.Client`: oauth2's token source holds `context.Background()`, so a stalled token endpoint outlasts a
  cancelled call (a shutdown) until the token call's own timeout. `NewBearerClient` keeps the token while valid and
  fetches a new one once for all the calls that need it, in its own goroutine under the token timeout, not on any one
  call's context (a caller's cancel or short deadline, such as a health probe, must not throw it away); each call
  waits for it only inside its own context and the client's timeout. It refuses redirects on the token call and the
  service call, so none carries the client credentials, the bearer or the user assertion to another origin (a 3xx
  takes the non-2xx path). A refused token fetch is returned as `token endpoint returned <status> (<code>)`, with no
  response body or error_description: the store logs upstream errors as they are. A 401 from the upstream drops the
  kept token, only while it is still the one that call carried, so the next call fetches a new one; the refused call
  is not sent again (its body may not be replayable).
- Integration tests skip unless `SWAG_TEST_DATABASE_URL` is set. Run them before every PR that touches
  `repository`, `checkout` or `migrations`.
- After changing `migrations/` or `queries/`, run `make generate` and commit `internal/store`.
- A migration that runs DDL as a prepared string (to replay safely) repeats that DDL in `sqlc/NNNN_*.sql`, which
  only sqlc reads. Never hide DDL from MySQL in a `/*!NNNNN … */` comment: newer servers run it. sqlc reads
  `sqlc/` only after all of `migrations/`, so from 0004 on its schema is out of order: later DDL that touches the
  `swag_pickup_offices` columns 0004 changes (`hr_office_id` and its unique key, `collection_point`) must also go in
  `sqlc/`, numbered after 0004 (see `sqlc.yaml`). `sqlc/0004` hides `hr_locations_json`, which MySQL keeps until a
  later migration drops it: no query may name it, and that file says what the drop needs there.
