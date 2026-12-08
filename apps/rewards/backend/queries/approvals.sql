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

-- Approver queues and decisions (milestone 2).

-- name: IsNamedApprover :one
-- True when any claim names the address as its approver: a lead, or the organizer the employee picked. It runs
-- on every GET /users/me, so it only reads the leading column of idx_claims_approver_status_created.
SELECT EXISTS(SELECT 1 FROM rw_claims WHERE approver_email = ?) AS named;

-- name: RoutedQueue :many
-- The waiting claims routed to the caller, never their own, oldest first (created_at, then seq for the claims
-- of one instant). It is approvals.RoutedTo in SQL: a lead's or organizer's claim by the address on the claim; a
-- House claim by the caller's Houses; People Operations' own kind; and for People Operations a House claim of a
-- House that has no group. The repository always puts one id in grouped_houses (-1, no House), because NOT IN
-- an empty slice is NOT IN (NULL), which is never true. sqlc cannot rewrite a slice inside NOT COALESCE(...),
-- and one named argument cannot be compared with both a NULL column and a NOT NULL one, hence caller and
-- approver_email. Every list fills user_name from the SUBMITTED event, as the other claim reads do. s is the
-- claim's sub-category through its activity, with no active filter: a retired activity or sub-category stays in
-- the queue and its filters, because its claims still wait.
SELECT sqlc.embed(c), e.actor_name AS user_name
FROM rw_claims c
JOIN rw_activities a ON a.id = c.activity_id
JOIN rw_subcategories s ON s.id = a.subcategory_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE c.status = 'WAITING' AND c.user_email <> sqlc.arg(caller)
  AND (sqlc.narg(activity_id) IS NULL OR c.activity_id = sqlc.narg(activity_id))
  AND (sqlc.narg(category_id) IS NULL OR s.category_id = sqlc.narg(category_id))
  AND (   (c.approver_kind IN ('LEAD','ORGANIZER') AND c.approver_email = sqlc.arg(approver_email))
       OR (c.approver_kind = 'HOUSE_OR_PEOPLE_OPS' AND c.house_id IN (sqlc.slice('my_houses')))
       OR (c.approver_kind = 'PEOPLE_OPS' AND sqlc.arg(people_ops) = TRUE)
       OR (c.approver_kind = 'HOUSE_OR_PEOPLE_OPS' AND sqlc.arg(people_ops) = TRUE
           AND c.house_id NOT IN (sqlc.slice('grouped_houses'))))
ORDER BY c.created_at, c.seq
LIMIT ? OFFSET ?;

-- name: CountRoutedQueue :one
-- The size of RoutedQueue before paging. It carries the same FROM and WHERE; TestQueueMatchesRoutingRule and
-- the totals of TestQueueFiltersAndOrder keep the two equal.
SELECT COUNT(*)
FROM rw_claims c
JOIN rw_activities a ON a.id = c.activity_id
JOIN rw_subcategories s ON s.id = a.subcategory_id
WHERE c.status = 'WAITING' AND c.user_email <> sqlc.arg(caller)
  AND (sqlc.narg(activity_id) IS NULL OR c.activity_id = sqlc.narg(activity_id))
  AND (sqlc.narg(category_id) IS NULL OR s.category_id = sqlc.narg(category_id))
  AND (   (c.approver_kind IN ('LEAD','ORGANIZER') AND c.approver_email = sqlc.arg(approver_email))
       OR (c.approver_kind = 'HOUSE_OR_PEOPLE_OPS' AND c.house_id IN (sqlc.slice('my_houses')))
       OR (c.approver_kind = 'PEOPLE_OPS' AND sqlc.arg(people_ops) = TRUE)
       OR (c.approver_kind = 'HOUSE_OR_PEOPLE_OPS' AND sqlc.arg(people_ops) = TRUE
           AND c.house_id NOT IN (sqlc.slice('grouped_houses'))));

-- name: WaitingQueue :many
-- Every waiting claim but the caller's, whoever it is routed to, oldest first: People Operations' view of all.
SELECT sqlc.embed(c), e.actor_name AS user_name
FROM rw_claims c
JOIN rw_activities a ON a.id = c.activity_id
JOIN rw_subcategories s ON s.id = a.subcategory_id
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE c.status = 'WAITING' AND c.user_email <> sqlc.arg(caller)
  AND (sqlc.narg(activity_id) IS NULL OR c.activity_id = sqlc.narg(activity_id))
  AND (sqlc.narg(category_id) IS NULL OR s.category_id = sqlc.narg(category_id))
ORDER BY c.created_at, c.seq
LIMIT ? OFFSET ?;

-- name: CountWaitingQueue :one
-- The size of WaitingQueue before paging.
SELECT COUNT(*)
FROM rw_claims c
JOIN rw_activities a ON a.id = c.activity_id
JOIN rw_subcategories s ON s.id = a.subcategory_id
WHERE c.status = 'WAITING' AND c.user_email <> sqlc.arg(caller)
  AND (sqlc.narg(activity_id) IS NULL OR c.activity_id = sqlc.narg(activity_id))
  AND (sqlc.narg(category_id) IS NULL OR s.category_id = sqlc.narg(category_id));

-- name: DecidedByList :many
-- The claims the address decided, whatever the outcome, the newest decision first (seq for one instant).
SELECT sqlc.embed(c), e.actor_name AS user_name
FROM rw_claims c
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE c.decided_by_email = ?
ORDER BY c.decided_at DESC, c.seq DESC
LIMIT ? OFFSET ?;

-- name: CountDecidedBy :one
-- The size of DecidedByList before paging.
SELECT COUNT(*) FROM rw_claims WHERE decided_by_email = ?;

-- name: GetClaimForApproval :one
-- Anyone's claim by its number, for an approver. Whether the caller may see it is the service's to decide.
SELECT sqlc.embed(c), e.actor_name AS user_name
FROM rw_claims c
LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED'
WHERE c.claim_no = ?;

-- name: DecideClaim :execrows
-- The state change of a decision: one row when the claim was still WAITING at the version the decider read, none
-- when a parallel decision or withdrawal got there first. The status and decided_at go in one statement, as
-- ck_claims_decided wants. decided_at and updated_at are two named arguments, because the columns differ in
-- nullability (one shared name does not compile); the caller gives both the same instant, which also keeps the
-- update on the store's clock, as WithdrawClaim does. The reason is NULL for an approval.
UPDATE rw_claims SET status = sqlc.arg(status), decision_reason = sqlc.narg(reason), decided_by_email = sqlc.arg(decided_by_email),
    decided_by_name = sqlc.narg(decided_by_name), decided_at = sqlc.arg(decided_at), updated_at = sqlc.arg(updated_at),
    version = version + 1
WHERE id = sqlc.arg(id) AND status = 'WAITING' AND version = sqlc.arg(version);
