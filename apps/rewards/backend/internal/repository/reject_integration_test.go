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
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

const rejectReason = "Not job-related."

var (
	nimal = repository.Decider{Email: "lead@wso2.com", Name: "Nimal Perera"}
	kamal = repository.Decider{Email: "po@wso2.com", Name: "Kamal Silva"}
)

// reject rejects c at the version it was read at, as d.
func reject(s *repository.Store, c *repository.Claim, d repository.Decider) (*repository.Claim, error) {
	return s.RejectClaim(context.Background(), c.ID, c.Version, d, rejectReason)
}

// fakeApprove is an approval until Task 16 writes the real one: the status, the decider and the time in one
// statement (ck_claims_decided), and the event.
func fakeApprove(t *testing.T, db *sql.DB, c *repository.Claim, d repository.Decider) {
	t.Helper()
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', version = version + 1, decided_by_email = ?,
		decided_by_name = ?, decided_at = UTC_TIMESTAMP(6) WHERE id = ?`, d.Email, nullIfEmpty(d.Name), c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rw_claim_events (claim_id, type, actor_email, actor_name, at)
		VALUES (?, 'APPROVED', ?, ?, UTC_TIMESTAMP(6))`, c.ID, d.Email, nullIfEmpty(d.Name)); err != nil {
		t.Fatal(err)
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// A rejection sets the status, the reason, the decider and the decision time in one statement, bumps the
// version, and adds one REJECTED event by the decider. The claim keeps its files, links and its own fields.
func TestRejectSetsDecision(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	f := upload(1, claimant)
	if err := s.CreateUpload(ctx, f); err != nil {
		t.Fatal(err)
	}
	first, err := send(s, newClaim(t, s, claimant, "external-certification", "2027-03-02"), f.ID)
	if err != nil {
		t.Fatal(err)
	}

	got, err := reject(s, first, nimal)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != first.ID || got.ClaimNo != first.ClaimNo || got.Status != claims.StatusRejected || got.Version != 2 {
		t.Fatalf("rejected claim = %+v", got)
	}
	if got.DecisionReason != rejectReason || got.DecidedByEmail != "lead@wso2.com" || got.DecidedByName != "Nimal Perera" {
		t.Errorf("decision = reason %q by %q (%q)", got.DecisionReason, got.DecidedByEmail, got.DecidedByName)
	}
	if got.DecidedAt == nil || !got.UpdatedAt.Equal(*got.DecidedAt) {
		t.Fatalf("decided at %v, updated at %v: they are one instant", got.DecidedAt, got.UpdatedAt)
	}
	if got.UserName != "Sam Fernando" || got.UserEmail != claimant || got.Coins != first.Coins || got.CountsTowardLimit != first.CountsTowardLimit {
		t.Errorf("a rejection changed more than its decision: %+v", got)
	}
	if !reflect.DeepEqual(got.Links, links) || len(got.Evidence) != 1 || got.Evidence[0].ID != f.ID || got.Evidence[0].ClaimID == nil {
		t.Errorf("links %v, evidence %+v: they must stay with the claim", got.Links, got.Evidence)
	}
	if len(got.History) != 2 || got.History[0].Type != repository.EventSubmitted {
		t.Fatalf("history = %+v", got.History)
	}
	if e := got.History[1]; e.Type != repository.EventRejected || e.ActorEmail != "lead@wso2.com" || e.ActorName != "Nimal Perera" || !e.At.Equal(*got.DecidedAt) {
		t.Errorf("rejected event = %+v, decided at %v", e, got.DecidedAt)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type = 'REJECTED'`, first.ID); n != 1 {
		t.Errorf("%d REJECTED events, want 1", n)
	}
	if read, err := s.ClaimForApproval(ctx, first.ClaimNo); err != nil || !reflect.DeepEqual(read, got) {
		t.Errorf("a read after the rejection differs: %+v, %v", read, err)
	}
	// The claimant sees the same claim, with the decision.
	if mine, err := s.ClaimDetail(ctx, claimant, first.ClaimNo); err != nil || mine.Status != claims.StatusRejected || mine.DecisionReason != rejectReason {
		t.Errorf("the claimant's read = %+v, %v", mine, err)
	}

	// A decider with no name on the token is stored with none: the event and the claim hold NULL, not "".
	second, err := send(s, newClaim(t, s, claimant, "external-certification", "2027-03-03"))
	if err != nil {
		t.Fatal(err)
	}
	nameless, err := reject(s, second, repository.Decider{Email: "po@wso2.com"})
	if err != nil || nameless.DecidedByName != "" || nameless.History[1].ActorName != "" {
		t.Fatalf("nameless decider: %+v, %v", nameless, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE id = ? AND decided_by_name IS NULL`, second.ID); n != 1 {
		t.Errorf("decided_by_name is not NULL for a nameless decider")
	}
}

// A rejection gives the yearly slot back and frees the hackathon name, as a withdrawal does: the same activity
// and year, and the same name, can be claimed again.
func TestRejectFreesSlotAndName(t *testing.T) {
	db, s := openClaims(t)
	marshal := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	if _, err := send(s, newClaim(t, s, claimant, "fire-marshal", "2027-06-01")); !errors.Is(err, repository.ErrLimitReached) {
		t.Fatalf("second Fire Marshal for 2027 = %v, want ErrLimitReached", err)
	}
	if _, err := reject(s, marshal, nimal); err != nil {
		t.Fatal(err)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 0 {
		t.Fatalf("used = %d after the rejection, want 0", n)
	}
	if _, err := send(s, newClaim(t, s, claimant, "fire-marshal", "2027-06-01")); err != nil {
		t.Fatalf("Fire Marshal after the rejection: %v", err)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 1 {
		t.Fatalf("used = %d after the new claim, want 1", n)
	}

	first := sendAs(t, s, claimant, "hackathon-take-part", "2027-03-02")
	win := newClaim(t, s, claimant, "hackathon-win", "2027-05-10")
	win.EventName, win.EventKey = "wso2  HACKATHON 2027!", claims.EventKey("wso2  HACKATHON 2027!")
	var held repository.ErrEventClaimed
	if _, err := send(s, win); !errors.As(err, &held) || held.ClaimNo != first.ClaimNo {
		t.Fatalf("Win before the rejection = %v, want ErrEventClaimed{%s}", err, first.ClaimNo)
	}
	got, err := reject(s, first, nimal)
	if err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE claim_id = ?`, first.ID); n != 0 {
		t.Fatalf("%d name keys left on the rejected claim", n)
	}
	if got.EventName != "WSO2 Hackathon, 2027" {
		t.Errorf("the rejected claim lost its name: %q", got.EventName)
	}
	won, err := send(s, win)
	if err != nil {
		t.Fatalf("Win after the rejection: %v", err)
	}
	if holder := scalar[string](t, db, `SELECT claim_id FROM rw_claim_event_keys WHERE user_email = ? AND year = 2027`, claimant); holder != won.ID {
		t.Errorf("the name is held by %s, want the new claim %s", holder, won.ID)
	}

	// A claim that took no slot gives none back, and another person's slot and name are not touched.
	other := sendAs(t, s, "other@wso2.com", "fire-marshal", "2027-03-02")
	otherName := sendAs(t, s, "other@wso2.com", "hackathon-take-part", "2027-03-02")
	cert := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	if cert.CountsTowardLimit {
		t.Fatal("the certification has no limit; the fixture is wrong")
	}
	if _, err := reject(s, cert, nimal); err != nil {
		t.Fatal(err)
	}
	if n := used(t, db, "other@wso2.com", "fire-marshal", 2027); n != 1 {
		t.Errorf("another user's count = %d, want 1", n)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 1 {
		t.Errorf("the new claim's count = %d, want 1: a claim with no slot gives none back", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE claim_id IN (?, ?)`, other.ID, otherName.ID); n != 1 {
		t.Errorf("%d name keys of other claims left, want 1", n)
	}
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Errorf("drift: %v", d)
	}
}

// Rejecting a claim whose count is already 0 (drift) still rejects it: the count stays at 0 and the skip is
// logged by activity, not by person, as for a withdrawal (one release, shared).
func TestRejectWithNoSlotToGiveBack(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	if _, err := db.Exec(`UPDATE rw_claim_quota SET used = 0`); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	got, err := reject(s, c, nimal)
	if err != nil || got.Status != claims.StatusRejected {
		t.Fatalf("reject = %+v, %v", got, err)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 0 {
		t.Errorf("used = %d, want 0 and never below", n)
	}
	if !strings.Contains(buf.String(), "quota_release_skipped") || !strings.Contains(buf.String(), "fire-marshal") || strings.Contains(buf.String(), "wso2.com") {
		t.Errorf("log = %s", buf.String())
	}
}

// Only a waiting claim at the version the approver saw is rejected. Each refusal says why and changes nothing.
func TestRejectRefusals(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	waiting := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	approved := sendAs(t, s, claimant, "onboarding-buddy", "2027-03-02")
	approvedNoName := sendAs(t, s, claimant, "onboarding-buddy", "2027-04-02")
	rejected := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	withdrawn := sendAs(t, s, claimant, "external-certification", "2027-04-02")
	named := sendAs(t, s, claimant, "hackathon-take-part", "2027-03-02")
	fakeApprove(t, db, approved, nimal)
	fakeApprove(t, db, approvedNoName, repository.Decider{Email: "po@wso2.com"})
	fakeApprove(t, db, named, nimal)
	if _, err := reject(s, rejected, nimal); err != nil {
		t.Fatal(err)
	}
	if _, err := withdraw(s, claimant, withdrawn.ClaimNo); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		return fmt.Sprint(
			scalar[string](t, db, `SELECT GROUP_CONCAT(CONCAT(claim_no, ':', status, ':', version, ':', COALESCE(decision_reason, '-')) ORDER BY id) FROM rw_claims`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys`),
			scalar[int](t, db, `SELECT SUM(used) FROM rw_claim_quota`),
		)
	}
	before := snapshot()

	for name, tc := range map[string]struct {
		id      string
		version int
		want    error
	}{
		"approved, by a named approver":  {approved.ID, 2, repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}},
		"approved, at the old version":   {approved.ID, 1, repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}},
		"approved, by a nameless one":    {approvedNoName.ID, 2, repository.ErrAlreadyDecided{Outcome: "APPROVED"}},
		"approved with a hackathon name": {named.ID, 2, repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}},
		"rejected already":               {rejected.ID, 2, repository.ErrAlreadyDecided{Outcome: "REJECTED", ByName: "Nimal Perera"}},
		"withdrawn":                      {withdrawn.ID, 2, repository.ErrClaimWithdrawn},
		"waiting, a stale version":       {waiting.ID, 2, repository.ErrStateConflict},
		"waiting, version 0":             {waiting.ID, 0, repository.ErrStateConflict},
		"waiting, a version past INT":    {waiting.ID, 1<<32 + 1, repository.ErrStateConflict},
		"unknown":                        {"0192f3c4-0000-7000-8000-00000000dead", 1, repository.ErrNotFound},
	} {
		c, err := s.RejectClaim(ctx, tc.id, tc.version, nimal, rejectReason)
		if c != nil || !errors.Is(err, tc.want) {
			t.Errorf("%s: %+v, %v; want %v", name, c, err, tc.want)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("refusals changed the data:\nbefore %s\nafter  %s", before, after)
	}
	// The one waiting claim is still rejectable at its own version.
	if _, err := s.RejectClaim(ctx, waiting.ID, waiting.Version, nimal, rejectReason); err != nil {
		t.Fatal(err)
	}
}

// The refusal names who decided, but its error text never does: the name stays in the field.
func TestRejectRefusalCarriesTheName(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	fakeApprove(t, db, c, kamal)
	_, err := s.RejectClaim(context.Background(), c.ID, 1, nimal, rejectReason)
	var decided repository.ErrAlreadyDecided
	if !errors.As(err, &decided) || decided.Outcome != claims.StatusApproved || decided.ByName != "Kamal Silva" {
		t.Fatalf("err = %v, want ErrAlreadyDecided{APPROVED, Kamal Silva}", err)
	}
	if strings.Contains(err.Error(), "Kamal") {
		t.Errorf("the error text carries the name: %q", err)
	}
}

// Parallel rejections of one claim: one succeeds, the rest see ErrAlreadyDecided naming whoever won, and the
// claim gets one REJECTED event, one version bump and its slot back once.
func TestTwoRejects(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	sendAs(t, s, claimant, "onboarding-buddy", "2027-03-02") // a slot of another activity: it must not be given back
	if _, err := db.Exec(`UPDATE rw_claim_quota SET used = used + 1 WHERE activity_id = 'fire-marshal'`); err != nil {
		t.Fatal(err)
	}
	// used is now 2 for a claim count of 1: a double release would show as 0, one as 1.

	deciders := []repository.Decider{nimal, kamal}
	out, errs := parallel(8, func(i int) (*repository.Claim, error) { return reject(s, c, deciders[i%2]) })
	winner := ""
	for i, err := range errs {
		if err == nil && out[i].Status == claims.StatusRejected {
			winner += out[i].DecidedByName
		}
	}
	ok, lost := 0, 0
	for i, err := range errs {
		var decided repository.ErrAlreadyDecided
		switch {
		case err == nil:
			ok++
		case errors.As(err, &decided) && out[i] == nil && decided.Outcome == claims.StatusRejected && decided.ByName == winner:
			lost++
		default:
			t.Errorf("rejection %d: %+v, %v (winner %q)", i, out[i], err, winner)
		}
	}
	if ok != 1 || lost != 7 {
		t.Fatalf("%d rejected, %d already_decided; want 1 and 7", ok, lost)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type = 'REJECTED'`, c.ID); n != 1 {
		t.Errorf("%d REJECTED events, want 1", n)
	}
	if v := scalar[int](t, db, `SELECT version FROM rw_claims WHERE id = ?`, c.ID); v != c.Version+1 {
		t.Errorf("version = %d, want %d", v, c.Version+1)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 1 {
		t.Errorf("used = %d, want 1: the slot goes back once", n)
	}
	if n := used(t, db, claimant, "onboarding-buddy", 2027); n != 1 {
		t.Errorf("onboarding buddy used = %d, want 1", n)
	}
}

// A rejection and a withdrawal of one claim, one after the other, in each order: whichever comes second is
// refused (a rejection with ErrClaimWithdrawn, a withdrawal with ErrStateConflict), and the slot and the name
// go back once. TestRejectRacesWithdraw runs the two at the same moment, where which order happens is up to
// the scheduler (under -race the withdrawal wins most rounds), so each order is pinned here.
func TestRejectAndWithdrawInEitherOrder(t *testing.T) {
	db, s := openClaims(t)
	for name, tc := range map[string]struct {
		email       string
		rejectFirst bool
	}{
		"reject, then withdraw": {"reject-first@wso2.com", true},
		"withdraw, then reject": {"withdraw-first@wso2.com", false},
	} {
		slot := sendAs(t, s, tc.email, "fire-marshal", "2027-03-02")
		named, err := send(s, newClaim(t, s, tc.email, "hackathon-take-part", "2027-03-02"))
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []*repository.Claim{slot, named} {
			if tc.rejectFirst {
				if got, err := reject(s, target, nimal); err != nil || got.Status != claims.StatusRejected {
					t.Fatalf("%s: the rejection = %+v, %v; want REJECTED", name, got, err)
				}
				if got, err := withdraw(s, tc.email, target.ClaimNo); !errors.Is(err, repository.ErrStateConflict) || got != nil {
					t.Fatalf("%s: the withdrawal = %+v, %v; want ErrStateConflict", name, got, err)
				}
			} else {
				if got, err := withdraw(s, tc.email, target.ClaimNo); err != nil || got.Status != claims.StatusWithdrawn {
					t.Fatalf("%s: the withdrawal = %+v, %v; want WITHDRAWN", name, got, err)
				}
				if got, err := reject(s, target, nimal); !errors.Is(err, repository.ErrClaimWithdrawn) || got != nil {
					t.Fatalf("%s: the rejection = %+v, %v; want ErrClaimWithdrawn", name, got, err)
				}
			}
			if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type IN ('REJECTED', 'WITHDRAWN')`, target.ID); n != 1 {
				t.Errorf("%s: %d closing events on %s, want 1", name, n, target.ClaimNo)
			}
		}
		if n := used(t, db, tc.email, "fire-marshal", 2027); n != 0 {
			t.Errorf("%s: used = %d, want 0: the slot goes back once", name, n)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE user_email = ?`, tc.email); n != 0 {
			t.Errorf("%s: %d name keys left", name, n)
		}
	}
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Fatalf("drift: %v", d)
	}
}

// A rejection and a withdrawal of one claim at the same moment, round after round: exactly one wins. The
// rejection that loses is ErrClaimWithdrawn, the withdrawal that loses is ErrStateConflict, and either way
// the slot and the name go back once. Both orders usually happen, but not by design, so the count is only
// logged; TestRejectAndWithdrawInEitherOrder pins each order.
func TestRejectRacesWithdraw(t *testing.T) {
	db, s := openClaims(t)
	rejectedFirst, withdrawnFirst := 0, 0
	for round := range 16 {
		email := fmt.Sprintf("racer%d@wso2.com", round)
		c := sendAs(t, s, email, "fire-marshal", "2027-03-02")
		named := newClaim(t, s, email, "hackathon-take-part", "2027-03-02")
		held, err := send(s, named)
		if err != nil {
			t.Fatal(err)
		}
		pair := []*repository.Claim{c, held}
		for _, target := range pair {
			out, errs := parallel(2, func(i int) (*repository.Claim, error) {
				if i == 0 {
					time.Sleep(time.Duration(round) * 40 * time.Microsecond) // stagger the start; which order wins is up to the scheduler
					return reject(s, target, nimal)
				}
				return withdraw(s, email, target.ClaimNo)
			})
			switch {
			case errs[0] == nil && out[0].Status == claims.StatusRejected:
				rejectedFirst++
				if !errors.Is(errs[1], repository.ErrStateConflict) || out[1] != nil {
					t.Fatalf("round %d: the rejection won, the withdrawal = %+v, %v; want ErrStateConflict", round, out[1], errs[1])
				}
			case errs[1] == nil && out[1].Status == claims.StatusWithdrawn:
				withdrawnFirst++
				if !errors.Is(errs[0], repository.ErrClaimWithdrawn) || out[0] != nil {
					t.Fatalf("round %d: the withdrawal won, the rejection = %+v, %v; want ErrClaimWithdrawn", round, out[0], errs[0])
				}
			default:
				t.Fatalf("round %d: reject %+v, %v; withdraw %+v, %v; want exactly one winner", round, out[0], errs[0], out[1], errs[1])
			}
			if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type IN ('REJECTED', 'WITHDRAWN')`, target.ID); n != 1 {
				t.Fatalf("round %d: %d closing events on %s, want 1", round, n, target.ClaimNo)
			}
		}
		if n := used(t, db, email, "fire-marshal", 2027); n != 0 {
			t.Fatalf("round %d: used = %d, want 0: the slot goes back once", round, n)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE user_email = ?`, email); n != 0 {
			t.Fatalf("round %d: %d name keys left", round, n)
		}
	}
	t.Logf("the rejection won %d races, the withdrawal %d", rejectedFirst, withdrawnFirst)
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Fatalf("drift: %v", d)
	}
}

// A rejection and a new send of the same slot at the same moment: no deadlock or lock-wait error reaches the
// caller, and afterwards the count is the number of waiting and approved claims, one at most (the limit).
func TestRejectRacesSlotTakers(t *testing.T) {
	db, s := openClaims(t)
	const rounds, takers = 8, 3
	for round := range rounds {
		email := fmt.Sprintf("slot%d@wso2.com", round)
		held := sendAs(t, s, email, "fire-marshal", "2027-03-02")
		sends := make([]repository.NewClaim, takers)
		for i := range sends {
			sends[i] = newClaim(t, s, email, "fire-marshal", "2027-06-01")
		}
		out, errs := parallel(1+takers, func(i int) (*repository.Claim, error) {
			if i == 0 {
				return reject(s, held, nimal)
			}
			time.Sleep(time.Duration(round) * 60 * time.Microsecond)
			return send(s, sends[i-1])
		})
		if errs[0] != nil || out[0].Status != claims.StatusRejected {
			t.Fatalf("round %d: the rejection = %+v, %v", round, out[0], errs[0])
		}
		won := 0
		for i := 1; i <= takers; i++ {
			switch {
			case errs[i] == nil:
				won++
			case errors.Is(errs[i], repository.ErrLimitReached):
			default:
				t.Fatalf("round %d: send %d: %v", round, i, errs[i])
			}
		}
		live := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE user_email = ? AND activity_id = 'fire-marshal' AND status IN ('WAITING', 'APPROVED')`, email)
		if won > 1 || live != won || used(t, db, email, "fire-marshal", 2027) != won {
			t.Fatalf("round %d: %d sends took the slot, %d live claims, used %d; want one at most, and the same three numbers",
				round, won, live, used(t, db, email, "fire-marshal", 2027))
		}
	}
}

// The quota and the name keys always equal a recount of waiting and approved claims, after a seeded run of
// sends, approvals, rejections and withdrawals (each of waiting and of decided claims) and after parallel
// bursts of all three.
func TestQuotaMatchesClaimsWithRejects(t *testing.T) {
	db, s := openClaims(t)
	rng := rand.New(rand.NewSource(20271208))
	users := []string{"a@wso2.com", "b@wso2.com", "c@wso2.com"}
	activities := []string{"fire-marshal", "onboarding-buddy", "house-role", "external-certification", "hackathon-take-part", "hackathon-win"}
	dates := []string{"2026-12-30", "2027-01-05", "2027-06-15", "2028-01-02"}
	names := []string{"Code Fest", "Winter Jam", "WSO2 Hackathon, 2027"}
	mine := map[string][]*repository.Claim{}
	outcomes := map[string]int{}

	for step := range 300 {
		email := users[rng.Intn(len(users))]
		switch op := rng.Intn(12); {
		case op < 5: // send
			n := newClaim(t, s, email, activities[rng.Intn(len(activities))], dates[rng.Intn(len(dates))])
			if n.EventGroup != "" {
				n.EventName = names[rng.Intn(len(names))]
				n.EventKey = claims.EventKey(n.EventName)
			}
			c, err := send(s, n)
			var held repository.ErrEventClaimed
			switch {
			case err == nil:
				mine[email] = append(mine[email], c)
				outcomes["sent"]++
			case errors.Is(err, repository.ErrLimitReached):
				outcomes["limit_reached"]++
			case errors.As(err, &held):
				outcomes["event_already_claimed"]++
			default:
				t.Fatalf("step %d: send: %v", step, err)
			}
		case op < 6 && len(mine[email]) > 0: // approve a claim: it keeps its slot and its name
			c := mine[email][rng.Intn(len(mine[email]))]
			if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6), version = version + 1 WHERE id = ? AND status = 'WAITING'`, c.ID); err != nil {
				t.Fatal(err)
			}
		case op < 9 && len(mine[email]) > 0: // reject one, whatever its state
			c := mine[email][rng.Intn(len(mine[email]))]
			var decided repository.ErrAlreadyDecided
			switch _, err := reject(s, c, nimal); {
			case err == nil:
				outcomes["rejected"]++
			case errors.As(err, &decided):
				outcomes["already_decided"]++
			case errors.Is(err, repository.ErrClaimWithdrawn):
				outcomes["claim_withdrawn"]++
			default:
				t.Fatalf("step %d: reject: %v", step, err)
			}
		case len(mine[email]) > 0: // withdraw one, whatever its state
			c := mine[email][rng.Intn(len(mine[email]))]
			switch _, err := withdraw(s, email, c.ClaimNo); {
			case err == nil:
				outcomes["withdrawn"]++
			case errors.Is(err, repository.ErrStateConflict):
				outcomes["state_conflict"]++
			default:
				t.Fatalf("step %d: withdraw: %v", step, err)
			}
		}
		if step%50 == 49 {
			if d := quotaDrift(t, db); len(d) != 0 {
				t.Fatalf("after step %d (%v): %v", step, outcomes, d)
			}
		}
	}
	for _, want := range []string{"sent", "limit_reached", "event_already_claimed", "rejected", "already_decided", "claim_withdrawn", "withdrawn", "state_conflict"} {
		if outcomes[want] == 0 {
			t.Errorf("the run never produced %q (%v): it does not cover the case", want, outcomes)
		}
	}

	// Parallel bursts: for each of several waiting claims, rejections, withdrawals and sends for the slot or
	// the name they free, all at once. Exactly one rejection or withdrawal is ok per claim; the rest are the
	// refusal that says what won. A send is ok or refused for the limit or the name. Any other error (a
	// deadlock that outlasted its retries, a lock-wait timeout) fails the test.
	var targets []*repository.Claim
	for i, user := range users {
		targets = append(targets, sendAs(t, s, user, "fire-marshal", fmt.Sprintf("%d-03-02", 2030+i)))
		n := newClaim(t, s, user, "hackathon-take-part", fmt.Sprintf("%d-03-02", 2030+i))
		n.EventName, n.EventKey = "Burst", claims.EventKey("Burst")
		c, err := send(s, n)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, c)
	}
	kind := func(i int) string { return []string{"reject", "withdraw", "send"}[i/len(targets)%3] }
	_, errs := parallel(len(targets)*9, func(i int) (*repository.Claim, error) {
		c := targets[i%len(targets)]
		switch kind(i) {
		case "reject":
			return reject(s, c, nimal)
		case "withdraw":
			return withdraw(s, c.UserEmail, c.ClaimNo)
		}
		n := newClaim(t, s, c.UserEmail, c.ActivityID, c.DateCompleted.Format("2006-01-02"))
		if c.EventName != "" {
			n.EventName, n.EventKey = c.EventName, claims.EventKey(c.EventName)
		}
		return send(s, n)
	})
	closed := make([]int, len(targets))
	for i, err := range errs {
		var held repository.ErrEventClaimed
		var decided repository.ErrAlreadyDecided
		target := i % len(targets)
		switch k := kind(i); {
		case k != "send" && err == nil:
			closed[target]++
		case k == "reject" && (errors.As(err, &decided) || errors.Is(err, repository.ErrClaimWithdrawn)):
		case k == "withdraw" && errors.Is(err, repository.ErrStateConflict):
		case k == "send" && (err == nil || errors.Is(err, repository.ErrLimitReached) || errors.As(err, &held)):
		default:
			t.Errorf("burst call %d (%s of %s): %v", i, k, targets[target].ClaimNo, err)
		}
	}
	for i, n := range closed {
		if n != 1 {
			t.Errorf("%s was rejected or withdrawn %d times, want once", targets[i].ClaimNo, n)
		}
	}
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Fatalf("after the parallel bursts: %v", d)
	}
}
