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

-- The email outbox (migration 0002): queueing, and the sender job's claim and outcomes.

-- name: EnqueueEmail :execresult
-- A dedupe_key that is already there makes this a no-op, so a retried step never queues twice. The number of rows is 1
-- for a new email and 0 for a no-op (the update leaves the row as it was, which MySQL does not count); the insert id
-- of a new email is its id, which its copies name.
INSERT INTO rw_email_outbox (template, to_email, payload_json, dedupe_key) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE id = id;

-- name: InsertEmailCopy :exec
-- One address a new email is copied to (CC), in the transaction that queued it (migration 0006).
INSERT INTO rw_email_outbox_cc (outbox_id, cc_email) VALUES (?, ?);

-- name: ListEmailCopies :many
-- The copies of the emails a claim took, in the claim's transaction, by email and then by address.
SELECT outbox_id, cc_email FROM rw_email_outbox_cc WHERE outbox_id IN (sqlc.slice('ids')) ORDER BY outbox_id, cc_email;

-- name: DueEmails :many
-- At most 20 PENDING rows that are due, the one due longest ago first (then by id). That is the order of
-- idx_email_outbox_due (status, next_attempt_at), so the index serves the scan and the sort. SKIP LOCKED lets
-- two claims run side by side without waiting for each other's rows. A row created before the caller's cutoff is
-- stale and never claimed, so it is never sent (security review TM-11); the retention deletes it. The index does
-- not hold created_at, so the claim reads past the stale rows the retention has not deleted yet.
SELECT id, template, to_email, payload_json, attempts FROM rw_email_outbox
WHERE status = 'PENDING' AND next_attempt_at <= ? AND created_at >= ?
ORDER BY next_attempt_at, id LIMIT 20 FOR UPDATE SKIP LOCKED;

-- name: LeaseEmails :exec
-- Keeps the claimed rows from the next claim until next_attempt_at, and counts the attempt now, so a replica that
-- dies mid-send leaves a row that is tried again later with that attempt already counted.
UPDATE rw_email_outbox SET attempts = attempts + 1, next_attempt_at = ? WHERE id IN (sqlc.slice('ids'));

-- name: ReleaseEmails :exec
-- Hands back rows a run claimed and never tried (it stopped before the lease ended): returns the attempt the lease
-- counted, so the retry budget counts real sends only, and makes them due at once. Only a PENDING row with an
-- attempt to return is touched, so a row settled meanwhile stays settled and a count never goes below zero. And only
-- a row that still holds the lease this run took (next_attempt_at is the lease end it wrote): a run that comes back
-- late, after its lease ran out, finds the rows another run has leased since, with their own lease or backoff, and
-- leaves them alone.
UPDATE rw_email_outbox SET attempts = attempts - 1, next_attempt_at = ?
WHERE id IN (sqlc.slice('ids')) AND status = 'PENDING' AND attempts > 0 AND next_attempt_at = sqlc.arg(leased_until);

-- name: SkipStaleWaitingEmail :execrows
-- Settles a PENDING claim_waiting row whose claim is no longer WAITING (withdrawn, rejected or, once payouts exist,
-- approved) as FAILED with the caller's reason, in one statement, so the email that says the claim waits for a
-- decision is not sent after the decision. It touches nothing else: not a row of another template, not a settled
-- row, and not a row whose claim cannot be found (it is sent as it is). The claim's id is the dedupe key after its
-- 'claim_waiting:' prefix (14 characters; the key is made in repository/claims.go).
UPDATE rw_email_outbox SET status = 'FAILED', last_error = ?
WHERE rw_email_outbox.id = ? AND rw_email_outbox.status = 'PENDING' AND rw_email_outbox.template = 'claim_waiting' AND LEFT(rw_email_outbox.dedupe_key, 14) = 'claim_waiting:'
  AND EXISTS (SELECT 1 FROM rw_claims WHERE rw_claims.id = SUBSTRING(rw_email_outbox.dedupe_key, 15) AND rw_claims.status <> 'WAITING');

-- name: MarkEmailSent :exec
-- The three outcomes settle a PENDING row and nothing else: a replica whose lease ran out can finish a send that
-- another replica already settled, and a late outcome must not move a SENT or FAILED row.
UPDATE rw_email_outbox SET status = 'SENT', sent_at = CURRENT_TIMESTAMP(6), last_error = NULL
WHERE id = ? AND status = 'PENDING';

-- name: MarkEmailRetry :exec
UPDATE rw_email_outbox SET next_attempt_at = ?, last_error = ? WHERE id = ? AND status = 'PENDING';

-- name: MarkEmailFailed :exec
UPDATE rw_email_outbox SET status = 'FAILED', last_error = ? WHERE id = ? AND status = 'PENDING';

-- name: DeleteSettledEmails :execrows
-- The retention: SENT and FAILED rows created before the cutoff, oldest first, one batch (the caller's LIMIT). A
-- PENDING row is DeleteUnsentEmails'. The rows hold an address and a name. The retention job runs it once an hour
-- over a small table, so no index serves this scan.
DELETE FROM rw_email_outbox WHERE status IN ('SENT', 'FAILED') AND created_at < ? ORDER BY id LIMIT ?;

-- name: DeleteUnsentEmails :execrows
-- The retention's other half: PENDING rows created before the cutoff, oldest first, one batch. An email that has
-- not gone out in that time (queued before email was turned off, or while every replica had jobs off) is stale, and
-- its row still holds an address and a name, so it is dropped unsent. The claim stops taking a row once it is stale
-- (DueEmails), and the job's cutoff is one lease older than that, so a row is past any lease a claim took on it; a
-- row a sender still holds anyway goes too, and the sender's outcome then changes no row. Same scan as
-- DeleteSettledEmails.
DELETE FROM rw_email_outbox WHERE status = 'PENDING' AND created_at < ? ORDER BY id LIMIT ?;
