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

-- Claims (backend-spec §7.2, §8.1). A claim is written once, in the send transaction, with a snapshot of its
-- activity and approver; its links, its SUBMITTED event and its hackathon name key go in the same transaction.

-- name: InsertClaim :execlastid
-- The last insert id is the row's seq, which the claim number is built from.
INSERT INTO rw_claims (id, user_email, user_id, client_request_id, activity_id, activity_name, category_name,
    subcategory_name, coins, approver_kind, approver_email, approver_name, house_id, house_name, event_name, event_key,
    date_completed, note, wallet_address, counts_toward_limit, organizer_email, status, version, created_at, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(user_email), sqlc.arg(user_id), sqlc.arg(client_request_id), sqlc.arg(activity_id),
    sqlc.arg(activity_name), sqlc.arg(category_name), sqlc.arg(subcategory_name), sqlc.arg(coins), sqlc.arg(approver_kind),
    sqlc.arg(approver_email), sqlc.arg(approver_name), sqlc.arg(house_id), sqlc.arg(house_name), sqlc.arg(event_name),
    sqlc.arg(event_key), sqlc.arg(date_completed), sqlc.arg(note), sqlc.arg(wallet_address), sqlc.arg(counts_toward_limit),
    sqlc.arg(organizer_email), 'WAITING', 1, sqlc.arg(created_at), sqlc.arg(created_at));

-- name: SetClaimNo :exec
-- Naming updated_at keeps it at the insert time: the claim number is part of sending, not a change.
UPDATE rw_claims SET claim_no = ?, updated_at = updated_at WHERE id = ?;

-- name: GetClaim :one
SELECT id, seq, claim_no, user_email, user_id, client_request_id, activity_id, activity_name, category_name,
       subcategory_name, coins, approver_kind, approver_email, approver_name, house_id, house_name, event_name, event_key,
       date_completed, note, wallet_address, counts_toward_limit, organizer_email, status, decision_reason,
       decided_by_email, decided_by_name, decided_at, version, created_at, updated_at
FROM rw_claims
WHERE id = ?;

-- name: GetClaimByRequest :one
-- The caller's claim sent with this clientRequestId: the replay of a send.
SELECT id, seq, claim_no, user_email, user_id, client_request_id, activity_id, activity_name, category_name,
       subcategory_name, coins, approver_kind, approver_email, approver_name, house_id, house_name, event_name, event_key,
       date_completed, note, wallet_address, counts_toward_limit, organizer_email, status, decision_reason,
       decided_by_email, decided_by_name, decided_at, version, created_at, updated_at
FROM rw_claims
WHERE user_email = ? AND client_request_id = ?;

-- name: GetClaimByNo :one
-- The caller's claim with this number. Someone else's claim and an unknown number are the same no row.
SELECT id, seq, claim_no, user_email, user_id, client_request_id, activity_id, activity_name, category_name,
       subcategory_name, coins, approver_kind, approver_email, approver_name, house_id, house_name, event_name, event_key,
       date_completed, note, wallet_address, counts_toward_limit, organizer_email, status, decision_reason,
       decided_by_email, decided_by_name, decided_at, version, created_at, updated_at
FROM rw_claims
WHERE user_email = ? AND claim_no = ?;

-- name: ListClaims :many
-- The caller's claims, newest first. seq grows with every insert, so it orders the list; it is not in the
-- (user_email, ...) indexes, but one user's rows are few. A NULL status lists every state.
SELECT id, seq, claim_no, user_email, user_id, client_request_id, activity_id, activity_name, category_name,
       subcategory_name, coins, approver_kind, approver_email, approver_name, house_id, house_name, event_name, event_key,
       date_completed, note, wallet_address, counts_toward_limit, organizer_email, status, decision_reason,
       decided_by_email, decided_by_name, decided_at, version, created_at, updated_at
FROM rw_claims
WHERE user_email = sqlc.arg(user_email) AND (sqlc.narg(status) IS NULL OR status = sqlc.narg(status))
ORDER BY seq DESC
LIMIT ? OFFSET ?;

-- name: CountClaimsByStatus :many
-- How many claims the caller has in each state that has any.
SELECT status, COUNT(*) AS n FROM rw_claims WHERE user_email = ? GROUP BY status;

-- name: WithdrawClaim :execrows
-- The state change of a withdrawal: one row when the claim was still WAITING at the version the caller read,
-- none when a parallel withdrawal (or, later, a decision) got there first. Naming updated_at keeps it on the
-- store's clock, as the WITHDRAWN event's time is.
UPDATE rw_claims SET status = 'WITHDRAWN', version = version + 1, updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND status = 'WAITING' AND version = sqlc.arg(version);

-- name: InsertClaimLink :exec
INSERT INTO rw_claim_links (claim_id, url, sort_order) VALUES (?, ?, ?);

-- name: ListClaimLinks :many
SELECT url FROM rw_claim_links WHERE claim_id = ? ORDER BY sort_order, id;

-- name: InsertClaimEvent :exec
INSERT INTO rw_claim_events (claim_id, type, actor_email, actor_name, at) VALUES (?, ?, ?, ?, ?);

-- name: ListClaimEvents :many
SELECT type, actor_email, actor_name, at FROM rw_claim_events WHERE claim_id = ? ORDER BY id;

-- name: InsertEventKey :exec
-- The primary key (user, group, key, year) is what refuses a second claim for one hackathon (design §5.9).
INSERT INTO rw_claim_event_keys (user_email, event_group, event_key, year, claim_id) VALUES (?, ?, ?, ?, ?);

-- name: GetEventKeyHolder :one
-- The number of the claim that holds a hackathon name, for the refusal's message.
SELECT c.claim_no
FROM rw_claim_event_keys k
JOIN rw_claims c ON c.id = k.claim_id
WHERE k.user_email = ? AND k.event_group = ? AND k.event_key = ? AND k.year = ?;

-- name: DeleteEventKeyByClaim :exec
-- Frees the hackathon name a withdrawn claim held, so it can be claimed again (design §5.9).
DELETE FROM rw_claim_event_keys WHERE claim_id = ?;
