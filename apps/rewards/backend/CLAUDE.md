# Rewards backend — conventions

Go 1.27.4, Gin, slog, golang-jwt v5 + keyfunc v3, MySQL 8.4 with sqlc. The infrastructure packages
(`middleware`, `reqctx`, `apierror`, `httpsec`, `migrate`, `testdb`, `dbconn`) are copies of the Swag Store
backend's (`apps/swag-store/backend`); they live in another module's `internal/`, so they are copied,
not imported. Fix a bug in both places. The `coins` and `hr` clients are trimmed copies too (Rewards uses
`Wallets` and the employee queries only); a fix to their shared code (token, GraphQL, cache) goes in both. The
organizer search's `hr.Directory` is ported from the wallet backend's `internal/people`.
Rewards-only so far, to carry over when the copies are next synced: `apierror.LogSafe`, `httpsec.RefuseRedirects`
(both upstream clients refuse redirects, on the token client too), the `hr.Cache` shared fetch that outlives its
first caller, and the health probe deadline that holds when a probe ignores its context.

## Layout and layering

`cmd/server` → `handler` → domain packages and `repository` → `apierror`. Handlers depend on small
interfaces declared next to them, never on concrete clients. `reqctx` holds the user, correlation id and
user assertion in the request context so slog and the clients never import Gin.

## Rules that are easy to break

- **Auth.** Accounts come only from the company directory, so the token's `email` is authoritative. A token whose
  `email_verified` is false is refused (401, logged as `email not verified`); a token without the claim is
  accepted, because the gateway may leave it out. The claim's type never fails the parse (`emailVerified`).
  Rewards-only: the Swag Store's copy of the middleware has no such check.
- **Permissions.** Every route names one `handler.Perm*`; an unknown permission is refused. `PermAuthenticated`
  is any valid token from an allowed email domain. `PermPeopleOps` and `PermManageCatalog` need a token group of
  `AUTH_PEOPLE_OPS_GROUPS` or `AUTH_CATALOG_MANAGER_GROUPS`. Groups come only from the token's `groups` claim,
  matched exactly, read again on every request and never cached; `/users/me` roles are a convenience, not a gate.
  A House organizer (`REWARDS_HOUSE_APPROVER_GROUPS`, `houseId:group`) and a named approver (the lead, or the
  organizer the employee picked) are not route permissions: their reach is per claim. A route that reads or
  decides someone else's claim is `PermAuthenticated` and applies a record rule inside: the claim detail asks
  `approvals.MayView` and the rejection `approvals.MayDecide`. A claim the caller may not reach is the same 404
  as an unknown one; their own claim is 403 `own_claim`. The three lists filter in SQL instead (the waiting list
  is `PermPeopleOps`).
- **Approver rules.** They live in `internal/approvals` (`RoutedTo`, `MayDecide`, `MayView`, `CheckReason`), built
  from a `Viewer` that `AccessGuard.Viewer` makes from the token on each request. The routed queue's SQL
  (`queries/approvals.sql`) mirrors `RoutedTo`; `TestQueueMatchesRoutingRule` keeps the two in step, so change
  both together. The repository always adds `-1` (`noHouse`) to the list of Houses that have a group, because
  `NOT IN` an empty list is `NOT IN (NULL)`, which is never true, and People Operations would lose the Houses
  with no group; no House has that id.
- **No-store.** `handler.NoStore()` heads the chain of every `/approvals/` and `/admin/` route (`mount`), so the
  guard's refusals and the limiter's 429 carry `Cache-Control: no-store` as the answer does; the handler sets no
  header of its own (`TestPrivateRoutesAreNotCached`). The auth middleware's 401 and Gin's 404 and 405 run before
  the chain and carry none.
- **Another user's row** answers 404, never 403.
- **Errors.** Clients branch on `errorCode`. Messages are fixed `ErrMsg*` constants. Upstream bodies are
  never logged, never returned (`apierror.LogSafe`).
- **Logs.** Never log emails, names, notes, links, file names, tokens or balances. `userID` and
  `correlationID` are added by the slog handler. An upstream or database failure is logged as
  `apierror.LogSafe(err)` (the status, never the body, which can echo an address; a MySQL error's number,
  never its message, as a duplicate entry quotes the key), not as `err`. `writeInternal` does this.
  `LogSafe` exists only in this copy of `apierror`; the Swag Store logs bodies. The job runner is a copy of the
  Swag Store's too, with its two `err` log fields changed to `LogSafe`.
- **Evidence uploads.** Read the whole multipart body before any refusal (a reply sent mid-upload can reach the
  browser as a reset). The file type comes from its bytes (`evidence.SniffType`), never from the part's type or
  name. A file name is text only: never in a blob path, a log line or a URL. Read URLs are signed per request,
  15 minutes, `sp=r`, `sr=b`, `rscd=attachment`, and only by `GET /claims/{claimNo}` and the withdrawal response
  (deliberate: it returns the whole claim); `POST /claims` and lists answer `url: null`. The upload's `Put` runs on `context.WithoutCancel`, so a browser that disconnects cannot leave a
  stored blob with no row (the client's own timeout still bounds it); a blob that cannot be removed after a failed
  row insert is logged by upload id (`removeBlob`), never by path or name, and the cleanup sweep takes it later.
- **No approver email** in any response. The claimant's email (`employee.email`) is returned on the approver
  routes only; an employee's own claim reads carry none.
- **SQL.** Every value is a parameter. Tables are prefixed `rw_`.
- **Claims.** A claim is written only by `repository.InsertClaim`, one transaction in the order of backend-spec
  §8.1 step 8, and leaves WAITING only through the transactions of its state changes (`WithdrawClaim`, §8.2, and
  `RejectClaim`: a conditional `UPDATE … status = 'WAITING' AND version = ?`, with the quota slot and the name key
  given back by the one `releaseHolds`). A yearly limit changes only through the conditional
  `UPDATE … used < max` (never a count) and the guarded `used > 0` release. A decision goes through `decide`
  (one conditional UPDATE setting status, reason, decider and `decided_at`, then the event) and a rejection then
  through `releaseHolds`; never write a decision any other way. `counts_toward_limit` records whether
  the claim took a slot, so a withdrawal gives one back by the claim, not by the live catalog. Duplicate keys are
  told apart by index name (`duplicateKey`), never by the statement alone. Store emails trimmed and lower-cased:
  the columns are `utf8mb4_0900_bin` (NO PAD), so a trailing space or a capital never matches.
- **SUBMITTED event.** Only `InsertClaim` writes a SUBMITTED event, one per claim; the claim reads join on it for
  the claimant's name (`TestEveryClaimHasOneSubmittedEvent` guards it).
- **Jobs.** The one job, `evidence_cleanup` (hourly, `internal/jobs`; its first run is 2 minutes after the start,
  `Job.FirstAfter`, because Stage redeploys more often than hourly), runs through the runner: a MySQL `GET_LOCK`
  per job on its own small pool, one replica at a time. User locks are server-wide, so the lock name carries the
  database (`rewards:<16 hex of SHA2(DATABASE())>:job:<name>`, 64 characters at most, so a job name has 35); the
  migrate lock `rewards_migrate` stays server-wide. It deletes only what is older than `EVIDENCE_ORPHAN_TTL`
  plus the 1 h margin (`jobs.CleanupMargin`), because a send refuses uploads older than the TTL and so cannot
  attach them. The row goes before its blob, and only `WHERE claim_id IS NULL`; a blob error leaves a blob with
  no row for the sweep. The sweep lists only this database's `claims/{installId}/` and touches only blobs of an
  upload's name that have no row. Both steps stop at 500 a run. Its log carries counts only (`evidence_cleanup`).
  `cmd/server/jobs.go` builds the job only when evidence storage is set up; `JOBS_ENABLED=false` turns it off. A
  new job goes in `backgroundJobs` and logs failures through `apierror.LogSafe`, as the runner does.
  `DeleteUpload` answers `ErrUploadAttached` for a row a claim took after the job chose it: the job keeps the
  blob, logs a warning (`rowsAttached`), goes on and ends the run failed, so a TTL mismatch between replicas is
  seen; never ignore it. Keep blob soft-delete on (README, "Evidence storage").
- **Install id.** `rw_install` holds one row, made by `0001` with `UUID()`; `cmd/server` reads it at startup
  (`loadInstallID`) and refuses to start without a lower-case UUID. Every blob path is
  `evidence.BlobPath(installID, …)` = `claims/{installId}/{yyyy}/{mm}/{uploadId}.{ext}`; `evidence.ValidPath`
  accepts any install id (read URLs sign stored paths), and the sweep also checks its own `evidence.Prefix`.
- **Requests.** Decode with `readJSON` (1 MiB cap, unknown fields refused). Validate UUID params with
  `uuidParam`.
- **Config.** One flat, single-line env var per setting, read in `cmd/server/config.go`, which names every
  bad variable at once. Nothing at startup calls an upstream.

## How to add an endpoint

1. Add the handler method (and its interface methods) in `internal/handler/<resource>.go`.
2. Add a row to `routeTable` in `cmd/server/routes.go` with its `Perm*` and a rate limit if the spec gives one.
   Use the same Gin param name as neighbouring paths (Gin panics on `:id` vs `:slug` in one segment).
3. Add the row to `expectedPerms` in `cmd/server/routes_test.go`, and to `expectedLimits` if the route has a
   rate limit (`TestRouteRateLimitsMatchSpec` fails on a limit that is not written there).
4. Document the operation in `openapi.yaml` with a `403` response.
5. Add the request, with its `pm.test` assertions, to `postman/collections/Rewards API` (one `*.request.yaml` per
   request, folders in end-to-end order). Run it from this directory against a local stack (fakes, Azurite,
   `AUTH_TOKEN_VALIDATOR_ENABLED=false`): `postman collection run "postman/collections/Rewards API" -e "postman/environments/Rewards local.environment.yaml"`
   (README, "Postman"). Sending and withdrawing share 10 a minute, so wait a minute between runs.

## Gotchas

- Integration tests skip unless `REWARDS_TEST_DATABASE_URL` is set. Run them before every PR that touches
  `migrations` or `repository`.
- A migration file must be safe to replay: MySQL commits each DDL statement on its own, so a run stopped
  halfway is replayed in full. Use `CREATE TABLE IF NOT EXISTS`; MySQL 8.4 has no `ADD COLUMN IF NOT EXISTS`, so
  an `ALTER` that is not safe to repeat looks the column up in `information_schema` and runs through `PREPARE`
  (it needs no `DELIMITER`):
  `SET @n = (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'rw_x' AND column_name = 'y');`
  `SET @ddl = IF(@n = 0, 'ALTER TABLE rw_x ADD COLUMN y INT NULL', 'DO 0');`
  `PREPARE s FROM @ddl; EXECUTE s; DEALLOCATE PREPARE s;`
- After changing `migrations/` or `queries/`, run `make generate` and commit `internal/store`.
- DevOps source `resources/*.sql`; they do not run `make migrate` or `make seed`. After a new migration or a change
  to the starting catalog (`internal/catalogseed`), run `make sql` and commit `resources/` in the same PR:
  `TestCommittedScriptsMatchTheGenerator` fails while they differ. Never edit those files by hand. The generator
  reads a migration as the mysql client does and refuses what a script cannot carry: no final `;`, `DELIMITER`,
  or a stored program (trigger, procedure, function, event; they need `DELIMITER`).
- The creation script loads the starting catalog in one transaction right after `0001`, only into an empty catalog,
  and runs the later migrations after it. So a migration that writes catalog rows (a new activity, a changed coin
  value, a retirement) must be replay-safe over the starting catalog (`INSERT ... ON DUPLICATE KEY UPDATE`, a
  conditional `UPDATE`) and must also be mirrored in `internal/catalogseed`, or `make seed` reverts or retires it
  locally and a new database differs from a deployed one. An edit of `internal/catalogseed` alone reaches only new
  databases and `make seed`, never a deployed one.
- M2 treats `0001` as applied: every change is a new numbered file, and no M2 migration alters an M1 table. An
  applied migration is never edited: `rw_applied_migrations` records file names only, so an edited file would not
  run again and nobody would notice.
- `rw_claims.decided_at` is set exactly when the status is APPROVED or REJECTED (`ck_claims_decided`). A decision
  sets the status and `decided_at` in one statement; a withdrawal leaves it NULL. A test that fakes a decision
  sets `decided_at = UTC_TIMESTAMP(6)` too.
- Every `*_email` column stores lower case only (a `ck_<table>_<column>_lower` CHECK). A new email column needs
  one too; `TestStoredEmailsAreLowerCase` fails without it.
