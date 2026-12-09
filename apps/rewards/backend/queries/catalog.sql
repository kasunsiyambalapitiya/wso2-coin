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

-- Catalog: categories, sub-categories and activities. Read by GET /catalog and by the claim flow; filled once by
-- cmd/seed through the repository's SeedCatalog, then written by the catalog managers (catalog_admin.sql).

-- name: ListCatalogRows :many
-- Every active activity under an active sub-category under an active category, in shelf order. A category
-- or sub-category with no active activity has no row, so the catalog never shows an empty shelf. category_icon is
-- NULL for a category with no icon (no rw_category_icons row).
SELECT c.id AS category_id, c.name AS category_name, c.caption AS category_caption, ci.icon AS category_icon,
       s.id AS subcategory_id, s.name AS subcategory_name,
       a.id, a.name, a.hint, a.coins, a.max_per_year, a.limit_text, a.approver, a.event_group, a.automatic, a.active
FROM rw_activities a
JOIN rw_subcategories s ON s.id = a.subcategory_id AND s.active
JOIN rw_categories c ON c.id = s.category_id AND c.active
LEFT JOIN rw_category_icons ci ON ci.category_id = c.id
WHERE a.active
ORDER BY c.sort_order, c.id, s.sort_order, s.id, a.sort_order, a.id;

-- name: GetActivity :one
-- One activity by slug, retired ones too: a claim sent before a retirement still points at it.
SELECT c.id AS category_id, c.name AS category_name, c.caption AS category_caption,
       s.id AS subcategory_id, s.name AS subcategory_name,
       a.id, a.name, a.hint, a.coins, a.max_per_year, a.limit_text, a.approver, a.event_group, a.automatic, a.active
FROM rw_activities a
JOIN rw_subcategories s ON s.id = a.subcategory_id
JOIN rw_categories c ON c.id = s.category_id
WHERE a.id = ?;

-- name: CatalogEverHadItems :one
-- Whether the catalog has, or ever had, an item: a category row, a retired one included, or a row of the catalog
-- audit, which outlives the item it describes (a delete leaves its rows). The seed fills only a catalog that never
-- had one: a seed over a catalog whose items were all deleted would give a new item the slug of a deleted one, and so
-- its history and a version above 0.
SELECT EXISTS (SELECT 1 FROM rw_categories) OR EXISTS (SELECT 1 FROM rw_catalog_audit) AS used;

-- name: UpsertCategory :exec
-- The upserts name each value once and repeat it by name in the UPDATE part, because VALUES() in an
-- ON DUPLICATE KEY UPDATE is deprecated and sqlc does not parse the row alias that replaces it.
INSERT INTO rw_categories (id, name, caption, sort_order, active)
VALUES (sqlc.arg(id), sqlc.arg(name), sqlc.arg(caption), sqlc.arg(sort_order), TRUE)
ON DUPLICATE KEY UPDATE name = sqlc.arg(name), caption = sqlc.arg(caption), sort_order = sqlc.arg(sort_order), active = TRUE;

-- name: UpsertSubcategory :exec
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
VALUES (sqlc.arg(id), sqlc.arg(category_id), sqlc.arg(name), sqlc.arg(sort_order), TRUE)
ON DUPLICATE KEY UPDATE category_id = sqlc.arg(category_id), name = sqlc.arg(name), sort_order = sqlc.arg(sort_order), active = TRUE;

-- name: UpsertActivity :exec
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group,
    automatic, sort_order, active)
VALUES (sqlc.arg(id), sqlc.arg(subcategory_id), sqlc.arg(name), sqlc.arg(hint), sqlc.arg(coins), sqlc.arg(max_per_year),
    sqlc.arg(limit_text), sqlc.arg(approver), sqlc.arg(event_group), sqlc.arg(automatic), sqlc.arg(sort_order), TRUE)
ON DUPLICATE KEY UPDATE subcategory_id = sqlc.arg(subcategory_id), name = sqlc.arg(name), hint = sqlc.arg(hint),
    coins = sqlc.arg(coins), max_per_year = sqlc.arg(max_per_year), limit_text = sqlc.arg(limit_text),
    approver = sqlc.arg(approver), event_group = sqlc.arg(event_group), automatic = sqlc.arg(automatic),
    sort_order = sqlc.arg(sort_order), active = TRUE;

-- name: RetireCategories :exec
-- Retires every active category whose slug is not in the list. Never deletes.
UPDATE rw_categories SET active = FALSE WHERE active AND id NOT IN (sqlc.slice('keep'));

-- name: RetireSubcategories :exec
UPDATE rw_subcategories SET active = FALSE WHERE active AND id NOT IN (sqlc.slice('keep'));

-- name: RetireActivities :exec
UPDATE rw_activities SET active = FALSE WHERE active AND id NOT IN (sqlc.slice('keep'));
