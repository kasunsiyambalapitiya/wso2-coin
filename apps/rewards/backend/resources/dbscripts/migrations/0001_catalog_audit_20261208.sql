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

-- Rewards database update: the catalog audit (PR #64; Go migration 0003_rewards_catalog_audit.sql).
--
-- For a database created from an earlier schema.sql, or updated by the earlier files of this folder: run the files
-- of dbscripts/migrations that rw_applied_migrations does not list yet, in the order of their numbers, each once,
-- as the schema owner against the Rewards database, before deploying the service version that ships this change.
-- That version refuses to start until the Go migration above is recorded in rw_applied_migrations, which the last
-- statement of this file does. Use the mysql client, and not with --force: with it, a failed statement would be
-- followed by the tracking row. If a run stops halfway, run the file again: it is safe to replay.
-- A new database does not need this file: schema.sql already contains it.

SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;
SET time_zone = '+00:00';

-- Rewards schema, milestone 2: the catalog audit. Every write a catalog manager makes to a category, a sub-category
-- or an activity adds one row, in the transaction of the write, so a change exists exactly when its audit row does.
-- The number of an item's rows is its version (plan's call 4): an edit names the version it read and is refused when
-- another has written since, and a seeded item has no row and so is at version 0. That needs no column on the three
-- catalog tables, which this milestone does not alter. This file only adds a table (CREATE TABLE IF NOT EXISTS, so a
-- run stopped halfway can be replayed in full); 0001 and 0002 are never edited.
-- There is no foreign key: the row outlives the item it describes, which a delete removes. entity_id is the slug of
-- the item, ASCII and compared byte for byte, and entity_type tells a category from a sub-category of the same slug.
-- action is created, updated, moved_up, moved_down, retired, restored or deleted, and ck_catalog_audit_action refuses
-- any other word (the column compares byte for byte, so a capital is another word). before_json and after_json hold
-- the item's editable fields, active and sort_order as they were and as they became (NULL before a create and after a
-- delete, which ck_catalog_audit_before_json and ck_catalog_audit_after_json hold to: before is NULL exactly for a
-- create, after exactly for a delete); they are database data for the people who manage the catalog, never log output.
-- actor_email compares byte for byte like every stored email (utf8mb4_0900_bin, NO PAD) and is stored lower-cased,
-- which ck_catalog_audit_actor_email_lower enforces.
-- idx_catalog_audit_entity serves the item's version (a count) and its history. The list of every change, newest first,
-- reads the primary key backwards (id orders it, not at), so the table has no index on the time.

CREATE TABLE IF NOT EXISTS rw_catalog_audit (
    id          BIGINT       NOT NULL AUTO_INCREMENT,
    entity_type ENUM('CATEGORY','SUBCATEGORY','ACTIVITY') NOT NULL,
    entity_id   VARCHAR(64)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    action      VARCHAR(20)  CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    actor_email VARCHAR(320) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL,
    actor_name  VARCHAR(200) NULL,
    at          DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    before_json JSON         NULL,
    after_json  JSON         NULL,
    PRIMARY KEY (id),
    KEY idx_catalog_audit_entity (entity_type, entity_id, id),
    CONSTRAINT ck_catalog_audit_actor_email_lower CHECK (actor_email = LOWER(actor_email)),
    CONSTRAINT ck_catalog_audit_action CHECK (action IN ('created','updated','moved_up','moved_down','retired','restored','deleted')),
    CONSTRAINT ck_catalog_audit_before_json CHECK ((before_json IS NULL) = (action = 'created')),
    CONSTRAINT ck_catalog_audit_after_json CHECK ((after_json IS NULL) = (action = 'deleted'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0003_rewards_catalog_audit.sql');
