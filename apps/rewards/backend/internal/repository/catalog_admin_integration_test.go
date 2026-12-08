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
	"fmt"
	"reflect"
	"slices"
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

var ada = repository.Actor{Email: "ada@example.com", Name: "Ada Admin"}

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
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture", Caption: "Care"}); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02")); err != nil {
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
