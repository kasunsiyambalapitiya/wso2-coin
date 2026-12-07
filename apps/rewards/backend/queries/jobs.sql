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

-- Background job state (backend-spec §9): when each job last ran and how it ended.

-- name: GetJobState :one
SELECT job, job_cursor, last_run_at, last_status FROM rw_job_state WHERE job = ?;

-- name: SaveJobState :exec
INSERT INTO rw_job_state (job, job_cursor, last_run_at, last_status) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE job_cursor = VALUES(job_cursor), last_run_at = VALUES(last_run_at),
    last_status = VALUES(last_status);
