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
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// A send reads its activity before its transaction (the service checks the rules on it), so a retire or an edit that
// commits in between must not be lost on it: the send transaction reads the activity again under a shared lock and
// applies the rules of the activity as it is now. A retire, an edit and a delete take the row's exclusive lock, so
// each is either before the send (and the send sees it) or after it (and the claim was sent under the rules it saw).
//
// Each case holds the activity's row in a transaction of its own, as a retire or an edit in flight does, starts the
// send (which has to wait for the row), commits the change, and checks what the send answered, with the codes the
// rules already have: a retired or deleted activity is ErrActivityInactive; a claim over the limit as it is now is
// ErrLimitReached, under it the slot is taken (and with no limit any more, none); a hackathon switched on needs an
// event name (event_name_required, or ErrEventClaimed when the name is held) and one switched off takes none
// (event_name_not_allowed). A refusal leaves nothing behind: no claim, quota row, name key or event.
func TestSendAppliesTheActivityAsItIsNow(t *testing.T) {
	const hackathonName = "WSO2 Hackathon, 2027"
	type state struct{ claims, used, keys int }
	isCode := func(code string) func(error) bool {
		return func(err error) bool {
			var ce *claims.Error
			return errors.As(err, &ce) && ce.Code == code
		}
	}
	for name, tc := range map[string]struct {
		before func(f *catalog.ActivityFields) // the activity as the send read it
		change string                          // what the change in flight does to the row
		// earlier is what the claimant already has when the send starts: a claim under a limit of 2 (counted), or a
		// claim for another hackathon activity under the name.
		earlier string
		typed   *string          // the event name the request carried, for a send that read a non-hackathon activity
		refused func(error) bool // nil: the claim is stored
		want    state            // what is left, the earlier claim included; used is -1 for no quota row
	}{
		"retire, with a yearly limit":  {before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, change: `active = FALSE`, refused: isErr(repository.ErrActivityInactive), want: state{0, -1, 0}},
		"retire, with no limit":        {change: `active = FALSE`, refused: isErr(repository.ErrActivityInactive), want: state{0, -1, 0}},
		"retire, a hackathon":          {before: func(f *catalog.ActivityFields) { f.Hackathon = true }, change: `active = FALSE`, refused: isErr(repository.ErrActivityInactive), want: state{0, -1, 0}},
		"limit added":                  {change: `max_per_year = 1`, want: state{1, 1, 0}},
		"limit added, one claim there": {change: `max_per_year = 1`, earlier: "plain", want: state{2, 1, 0}}, // an earlier claim sent with no limit is not counted
		"limit lowered, used up": {
			before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, change: `max_per_year = 1`, earlier: "counted",
			refused: isErr(repository.ErrLimitReached), want: state{1, 1, 0}},
		"limit raised, the old one used up": {
			before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(1) }, change: `max_per_year = 2`, earlier: "counted", want: state{2, 2, 0}},
		"limit removed": {before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, change: `max_per_year = NULL`, want: state{1, -1, 0}},
		"hackathon switched on, a name sent": {
			change: `event_group = 'hackathon'`, typed: strPtr(hackathonName), want: state{1, -1, 1}},
		"hackathon switched on, no name": {
			change: `event_group = 'hackathon'`, refused: isCode(claims.CodeEventNameRequired), want: state{0, -1, 0}},
		"hackathon switched on, the name is held": {
			change: `event_group = 'hackathon'`, typed: strPtr(hackathonName), earlier: "named",
			refused: func(err error) bool { var held repository.ErrEventClaimed; return errors.As(err, &held) }, want: state{1, -1, 1}},
		"hackathon switched off, a name sent": {
			before: func(f *catalog.ActivityFields) { f.Hackathon = true }, change: `event_group = NULL`,
			refused: isCode(claims.CodeEventNameNotAllowed), want: state{0, -1, 0}},
		"a rename and new coins":       {before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, change: `name = 'Renamed', coins = 9`, want: state{1, 1, 0}},
		"the same limit written again": {before: func(f *catalog.ActivityFields) { f.MaxPerYear = perYear(2) }, change: `max_per_year = 2`, want: state{1, 1, 0}},
		"the same hackathon written again": {
			before: func(f *catalog.ActivityFields) { f.Hackathon = true }, change: `event_group = 'hackathon'`, want: state{1, -1, 1}},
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
			switch tc.earlier {
			case "counted": // a claim sent under the limit as it was, which took its slot
				if _, err := send(s, newClaim(t, s, "sam@example.com", a.ID, "2027-03-01")); err != nil {
					t.Fatal(err)
				}
			case "plain": // a claim sent while the activity had no limit
				if _, err := send(s, newClaim(t, s, "sam@example.com", a.ID, "2027-03-01")); err != nil {
					t.Fatal(err)
				}
			case "named": // a claim for another hackathon activity under the same name
				other, err := s.CreateActivity(ctx, ada, "volunteering", catalog.ActivityFields{Name: "Other hackathon", Coins: 5, Approver: catalog.ApproverPeopleOps, Hackathon: true})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := send(s, newClaim(t, s, "sam@example.com", other.ID, "2027-03-01")); err != nil {
					t.Fatal(err)
				}
			}
			n := newClaim(t, s, "sam@example.com", a.ID, "2027-03-02")
			n.EventNameAsSent = tc.typed
			if f.Hackathon {
				n.EventNameAsSent = strPtr(hackathonName)
			}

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

			if tc.refused == nil && sendErr != nil {
				t.Fatalf("send = %v, want the claim stored under the activity as it is now", sendErr)
			}
			if tc.refused != nil && (sendErr == nil || !tc.refused(sendErr)) {
				t.Fatalf("send = %v, want the refusal the rules already have", sendErr)
			}
			got := state{
				claims: scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`),
				used:   -1,
				keys:   scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys`),
			}
			if rows := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_quota`); rows > 0 {
				got.used = scalar[int](t, db, `SELECT COALESCE(SUM(used), 0) FROM rw_claim_quota`)
			}
			if got != tc.want {
				t.Fatalf("left behind (claims, quota used, name keys) = %+v, want %+v", got, tc.want)
			}
			// Every claim has its SUBMITTED event and the link the helper sends; a refused send left neither.
			for _, table := range []string{"rw_claim_events", "rw_claim_links"} {
				if left := scalar[int](t, db, "SELECT COUNT(*) FROM "+table); left != tc.want.claims {
					t.Errorf("%d rows in %s, want %d: one for each claim stored", left, table, tc.want.claims)
				}
			}
			if sendErr == nil {
				// The claim counts toward the limit exactly when the activity has one now.
				counted := scalar[bool](t, db, `SELECT counts_toward_limit FROM rw_claims WHERE client_request_id = ?`, n.ClientRequestID)
				limited := scalar[bool](t, db, `SELECT max_per_year IS NOT NULL FROM rw_activities WHERE id = ?`, a.ID)
				if counted != limited {
					t.Errorf("counts_toward_limit = %v, but the activity's limit is there now: %v", counted, limited)
				}
			}
		})
	}
}

func isErr(target error) func(error) bool {
	return func(err error) bool { return errors.Is(err, target) }
}

func strPtr(s string) *string { return &s }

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
// send is stored, or it is refused for the change (ErrActivityInactive after a retire, ErrLimitReached when the
// limit an edit lowered is already used), whichever came first; never a lock error or a deadlock, and what is stored
// agrees with the answer and with the slots taken.
func TestSendRacesARetireOrAnEdit(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	for _, kind := range []string{"retire", "limit"} {
		t.Run(kind, func(t *testing.T) {
			stored, refused := 0, 0
			for round := range 20 {
				f := fields("Race " + kind)
				if kind == "limit" {
					f.MaxPerYear = perYear(2)
				}
				a, err := s.CreateActivity(ctx, ada, "volunteering", f)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "limit" { // one slot of the two is used, so a lowered limit of 1 is used up
					if _, err := send(s, newClaim(t, s, "sam@example.com", a.ID, "2027-03-01")); err != nil {
						t.Fatal(err)
					}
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
				sent := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE activity_id = ?`, a.ID)
				used := scalar[int](t, db, `SELECT COALESCE(SUM(used), 0) FROM rw_claim_quota WHERE activity_id = ?`, a.ID)
				earlier := 0
				if kind == "limit" {
					earlier = 1
				}
				switch {
				case sendErr == nil:
					stored++
					if sent != earlier+1 || (kind == "limit" && used != 2) {
						t.Fatalf("round %d: the send answered a claim but %d are stored and %d slots used", round, sent, used)
					}
				case errors.Is(sendErr, repository.ErrActivityInactive) && kind == "retire",
					errors.Is(sendErr, repository.ErrLimitReached) && kind == "limit":
					refused++
					if sent != earlier || (kind == "limit" && used != 1) {
						t.Fatalf("round %d: the send was refused (%v) but %d claims are stored and %d slots used", round, sendErr, sent, used)
					}
				default:
					t.Fatalf("round %d: send = %v, want a stored claim or the refusal for the %s", round, sendErr, kind)
				}
			}
			t.Logf("%s: %d sends stored, %d refused", kind, stored, refused)
		})
	}
}
