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

-- name: EnqueueEmail :exec
-- A dedupe_key that is already there makes this a no-op, so a retried step never queues twice.
INSERT INTO rw_email_outbox (template, to_email, payload_json, dedupe_key) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE id = id;

-- name: DueEmails :many
-- At most 20 PENDING rows that are due, the one due longest ago first (then by id). That is the order of
-- idx_email_outbox_due (status, next_attempt_at), so the index serves the scan and the sort. SKIP LOCKED lets
-- two claims run side by side without waiting for each other's rows.
SELECT id, template, to_email, payload_json, attempts FROM rw_email_outbox
WHERE status = 'PENDING' AND next_attempt_at <= ?
ORDER BY next_attempt_at, id LIMIT 20 FOR UPDATE SKIP LOCKED;

-- name: LeaseEmails :exec
-- Keeps the claimed rows from the next claim until next_attempt_at, and counts the attempt now, so a replica that
-- dies mid-send leaves a row that is tried again later with that attempt already counted.
UPDATE rw_email_outbox SET attempts = attempts + 1, next_attempt_at = ? WHERE id IN (sqlc.slice('ids'));

-- name: MarkEmailSent :exec
UPDATE rw_email_outbox SET status = 'SENT', sent_at = CURRENT_TIMESTAMP(6), last_error = NULL WHERE id = ?;

-- name: MarkEmailRetry :exec
UPDATE rw_email_outbox SET next_attempt_at = ?, last_error = ? WHERE id = ?;

-- name: MarkEmailFailed :exec
UPDATE rw_email_outbox SET status = 'FAILED', last_error = ? WHERE id = ?;

-- name: DeleteSettledEmails :execrows
-- The retention: SENT and FAILED rows created before the cutoff, oldest first, one batch (the caller's LIMIT). A
-- PENDING row is never deleted, however old; it is still to be sent. The rows hold an address and a name.
DELETE FROM rw_email_outbox WHERE status IN ('SENT', 'FAILED') AND created_at < ? ORDER BY id LIMIT ?;
