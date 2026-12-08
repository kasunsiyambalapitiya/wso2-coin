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
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// adminSeed is the part of design §4 the catalog management tests start from: Fire Marshal (5 coins, a yearly limit
// of 1, People Operations), Volunteer (the organizer) and the automatic 3-month tenure activity, each under its own
// sub-category and category. Tasks 11 and 12 build the rest through the repository's own writes.
func adminSeed() repository.CatalogSeed {
	return repository.CatalogSeed{
		Categories: []repository.SeedCategory{
			{ID: "culture", Name: "Culture", Caption: "Onboarding, safety"},
			{ID: "sustainability", Name: "Sustainability", Caption: "Volunteering, mentoring, CSR"},
			{ID: "tenure", Name: "Tenure", Caption: "Added automatically"},
		},
		Subcategories: []repository.SeedSubcategory{
			{ID: "safety", CategoryID: "culture", Name: "Safety"},
			{ID: "volunteering", CategoryID: "sustainability", Name: "Volunteering"},
			{ID: "tenure-fixed-term", CategoryID: "tenure", Name: "Interns and 1-year fixed-term"},
		},
		Activities: []repository.SeedActivity{
			{ID: "fire-marshal", SubcategoryID: "safety", Name: "Fire Marshal (for the year)",
				Coins: 5, MaxPerYear: perYear(1), Approver: catalog.ApproverPeopleOps},
			{ID: "volunteer", SubcategoryID: "volunteering", Name: "Take part in a CSR, community, environmental or blood donation activity",
				Coins: 5, Approver: catalog.ApproverOrganizer},
			{ID: "tenure-3-months", SubcategoryID: "tenure-fixed-term", Name: "3 months of service (once)",
				Coins: 5, MaxPerYear: perYear(1), LimitText: "Once", Approver: catalog.ApproverAutomatic},
		},
	}
}

var ada = repository.Actor{Email: "ada@wso2.com", Name: "Ada Admin"}

func openAdmin(t *testing.T) (*sql.DB, *repository.Store) {
	t.Helper()
	db := testdb.Open(t)
	s := repository.New(db)
	if err := s.SyncCatalog(context.Background(), adminSeed()); err != nil {
		t.Fatal(err)
	}
	return db, s
}

func fields(name string) catalog.ActivityFields {
	return catalog.ActivityFields{Name: name, Coins: 5, Approver: catalog.ApproverPeopleOps}
}

func mustActivity(t *testing.T, s *repository.Store, sub, name string) string {
	t.Helper()
	a, err := s.CreateActivity(context.Background(), ada, sub, fields(name))
	if err != nil {
		t.Fatalf("create activity %q: %v", name, err)
	}
	return a.ID
}

func mustSubcategory(t *testing.T, s *repository.Store, category, name string) string {
	t.Helper()
	sc, err := s.CreateSubcategory(context.Background(), ada, category, catalog.SubcategoryFields{Name: name})
	if err != nil {
		t.Fatalf("create sub-category %q: %v", name, err)
	}
	return sc.ID
}

func mustCategory(t *testing.T, s *repository.Store, name string) string {
	t.Helper()
	c, err := s.CreateCategory(context.Background(), ada, catalog.CategoryFields{Name: name})
	if err != nil {
		t.Fatalf("create category %q: %v", name, err)
	}
	return c.ID
}

type auditRow struct {
	Action, Email string
	Name          sql.NullString
	Before, After sql.NullString
}

// audit returns the audit rows of one item, oldest first.
func audit(t *testing.T, db *sql.DB, kind catalog.Kind, id string) []auditRow {
	t.Helper()
	rows, err := db.Query(`SELECT action, actor_email, actor_name, CAST(before_json AS CHAR), CAST(after_json AS CHAR)
		FROM rw_catalog_audit WHERE entity_type = ? AND entity_id = ? ORDER BY id`, string(kind), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.Action, &r.Email, &r.Name, &r.Before, &r.After); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func jsonValue(t *testing.T, db *sql.DB, doc, path string) string {
	t.Helper()
	return scalar[string](t, db, `SELECT JSON_UNQUOTE(JSON_EXTRACT(CAST(? AS JSON), ?))`, doc, path)
}

func adminActivity(t *testing.T, s *repository.Store, id string) repository.AdminActivity {
	t.Helper()
	tree, err := s.AdminCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range tree {
		for _, sc := range c.Subcategories {
			for _, a := range sc.Activities {
				if a.ID == id {
					return a
				}
			}
		}
	}
	t.Fatalf("activity %s is not in the admin catalog", id)
	return repository.AdminActivity{}
}

// "Volunteer" made twice with `volunteer` already there takes the next free numbered slug each time. Each is
// version 1 with one `created` audit row that holds the fields after, and the actor, lower-cased.
func TestCreateActivityMakesSlug(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	who := repository.Actor{Email: "  Ada@WSO2.com ", Name: "Ada Admin"}
	for _, want := range []string{"volunteer-2", "volunteer-3"} {
		a, err := s.CreateActivity(ctx, who, "volunteering", catalog.ActivityFields{
			Name: " Volunteer ", Hint: " Give a day ", Coins: 5, MaxPerYear: perYear(2), Approver: catalog.ApproverOrganizer,
		})
		if err != nil {
			t.Fatal(err)
		}
		if a.ID != want || a.SubcategoryID != "volunteering" || a.Version != 1 || !a.Active || a.Automatic || a.Claimed {
			t.Fatalf("created %+v, want id %s, version 1, active, not automatic, not claimed", a, want)
		}
		if a.Fields.Name != "Volunteer" || a.Fields.Hint != "Give a day" || a.Fields.Coins != 5 ||
			a.Fields.MaxPerYear == nil || *a.Fields.MaxPerYear != 2 || a.Fields.Approver != catalog.ApproverOrganizer {
			t.Fatalf("created fields %+v", a.Fields)
		}
		rows := audit(t, db, catalog.KindActivity, want)
		if len(rows) != 1 || rows[0].Action != "created" || rows[0].Email != "ada@wso2.com" || rows[0].Name.String != "Ada Admin" ||
			rows[0].Before.Valid || !rows[0].After.Valid {
			t.Fatalf("audit of %s = %+v, want one created row by ada@wso2.com with no before", want, rows)
		}
		if got := jsonValue(t, db, rows[0].After.String, "$.name"); got != "Volunteer" {
			t.Errorf("after name = %q", got)
		}
		if got := jsonValue(t, db, rows[0].After.String, "$.active"); got != "true" {
			t.Errorf("after active = %q", got)
		}
	}
	// It sits last in its sub-category.
	orderOf := func() []string { return idsInOrder(t, db, "rw_activities", "subcategory_id = 'volunteering'") }
	if got, want := orderOf(), []string{"volunteer", "volunteer-2", "volunteer-3"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// With volunteer … volunteer-20 taken, the next one is volunteer-<8 hex>, within the 64-character id.
func TestSlugFallbackAfterTwenty(t *testing.T) {
	ctx := context.Background()
	_, s := openAdmin(t)
	for n := 2; n <= 20; n++ {
		if got := mustActivity(t, s, "volunteering", "Volunteer"); got != "volunteer-"+strconv.Itoa(n) {
			t.Fatalf("slug %d = %q", n, got)
		}
	}
	a, err := s.CreateActivity(ctx, ada, "volunteering", fields("Volunteer"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^volunteer-[0-9a-f]{8}$`).MatchString(a.ID) || len(a.ID) > 64 {
		t.Errorf("slug after 20 = %q, want volunteer-<8 hex>", a.ID)
	}
	b, err := s.CreateActivity(ctx, ada, "volunteering", fields("Volunteer"))
	if err != nil {
		t.Fatal(err)
	}
	if b.ID == a.ID || !regexp.MustCompile(`^volunteer-[0-9a-f]{8}$`).MatchString(b.ID) {
		t.Errorf("second fallback slug = %q (first %q), want another volunteer-<8 hex>", b.ID, a.ID)
	}
}

// A name with no Latin letter or digit has no base, so the id is <kind>-<8 hex>; a long name is cut so the id fits.
func TestSlugForOddNames(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	sinhala := "ශ්‍රී ලංකා"
	cat := mustCategory(t, s, sinhala)
	sub := mustSubcategory(t, s, "culture", sinhala)
	act := mustActivity(t, s, "safety", sinhala)
	for id, prefix := range map[string]string{cat: "category", sub: "subcategory", act: "activity"} {
		if !regexp.MustCompile(`^` + prefix + `-[0-9a-f]{8}$`).MatchString(id) {
			t.Errorf("slug %q, want %s-<8 hex>", id, prefix)
		}
	}
	long, err := s.CreateActivity(ctx, ada, "safety", fields(strings.Repeat("a", 100)))
	if err != nil {
		t.Fatal(err)
	}
	if len(long.ID) > 55 || len(long.ID) == 0 {
		t.Errorf("slug of a 100-character name = %q (%d characters)", long.ID, len(long.ID))
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities WHERE id = ?`, long.ID); n != 1 {
		t.Errorf("%q is not stored", long.ID)
	}
}

// Parallel creates under one parent each get a free slug and their own place in the order.
func TestParallelCreates(t *testing.T) {
	db, s := openAdmin(t)
	const n = 10
	ids := make([]string, n)
	errs := make([]error, n)
	runParallel(n, func(i int) {
		a, err := s.CreateActivity(context.Background(), ada, "volunteering", fields("Volunteer"))
		if a != nil {
			ids[i] = a.ID
		}
		errs[i] = err
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != n {
		t.Errorf("slugs %v are not distinct", ids)
	}
	assertContiguous(t, db, "rw_activities", "subcategory_id = 'volunteering'", 2) // volunteer is 2 in the seed
	// Categories have no parent row to serialise on: the set of categories is what a create locks.
	cids := make([]string, n)
	runParallel(n, func(i int) {
		c, err := s.CreateCategory(context.Background(), ada, catalog.CategoryFields{Name: "Rewards"})
		if err != nil {
			errs[i] = err
			return
		}
		cids[i] = c.ID
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("create category %d: %v", i, err)
		}
	}
	slices.Sort(cids)
	if len(slices.Compact(slices.Clone(cids))) != n {
		t.Errorf("category slugs %v are not distinct", cids)
	}
	assertContiguous(t, db, "rw_categories", "TRUE", 1)
}

// Seeded fire-marshal is at version 0. An update with 0 works and makes it 1; a second one with 0 is stale. The audit
// row holds the coins before and after.
func TestUpdateVersion(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	if v := adminActivity(t, s, "fire-marshal").Version; v != 0 {
		t.Fatalf("seeded version = %d, want 0", v)
	}
	f := fields("Fire Marshal (for the year)")
	f.Coins, f.MaxPerYear = 7, perYear(1)
	a, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f)
	if err != nil {
		t.Fatal(err)
	}
	if a.Version != 1 || a.Fields.Coins != 7 || a.ID != "fire-marshal" || a.SubcategoryID != "safety" {
		t.Fatalf("updated %+v, want version 1 and 7 coins", a)
	}
	if got := adminActivity(t, s, "fire-marshal"); got.Version != 1 || got.Fields.Coins != 7 {
		t.Fatalf("read back %+v", got)
	}

	f.Coins = 9
	if _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); !errors.Is(err, repository.ErrVersionConflict) {
		t.Fatalf("stale update = %v, want ErrVersionConflict", err)
	}
	if got := adminActivity(t, s, "fire-marshal"); got.Version != 1 || got.Fields.Coins != 7 {
		t.Errorf("a refused update changed the row: %+v", got)
	}

	rows := audit(t, db, catalog.KindActivity, "fire-marshal")
	if len(rows) != 1 || rows[0].Action != "updated" || !rows[0].Before.Valid || !rows[0].After.Valid {
		t.Fatalf("audit = %+v, want one updated row", rows)
	}
	if b, a := jsonValue(t, db, rows[0].Before.String, "$.coins"), jsonValue(t, db, rows[0].After.String, "$.coins"); b != "5" || a != "7" {
		t.Errorf("audit coins %s -> %s, want 5 -> 7", b, a)
	}
	for _, key := range []string{"name", "hint", "limitText", "coins", "maxPerYear", "approver", "hackathon", "active", "sortOrder"} {
		if n := scalar[int](t, db, `SELECT JSON_CONTAINS_PATH(CAST(? AS JSON), 'one', ?)`, rows[0].Before.String, "$."+key); n != 1 {
			t.Errorf("before_json has no %q", key)
		}
	}

	if _, err := s.UpdateActivity(ctx, ada, "no-such-activity", 0, f); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("update of an unknown id = %v, want ErrNotFound", err)
	}
}

// Of two updates made with the same version, one wins and the other is stale, whoever the database runs first.
func TestParallelUpdatesOneWins(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for round := range 5 {
		version := round
		errs := make([]error, 6)
		runParallel(len(errs), func(i int) {
			f := fields("Fire Marshal (for the year)")
			f.Coins = 100*round + i + 1
			_, errs[i] = s.UpdateActivity(ctx, ada, "fire-marshal", version, f)
		})
		wins := 0
		for _, err := range errs {
			switch {
			case err == nil:
				wins++
			case !errors.Is(err, repository.ErrVersionConflict):
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: %d updates won with version %d, want 1", round, wins, version)
		}
	}
	if n := len(audit(t, db, catalog.KindActivity, "fire-marshal")); n != 5 {
		t.Errorf("%d audit rows, want 5", n)
	}
}

// Category and sub-category updates go through the same version check.
func TestUpdateCategoryAndSubcategory(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	c, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: " Culture and care ", Caption: ""})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "culture" || c.Name != "Culture and care" || c.Caption != "" || c.Version != 1 || !c.Active {
		t.Fatalf("category %+v", c)
	}
	if _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Again"}); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("stale category update = %v, want ErrVersionConflict", err)
	}
	sc, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Safety first"})
	if err != nil {
		t.Fatal(err)
	}
	if sc.ID != "safety" || sc.CategoryID != "culture" || sc.Name != "Safety first" || sc.Version != 1 {
		t.Fatalf("sub-category %+v", sc)
	}
	if _, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Again"}); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("stale sub-category update = %v, want ErrVersionConflict", err)
	}
	for _, err := range []error{
		func() error {
			_, err := s.UpdateCategory(ctx, ada, "nope", 0, catalog.CategoryFields{Name: "x"})
			return err
		}(),
		func() error {
			_, err := s.UpdateSubcategory(ctx, ada, "nope", 0, catalog.SubcategoryFields{Name: "x"})
			return err
		}(),
	} {
		if !errors.Is(err, repository.ErrNotFound) {
			t.Errorf("update of an unknown id = %v, want ErrNotFound", err)
		}
	}
	rows := audit(t, db, catalog.KindCategory, "culture")
	if len(rows) != 1 || jsonValue(t, db, rows[0].Before.String, "$.name") != "Culture" ||
		jsonValue(t, db, rows[0].After.String, "$.name") != "Culture and care" {
		t.Errorf("category audit = %+v", rows)
	}
	// Sub-categories and categories of one id are told apart by their kind: the two counts do not mix.
	if got := len(audit(t, db, catalog.KindSubcategory, "culture")); got != 0 {
		t.Errorf("sub-category audit rows for the category's id = %d", got)
	}
}

// Fields the rules refuse are refused before anything is written, as the *FieldError the handler turns into a 400;
// AUTOMATIC is never accepted, because a row with it and automatic = false breaks the table's own check.
func TestWritesRefuseBadFields(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	bad := fields("Fine")
	bad.Approver = catalog.ApproverAutomatic
	var fe *catalog.FieldError
	if _, err := s.CreateActivity(ctx, ada, "safety", bad); !errors.As(err, &fe) || fe.Code != catalog.CodeApproverNotAllowed {
		t.Errorf("create with AUTOMATIC = %v, want approver_not_allowed", err)
	}
	if _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, bad); !errors.As(err, &fe) || fe.Code != catalog.CodeApproverNotAllowed {
		t.Errorf("update with AUTOMATIC = %v, want approver_not_allowed", err)
	}
	if _, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "  "}); !errors.As(err, &fe) || fe.Code != catalog.CodeNameRequired {
		t.Errorf("create with a blank name = %v, want name_required", err)
	}
	if _, err := s.CreateSubcategory(ctx, ada, "culture", catalog.SubcategoryFields{}); !errors.As(err, &fe) || fe.Code != catalog.CodeNameRequired {
		t.Errorf("create with no name = %v, want name_required", err)
	}
	// A write with no actor would leave an audit row that names nobody.
	if _, err := s.CreateCategory(ctx, repository.Actor{Email: "  "}, catalog.CategoryFields{Name: "Anonymous"}); err == nil {
		t.Error("a create with no actor was accepted")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE id = 'anonymous'`); n != 0 {
		t.Error("a create with no actor left a row")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Errorf("%d audit rows after refused writes", n)
	}
}

// A blank hint or limit wording is NULL in the table, whether it is created or edited blank; a filled one is kept.
func TestBlankTextIsNull(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	f := fields("Hinted")
	f.Hint, f.LimitText = "  ", "\t"
	a, err := s.CreateActivity(ctx, ada, "safety", f)
	if err != nil {
		t.Fatal(err)
	}
	nulls := func() (hint, limit bool) {
		var h, l sql.NullString
		if err := db.QueryRow(`SELECT hint, limit_text FROM rw_activities WHERE id = ?`, a.ID).Scan(&h, &l); err != nil {
			t.Fatal(err)
		}
		return !h.Valid, !l.Valid
	}
	if h, l := nulls(); !h || !l {
		t.Fatalf("blank hint NULL = %v, blank limit wording NULL = %v, want both", h, l)
	}
	f.Hint, f.LimitText = " Bring a friend ", " Twice "
	if _, err := s.UpdateActivity(ctx, ada, a.ID, 1, f); err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, db, `SELECT CONCAT(hint, '|', limit_text) FROM rw_activities WHERE id = ?`, a.ID); got != "Bring a friend|Twice" {
		t.Errorf("stored %q", got)
	}
	f.Hint, f.LimitText = "", " "
	if _, err := s.UpdateActivity(ctx, ada, a.ID, 2, f); err != nil {
		t.Fatal(err)
	}
	if h, l := nulls(); !h || !l {
		t.Errorf("after clearing: hint NULL = %v, limit wording NULL = %v, want both", h, l)
	}
	rows := audit(t, db, catalog.KindActivity, a.ID)
	if len(rows) != 3 || jsonValue(t, db, rows[2].Before.String, "$.hint") != "Bring a friend" {
		t.Fatalf("audit = %+v", rows)
	}
	if n := scalar[int](t, db, `SELECT JSON_TYPE(JSON_EXTRACT(CAST(? AS JSON), '$.hint')) = 'NULL'`, rows[2].After.String); n != 1 {
		t.Errorf("a cleared hint is not null in after_json: %s", rows[2].After.String)
	}
}

// Raising Fire Marshal from 5 to 12 coins leaves a claim already waiting at 5.
func TestUpdateKeepsClaimSnapshot(t *testing.T) {
	ctx := context.Background()
	_, s := openAdmin(t)
	claim, err := send(s, newClaim(t, s, "sam@wso2.com", "fire-marshal", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Coins != 5 {
		t.Fatalf("claim coins = %d", claim.Coins)
	}
	if !adminActivity(t, s, "fire-marshal").Claimed {
		t.Error("fire-marshal has a claim and is not Claimed")
	}
	f := fields("Fire Marshal (for the year)")
	f.Coins, f.MaxPerYear = 12, perYear(1)
	a, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Claimed || a.Fields.Coins != 12 {
		t.Errorf("updated %+v, want claimed at 12 coins", a)
	}
	got, err := s.ClaimByRequest(ctx, "sam@wso2.com", claim.ClientRequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Coins != 5 || got.Status != "WAITING" || got.ActivityName != "Fire Marshal (for the year)" {
		t.Errorf("claim after the edit: %d coins, %s, %q; want it unchanged at 5, WAITING", got.Coins, got.Status, got.ActivityName)
	}
	if live, err := s.Activity(ctx, "fire-marshal"); err != nil || live.Coins != 12 {
		t.Errorf("the catalog reads %+v, %v; want 12 coins", live, err)
	}
}

// A new item under a retired parent is refused, and leaves nothing behind. An unknown parent is not found.
func TestCreateUnderRetiredParent(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	if _, err := db.Exec(`UPDATE rw_subcategories SET active = FALSE WHERE id = 'safety'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateActivity(ctx, ada, "safety", fields("Fire drill")); !errors.Is(err, repository.ErrParentRetired) {
		t.Errorf("activity under a retired sub-category = %v, want ErrParentRetired", err)
	}
	if _, err := db.Exec(`UPDATE rw_categories SET active = FALSE WHERE id = 'sustainability'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSubcategory(ctx, ada, "sustainability", catalog.SubcategoryFields{Name: "Mentoring"}); !errors.Is(err, repository.ErrParentRetired) {
		t.Errorf("sub-category under a retired category = %v, want ErrParentRetired", err)
	}
	if _, err := s.CreateActivity(ctx, ada, "no-such-sub", fields("Fire drill")); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("activity under an unknown sub-category = %v, want ErrNotFound", err)
	}
	if _, err := s.CreateSubcategory(ctx, ada, "no-such-category", catalog.SubcategoryFields{Name: "Mentoring"}); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("sub-category under an unknown category = %v, want ErrNotFound", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities`) + scalar[int](t, db, `SELECT COUNT(*) FROM rw_subcategories`); n != 6 {
		t.Errorf("%d activities and sub-categories after refused creates, want the seeded 6", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Errorf("%d audit rows after refused creates", n)
	}
}

// shelf is one set of siblings and the table they are in: its ids in shelf order, as the database holds them.
type shelf struct {
	kind  catalog.Kind
	table string
	where string   // picks the set (a constant of this test)
	ids   []string // the siblings in shelf order
}

func (sh shelf) order(t *testing.T, db *sql.DB) []string {
	return idsInOrder(t, db, sh.table, sh.where)
}

// shelves makes three siblings of each kind and a second parent with its own, so a move can be checked against
// the rows it must not touch.
func shelves(t *testing.T, s *repository.Store) []shelf {
	t.Helper()
	// activities: fire-marshal (seeded, sort_order 1 in the sub-category) and two more
	acts := []string{"fire-marshal", mustActivity(t, s, "safety", "Fire drill lead"), mustActivity(t, s, "safety", "First aider")}
	mustActivity(t, s, "volunteering", "Blood donation") // another parent
	subs := []string{"safety", mustSubcategory(t, s, "culture", "Onboarding"), mustSubcategory(t, s, "culture", "Wellbeing")}
	mustSubcategory(t, s, "sustainability", "Mentoring")
	cats := []string{"culture", "sustainability", "tenure"}
	cats = append(cats, mustCategory(t, s, "Achievements"))
	return []shelf{
		{catalog.KindActivity, "rw_activities", "subcategory_id = 'safety'", acts},
		{catalog.KindSubcategory, "rw_subcategories", "category_id = 'culture'", subs},
		{catalog.KindCategory, "rw_categories", "TRUE", cats},
	}
}

// A move swaps an item with its neighbour; up then down restores the order. The first item up, and the last down, do
// nothing and write no audit row. Rows of other parents keep their numbers, and Catalog() follows the order.
func TestMoveWithinParent(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, sh := range shelves(t, s) {
		t.Run(string(sh.kind), func(t *testing.T) {
			ids := sh.ids
			if got := sh.order(t, db); !slices.Equal(got, ids) {
				t.Fatalf("start order %v, want %v", got, ids)
			}
			others := rowsNotIn(t, db, sh)

			if err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[1], true); err != nil {
				t.Fatal(err)
			}
			swapped := slices.Clone(ids)
			swapped[0], swapped[1] = swapped[1], swapped[0]
			if got := sh.order(t, db); !slices.Equal(got, swapped) {
				t.Fatalf("after up: %v, want %v", got, swapped)
			}
			assertContiguous(t, db, sh.table, sh.where, 1)
			if err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[1], false); err != nil {
				t.Fatal(err)
			}
			if got := sh.order(t, db); !slices.Equal(got, ids) {
				t.Fatalf("after up then down: %v, want %v", got, ids)
			}
			// The item's last two audit rows are the two moves (a made item has its `created` row before them).
			rows := audit(t, db, sh.kind, ids[1])
			if len(rows) < 2 {
				t.Fatalf("audit of the moved item = %+v, want two moves", rows)
			}
			rows = rows[len(rows)-2:]
			if rows[0].Action != "moved_up" || rows[1].Action != "moved_down" {
				t.Fatalf("audit of the moved item = %+v, want moved_up, moved_down", rows)
			}
			if b, a := jsonValue(t, db, rows[0].Before.String, "$.sortOrder"), jsonValue(t, db, rows[0].After.String, "$.sortOrder"); b != "2" || a != "1" {
				t.Errorf("moved_up sortOrder %s -> %s, want 2 -> 1", b, a)
			}

			// The edges: nothing changes and nothing is audited.
			last := ids[len(ids)-1]
			before := len(audit(t, db, sh.kind, ids[0])) + len(audit(t, db, sh.kind, last))
			if err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[0], true); err != nil {
				t.Fatalf("first up: %v", err)
			}
			if err := s.MoveCatalogItem(ctx, ada, sh.kind, last, false); err != nil {
				t.Fatalf("last down: %v", err)
			}
			if after := len(audit(t, db, sh.kind, ids[0])) + len(audit(t, db, sh.kind, last)); after != before {
				t.Errorf("an edge move wrote %d audit rows", after-before)
			}
			if got := sh.order(t, db); !slices.Equal(got, ids) {
				t.Errorf("after edge moves: %v, want %v", got, ids)
			}
			if got := rowsNotIn(t, db, sh); !slices.Equal(got, others) {
				t.Errorf("other parents changed:\n got %v\nwant %v", got, others)
			}

			if err := s.MoveCatalogItem(ctx, ada, sh.kind, "no-such-item", true); !errors.Is(err, repository.ErrNotFound) {
				t.Errorf("move of an unknown id = %v, want ErrNotFound", err)
			}
		})
	}

	// The shelf the claim form shows follows the new order.
	if err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", false); err != nil {
		t.Fatal(err)
	}
	tree, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	for _, c := range tree {
		for _, sc := range c.Subcategories {
			if sc.ID == "safety" {
				for _, a := range sc.Activities {
					shown = append(shown, a.ID)
				}
			}
		}
	}
	if got := idsInOrder(t, db, "rw_activities", "subcategory_id = 'safety'"); !slices.Equal(shown, got) || shown[0] == "fire-marshal" {
		t.Errorf("Catalog() shows %v, the table holds %v; want the same, with fire-marshal moved down", shown, got)
	}
	if err := s.MoveCatalogItem(ctx, ada, catalog.KindCategory, "tenure", true); err != nil {
		t.Fatal(err)
	}
	tree, err = s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cats []string
	for _, c := range tree {
		cats = append(cats, c.ID)
	}
	if want := []string{"culture", "tenure", "sustainability"}; !slices.Equal(cats, want) {
		t.Errorf("Catalog() categories %v, want %v", cats, want)
	}
}

// Ten moves at once among one parent's siblings must leave their sort_orders exactly 1…N: two moves that read the
// order and renumbered side by side would leave a duplicate. Run for each kind, three times over.
func TestParallelMoves(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, sh := range shelves(t, s) {
		t.Run(string(sh.kind), func(t *testing.T) {
			rng := rand.New(rand.NewSource(11))
			for round := range 3 {
				const n = 10
				moves := make([]struct {
					id string
					up bool
				}, n)
				for i := range moves {
					moves[i].id, moves[i].up = sh.ids[rng.Intn(len(sh.ids))], rng.Intn(2) == 0
				}
				errs := make([]error, n)
				runParallel(n, func(i int) {
					errs[i] = s.MoveCatalogItem(ctx, ada, sh.kind, moves[i].id, moves[i].up)
				})
				for i, err := range errs {
					if err != nil {
						t.Fatalf("round %d move %d: %v", round, i, err)
					}
				}
				assertContiguous(t, db, sh.table, sh.where, 1)
				if got := sh.order(t, db); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(sh.ids))) {
					t.Fatalf("round %d: the set changed: %v", round, got)
				}
			}
			moved := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit WHERE entity_type = ? AND action LIKE 'moved\_%'`, string(sh.kind))
			if moved == 0 {
				t.Error("no move did anything; the test proves nothing")
			}
		})
	}
}

// An AUTOMATIC activity refuses every write, whatever its version.
func TestAutomaticActivityReadOnly(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	f := fields("Three months")
	if _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", 0, f); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update = %v, want ErrAutomaticActivity", err)
	}
	if _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", 99, f); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update with a stale version = %v, want ErrAutomaticActivity", err)
	}
	for _, up := range []bool{true, false} {
		if err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, "tenure-3-months", up); !errors.Is(err, repository.ErrAutomaticActivity) {
			t.Errorf("move up=%v = %v, want ErrAutomaticActivity", up, err)
		}
	}
	if n := len(audit(t, db, catalog.KindActivity, "tenure-3-months")); n != 0 {
		t.Errorf("%d audit rows for an automatic activity", n)
	}
	if got := adminActivity(t, s, "tenure-3-months"); !got.Automatic || got.Fields.Coins != 5 || got.Fields.Approver != catalog.ApproverAutomatic || got.Version != 0 {
		t.Errorf("automatic activity changed: %+v", got)
	}
}

// Hackathon puts the activity in the hackathon event group; off, the group is NULL. Catalog() reads it.
func TestHackathonSwitch(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	f := fields("Internal hackathon")
	f.Hackathon = true
	a, err := s.CreateActivity(ctx, ada, "safety", f)
	if err != nil {
		t.Fatal(err)
	}
	group := func() sql.NullString {
		var g sql.NullString
		if err := db.QueryRow(`SELECT event_group FROM rw_activities WHERE id = ?`, a.ID).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	catalogGroup := func() string {
		got, err := s.Activity(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.EventGroup
	}
	if g := group(); !g.Valid || g.String != catalog.HackathonGroup || !a.Fields.Hackathon {
		t.Fatalf("created with Hackathon: event_group %v, Hackathon %v", g, a.Fields.Hackathon)
	}
	tree, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var fromTree string
	for _, c := range tree {
		for _, sc := range c.Subcategories {
			for _, x := range sc.Activities {
				if x.ID == a.ID {
					fromTree = x.EventGroup
				}
			}
		}
	}
	if fromTree != catalog.HackathonGroup || catalogGroup() != catalog.HackathonGroup {
		t.Errorf("Catalog() event group %q, Activity() %q, want %q", fromTree, catalogGroup(), catalog.HackathonGroup)
	}
	if !adminActivity(t, s, a.ID).Fields.Hackathon {
		t.Error("AdminCatalog does not show Hackathon")
	}

	f.Hackathon = false
	off, err := s.UpdateActivity(ctx, ada, a.ID, 1, f)
	if err != nil {
		t.Fatal(err)
	}
	if g := group(); g.Valid || off.Fields.Hackathon || catalogGroup() != "" {
		t.Errorf("after switching off: event_group %v, Hackathon %v, Catalog %q; want NULL, false, empty", g, off.Fields.Hackathon, catalogGroup())
	}
	rows := audit(t, db, catalog.KindActivity, a.ID)
	if len(rows) != 2 || jsonValue(t, db, rows[1].Before.String, "$.hackathon") != "true" || jsonValue(t, db, rows[1].After.String, "$.hackathon") != "false" {
		t.Errorf("audit = %+v", rows)
	}
	// A hackathon activity never becomes automatic by being created.
	if got := scalar[bool](t, db, `SELECT automatic FROM rw_activities WHERE id = ?`, a.ID); got {
		t.Error("a created activity is automatic")
	}
}

// AdminCatalog lists every row, retired ones too, in shelf order, with each one's version (its audit rows) and
// whether a claim ever used an activity.
func TestAdminCatalogListsEverything(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	extra := mustActivity(t, s, "safety", "Fire drill lead")
	retiredSub := mustSubcategory(t, s, "culture", "Retired shelf")
	if _, err := db.Exec(`UPDATE rw_subcategories SET active = FALSE WHERE id = ?`, retiredSub); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_activities SET active = FALSE WHERE id = ?`, extra); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture", Caption: "Care"}); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, newClaim(t, s, "sam@wso2.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatal(err)
	}

	tree, err := s.AdminCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, c := range tree {
		shape = append(shape, fmt.Sprintf("%s v%d active=%v caption=%q", c.ID, c.Version, c.Active, c.Caption))
		for _, sc := range c.Subcategories {
			shape = append(shape, fmt.Sprintf("  %s/%s v%d active=%v", sc.CategoryID, sc.ID, sc.Version, sc.Active))
			for _, a := range sc.Activities {
				shape = append(shape, fmt.Sprintf("    %s/%s v%d active=%v automatic=%v claimed=%v coins=%d", a.SubcategoryID, a.ID, a.Version, a.Active, a.Automatic, a.Claimed, a.Fields.Coins))
			}
		}
	}
	want := []string{
		`culture v1 active=true caption="Care"`,
		`  culture/safety v0 active=true`,
		`    safety/fire-marshal v0 active=true automatic=false claimed=true coins=5`,
		`    safety/` + extra + ` v1 active=false automatic=false claimed=false coins=5`,
		`  culture/` + retiredSub + ` v1 active=false`,
		`sustainability v0 active=true caption="Volunteering, mentoring, CSR"`,
		`  sustainability/volunteering v0 active=true`,
		`    volunteering/volunteer v0 active=true automatic=false claimed=false coins=5`,
		`tenure v0 active=true caption="Added automatically"`,
		`  tenure/tenure-fixed-term v0 active=true`,
		`    tenure-fixed-term/tenure-3-months v0 active=true automatic=true claimed=false coins=5`,
	}
	if !reflect.DeepEqual(shape, want) {
		t.Errorf("admin catalog:\n got %q\nwant %q", shape, want)
	}
	tenure := adminActivity(t, s, "tenure-3-months")
	if tenure.Fields.Approver != catalog.ApproverAutomatic || tenure.Fields.LimitText != "Once" ||
		tenure.Fields.MaxPerYear == nil || *tenure.Fields.MaxPerYear != 1 {
		t.Errorf("tenure fields %+v", tenure.Fields)
	}
}

// idsInOrder reads the ids of a set of rows in shelf order. table and where are constants of the tests.
func idsInOrder(t *testing.T, db *sql.DB, table, where string) []string {
	t.Helper()
	rows, err := db.Query("SELECT id FROM " + table + " WHERE " + where + " ORDER BY sort_order, id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// assertContiguous fails unless the set's sort_orders are exactly first, first+1 … (distinct and without a gap).
func assertContiguous(t *testing.T, db *sql.DB, table, where string, first int) {
	t.Helper()
	rows, err := db.Query("SELECT sort_order FROM " + table + " WHERE " + where + " ORDER BY sort_order")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got, want []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		got = append(got, n)
		want = append(want, first+len(want))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sort_orders of %s WHERE %s = %v, want %v", table, where, got, want)
	}
}

// rowsNotIn lists "id:sort_order" of every row of the shelf's table outside the shelf's set, so a move can be checked
// against changing any of them. A category has no other parent: its table has no other rows.
func rowsNotIn(t *testing.T, db *sql.DB, sh shelf) []string {
	t.Helper()
	rows, err := db.Query("SELECT CONCAT(id, ':', sort_order) FROM " + sh.table + " WHERE NOT (" + sh.where + ") ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// runParallel runs f(0) … f(n-1) at once, all released together.
func runParallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			f(i)
		}()
	}
	close(start)
	wg.Wait()
}
