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

-- Read by sqlc only, after migrations/ (see sqlc.yaml); MySQL never runs it. 0004_pickup_offices_from_hr.sql runs
-- this ALTER as a prepared string, so that a replay skips it, and sqlc can't see inside that string.
ALTER TABLE swag_pickup_offices
    ADD COLUMN hr_office_id INT NULL,
    ADD UNIQUE KEY pickup_offices_hr_office_uq (hr_office_id),
    ALTER COLUMN collection_point SET DEFAULT 'Reception',
    DROP COLUMN hr_locations_json;
