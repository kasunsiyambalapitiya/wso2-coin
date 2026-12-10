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
	"database/sql"
	"fmt"
	"math"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Activity is one claimable (or automatic) activity with the names of its shelf. Hint, LimitText and
// EventGroup are empty when the column is NULL; MaxPerYear is nil without a yearly limit.
type Activity struct {
	ID              string
	SubcategoryID   string
	CategoryID      string
	CategoryName    string
	SubcategoryName string
	Name            string
	Hint            string
	LimitText       string
	Coins           int
	MaxPerYear      *int
	Approver        catalog.Approver
	EventGroup      string
	Automatic       bool
	Active          bool
}

// SubcategoryTree is a sub-category with its active activities.
type SubcategoryTree struct {
	ID         string
	Name       string
	Activities []Activity
}

// CategoryTree is a category with its sub-categories. Icon is "" for none.
type CategoryTree struct {
	ID            string
	Name          string
	Caption       string
	Icon          string
	Subcategories []SubcategoryTree
}

func int16Ptr(n sql.NullInt16) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int16)
	return &v
}

func nullInt16(p *int) sql.NullInt16 {
	if p == nil {
		return sql.NullInt16{}
	}
	return sql.NullInt16{Int16: int16(*p), Valid: true} // #nosec G115 -- SyncCatalog and CheckActivity check 1..127 first
}

// Catalog returns every active category with its active sub-categories and activities, in shelf order
// (the seed's order, kept in sort_order). A category or sub-category with no active activity is left out.
func (s *Store) Catalog(ctx context.Context) ([]CategoryTree, error) {
	rows, err := s.q.ListCatalogRows(ctx)
	if err != nil {
		return nil, err
	}
	tree := []CategoryTree{}
	for _, r := range rows {
		if n := len(tree); n == 0 || tree[n-1].ID != r.CategoryID {
			tree = append(tree, CategoryTree{ID: r.CategoryID, Name: r.CategoryName, Caption: r.CategoryCaption, Icon: r.CategoryIcon.String})
		}
		c := &tree[len(tree)-1]
		if n := len(c.Subcategories); n == 0 || c.Subcategories[n-1].ID != r.SubcategoryID {
			c.Subcategories = append(c.Subcategories, SubcategoryTree{ID: r.SubcategoryID, Name: r.SubcategoryName})
		}
		sc := &c.Subcategories[len(c.Subcategories)-1]
		sc.Activities = append(sc.Activities, Activity{
			ID: r.ID, SubcategoryID: r.SubcategoryID, CategoryID: r.CategoryID, CategoryName: r.CategoryName,
			SubcategoryName: r.SubcategoryName, Name: r.Name, Hint: r.Hint.String, LimitText: r.LimitText.String,
			Coins: int(r.Coins), MaxPerYear: int16Ptr(r.MaxPerYear), Approver: catalog.Approver(r.Approver),
			EventGroup: r.EventGroup.String, Automatic: r.Automatic, Active: r.Active,
		})
	}
	return tree, nil
}

// Activity returns one activity by slug, retired ones too, so a claim sent before a retirement can still be
// read and old claims keep a row to point at. ErrNotFound when the slug does not exist.
func (s *Store) Activity(ctx context.Context, id string) (*Activity, error) {
	r, err := s.q.GetActivity(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	return &Activity{
		ID: r.ID, SubcategoryID: r.SubcategoryID, CategoryID: r.CategoryID, CategoryName: r.CategoryName,
		SubcategoryName: r.SubcategoryName, Name: r.Name, Hint: r.Hint.String, LimitText: r.LimitText.String,
		Coins: int(r.Coins), MaxPerYear: int16Ptr(r.MaxPerYear), Approver: catalog.Approver(r.Approver),
		EventGroup: r.EventGroup.String, Automatic: r.Automatic, Active: r.Active,
	}, nil
}

// SeedCategory, SeedSubcategory and SeedActivity are the rows cmd/seed writes. Their order in the lists is
// their shelf order. Automatic is not a field: an activity is automatic exactly when its approver is
// AUTOMATIC, which the schema also checks.
type (
	SeedCategory struct {
		ID, Name, Caption string
	}
	SeedSubcategory struct {
		ID, CategoryID, Name string
	}
	SeedActivity struct {
		ID, SubcategoryID, Name string
		Hint, LimitText         string // empty = none
		Coins                   int
		MaxPerYear              *int // nil = no yearly limit
		Approver                catalog.Approver
		EventGroup              string // empty = none
	}
)

// CatalogSeed is the whole catalog as one list per level.
type CatalogSeed struct {
	Categories    []SeedCategory
	Subcategories []SeedSubcategory
	Activities    []SeedActivity
}

// check refuses a seed that is empty, repeats a slug, points at a parent it does not list, or holds a value
// the schema would refuse, with a message that names the slug.
func (cs CatalogSeed) check() error {
	if len(cs.Categories) == 0 || len(cs.Subcategories) == 0 || len(cs.Activities) == 0 {
		return fmt.Errorf("catalog seed is empty: %d categories, %d sub-categories, %d activities",
			len(cs.Categories), len(cs.Subcategories), len(cs.Activities))
	}
	cats := map[string]bool{}
	for _, c := range cs.Categories {
		if c.ID == "" || c.Name == "" || cats[c.ID] {
			return fmt.Errorf("category %q: needs a unique slug and a name", c.ID)
		}
		cats[c.ID] = true
	}
	subs := map[string]bool{}
	for _, sc := range cs.Subcategories {
		if sc.ID == "" || sc.Name == "" || subs[sc.ID] {
			return fmt.Errorf("sub-category %q: needs a unique slug and a name", sc.ID)
		}
		if !cats[sc.CategoryID] {
			return fmt.Errorf("sub-category %q: category %q is not in the seed", sc.ID, sc.CategoryID)
		}
		subs[sc.ID] = true
	}
	acts := map[string]bool{}
	for _, a := range cs.Activities {
		switch {
		case a.ID == "" || a.Name == "" || acts[a.ID]:
			return fmt.Errorf("activity %q: needs a unique slug and a name", a.ID)
		case !subs[a.SubcategoryID]:
			return fmt.Errorf("activity %q: sub-category %q is not in the seed", a.ID, a.SubcategoryID)
		case a.Coins <= 0 || a.Coins > math.MaxInt32:
			return fmt.Errorf("activity %q: coins %d out of range", a.ID, a.Coins)
		case a.MaxPerYear != nil && (*a.MaxPerYear < 1 || *a.MaxPerYear > math.MaxInt8):
			return fmt.Errorf("activity %q: max per year %d out of range", a.ID, *a.MaxPerYear)
		case !a.Approver.Valid():
			return fmt.Errorf("activity %q: unknown approver %q", a.ID, a.Approver)
		}
		acts[a.ID] = true
	}
	return nil
}

// SyncCatalog makes the database hold exactly the seed's catalog, by slug, in one transaction: every listed
// row is inserted or updated (and set active), every row not listed is set inactive. It never deletes, so
// claims keep their activity, and a second run with the same seed changes no row. cmd/seed does not use it: it
// would undo a manager's edit (SeedCatalog).
func (s *Store) SyncCatalog(ctx context.Context, seed CatalogSeed) error {
	if err := seed.check(); err != nil {
		return err
	}
	return s.inTx(ctx, func(q *store.Queries) error { return syncCatalog(ctx, q, seed) })
}

// SeedCatalog loads the seed into a catalog that never had an item, and otherwise does nothing: from the day a
// manager can edit the catalog, a run of cmd/seed must not undo their work or retire what they added, and must not
// give a new item the slug of one a manager deleted (it would start with that item's audit history, at its
// version). The check and the writes (those of SyncCatalog) are one transaction, run under the database's category
// lock that every write to the set of categories takes (catalog_admin_lock.go), so a seed cannot read an empty
// catalog while a manager's create of the first category is under way and then seed over it; ErrCategorySetBusy when
// the lock is not free in time. A retired or manager-made category counts as a catalog, and so does an audit row,
// which outlives the item it describes: only a database with no category row and no catalog audit row is seeded. No
// audit row is written: a seeded item starts at version 0. seeded is false when the catalog was not new. An invalid
// seed is an error either way.
func (s *Store) SeedCatalog(ctx context.Context, seed CatalogSeed) (seeded bool, err error) {
	if err := seed.check(); err != nil {
		return false, err
	}
	err = s.withCategoryLock(ctx, func(conn *sql.Conn) error {
		return s.inTxOn(ctx, conn, func(q *store.Queries) error {
			seeded = false // inTx runs this again after a deadlock
			used, err := q.CatalogEverHadItems(ctx)
			if err != nil {
				return err
			}
			if used.Bool {
				return nil // it has, or had, an item: skip
			}
			if err := syncCatalog(ctx, q, seed); err != nil {
				return err
			}
			seeded = true
			return nil
		})
	})
	return seeded && err == nil, err
}

// syncCatalog is the writes of SyncCatalog and SeedCatalog, in the caller's transaction, for a seed that check
// accepted.
func syncCatalog(ctx context.Context, q *store.Queries, seed CatalogSeed) error {
	catIDs := make([]string, 0, len(seed.Categories))
	for i, c := range seed.Categories {
		catIDs = append(catIDs, c.ID)
		if err := q.UpsertCategory(ctx, store.UpsertCategoryParams{
			ID: c.ID, Name: c.Name, Caption: c.Caption, SortOrder: int32(i + 1), // #nosec G115 -- the seed has a few dozen rows
		}); err != nil {
			return fmt.Errorf("category %s: %w", c.ID, err)
		}
	}
	subIDs := make([]string, 0, len(seed.Subcategories))
	for i, sc := range seed.Subcategories {
		subIDs = append(subIDs, sc.ID)
		if err := q.UpsertSubcategory(ctx, store.UpsertSubcategoryParams{
			ID: sc.ID, CategoryID: sc.CategoryID, Name: sc.Name, SortOrder: int32(i + 1), // #nosec G115 -- as above
		}); err != nil {
			return fmt.Errorf("sub-category %s: %w", sc.ID, err)
		}
	}
	actIDs := make([]string, 0, len(seed.Activities))
	for i, a := range seed.Activities {
		actIDs = append(actIDs, a.ID)
		if err := q.UpsertActivity(ctx, store.UpsertActivityParams{
			ID: a.ID, SubcategoryID: a.SubcategoryID, Name: a.Name, Hint: nullStr(a.Hint),
			Coins: int32(a.Coins), MaxPerYear: nullInt16(a.MaxPerYear), LimitText: nullStr(a.LimitText), // #nosec G115 -- check() bounds coins
			Approver: store.ActivityApprover(a.Approver), EventGroup: nullStr(a.EventGroup),
			Automatic: a.Approver == catalog.ApproverAutomatic, SortOrder: int32(i + 1), // #nosec G115 -- as above
		}); err != nil {
			return fmt.Errorf("activity %s: %w", a.ID, err)
		}
	}
	if err := q.RetireActivities(ctx, actIDs); err != nil {
		return err
	}
	if err := q.RetireSubcategories(ctx, subIDs); err != nil {
		return err
	}
	return q.RetireCategories(ctx, catIDs)
}
