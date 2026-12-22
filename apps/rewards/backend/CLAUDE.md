# Rewards backend — conventions

Go 1.27.5, Gin, slog, golang-jwt v5 + keyfunc v3, MySQL 8.4 with sqlc. The infrastructure packages
(`middleware`, `reqctx`, `apierror`, `httpsec`, `migrate`, `testdb`, `dbconn`) are copies of the Swag Store
backend's (`apps/swag-store/backend`); they live in another module's `internal/`, so they are copied,
not imported. Fix a bug in both places. The `coins` and `hr` clients are trimmed copies too (Rewards uses
`Wallets`, `Treasury`, `Health` and the employee queries only, its own `Transfer` and `MasterBalance`, and `Transaction`, which is
a copy of the Swag Store client's method); a fix to
their shared code (token, GraphQL, cache) goes in both. `payout.TreasuryGuard` is a copy of the Swag Store's
`checkout/treasury.go`, with its logs changed to `LogSafe` and no wallet address. The
organizer search's `hr.Directory` is ported from the wallet backend's `internal/people`.
`notifications` (the email client and the debug redirect) is a copy of the Swag Store's too; its templates and the
outbox job are Rewards' own. Rewards-only so far, to carry over when the copies are next synced: `apierror.LogSafe`,
`httpsec.RefuseRedirects` (both upstream clients refuse redirects, on the token client too; the email client's two
included), the `hr.Cache` shared fetch that outlives its first caller, the health probe deadline that holds when a
probe ignores its context, and in the email path recipients lower-cased before they are stored and no queueing while
email is off (`repository.enqueue`), the debug redirect's replacement of the Reply-To, and of the body's
"Something wrong? Contact" line, by the debug addresses, and `httpsec.NewBearerClient`, the client the email, HR and
transaction-service clients are built on: the client-credentials token is kept while valid and fetched on the context of
the call that needs it, inside the call's timeout, so a cancelled call (a request that went away, a job run cancelled at
a shutdown) does not wait for a token endpoint that does not answer. x/oauth2's own token source keeps the context it
was built with (Background), and retries a failed call with the other auth style, so it is not used; the copies of these
clients in the other apps still use it.

## Layout and layering

`cmd/server` → `handler` → domain packages and `repository` → `apierror`. Handlers depend on small
interfaces declared next to them, never on concrete clients. `reqctx` holds the user, correlation id and
user assertion in the request context so slog and the clients never import Gin.

## Rules that are easy to break

- **Auth.** Accounts come only from the company directory, so the token's `email` is authoritative. A token whose
  `email_verified` is false is refused (401, logged as `email not verified`); a token without the claim is
  accepted, because the gateway may leave it out, and the first one per process logs a WARN (`sync.Once`
  `warnNoEmailVerifiedOnce`, which tests reset; no email, user id or token; a JSON null counts as sent, so no WARN).
  The claim's type never fails the parse (`emailVerified`). The Swag Store's copy has the same check and, on its
  hardening branch, the same WARN: fix them in both places.
- **Permissions.** Every route names one `handler.Perm*`; an unknown permission is refused. `PermAuthenticated`
  is any valid token from an allowed email domain. `PermPeopleOps` and `PermManageCatalog` need a token group of
  `AUTH_PEOPLE_OPS_GROUPS` or `AUTH_CATALOG_MANAGER_GROUPS`. Groups come only from the token's `groups` claim,
  matched exactly, read again on every request and never cached; `/users/me` roles are a convenience, not a gate.
  A House organizer (`REWARDS_HOUSE_APPROVER_GROUPS`, `houseId:group`) and a named approver (the lead, or the
  organizer the employee picked) are not route permissions: their reach is per claim. A route that reads or
  decides someone else's claim is `PermAuthenticated` and applies a record rule inside: the claim detail asks
  `approvals.MayView`, and the rejection and the approval `approvals.MayDecide`. A claim the caller may not reach is the same 404
  as an unknown one; their own claim is 403 `own_claim`. The three lists filter in SQL instead (the waiting list
  is `PermPeopleOps`).
- **Approver rules.** They live in `internal/approvals` (`RoutedTo`, `MayDecide`, `MayView`, `MayOpenEvidence`, `CheckReason`), built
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
  name. A file name is text only: never in a blob path or a log line, and in a URL only inside the signed `rscd`. Read URLs are signed per request,
  15 minutes, `sp=r`, `sr=b`, `rscd=attachment` saved under `evidence.DownloadName` (the name with the sniffed type's
  extension appended unless it already ends with it: a PDF named `claim.hta` downloads as `claim.hta.pdf`; the type
  comes from the path, so stored files are covered) and `rsct` the sniffed type; `Put` stores the same disposition
  and content type, both from the path's extension. `contentTypes` in `evidence/file.go` is the one list of accepted
  types: `SniffType` reads it, so a new type is added there and nowhere else. `ReadURL` takes the request's
  context and logs each URL it signs (`evidence_url_signed`: the evidence id, the expiry and, with a delegation key,
  the URL's `scid`, which Azure's storage logs record on each read; security review TM-19), so a download in the
  storage log traces back to the request (correlationID, userID) that was given the link.
  The claim's `fileName` stays the name as given. Read URLs are signed only by `GET /claims/{claimNo}` and the withdrawal response
  (deliberate: it returns the whole claim), and by the approver detail and decision answers when
  `approvals.MayOpenEvidence` allows it (someone who may decide the claim, while it waits or for 30 days after its
  decision, never once withdrawn; otherwise the files are listed with a null URL); `POST /claims` and lists answer `url: null`. The upload's `Put` runs on `context.WithoutCancel`, so a browser that disconnects cannot leave a
  stored blob with no row (the client's own timeout still bounds it); a blob that cannot be removed after a failed
  row insert is logged by upload id (`removeBlob`), never by path or name, and the cleanup sweep takes it later.
- **No approver email** in any response. The claimant's email (`employee.email`) is returned on the approver
  routes only; an employee's own claim reads carry none.
- **SQL.** Every value is a parameter. Tables are prefixed `rw_`.
- **Claims.** A claim is written only by `repository.InsertClaim`, one transaction in the order of backend-spec
  §8.1 step 8, and leaves WAITING only through the transactions of its state changes (`WithdrawClaim`, §8.2, and
  `RejectClaim` and `ApproveClaim`: a conditional `UPDATE … status = 'WAITING' AND version = ?`, with the quota slot
  and the name key given back by the one `releaseHolds` on a withdrawal or a rejection; an approval keeps both). A yearly limit changes only through the conditional
  `UPDATE … used < max` (never a count) and the guarded `used > 0` release. A decision goes through `decide`
  (one conditional UPDATE setting status, reason, decider and `decided_at`, then the event) and a rejection then
  through `releaseHolds`; never write a decision any other way. `counts_toward_limit` records whether
  the claim took a slot, so a withdrawal gives one back by the claim, not by the live catalog. Duplicate keys are
  told apart by index name (`duplicateKey`), never by the statement alone. Store emails trimmed and lower-cased:
  the columns are `utf8mb4_0900_bin` (NO PAD), so a trailing space or a capital never matches.
- **Catalog.** The tables are `rw_categories`, `rw_subcategories`, `rw_activities`, the categories' icons
  `rw_category_icons` (`0005`: a row only for a category that has an icon) and the audit `rw_catalog_audit`.
  An item's version is its number of audit rows (`CountAudits`, read under the item's row lock): a seeded item is at
  0, a write names the version it read, and a stale one is `ErrVersionConflict` (409). Every catalog write goes
  through `catalogTx` (or `categorySetTx` for a write to the set of categories) and, in one transaction, takes its
  locks, checks the version, writes and writes its audit row; never write a catalog row another way (the seed
  apart, below), and never edit or delete an audit row. The locks are taken in this order and a write skips a
  step it has no use for, never reorders: (1) the category lock, a MySQL user lock named
  `rewards:<16 hex of SHA2(DATABASE())>:catalog-categories` (43 characters; per database, as the job locks are), for
  a move, retire or restore of a **category** and for every **create and every delete of an item of any kind** (it
  waits 10 s, then `ErrCategorySetBusy`, 503 `catalog_busy`; an edit takes none, by design, and nor does a move,
  retire or restore of a sub-category or an activity). The creates and deletes take it so that a create never takes the
  slug of an item whose delete is uncommitted: the two lock different parent rows and share no row, so without it the
  create counts no audit row, waits on the deleted row, succeeds when the delete commits and starts at a version
  above 1 with the old item's history (`newSlug`). The seed takes it too (`SeedCatalog`, which is no catalog write
  but must not read an empty catalog while a first category is being made); (2) the parent's row `FOR UPDATE`; (3) the
  siblings (a move locks the whole set, renumbers 1…N and swaps, not just the pair: an **active** item swaps with the
  nearest active sibling, passing over retired ones, which keep their place in the numbering, and a retired item with
  its neighbour; `moveTarget`; the move is audited on the moved item only: renumbering the siblings, AUTOMATIC rows
  included, writes no audit row for them and does not change their version, so it is not a write to an AUTOMATIC
  activity, and a moved item's row can show the same place before and after when a delete left a gap); (4) the
  item's own row. A write that takes them in another order can deadlock with
  the others. An item never changes its parent or its id. AUTOMATIC
  activities (tenure) are read-only: every write to one is `ErrAutomaticActivity`. A catalog edit never changes a
  claim already sent (the claim keeps its snapshot). A delete checks `IsActivityClaimed` while it
  holds the activity's row, and a claim insert holds that row shared (its foreign key), so a delete and a first
  claim are serial: `ErrInUse` or, for the send, `ErrActivityInactive` (409), never a 500. A retire or an edit and a
  send are serial too: `InsertClaim` starts with `lockActivity`, which reads the activity again under `FOR SHARE`
  (`LockActivityForClaim`; a retire, an edit and a delete take the row exclusively) and returns the claim as the activity
  is now, with the rules the service applies and so with no new answer: a retired or missing activity is
  `ErrActivityInactive`; the yearly limit as it is now is the one `takeSlot` counts under (`ErrLimitReached`, no slot and
  no `counts_toward_limit` when there is none); a changed hackathon group gets `claims.CheckEventName` applied to
  `NewClaim.EventNameAsSent`, the name the request carried (`event_name_required` for a group switched on with no name,
  `event_name_not_allowed` for a group switched off with one, `ErrEventClaimed` for a name that is held). A name, coins,
  hint or approver change is not applied (the claim keeps its snapshot). `submit.afterRefusal` replays a claim this
  request already stored before it reports any of these. The waiting cap (`REWARDS_MAX_WAITING_CLAIMS`,
  `NewClaim.MaxWaiting`, at least 1: below 1 `InsertClaim` refuses the claim, there is no "off") is `checkWaiting`, a
  plain count of the claimant's WAITING claims before `takeSlot`, `ErrWaitingLimitReached` (409 `waiting_limit_reached`).
  The count holds only because `InsertClaim` runs under the claimant's MySQL user lock (`withClaimantLock`:
  `rewards:<16 hex of SHA2(DATABASE())>:claimant:<24 hex of SHA-256 of the email>`, no address in the name; 10 s, then
  `ErrClaimantBusy`, 503 `claim_busy`), so one person's sends are serial: the cap has no row to lock as the yearly limit has, a count
  without the lock lets two parallel sends both pass, and a locking count after the insert deadlocks under parallel
  sends. Never write a claim outside that lock. `afterRefusal` replays for `ErrWaitingLimitReached` too, since a parallel
  copy of the request counts the claim it stored. The yearly limit added to an activity, or the hackathon switch
  turned on, counts claims from that day on: claims already sent that year are not counted (decided: not backfilled, not
  refused). The foreign-key answer is told by the
  foreign key's name (`fk_claims_activity`, `fk_claim_quota_activity`: `fkConstraint`, `activityGone`), not by error
  1452 alone, so any other foreign key violation stays a logged 500. `MoveCatalogItem`, `RetireCatalogItem`,
  `RestoreCatalogItem` and the three `Update*` return `changed`, and the handler logs `catalog_changed` only for a
  change (a retire of a retired item is the same 204; a move with no active sibling to swap with is the same 204; a
  `PUT` that leaves the row as it was, which `catalogWrite.written` finds by comparing the snapshots before and
  after, is the same 200 with the item at its current version, no audit row and no version spent). A create or
  `PUT` body carries every field the contract requires, so an edit cannot wipe a hint by leaving it out
  (`nullableField` tells a field left out from a null). The one optional field is a category's `icon` (a Lucide icon
  name, its form checked by `catalog.CheckCategory`, never a list, which the webapp holds): a `PUT` that leaves it out
  leaves its row alone (`CategoryFields.KeepIcon`), `null` deletes the row and a name makes or replaces it
  (`setIcon`), always under the category's row lock; `LockCategory` locks that row only (`FOR UPDATE OF c`) and reads
  the icon without a lock, and an icon statement that would change nothing is not made, so a write that changes no
  icon needs only `SELECT` on `rw_category_icons`. A category's delete takes its icon row with it by the foreign
  key's cascade (`ON DELETE CASCADE`; `deleteRow` makes no statement on the table). The icon is in the category's audit
  snapshot, so an
  edit of the icon alone is audited and spends a version. A deleted item's slug is never given to another: `newSlug`
  treats an id that has any audit row as taken (under the category lock, which a delete holds too), so a new item is
  always at version 1. `SlugCandidate` returns
  `ErrBadSlugSuffix` for a suffix that is not 8 lower-case hex characters: only `randomHex` feeds it. The audit
  table's `action` and its NULL `before_json` (a create only) and `after_json` (a delete only) are CHECKed
  (`ck_catalog_audit_*`, in `0003`): a new action needs a new migration.
- **Catalog seed.** `make seed` (`cmd/seed`, `Store.SeedCatalog`) fills a catalog that **never had an item** and does
  nothing to one that has any category row, a retired or manager-made one included, or any `rw_catalog_audit` row
  (`CatalogEverHadItems`: the audit outlives the items it describes, so a catalog a manager emptied is not seeded, or
  a seeded item would take a deleted item's slug, its history and its version). The check and the writes run under
  the category lock, so a seed cannot overtake a create of the first category. It never upserts over a manager's
  edit, never retires and never deletes, and it writes no audit row (a seeded item is at version 0). A change to the
  seed does not reach a catalog that already has, or had, rows. `SyncCatalog` (upsert by slug, retire what is not listed) stays for the
  tests' fixtures; `cmd/seed` must not call it.
- **Payout.** The payment is written in the approve transaction and paid by the retry job. An approval is `ApproveClaim`:
  `decide` and the claim's `rw_payments` row (PENDING, due at once: `next_attempt_at` is the approval's instant,
  `leased_until` NULL) in one transaction, so a claim is approved exactly when its payment exists. `approvals.Service`
  has no payer and the request pays nothing: it answers the claim with `payment` PENDING, and the `payment_retry` job
  (`payout.Service.RunDue`, the only place a payment is paid) takes the row within a minute, while the jobs run
  (`JOBS_ENABLED=false` on every replica pauses all payouts; see Jobs). A payout error therefore
  never reaches a request, and the approval stands whatever the payout does (M4). Every transfer carries
  `payout.Reference(claimID)` (`rewards:claim:<id>`, one per claim), which transaction-service records, so a repeat is
  a replay and never moves coins twice; an attempt that follows a recorded attempt looks the reference up first (an attempt
  that died before it recorded anything is not counted, and a transfer under a used reference is replayed in any case; a
  lookup that fails stops the attempt and is recorded with `FailureCode(err)`, as a transfer's failure is, so a 403 or a 400
  is not hidden as `service_unavailable`).
  `Pay` sends nothing unless the payment's reference is `payout.Reference(claimID)` (`payout_bad_reference`, FAILED
  `rejected`; an empty one would make transaction-service invent its own and so lose the idempotency), the table refuses any
  other (`ck_payments_reference`, compared as binary: `ascii_bin` ignores trailing spaces), and an answer, to a transfer or a
  lookup, must carry the reference that was sent, else `reference_conflict`. Coins go out only
  while `payout.TreasuryGuard` confirms transaction-service reports `REWARDS_TREASURY_WALLET_ADDRESS` as Rewards' own
  wallet (the config refuses to start without it), and a transfer found under the reference counts as paid only when
  it is from that wallet, to the claim's wallet and for the claim's coins; anything else is `reference_conflict`.
  A transfer this attempt made (not a lookup's or a replay's answer) under the reference from another wallet also calls `Guard.SourceMismatch`, which sets the guard to
  `mismatch` at once (security review TM-8), so the rest of the run is held instead of paid from that wallet.
  A guard that does not confirm the treasury (`mismatch`, `error`, `unknown`) **holds** the payment, it does not fail
  an attempt: `Pay` calls `hold`, which writes `Store.MarkHeld` (`MarkPaymentHeld`): FAILED with `treasury_mismatch` or
  `treasury_unavailable`, `attempts` unchanged, `next_attempt_at` a fixed `payout.HoldRetryAfter` (1 minute) away (never
  the back-off, which follows the attempts and would put a long hold on the 6 or 12 hour step), the lease ended, and
  `failed_since` kept or set (`COALESCE`), so a hold of a day reaches `payments_failed_digest`. Nothing is sent or looked
  up, and the next run after the guard passes pays it. The log is `payout_result` with `result=held` (a WARN) and the
  attempts as they were. Only a real attempt (`fail`, `settle`) goes through `MarkFailed` / `MarkPaid` and counts. No
  schema change: `ck_payments_failed` already allows FAILED with a code and any attempt count.
  A claim's `payment` is told to the employee as PENDING or PAID only (a FAILED payment shows PENDING), and only for
  an APPROVED claim; the failure code is never in a claim body. Logs carry the claim number, the result and the code,
  never a wallet address, a balance or what transaction-service answered. Payout needs transaction-service with
  transfer references (wso2-coin #56): without it the transfer is a 400 (the older service refuses the unknown `reference`
  field), recorded `rejected`, so payments approved before it is deployed each need a manual retry afterwards. The lease and
  the back-off are two columns: `next_attempt_at` is only the back-off and `leased_until` only the lease. The `payment_retry`
  job pays what is due (back-off come, no lease running), up to 10 a run, one at a time: `RunDue` leases one row for
  `payout.Lease`, 2 minutes, pays it, and only then takes the next, so no row is paid after its lease has ended. People
  Operations' retry by hand (`PaymentsHandler.Retry`, `Store.QueuePayment`) never pays in the request: it queues any
  payment that is not PAID and that nobody holds by setting `next_attempt_at` to now (the status, the failure code and the
  attempts stay as they were, and a payment that waits for a person or sits in a long back-off becomes due) and answers 200
  with the payment as it stands, so a repeat is the same 200; the job pays it at its next run. A payment, PENDING or FAILED,
  whose lease is in the future is `ErrPaymentInProgress` (409 `payment_in_progress`), and `MarkPaid` and `MarkFailed` end the
  lease, and so does `MarkHeld`. `MarkPaid`
  queues the `claim_paid` email in the same transaction as the `PAID` update, only when that call changed the row, so
  the email exists exactly when the payment was recorded and never twice. Never undo an approval for a payment error.
- **SUBMITTED event.** Only `InsertClaim` writes a SUBMITTED event, one per claim; the claim reads join on it for
  the claimant's name (`TestEveryClaimHasOneSubmittedEvent` guards it).
- **Jobs.** Six jobs, listed in `backgroundJobs` (`cmd/server/jobs.go`) and run by the runner (`internal/jobs`): a
  MySQL `GET_LOCK` per job on its own small pool, one replica at a time. `email_outbox` (every 15 seconds) is built
  only when email is configured (`EMAIL_BASE_URL`, so there is a sender). `email_outbox_retention` (hourly) is built
  whenever jobs are on, with or without email, so its 30-day promise holds for rows queued before email was turned
  off. `evidence_cleanup` and `evidence_retention` (hourly) are built only when evidence storage is set up. `payment_retry` (every 30 seconds, first run
  30 seconds after the start) and `payments_failed_digest` (daily at 03:00 UTC, one email a day by its `payments_failed:<UTC
  date>` key; it logs `payments_failed_digest` only when `Store.QueueEmail` reports a row written) are built whenever jobs are on. The three hourly jobs make their first
  run 2 minutes after the start (`Job.FirstAfter`, because Stage redeploys more often than hourly), so there is
   always at least one job, and `JOBS_ENABLED=false` turns them all off, `payment_retry` too: it is the only payer, so with jobs
  off on every replica no payment is made (approvals stay PENDING, a retry by hand only queues) until a replica runs the jobs
  again, and `main` logs one `jobs_disabled` WARN (`warnJobsDisabled`) when it happens. Queueing does not follow the jobs
  (they can be on for one replica only), so email on with jobs off also logs one `email_jobs_disabled` WARN
  (`warnEmailJobsDisabled`): the emails wait, and go out together when a replica runs the jobs. A new job goes in
  `backgroundJobs`, uses the per-database lock through the runner and logs failures through `apierror.LogSafe`, as
  the runner does.
  `Runner.Stop` waits for the runs in progress until its context ends, then cancels them and waits up to
  `stopGrace` (`max(2*markTimeout, payout.SettleTimeout) + 1 s` = 11 s: the longest run of writes a cancelled run
  still lands is the outbox's two, marking the email it had just delivered SENT and then handing back the rows it did
  not try, 5 s `markTimeout` each, against the payout's one 10 s `payout.SettleTimeout`; under the 30 s a pod is given
  with the 15 s drain) before `main` closes the database. User
  locks are server-wide, so the lock name carries the database
  (`rewards:<16 hex of SHA2(DATABASE())>:job:<name>`, 64 characters at most, so a job name has 35); the migrate lock
  `rewards_migrate` stays server-wide.
  `evidence_cleanup` deletes only what is older than `EVIDENCE_ORPHAN_TTL`
  plus the 1 h margin (`jobs.CleanupMargin`), because a send refuses uploads older than the TTL and so cannot
  attach them. The row goes before its blob, and only `WHERE claim_id IS NULL`; a blob error leaves a blob with
  no row for the sweep. The sweep lists only this database's `claims/{installId}/` and touches only blobs of an
  upload's name that have no row. Both steps stop at 500 a run. Its log carries counts only (`evidence_cleanup`).
  `DeleteUpload` answers `ErrUploadAttached` for a row a claim took after the job chose it: the job keeps the
  blob, logs a warning (`rowsAttached`), goes on and ends the run failed, so a TTL mismatch between replicas is
  seen; never ignore it. Keep blob soft-delete on (README, "Evidence storage").
  `evidence_retention` (`jobs.EvidenceRetention`) deletes the uploaded files of the claims in
  `repository.retentionStatuses` (APPROVED, REJECTED and WITHDRAWN; the one place that says which, and
  `DeleteRetainedEvidence` refuses any other) that reached that state more than `REWARDS_EVIDENCE_RETENTION_DAYS` ago:
  an approval or a rejection by `decided_at`, a withdrawal by its WITHDRAWN event's `at` (it has no `decided_at`;
  never `updated_at`, which any later update moves). At most `jobs.EvidenceRetentionBatch` (50) a run, so the first run
  cannot email everyone at once. The `evidence_deleted` payload carries the claim's `status`, and the email words its
  sentence by it ("after it was approved", "after it was rejected", "after you withdrew it"); a state added to the list
  needs its wording there. `DeleteRetainedEvidence` is one transaction: lock the claim's file
  rows (none: another run cleared it, do nothing), delete them, insert `rw_claim_evidence_deletions` and queue
  `evidence_deleted` through `s.enqueueCC` with `REWARDS_PEOPLE_OPS_EMAIL` in CC; the job deletes the blobs after the
  commit, so a failed blob delete leaves a blob with no row for `evidence_cleanup`'s sweep. Links are not touched.
  `rw_claim_events.type` is an M1 ENUM, so `EVIDENCE_DELETED` is not a row there: the claim read (`withParts`,
  `evidenceDeletion`) adds it at the end of the history from `rw_claim_evidence_deletions`, with no actor, and sets
  `Claim.EvidenceDeletedAt` (`evidenceDeletedAt` in the API). Its log carries claim numbers and counts only.
  `email_outbox` (`jobs.Outbox`) sends what the outbox holds, except a row queued more than 30 days ago
  (`repository.OutboxMaxAge`): `ClaimDueEmails` never takes it, so a stale email is never sent, however long jobs or
  email were off. `email_outbox_retention` (`jobs.OutboxRetention`)
  deletes every row created more than 30 days ago: SENT and FAILED ones (`DeleteSettledEmails`, 500 a run; they hold
  an address and a name, and the claim's history is the record) and then PENDING ones (`DeleteUnsentEmails`, 500 a run,
  one `OutboxLease` later so no lease is live: an email that has not gone out in 30 days is stale and dropped unsent,
  security review TM-11); the hourly scan needs no index. Their logs carry the outbox id and the template,
  or a count (`outbox_sent`, `outbox_send_retry`, `outbox_failed`, `outbox_lease_nearly_over`, `outbox_run_cancelled`,
  `outbox_skipped`, `outbox_pruned`, and the `outbox_expired` WARN for dropped unsent rows), and `err` (a `LogSafe` reason) on a retry or a failure; never an address, a
  subject or a body.
- **Emails.** A row goes into `rw_email_outbox` in the transaction of the change that causes it, through
  `s.enqueue` (a new claim in `InsertClaim`, a rejection in `RejectClaim`, a new activity in `CreateActivity` and an
  edit of an activity's coins, yearly limit, hackathon switch or approver in `UpdateActivity`, the `catalog_changed`
  notice to People Operations, `queueCatalogNotice`; a retire in `RetireCatalogItem` (`retireOrRestore`, the retire
  only, and only when it changed the row) and a delete in `DeleteCatalogItem` of a category, a sub-category or an
  activity, the `catalog_removed` notice to People Operations, `removalNotice` built from the rows the write locked,
  before a delete removes its row, and `queueRemovalNotice` after the audit row: no other catalog write sends one, a
  restore and a move included), or `s.enqueueCC` for an email with copies (only `evidence_deleted`, copied to People
  Operations), so the email exists exactly when the change committed and a refused change leaves none.
  `catalog_removed` is a template of its own, not an action of `catalog_changed`: a binary rolled back to an earlier
  release fails an unknown template's row (`render:`) instead of showing an unknown action as "Activity created"; keep
  a new kind of catalog notice a new template for the same reason. Nothing is queued while email is off (`EnableEmail`
  is called only when `EMAIL_BASE_URL` is set), so no backlog builds; a row already queued stays PENDING if email is
  later turned off, until the retention drops it 30 days after it was queued. A dedupe key (`<template>:<claim id>`;
  `catalog_changed:<activity id>:<version>` and `catalog_removed:<category|subcategory|activity>:<id>:<version>`, one
  per write: the version the write made, which a delete does not take back, since the audit rows stay) is required, so
  a replayed step never queues twice. A
  recipient that is missing or fails `repository.UsableAddress` (one plain ASCII address; the settings use the same
  rule) skips the email with a WARN (`email_skipped`: template and problem, logged after the commit, never the
  address) and never fails the change. A payload holds what the template needs and never evidence content: no
  note, link, file or wallet (the claim_paid payload holds `notifications.ShortWallet` of the address, the last four
  characters the email shows, and never the address: the outbox keeps the row for 30 days). Payloads and addresses are never logged; the job logs the id and the template. The
  outbox is at-least-once: `jobs.Outbox` leases a batch, marks a delivered row SENT on a context that outlives a
  cancelled run, and an email may rarely go out twice, never be lost without a FAILED row (after six failed
  sends). The lease counts an attempt for every row it takes, so a run that ends early (the lease nearly over, the
  run's context cancelled at a shutdown, a store error) hands the rows it never tried back in one statement
  (`ReleaseEmails`, from a deferred call in `Outbox.Run`: attempt returned, due at once, and only for a row that still
  holds the run's lease, `next_attempt_at = OutboxEmail.LeasedUntil`, so a hand-back that arrives after the lease ran
  out leaves a row another run has claimed since alone); only a made send uses a
  try, and a send that failed because the run's context is done was cut off, so it goes back too. The outcome writes
  (SENT, retry, FAILED) and the hand-back run on a context of their own (`WithoutCancel` + `markTimeout`), so a
  cancelled run still lands them. The email client's timeout is `min(UPSTREAM_TIMEOUT, 30 s)` (`emailTimeout` in
  `cmd/server`), under `outboxLeaseMargin`, so the send in flight at the lease cut has ended by the end of the
  lease. A claim_waiting row is checked just before its send (`Store.SkipStaleEmail`, one statement: the claim's id
  is the dedupe key after `claim_waiting:`, so a change to that key breaks it, and an integration test pins it):
  when the claim is no longer WAITING (withdrawn, rejected, approved) the row is settled FAILED with
  `StaleWaitingReason` (`skipped: ...`, which the README's re-queue statement leaves out) and not sent; a row whose
  claim is not found is sent. The three outcome queries change a PENDING row only, so a late outcome never moves a
  SENT or FAILED row. A FAILED row is re-queued by hand (README, "After a long email outage"). A mailing-list member
  who sends a People Operations or House claim that is routed to their own list gets its `claim_waiting` email: the
  backend cannot list a group's members, so it cannot leave them out. M8 still holds, since the queues and the
  decisions exclude a person's own claim. A copy (CC) is a row of `rw_email_outbox_cc` (`0006`; an M1 table is never
  altered), written with its email and deleted with it by the foreign key's cascade; `copyAddresses` lower-cases the
  copies and drops a blank one, one `UsableAddress` refuses, the recipient's own and repeats, without failing the
  email. `ClaimDueEmails` reads the copies into `OutboxEmail.CC` and the job passes them to `SendEmail` as Cc; the debug
  redirect drops them and names them in its notice. A new template is a file in `internal/notifications/templates`, a name in
  `loadTemplates`, a payload type, a case in `notifications.Render` and a row in the tests' `allTemplates`
  (`TestEveryTemplateFileIsLoaded` fails on a file missing from either list). The
  repository's own recipient, People Operations' list for `catalog_changed` and `catalog_removed`, is
  `Store.SetPeopleOpsEmail`, set by `newEmail`; an email with no `page.link` has no button (`catalog_changed` and
  `catalog_removed`: the catalog's pages need the Catalog Manager permission). `detailsTable` leaves out a row with no
  value and the whole box when no row is left (a category's `catalog_removed`). The `catalog_removed` wording
  (`removalEffect`) states what the catalog's rules make true (a retire is refused with an active child, a delete with
  a claim or any child, and `ListCatalogRows` hides a shelf with no active activity, so a retired category or
  sub-category was already off the claim form); a change to those rules changes the wording.
- **Install id.** `rw_install` holds one row, made by `0001` with `UUID()`; `cmd/server` reads it at startup
  (`loadInstallID`) and refuses to start without a lower-case UUID. Every blob path is
  `evidence.BlobPath(installID, …)` = `claims/{installId}/{yyyy}/{mm}/{uploadId}.{ext}`; `evidence.ValidPath`
  accepts any install id (read URLs sign stored paths), and the sweep also checks its own `evidence.Prefix`.
- **Requests.** Decode with `readJSON` (1 MiB cap, unknown fields refused). Validate UUID params with
  `uuidParam`.
- **Config.** One flat, single-line env var per setting, read in `cmd/server/config.go`, which names every
  bad variable at once. Nothing at startup calls an upstream. `cmd/server/startup.go` logs the one
  `security_settings` INFO line (no secret, no person's address, no whole wallet address: add a new setting that
  decides access or where data goes to it) and the decode-only warnings. `REWARDS_ENVIRONMENT` is required
  (`local`, `dev`, `stage`, `production`) and `environmentRules` applies what it enforces: decode-only tokens
  (`AUTH_TOKEN_VALIDATOR_ENABLED=false`) refused outside local, the debug list required with
  email in dev and stage and refused in production, `REWARDS_PEOPLE_OPS_EMAIL` required with email in production, and outside production no upstream and no database on a host of
  `REWARDS_PRODUCTION_HOSTS`. A new upstream goes in `upstreamURLs`, which that check and the decode-only loopback rule
  both read; the database is checked apart (`dbSettings.Host`), and only by the production-host check.

## How to add an endpoint

1. Add the handler method (and its interface methods) in `internal/handler/<resource>.go`.
2. Add a row to `routeTable` in `cmd/server/routes.go` with its `Perm*` and its rate limit: a `GET` takes
   `limitReads` (`REWARDS_READS_PER_MINUTE`, per user and per replica) unless the spec gives it a bucket of its own, as
   the organizer search has; a write takes the bucket the spec gives. Use the same Gin param name as neighbouring paths
   (Gin panics on `:id` vs `:slug` in one segment).
3. Add the row to `expectedPerms` in `cmd/server/routes_test.go`, and to `expectedLimits` (`TestRouteRateLimitsMatchSpec`
   fails on a limit that is not written there, and `TestReadsShareOneBucket` on a `GET` outside the reads bucket).
4. Document the operation in `openapi.yaml` with a `403` response, and a `429` for a limited route
   (`TestOpenAPILimitedRoutesDocument429`).
5. Add the request, with its `pm.test` assertions, to `postman/collections/Rewards API` (one `*.request.yaml` per
   request, folders in end-to-end order). Run it from this directory against a local stack (fakes, Azurite,
   `AUTH_TOKEN_VALIDATOR_ENABLED=false`): `postman collection run "postman/collections/Rewards API" -e "postman/environments/Rewards local.environment.yaml"`
   (README, "Postman"). Sending and withdrawing share 10 a minute, so wait a minute between runs. A request for a
   role's route needs the role's group in the environment's `userGroups` (the server's `AUTH_*_GROUPS`; the local
   server needs `AUTH_CATALOG_MANAGER_GROUPS=rewards-catalog-managers` for the Catalog management folder and
   `AUTH_PEOPLE_OPS_GROUPS=rewards-people-ops` for Payments). A request that must come from another person (the lead
   who approves) carries its own token, as the Approvals requests do.

## Gotchas

- Integration tests skip unless `REWARDS_TEST_DATABASE_URL` is set. Run them before every PR that touches
  `migrations` or `repository`.
- A migration file must be safe to replay: MySQL commits each DDL statement on its own, so a run stopped
  halfway is replayed in full (`CREATE TABLE IF NOT EXISTS`).
- After changing `migrations/` or `queries/`, run `make generate` and commit `internal/store`.
- M2 treats `0001` as applied: every change is a new numbered file, and no M2 migration alters an M1 table (a new
  field of an M1 table goes in a table of its own, as the category icon does in `rw_category_icons`). An
  applied migration is never edited: `rw_applied_migrations` records file names only, so an edited file would not
  run again and nobody would notice.
- A PR that changes the database also updates `resources/dbscripts/schema.sql` and adds
  `resources/dbscripts/migrations/NNNN_<short-feature-description>_<YYYYMMDD>.sql`, besides the Go migration. The
  first `schema.sql` (the emails PR) already holds `0001` and `0002` and came with no file in `dbscripts/migrations`;
  every later database PR adds one file there, numbered by that folder (from `0001`), not by the Go migration, and
  dated by the feature. DevOps run these by hand with the `mysql` client (README, "Database scripts for DevOps"):
  `schema.sql` into an empty database, or only the new `dbscripts/migrations` files into one made from an earlier
  `schema.sql`. `schema.sql` gets the migration's body appended (without its licence comment), then its
  `INSERT IGNORE INTO rw_applied_migrations` row. A new file holds, in this order: the licence comment, a header
  comment (the feature, the PR, the Go migration; start from the last file in the folder), the two `SET` lines, the
  same body and the same row. Both start with `SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;` and
  `SET time_zone = '+00:00';` (a latin1 client would store a CHECK's text as latin1), hold no `DELIMITER` and no stored
  program, and record the Go migration's file name, because the service refuses to start unless the newest one is
  recorded (and checks nothing older). Every statement must be safe to run again (`CREATE TABLE IF NOT EXISTS`,
  `INSERT IGNORE`): a migration file that failed halfway is run again. A migration that cannot be (an `ALTER TABLE`)
  says so, and how to run it again, in the file's header and in the README. The starting catalog in `schema.sql`
  (right after `0001`) is a copy of what `cmd/seed` writes, so a change to the seed changes it too. Check with the
  real `mysql` client in a latin1 session: `schema.sql` into an empty database must give the same
  `SHOW CREATE TABLE` for every table and the same catalog rows as `make migrate` and `make seed`, a second run must
  change nothing, and the previous `schema.sql` followed by the new file must give the same schema as the new
  `schema.sql`.
- `rw_claims.decided_at` is set exactly when the status is APPROVED or REJECTED (`ck_claims_decided`). A decision
  sets the status and `decided_at` in one statement; a withdrawal leaves it NULL. A test that fakes a decision
  sets `decided_at = UTC_TIMESTAMP(6)` too.
- Every `*_email` column stores lower case only (a `ck_<table>_<column>_lower` CHECK). A new email column needs
  one too; `TestStoredEmailsAreLowerCase` fails without it.
