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

-- Catalog management: the whole catalog for the manager's screen, and the writes that create, edit, order, retire,
-- restore and delete its items. Every write runs in one transaction. Its locks are taken in this order and a write
-- skips a step it has no use for (catalog_admin_lock.go): the database's category lock (a MySQL user lock, not a row;
-- for a write to the set of categories), then the parent's row, then the siblings (a move locks them all), then the
-- item's own row. Then it counts the item's audit rows (its version), writes and audits.

-- name: AdminListCategories :many
-- Every category, retired ones too, in shelf order, with its icon (NULL for none: no rw_category_icons row).
SELECT c.id, c.name, c.caption, ci.icon, c.active
FROM rw_categories c
LEFT JOIN rw_category_icons ci ON ci.category_id = c.id
ORDER BY c.sort_order, c.id;

-- name: AdminListSubcategories :many
-- Every sub-category in shelf order; the caller groups them by category, which keeps each category's own order.
SELECT id, category_id, name, active FROM rw_subcategories ORDER BY sort_order, id;

-- name: AdminListActivities :many
-- Every activity in shelf order; the caller groups them by sub-category.
SELECT id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, active
FROM rw_activities ORDER BY sort_order, id;

-- name: CountAuditsByItem :many
-- The version of every item that has one: its number of audit rows. An item with no row is at version 0.
SELECT entity_type, entity_id, COUNT(*) AS versions FROM rw_catalog_audit GROUP BY entity_type, entity_id;

-- name: ListCatalogAudit :many
-- The audit rows, newest first, of one item (entity_type and entity_id), of one kind (entity_type) or of the whole
-- catalog (neither). id orders them, not at: two writes of one item are serial under its row lock, so their ids
-- run in the order they were applied, while their times are the store's clock at the start of each try.
SELECT id, entity_type, entity_id, action, actor_email, actor_name, at, before_json, after_json
FROM rw_catalog_audit
WHERE (sqlc.narg(entity_type) IS NULL OR entity_type = sqlc.narg(entity_type))
  AND (sqlc.narg(entity_id) IS NULL OR entity_id = sqlc.narg(entity_id))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountCatalogAudit :one
-- The size of ListCatalogAudit before paging.
SELECT COUNT(*) FROM rw_catalog_audit
WHERE (sqlc.narg(entity_type) IS NULL OR entity_type = sqlc.narg(entity_type))
  AND (sqlc.narg(entity_id) IS NULL OR entity_id = sqlc.narg(entity_id));

-- name: ListClaimedActivityIDs :many
-- The activities some claim ever used, which a delete refuses.
SELECT DISTINCT activity_id FROM rw_claims;

-- name: IsActivityClaimed :one
SELECT EXISTS (SELECT 1 FROM rw_claims WHERE activity_id = sqlc.arg(activity_id)) AS claimed;

-- name: CountAudits :one
-- The version of one item. Read under the item's row lock, which a writer keeps until its audit row is committed.
SELECT COUNT(*) FROM rw_catalog_audit WHERE entity_type = sqlc.arg(entity_type) AND entity_id = sqlc.arg(entity_id);

-- name: InsertCatalogAudit :exec
-- before_json is NULL for a create and after_json for a delete. at is the store's clock, always passed: the
-- column's default is the database's clock, which a test cannot pin.
INSERT INTO rw_catalog_audit (entity_type, entity_id, action, actor_email, actor_name, at, before_json, after_json)
VALUES (sqlc.arg(entity_type), sqlc.arg(entity_id), sqlc.arg(action), sqlc.arg(actor_email), sqlc.arg(actor_name),
    sqlc.arg(at), sqlc.arg(before_json), sqlc.arg(after_json));

-- name: LockCategory :one
-- The category's row, locked, with its icon (NULL for none). Only the category's row is locked (OF c), so the service
-- needs no UPDATE or DELETE on rw_category_icons for a write that does not change an icon. The icon is a plain read,
-- made once the row lock is held (READ COMMITTED), and it stays as read until commit: every write of an icon row holds
-- the category's row lock first.
SELECT c.id, c.name, c.caption, c.sort_order, c.active, ci.icon
FROM rw_categories c
LEFT JOIN rw_category_icons ci ON ci.category_id = c.id
WHERE c.id = sqlc.arg(id)
FOR UPDATE OF c;

-- name: LockSubcategory :one
SELECT id, category_id, name, sort_order, active FROM rw_subcategories WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: LockActivity :one
SELECT id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active
FROM rw_activities WHERE id = sqlc.arg(id) FOR UPDATE;

-- name: NextCategoryOrder :one
SELECT CAST(COALESCE(MAX(sort_order), 0) + 1 AS SIGNED) AS next_order FROM rw_categories;

-- name: NextSubcategoryOrder :one
SELECT CAST(COALESCE(MAX(sort_order), 0) + 1 AS SIGNED) AS next_order FROM rw_subcategories
WHERE category_id = sqlc.arg(category_id);

-- name: NextActivityOrder :one
SELECT CAST(COALESCE(MAX(sort_order), 0) + 1 AS SIGNED) AS next_order FROM rw_activities
WHERE subcategory_id = sqlc.arg(subcategory_id);

-- name: InsertCategory :exec
-- A new row is active; a duplicate id is told apart by its key (PRIMARY) and the caller tries the next slug.
INSERT INTO rw_categories (id, name, caption, sort_order) VALUES (sqlc.arg(id), sqlc.arg(name), sqlc.arg(caption), sqlc.arg(sort_order));

-- name: InsertSubcategory :exec
INSERT INTO rw_subcategories (id, category_id, name, sort_order)
VALUES (sqlc.arg(id), sqlc.arg(category_id), sqlc.arg(name), sqlc.arg(sort_order));

-- name: InsertActivity :exec
-- automatic stays FALSE (its column default): an automatic activity is never made through the catalog.
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, sort_order)
VALUES (sqlc.arg(id), sqlc.arg(subcategory_id), sqlc.arg(name), sqlc.arg(hint), sqlc.arg(coins), sqlc.arg(max_per_year),
    sqlc.arg(limit_text), sqlc.arg(approver), sqlc.arg(event_group), sqlc.arg(sort_order));

-- name: UpdateCategoryFields :exec
UPDATE rw_categories SET name = sqlc.arg(name), caption = sqlc.arg(caption) WHERE id = sqlc.arg(id);

-- name: SetCategoryIcon :exec
-- Gives a category its icon, or another one: the category's one row, made or replaced. Only under the category's row
-- lock (a create holds its new row). The value is named once and repeated by name, as in UpsertCategory.
INSERT INTO rw_category_icons (category_id, icon) VALUES (sqlc.arg(category_id), sqlc.arg(icon))
ON DUPLICATE KEY UPDATE icon = sqlc.arg(icon);

-- name: DeleteCategoryIcon :exec
-- Takes a category's icon away (no row is no icon): an edit with icon null. Only under the category's row lock. A
-- category's delete needs no call: fk_category_icons_category cascades.
DELETE FROM rw_category_icons WHERE category_id = sqlc.arg(category_id);

-- name: UpdateSubcategoryFields :exec
UPDATE rw_subcategories SET name = sqlc.arg(name) WHERE id = sqlc.arg(id);

-- name: UpdateActivityFields :exec
-- Never touches automatic, active or the place: an edit changes the editable fields only.
UPDATE rw_activities SET name = sqlc.arg(name), hint = sqlc.arg(hint), coins = sqlc.arg(coins),
    max_per_year = sqlc.arg(max_per_year), limit_text = sqlc.arg(limit_text), approver = sqlc.arg(approver),
    event_group = sqlc.arg(event_group)
WHERE id = sqlc.arg(id);

-- name: GetSubcategoryParent :one
-- The parent of an item never changes, so this read needs no lock.
SELECT category_id FROM rw_subcategories WHERE id = sqlc.arg(id);

-- name: GetActivityParent :one
SELECT subcategory_id FROM rw_activities WHERE id = sqlc.arg(id);

-- name: LockCategoryOrder :many
-- Every category, locked, in shelf order (a move's sibling set: categories have no parent). active tells a move which
-- siblings an active item may swap with.
SELECT id, sort_order, active FROM rw_categories ORDER BY sort_order, id FOR UPDATE;

-- name: LockSubcategoryOrder :many
SELECT id, sort_order, active FROM rw_subcategories WHERE category_id = sqlc.arg(category_id) ORDER BY sort_order, id FOR UPDATE;

-- name: LockActivityOrder :many
SELECT id, sort_order, active FROM rw_activities WHERE subcategory_id = sqlc.arg(subcategory_id) ORDER BY sort_order, id FOR UPDATE;

-- name: SetCategoryOrder :exec
UPDATE rw_categories SET sort_order = sqlc.arg(sort_order) WHERE id = sqlc.arg(id);

-- name: SetSubcategoryOrder :exec
UPDATE rw_subcategories SET sort_order = sqlc.arg(sort_order) WHERE id = sqlc.arg(id);

-- name: SetActivityOrder :exec
UPDATE rw_activities SET sort_order = sqlc.arg(sort_order) WHERE id = sqlc.arg(id);

-- name: SetCategoryActive :exec
UPDATE rw_categories SET active = sqlc.arg(active) WHERE id = sqlc.arg(id);

-- name: SetSubcategoryActive :exec
UPDATE rw_subcategories SET active = sqlc.arg(active) WHERE id = sqlc.arg(id);

-- name: SetActivityActive :exec
UPDATE rw_activities SET active = sqlc.arg(active) WHERE id = sqlc.arg(id);

-- name: CategoryHasSubcategories :one
-- Whether a category has any sub-category, retired ones too (a delete needs none). Read under the category's row
-- lock, which every write that adds, restores or removes a child of it takes first.
SELECT EXISTS (SELECT 1 FROM rw_subcategories WHERE category_id = sqlc.arg(category_id)) AS has_children;

-- name: CategoryHasActiveSubcategories :one
-- A retire needs none.
SELECT EXISTS (SELECT 1 FROM rw_subcategories WHERE category_id = sqlc.arg(category_id) AND active) AS has_children;

-- name: SubcategoryHasActivities :one
SELECT EXISTS (SELECT 1 FROM rw_activities WHERE subcategory_id = sqlc.arg(subcategory_id)) AS has_children;

-- name: SubcategoryHasActiveActivities :one
SELECT EXISTS (SELECT 1 FROM rw_activities WHERE subcategory_id = sqlc.arg(subcategory_id) AND active) AS has_children;

-- name: DeleteCategory :exec
-- Only a category with no sub-category (the caller has checked under the row lock); the foreign key refuses any other.
-- Its icon row, if any, goes with it (fk_category_icons_category is ON DELETE CASCADE).
DELETE FROM rw_categories WHERE id = sqlc.arg(id);

-- name: DeleteSubcategory :exec
DELETE FROM rw_subcategories WHERE id = sqlc.arg(id);

-- name: DeleteActivity :exec
-- Only an activity no claim used (the caller has checked under the row lock); the foreign key refuses any other.
DELETE FROM rw_activities WHERE id = sqlc.arg(id);
