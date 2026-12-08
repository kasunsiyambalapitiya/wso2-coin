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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// "Volunteer" made twice with `volunteer` already there takes the next free numbered slug each time. Each is
// version 1 with one `created` audit row that holds the fields after, and the actor, lower-cased.
func TestCreateActivityMakesSlug(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	who := repository.Actor{Email: "  Ada@EXAMPLE.com ", Name: "Ada Admin"}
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
		if len(rows) != 1 || rows[0].Action != "created" || rows[0].Email != "ada@example.com" || rows[0].Name.String != "Ada Admin" ||
			rows[0].Before.Valid || !rows[0].After.Valid {
			t.Fatalf("audit of %s = %+v, want one created row by ada@example.com with no before", want, rows)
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

// A deleted item's slug is never given to another item: its audit rows outlive it, and a new item under the same id
// would start with the old one's history and a version that is not 1. A create after a delete of the same name takes
// the next free slug, for each kind; the new item has one row (its own `created`) and is at version 1, and the old
// slug's history stays as it was.
func TestDeletedSlugIsNotReused(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	kinds := []struct {
		kind   catalog.Kind
		slug   string
		create func() (id string, version int)
		del    func(id string, version int) error
	}{
		{catalog.KindCategory, "short-lived-category", func() (string, int) {
			c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Short-lived category"})
			if err != nil {
				t.Fatal(err)
			}
			return c.ID, c.Version
		}, func(id string, v int) error { return s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, id, v) }},
		{catalog.KindSubcategory, "short-lived-shelf", func() (string, int) {
			c, err := s.CreateSubcategory(ctx, ada, "culture", catalog.SubcategoryFields{Name: "Short-lived shelf"})
			if err != nil {
				t.Fatal(err)
			}
			return c.ID, c.Version
		}, func(id string, v int) error { return s.DeleteCatalogItem(ctx, ada, catalog.KindSubcategory, id, v) }},
		{catalog.KindActivity, "short-lived-activity", func() (string, int) {
			a, err := s.CreateActivity(ctx, ada, "safety", fields("Short-lived activity"))
			if err != nil {
				t.Fatal(err)
			}
			return a.ID, a.Version
		}, func(id string, v int) error { return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, id, v) }},
	}
	for _, k := range kinds {
		t.Run(string(k.kind), func(t *testing.T) {
			id, v := k.create()
			if id != k.slug || v != 1 {
				t.Fatalf("first create = %s v%d, want %s v1", id, v, k.slug)
			}
			if err := k.del(id, v); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{k.slug + "-2", k.slug + "-3"} {
				id, v := k.create()
				if id != want || v != 1 {
					t.Fatalf("create after a delete = %s v%d, want %s v1 (the deleted slug is not reused)", id, v, want)
				}
				if rows := audit(t, db, k.kind, id); len(rows) != 1 || rows[0].Action != "created" {
					t.Errorf("history of %s = %+v, want its own created row only", id, rows)
				}
				if err := k.del(id, v); err != nil {
					t.Fatal(err)
				}
			}
			if rows := audit(t, db, k.kind, k.slug); len(rows) != 2 || rows[0].Action != "created" || rows[1].Action != "deleted" {
				t.Errorf("history of the deleted %s = %+v, want created and deleted", k.slug, rows)
			}
		})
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

// The first categories of an empty catalog, made at the same moment, each get their own place: with no row yet there
// is nothing to lock by row, so the set is locked by name.
func TestParallelFirstCategoryCreates(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	const n = 8
	errs := make([]error, n)
	runParallel(n, func(i int) {
		_, errs[i] = s.CreateCategory(context.Background(), ada, catalog.CategoryFields{Name: "Culture"})
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	assertContiguous(t, db, tblCategories, "TRUE", 1)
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
	a, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f)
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
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f); !errors.Is(err, repository.ErrVersionConflict) {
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

	if _, _, err := s.UpdateActivity(ctx, ada, "no-such-activity", 0, f); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("update of an unknown id = %v, want ErrNotFound", err)
	}
}

// A PUT whose fields are the ones the item already has changes nothing: the item comes back at its current version,
// changed is false, and no audit row is written and no version is spent (the next edit still names the same version).
// A stale version is refused all the same. Each kind; the fields are given with the blanks the store trims.
func TestUpdateThatChangesNothing(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	rows := func(k catalog.Kind, id string) int { return len(audit(t, db, k, id)) }

	same := fields("  Fire Marshal (for the year) ")
	same.MaxPerYear = perYear(1) // the seeded row: 5 coins, once a year, People Operations, no hint, no limit wording
	a, changed, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, same)
	if err != nil || changed || a.Version != 0 || a.ID != "fire-marshal" || a.Fields.Coins != 5 || !a.Active {
		t.Fatalf("activity PUT of its own fields = %+v, changed %v, %v; want the item at version 0, unchanged", a, changed, err)
	}
	c, changed, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture", Caption: "Onboarding, safety"})
	if err != nil || changed || c.Version != 0 || c.Name != "Culture" || c.Caption != "Onboarding, safety" {
		t.Fatalf("category PUT of its own fields = %+v, changed %v, %v; want the item at version 0, unchanged", c, changed, err)
	}
	sc, changed, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Safety"})
	if err != nil || changed || sc.Version != 0 || sc.Name != "Safety" || sc.CategoryID != "culture" {
		t.Fatalf("sub-category PUT of its own fields = %+v, changed %v, %v; want the item at version 0, unchanged", sc, changed, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Fatalf("%d audit rows after three PUTs that changed nothing", n)
	}

	// No version was spent: a real change at version 0 is accepted and makes version 1; the same PUT again at version
	// 1 changes nothing and stays at 1; with the old version it is stale, as any write is.
	edited := same
	edited.Coins = 9
	a, changed, err = s.UpdateActivity(ctx, ada, "fire-marshal", 0, edited)
	if err != nil || !changed || a.Version != 1 || a.Fields.Coins != 9 {
		t.Fatalf("a change at version 0 = %+v, changed %v, %v; want version 1", a, changed, err)
	}
	a, changed, err = s.UpdateActivity(ctx, ada, "fire-marshal", 1, edited)
	if err != nil || changed || a.Version != 1 || a.Fields.Coins != 9 {
		t.Fatalf("a repeat at version 1 = %+v, changed %v, %v; want the item at version 1, unchanged", a, changed, err)
	}
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, edited); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("a repeat with the stale version = %v, want ErrVersionConflict", err)
	}
	if got := rows(catalog.KindActivity, "fire-marshal"); got != 1 {
		t.Errorf("fire-marshal has %d audit rows, want the one real change", got)
	}
	// A change to the claimed flag is not one: the item reports whether a claim used it.
	if _, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatal(err)
	}
	if a, changed, err = s.UpdateActivity(ctx, ada, "fire-marshal", 1, edited); err != nil || changed || !a.Claimed || a.Version != 1 {
		t.Errorf("a repeat of a claimed activity = %+v, changed %v, %v; want it claimed, at version 1, unchanged", a, changed, err)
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
			_, _, errs[i] = s.UpdateActivity(ctx, ada, "fire-marshal", version, f)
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
	c, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: " Culture and care ", Caption: ""})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "culture" || c.Name != "Culture and care" || c.Caption != "" || c.Version != 1 || !c.Active {
		t.Fatalf("category %+v", c)
	}
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Again"}); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("stale category update = %v, want ErrVersionConflict", err)
	}
	sc, _, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Safety first"})
	if err != nil {
		t.Fatal(err)
	}
	if sc.ID != "safety" || sc.CategoryID != "culture" || sc.Name != "Safety first" || sc.Version != 1 {
		t.Fatalf("sub-category %+v", sc)
	}
	if _, _, err := s.UpdateSubcategory(ctx, ada, "safety", 0, catalog.SubcategoryFields{Name: "Again"}); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("stale sub-category update = %v, want ErrVersionConflict", err)
	}
	for _, err := range []error{
		func() error {
			_, _, err := s.UpdateCategory(ctx, ada, "nope", 0, catalog.CategoryFields{Name: "x"})
			return err
		}(),
		func() error {
			_, _, err := s.UpdateSubcategory(ctx, ada, "nope", 0, catalog.SubcategoryFields{Name: "x"})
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
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, bad); !errors.As(err, &fe) || fe.Code != catalog.CodeApproverNotAllowed {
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
	if _, _, err := s.UpdateActivity(ctx, ada, a.ID, 1, f); err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, db, `SELECT CONCAT(hint, '|', limit_text) FROM rw_activities WHERE id = ?`, a.ID); got != "Bring a friend|Twice" {
		t.Errorf("stored %q", got)
	}
	f.Hint, f.LimitText = "", " "
	if _, _, err := s.UpdateActivity(ctx, ada, a.ID, 2, f); err != nil {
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

// A catalog edit never changes a claim already sent (M11): raising Fire Marshal from 5 to 12 coins, renaming it and
// giving it another approver leaves a claim already waiting with the 5 coins, the name and the approver it was sent
// with.
func TestUpdateKeepsClaimSnapshot(t *testing.T) {
	ctx := context.Background()
	_, s := openAdmin(t)
	claim, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Coins != 5 || claim.ActivityName != "Fire Marshal (for the year)" || claim.ApproverKind != catalog.ApproverPeopleOps {
		t.Fatalf("the claim as sent: %d coins, %q, %s", claim.Coins, claim.ActivityName, claim.ApproverKind)
	}
	if !adminActivity(t, s, "fire-marshal").Claimed {
		t.Error("fire-marshal has a claim and is not Claimed")
	}
	f := fields("Fire Marshal (renamed)")
	f.Coins, f.MaxPerYear, f.Approver = 12, perYear(1), catalog.ApproverLead
	a, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, f)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Claimed || a.Fields.Coins != 12 || a.Fields.Name != "Fire Marshal (renamed)" || a.Fields.Approver != catalog.ApproverLead {
		t.Errorf("updated %+v, want claimed, renamed, at 12 coins and the lead's approval", a)
	}
	got, err := s.ClaimByRequest(ctx, "sam@example.com", claim.ClientRequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Coins != 5 || got.Status != "WAITING" || got.ActivityName != "Fire Marshal (for the year)" || got.ApproverKind != catalog.ApproverPeopleOps {
		t.Errorf("claim after the edit: %d coins, %s, %q, approver %s; want it unchanged at 5, WAITING, the old name, PEOPLE_OPS",
			got.Coins, got.Status, got.ActivityName, got.ApproverKind)
	}
	if live, err := s.Activity(ctx, "fire-marshal"); err != nil || live.Coins != 12 || live.Name != "Fire Marshal (renamed)" || live.Approver != catalog.ApproverLead {
		t.Errorf("the catalog reads %+v, %v; want 12 coins, the new name and the lead's approval", live, err)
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

// An AUTOMATIC activity refuses every write, whatever its version.
func TestAutomaticActivityReadOnly(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	f := fields("Three months")
	if _, _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", 0, f); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update = %v, want ErrAutomaticActivity", err)
	}
	if _, _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", 99, f); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update with a stale version = %v, want ErrAutomaticActivity", err)
	}
	// The activity as GET /admin/catalog shows it, sent back unchanged, and one with a field the rules refuse: the
	// refusal of the activity comes before the field rules (the approver AUTOMATIC is one of them for any other
	// activity), not after.
	read := adminActivity(t, s, "tenure-3-months")
	if _, _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", read.Version, read.Fields); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update with the activity's own fields = %v, want ErrAutomaticActivity", err)
	}
	bad := read.Fields
	bad.Coins = 0
	bad.Name = ""
	if _, _, err := s.UpdateActivity(ctx, ada, "tenure-3-months", 0, bad); !errors.Is(err, repository.ErrAutomaticActivity) {
		t.Errorf("update with fields the rules refuse = %v, want ErrAutomaticActivity", err)
	}
	// The field rules still come first for any other activity, and for an unknown one (404 is the store's, after them).
	var fe *catalog.FieldError
	other := read.Fields
	if _, _, err := s.UpdateActivity(ctx, ada, "fire-marshal", 0, other); !errors.As(err, &fe) || fe.Code != "approver_not_allowed" {
		t.Errorf("update of an ordinary activity to AUTOMATIC = %v, want approver_not_allowed", err)
	}
	if _, _, err := s.UpdateActivity(ctx, ada, "nowhere", 0, bad); !errors.As(err, &fe) {
		t.Errorf("update of an unknown activity with bad fields = %v, want a field error", err)
	}
	if _, _, err := s.UpdateActivity(ctx, ada, "nowhere", 0, fields("Fine")); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("update of an unknown activity = %v, want ErrNotFound", err)
	}
	for _, up := range []bool{true, false} {
		if _, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, "tenure-3-months", up); !errors.Is(err, repository.ErrAutomaticActivity) {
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
	off, _, err := s.UpdateActivity(ctx, ada, a.ID, 1, f)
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

// The audit row's time is the store's clock, not the database's, so a test can pin it: every kind of write, one
// clock reading each.
func TestAuditTimeIsTheStoreClock(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	at := time.Date(2027, 5, 1, 10, 0, 0, 123456000, time.UTC)
	s.SetClock(func() time.Time { return at })

	a, err := s.CreateActivity(ctx, ada, "safety", fields("Clocked")) // version 1
	if err != nil {
		t.Fatal(err)
	}
	writes := []struct {
		action string
		do     func() error
	}{
		{"updated", func() error { _, _, err := s.UpdateActivity(ctx, ada, a.ID, 1, fields("Clocked again")); return err }},
		{"moved_up", func() error { _, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, a.ID, true); return err }},
		{"retired", func() error { _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, a.ID, 3); return err }},
		{"restored", func() error { _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindActivity, a.ID, 4); return err }},
		{"retired", func() error { _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, a.ID, 5); return err }},
		{"deleted", func() error { return s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, a.ID, 6) }},
	}
	want := []string{"created"}
	for _, w := range writes {
		if err := w.do(); err != nil {
			t.Fatalf("%s: %v", w.action, err)
		}
		want = append(want, w.action)
	}
	if got := auditActions(t, db, catalog.KindActivity, a.ID); !slices.Equal(got, want) {
		t.Fatalf("audit actions = %v, want %v", got, want)
	}
	rows, err := db.Query(`SELECT at FROM rw_catalog_audit WHERE entity_id = ? ORDER BY id`, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var got time.Time
		if err := rows.Scan(&got); err != nil {
			t.Fatal(err)
		}
		if !got.Equal(at) {
			t.Errorf("audit row %d at %s, want the clock's %s", n, got.Format(time.RFC3339Nano), at.Format(time.RFC3339Nano))
		}
		n++
	}
	if n != len(want) {
		t.Errorf("%d audit rows, want %d", n, len(want))
	}

	// The clock moves on: the next write is stamped with the new reading.
	later := at.Add(31 * 24 * time.Hour)
	s.SetClock(func() time.Time { return later })
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatal(err)
	}
	if got := scalar[time.Time](t, db, `SELECT at FROM rw_catalog_audit WHERE entity_id = 'volunteer'`); !got.Equal(later) {
		t.Errorf("later write at %s, want %s", got, later)
	}
}
