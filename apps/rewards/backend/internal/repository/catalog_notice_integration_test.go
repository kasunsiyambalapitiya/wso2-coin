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
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// People Operations is emailed (catalog_changed) when a Catalog Manager creates an activity or changes its coins, its
// yearly limit, its hackathon switch or its approver: a security review asked for a check on those writes by someone who is not a Catalog
// Manager. The email is queued in the write's own transaction, like the claim emails, so it exists exactly when the
// write committed.

const peopleOpsList = "people-ops@example.com"

// noticeAt is the store's clock in these tests, so the time the email names is known.
var noticeAt = time.Date(2027, 5, 1, 10, 0, 0, 123456000, time.UTC)

// openNotices is the catalog management fixture with email on and People Operations' list set, as the server has
// them with EMAIL_BASE_URL and REWARDS_PEOPLE_OPS_EMAIL.
func openNotices(t *testing.T) (*sql.DB, *repository.Store) {
	t.Helper()
	db, s := openAdmin(t)
	s.SetClock(func() time.Time { return noticeAt })
	s.SetPeopleOpsEmail(peopleOpsList)
	s.EnableEmail()
	return db, s
}

// notices returns the catalog_changed rows, oldest first.
func notices(t *testing.T, db *sql.DB) []outboxRow {
	t.Helper()
	return outboxRows(t, db, `WHERE template = 'catalog_changed'`)
}

// noticeOf decodes a catalog_changed row's payload.
func noticeOf(t *testing.T, r outboxRow) notifications.CatalogChangedEmail {
	t.Helper()
	var e notifications.CatalogChangedEmail
	if err := json.Unmarshal([]byte(r.Payload), &e); err != nil {
		t.Fatalf("payload %s: %v", r.Payload, err)
	}
	return e
}

// payloadKeys are the top-level keys of a stored payload, sorted.
func payloadKeys(t *testing.T, payload string) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// fireMarshal is the seeded fire-marshal activity's fields (5 coins, once a year, People Operations), to edit from.
func fireMarshal() catalog.ActivityFields {
	f := fields("Fire Marshal (for the year)")
	f.MaxPerYear = perYear(1)
	return f
}

// An edit of an activity's coins queues exactly one catalog_changed email to People Operations, keyed by the activity
// and the version the edit made, with the terms before and after, the names of where it sits, who made it and when;
// the stored payload holds nothing of a claim or of evidence, and the outbox job can render it. A second edit, of the
// yearly limit and the approver, queues a second one under the next version. Nothing is logged about either: the
// address, the actor's name and email stay out of the log.
func TestActivityEditOfCoinsQueuesOneNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)
	logs := emailLogs(t)

	f := fireMarshal()
	f.Coins = 50
	a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f)
	if err != nil || !changed || a.Version != 1 {
		t.Fatalf("edit of the coins = %+v, changed %v, %v; want version 1", a, changed, err)
	}
	rows := notices(t, db)
	if len(rows) != 1 {
		t.Fatalf("%d catalog_changed rows, want 1: %+v", len(rows), rows)
	}
	if r := rows[0]; r.To != peopleOpsList || r.Dedupe != "catalog_changed:fire-marshal:1" || r.Status != "PENDING" {
		t.Fatalf("row = %+v, want PENDING to %s keyed catalog_changed:fire-marshal:1", r, peopleOpsList)
	}
	if n := outboxCount(t, db); n != 1 {
		t.Errorf("%d outbox rows, want only the notice", n)
	}
	want := notifications.CatalogChangedEmail{
		Action: notifications.CatalogChanged, ActivityName: "Fire Marshal (for the year)", CategoryName: "Culture", SubcategoryName: "Safety",
		Before:    &notifications.ActivityTerms{Coins: 5, MaxPerYear: perYear(1), Approver: "PEOPLE_OPS"},
		After:     notifications.ActivityTerms{Coins: 50, MaxPerYear: perYear(1), Approver: "PEOPLE_OPS"},
		ChangedBy: "Ada Admin", ChangedAt: noticeAt,
	}
	if got := noticeOf(t, rows[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %+v\nwant      %+v", got, want)
	}
	if got, wantKeys := payloadKeys(t, rows[0].Payload), []string{"action", "activityName", "after", "before", "categoryName",
		"changedAt", "changedBy", "subcategoryName"}; !slices.Equal(got, wantKeys) {
		t.Errorf("payload keys = %v, want %v and nothing else", got, wantKeys)
	}
	r, err := notifications.Render(rows[0].Template, []byte(rows[0].Payload), notifications.Common{WebURL: "https://one.example"})
	if err != nil {
		t.Fatalf("the outbox job cannot render the stored payload: %v", err)
	}
	if r.Subject != "Rewards activity changed: Fire Marshal (for the year)" || !strings.Contains(r.HTML, "5 coins &#8594; 50 coins") {
		t.Errorf("rendered %q / coins row missing", r.Subject)
	}

	f.MaxPerYear, f.Approver = nil, catalog.ApproverLead
	if _, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 1, f); err != nil || !changed {
		t.Fatalf("edit of the limit and the approver = changed %v, %v", changed, err)
	}
	rows = notices(t, db)
	if len(rows) != 2 || rows[1].Dedupe != "catalog_changed:fire-marshal:2" || rows[1].To != peopleOpsList {
		t.Fatalf("rows = %+v, want a second notice keyed catalog_changed:fire-marshal:2", rows)
	}
	second := noticeOf(t, rows[1])
	if !reflect.DeepEqual(second.Before, &notifications.ActivityTerms{Coins: 50, MaxPerYear: perYear(1), Approver: "PEOPLE_OPS"}) ||
		!reflect.DeepEqual(second.After, notifications.ActivityTerms{Coins: 50, Approver: "LEAD"}) {
		t.Errorf("second payload terms = %+v -> %+v, want 50/once/People Operations -> 50/none/Lead", second.Before, second.After)
	}

	for _, leak := range []string{"Ada", "ada@", peopleOpsList, "Fire Marshal"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("the log holds %q: %s", leak, logs.String())
		}
	}
}

// An edit that leaves the coins, the yearly limit, the hackathon switch and the approver as they are queues nothing,
// whatever else it changes (the name, the hint, the limit wording): each is a real change, audited and at a new
// version. A save that changes nothing at all queues nothing either.
func TestActivityEditWithoutTermsQueuesNothing(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)

	edits := []func(f *catalog.ActivityFields){
		func(f *catalog.ActivityFields) { f.Name = "Fire Marshal (the whole year)" },
		func(f *catalog.ActivityFields) { f.Hint = "Ask your floor lead" },
		func(f *catalog.ActivityFields) { f.LimitText = "Once a year" },
	}
	f := fireMarshal()
	for i, edit := range edits {
		edit(&f)
		a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", i, f)
		if err != nil || !changed || a.Version != i+1 {
			t.Fatalf("edit %d = %+v, changed %v, %v; want a change at version %d", i, a, changed, err, i+1)
		}
	}
	a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", len(edits), f)
	if err != nil || changed || a.Version != len(edits) {
		t.Fatalf("a save of the same fields = %+v, changed %v, %v; want no change", a, changed, err)
	}
	if rows := notices(t, db); len(rows) != 0 {
		t.Fatalf("edits that left the terms alone queued %+v, want nothing", rows)
	}
	if got := len(audit(t, db, catalog.KindActivity, "fire-marshal")); got != len(edits) {
		t.Errorf("%d audit rows, want %d: the edits are recorded all the same", got, len(edits))
	}
}

// Switching only the hackathon switch queues exactly one catalog_changed email: it puts the activity under the
// once-per-hackathon rule, so it changes what can be claimed as a yearly limit does. Switching it back queues a second
// one, and an edit of the name alone after that still queues none.
func TestActivityHackathonSwitchQueuesOneNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)

	f := fireMarshal()
	f.Hackathon = true
	if a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err != nil || !changed || a.Version != 1 || !a.Fields.Hackathon {
		t.Fatalf("hackathon on = %+v, changed %v, %v; want version 1, hackathon on", a, changed, err)
	}
	rows := notices(t, db)
	if len(rows) != 1 || rows[0].To != peopleOpsList || rows[0].Dedupe != "catalog_changed:fire-marshal:1" {
		t.Fatalf("rows = %+v, want one notice to %s keyed catalog_changed:fire-marshal:1", rows, peopleOpsList)
	}
	got := noticeOf(t, rows[0])
	wantBefore := &notifications.ActivityTerms{Coins: 5, MaxPerYear: perYear(1), Approver: "PEOPLE_OPS"}
	wantAfter := notifications.ActivityTerms{Coins: 5, MaxPerYear: perYear(1), Hackathon: true, Approver: "PEOPLE_OPS"}
	if got.Action != notifications.CatalogChanged || !reflect.DeepEqual(got.Before, wantBefore) || !reflect.DeepEqual(got.After, wantAfter) {
		t.Fatalf("payload = %s %+v -> %+v, want changed %+v -> %+v", got.Action, got.Before, got.After, wantBefore, wantAfter)
	}
	r, err := notifications.Render(rows[0].Template, []byte(rows[0].Payload), notifications.Common{WebURL: "https://one.example"})
	if err != nil || !strings.Contains(r.HTML, ">No &#8594; Yes<") || strings.Contains(r.HTML, ">Coins</td>") {
		t.Errorf("rendered %v: want the hackathon row No -> Yes and no coins row", err)
	}

	f.Hackathon = false
	if _, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 1, f); err != nil || !changed {
		t.Fatalf("hackathon off = changed %v, %v", changed, err)
	}
	f.Name = "Fire Marshal (the whole year)"
	if _, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 2, f); err != nil || !changed {
		t.Fatalf("rename = changed %v, %v", changed, err)
	}
	rows = notices(t, db)
	if len(rows) != 2 || rows[1].Dedupe != "catalog_changed:fire-marshal:2" || noticeOf(t, rows[1]).After.Hackathon {
		t.Fatalf("rows = %+v, want a second notice (hackathon off) keyed catalog_changed:fire-marshal:2 and none for the rename", rows)
	}
}

// A new activity always queues one catalog_changed email: it sets coins, a yearly limit, the hackathon switch and an
// approver for the first time. The payload has no terms before, and names the actor by email when the token gave no name (the email as the
// audit stores it, trimmed and lower-cased).
func TestActivityCreateQueuesOneNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)

	nameless := repository.Actor{Email: "  Ada@EXAMPLE.com "}
	a, err := s.CreateActivity(ctx, nameless, "safety", catalog.ActivityFields{
		Name: "Fire drill lead", Coins: 20, Approver: catalog.ApproverOrganizerOrPeopleOps,
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := notices(t, db)
	if len(rows) != 1 || rows[0].To != peopleOpsList || rows[0].Dedupe != "catalog_changed:"+a.ID+":1" {
		t.Fatalf("rows = %+v, want one notice to %s keyed catalog_changed:%s:1", rows, peopleOpsList, a.ID)
	}
	want := notifications.CatalogChangedEmail{
		Action: notifications.CatalogCreated, ActivityName: "Fire drill lead", CategoryName: "Culture", SubcategoryName: "Safety",
		After:     notifications.ActivityTerms{Coins: 20, Approver: "ORGANIZER_OR_PEOPLE_OPS"},
		ChangedBy: "ada@example.com", ChangedAt: noticeAt,
	}
	if got := noticeOf(t, rows[0]); !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %+v\nwant      %+v", got, want)
	}
	if keys := payloadKeys(t, rows[0].Payload); slices.Contains(keys, "before") {
		t.Errorf("a create's payload has terms before: %v", keys)
	}
}

// With email off (EnableEmail never called, the server without EMAIL_BASE_URL) a create and an edit of the coins
// queue nothing and go through as before.
func TestCatalogNoticeEmailOff(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	s.SetPeopleOpsEmail(peopleOpsList)

	if _, err := s.CreateActivity(ctx, ada, "safety", fields("Fire drill lead")); err != nil {
		t.Fatal(err)
	}
	f := fireMarshal()
	f.Coins = 50
	if a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err != nil || !changed || a.Fields.Coins != 50 {
		t.Fatalf("edit with email off = %+v, changed %v, %v", a, changed, err)
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d outbox rows with email off, want 0", n)
	}
}

// With email on and no People Operations address (REWARDS_PEOPLE_OPS_EMAIL unset) the email is skipped as any email
// with no recipient is: the write goes through, nothing is queued, and the log says email_skipped with the template
// and the problem once the write has committed, naming no one.
func TestCatalogNoticeWithoutPeopleOpsAddress(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	s.EnableEmail()
	logs := emailLogs(t)

	if _, err := s.CreateActivity(ctx, ada, "safety", fields("Fire drill lead")); err != nil {
		t.Fatal(err)
	}
	f := fireMarshal()
	f.Coins = 50
	if a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err != nil || !changed || a.Fields.Coins != 50 {
		t.Fatalf("edit with no address = %+v, changed %v, %v", a, changed, err)
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d outbox rows with no address, want 0", n)
	}
	got := logs.String()
	if n := strings.Count(got, "msg=email_skipped template=catalog_changed problem=no_recipient"); n != 2 {
		t.Errorf("the log has %d email_skipped lines for catalog_changed, want 2 (the create and the edit): %s", n, got)
	}
	for _, leak := range []string{"Ada", "ada@", "Fire"} {
		if strings.Contains(got, leak) {
			t.Errorf("the log holds %q: %s", leak, got)
		}
	}
}

// A refused write queues nothing: an edit at a stale version (version conflict), and a create under a retired
// sub-category. The email is in the write's transaction, so it goes when the write does.
func TestRefusedCatalogWriteQueuesNoNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)

	f := fireMarshal()
	f.Coins = 50
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err != nil {
		t.Fatal(err)
	}
	f.Coins = 500
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); !errors.Is(err, repository.ErrVersionConflict) {
		t.Fatalf("stale edit = %v, want ErrVersionConflict", err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0); err == nil {
		t.Fatal("retired a sub-category with an active activity")
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, "volunteering", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateActivity(ctx, ada, "volunteering", fields("Beach clean-up")); !errors.Is(err, repository.ErrParentRetired) {
		t.Fatalf("create under a retired sub-category = %v, want ErrParentRetired", err)
	}
	rows := notices(t, db)
	if len(rows) != 1 || rows[0].Dedupe != "catalog_changed:fire-marshal:1" {
		t.Fatalf("rows = %+v, want only the first edit's notice", rows)
	}
	if got := noticeOf(t, rows[0]); got.After.Coins != 50 {
		t.Errorf("the notice says %d coins, want the 50 that were written", got.After.Coins)
	}
}

// A write that fails after its notice was queued leaves no notice: the email is rolled back with the edit. The
// scratch database's claims table is renamed away for the edit, so UpdateActivity fails at IsActivityClaimed, the step
// after queueCatalogNotice; the coins, the audit row and the notice are all gone, and the same edit goes through once
// the table is back.
func TestCatalogNoticeRolledBackWhenALaterStepFails(t *testing.T) {
	ctx := context.Background()
	db, s := openNotices(t)
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	f := fireMarshal()
	f.Coins = 50
	exec("RENAME TABLE rw_claims TO rw_claims_away")
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err == nil {
		t.Fatal("the edit went through with the claims table gone")
	}
	exec("RENAME TABLE rw_claims_away TO rw_claims")
	if rows := notices(t, db); len(rows) != 0 {
		t.Fatalf("a failed edit left %d notices: %+v", len(rows), rows)
	}
	var coins, audits int
	if err := db.QueryRowContext(ctx, "SELECT coins FROM rw_activities WHERE id = 'fire-marshal'").Scan(&coins); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM rw_catalog_audit WHERE entity_type = 'ACTIVITY' AND entity_id = 'fire-marshal'").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if coins != 5 || audits != 0 {
		t.Fatalf("after the failed edit: %d coins and %d audit rows, want 5 and 0", coins, audits)
	}
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); err != nil {
		t.Fatalf("the same edit with the table back: %v", err)
	}
	if rows := notices(t, db); len(rows) != 1 || rows[0].Dedupe != "catalog_changed:fire-marshal:1" {
		t.Fatalf("rows = %+v, want the one notice of the edit that went through", rows)
	}
}

// A move, a retire, a restore and a delete of an activity, and every write to a category or a sub-category, queue no
// catalog_changed email: none changes what a claim pays or who approves it. A retire and a delete queue their own
// catalog_removed email instead (catalog_removal_notice_integration_test.go), and the other writes queue nothing at all.
func TestOtherCatalogWritesQueueNoNotice(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	extra := mustActivity(t, s, "safety", "Fire drill lead") // version 1, made before email is on
	s.SetPeopleOpsEmail(peopleOpsList)
	s.EnableEmail()

	steps := []struct {
		name    string
		removes bool // a retire or a delete, which queues one catalog_removed email
		do      func() error
	}{
		{"move an activity", false, func() error { _, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, extra, true); return err }},
		{"retire an activity", true, func() error { _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, extra, 2); return err }},
		{"restore an activity", false, func() error { _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, extra, 3); return err }},
		{"retire it again", true, func() error { _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, extra, 4); return err }},
		{"delete an activity", true, func() error { return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, extra, 5) }},
		{"create a category", false, func() error {
			_, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Learning"})
			return err
		}},
		{"edit a category", false, func() error {
			_, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture and safety", KeepIcon: true})
			return err
		}},
		{"create a sub-category", false, func() error {
			_, err := s.CreateSubcategory(ctx, ada, "culture", catalog.SubcategoryFields{Name: "Wellbeing"})
			return err
		}},
		{"edit a sub-category", false, func() error {
			_, _, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Safety at work"})
			return err
		}},
		{"move a category", false, func() error {
			_, err := s.MoveCatalogItem(ctx, ada, catalog.KindCategory, "sustainability", true)
			return err
		}},
	}
	removed := 0
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if step.removes {
			removed++
		}
		if rows := notices(t, db); len(rows) != 0 {
			t.Fatalf("%s queued %+v, want no catalog_changed email", step.name, rows)
		}
		if n, r := outboxCount(t, db), len(removals(t, db)); n != removed || r != removed {
			t.Fatalf("after %s: %d outbox rows, %d of them catalog_removed; want %d, all catalog_removed", step.name, n, r, removed)
		}
	}
}
