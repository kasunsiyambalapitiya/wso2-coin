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
	"errors"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// race runs a and b at once. Which of them starts first, and how long the other is held back (0 to 1.6 ms), change
// with the round, so over a run both orders and the overlaps between them are tried.
func race(round int, a, b func()) {
	first, second := a, b
	if round%2 == 1 {
		first, second = b, a
	}
	delay := time.Duration(round/2%5) * 400 * time.Microsecond
	runParallel(2, func(i int) {
		if i == 0 {
			first()
			return
		}
		time.Sleep(delay)
		second()
	})
}

// A delete and the first claim for the activity at the same moment: either the claim exists and the delete was
// refused (ErrInUse), or the activity is gone and the send was refused (ErrActivityInactive), never a 500, and
// never a quota row, claim or event of an activity that no longer exists. For an activity with a yearly limit (the
// foreign key fires in the quota upsert) and one without (in the claim insert).
func TestDeleteRacesFirstClaim(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, limited := range []bool{true, false} {
		name := "unlimited"
		if limited {
			name = "limited"
		}
		t.Run(name, func(t *testing.T) {
			sentFirst, deletedFirst := 0, 0
			for round := range 20 {
				f := fields("Race " + name)
				if limited {
					f.MaxPerYear = perYear(2)
				}
				a, err := s.CreateActivity(ctx, ada, "volunteering", f)
				if err != nil {
					t.Fatal(err)
				}
				n := newClaim(t, s, "sam@wso2.com", a.ID, "2027-03-02")
				var sendErr, deleteErr error
				race(round, func() { _, sendErr = send(s, n) }, func() {
					deleteErr = s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, a.ID, a.Version)
				})
				claims := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE activity_id = ?`, a.ID)
				quota := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_quota WHERE activity_id = ?`, a.ID)
				switch {
				case sendErr == nil && errors.Is(deleteErr, repository.ErrInUse):
					sentFirst++
					if !exists(t, db, tblActivities, a.ID) || claims != 1 || (limited && quota != 1) || (!limited && quota != 0) {
						t.Fatalf("round %d: claim sent first: activity there %v, %d claims, %d quota rows", round, exists(t, db, tblActivities, a.ID), claims, quota)
					}
				case errors.Is(sendErr, repository.ErrActivityInactive) && deleteErr == nil:
					deletedFirst++
					if exists(t, db, tblActivities, a.ID) || claims != 0 || quota != 0 {
						t.Fatalf("round %d: deleted first: activity there %v, %d claims, %d quota rows", round, exists(t, db, tblActivities, a.ID), claims, quota)
					}
				default:
					t.Fatalf("round %d: send = %v, delete = %v; want a claim and ErrInUse, or ErrActivityInactive and a delete", round, sendErr, deleteErr)
				}
			}
			t.Logf("%s: %d sends won, %d deletes won", name, sentFirst, deletedFirst)
		})
	}
}

// A send that is waiting on the row of an activity a delete holds locked finds it gone when the delete commits:
// ErrActivityInactive, after the wait (not a lock-wait error), with nothing left. The foreign key check is what
// waits, in the quota upsert for a limited activity and in the claim insert for an unlimited one.
func TestSendWaitingOnDeleteFindsItGone(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, limited := range []bool{true, false} {
		f := fields("Held")
		if limited {
			f.MaxPerYear = perYear(1)
		}
		a, err := s.CreateActivity(ctx, ada, "volunteering", f)
		if err != nil {
			t.Fatal(err)
		}
		n := newClaim(t, s, "sam@wso2.com", a.ID, "2027-03-02")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT id FROM rw_activities WHERE id = ? FOR UPDATE`, a.ID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := send(s, n); done <- err }()
		time.Sleep(300 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("limited=%v: the send returned (%v) while the activity row was locked", limited, err)
		default:
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM rw_activities WHERE id = ?`, a.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, repository.ErrActivityInactive) {
				t.Errorf("limited=%v: send = %v, want ErrActivityInactive", limited, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("limited=%v: the send is still waiting after the delete committed", limited)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`) + scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_quota`); n != 0 {
			t.Errorf("limited=%v: %d claim or quota rows left", limited, n)
		}
	}
}

// level is one kind of parent and the kind of its children, for the races between a write to the parent and a write
// under it. A slug that a delete freed is made again by the next create and starts above version 1 (the audit rows
// outlive the item), so the makers return the version they made.
type level struct {
	name      string
	parent    catalog.Kind
	childKind catalog.Kind
	// newParent makes an active parent with no child.
	newParent func(t *testing.T, s *repository.Store) (id string, version int)
	// newChild is a create under a parent, as the store answers it.
	newChild func(s *repository.Store, parent string) error
	// retiredChild makes a retired child under the parent.
	retiredChild func(t *testing.T, s *repository.Store, parent string) (id string, version int)
	// orphans counts active children under a retired parent, which must never exist.
	orphans string
}

func levels() []level {
	ctx := context.Background()
	return []level{
		{
			name: "activities under a sub-category", parent: catalog.KindSubcategory, childKind: catalog.KindActivity,
			newParent: func(t *testing.T, s *repository.Store) (string, int) {
				sc, err := s.CreateSubcategory(ctx, ada, "culture", catalog.SubcategoryFields{Name: "Shelf"})
				if err != nil {
					t.Fatal(err)
				}
				return sc.ID, sc.Version
			},
			newChild: func(s *repository.Store, parent string) error {
				_, err := s.CreateActivity(ctx, ada, parent, fields("Thing"))
				return err
			},
			retiredChild: func(t *testing.T, s *repository.Store, parent string) (string, int) {
				a, err := s.CreateActivity(ctx, ada, parent, fields("Old thing"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindActivity, a.ID, a.Version); err != nil {
					t.Fatal(err)
				}
				return a.ID, a.Version + 1
			},
			orphans: `SELECT COUNT(*) FROM rw_activities a JOIN rw_subcategories s ON s.id = a.subcategory_id WHERE a.active AND NOT s.active`,
		},
		{
			name: "sub-categories under a category", parent: catalog.KindCategory, childKind: catalog.KindSubcategory,
			newParent: func(t *testing.T, s *repository.Store) (string, int) {
				c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Rewards"})
				if err != nil {
					t.Fatal(err)
				}
				return c.ID, c.Version
			},
			newChild: func(s *repository.Store, parent string) error {
				_, err := s.CreateSubcategory(ctx, ada, parent, catalog.SubcategoryFields{Name: "Shelf"})
				return err
			},
			retiredChild: func(t *testing.T, s *repository.Store, parent string) (string, int) {
				sc, err := s.CreateSubcategory(ctx, ada, parent, catalog.SubcategoryFields{Name: "Old shelf"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindSubcategory, sc.ID, sc.Version); err != nil {
					t.Fatal(err)
				}
				return sc.ID, sc.Version + 1
			},
			orphans: `SELECT COUNT(*) FROM rw_subcategories s JOIN rw_categories c ON c.id = s.category_id WHERE s.active AND NOT c.active`,
		},
	}
}

// eitherWay checks the two answers of a race between a write to a parent (a) and a write under it (b): a won and b
// was refused with bRefused, or b won and a was refused with aRefused. Both winning, or any other error, fails.
func eitherWay(t *testing.T, round int, what string, aErr, aRefused, bErr, bRefused error) {
	t.Helper()
	if (aErr == nil && errors.Is(bErr, bRefused)) || (errors.Is(aErr, aRefused) && bErr == nil) {
		return
	}
	t.Fatalf("round %d, %s: parent write = %v, write under it = %v; want one to win and the other to be refused with %v or %v",
		round, what, aErr, bErr, bRefused, aRefused)
}

// Retire, restore and delete take the parent's row lock first, as a create under it does (and a move), so a write to
// a parent and a write under it at the same moment are serial: whichever goes first, the other sees its result. Never
// an active child under a retired parent, and never a child under a parent that is gone.
func TestRetireRacesWritesUnderIt(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, lv := range levels() {
		t.Run(lv.name, func(t *testing.T) {
			winners := map[string]int{} // how often each side went first, so a run that only ever saw one is visible with -v
			tally := func(race string, parentFirst bool, parent, child string) {
				first := child
				if parentFirst {
					first = parent
				}
				winners[race+": "+first+" first"]++
			}
			for round := range 20 {
				// Retire the parent while a child is created under it.
				p, v := lv.newParent(t, s)
				var retireErr, createErr error
				race(round, func() { _, retireErr = s.RetireCatalogItem(ctx, ada, lv.parent, p, v) }, func() { createErr = lv.newChild(s, p) })
				eitherWay(t, round, "retire against create", retireErr, repository.ErrHasActiveChildren, createErr, repository.ErrParentRetired)
				tally("retire against create", retireErr == nil, "retire", "create")

				// Retire the parent while its only (retired) child is restored.
				p, v = lv.newParent(t, s)
				child, childVersion := lv.retiredChild(t, s, p)
				var restoreErr error
				race(round, func() { _, retireErr = s.RetireCatalogItem(ctx, ada, lv.parent, p, v) }, func() {
					_, restoreErr = s.RestoreCatalogItem(ctx, ada, lv.childKind, child, childVersion)
				})
				eitherWay(t, round, "retire against restore", retireErr, repository.ErrHasActiveChildren, restoreErr, repository.ErrParentRetired)
				tally("retire against restore", retireErr == nil, "retire", "restore")

				// Delete the parent while a child is created under it.
				p, v = lv.newParent(t, s)
				var deleteErr error
				race(round, func() { deleteErr = s.DeleteCatalogItem(ctx, ada, lv.parent, p, v) }, func() { createErr = lv.newChild(s, p) })
				eitherWay(t, round, "delete against create", deleteErr, repository.ErrHasChildren, createErr, repository.ErrNotFound)
				tally("delete against create", deleteErr == nil, "delete", "create")

				if n := scalar[int](t, db, lv.orphans); n != 0 {
					t.Fatalf("round %d: %d active rows under a retired parent", round, n)
				}
			}
			t.Logf("who went first: %v", winners)
		})
	}
}
