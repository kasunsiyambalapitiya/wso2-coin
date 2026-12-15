# Pre-PR checklist — rewards/backend

Walk this against the diff before every commit and PR. Call out anything that matches.

## Cross-cutting

- [ ] No secret, token, `.env` or real email/name in the diff, tests or docs. Use placeholders.
- [ ] No PII (email, name, note, link, file name, balance) in a log line.
- [ ] An upstream or database error is logged only through `apierror.LogSafe(err)`, never as the raw `err` (an upstream
      body or a MySQL duplicate-entry message can echo an email).
- [ ] No upstream or driver error body returned to a caller.
- [ ] Every SQL value is a parameter.
- [ ] A new route has a `Perm*`, a row in `expectedPerms`, an `openapi.yaml` operation with `403`, and no Gin
      param-name conflict with its neighbours.
- [ ] New behaviour has a test that failed first.
- [ ] Config stays flat, single-line env vars.
- [ ] `go vet`, `gosec -fmt=text ./...` and `govulncheck ./...` are clean. Bump the `go` patch for a stdlib CVE.
- [ ] `make test-integration` passed on MySQL 8.4 if `repository`, `jobs` or `migrations` changed.
- [ ] `CLAUDE.md` updated for a new convention or gotcha.

## Rewards

- [ ] A limit change goes through the conditional quota update (`UPDATE … used < max`, and the guarded
      `used > 0` release), never a count.
- [ ] Withdraw and reject give the slot back through `releaseHolds`, by the claim's `counts_toward_limit`, never
      by looking at the live catalog.
- [ ] A route that reads someone else's claim goes through `approvals.MayView` (or `approvals.MayDecide` to
      decide), not a role check of its own; a claim the caller may not reach is 404, as an unknown one is.
- [ ] A decision checks the caller's own claim (403 `own_claim`, People Operations included) before the record
      rule and the version. The reason is validated before the claim is read at all.
- [ ] A change to `approvals.RoutedTo` or the routed queue's SQL changes the other too, and
      `TestQueueMatchesRoutingRule` still covers it.
- [ ] No handler returns an approver's email.
- [ ] Every claim state change writes its event in the same transaction as the change.
- [ ] No log line holds a note, link or file name (a blob is named by its upload id, never its path).
- [ ] Another user's claim or upload answers 404, not 403.
- [ ] Notes and event names are counted in characters, not bytes.
- [ ] A malformed path id answers 400 before any database call.
- [ ] An evidence container serves exactly one database (the cleanup sweep deletes upload-shaped blobs without a
      row), and `EVIDENCE_ORPHAN_TTL` is the same on every replica.
- [ ] A background job takes the job lock, logs a failure through `apierror.LogSafe`, and deletes nothing a
      request can still use (the cleanup's cutoff is the orphan TTL plus the margin; the row first, only while unattached, then the blob).
- [ ] An email row is queued through `s.enqueue` in the transaction of the change that causes it, with a dedupe key,
      and nothing is queued while email is off.
- [ ] No evidence content in an email or its payload (no note, link or file; of the wallet only its last four
      characters, in the body of `claim_paid` and in that row's payload, never the address), and no address, subject or body in a log line: the outbox job logs the
      id and the template.
- [ ] Every new email column has its lower-case CHECK (`ck_<table>_<column>_lower`) and a row in
      `TestStoredEmailsAreLowerCase`.
- [ ] No transfer without a stored reference: every transfer carries `payout.Reference(claimID)`, one per claim (`Pay`
      refuses a payment whose reference is not that, and `ck_payments_reference` keeps one from being stored), and an
      attempt that follows a recorded attempt looks the reference up before it sends (a transfer under a used reference is
      replayed in any case). A payment error never undoes an approval (the approval only writes the payment).
- [ ] A payment is paid only by the retry job (`RunDue`): a request never pays. `Approve` writes the payment due at once and
      answers `PENDING`; a retry by hand (`QueuePayment`) only sets `next_attempt_at` to now. Neither calls the payout, and
      `approvals.Service` has no payer. So `JOBS_ENABLED=false` pauses every payout: any text about that switch says so.
- [ ] A payment is sent only by the holder of its lease, taken just before the attempt: the job takes one row at a time
      (`DuePayments` with a limit of 1), and a retry by hand is refused while `leased_until` is in the future, `FAILED`
      rows included. `leased_until` is only the lease and `next_attempt_at` only the back-off; an outcome ends the lease.
- [ ] No wallet address or balance in a log line, in `payout`, `TreasuryGuard` or the payments handler: the claim
      number, the result, the attempt and the failure code only.
- [ ] `FAILED` is never shown to an employee (a claim's `payment` is `PENDING` or `PAID`), and no failure code, wallet,
      reference or attempt count is in the `payment` object of an employee's claim body (the claim itself carries
      `walletAddress`, the wallet the employee named).
- [ ] Every catalog write (create, edit, move, retire, restore, delete) goes through `catalogTx` or `categorySetTx`: it
      takes its locks in the order of `catalog_admin_lock.go` (category lock, parent row, siblings, item row; every
      create and every delete takes the category lock, so a create never takes the slug of an item whose delete is under
      way), checks the version, writes and audits in one transaction. A write that skips the audit, edits or deletes an audit row,
      or takes the locks in another order fails this item.
- [ ] A catalog delete checks for claims (an activity) or children (a category, a sub-category) under the item's row
      lock, never before it, so a delete and a first claim cannot both succeed.
- [ ] A catalog write that can change nothing (a move with no sibling to swap with, a retire of a retired item, a
      restore of an active one, a `PUT` of the values the item has) reports `changed` and the handler logs
      `catalog_changed` only for a change; such a `PUT` writes no audit row and spends no version.
- [ ] A move of an active item passes over retired siblings (`moveTarget`), and a create never reuses the slug of a
      deleted item (`newSlug` counts its audit rows).
- [ ] `make seed` still fills a catalog that never had an item only: nothing in `cmd/seed` upserts over, retires or
      deletes a row of a catalog that has any category or any audit row, and `SeedCatalog` runs under the category lock.
- [ ] A new catalog field is required in the create and `PUT` bodies (`nullableField` or a pointer, with a `validate`
      message) and in the `openapi.yaml` schema's `required`. The one exception, by design, is a category's `icon`:
      optional in `CreateCategory` and `EditCategory` (left out of a `PUT` it is kept, `null` clears it), and required
      in the answers (`CatalogCategory`, `AdminCategory`), where it is `null` for none.
