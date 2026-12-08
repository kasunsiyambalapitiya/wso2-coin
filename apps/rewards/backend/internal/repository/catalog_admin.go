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
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Errors of the catalog writes. A *catalog.FieldError (a field the rules refuse) and ErrNotFound come back as
// they are.
var (
	// ErrVersionConflict: the item was written since the caller read it (409).
	ErrVersionConflict = errors.New("catalog item changed since it was read")
	// ErrParentRetired: the parent of a new item is retired (409 parent_retired).
	ErrParentRetired = errors.New("parent is retired")
	// ErrAutomaticActivity: AUTOMATIC activities are added by the system and refuse every write (409).
	ErrAutomaticActivity = errors.New("automatic activity is read-only")
)

// Actor is who makes a catalog write, for its audit row. The email is trimmed and lower-cased on the way in.
type Actor struct{ Email, Name string }

// AdminCategory, AdminSubcategory and AdminActivity are a catalog row as the manager sees it: retired rows too,
// with the version an edit must name. Version is the number of the item's audit rows, so a seeded item is at 0.
// The writes return an item without its children.
type (
	AdminCategory struct {
		ID, Name, Caption string
		Active            bool
		Version           int
		Subcategories     []AdminSubcategory
	}
	AdminSubcategory struct {
		ID, CategoryID, Name string
		Active               bool
		Version              int
		Activities           []AdminActivity
	}
	// AdminActivity's Claimed is whether a claim ever used the activity, which decides whether it can be deleted.
	AdminActivity struct {
		ID, SubcategoryID          string
		Fields                     catalog.ActivityFields
		Automatic, Active, Claimed bool
		Version                    int
	}
)

// The actions of an audit row (rw_catalog_audit.action).
const (
	actionCreated   = "created"
	actionUpdated   = "updated"
	actionMovedUp   = "moved_up"
	actionMovedDown = "moved_down"
)

// maxSlugTries is how many ids a create tries: the base, base-2 … base-20, then base-<hex> (plan's call 17).
const maxSlugTries = 21

// itemKey names one catalog item: a category and a sub-category may share a slug.
type itemKey struct {
	kind store.CatalogEntityType
	id   string
}

// AdminCatalog returns every category, sub-category and activity, retired ones too, in shelf order, with each
// item's version and whether an activity was ever claimed. The versions are read before the rows: a write that
// lands in between makes a row newer than its version, never older, so an edit made from this read can only be
// refused as stale, never overwrite a change it did not see.
func (s *Store) AdminCatalog(ctx context.Context) ([]AdminCategory, error) {
	counts, err := s.q.CountAuditsByItem(ctx)
	if err != nil {
		return nil, err
	}
	versions := make(map[itemKey]int, len(counts))
	for _, c := range counts {
		versions[itemKey{c.EntityType, c.EntityID}] = int(c.Versions)
	}
	cats, err := s.q.AdminListCategories(ctx)
	if err != nil {
		return nil, err
	}
	subs, err := s.q.AdminListSubcategories(ctx)
	if err != nil {
		return nil, err
	}
	acts, err := s.q.AdminListActivities(ctx)
	if err != nil {
		return nil, err
	}
	claimedIDs, err := s.q.ListClaimedActivityIDs(ctx)
	if err != nil {
		return nil, err
	}
	claimed := make(map[string]bool, len(claimedIDs))
	for _, id := range claimedIDs {
		claimed[id] = true
	}

	tree := make([]AdminCategory, 0, len(cats))
	catAt := make(map[string]int, len(cats))
	for _, c := range cats {
		catAt[c.ID] = len(tree)
		tree = append(tree, AdminCategory{
			ID: c.ID, Name: c.Name, Caption: c.Caption, Active: c.Active,
			Version: versions[itemKey{store.RwCatalogAuditEntityTypeCATEGORY, c.ID}],
		})
	}
	// The rows come in shelf order across the whole table, so each parent gets its children in its own order. A
	// row whose parent is not in the list was made after the parents were read; the next read has both.
	type subAt struct{ cat, sub int }
	subIdx := make(map[string]subAt, len(subs))
	for _, sc := range subs {
		ci, ok := catAt[sc.CategoryID]
		if !ok {
			continue
		}
		c := &tree[ci]
		subIdx[sc.ID] = subAt{ci, len(c.Subcategories)}
		c.Subcategories = append(c.Subcategories, AdminSubcategory{
			ID: sc.ID, CategoryID: sc.CategoryID, Name: sc.Name, Active: sc.Active,
			Version: versions[itemKey{store.RwCatalogAuditEntityTypeSUBCATEGORY, sc.ID}],
		})
	}
	for _, a := range acts {
		at, ok := subIdx[a.SubcategoryID]
		if !ok {
			continue
		}
		sc := &tree[at.cat].Subcategories[at.sub]
		sc.Activities = append(sc.Activities, AdminActivity{
			ID: a.ID, SubcategoryID: a.SubcategoryID,
			Fields:    activityFields(a.Name, a.Hint, a.LimitText, a.Coins, a.MaxPerYear, a.Approver, a.EventGroup),
			Automatic: a.Automatic, Active: a.Active, Claimed: claimed[a.ID],
			Version: versions[itemKey{store.RwCatalogAuditEntityTypeACTIVITY, a.ID}],
		})
	}
	return tree, nil
}

// activityFields is the editable part of an activity row.
func activityFields(name string, hint, limitText sql.NullString, coins int32, maxPerYear sql.NullInt16,
	approver store.ActivityApprover, eventGroup sql.NullString) catalog.ActivityFields {
	return catalog.ActivityFields{
		Name: name, Hint: hint.String, LimitText: limitText.String, Coins: int(coins), MaxPerYear: int16Ptr(maxPerYear),
		Approver: catalog.Approver(approver), Hackathon: eventGroup.Valid && eventGroup.String == catalog.HackathonGroup,
	}
}

// eventGroup is the event_group of an activity: the hackathon group, or NULL.
func eventGroup(hackathon bool) sql.NullString {
	if hackathon {
		return sql.NullString{String: catalog.HackathonGroup, Valid: true}
	}
	return sql.NullString{}
}

// catalogWrite is one catalog write's transaction: its queries, and the actor its audit row names.
type catalogWrite struct {
	ctx context.Context
	q   *store.Queries
	who Actor
}

// catalogTx runs fn as one catalog write, in the order every write keeps: lock the row (the parent too on a
// create), check the version, write, audit. fn must be safe to run again, as inTx retries it after a deadlock.
func (s *Store) catalogTx(ctx context.Context, a Actor, fn func(w catalogWrite) error) error {
	a.Email, a.Name = strings.ToLower(strings.TrimSpace(a.Email)), strings.TrimSpace(a.Name)
	if a.Email == "" {
		return errors.New("a catalog write needs an actor")
	}
	return s.inTx(ctx, func(q *store.Queries) error { return fn(catalogWrite{ctx: ctx, q: q, who: a}) })
}

// version counts the item's audit rows. It is read under the item's row lock, which every writer holds until its
// own audit row is committed, so the count is the version of the row the caller has locked. A count other than
// want is ErrVersionConflict.
func (w catalogWrite) version(k catalog.Kind, id string, want int) (int, error) {
	n, err := w.q.CountAudits(w.ctx, store.CountAuditsParams{EntityType: store.CatalogEntityType(k), EntityID: id})
	if err != nil {
		return 0, err
	}
	if n != int64(want) {
		return 0, ErrVersionConflict
	}
	return int(n), nil
}

// audit writes the audit row of the change. before is nil for a create; both are JSON-encoded.
func (w catalogWrite) audit(k catalog.Kind, id, action string, before, after any) error {
	b, err := auditJSON(before)
	if err != nil {
		return err
	}
	a, err := auditJSON(after)
	if err != nil {
		return err
	}
	return w.q.InsertCatalogAudit(w.ctx, store.InsertCatalogAuditParams{
		EntityType: store.CatalogEntityType(k), EntityID: id, Action: action,
		ActorEmail: w.who.Email, ActorName: nullStr(w.who.Name), BeforeJson: b, AfterJson: a,
	})
}

func auditJSON(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

// The audit row's before and after: the editable fields of the item, with active and sort_order. They are
// database data for the catalog managers; nothing here reaches a log.
type (
	categorySnapshot struct {
		Name      string `json:"name"`
		Caption   string `json:"caption"`
		Active    bool   `json:"active"`
		SortOrder int32  `json:"sortOrder"`
	}
	subcategorySnapshot struct {
		Name      string `json:"name"`
		Active    bool   `json:"active"`
		SortOrder int32  `json:"sortOrder"`
	}
	activitySnapshot struct {
		Name       string  `json:"name"`
		Hint       *string `json:"hint"`
		LimitText  *string `json:"limitText"`
		Coins      int32   `json:"coins"`
		MaxPerYear *int    `json:"maxPerYear"`
		Approver   string  `json:"approver"`
		Hackathon  bool    `json:"hackathon"`
		Active     bool    `json:"active"`
		SortOrder  int32   `json:"sortOrder"`
	}
)

func snapshotCategory(r store.Category) categorySnapshot {
	return categorySnapshot{Name: r.Name, Caption: r.Caption, Active: r.Active, SortOrder: r.SortOrder}
}

func snapshotSubcategory(r store.Subcategory) subcategorySnapshot {
	return subcategorySnapshot{Name: r.Name, Active: r.Active, SortOrder: r.SortOrder}
}

func snapshotActivity(r store.LockActivityRow) activitySnapshot {
	str := func(s sql.NullString) *string {
		if !s.Valid {
			return nil
		}
		return &s.String
	}
	return activitySnapshot{
		Name: r.Name, Hint: str(r.Hint), LimitText: str(r.LimitText), Coins: r.Coins, MaxPerYear: int16Ptr(r.MaxPerYear),
		Approver: string(r.Approver), Hackathon: r.EventGroup.Valid && r.EventGroup.String == catalog.HackathonGroup,
		Active: r.Active, SortOrder: r.SortOrder,
	}
}

// newSlug inserts a new item under the first free id: the name's slug, then slug-2 … slug-20, then slug-<8 hex>
// (catalog.SlugCandidate; a name with no Latin letter has <kind>-<8 hex> on every try). insert reports a taken id
// as a duplicate of the primary key, told apart by index name, and the next candidate is tried; any other error
// ends it. The failed insert leaves the transaction usable.
func newSlug(k catalog.Kind, name string, insert func(id string) error) (string, error) {
	base := catalog.Slug(name)
	for n := 1; n <= maxSlugTries; n++ {
		id := catalog.SlugCandidate(base, k, n, randomHex())
		err := insert(id)
		if duplicateKey(err) == keyPrimary {
			continue
		}
		return id, err
	}
	return "", fmt.Errorf("no free id for a new %s after %d tries", strings.ToLower(string(k)), maxSlugTries)
}

// randomHex is 8 lower-case hex characters, the suffix of a slug that is past -20.
func randomHex() string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails: Go 1.24 made it crash the program instead
	return hex.EncodeToString(b[:])
}

// CreateCategory adds a category at the end of the shelf. Its id is the slug of its name.
func (s *Store) CreateCategory(ctx context.Context, a Actor, f catalog.CategoryFields) (*AdminCategory, error) {
	f, err := catalog.CheckCategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminCategory
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		// Categories have no parent row to serialise on, so a create locks the whole set, as a move does: two
		// creates then cannot both take the same place. (With no category yet, there is nothing to lock, and two
		// first creates may share place 1; the order of ties is by id, and the first move numbers them 1 … N.)
		if _, err := w.q.LockCategoryOrder(w.ctx); err != nil {
			return err
		}
		order, err := w.q.NextCategoryOrder(w.ctx)
		if err != nil {
			return err
		}
		id, err := newSlug(catalog.KindCategory, f.Name, func(id string) error {
			return w.q.InsertCategory(w.ctx, store.InsertCategoryParams{
				ID: id, Name: f.Name, Caption: f.Caption, SortOrder: int32(order), // #nosec G115 -- a shelf has a few dozen rows
			})
		})
		if err != nil {
			return err
		}
		row, err := w.q.LockCategory(w.ctx, id)
		if err != nil {
			return err
		}
		version, err := w.created(catalog.KindCategory, id, snapshotCategory(row))
		if err != nil {
			return err
		}
		out = &AdminCategory{ID: row.ID, Name: row.Name, Caption: row.Caption, Active: row.Active, Version: version}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// created writes the `created` audit row of a new item and returns its version, which is 1 unless an earlier item
// of the same slug was deleted and left its rows behind.
func (w catalogWrite) created(k catalog.Kind, id string, after any) (int, error) {
	if err := w.audit(k, id, actionCreated, nil, after); err != nil {
		return 0, err
	}
	n, err := w.q.CountAudits(w.ctx, store.CountAuditsParams{EntityType: store.CatalogEntityType(k), EntityID: id})
	return int(n), err
}

// UpdateCategory replaces a category's editable fields. version is the one the caller read (AdminCategory.Version);
// another write since then is ErrVersionConflict.
func (s *Store) UpdateCategory(ctx context.Context, a Actor, id string, version int, f catalog.CategoryFields) (*AdminCategory, error) {
	f, err := catalog.CheckCategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminCategory
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		row, err := w.q.LockCategory(w.ctx, id)
		if err != nil {
			return notFound(err)
		}
		n, err := w.version(catalog.KindCategory, id, version)
		if err != nil {
			return err
		}
		if err := w.q.UpdateCategoryFields(w.ctx, store.UpdateCategoryFieldsParams{ID: id, Name: f.Name, Caption: f.Caption}); err != nil {
			return err
		}
		after, err := w.q.LockCategory(w.ctx, id) // the row as written; it is still locked
		if err != nil {
			return err
		}
		if err := w.audit(catalog.KindCategory, id, actionUpdated, snapshotCategory(row), snapshotCategory(after)); err != nil {
			return err
		}
		out = &AdminCategory{ID: after.ID, Name: after.Name, Caption: after.Caption, Active: after.Active, Version: n + 1}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateSubcategory adds a sub-category at the end of its category. ErrNotFound for an unknown category,
// ErrParentRetired for a retired one.
func (s *Store) CreateSubcategory(ctx context.Context, a Actor, categoryID string, f catalog.SubcategoryFields) (*AdminSubcategory, error) {
	f, err := catalog.CheckSubcategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminSubcategory
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		parent, err := w.q.LockCategory(w.ctx, categoryID)
		if err != nil {
			return notFound(err)
		}
		if !parent.Active {
			return ErrParentRetired
		}
		order, err := w.q.NextSubcategoryOrder(w.ctx, categoryID)
		if err != nil {
			return err
		}
		id, err := newSlug(catalog.KindSubcategory, f.Name, func(id string) error {
			return w.q.InsertSubcategory(w.ctx, store.InsertSubcategoryParams{
				ID: id, CategoryID: categoryID, Name: f.Name, SortOrder: int32(order), // #nosec G115 -- as above
			})
		})
		if err != nil {
			return err
		}
		row, err := w.q.LockSubcategory(w.ctx, id)
		if err != nil {
			return err
		}
		version, err := w.created(catalog.KindSubcategory, id, snapshotSubcategory(row))
		if err != nil {
			return err
		}
		out = &AdminSubcategory{ID: row.ID, CategoryID: row.CategoryID, Name: row.Name, Active: row.Active, Version: version}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateSubcategory replaces a sub-category's name; its category never changes.
func (s *Store) UpdateSubcategory(ctx context.Context, a Actor, id string, version int, f catalog.SubcategoryFields) (*AdminSubcategory, error) {
	f, err := catalog.CheckSubcategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminSubcategory
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		row, err := w.q.LockSubcategory(w.ctx, id)
		if err != nil {
			return notFound(err)
		}
		n, err := w.version(catalog.KindSubcategory, id, version)
		if err != nil {
			return err
		}
		if err := w.q.UpdateSubcategoryFields(w.ctx, store.UpdateSubcategoryFieldsParams{ID: id, Name: f.Name}); err != nil {
			return err
		}
		after, err := w.q.LockSubcategory(w.ctx, id)
		if err != nil {
			return err
		}
		if err := w.audit(catalog.KindSubcategory, id, actionUpdated, snapshotSubcategory(row), snapshotSubcategory(after)); err != nil {
			return err
		}
		out = &AdminSubcategory{ID: after.ID, CategoryID: after.CategoryID, Name: after.Name, Active: after.Active, Version: n + 1}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateActivity adds an activity at the end of its sub-category. ErrNotFound for an unknown sub-category,
// ErrParentRetired for a retired one. The approver is never AUTOMATIC (a *catalog.FieldError).
func (s *Store) CreateActivity(ctx context.Context, a Actor, subcategoryID string, f catalog.ActivityFields) (*AdminActivity, error) {
	f, err := catalog.CheckActivity(f)
	if err != nil {
		return nil, err
	}
	var out *AdminActivity
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		parent, err := w.q.LockSubcategory(w.ctx, subcategoryID)
		if err != nil {
			return notFound(err)
		}
		if !parent.Active {
			return ErrParentRetired
		}
		order, err := w.q.NextActivityOrder(w.ctx, subcategoryID)
		if err != nil {
			return err
		}
		id, err := newSlug(catalog.KindActivity, f.Name, func(id string) error {
			return w.q.InsertActivity(w.ctx, store.InsertActivityParams{
				ID: id, SubcategoryID: subcategoryID, Name: f.Name, Hint: nullStr(f.Hint), Coins: int32(f.Coins), // #nosec G115 -- CheckActivity bounds coins
				MaxPerYear: nullInt16(f.MaxPerYear), LimitText: nullStr(f.LimitText), Approver: store.ActivityApprover(f.Approver),
				EventGroup: eventGroup(f.Hackathon), SortOrder: int32(order), // #nosec G115 -- as above
			})
		})
		if err != nil {
			return err
		}
		row, err := w.q.LockActivity(w.ctx, id)
		if err != nil {
			return err
		}
		version, err := w.created(catalog.KindActivity, id, snapshotActivity(row))
		if err != nil {
			return err
		}
		out = adminActivityOf(row, false, version)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateActivity replaces an activity's editable fields. ErrAutomaticActivity for an AUTOMATIC one, whatever the
// version. The claims already sent keep the coins, name and limit they were sent with (M11).
func (s *Store) UpdateActivity(ctx context.Context, a Actor, id string, version int, f catalog.ActivityFields) (*AdminActivity, error) {
	f, err := catalog.CheckActivity(f)
	if err != nil {
		return nil, err
	}
	var out *AdminActivity
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		row, err := w.q.LockActivity(w.ctx, id)
		if err != nil {
			return notFound(err)
		}
		if row.Automatic {
			return ErrAutomaticActivity
		}
		n, err := w.version(catalog.KindActivity, id, version)
		if err != nil {
			return err
		}
		if err := w.q.UpdateActivityFields(w.ctx, store.UpdateActivityFieldsParams{
			ID: id, Name: f.Name, Hint: nullStr(f.Hint), Coins: int32(f.Coins), // #nosec G115 -- CheckActivity bounds coins
			MaxPerYear: nullInt16(f.MaxPerYear), LimitText: nullStr(f.LimitText), Approver: store.ActivityApprover(f.Approver),
			EventGroup: eventGroup(f.Hackathon),
		}); err != nil {
			return err
		}
		after, err := w.q.LockActivity(w.ctx, id)
		if err != nil {
			return err
		}
		if err := w.audit(catalog.KindActivity, id, actionUpdated, snapshotActivity(row), snapshotActivity(after)); err != nil {
			return err
		}
		claimed, err := w.q.IsActivityClaimed(w.ctx, id)
		if err != nil {
			return err
		}
		out = adminActivityOf(after, claimed, n+1)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func adminActivityOf(r store.LockActivityRow, claimed bool, version int) *AdminActivity {
	return &AdminActivity{
		ID: r.ID, SubcategoryID: r.SubcategoryID,
		Fields:    activityFields(r.Name, r.Hint, r.LimitText, r.Coins, r.MaxPerYear, r.Approver, r.EventGroup),
		Automatic: r.Automatic, Active: r.Active, Claimed: claimed, Version: version,
	}
}

// sibling is one row of a set of siblings, in shelf order.
type sibling struct {
	id        string
	sortOrder int32
}

// MoveCatalogItem swaps an item with the sibling before it (up) or after it, retired siblings included. It locks
// the whole sibling set first and renumbers it 1 … N in its current order before it swaps, so two moves at once
// cannot interleave and leave two items in one place. The first item moved up, and the last moved down, change
// nothing and write no audit row. A move names no version: it changes the place, which an edit does not carry.
// ErrAutomaticActivity for an AUTOMATIC activity, ErrNotFound for an unknown item.
func (s *Store) MoveCatalogItem(ctx context.Context, a Actor, k catalog.Kind, id string, up bool) error {
	return s.catalogTx(ctx, a, func(w catalogWrite) error {
		sibs, err := w.lockSiblings(k, id)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(sibs, func(sb sibling) bool { return sb.id == id })
		if at < 0 {
			return ErrNotFound // deleted since the parent was read
		}
		before, automatic, err := w.snapshot(k, id)
		if err != nil {
			return err
		}
		if automatic {
			return ErrAutomaticActivity
		}
		to, action := at+1, actionMovedDown
		if up {
			to, action = at-1, actionMovedUp
		}
		if to < 0 || to >= len(sibs) {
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
		after, _, err := w.snapshot(k, id)
		if err != nil {
			return err
		}
		return w.audit(k, id, action, before, after)
	})
}

// lockSiblings locks the sibling set of an item and returns it in shelf order. A sub-category or an activity is
// serialised on its parent row first: the one lock every move and create under that parent takes, so the scan of
// the set that follows runs against rows nobody else is reordering (a locking scan of an index whose key columns
// are being changed by another transaction is not guaranteed to see every row after it waits). The set of
// categories has no parent row, and its scan is in primary-key order (sort_order has no index), which no move
// changes; an index on sort_order would need a lock of its own.
func (w catalogWrite) lockSiblings(k catalog.Kind, id string) ([]sibling, error) {
	switch k {
	case catalog.KindCategory:
		rows, err := w.q.LockCategoryOrder(w.ctx)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockCategoryOrderRow) sibling { return sibling{r.ID, r.SortOrder} }), nil
	case catalog.KindSubcategory:
		parent, err := w.q.GetSubcategoryParent(w.ctx, id)
		if err != nil {
			return nil, notFound(err)
		}
		if _, err := w.q.LockCategory(w.ctx, parent); err != nil {
			return nil, notFound(err)
		}
		rows, err := w.q.LockSubcategoryOrder(w.ctx, parent)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockSubcategoryOrderRow) sibling { return sibling{r.ID, r.SortOrder} }), nil
	case catalog.KindActivity:
		parent, err := w.q.GetActivityParent(w.ctx, id)
		if err != nil {
			return nil, notFound(err)
		}
		if _, err := w.q.LockSubcategory(w.ctx, parent); err != nil {
			return nil, notFound(err)
		}
		rows, err := w.q.LockActivityOrder(w.ctx, parent)
		if err != nil {
			return nil, err
		}
		return siblingsOf(rows, func(r store.LockActivityOrderRow) sibling { return sibling{r.ID, r.SortOrder} }), nil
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

// snapshot reads a locked item as its audit snapshot, and whether it is an AUTOMATIC activity.
func (w catalogWrite) snapshot(k catalog.Kind, id string) (snap any, automatic bool, err error) {
	switch k {
	case catalog.KindCategory:
		r, err := w.q.LockCategory(w.ctx, id)
		return snapshotCategory(r), false, notFound(err)
	case catalog.KindSubcategory:
		r, err := w.q.LockSubcategory(w.ctx, id)
		return snapshotSubcategory(r), false, notFound(err)
	default: // lockSiblings has refused any other kind
		r, err := w.q.LockActivity(w.ctx, id)
		return snapshotActivity(r), r.Automatic, notFound(err)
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
