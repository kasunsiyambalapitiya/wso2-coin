// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package repository

import (
	"context"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// RetireCatalogItem takes an item off the claim form and the limit list. Its row stays, so the claims sent for it
// keep their activity and stay in the queues, decidable. Any active activity can be retired, claimed or not; a
// category or sub-category with an active child is refused (ErrHasActiveChildren), so retire from the bottom up.
// version is the one the caller read. The answers, in the order they are decided: ErrNotFound for an unknown
// item, ErrAutomaticActivity for an AUTOMATIC activity, nil for an item that is retired already (whatever the
// version: a second click or a retry, with no audit row), then ErrVersionConflict for a stale version. The locks are
// those of catalog_admin_lock.go, the parent's first. changed is false for the retired item that stays retired (no
// audit row), true for a retirement.
func (s *Store) RetireCatalogItem(ctx context.Context, a Actor, k catalog.Kind, id string, version int) (changed bool, err error) {
	return s.retireOrRestore(ctx, a, k, id, version, false)
}

// RestoreCatalogItem puts a retired item back. Under a retired parent it is refused (ErrParentRetired), so restore
// from the top down. Its answers are the retire's, with an item that is active already as the no-op (changed false).
func (s *Store) RestoreCatalogItem(ctx context.Context, a Actor, k catalog.Kind, id string, version int) (changed bool, err error) {
	return s.retireOrRestore(ctx, a, k, id, version, true)
}

// retireOrRestore makes the item k, id active or retired in one catalog write: lock the parent, then the item;
// refuse an unknown item and an AUTOMATIC activity; stop if the item is as asked; check the version; check the
// parent (to restore) or the children (to retire), which no other write can change while their row locks are held;
// set the flag and audit it. changed is true only when the flag was set.
func (s *Store) retireOrRestore(ctx context.Context, a Actor, k catalog.Kind, id string, version int, active bool) (changed bool, err error) {
	action := actionRetired
	if active {
		action = actionRestored
	}
	err = s.catalogTxFor(ctx, k, a, func(w catalogWrite) error {
		changed = false // a transaction that deadlocks is run again from here
		parent, err := w.lockParent(k, id)
		if err != nil {
			return err
		}
		before, err := w.snapshot(k, id)
		if err != nil {
			return err
		}
		if before.automatic {
			return ErrAutomaticActivity
		}
		if before.active == active {
			return nil
		}
		if _, err := w.version(k, id, version); err != nil {
			return err
		}
		if active && k != catalog.KindCategory && !parent.active {
			return ErrParentRetired
		}
		if !active {
			if has, err := w.hasChildren(k, id, true); err != nil {
				return err
			} else if has {
				return ErrHasActiveChildren
			}
		}
		if err := w.setActive(k, id, active); err != nil {
			return err
		}
		after, err := w.snapshot(k, id) // the row as written; it is still locked
		if err != nil {
			return err
		}
		if err := w.audit(k, id, action, before.snap, after.snap); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

// DeleteCatalogItem removes an item for good: an activity no claim used (ErrInUse otherwise; the claims keep their
// activity through the foreign key, so one that was used can only be retired), or a category or sub-category with no
// child at all, a retired one included (ErrHasChildren otherwise). The claims are looked for while the activity's row
// is locked, and a claim is inserted only under a shared lock on that row (its foreign key), so a delete and the
// first claim at the same moment are serial: the claim exists and this is ErrInUse, or the row is gone and the send
// is ErrActivityInactive. The audit rows of the item stay, the delete one of them, so the version, their count,
// does not go back. The refusals and their order are the retire's, less the no-op: an item that is not there is
// ErrNotFound. A delete of any kind holds the category lock (ErrCategorySetBusy when it is not free in time), so no
// create takes the slug of the item while its delete is uncommitted (newSlug).
func (s *Store) DeleteCatalogItem(ctx context.Context, a Actor, k catalog.Kind, id string, version int) error {
	return s.slugTx(ctx, k, a, func(w catalogWrite) error {
		if _, err := w.lockParent(k, id); err != nil {
			return err
		}
		before, err := w.snapshot(k, id)
		if err != nil {
			return err
		}
		if before.automatic {
			return ErrAutomaticActivity
		}
		if _, err := w.version(k, id, version); err != nil {
			return err
		}
		if k == catalog.KindActivity {
			claimed, err := w.q.IsActivityClaimed(w.ctx, id)
			if err != nil {
				return err
			}
			if claimed {
				return ErrInUse
			}
		} else {
			has, err := w.hasChildren(k, id, false)
			if err != nil {
				return err
			}
			if has {
				return ErrHasChildren
			}
		}
		if err := w.deleteRow(k, id, before); err != nil {
			return err
		}
		return w.audit(k, id, actionDeleted, before.snap, nil)
	})
}

// hasChildren is whether the category or sub-category k, id has a sub-category or an activity under it: an active
// one only when activeOnly. An activity has no children.
func (w catalogWrite) hasChildren(k catalog.Kind, id string, activeOnly bool) (bool, error) {
	switch {
	case k == catalog.KindCategory && activeOnly:
		return w.q.CategoryHasActiveSubcategories(w.ctx, id)
	case k == catalog.KindCategory:
		return w.q.CategoryHasSubcategories(w.ctx, id)
	case k == catalog.KindSubcategory && activeOnly:
		return w.q.SubcategoryHasActiveActivities(w.ctx, id)
	case k == catalog.KindSubcategory:
		return w.q.SubcategoryHasActivities(w.ctx, id)
	}
	return false, nil
}

// setActive writes the active flag of a locked item.
func (w catalogWrite) setActive(k catalog.Kind, id string, active bool) error {
	switch k {
	case catalog.KindCategory:
		return w.q.SetCategoryActive(w.ctx, store.SetCategoryActiveParams{ID: id, Active: active})
	case catalog.KindSubcategory:
		return w.q.SetSubcategoryActive(w.ctx, store.SetSubcategoryActiveParams{ID: id, Active: active})
	default:
		return w.q.SetActivityActive(w.ctx, store.SetActivityActiveParams{ID: id, Active: active})
	}
}

// deleteRow removes a locked item that has nothing under it and no claim; item is what snapshot read of it. A
// category's icon row goes first, as its foreign key requires; a category with none makes no statement on
// rw_category_icons, so its delete needs only SELECT there (README, grants).
func (w catalogWrite) deleteRow(k catalog.Kind, id string, item lockedItem) error {
	switch k {
	case catalog.KindCategory:
		if item.hasIcon {
			if err := w.q.DeleteCategoryIcon(w.ctx, id); err != nil {
				return err
			}
		}
		return w.q.DeleteCategory(w.ctx, id)
	case catalog.KindSubcategory:
		return w.q.DeleteSubcategory(w.ctx, id)
	default:
		return w.q.DeleteActivity(w.ctx, id)
	}
}
