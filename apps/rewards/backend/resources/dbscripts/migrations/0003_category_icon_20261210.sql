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

-- Rewards database update: category icons (the category icons PR; Go migration 0005_rewards_category_icon.sql).
--
-- For a database created from an earlier schema.sql, or updated by the earlier files of this folder: run the files
-- of dbscripts/migrations that rw_applied_migrations does not list yet, in the order of their numbers, each once,
-- as the schema owner against the Rewards database, before deploying the service version that ships this change.
-- That version refuses to start until the Go migration above is recorded in rw_applied_migrations, which the last
-- statement of this file does. Use the mysql client, and not with --force: with it, a failed statement would be
-- followed by the tracking row.
-- This file is NOT safe to run twice as a whole: its ALTER TABLE adds a column, and adding it again is error 1060
-- (Duplicate column name 'icon'). MySQL applies the ALTER TABLE whole or not at all. If a run stops with an error:
-- - error 1060 at the ALTER TABLE: an earlier run already added the column. Check that SHOW CREATE TABLE
--   rw_categories shows `icon` varchar(64) CHARACTER SET ascii COLLATE ascii_bin DEFAULT NULL right after `caption`,
--   then run only the last statement of this file, the INSERT IGNORE INTO rw_applied_migrations.
-- - any other error at the ALTER TABLE: nothing was changed; fix the cause and run the whole file again.
-- - an error at the INSERT IGNORE: the column is there; fix the cause and run only that statement.
-- A new database does not need this file: schema.sql already contains it.

SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;
SET time_zone = '+00:00';

-- Rewards schema: a category's icon. A catalog manager may give a category a small icon, which the webapp draws by
-- its name (a Lucide icon name, such as graduation-cap); the list of icons lives in the webapp, so this column holds a
-- name only and the code checks its form (lower-case letters and digits split by single hyphens, 1 to 64 characters),
-- never a list. NULL is no icon: the webapp shows its default. There is no default and no backfill, so every existing
-- category, the seeded ones included, starts with none. ASCII compared byte for byte, like the catalog ids.
-- This is the first change to a table of 0001, which stays as it was applied; 0001 to 0004 are never edited.
-- It is one ALTER TABLE, which MySQL 8 applies whole or not at all, but it cannot be run twice: a second ADD COLUMN is
-- error 1060 (duplicate column name). So a run stopped after it and before the migrator recorded this file leaves
-- the column and no record, and the next make migrate stops at this file with error 1060. Then check that
-- SHOW CREATE TABLE rw_categories has the icon column as below, record the file by hand with
-- INSERT INTO rw_applied_migrations (filename) VALUES ('0005_rewards_category_icon.sql');
-- and run make migrate again.

ALTER TABLE rw_categories
    ADD COLUMN icon VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER caption;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0005_rewards_category_icon.sql');
