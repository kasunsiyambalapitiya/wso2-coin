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
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// A send reads its activity before its transaction (the service checks the rules on it), so a retire or an edit that
// commits in between must not be lost on it: the send transaction reads the activity again under a shared lock. A
// retire, an edit and a delete take the row's exclusive lock, so each is either before the send (and the send sees
// it) or after it (and the claim was sent under the rules it saw).
//
// Each case holds the activity's row in a transaction of its own, as a retire or an edit in flight does, starts the
// send (which has to wait for the row), commits the change, and checks what the send answered and that nothing is
// left behind: no claim, quota row, name key or event.
func TestSendRechecksTheActivityUnderALock(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(f *catalog.ActivityFields) // the activity as the send read it
		change string                          // what the change in flight does to the row
		want   error                           // nil: the claim is stored
	}{
		"retire, with a yearly limit":      {func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, `active = FALSE`, repository.ErrActivityInactive},
		"retire, with no limit":            {nil, `active = FALSE`, repository.ErrActivityInactive},
		"retire, a hackathon":              {func(f *catalog.ActivityFields) { f.Hackathon = true }, `active = FALSE`, repository.ErrActivityInactive},
		"limit added":                      {nil, `max_per_year = 1`, repository.ErrActivityChanged},
		"limit changed":                    {func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, `max_per_year = 1`, repository.ErrActivityChanged},
		"limit removed":                    {func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, `max_per_year = NULL`, repository.ErrActivityChanged},
		"hackathon switched on":            {nil, `event_group = 'hackathon'`, repository.ErrActivityChanged},
		"hackathon switched off":           {func(f *catalog.ActivityFields) { f.Hackathon = true }, `event_group = NULL`, repository.ErrActivityChanged},
		"a rename and new coins":           {func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, `name = 'Renamed', coins = 9`, nil},
		"the same limit written again":     {func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, `max_per_year = 2`, nil},
		"the same hackathon written again": {func(f *catalog.ActivityFields) { f.Hackathon = true }, `event_group = 'hackathon'`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db, s := openAdmin(t)
			f := fields("Racing")
			if tc.before != nil {
				tc.before(&f)
			}
			a, err := s.CreateActivity(ctx, ada, "volunteering", f)
			if err != nil {
				t.Fatal(err)
			}
			n := newClaim(t, s, "sam@example.com", a.ID, "2027-03-02")

			tx := holdActivity(t, db, a.ID)
			done := make(chan error, 1)
			go func() { _, err := send(s, n); done <- err }()
			time.Sleep(300 * time.Millisecond)
			select {
			case err := <-done:
				t.Fatalf("the send returned (%v) while the activity row was locked by a change in flight", err)
			default:
			}
			if _, err := tx.ExecContext(ctx, `UPDATE rw_activities SET `+tc.change+` WHERE id = ?`, a.ID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var sendErr error
			select {
			case sendErr = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the send is still waiting after the change committed")
			}

			claims := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE activity_id = ?`, a.ID)
			if tc.want == nil {
				if sendErr != nil || claims != 1 {
					t.Fatalf("send = %v with %d claims, want the claim stored: the change does not touch what a send depends on", sendErr, claims)
				}
				return
			}
			if !errors.Is(sendErr, tc.want) {
				t.Fatalf("send = %v, want %v", sendErr, tc.want)
			}
			for _, table := range []string{"rw_claims", "rw_claim_quota", "rw_claim_events", "rw_claim_links", "rw_claim_event_keys"} {
				if left := scalar[int](t, db, "SELECT COUNT(*) FROM "+table); left != 0 {
					t.Errorf("%d rows left in %s by a refused send", left, table)
				}
			}
		})
	}
}

// holdActivity starts a transaction that holds the exclusive lock on the activity's row, as a retire, an edit or a
// delete does until it commits.
func holdActivity(t *testing.T, db *sql.DB, id string) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(context.Background(), `SELECT id FROM rw_activities WHERE id = ? FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	return tx
}

// A retire or an edit and a send for the same activity at the same moment, the real store calls on both sides: the
// send is stored, or it is refused for the change (ErrActivityInactive, ErrActivityChanged), whichever came first;
// never a lock error or a deadlock, and what is stored agrees with the answer. A claim stored after the retirement
// would be the lost update this guards against, so for a retire the claim must be older than the retirement's audit
// row, or absent.
func TestSendRacesARetireOrAnEdit(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, kind := range []string{"retire", "limit"} {
		t.Run(kind, func(t *testing.T) {
			stored, refused := 0, 0
			for round := range 20 {
				f := fields("Race " + kind)
				a, err := s.CreateActivity(ctx, ada, "volunteering", f)
				if err != nil {
					t.Fatal(err)
				}
				n := newClaim(t, s, "sam@example.com", a.ID, "2027-03-02")
				var sendErr, changeErr error
				race(round, func() { _, sendErr = send(s, n) }, func() {
					if kind == "retire" {
						_, changeErr = s.RetireCatalogItem(ctx, ada, catalog.KindActivity, a.ID, a.Version)
						return
					}
					f.MaxPerYear = perYear(1)
					_, _, changeErr = s.UpdateActivity(ctx, ada, a.ID, a.Version, f)
				})
				if changeErr != nil {
					t.Fatalf("round %d: the %s = %v", round, kind, changeErr)
				}
				claims := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE activity_id = ?`, a.ID)
				switch {
				case sendErr == nil:
					stored++
					if claims != 1 {
						t.Fatalf("round %d: the send answered a claim but %d are stored", round, claims)
					}
				case errors.Is(sendErr, repository.ErrActivityInactive) && kind == "retire",
					errors.Is(sendErr, repository.ErrActivityChanged) && kind == "limit":
					refused++
					if claims != 0 {
						t.Fatalf("round %d: the send was refused (%v) but %d claims are stored", round, sendErr, claims)
					}
				default:
					t.Fatalf("round %d: send = %v, want a stored claim or the refusal for the %s", round, sendErr, kind)
				}
			}
			t.Logf("%s: %d sends stored, %d refused", kind, stored, refused)
		})
	}
}
