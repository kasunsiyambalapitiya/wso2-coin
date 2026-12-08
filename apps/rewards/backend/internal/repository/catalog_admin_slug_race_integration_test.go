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
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// slugKind is one kind of item for the slug tests: how to make one under a parent (the parent is ignored for a
// category), how to put a seeded one in (a row with no audit row, so version 0, as `make seed` does) and the two
// parents the seeded one and the new one go under.
type slugKind struct {
	name             string
	kind             catalog.Kind
	create           func(s *repository.Store, parent, name string) (id string, version int, err error)
	seed             func(t *testing.T, db *sql.DB, id, parent string)
	parentA, parentB string
}

func slugKinds() []slugKind {
	ctx := context.Background()
	exec := func(t *testing.T, db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	return []slugKind{
		{name: "activity", kind: catalog.KindActivity, parentA: "safety", parentB: "volunteering",
			create: func(s *repository.Store, parent, name string) (string, int, error) {
				a, err := s.CreateActivity(ctx, ada, parent, fields(name))
				if err != nil {
					return "", 0, err
				}
				return a.ID, a.Version, nil
			},
			seed: func(t *testing.T, db *sql.DB, id, parent string) {
				exec(t, db, `INSERT INTO rw_activities (id, subcategory_id, name, coins, approver, automatic, sort_order, active)
					VALUES (?, ?, ?, 5, 'PEOPLE_OPS', FALSE, 99, TRUE)`, id, parent, id)
			}},
		{name: "sub-category", kind: catalog.KindSubcategory, parentA: "culture", parentB: "sustainability",
			create: func(s *repository.Store, parent, name string) (string, int, error) {
				sc, err := s.CreateSubcategory(ctx, ada, parent, catalog.SubcategoryFields{Name: name})
				if err != nil {
					return "", 0, err
				}
				return sc.ID, sc.Version, nil
			},
			seed: func(t *testing.T, db *sql.DB, id, parent string) {
				exec(t, db, `INSERT INTO rw_subcategories (id, category_id, name, sort_order) VALUES (?, ?, ?, 99)`, id, parent, id)
			}},
		{name: "category", kind: catalog.KindCategory,
			create: func(s *repository.Store, _, name string) (string, int, error) {
				c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: name})
				if err != nil {
					return "", 0, err
				}
				return c.ID, c.Version, nil
			},
			seed: func(t *testing.T, db *sql.DB, id, _ string) {
				exec(t, db, `INSERT INTO rw_categories (id, name, caption, sort_order) VALUES (?, ?, '', 99)`, id, id)
			}},
	}
}

// A create takes the slug of an item that is being deleted at the same moment, under another parent, unless it
// waits for the delete. The deleted item is a seeded one (no audit row, so version 0): the create counts the slug's
// audit rows, finds none because the delete's row is not committed, inserts, waits on the deleted row's lock, and
// when the delete commits it succeeds, as the old item's slug at version 2, with the old item's history (the
// reviewer's scenario). The delete is held here, after it has deleted the row and before it writes its audit row,
// by a gap lock of the test's own on the item's audit rows. The create must not finish while the delete is held,
// and when the delete is let go it must take the next slug, at version 1, with an audit of its own.
func TestCreateWaitsForTheDeleteOfTheSameSlug(t *testing.T) {
	ctx := context.Background()
	for _, k := range slugKinds() {
		t.Run(k.name, func(t *testing.T) {
			db, s := openAdmin(t)
			k.seed(t, db, "fire-warden", k.parentA)

			// The hold: next-key and gap locks on the audit index at the item's slug, taken under REPEATABLE READ.
			hold, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Rollback() //nolint:errcheck // a second rollback after the release is the no-op it is for
			rows, err := hold.QueryContext(ctx, `SELECT id FROM rw_catalog_audit WHERE entity_type = ? AND entity_id = ? FOR UPDATE`,
				string(k.kind), "fire-warden")
			if err != nil {
				t.Fatal(err)
			}
			rows.Close()

			deleted := make(chan error, 1)
			go func() { deleted <- s.DeleteCatalogItem(ctx, ada, k.kind, "fire-warden", 0) }()
			time.Sleep(300 * time.Millisecond) // the delete is at its audit insert, held by the gap lock

			type made struct {
				id      string
				version int
				err     error
			}
			created := make(chan made, 1)
			go func() {
				id, v, err := k.create(s, k.parentB, "Fire warden")
				created <- made{id, v, err}
			}()
			select {
			case m := <-created:
				t.Fatalf("the create finished while the delete of its slug was uncommitted: %q, version %d, %v", m.id, m.version, m.err)
			case err := <-deleted:
				t.Fatalf("the delete finished while held: %v", err)
			case <-time.After(300 * time.Millisecond):
			}

			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-deleted; err != nil {
				t.Fatalf("delete: %v", err)
			}
			m := <-created
			if m.err != nil {
				t.Fatalf("create after the delete: %v", m.err)
			}
			if m.id == "fire-warden" {
				t.Errorf("the new %s took the deleted one's slug", k.name)
			}
			if m.version != 1 {
				t.Errorf("the new %s is at version %d, want 1", k.name, m.version)
			}
			if got := audit(t, db, k.kind, "fire-warden"); len(got) != 1 || got[0].Action != "deleted" {
				t.Errorf("the deleted %s's audit = %v, want one deleted row", k.name, got)
			}
			if got := audit(t, db, k.kind, m.id); len(got) != 1 || got[0].Action != "created" {
				t.Errorf("the new %s's audit = %v, want one created row", k.name, got)
			}
		})
	}
}

// The same pair, free-running: a delete and a create of the same slug at the same moment, with the create first,
// the delete first and every overlap between them (race), gives whichever wins a new item at version 1 whose audit
// is its own `created` row alone, and a deleted item whose audit is its delete alone.
func TestCreateRacesDeleteOfTheSameSlug(t *testing.T) {
	ctx := context.Background()
	for _, k := range slugKinds() {
		t.Run(k.name, func(t *testing.T) {
			db, s := openAdmin(t)
			for round := range 20 {
				oldID := fmt.Sprintf("slug-race-%d", round)
				k.seed(t, db, oldID, k.parentA)
				var deleteErr, createErr error
				var newID string
				var newVersion int
				race(round, func() { deleteErr = s.DeleteCatalogItem(ctx, ada, k.kind, oldID, 0) }, func() {
					newID, newVersion, createErr = k.create(s, k.parentB, fmt.Sprintf("Slug race %d", round))
				})
				if deleteErr != nil || createErr != nil {
					t.Fatalf("round %d: delete %v, create %v", round, deleteErr, createErr)
				}
				if newVersion != 1 {
					t.Fatalf("round %d: the new %s %q is at version %d, want 1", round, k.name, newID, newVersion)
				}
				if got := audit(t, db, k.kind, newID); len(got) != 1 || got[0].Action != "created" {
					t.Fatalf("round %d: the new %s's audit = %v, want one created row", round, k.name, got)
				}
				if got := audit(t, db, k.kind, oldID); len(got) != 1 || got[0].Action != "deleted" {
					t.Fatalf("round %d: the deleted %s's audit = %v, want one deleted row", round, k.name, got)
				}
			}
		})
	}
}
