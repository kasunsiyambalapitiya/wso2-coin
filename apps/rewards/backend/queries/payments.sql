-- Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
--
-- WSO2 LLC. licenses this file to you under the Apache License,
-- Version 2.0 (the "License"); you may not use this file except
-- in compliance with the License.
-- You may obtain a copy of the License at
--
-- http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing,
-- software distributed under the License is distributed on an
-- "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
-- KIND, either express or implied.  See the License for the
-- specific language governing permissions and limitations
-- under the License.

-- Payments (migration 0004): the row an approval writes, the retry job's lease and outcomes, and the reads. Every read of
-- a payment is joined to its claim (the claimant, the activity, who approved and when) and to the claim's SUBMITTED
-- event (the claimant's name), as the claim reads are, so one row type shapes them all.

-- name: InsertPayment :exec
-- Written in the approval's transaction. The payment is due at once (next_attempt_at is the approval's instant) and held
-- by nobody (leased_until stays NULL): the request pays nothing, the retry job takes the row at its next run and
-- leases it then. A row with no next_attempt_at is never due.
INSERT INTO rw_payments (claim_id, reference, amount, to_address, status, next_attempt_at, created_at, updated_at)
VALUES (sqlc.arg(claim_id), sqlc.arg(reference), sqlc.arg(amount), sqlc.arg(to_address), 'PENDING',
    sqlc.arg(next_attempt_at), sqlc.arg(created_at), sqlc.arg(created_at));

-- name: PaymentsByClaims :many
-- The payments of these claims. A claim that has none is not in the result.
SELECT sqlc.embed(p), sqlc.embed(c), e.actor_name AS user_name
FROM rw_payments p
JOIN rw_claims c ON c.id = p.claim_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE p.claim_id IN (sqlc.slice('claim_ids'));

-- name: DuePaymentIDs :many
-- The PENDING or FAILED payments that are due, the one due longest ago first (then by claim id), at most the
-- caller's limit: their next_attempt_at (the back-off) has come and no sender holds them (leased_until is empty or
-- has passed). idx_payments_due (status, next_attempt_at) serves the scan, but with two statuses its order is not the
-- sort's, so the scan locks every due row, not only the limit: SKIP LOCKED then keeps a second claim from waiting or
-- from taking any of them (never a row twice), and the rows past the limit stay due for the next claim. A row with no
-- next_attempt_at is never due.
SELECT claim_id FROM rw_payments
WHERE status IN ('PENDING', 'FAILED') AND next_attempt_at <= sqlc.arg(now) AND (leased_until IS NULL OR leased_until <= sqlc.arg(now))
ORDER BY next_attempt_at, claim_id LIMIT ? FOR UPDATE SKIP LOCKED;

-- name: LeasePayments :exec
-- Gives a sender the claimed rows until leased_until: the job's claim skips them, and a retry by hand is refused, until
-- then. It changes no other column (the back-off stays as it was) and does not count an attempt: the outcome does.
UPDATE rw_payments SET leased_until = ? WHERE claim_id IN (sqlc.slice('claim_ids'));

-- name: LockPaymentByClaimNo :one
-- The payment of the claim with this number, locked, for a retry by hand, with the lease on it (leased_until), which
-- says whether a sender holds it. The subquery locks nothing: only the payment's row is.
SELECT claim_id, status, leased_until FROM rw_payments
WHERE claim_id = (SELECT id FROM rw_claims WHERE claim_no = ?) FOR UPDATE;

-- name: QueuePayment :exec
-- Makes a payment due now, for a retry by hand: its next attempt (the back-off) is brought to the given instant, whatever
-- it was, so the retry job takes it at its next run. It changes no other column: the status, the failure code, the
-- attempts and the lease stay as they were, and it pays nothing. updated_at and next_attempt_at are two named arguments
-- for the reason MarkPaymentPaid gives; the caller gives both the same instant.
UPDATE rw_payments SET next_attempt_at = sqlc.arg(next_attempt_at), updated_at = sqlc.arg(updated_at)
WHERE claim_id = sqlc.arg(claim_id);

-- name: MarkPaymentPaid :execrows
-- The transfer is found, ours or a replay: PAID, counted as one more attempt, with the failure forgotten and the
-- lease ended. Only a row that is not PAID is touched, so a second call (a retry that finds the money already moved)
-- changes nothing, and a late outcome never moves a settled row. paid_at and updated_at are two named arguments,
-- because the columns differ in nullability (one shared name does not compile); the caller gives both the same instant.
UPDATE rw_payments SET status = 'PAID', from_address = sqlc.narg(from_address), attempts = attempts + 1,
    paid_at = sqlc.arg(paid_at), failure_code = NULL, next_attempt_at = NULL, leased_until = NULL, failed_since = NULL,
    updated_at = sqlc.arg(updated_at)
WHERE claim_id = sqlc.arg(claim_id) AND status <> 'PAID';

-- name: MarkPaymentFailed :execrows
-- An attempt ended without the money moving: FAILED with its code, counted, the lease ended, and the next attempt
-- planned (NULL for none; the back-off is next_attempt_at, never the lease). failed_since keeps the first failure of
-- the run. Never on a PAID row. failed_at and updated_at are the same instant, two names for the reason
-- MarkPaymentPaid gives.
UPDATE rw_payments SET status = 'FAILED', failure_code = sqlc.arg(failure_code), attempts = attempts + 1,
    next_attempt_at = sqlc.narg(next_attempt_at), leased_until = NULL, failed_since = COALESCE(failed_since, sqlc.arg(failed_at)),
    updated_at = sqlc.arg(updated_at)
WHERE claim_id = sqlc.arg(claim_id) AND status <> 'PAID';

-- name: MarkPaymentHeld :execrows
-- The treasury guard held the payment: nothing was sent, so this is not an attempt. FAILED with the guard's code (so
-- People Operations sees why it waits), attempts exactly as they were, the lease ended, the next attempt planned by the
-- caller (a fixed short wait, not the growing back-off), and failed_since kept from the first failure of the run or set
-- now, so a hold that lasts a day reaches the daily digest. Never on a PAID row. failed_at and updated_at are the same
-- instant, two names for the reason MarkPaymentPaid gives.
UPDATE rw_payments SET status = 'FAILED', failure_code = sqlc.arg(failure_code), next_attempt_at = sqlc.arg(next_attempt_at),
    leased_until = NULL, failed_since = COALESCE(failed_since, sqlc.arg(failed_at)), updated_at = sqlc.arg(updated_at)
WHERE claim_id = sqlc.arg(claim_id) AND status <> 'PAID';

-- name: ListOpenPayments :many
-- The PENDING and FAILED payments, or the one status the caller narrows to, oldest first (then by claim id, which is
-- time-ordered, for payments made at one instant): People Operations works the oldest first.
SELECT sqlc.embed(p), sqlc.embed(c), e.actor_name AS user_name
FROM rw_payments p
JOIN rw_claims c ON c.id = p.claim_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE p.status IN ('PENDING', 'FAILED') AND (sqlc.narg(status) IS NULL OR p.status = sqlc.narg(status))
ORDER BY p.created_at, p.claim_id
LIMIT ? OFFSET ?;

-- name: ListPaidPayments :many
-- The PAID payments, newest first.
SELECT sqlc.embed(p), sqlc.embed(c), e.actor_name AS user_name
FROM rw_payments p
JOIN rw_claims c ON c.id = p.claim_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE p.status = 'PAID'
ORDER BY p.created_at DESC, p.claim_id DESC
LIMIT ? OFFSET ?;

-- name: CountPaymentsByStatus :many
-- How many payments there are in each status that has any.
SELECT status, COUNT(*) AS n FROM rw_payments GROUP BY status;

-- name: FailedPaymentsSince :many
-- The payments that have been failing since the given time or before, the longest first: the daily digest's list.
SELECT sqlc.embed(p), sqlc.embed(c), e.actor_name AS user_name
FROM rw_payments p
JOIN rw_claims c ON c.id = p.claim_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE p.status = 'FAILED' AND p.failed_since <= ?
ORDER BY p.failed_since, p.claim_id;
