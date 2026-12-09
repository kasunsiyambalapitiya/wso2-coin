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
