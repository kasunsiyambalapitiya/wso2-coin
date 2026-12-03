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

-- Yearly limits (backend-spec §8.3): rw_claim_quota is the single count of waiting and approved claims per user,
-- activity and year of the date completed. It changes only in the transaction that changes a claim's state.

-- name: EnsureQuota :exec
-- Makes sure the row exists and locks it. ON DUPLICATE KEY UPDATE, not INSERT IGNORE: IGNORE would also turn
-- other errors (a foreign key, a CHECK) into warnings.
INSERT INTO rw_claim_quota (user_email, activity_id, year, used) VALUES (?, ?, ?, 0)
ON DUPLICATE KEY UPDATE used = used;

-- name: TakeQuotaSlot :execrows
-- One row when a slot was free and is now taken; none when the limit is used. The single conditional UPDATE is
-- what stops two parallel claims taking the last slot.
UPDATE rw_claim_quota SET used = used + 1
WHERE user_email = sqlc.arg(user_email) AND activity_id = sqlc.arg(activity_id) AND year = sqlc.arg(year)
  AND used < sqlc.arg(max_per_year);

-- name: ReleaseQuotaSlot :execrows
-- Gives a slot back. One row when there was one to give back; none when the count is already 0, which the
-- guard keeps from going below it (ck_claim_quota_used).
UPDATE rw_claim_quota SET used = used - 1
WHERE user_email = sqlc.arg(user_email) AND activity_id = sqlc.arg(activity_id) AND year = sqlc.arg(year)
  AND used > 0;

-- name: ListLimits :many
-- Every active limited activity, in shelf order, with what the user has used in the year (NULL: nothing sent).
SELECT a.id AS activity_id, a.max_per_year, q.used
FROM rw_activities a
JOIN rw_subcategories s ON s.id = a.subcategory_id AND s.active
JOIN rw_categories c ON c.id = s.category_id AND c.active
LEFT JOIN rw_claim_quota q ON q.activity_id = a.id AND q.user_email = sqlc.arg(user_email) AND q.year = sqlc.arg(year)
WHERE a.active AND a.max_per_year IS NOT NULL
ORDER BY c.sort_order, c.id, s.sort_order, s.id, a.sort_order, a.id;
