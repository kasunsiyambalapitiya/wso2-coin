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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Errors of the catalog writes. A *catalog.FieldError (a field the rules refuse) and ErrNotFound come back as
// they are.
var (
	// ErrVersionConflict: the item was written since the caller read it (409).
	ErrVersionConflict = errors.New("catalog item changed since it was read")
	// ErrParentRetired: the parent of a new or restored item is retired (409 parent_retired).
	ErrParentRetired = errors.New("parent is retired")
	// ErrAutomaticActivity: AUTOMATIC activities are added by the system and refuse every write (409).
	ErrAutomaticActivity = errors.New("automatic activity is read-only")
	// ErrInUse: a claim used the activity, so it cannot be deleted; retire it instead (409).
	ErrInUse = errors.New("a claim used the activity")
	// ErrHasChildren: a category or sub-category with any child, a retired one included, cannot be deleted (409).
	ErrHasChildren = errors.New("the category or sub-category has children")
	// ErrHasActiveChildren: a category or sub-category with an active child cannot be retired (409
	// has_active_children).
	ErrHasActiveChildren = errors.New("the category or sub-category has active children")
)

// Actor is who makes a catalog write, for its audit row. The email is trimmed and lower-cased on the way in.
type Actor struct{ Email, Name string }

// AdminCategory, AdminSubcategory and AdminActivity are a catalog row as the manager sees it: retired rows too,
// with the version an edit must name. Version is the number of the item's audit rows, so a seeded item is at 0.
// The writes return an item without its children. A category's Icon is "" for none.
type (
	AdminCategory struct {
		ID, Name, Caption, Icon string
		Active                  bool
		Version                 int
		Subcategories           []AdminSubcategory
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
			ID: c.ID, Name: c.Name, Caption: c.Caption, Icon: c.Icon.String, Active: c.Active,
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

// AuditEntry is one row of the catalog's audit: who made which change to which item, and when. Before and After are
// the item's editable fields (with active and sort_order) as JSON, nil before a create and after a delete. An actor
// whose token gave no name has "" as ActorName.
type AuditEntry struct {
	ID                                      int64
	Kind                                    catalog.Kind
	EntityID, Action, ActorEmail, ActorName string
	At                                      time.Time
	Before, After                           json.RawMessage
}

// CatalogAudit returns one page of the audit, newest first, and how many rows match before paging. k and id narrow
// it: k "" is every kind, id "" every item. An id with no kind is that id in any kind (a category and a
// sub-category may share a slug); a kind with an id is that one item. Any other kind is an error. The rows outlive
// the items they describe, so a deleted item's history is still here.
func (s *Store) CatalogAudit(ctx context.Context, k catalog.Kind, id string, limit, offset int) ([]AuditEntry, int, error) {
	var kind store.NullCatalogEntityType
	switch k {
	case "":
	case catalog.KindCategory, catalog.KindSubcategory, catalog.KindActivity:
		kind = store.NullCatalogEntityType{CatalogEntityType: store.CatalogEntityType(k), Valid: true}
	default:
		return nil, 0, fmt.Errorf("unknown catalog kind %q", k)
	}
	total, err := s.q.CountCatalogAudit(ctx, store.CountCatalogAuditParams{EntityType: kind, EntityID: nullStr(id)})
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.ListCatalogAudit(ctx, store.ListCatalogAuditParams{
		EntityType: kind, EntityID: nullStr(id), Limit: capInt32(limit), Offset: capInt32(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]AuditEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, AuditEntry{
			ID: r.ID, Kind: catalog.Kind(r.EntityType), EntityID: r.EntityID, Action: r.Action, ActorEmail: r.ActorEmail,
			ActorName: r.ActorName.String, At: r.At.UTC(), Before: rawJSON(r.BeforeJson), After: rawJSON(r.AfterJson),
		})
	}
	return out, int(total), nil
}

// rawJSON is a nullable JSON column as the JSON itself, nil for NULL.
func rawJSON(v sql.NullString) json.RawMessage {
	if !v.Valid {
		return nil
	}
	return json.RawMessage(v.String)
}
