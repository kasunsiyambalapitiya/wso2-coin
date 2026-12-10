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

-- Outbox, admin actions, job state, stock alerts.

-- name: EnqueueEmail :exec
INSERT INTO swag_notification_outbox (template, to_email, payload_json, dedupe_key) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE id = id;

-- name: DueEmails :many
SELECT * FROM swag_notification_outbox
WHERE status = 'PENDING' AND next_attempt_at <= ?
ORDER BY id LIMIT 20 FOR UPDATE SKIP LOCKED;

-- name: ReleaseEmails :exec
-- Hands back rows a run claimed and never tried (it stopped before the lease ended): returns the attempt the lease
-- counted, so the retry budget counts real sends only, and makes them due at once. Only a PENDING row with an
-- attempt to return is touched, so a row settled meanwhile stays settled and a count never goes below zero. And only
-- a row that still holds the lease this run took (next_attempt_at is the lease end it wrote): a run that comes back
-- late, after its lease ran out, finds the rows another run has leased since, with their own lease or backoff, and
-- leaves them alone.
UPDATE swag_notification_outbox SET attempts = attempts - 1, next_attempt_at = ?
WHERE id IN (sqlc.slice('ids')) AND status = 'PENDING' AND attempts > 0 AND next_attempt_at = sqlc.arg(leased_until);

-- name: MarkEmailSent :exec
-- A delivered email is SENT whoever sent it, so the mark takes no lease: a replica whose lease ran out can finish a
-- send, and its mark still lands on a row another run has leased since, or on one a late failure has made FAILED
-- (the email did go out). It never moves a SENT row: one delivery is recorded once.
UPDATE swag_notification_outbox SET status = 'SENT', sent_at = CURRENT_TIMESTAMP(6), attempts = attempts + 1,
    last_error = NULL
WHERE id = ? AND status IN ('PENDING', 'FAILED');

-- name: MarkEmailRetry :exec
-- The lease, not the retry of a send (ScheduleEmailRetry): the claim puts it on the PENDING rows it has just locked.
UPDATE swag_notification_outbox SET attempts = attempts + 1, next_attempt_at = ?, last_error = ?
WHERE id = ? AND status = 'PENDING';

-- name: ScheduleEmailRetry :exec
-- The retry and the failure of a send change a PENDING row that still holds the lease the run took (next_attempt_at
-- is the lease end the claim wrote), as the hand-back does: a run that comes back after its lease ran out leaves a
-- row another run has claimed since alone, with that run's lease, try and outcome. The claim already counted the try.
UPDATE swag_notification_outbox SET next_attempt_at = ?, last_error = ?
WHERE id = ? AND status = 'PENDING' AND next_attempt_at = sqlc.arg(leased_until);

-- name: MarkEmailFailed :exec
-- Like ScheduleEmailRetry, it changes a PENDING row only while the row holds the run's lease.
UPDATE swag_notification_outbox SET status = 'FAILED', attempts = attempts + 1, last_error = ?
WHERE id = ? AND status = 'PENDING' AND next_attempt_at = sqlc.arg(leased_until);

-- name: InsertAdminAction :exec
INSERT INTO swag_admin_actions (actor_email, actor_user_id, action, entity_type, entity_id, detail_json)
VALUES (?, ?, ?, ?, ?, ?);

-- name: ListAdminActions :many
SELECT * FROM swag_admin_actions ORDER BY id DESC LIMIT ? OFFSET ?;

-- name: CountAdminActions :one
SELECT COUNT(*) FROM swag_admin_actions;

-- name: ListAdminActionsWithoutReports :many
-- The audit log less the report runs (entity_type 'report'), for a viewer without the Fulfilment Ops role: a
-- user-purchases run names whose purchases were looked up.
SELECT * FROM swag_admin_actions WHERE entity_type <> 'report' ORDER BY id DESC LIMIT ? OFFSET ?;

-- name: CountAdminActionsWithoutReports :one
SELECT COUNT(*) FROM swag_admin_actions WHERE entity_type <> 'report';

-- name: GetJobState :one
SELECT * FROM swag_job_state WHERE job = ?;

-- name: SaveJobState :exec
INSERT INTO swag_job_state (job, job_cursor, last_run_at, last_status) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE job_cursor = VALUES(job_cursor), last_run_at = VALUES(last_run_at),
    last_status = VALUES(last_status);

-- name: InsertStockAlert :exec
INSERT INTO swag_stock_alerts (id, user_email, variant_id, status) VALUES (?, ?, ?, 'PENDING');

-- name: GetPendingAlert :one
SELECT * FROM swag_stock_alerts WHERE user_email = ? AND variant_id = ? AND status = 'PENDING';

-- name: ListAlertsForUser :many
SELECT a.id, a.variant_id, a.status, a.created_at, a.notified_at, a.closed_at,
       v.sku, p.slug, p.name AS product_name, p.status AS product_status
FROM swag_stock_alerts a
JOIN swag_variants v ON v.id = a.variant_id
JOIN swag_products p ON p.id = v.product_id
WHERE a.user_email = ?
ORDER BY a.created_at DESC
LIMIT 200;

-- name: CloseAlertForUser :execrows
UPDATE swag_stock_alerts SET status = 'CLOSED', closed_at = CURRENT_TIMESTAMP(6)
WHERE id = ? AND user_email = ? AND status = 'PENDING';

-- name: PendingAlertsForVariant :many
SELECT * FROM swag_stock_alerts WHERE variant_id = ? AND status = 'PENDING' ORDER BY created_at FOR UPDATE;

-- name: PendingAlertsForProduct :many
SELECT a.* FROM swag_stock_alerts a JOIN swag_variants v ON v.id = a.variant_id
WHERE v.product_id = ? AND a.status = 'PENDING' ORDER BY a.created_at FOR UPDATE;

-- name: MarkAlertNotified :exec
UPDATE swag_stock_alerts SET status = 'NOTIFIED', notified_at = CURRENT_TIMESTAMP(6) WHERE id = ? AND status = 'PENDING';

-- name: MarkAlertClosed :exec
UPDATE swag_stock_alerts SET status = 'CLOSED', closed_at = CURRENT_TIMESTAMP(6) WHERE id = ? AND status = 'PENDING';
