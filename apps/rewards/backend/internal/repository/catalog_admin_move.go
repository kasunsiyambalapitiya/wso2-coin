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
	"fmt"
	"slices"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// sibling is one row of a set of siblings, in shelf order.
type sibling struct {
	id        string
	sortOrder int32
	active    bool
}

// moveTarget is the index of the sibling that the one at `at` swaps places with, or -1 when there is none: the
// nearest one before it (up) or after it. An active item passes over the retired rows in its way (they are on the
// shelf only with "Show retired", so a click is one visible step); a retired item swaps with its neighbour, whatever
// that is.
func moveTarget(sibs []sibling, at int, up bool) int {
	step := 1
	if up {
		step = -1
	}
	for i := at + step; i >= 0 && i < len(sibs); i += step {
		if !sibs[at].active || sibs[i].active {
			return i
		}
	}
	return -1
}

// MoveCatalogItem swaps an item with a sibling: an active item with the nearest active one before it (up) or after
// it, so the retired rows between them keep their relative place; a retired item with the sibling next to it, which
// may be active (it is only on the screen with "Show retired"). It takes the locks of catalog_admin_lock.go and locks
// the whole sibling set, then renumbers it 1 … N in its current order before it swaps, so two moves at once cannot
// interleave and leave two items in one place. An item with no sibling to swap with (the first moved up, the last
// moved down, or an active one with only retired rows beyond it) changes nothing and writes no audit row: changed
// is false for it, true for a swap. A move names no version: it changes the place, which an edit does not carry.
// ErrAutomaticActivity for an AUTOMATIC activity, ErrNotFound for an unknown item.
//
// A move is audited on the moved item only (one moved_up or moved_down row). The renumbering of the siblings, the
// swap partner and every row whose place changes, an AUTOMATIC activity's included, is not a change to them: they get
// no audit row and their version does not change, since their name, fields and active flag are as they were and the
// place is the shelf's, not theirs. So when a delete left a gap, the moved item's own row can show the same place
// before and after.
func (s *Store) MoveCatalogItem(ctx context.Context, a Actor, k catalog.Kind, id string, up bool) (changed bool, err error) {
	err = s.catalogTxFor(ctx, k, a, func(w catalogWrite) error {
		changed = false // a transaction that deadlocks is run again from here
		sibs, err := w.lockSiblings(k, id)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(sibs, func(sb sibling) bool { return sb.id == id })
		if at < 0 {
			return ErrNotFound // deleted since the parent was read
		}
		before, err := w.snapshot(k, id)
		if err != nil {
			return err
		}
		if before.automatic {
			return ErrAutomaticActivity
		}
		action := actionMovedDown
		if up {
			action = actionMovedUp
		}
		to := moveTarget(sibs, at, up)
		if to < 0 {
			return nil // already at the edge
		}
		sibs[at], sibs[to] = sibs[to], sibs[at]
		for i, sb := range sibs {
			if want := int32(i + 1); sb.sortOrder != want { // #nosec G115 -- a shelf has a few dozen rows
				if err := w.setOrder(k, sb.id, want); err != nil {
					return err
				}
			}
		}
		after, err := w.snapshot(k, id)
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

// lockSiblings locks the sibling set of an item and returns it in shelf order. A sub-category or an activity is
// serialised on its parent row first (lockParent): the one lock every move and create under that parent takes, so
// the scan of the set that follows runs against rows nobody else is reordering (a locking scan of an index whose
// key columns are being changed by another transaction is not guaranteed to see every row after it waits). The set
// of categories has no parent row: the category lock (categorySetTx) serialises it, and its scan is in
// primary-key order (sort_order has no index), which no move changes.
func (w catalogWrite) lockSiblings(k catalog.Kind, id string) ([]sibling, error) {
	parent, err := w.lockParent(k, id)
	if err != nil {
		return nil, err
	}
	switch k {
	case catalog.KindCategory:
		rows, err := w.q.LockCategoryOrder(w.ctx)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockCategoryOrderRow) sibling { return sibling{r.ID, r.SortOrder, r.Active} }), nil
	case catalog.KindSubcategory:
		rows, err := w.q.LockSubcategoryOrder(w.ctx, parent.id)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockSubcategoryOrderRow) sibling { return sibling{r.ID, r.SortOrder, r.Active} }), nil
	case catalog.KindActivity:
		rows, err := w.q.LockActivityOrder(w.ctx, parent.id)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockActivityOrderRow) sibling { return sibling{r.ID, r.SortOrder, r.Active} }), nil
	}
	return nil, fmt.Errorf("unknown catalog kind %q", k)
}

func siblingsOf[R any](rows []R, f func(R) sibling) []sibling {
	out := make([]sibling, len(rows))
	for i, r := range rows {
		out[i] = f(r)
	}
	return out
}

// lockedItem is an item read under its row lock: its audit snapshot and the facts a write checks.
type lockedItem struct {
	snap              any
	active, automatic bool // automatic is only ever true for an activity
	hasIcon           bool // a category with a rw_category_icons row; false for the other kinds
}

// snapshot locks the item k, id (the last of the locks of catalog_admin_lock.go) and reads it. ErrNotFound when it
// is not there.
func (w catalogWrite) snapshot(k catalog.Kind, id string) (lockedItem, error) {
	switch k {
	case catalog.KindCategory:
		r, err := w.q.LockCategory(w.ctx, id)
		return lockedItem{snap: snapshotCategory(r), active: r.Active, hasIcon: r.Icon.Valid}, notFound(err)
	case catalog.KindSubcategory:
		r, err := w.q.LockSubcategory(w.ctx, id)
		return lockedItem{snap: snapshotSubcategory(r), active: r.Active}, notFound(err)
	default: // catalogTxFor has refused any other kind
		r, err := w.q.LockActivity(w.ctx, id)
		return lockedItem{snap: snapshotActivity(r), active: r.Active, automatic: r.Automatic}, notFound(err)
	}
}

// setOrder gives an item its place.
func (w catalogWrite) setOrder(k catalog.Kind, id string, order int32) error {
	switch k {
	case catalog.KindCategory:
		return w.q.SetCategoryOrder(w.ctx, store.SetCategoryOrderParams{ID: id, SortOrder: order})
	case catalog.KindSubcategory:
		return w.q.SetSubcategoryOrder(w.ctx, store.SetSubcategoryOrderParams{ID: id, SortOrder: order})
	default:
		return w.q.SetActivityOrder(w.ctx, store.SetActivityOrderParams{ID: id, SortOrder: order})
	}
}
