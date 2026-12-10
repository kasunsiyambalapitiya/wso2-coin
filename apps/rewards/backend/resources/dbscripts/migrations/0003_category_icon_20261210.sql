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

-- Rewards database update: category icons (PR #70; Go migration 0005_rewards_category_icon.sql).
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

-- Rewards schema: a category's icon. A catalog manager may give a category a small icon, which the webapp draws by
-- its name (a Lucide icon name, such as graduation-cap); the list of icons lives in the webapp, so the table holds a
-- name only and the code checks its form (lower-case letters and digits split by single hyphens, 1 to 64 characters),
-- never a list. The icons have a table of their own so that no M1 table is altered (the service's rule: sqlc does not
-- see a guarded ALTER, and a plain one cannot be replayed). There is a row only for a category that has an icon: no
-- row is no icon, and the webapp shows its default. Nothing is backfilled, so every existing category, the seeded
-- ones included, starts with none. A category's delete takes its row with it (ON DELETE CASCADE on
-- fk_category_icons_category), so a binary that knows no icons (after a rollback, or during a rolling deploy) can still
-- delete a category that has one. category_id and icon are ASCII compared byte for byte, like the catalog ids. This
-- file only adds a table (CREATE TABLE IF NOT EXISTS, so a run stopped halfway can be replayed in full); 0001 to 0004
-- are never edited.

CREATE TABLE IF NOT EXISTS rw_category_icons (
    category_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    icon        VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    PRIMARY KEY (category_id),
    CONSTRAINT fk_category_icons_category FOREIGN KEY (category_id) REFERENCES rw_categories (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0005_rewards_category_icon.sql');
