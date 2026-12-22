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
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// People Operations is emailed (catalog_removed) when a Catalog Manager retires or deletes a category, a sub-category or
// an activity, in the write's own transaction, as for catalog_changed: the email exists exactly when the write
// committed, and a no-op, a refused write or a rolled-back one leaves none.

// volunteerName is the seeded volunteer activity's name (adminSeed).
const volunteerName = "Take part in a CSR, community, environmental or blood donation activity"

// removals returns the catalog_removed rows, oldest first.
func removals(t *testing.T, db *sql.DB) []outboxRow {
	t.Helper()
	return outboxRows(t, db, `WHERE template = 'catalog_removed'`)
}

// removalOf decodes a catalog_removed row's payload.
func removalOf(t *testing.T, r outboxRow) notifications.CatalogRemovedEmail {
	t.Helper()
	var e notifications.CatalogRemovedEmail
	if err := json.Unmarshal([]byte(r.Payload), &e); err != nil {
		t.Fatalf("payload %s: %v", r.Payload, err)
	}
	return e
}

// wantRemoval checks the newest catalog_removed row: one more than before, PENDING, to People Operations, under the
// dedupe key, with the payload want and only the keys wantKeys; and the outbox job can render it to subject.
func wantRemoval(t *testing.T, db *sql.DB, before int, dedupe string, want notifications.CatalogRemovedEmail, wantKeys []string, subject string) {
	t.Helper()
	rows := removals(t, db)
	if len(rows) != before+1 {
		t.Fatalf("%d catalog_removed rows, want %d: %+v", len(rows), before+1, rows)
	}
	r := rows[before]
	if r.To != peopleOpsList || r.Dedupe != dedupe || r.Status != "PENDING" {
		t.Fatalf("row = %+v, want PENDING to %s keyed %s", r, peopleOpsList, dedupe)
	}
	if got := removalOf(t, r); !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %+v\nwant      %+v", got, want)
	}
	if got := payloadKeys(t, r.Payload); !slices.Equal(got, wantKeys) {
		t.Errorf("payload keys = %v, want %v and nothing else", got, wantKeys)
	}
	rendered, err := notifications.Render(r.Template, []byte(r.Payload), notifications.Common{WebURL: "https://one.example"})
	if err != nil {
		t.Fatalf("the outbox job cannot render the stored payload: %v", err)
	}
	if rendered.Subject != subject {
		t.Errorf("rendered subject %q, want %q", rendered.Subject, subject)
	}
}

// The payload keys of a removal, by kind: an activity's names and terms, a sub-category's category, a category's
// nothing more.
var (
	activityRemovalKeys    = []string{"action", "categoryName", "changedAt", "changedBy", "kind", "name", "subcategoryName", "terms"}
	subcategoryRemovalKeys = []string{"action", "categoryName", "changedAt", "changedBy", "kind", "name"}
	categoryRemovalKeys    = []string{"action", "changedAt", "changedBy", "kind", "name"}
)

// A retire of an activity, then of its sub-category, then of its category, queues exactly one catalog_removed email
// each to People Operations, keyed by the kind, the id and the version the retire made, naming the item, where it sat
// and, for the activity, its terms. A second retire of each (the no-op: no audit row) queues nothing, and nor does a
// restore. Nothing of it reaches the log: no address, no name.
func TestRetireQueuesOneRemovalNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)
	logs := emailLogs(t)

	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil || !changed {
		t.Fatalf("retire of the activity = changed %v, %v", changed, err)
	}
	wantRemoval(t, db, 0, "catalog_removed:activity:volunteer:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogRetired, Kind: notifications.CatalogKindActivity, Name: volunteerName,
		CategoryName: "Sustainability", SubcategoryName: "Volunteering",
		Terms:     &notifications.ActivityTerms{Coins: 5, Approver: "ORGANIZER"},
		ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, activityRemovalKeys, "Rewards activity retired: "+volunteerName)

	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0); err != nil || !changed {
		t.Fatalf("retire of the sub-category = changed %v, %v", changed, err)
	}
	wantRemoval(t, db, 1, "catalog_removed:subcategory:volunteering:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogRetired, Kind: notifications.CatalogKindSubcategory, Name: "Volunteering",
		CategoryName: "Sustainability", ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, subcategoryRemovalKeys, "Rewards sub-category retired: Volunteering")

	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindCategory, "sustainability", 0); err != nil || !changed {
		t.Fatalf("retire of the category = changed %v, %v", changed, err)
	}
	wantRemoval(t, db, 2, "catalog_removed:category:sustainability:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogRetired, Kind: notifications.CatalogKindCategory, Name: "Sustainability",
		ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, categoryRemovalKeys, "Rewards category retired: Sustainability")

	for _, item := range []struct {
		kind catalog.Kind
		id   string
	}{{catalog.KindActivity, "volunteer"}, {catalog.KindSubcategory, "volunteering"}, {catalog.KindCategory, "sustainability"}} {
		if changed, err := s.RetireCatalogItem(ctx, ada, item.kind, item.id, 1); err != nil || changed {
			t.Fatalf("second retire of %s = changed %v, %v; want the no-op", item.id, changed, err)
		}
	}
	if changed, err := s.RestoreCatalogItem(ctx, ada, catalog.KindCategory, "sustainability", 1); err != nil || !changed {
		t.Fatalf("restore of the category = changed %v, %v", changed, err)
	}
	if n := outboxCount(t, db); n != 3 {
		t.Fatalf("%d outbox rows, want the three retires' only: %+v", n, outboxRows(t, db, ""))
	}

	for _, leak := range []string{"Ada", "ada@", peopleOpsList, "Volunteering", "Sustainability", "blood donation"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("the log holds %q: %s", leak, logs.String())
		}
	}
}

// A delete of an activity, then of its sub-category, then of its category, queues exactly one catalog_removed email
// each. An activity retired and then deleted gets one for each write, keyed by the version each made: the audit rows
// stay after a delete, so the version, their count, does not go back and the keys do not meet. The delete's payload
// has the activity's terms as the row stood, and names who did it by email when the token gave no name.
func TestDeleteQueuesOneRemovalNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)

	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatalf("delete of the activity: %v", err)
	}
	wantRemoval(t, db, 0, "catalog_removed:activity:volunteer:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogDeleted, Kind: notifications.CatalogKindActivity, Name: volunteerName,
		CategoryName: "Sustainability", SubcategoryName: "Volunteering",
		Terms:     &notifications.ActivityTerms{Coins: 5, Approver: "ORGANIZER"},
		ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, activityRemovalKeys, "Rewards activity deleted: "+volunteerName)

	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0); err != nil {
		t.Fatalf("delete of the sub-category: %v", err)
	}
	wantRemoval(t, db, 1, "catalog_removed:subcategory:volunteering:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogDeleted, Kind: notifications.CatalogKindSubcategory, Name: "Volunteering",
		CategoryName: "Sustainability", ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, subcategoryRemovalKeys, "Rewards sub-category deleted: Volunteering")

	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "sustainability", 0); err != nil {
		t.Fatalf("delete of the category: %v", err)
	}
	wantRemoval(t, db, 2, "catalog_removed:category:sustainability:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogDeleted, Kind: notifications.CatalogKindCategory, Name: "Sustainability",
		ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}, categoryRemovalKeys, "Rewards category deleted: Sustainability")

	nameless := repository.Actor{Email: "  Ada@EXAMPLE.com "}
	if _, err := s.RetireCatalogItem(ctx, nameless, catalog.KindActivity, "fire-marshal", 0); err != nil {
		t.Fatal(err)
	}
	fireMarshalTerms := &notifications.ActivityTerms{Coins: 5, MaxPerYear: perYear(1), Approver: "PEOPLE_OPS"}
	wantRemoval(t, db, 3, "catalog_removed:activity:fire-marshal:1", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogRetired, Kind: notifications.CatalogKindActivity, Name: "Fire Marshal (for the year)",
		CategoryName: "Culture", SubcategoryName: "Safety", Terms: fireMarshalTerms, ChangedBy: "ada@example.com", ChangedAt: noticeAt,
	}, activityRemovalKeys, "Rewards activity retired: Fire Marshal (for the year)")
	if err := s.DeleteCatalogItem(ctx, nameless, catalog.KindActivity, "fire-marshal", 1); err != nil {
		t.Fatal(err)
	}
	wantRemoval(t, db, 4, "catalog_removed:activity:fire-marshal:2", notifications.CatalogRemovedEmail{
		Action: notifications.CatalogDeleted, Kind: notifications.CatalogKindActivity, Name: "Fire Marshal (for the year)",
		CategoryName: "Culture", SubcategoryName: "Safety", Terms: fireMarshalTerms, ChangedBy: "ada@example.com", ChangedAt: noticeAt,
	}, activityRemovalKeys, "Rewards activity deleted: Fire Marshal (for the year)")

	if n := outboxCount(t, db); n != 5 {
		t.Errorf("%d outbox rows, want the five removals' only", n)
	}
}

// A refused retire or delete queues nothing: the delete of an activity a claim used (ErrInUse), the retire of a
// category or a sub-category with an active child (ErrHasActiveChildren), the delete of one with a child
// (ErrHasChildren), a stale version (ErrVersionConflict), an AUTOMATIC activity (ErrAutomaticActivity) and an unknown
// item (ErrNotFound). None of them logs a skipped email either.
func TestRefusedRemovalQueuesNoNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)
	if _, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatal(err)
	}
	logs := emailLogs(t)

	for _, step := range []struct {
		name string
		want error
		do   func() error
	}{
		{"delete a claimed activity", repository.ErrInUse, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", 0)
		}},
		{"retire a category with an active sub-category", repository.ErrHasActiveChildren, func() error {
			_, err := s.RetireCatalogItem(ctx, ada, catalog.KindCategory, "culture", 0)
			return err
		}},
		{"retire a sub-category with an active activity", repository.ErrHasActiveChildren, func() error {
			_, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0)
			return err
		}},
		{"delete a category with a sub-category", repository.ErrHasChildren, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "culture", 0)
		}},
		{"delete a sub-category with an activity", repository.ErrHasChildren, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0)
		}},
		{"retire at a stale version", repository.ErrVersionConflict, func() error {
			_, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 3)
			return err
		}},
		{"delete at a stale version", repository.ErrVersionConflict, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 3)
		}},
		{"retire an automatic activity", repository.ErrAutomaticActivity, func() error {
			_, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "tenure-3-months", 0)
			return err
		}},
		{"delete an automatic activity", repository.ErrAutomaticActivity, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "tenure-3-months", 0)
		}},
		{"retire an unknown activity", repository.ErrNotFound, func() error {
			_, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "no-such-activity", 0)
			return err
		}},
		{"delete an unknown category", repository.ErrNotFound, func() error {
			return s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "no-such-category", 0)
		}},
	} {
		if err := step.do(); !errors.Is(err, step.want) {
			t.Fatalf("%s = %v, want %v", step.name, err, step.want)
		}
		if rows := removals(t, db); len(rows) != 0 {
			t.Fatalf("%s queued %+v, want nothing", step.name, rows)
		}
	}
	if strings.Contains(logs.String(), "email_skipped") {
		t.Errorf("a refused write logged a skipped email: %s", logs)
	}
}

// The email and the write are one transaction: with the outbox table renamed away the email cannot be queued, so the
// retire and the delete fail whole (the item as it was, no audit row, no version spent); with the table back the same
// retire goes through and queues its email under the version 1.
func TestRemovalNoticeIsInTheWritesTransaction(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	exec("RENAME TABLE rw_email_outbox TO rw_email_outbox_away")
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err == nil {
		t.Fatal("the retire went through with the outbox gone")
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err == nil {
		t.Fatal("the delete went through with the outbox gone")
	}
	exec("RENAME TABLE rw_email_outbox_away TO rw_email_outbox")
	if !isActive(t, db, tblActivities, "volunteer") || len(audit(t, db, catalog.KindActivity, "volunteer")) != 0 {
		t.Fatal("a failed retire or delete changed the activity or wrote an audit row")
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d outbox rows after the failed writes, want 0", n)
	}

	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatalf("the same retire with the table back: %v", err)
	}
	if rows := removals(t, db); len(rows) != 1 || rows[0].Dedupe != "catalog_removed:activity:volunteer:1" {
		t.Fatalf("rows = %+v, want the one email of the retire that went through", rows)
	}
}

// With email off (EnableEmail never called) a retire and a delete queue nothing and go through as before.
func TestRemovalNoticeEmailOff(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	s.SetPeopleOpsEmail(peopleOpsList)

	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil || !changed {
		t.Fatalf("retire with email off = changed %v, %v", changed, err)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 1); err != nil {
		t.Fatalf("delete with email off: %v", err)
	}
	if exists(t, db, tblActivities, "volunteer") {
		t.Fatal("the delete with email off left the row")
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d outbox rows with email off, want 0", n)
	}
}

// With email on and no People Operations address, or one the outbox cannot take, the email is skipped as any email
// with no usable recipient is: the write goes through, nothing is queued, and the log says email_skipped with the
// template and the problem once the write has committed, naming no one. A no-op retire logs nothing.
func TestRemovalNoticeWithoutUsablePeopleOpsAddress(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	s.EnableEmail()
	logs := emailLogs(t)

	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 1); err != nil || changed {
		t.Fatalf("second retire = changed %v, %v; want the no-op", changed, err)
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 1); err != nil {
		t.Fatal(err)
	}
	s.SetPeopleOpsEmail("people operations")
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0); err != nil {
		t.Fatal(err)
	}
	if exists(t, db, tblActivities, "volunteer") || isActive(t, db, tblSubcategories, "volunteering") {
		t.Fatal("a write with no usable address did not go through")
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d outbox rows with no usable address, want 0", n)
	}
	got := logs.String()
	if n := strings.Count(got, "msg=email_skipped template=catalog_removed problem=no_recipient"); n != 2 {
		t.Errorf("the log has %d no_recipient lines for catalog_removed, want 2 (the retire and the delete): %s", n, got)
	}
	if n := strings.Count(got, "msg=email_skipped template=catalog_removed problem=invalid_recipient"); n != 1 {
		t.Errorf("the log has %d invalid_recipient lines for catalog_removed, want 1: %s", n, got)
	}
	for _, leak := range []string{"Ada", "ada@", "people operations", "Volunteering", "blood donation"} {
		if strings.Contains(got, leak) {
			t.Errorf("the log holds %q: %s", leak, got)
		}
	}
}
