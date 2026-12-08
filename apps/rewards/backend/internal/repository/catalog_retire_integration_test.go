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

package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

const (
	tblCategories    = "rw_categories"
	tblSubcategories = "rw_subcategories"
	tblActivities    = "rw_activities"
)

// isActive reads the active flag of a row straight from its table (a constant of the tests).
func isActive(t *testing.T, db *sql.DB, table, id string) bool {
	t.Helper()
	return scalar[bool](t, db, "SELECT active FROM "+table+" WHERE id = ?", id)
}

// exists is whether the table still has the row.
func exists(t *testing.T, db *sql.DB, table, id string) bool {
	t.Helper()
	return scalar[int](t, db, "SELECT COUNT(*) FROM "+table+" WHERE id = ?", id) == 1
}

// auditActions lists the actions of an item's audit rows, oldest first.
func auditActions(t *testing.T, db *sql.DB, kind catalog.Kind, id string) []string {
	t.Helper()
	var out []string
	for _, r := range audit(t, db, kind, id) {
		out = append(out, r.Action)
	}
	return out
}

// A made activity nobody claimed is deleted for good: the row goes, its audit rows stay (the delete is one of them,
// with the fields before and none after), and the version, a count of those rows, does not go back.
func TestDeleteNeverClaimed(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	id := mustActivity(t, s, "volunteering", "Blood donation") // version 1: its `created` row

	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, id, 0); !errors.Is(err, repository.ErrVersionConflict) {
		t.Fatalf("delete at a stale version = %v, want ErrVersionConflict", err)
	}
	if !exists(t, db, tblActivities, id) {
		t.Fatal("a refused delete removed the row")
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, id, 1); err != nil {
		t.Fatal(err)
	}
	if exists(t, db, tblActivities, id) {
		t.Fatal("the activity is still there")
	}
	rows := audit(t, db, catalog.KindActivity, id)
	if got := auditActions(t, db, catalog.KindActivity, id); !slices.Equal(got, []string{"created", "deleted"}) {
		t.Fatalf("audit actions = %v, want created, deleted", got)
	}
	last := rows[1]
	if last.Email != "ada@example.com" || !last.Before.Valid || last.After.Valid {
		t.Errorf("deleted row = %+v, want by ada@example.com, fields before, none after", last)
	}
	if got := jsonValue(t, db, last.Before.String, "$.name"); got != "Blood donation" {
		t.Errorf("deleted row's name before = %q", got)
	}
	// The count of the audit rows is what the item's version was and stays; nothing reads the deleted item.
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit WHERE entity_type = 'ACTIVITY' AND entity_id = ?`, id); n != 2 {
		t.Errorf("%d audit rows after the delete, want the 2 that stay", n)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, id, 2); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("a second delete = %v, want ErrNotFound", err)
	}

	// A seeded activity is at version 0 and can be deleted at that version too.
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatalf("delete of the seeded, never claimed volunteer: %v", err)
	}
	if got := auditActions(t, db, catalog.KindActivity, "volunteer"); !slices.Equal(got, []string{"deleted"}) {
		t.Errorf("audit actions of the seeded delete = %v", got)
	}
}

// Once a claim used an activity it cannot be deleted (ErrInUse) and nothing changes; retiring it still works.
func TestDeleteClaimedRefused(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	claim, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); !errors.Is(err, repository.ErrInUse) {
		t.Fatalf("delete of a claimed activity = %v, want ErrInUse", err)
	}
	if !exists(t, db, tblActivities, "fire-marshal") || len(audit(t, db, catalog.KindActivity, "fire-marshal")) != 0 {
		t.Fatal("a refused delete changed the row or wrote an audit row")
	}

	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); err != nil {
		t.Fatalf("retire of a claimed activity: %v", err)
	}
	got := adminActivity(t, s, "fire-marshal")
	if got.Active || got.Version != 1 || !got.Claimed {
		t.Errorf("after the retire: %+v, want retired, version 1, still claimed", got)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 1); !errors.Is(err, repository.ErrInUse) {
		t.Errorf("delete of a retired, claimed activity = %v, want ErrInUse", err)
	}
	if c, err := s.ClaimByRequest(ctx, "sam@example.com", claim.ClientRequestID); err != nil || c.Status != "WAITING" {
		t.Errorf("the claim after the retire: %+v, %v", c, err)
	}
}

// Retire is refused for a category or sub-category with an active child; delete for one with any child, a retired
// one included; a restore under a retired parent is refused. Each refusal leaves the rows and the audit alone.
func TestRetireRules(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	auditBefore := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`)

	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindCategory, "culture", 0); !errors.Is(err, repository.ErrHasActiveChildren) {
		t.Errorf("retire of a category with an active sub-category = %v, want ErrHasActiveChildren", err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "safety", 0); !errors.Is(err, repository.ErrHasActiveChildren) {
		t.Errorf("retire of a sub-category with an active activity = %v, want ErrHasActiveChildren", err)
	}
	if !isActive(t, db, tblCategories, "culture") || !isActive(t, db, tblSubcategories, "safety") {
		t.Error("a refused retire changed a row")
	}

	// From the bottom up it works: an activity can always be retired, then its sub-category, then the category.
	steps := []struct {
		kind catalog.Kind
		id   string
	}{{catalog.KindActivity, "fire-marshal"}, {catalog.KindSubcategory, "safety"}, {catalog.KindCategory, "culture"}}
	for _, st := range steps {
		if _, err := s.RetireCatalogItem(ctx, ada, st.kind, st.id, 0); err != nil {
			t.Fatalf("retire %s %s: %v", st.kind, st.id, err)
		}
		if got := auditActions(t, db, st.kind, st.id); !slices.Equal(got, []string{"retired"}) {
			t.Errorf("audit of %s = %v, want retired", st.id, got)
		}
	}
	rows := audit(t, db, catalog.KindSubcategory, "safety")
	if b, a := jsonValue(t, db, rows[0].Before.String, "$.active"), jsonValue(t, db, rows[0].After.String, "$.active"); b != "true" || a != "false" {
		t.Errorf("retired row's active %s -> %s, want true -> false", b, a)
	}

	// Retired children still stand in the way of a delete.
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "culture", 1); !errors.Is(err, repository.ErrHasChildren) {
		t.Errorf("delete of a category with only a retired sub-category = %v, want ErrHasChildren", err)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindSubcategory, "safety", 1); !errors.Is(err, repository.ErrHasChildren) {
		t.Errorf("delete of a sub-category with only a retired activity = %v, want ErrHasChildren", err)
	}

	// Nothing comes back under a retired parent.
	if _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 1); !errors.Is(err, repository.ErrParentRetired) {
		t.Errorf("restore of an activity under a retired sub-category = %v, want ErrParentRetired", err)
	}
	if _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindSubcategory, "safety", 1); !errors.Is(err, repository.ErrParentRetired) {
		t.Errorf("restore of a sub-category under a retired category = %v, want ErrParentRetired", err)
	}
	if isActive(t, db, tblActivities, "fire-marshal") || isActive(t, db, tblSubcategories, "safety") {
		t.Error("a refused restore changed a row")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != auditBefore+len(steps) {
		t.Errorf("%d audit rows, want %d (only the three retires)", n, auditBefore+len(steps))
	}

	// From the top down it works: the category, then its sub-category, then the activity. Each is at version 1.
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if _, err := s.RestoreCatalogItem(ctx, ada, st.kind, st.id, 1); err != nil {
			t.Fatalf("restore %s %s: %v", st.kind, st.id, err)
		}
		if got := auditActions(t, db, st.kind, st.id); !slices.Equal(got, []string{"retired", "restored"}) {
			t.Errorf("audit of %s = %v, want retired, restored", st.id, got)
		}
	}
	if !isActive(t, db, tblCategories, "culture") || !isActive(t, db, tblSubcategories, "safety") || !isActive(t, db, tblActivities, "fire-marshal") {
		t.Error("a restore left a row retired")
	}
	if got := adminActivity(t, s, "fire-marshal"); !got.Active || got.Version != 2 {
		t.Errorf("fire-marshal after retire and restore: %+v, want active at version 2", got)
	}
}

// A category or sub-category with no child at all is deleted; so is the one whose last child was just deleted.
func TestDeleteEmptyParents(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	cat := mustCategory(t, s, "Rewards")
	sub := mustSubcategory(t, s, cat, "Shelf")
	act := mustActivity(t, s, sub, "Thing")

	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, cat, 1); !errors.Is(err, repository.ErrHasChildren) {
		t.Fatalf("delete of a category with a sub-category = %v, want ErrHasChildren", err)
	}
	for _, st := range []struct {
		kind  catalog.Kind
		table string
		id    string
	}{{catalog.KindActivity, tblActivities, act}, {catalog.KindSubcategory, tblSubcategories, sub}, {catalog.KindCategory, tblCategories, cat}} {
		if err := s.DeleteCatalogItem(ctx, ada, st.kind, st.id, 1); err != nil {
			t.Fatalf("delete %s %s: %v", st.kind, st.id, err)
		}
		if exists(t, db, st.table, st.id) {
			t.Errorf("%s %s is still there", st.kind, st.id)
		}
		if got := auditActions(t, db, st.kind, st.id); !slices.Equal(got, []string{"created", "deleted"}) {
			t.Errorf("audit of %s = %v, want created, deleted", st.id, got)
		}
	}
	assertContiguous(t, db, tblCategories, "TRUE", 1)
}

// Retiring a retired item or restoring an active one changes nothing and writes no audit row, and is not an error
// (a second click, or a retry, is harmless). The refusals come first: an unknown item, an AUTOMATIC activity.
func TestRetireRestoreNoOp(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	if changed, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); err != nil || changed {
		t.Fatalf("restore of an active activity = %v, %v, want no change and no error", changed, err)
	}
	if got := auditActions(t, db, catalog.KindActivity, "fire-marshal"); len(got) != 0 {
		t.Fatalf("a restore of an active activity wrote %v", got)
	}
	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); err != nil || !changed {
		t.Fatalf("retire of an active activity = %v, %v, want a change", changed, err)
	}
	// The same retire again: its version (0) is now stale, and the item is already retired, which is all it asked.
	for _, v := range []int{0, 1} {
		if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", v); err != nil || changed {
			t.Errorf("retire of a retired activity at version %d = %v, %v, want no change and no error", v, changed, err)
		}
	}
	if got := auditActions(t, db, catalog.KindActivity, "fire-marshal"); !slices.Equal(got, []string{"retired"}) {
		t.Errorf("audit actions = %v, want the one retire", got)
	}
	if got := adminActivity(t, s, "fire-marshal"); got.Active || got.Version != 1 {
		t.Errorf("fire-marshal = %+v, want retired at version 1", got)
	}
	// The same for a restore: the first changes the item, the second finds it active already.
	if changed, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 1); err != nil || !changed {
		t.Errorf("restore of the retired activity = %v, %v, want a change", changed, err)
	}
	if changed, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 1); err != nil || changed {
		t.Errorf("restore of the restored activity = %v, %v, want no change and no error", changed, err)
	}
	if got := auditActions(t, db, catalog.KindActivity, "fire-marshal"); !slices.Equal(got, []string{"retired", "restored"}) {
		t.Errorf("audit actions = %v, want the retire and the restore", got)
	}
}

// An unknown item, a stale version and an AUTOMATIC activity are refused by every one of the three writes, with no
// change and no audit row. AUTOMATIC wins over a stale version, as for an edit.
func TestRetireRestoreDeleteRefusals(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture", Caption: "Care"}); err != nil { // culture is at version 1
		t.Fatal(err)
	}
	auditBefore := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`)

	ops := map[string]func(k catalog.Kind, id string, v int) error{
		"retire": func(k catalog.Kind, id string, v int) error {
			_, err := s.RetireCatalogItem(ctx, ada, k, id, v)
			return err
		},
		"restore": func(k catalog.Kind, id string, v int) error {
			_, err := s.RestoreCatalogItem(ctx, ada, k, id, v)
			return err
		},
		"delete": func(k catalog.Kind, id string, v int) error { return s.DeleteCatalogItem(ctx, ada, k, id, v) },
	}
	for name, op := range ops {
		for _, k := range []catalog.Kind{catalog.KindActivity, catalog.KindSubcategory, catalog.KindCategory} {
			if err := op(k, "no-such-item", 0); !errors.Is(err, repository.ErrNotFound) {
				t.Errorf("%s of an unknown %s = %v, want ErrNotFound", name, k, err)
			}
		}
		// culture is active, at version 1: a retire or a delete at version 0 is stale. A restore of an active item
		// asks for nothing to change, so it is the no-op of TestRetireRestoreNoOp whatever the version.
		if err := op(catalog.KindCategory, "culture", 0); name == "restore" {
			if err != nil {
				t.Errorf("restore of an active category = %v, want nil", err)
			}
		} else if !errors.Is(err, repository.ErrVersionConflict) {
			t.Errorf("%s of a category at a stale version = %v, want ErrVersionConflict", name, err)
		}
		for _, v := range []int{0, 7} {
			if err := op(catalog.KindActivity, "tenure-3-months", v); !errors.Is(err, repository.ErrAutomaticActivity) {
				t.Errorf("%s of an automatic activity at version %d = %v, want ErrAutomaticActivity", name, v, err)
			}
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != auditBefore {
		t.Errorf("%d audit rows after the refusals, want %d", n, auditBefore)
	}
	if !exists(t, db, tblActivities, "tenure-3-months") || !isActive(t, db, tblActivities, "tenure-3-months") {
		t.Error("an automatic activity was changed")
	}
}

// A retired activity is off the claim form and its limit list but is still read by id; restoring it brings it back.
func TestRetiredHiddenFromCatalog(t *testing.T) {
	ctx := context.Background()
	_, s := openAdmin(t)
	shown := func() []string {
		tree, err := s.Catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range tree {
			ids = append(ids, "category:"+c.ID)
			for _, sc := range c.Subcategories {
				for _, a := range sc.Activities {
					ids = append(ids, a.ID)
				}
			}
		}
		return ids
	}
	limited := func() []string {
		ls, err := s.Limits(ctx, "sam@example.com", 2027)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, l := range ls {
			ids = append(ids, l.ActivityID)
		}
		return ids
	}
	if !slices.Contains(shown(), "fire-marshal") || !slices.Contains(limited(), "fire-marshal") {
		t.Fatalf("fire-marshal is not shown (%v) or limited (%v) to start with", shown(), limited())
	}

	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); err != nil {
		t.Fatal(err)
	}
	if got := shown(); slices.Contains(got, "fire-marshal") || slices.Contains(got, "category:culture") {
		t.Errorf("Catalog() after the retire = %v, want neither fire-marshal nor its now empty category", got)
	}
	if got := limited(); slices.Contains(got, "fire-marshal") {
		t.Errorf("Limits after the retire = %v, want no fire-marshal", got)
	}
	a, err := s.Activity(ctx, "fire-marshal")
	if err != nil || a.Active || a.Coins != 5 || a.SubcategoryID != "safety" {
		t.Errorf("Activity() of a retired activity = %+v, %v; want it read, inactive", a, err)
	}

	if _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 1); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(shown(), "fire-marshal") || !slices.Contains(limited(), "fire-marshal") {
		t.Errorf("after the restore: shown %v, limited %v, want fire-marshal in both", shown(), limited())
	}
}

// A send for an activity that is not in the table (deleted between the read and the insert) is ErrActivityInactive,
// whether it has a yearly limit or not: the send's first read of the activity, under a shared lock, finds no row. It
// leaves no claim, quota row, event or upload attachment.
func TestInsertClaimMissingActivity(t *testing.T) {
	db, s := openAdmin(t)
	for name, limit := range map[string]*int{"limited": perYear(2), "unlimited": nil} {
		n := newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02")
		n.ActivityID, n.MaxPerYear = "no-such-activity", limit
		if _, err := send(s, n); !errors.Is(err, repository.ErrActivityInactive) {
			t.Errorf("%s: send for a missing activity = %v, want ErrActivityInactive", name, err)
		}
	}
	for _, table := range []string{"rw_claims", "rw_claim_quota", "rw_claim_events", "rw_claim_links", "rw_claim_event_keys"} {
		if n := scalar[int](t, db, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
}

// The messages of a real server name the constraint, so a foreign key violation is told by it: a claim, or a yearly
// count, for an activity that is not there is "the activity is gone", and a link of a claim that is not there is not.
func TestForeignKeyViolationsNameTheirConstraint(t *testing.T) {
	db := testdb.Open(t)
	for name, tc := range map[string]struct {
		do             func() error
		constraint     string
		activityIsGone bool
	}{
		"claim": {func() error {
			return insertClaim(db, "7b8c0d1e-0000-4000-8000-000000000001", "sam@example.com", "r1", "")
		},
			"fk_claims_activity", true},
		"quota": {func() error {
			_, err := db.Exec(`INSERT INTO rw_claim_quota (user_email, activity_id, year, used) VALUES ('sam@example.com', 'no-such-activity', 2027, 1)`)
			return err
		}, "fk_claim_quota_activity", true},
		"link": {func() error {
			_, err := db.Exec(`INSERT INTO rw_claim_links (claim_id, url, sort_order) VALUES ('7b8c0d1e-0000-4000-8000-0000000000ff', 'https://x.example', 0)`)
			return err
		}, "fk_claim_links_claim", false},
	} {
		err := tc.do()
		if got := repository.FKConstraint(err); got != tc.constraint {
			t.Errorf("%s: the constraint of %v is %q, want %q", name, err, got, tc.constraint)
		}
		if got := repository.ActivityGone(err); got != tc.activityIsGone {
			t.Errorf("%s: ActivityGone = %v, want %v", name, got, tc.activityIsGone)
		}
	}
}

// Claims waiting for a retired activity, or one in a retired sub-category, are still in the queues and their
// filters, still read for approval and can still be rejected: retiring stops new claims, not the decisions on sent
// ones (the rejection gives the slot back as for any other).
func TestRetiredActivityClaimsStayDecidable(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	claim, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "safety", 0); err != nil {
		t.Fatal(err)
	}

	for name, f := range map[string]repository.QueueFilter{
		"unfiltered":       {Email: kamal.Email, PeopleOps: true, Limit: 10},
		"by its category":  {Email: kamal.Email, PeopleOps: true, CategoryID: "culture", Limit: 10},
		"by its activity":  {Email: kamal.Email, PeopleOps: true, ActivityID: "fire-marshal", Limit: 10},
		"waiting, by both": {Email: kamal.Email, CategoryID: "culture", ActivityID: "fire-marshal", Limit: 10},
	} {
		list := s.RoutedQueue
		if name == "waiting, by both" {
			list = s.WaitingQueue
		}
		items, total, err := list(ctx, f)
		if err != nil || total != 1 || len(items) != 1 || items[0].ID != claim.ID {
			t.Errorf("%s: queue = %d items, total %d, %v; want the claim", name, len(items), total, err)
		}
	}
	got, err := s.ClaimForApproval(ctx, claim.ClaimNo)
	if err != nil || got.ID != claim.ID || got.Status != "WAITING" {
		t.Fatalf("ClaimForApproval = %+v, %v", got, err)
	}
	rejected, err := reject(s, got, kamal)
	if err != nil || rejected.Status != "REJECTED" {
		t.Fatalf("reject = %+v, %v", rejected, err)
	}
	if used := scalar[int](t, db, `SELECT used FROM rw_claim_quota WHERE activity_id = 'fire-marshal'`); used != 0 {
		t.Errorf("the rejection left %d slots used, want 0", used)
	}
}
