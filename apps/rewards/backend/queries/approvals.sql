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
