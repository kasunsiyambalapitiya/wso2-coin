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
    DROP INDEX pickup_offices_name_uq,
    ALTER COLUMN collection_point SET DEFAULT 'Reception',
    ALTER COLUMN hr_locations_json SET DEFAULT (JSON_ARRAY());

-- sqlc only, not MySQL: hr_locations_json stays in MySQL for the build before this one (see 0004), and this build
-- must never name it, so that a later migration can drop it while this build runs. sqlc writes out the columns of
-- each SELECT * when it generates, so the office queries would read the column if sqlc saw it. The migration that
-- drops the column: as a prepared string, it needs no copy in sqlc/, since this statement drops it already; as plain
-- DDL, sqlc reads it before this file (see sqlc.yaml), so it takes this DROP and the SET DEFAULT above out.
ALTER TABLE swag_pickup_offices DROP COLUMN hr_locations_json;
