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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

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

// A move swaps an item with its neighbour; up then down restores the order. The first item up, and the last down, do
// nothing, write no audit row and report no change (the handler then logs no catalog_changed line). Rows of other
// parents keep their numbers, and Catalog() follows the order. Every item here is active; the retired ones are
// TestMoveSkipsRetiredSiblings's.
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

			if changed, err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[1], true); err != nil || !changed {
				t.Fatalf("move up = %v, %v, want a change", changed, err)
			}
			swapped := slices.Clone(ids)
			swapped[0], swapped[1] = swapped[1], swapped[0]
			if got := sh.order(t, db); !slices.Equal(got, swapped) {
				t.Fatalf("after up: %v, want %v", got, swapped)
			}
			assertContiguous(t, db, sh.table, sh.where, 1)
			if changed, err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[1], false); err != nil || !changed {
				t.Fatalf("move down = %v, %v, want a change", changed, err)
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
			if changed, err := s.MoveCatalogItem(ctx, ada, sh.kind, ids[0], true); err != nil || changed {
				t.Fatalf("first up = %v, %v, want no change and no error", changed, err)
			}
			if changed, err := s.MoveCatalogItem(ctx, ada, sh.kind, last, false); err != nil || changed {
				t.Fatalf("last down = %v, %v, want no change and no error", changed, err)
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

			if _, err := s.MoveCatalogItem(ctx, ada, sh.kind, "no-such-item", true); !errors.Is(err, repository.ErrNotFound) {
				t.Errorf("move of an unknown id = %v, want ErrNotFound", err)
			}
		})
	}

	// The shelf the claim form shows follows the new order.
	if _, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, "fire-marshal", false); err != nil {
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
	if _, err := s.MoveCatalogItem(ctx, ada, catalog.KindCategory, "tenure", true); err != nil {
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

// setActive sets a row's active flag straight in the table: the test is about how a move treats a retired sibling, not
// about the rules of a retirement (a category with an active sub-category cannot be retired). The table is the
// shelf's own, a constant of the test.
func (sh shelf) setActive(t *testing.T, db *sql.DB, id string, active bool) {
	t.Helper()
	if _, err := db.Exec("UPDATE "+sh.table+" SET active = ? WHERE id = ?", active, id); err != nil {
		t.Fatal(err)
	}
}

// An active item swaps with the nearest ACTIVE sibling in the direction of the move; a retired row between them
// keeps its place in the renumbering (it is only seen with "Show retired", so one click is one visible step). An
// active item with only retired rows beyond it is at its edge: no change, no audit row. A retired item moves among
// all its siblings. Each kind, with a retired row between two active ones.
func TestMoveSkipsRetiredSiblings(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, sh := range shelves(t, s) {
		t.Run(string(sh.kind), func(t *testing.T) {
			a, r, b, rest := sh.ids[0], sh.ids[1], sh.ids[2], sh.ids[3:]
			order := func(ids ...string) []string { return append(ids, rest...) }
			sh.setActive(t, db, r, false)
			others := rowsNotIn(t, db, sh)
			audits := func(ids ...string) (n int) {
				for _, id := range ids {
					n += len(audit(t, db, sh.kind, id))
				}
				return n
			}
			move := func(id string, up, wantChange bool, want []string) {
				t.Helper()
				before := audits(sh.ids...)
				changed, err := s.MoveCatalogItem(ctx, ada, sh.kind, id, up)
				if err != nil || changed != wantChange {
					t.Fatalf("move %s up=%v = %v, %v, want changed=%v", id, up, changed, err, wantChange)
				}
				if got := sh.order(t, db); !slices.Equal(got, want) {
					t.Fatalf("after moving %s up=%v: %v, want %v", id, up, got, want)
				}
				assertContiguous(t, db, sh.table, sh.where, 1)
				wantRows := 0
				if wantChange {
					wantRows = 1
				}
				if got := audits(sh.ids...) - before; got != wantRows {
					t.Errorf("moving %s wrote %d audit rows, want %d", id, got, wantRows)
				}
			}

			// [a, r, b]: b up passes the retired r and swaps with a. r keeps the middle place.
			move(b, true, true, order(b, r, a))
			rows := audit(t, db, sh.kind, b)
			if last := rows[len(rows)-1]; last.Action != "moved_up" ||
				jsonValue(t, db, last.Before.String, "$.sortOrder") != "3" || jsonValue(t, db, last.After.String, "$.sortOrder") != "1" {
				t.Errorf("audit of %s = %+v, want a moved_up from place 3 to 1", b, last)
			}
			// [b, r, a]: b down passes r the other way.
			move(b, false, true, order(a, r, b))
			// The retired row itself moves among all its siblings: up past a.
			move(r, true, true, order(r, a, b))
			// [r, a, b]: a is the first active sibling, with only a retired row above it: an edge.
			move(a, true, false, order(r, a, b))
			// A retired item at the edge is an edge too.
			move(r, true, false, order(r, a, b))
			if got := rowsNotIn(t, db, sh); !slices.Equal(got, others) {
				t.Errorf("other parents changed:\n got %v\nwant %v", got, others)
			}
			// Down from the other side: retire b as well, so a has only retired rows below it as well.
			if len(rest) == 0 {
				sh.setActive(t, db, b, false)
				move(a, false, false, order(r, a, b))
				sh.setActive(t, db, b, true)
			}
		})
	}
}

// A move is audited on the moved item only. The renumbering of the siblings (the swap partner and every row whose
// place changes, an AUTOMATIC activity's included) is not a change to them: it writes no audit row for them and does
// not change their version. So when an earlier delete left a gap, the moved item's own row can show the same place
// before and after, since the renumbering closed the gap and the item ended where it began.
func TestMoveAuditsOnlyTheMovedItem(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)

	// Under the tenure sub-category, the AUTOMATIC row is made to sit last with a gap before it, as a delete of
	// siblings leaves one: [a, b, tenure-3-months], places 4, 5 and 9.
	a := mustActivity(t, s, "tenure-fixed-term", "Aa")
	b := mustActivity(t, s, "tenure-fixed-term", "Bb")
	if _, err := db.Exec(`UPDATE rw_activities SET sort_order = 9 WHERE id = 'tenure-3-months'`); err != nil {
		t.Fatal(err)
	}
	for id, place := range map[string]int{a: 4, b: 5} {
		if got := scalar[int](t, db, `SELECT sort_order FROM rw_activities WHERE id = ?`, id); got != place {
			t.Fatalf("%s is at place %d, want %d", id, got, place)
		}
	}
	order := func() []string { return idsInOrder(t, db, "rw_activities", "subcategory_id = 'tenure-fixed-term'") }
	if got := order(); !slices.Equal(got, []string{a, b, "tenure-3-months"}) {
		t.Fatalf("order before = %v", got)
	}

	// b up swaps with a; the renumbering moves the AUTOMATIC row from 9 to 3.
	if changed, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, b, true); err != nil || !changed {
		t.Fatalf("move = %v, %v", changed, err)
	}
	if got := order(); !slices.Equal(got, []string{b, a, "tenure-3-months"}) {
		t.Fatalf("order after = %v", got)
	}
	if got := scalar[int](t, db, `SELECT sort_order FROM rw_activities WHERE id = 'tenure-3-months'`); got != 3 {
		t.Fatalf("the AUTOMATIC row's place = %d, want 3 (renumbered)", got)
	}
	if rows := audit(t, db, catalog.KindActivity, "tenure-3-months"); len(rows) != 0 {
		t.Errorf("the renumbered AUTOMATIC row has audit rows: %+v", rows)
	}
	if v := adminActivity(t, s, "tenure-3-months").Version; v != 0 {
		t.Errorf("the renumbered AUTOMATIC row is at version %d, want 0", v)
	}
	if rows := audit(t, db, catalog.KindActivity, a); len(rows) != 1 || rows[0].Action != "created" {
		t.Errorf("the swap partner's audit = %+v, want its created row alone", rows)
	}
	if v := adminActivity(t, s, a).Version; v != 1 {
		t.Errorf("the swap partner is at version %d, want 1", v)
	}
	rows := audit(t, db, catalog.KindActivity, b)
	if len(rows) != 2 || rows[1].Action != "moved_up" ||
		jsonValue(t, db, rows[1].Before.String, "$.sortOrder") != "5" || jsonValue(t, db, rows[1].After.String, "$.sortOrder") != "1" {
		t.Errorf("the moved item's audit = %+v, want created, then moved_up from place 5 to 1", rows)
	}

	// A gap left by a delete: places [x: 1, c: 2, d: 3] and x deleted leave [c: 2, d: 3]; c down renumbers to
	// [c: 1, d: 2] and swaps to [d: 1, c: 2]. c ends at its old place 2: its row says 2 before and 2 after, and d,
	// which went from 3 to 1, has no row. The places are set here, as the delete would have left them.
	c := mustActivity(t, s, "volunteering", "Cc")
	d := mustActivity(t, s, "volunteering", "Dd")
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, "volunteer", 0); err != nil {
		t.Fatal(err)
	}
	for id, place := range map[string]int{c: 2, d: 3} {
		if _, err := db.Exec(`UPDATE rw_activities SET sort_order = ? WHERE id = ?`, place, id); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := s.MoveCatalogItem(ctx, ada, catalog.KindActivity, c, false); err != nil || !changed {
		t.Fatalf("move after the delete = %v, %v", changed, err)
	}
	if got := idsInOrder(t, db, "rw_activities", "subcategory_id = 'volunteering'"); !slices.Equal(got, []string{d, c}) {
		t.Fatalf("order after the gap move = %v", got)
	}
	rows = audit(t, db, catalog.KindActivity, c)
	if len(rows) != 2 || rows[1].Action != "moved_down" ||
		jsonValue(t, db, rows[1].Before.String, "$.sortOrder") != "2" || jsonValue(t, db, rows[1].After.String, "$.sortOrder") != "2" {
		t.Errorf("the moved item's audit = %+v, want created, then moved_down from place 2 to 2", rows)
	}
	if rows := audit(t, db, catalog.KindActivity, d); len(rows) != 1 || rows[0].Action != "created" {
		t.Errorf("the renumbered sibling's audit = %+v, want its created row alone", rows)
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
					_, errs[i] = s.MoveCatalogItem(ctx, ada, sh.kind, moves[i].id, moves[i].up)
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

// Creates and moves of categories at the same moment (a new category's id can sort before every seeded one, which a
// scan of the set that is already under way does not reach): the shelf is exactly 1 … N afterwards, every create is
// there once, and no write fails. Categories have no parent row, so the whole set is locked by one lock for the
// database (catalogSetLock).
func TestCategoryCreateAndMoveInParallel(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	seeded := []string{"culture", "sustainability", "tenure"}
	rng := rand.New(rand.NewSource(5))
	made := 0
	for round := range 8 {
		const n = 12
		picks, ups := make([]string, n), make([]bool, n)
		for i := range picks {
			picks[i], ups[i] = seeded[rng.Intn(len(seeded))], rng.Intn(2) == 0
		}
		errs := make([]error, n)
		runParallel(n, func(i int) {
			if i%2 == 0 {
				_, errs[i] = s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: fmt.Sprintf("Aaa %d %d", round, i)})
				return
			}
			_, errs[i] = s.MoveCatalogItem(ctx, ada, catalog.KindCategory, picks[i], ups[i])
		})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d write %d: %v", round, i, err)
			}
		}
		made += n / 2
		assertContiguous(t, db, tblCategories, "TRUE", 1)
		if got := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`); got != len(seeded)+made {
			t.Fatalf("round %d: %d categories, want %d", round, got, len(seeded)+made)
		}
	}
}

// catalogSetLock is the name of the lock that serialises the writes to the set of categories: one per database
// (user locks belong to the server), within MySQL's 64 characters.
func catalogSetLock(t *testing.T, conn *sql.Conn) string {
	t.Helper()
	var name string
	if err := conn.QueryRowContext(context.Background(),
		`SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':catalog-categories')`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if len(name) != 43 { // catalog_admin_lock.go says 43 of MySQL's 64
		t.Fatalf("lock name %q is %d characters, want 43 (MySQL allows 64)", name, len(name))
	}
	return name
}

// Every write to the set of categories (a create, a move, a retire, a restore, a delete) waits for the database's
// category lock, and the lock is the database's own: another database on the same server is not held up by it. An
// edit of one category's fields (UpdateCategory) is not a write to the set and takes no lock: it changes neither the
// order nor who is there, and TestCategoryWriteBusyOverTheStore shows it goes through while the lock is held.
func TestCategoryLockIsPerDatabaseAndTakenByEveryWriteToTheCategorySet(t *testing.T) {
	ctx := context.Background()
	db1, s1 := openAdmin(t)
	_, s2 := openAdmin(t)

	conn, err := db1.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	name := catalogSetLock(t, conn)
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 0)`, name).Scan(&got); err != nil || got.Int64 != 1 {
		t.Fatalf("test could not take the lock: %v, %v", got, err)
	}

	writes := map[string]func() error{
		"create": func() error {
			_, err := s1.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Held up"})
			return err
		},
		"move":    func() error { _, err := s1.MoveCatalogItem(ctx, ada, catalog.KindCategory, "tenure", true); return err },
		"retire":  func() error { _, err := s1.RetireCatalogItem(ctx, ada, catalog.KindCategory, "tenure", 0); return err },
		"restore": func() error { _, err := s1.RestoreCatalogItem(ctx, ada, catalog.KindCategory, "tenure", 0); return err },
		"delete":  func() error { return s1.DeleteCatalogItem(ctx, ada, catalog.KindCategory, "tenure", 0) },
	}
	done := make(map[string]chan error, len(writes))
	for w, f := range writes {
		ch := make(chan error, 1)
		done[w] = ch
		go func() { ch <- f() }()
	}

	// The other database is not held up.
	finished := make(chan error, 1)
	go func() {
		_, err := s2.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Free to go"})
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("create in the other database: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a create in another database waited for this database's category lock")
	}

	time.Sleep(300 * time.Millisecond)
	for w, ch := range done {
		select {
		case err := <-ch:
			t.Errorf("%s returned (%v) while the category lock was held", w, err)
		default:
		}
	}
	if _, err := conn.ExecContext(ctx, `SELECT RELEASE_LOCK(?)`, name); err != nil {
		t.Fatal(err)
	}
	for w, ch := range done {
		select {
		case err := <-ch:
			// They ran one after the other on the released lock; their own answers are theirs to give (a retire of a
			// category with an active sub-category, for one, is refused). Only a lock failure matters here.
			if err != nil && strings.Contains(err.Error(), "lock") {
				t.Errorf("%s: %v", w, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is still waiting after the lock was released", w)
		}
	}
}
