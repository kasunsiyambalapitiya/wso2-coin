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
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// The actions of an audit row (rw_catalog_audit.action).
const (
	actionCreated   = "created"
	actionUpdated   = "updated"
	actionMovedUp   = "moved_up"
	actionMovedDown = "moved_down"
	actionRetired   = "retired"
	actionRestored  = "restored"
	actionDeleted   = "deleted"
)

// maxSlugTries is how many ids a create tries: the base, base-2 … base-20, then base-<hex> (plan's call 17).
const maxSlugTries = 21

// eventGroup is the event_group of an activity: the hackathon group, or NULL.
func eventGroup(hackathon bool) sql.NullString {
	if hackathon {
		return sql.NullString{String: catalog.HackathonGroup, Valid: true}
	}
	return sql.NullString{}
}

// catalogWrite is one catalog write's transaction: its queries, the actor its audit row names and the time it is
// stamped with (the store's clock, read once for each try of the transaction).
type catalogWrite struct {
	ctx context.Context
	q   *store.Queries
	who Actor
	now time.Time
}

// catalogTx runs fn as one catalog write, in the order every write keeps (the locks of catalog_admin_lock.go, then
// the version check, the write and the audit). fn must be safe to run again, as inTx retries it after a deadlock.
func (s *Store) catalogTx(ctx context.Context, a Actor, fn func(w catalogWrite) error) error {
	a, err := checkActor(a)
	if err != nil {
		return err
	}
	return s.catalogTxOn(ctx, s.db, a, fn)
}

// catalogTxOn is catalogTx on the pool or one connection of it, with the actor already checked.
func (s *Store) catalogTxOn(ctx context.Context, on txStarter, a Actor, fn func(w catalogWrite) error) error {
	return s.inTxOn(ctx, on, func(q *store.Queries) error {
		return fn(catalogWrite{ctx: ctx, q: q, who: a, now: s.now().UTC()})
	})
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
		ActorEmail: w.who.Email, ActorName: nullStr(w.who.Name), At: w.now, BeforeJson: b, AfterJson: a,
	})
}

// auditJSON is v as the JSON text of an audit column, NULL for nil.
func auditJSON(v any) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(v)
	return sql.NullString{String: string(b), Valid: err == nil}, err
}

// The audit row's before and after: the editable fields of the item, with active and sort_order. They are
// database data for the catalog managers; nothing here reaches a log. A category's icon (its rw_category_icons row) is
// null for none; rows written before icons came (0005) have no icon key.
type (
	categorySnapshot struct {
		Name      string  `json:"name"`
		Caption   string  `json:"caption"`
		Icon      *string `json:"icon"`
		Active    bool    `json:"active"`
		SortOrder int32   `json:"sortOrder"`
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

func snapshotCategory(r store.LockCategoryRow) categorySnapshot {
	return categorySnapshot{Name: r.Name, Caption: r.Caption, Icon: strPtr(r.Icon), Active: r.Active, SortOrder: r.SortOrder}
}

func snapshotSubcategory(r store.Subcategory) subcategorySnapshot {
	return subcategorySnapshot{Name: r.Name, Active: r.Active, SortOrder: r.SortOrder}
}

func snapshotActivity(r store.LockActivityRow) activitySnapshot {
	return activitySnapshot{
		Name: r.Name, Hint: strPtr(r.Hint), LimitText: strPtr(r.LimitText), Coins: r.Coins, MaxPerYear: int16Ptr(r.MaxPerYear),
		Approver: string(r.Approver), Hackathon: r.EventGroup.Valid && r.EventGroup.String == catalog.HackathonGroup,
		Active: r.Active, SortOrder: r.SortOrder,
	}
}

// strPtr is a nullable text column as a *string, nil for NULL.
func strPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

// setIcon writes a category's icon row as an edit's fields ask, under the category's row lock: KeepIcon leaves it as
// it is, a nil Icon removes it (no row is no icon), and a name makes or replaces it. current is the icon LockCategory
// read under that lock. No statement is made when the icon would stay as it is (left out, cleared when there is none,
// or set to the one it has), so an edit that changes no icon needs only SELECT on rw_category_icons (README, grants).
func (w catalogWrite) setIcon(id string, f catalog.CategoryFields, current sql.NullString) error {
	switch {
	case f.KeepIcon:
		return nil
	case f.Icon == nil && !current.Valid:
		return nil
	case f.Icon == nil:
		return w.q.DeleteCategoryIcon(w.ctx, id)
	case current.Valid && current.String == *f.Icon:
		return nil
	default:
		return w.q.SetCategoryIcon(w.ctx, store.SetCategoryIconParams{CategoryID: id, Icon: *f.Icon})
	}
}

// adminCategoryOf is a category row as the manager sees it, without its children.
func adminCategoryOf(r store.LockCategoryRow, version int) *AdminCategory {
	return &AdminCategory{ID: r.ID, Name: r.Name, Caption: r.Caption, Icon: r.Icon.String, Active: r.Active, Version: version}
}

// newSlug inserts a new item under the first free id: the name's slug, then slug-2 … slug-20, then slug-<8 hex>
// (catalog.SlugCandidate; a name with no Latin letter has <kind>-<8 hex> on every try). An id is taken when a row
// has it (insert reports that as a duplicate of the primary key, told apart by index name) and also when the audit
// has any row for it: a deleted item's slug is never given to another, or the new item would start with the old
// one's history and a version that is not 1. The next candidate is tried for either; any other error ends it. The
// failed insert leaves the transaction usable. The caller holds the category lock, which every create and every delete
// of any kind takes: a delete of the same slug under another parent (the parent rows differ, so they alone would not
// make the two serial) is either committed, and its audit row is counted here, or has not begun, and the insert then
// meets the row it deleted or its absence; never half done between the count and the insert.
func (w catalogWrite) newSlug(k catalog.Kind, name string, insert func(id string) error) (string, error) {
	base := catalog.Slug(name)
	for n := 1; n <= maxSlugTries; n++ {
		id, err := catalog.SlugCandidate(base, k, n, randomHex())
		if err != nil {
			return "", err
		}
		rows, err := w.q.CountAudits(w.ctx, store.CountAuditsParams{EntityType: store.CatalogEntityType(k), EntityID: id})
		if err != nil {
			return "", err
		}
		if rows > 0 {
			continue // a deleted item's id
		}
		err = insert(id)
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

// CreateCategory adds a category at the end of the shelf. Its id is the slug of its name. Its icon is f.Icon, written
// as the category's rw_category_icons row in the same transaction (nil: no row); KeepIcon has no icon to keep on a
// create and makes none.
func (s *Store) CreateCategory(ctx context.Context, a Actor, f catalog.CategoryFields) (*AdminCategory, error) {
	f, err := catalog.CheckCategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminCategory
	err = s.categorySetTx(ctx, a, func(w catalogWrite) error {
		// Categories have no parent row to serialise on, so categorySetTx holds the category lock, which every
		// move, retire, restore and delete of a category holds too: nothing reorders the set between the read of its
		// last place and the insert, and a move never scans the set while a new member is half made.
		order, err := w.q.NextCategoryOrder(w.ctx)
		if err != nil {
			return err
		}
		id, err := w.newSlug(catalog.KindCategory, f.Name, func(id string) error {
			return w.q.InsertCategory(w.ctx, store.InsertCategoryParams{
				ID: id, Name: f.Name, Caption: f.Caption, SortOrder: int32(order), // #nosec G115 -- a shelf has a few dozen rows
			})
		})
		if err != nil {
			return err
		}
		if f.Icon != nil { // the new row is this transaction's, so it holds the row's lock
			if err := w.q.SetCategoryIcon(w.ctx, store.SetCategoryIconParams{CategoryID: id, Icon: *f.Icon}); err != nil {
				return err
			}
		}
		row, err := w.q.LockCategory(w.ctx, id)
		if err != nil {
			return err
		}
		version, err := w.created(catalog.KindCategory, id, snapshotCategory(row))
		if err != nil {
			return err
		}
		out = adminCategoryOf(row, version)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// created writes the `created` audit row of a new item and returns its version, which is 1: newSlug gives out no id
// that has audit rows, and the category lock keeps a delete of the same slug from committing between its check and
// its insert. It is still a count, not a constant, so the 201 reports the version the next edit has to name even if
// someone has put rows in the audit by hand.
func (w catalogWrite) created(k catalog.Kind, id string, after any) (int, error) {
	if err := w.audit(k, id, actionCreated, nil, after); err != nil {
		return 0, err
	}
	n, err := w.q.CountAudits(w.ctx, store.CountAuditsParams{EntityType: store.CatalogEntityType(k), EntityID: id})
	return int(n), err
}

// UpdateCategory replaces a category's editable fields. version is the one the caller read (AdminCategory.Version);
// another write since then is ErrVersionConflict. The icon becomes f.Icon (nil clears it), or with f.KeepIcon stays as
// it is stored (setIcon). Fields the category already has change nothing: it comes back at its current version with changed
// false, and no audit row is written and no version is spent (see written); a change to the icon alone is a change.
func (s *Store) UpdateCategory(ctx context.Context, a Actor, id string, version int, f catalog.CategoryFields) (item *AdminCategory, changed bool, err error) {
	f, err = catalog.CheckCategory(f)
	if err != nil {
		return nil, false, err
	}
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		item, changed = nil, false // a transaction that deadlocks is run again from here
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
		if err := w.setIcon(id, f, row.Icon); err != nil {
			return err
		}
		after, err := w.q.LockCategory(w.ctx, id) // the row as written; it is still locked
		if err != nil {
			return err
		}
		item = adminCategoryOf(after, n)
		if changed, err = w.written(catalog.KindCategory, id, snapshotCategory(row), snapshotCategory(after)); err != nil || !changed {
			return err
		}
		item.Version = n + 1
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return item, changed, nil
}

// written writes the `updated` audit row of an edit, unless the edit left the row as it was (its snapshots before
// and after are equal): then nothing is audited, the item stays at its version and changed is false.
func (w catalogWrite) written(k catalog.Kind, id string, before, after any) (changed bool, err error) {
	if reflect.DeepEqual(before, after) {
		return false, nil
	}
	if err := w.audit(k, id, actionUpdated, before, after); err != nil {
		return false, err
	}
	return true, nil
}

// CreateSubcategory adds a sub-category at the end of its category. ErrNotFound for an unknown category,
// ErrParentRetired for a retired one.
func (s *Store) CreateSubcategory(ctx context.Context, a Actor, categoryID string, f catalog.SubcategoryFields) (*AdminSubcategory, error) {
	f, err := catalog.CheckSubcategory(f)
	if err != nil {
		return nil, err
	}
	var out *AdminSubcategory
	err = s.categorySetTx(ctx, a, func(w catalogWrite) error { // the category lock, for the slug: see newSlug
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
		id, err := w.newSlug(catalog.KindSubcategory, f.Name, func(id string) error {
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

// UpdateSubcategory replaces a sub-category's name; its category never changes. As for UpdateCategory, a name it
// already has changes nothing.
func (s *Store) UpdateSubcategory(ctx context.Context, a Actor, id string, version int, f catalog.SubcategoryFields) (item *AdminSubcategory, changed bool, err error) {
	f, err = catalog.CheckSubcategory(f)
	if err != nil {
		return nil, false, err
	}
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		item, changed = nil, false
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
		item = &AdminSubcategory{ID: after.ID, CategoryID: after.CategoryID, Name: after.Name, Active: after.Active, Version: n}
		if changed, err = w.written(catalog.KindSubcategory, id, snapshotSubcategory(row), snapshotSubcategory(after)); err != nil || !changed {
			return err
		}
		item.Version = n + 1
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return item, changed, nil
}

// CreateActivity adds an activity at the end of its sub-category. ErrNotFound for an unknown sub-category,
// ErrParentRetired for a retired one. The approver is never AUTOMATIC (a *catalog.FieldError). It queues the
// catalog_changed email to People Operations in the same transaction (queueCatalogNotice): a new activity sets coins, a
// yearly limit, the hackathon switch and an approver for the first time.
func (s *Store) CreateActivity(ctx context.Context, a Actor, subcategoryID string, f catalog.ActivityFields) (*AdminActivity, error) {
	f, err := catalog.CheckActivity(f)
	if err != nil {
		return nil, err
	}
	var out *AdminActivity
	// skipped is the problem with People Operations' address, when the email was skipped.
	var skipped string
	err = s.categorySetTx(ctx, a, func(w catalogWrite) error { // the category lock, for the slug: see newSlug
		skipped = "" // a deadlock retry starts again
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
		id, err := w.newSlug(catalog.KindActivity, f.Name, func(id string) error {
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
		after := snapshotActivity(row)
		version, err := w.created(catalog.KindActivity, id, after)
		if err != nil {
			return err
		}
		if skipped, err = s.queueCatalogNotice(w, id, version, nil, after); err != nil {
			return err
		}
		out = adminActivityOf(row, false, version)
		return nil
	})
	if err != nil {
		return nil, err
	}
	logSkipped(ctx, notifications.TemplateCatalogChanged, skipped) // only now that the activity is stored
	return out, nil
}

// UpdateActivity replaces an activity's editable fields. ErrAutomaticActivity for an AUTOMATIC one, whatever the
// version and whatever the fields, so it is decided before the field rules: an AUTOMATIC activity read from the tree
// and sent back unchanged has the approver AUTOMATIC, which the rules refuse for any other activity (400
// approver_not_allowed), and the documented answer is 409 automatic_activity. The claims already sent keep the
// coins, name and limit they were sent with (M11). As for UpdateCategory, fields it already has change nothing. An
// edit that changes the coins, the yearly limit, the hackathon switch (which puts the activity under the
// once-per-hackathon rule) or the approver queues the catalog_changed email to People Operations in the same
// transaction (queueCatalogNotice); an edit of the name, hint or limit wording alone, and one that changes nothing,
// queues none.
func (s *Store) UpdateActivity(ctx context.Context, a Actor, id string, version int, f catalog.ActivityFields) (item *AdminActivity, changed bool, err error) {
	// The flag never changes for a row, so it is read without a lock here; the transaction below checks it again
	// under the row lock. An unknown id (or a failed read, which the transaction meets again) falls through: the field
	// rules come before its 404, as they do for every other write.
	if row, err := s.q.GetActivity(ctx, id); err == nil && row.Automatic {
		return nil, false, ErrAutomaticActivity
	}
	f, err = catalog.CheckActivity(f)
	if err != nil {
		return nil, false, err
	}
	var skipped string // the problem with People Operations' address, when the email was skipped
	err = s.catalogTx(ctx, a, func(w catalogWrite) error {
		item, changed, skipped = nil, false, ""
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
		before, edited := snapshotActivity(row), snapshotActivity(after)
		if changed, err = w.written(catalog.KindActivity, id, before, edited); err != nil {
			return err
		}
		if changed {
			n++
			if !termsOf(before).Equal(termsOf(edited)) {
				if skipped, err = s.queueCatalogNotice(w, id, n, &before, edited); err != nil {
					return err
				}
			}
		}
		claimed, err := w.q.IsActivityClaimed(w.ctx, id)
		if err != nil {
			return err
		}
		item = adminActivityOf(after, claimed, n)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	logSkipped(ctx, notifications.TemplateCatalogChanged, skipped) // only now that the edit is stored
	return item, changed, nil
}

// termsOf is the coins, yearly limit, hackathon switch and approver of an activity snapshot, the terms a
// catalog_changed email reports.
func termsOf(a activitySnapshot) notifications.ActivityTerms {
	return notifications.ActivityTerms{Coins: int(a.Coins), MaxPerYear: a.MaxPerYear, Hackathon: a.Hackathon, Approver: a.Approver}
}

// queueCatalogNotice queues the catalog_changed email to People Operations (SetPeopleOpsEmail) about the activity id,
// in the catalog write's own transaction, so the email exists exactly when the write committed and a refused or
// rolled-back write leaves none. before is the activity as it was, nil for a create; after is as the write left it, at
// version, the version the write gave it: the dedupe key catalog_changed:<id>:<version> is one per write, as a deleted
// activity's id is never given again (newSlug). The category's and sub-category's names are a plain read of the rows
// the activity sits under (GetActivity), for the email only. It returns enqueue's answer: nothing is queued while
// email is off, and a missing or unusable address is a skipped email (the caller logs it once the write has
// committed), never a failed write. The payload holds the terms, the names and who made the write, no claim or
// evidence.
func (s *Store) queueCatalogNotice(w catalogWrite, id string, version int, before *activitySnapshot, after activitySnapshot) (skipped string, err error) {
	where, err := w.q.GetActivity(w.ctx, id)
	if err != nil {
		return "", err
	}
	e := notifications.CatalogChangedEmail{
		Action: notifications.CatalogCreated, ActivityName: after.Name, CategoryName: where.CategoryName,
		SubcategoryName: where.SubcategoryName, After: termsOf(after), ChangedBy: cmp.Or(w.who.Name, w.who.Email), ChangedAt: w.now,
	}
	if before != nil {
		was := termsOf(*before)
		e.Action, e.Before = notifications.CatalogChanged, &was
	}
	dedupe := notifications.TemplateCatalogChanged + ":" + id + ":" + strconv.Itoa(version)
	return s.enqueue(w.ctx, w.q, notifications.TemplateCatalogChanged, s.peopleOpsEmail, e, dedupe)
}

func adminActivityOf(r store.LockActivityRow, claimed bool, version int) *AdminActivity {
	return &AdminActivity{
		ID: r.ID, SubcategoryID: r.SubcategoryID,
		Fields:    activityFields(r.Name, r.Hint, r.LimitText, r.Coins, r.MaxPerYear, r.Approver, r.EventGroup),
		Automatic: r.Automatic, Active: r.Active, Claimed: claimed, Version: version,
	}
}
