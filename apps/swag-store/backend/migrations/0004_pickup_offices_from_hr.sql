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

-- Pickup offices now come from the HR Entity: Fulfilment Ops pick them from HR's office list instead of typing
-- them in. hr_office_id is HR's office id (Office.id), unique so an office is picked once; offices added by hand
-- before this keep NULL until the HR office of the same name is picked, which links the office (SelectHROffice).
-- HR's id is the key now, so the unique key on the name goes: two HR offices may share a name. The default pickup
-- office is the one whose hr_office_id is the shopper's HR officeId, so the hand-kept HR location list
-- (hr_locations_json) is no longer used. A collection point left empty becomes 'Reception', the default for offices
-- picked from HR.
--
-- hr_locations_json stays, with an empty list as its default. make migrate runs before the new build goes out, and
-- the build before this one names the column in its office queries: it keeps reading and writing it, and this build,
-- which never names it, adds offices without it. A later migration drops it once this build runs everywhere.
--
-- Replay: the UPDATE changes nothing the second time. MySQL has no ADD COLUMN IF NOT EXISTS, so the ALTER is
-- prepared and runs only while hr_office_id is missing. It is one statement, and MySQL 8 DDL is atomic, so it is
-- applied in full or not at all. No stored row can fail it: it adds a nullable column, drops a unique key and
-- changes two defaults.
--
-- sqlc can't see inside the prepared string, so it reads the same ALTER from sqlc/0004_pickup_offices_from_hr.sql
-- (see sqlc.yaml). MySQL never runs that file.

UPDATE swag_pickup_offices SET collection_point = 'Reception' WHERE collection_point = '';

SET @swag_has_hr_office_id := (
    SELECT COUNT(*) FROM information_schema.columns
    WHERE table_schema = DATABASE() AND table_name = 'swag_pickup_offices' AND column_name = 'hr_office_id');
SET @swag_ddl := IF(@swag_has_hr_office_id = 0,
    'ALTER TABLE swag_pickup_offices
        ADD COLUMN hr_office_id INT NULL,
        ADD UNIQUE KEY pickup_offices_hr_office_uq (hr_office_id),
        DROP INDEX pickup_offices_name_uq,
        ALTER COLUMN collection_point SET DEFAULT ''Reception'',
        ALTER COLUMN hr_locations_json SET DEFAULT (JSON_ARRAY())',
    'DO 0');
PREPARE swag_stmt FROM @swag_ddl;
EXECUTE swag_stmt;
DEALLOCATE PREPARE swag_stmt;
