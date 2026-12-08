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
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// reference is the transfer reference of c, as the payout gives it.
func reference(c *repository.Claim) string { return "rewards:claim:" + c.ID }

// approve approves c at the version it was read at, as d.
func approve(s *repository.Store, c *repository.Claim, d repository.Decider) (*repository.Claim, error) {
	return s.ApproveClaim(context.Background(), c.ID, c.Version, d, reference(c))
}

// mustApprove is approve for a claim that must be approvable. It returns the approved claim and its payment.
func mustApprove(t *testing.T, s *repository.Store, c *repository.Claim, d repository.Decider) (*repository.Claim, *repository.Payment) {
	t.Helper()
	got, err := approve(s, c, d)
	if err != nil {
		t.Fatalf("approve %s: %v", c.ClaimNo, err)
	}
	return got, got.Payment
}

func ptr[T any](v T) *T { return &v }

// An approval sets the status, the decider and the decision time in one statement, bumps the version, adds one
// APPROVED event and writes the PENDING payment, due at once and held by nobody, all at one instant. The claim keeps the quota slot and the
// hackathon name it holds: only a claim that leaves WAITING without being approved gives them back.
func TestApproveWritesPayment(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	marshal := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	named := sendAs(t, s, claimant, "hackathon-take-part", "2027-03-02")
	now := time.Date(2027, 3, 5, 9, 30, 15, 123456000, time.UTC)
	s.SetClock(func() time.Time { return now })

	for _, c := range []*repository.Claim{marshal, named} {
		got, pay := mustApprove(t, s, c, nimal)
		if got.ID != c.ID || got.ClaimNo != c.ClaimNo || got.Status != claims.StatusApproved || got.Version != 2 {
			t.Fatalf("approved claim = %+v", got)
		}
		if got.DecidedAt == nil || !got.DecidedAt.Equal(now) || !got.UpdatedAt.Equal(now) {
			t.Fatalf("decided at %v, updated at %v, want %v for both", got.DecidedAt, got.UpdatedAt, now)
		}
		if got.DecidedByEmail != "lead@wso2.com" || got.DecidedByName != "Nimal Perera" || got.DecisionReason != "" {
			t.Errorf("decision = by %q (%q), reason %q", got.DecidedByEmail, got.DecidedByName, got.DecisionReason)
		}
		if len(got.History) != 2 || got.History[0].Type != repository.EventSubmitted {
			t.Fatalf("history = %+v", got.History)
		}
		if e := got.History[1]; e.Type != repository.EventApproved || e.ActorEmail != "lead@wso2.com" || e.ActorName != "Nimal Perera" || !e.At.Equal(now) {
			t.Errorf("approved event = %+v", e)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type = 'APPROVED'`, c.ID); n != 1 {
			t.Errorf("%d APPROVED events, want 1", n)
		}

		want := repository.Payment{
			ClaimID: c.ID, ClaimNo: c.ClaimNo, Reference: "rewards:claim:" + c.ID, ToAddress: "0xAbC1", Amount: c.Coins,
			Status: repository.PaymentPending, NextAttemptAt: ptr(now), CreatedAt: now,
			UserEmail: claimant, UserName: "Sam Fernando", ActivityName: c.ActivityName, ApprovedByName: "Nimal Perera", ApprovedAt: now,
		}
		if pay == nil || !reflect.DeepEqual(*pay, want) {
			t.Fatalf("payment = %+v\nwant      %+v", pay, want)
		}
		if read, err := s.ClaimForApproval(ctx, c.ClaimNo); err != nil || !reflect.DeepEqual(read, got) {
			t.Errorf("a read after the approval differs: %+v, %v", read, err)
		}
	}
	if c := marshal.Coins; c != 5 {
		t.Fatalf("fire marshal is worth %d coins; the fixture changed", c)
	}

	// The slot and the name stay with the approved claims.
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 1 {
		t.Errorf("used = %d after the approval, want 1: an approved claim keeps its slot", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE claim_id = ?`, named.ID); n != 1 {
		t.Errorf("%d name keys on the approved claim, want 1", n)
	}
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Errorf("drift: %v", d)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments`); n != 2 {
		t.Errorf("%d payments, want 2", n)
	}
	// The claim still holds its slot: another Fire Marshal claim for the year is refused.
	if _, err := send(s, newClaim(t, s, claimant, "fire-marshal", "2027-06-01")); !errors.Is(err, repository.ErrLimitReached) {
		t.Errorf("second Fire Marshal after the approval = %v, want ErrLimitReached", err)
	}
}

// An approver whose token has no name approves with none: the claim and the payment read "" and the columns hold
// NULL, not "".
func TestApproveWithoutDeciderName(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	got, pay := mustApprove(t, s, c, repository.Decider{Email: "po@example.com"})
	if got.DecidedByName != "" || pay.ApprovedByName != "" || got.History[1].ActorName != "" {
		t.Fatalf("nameless decider: claim %q, payment %q, event %q", got.DecidedByName, pay.ApprovedByName, got.History[1].ActorName)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE id = ? AND decided_by_name IS NULL`, c.ID); n != 1 {
		t.Errorf("decided_by_name is not NULL for a nameless decider")
	}
}

// Only a waiting claim at the version the approver saw is approved, and the refusals are the ones a rejection
// gives (they come from the same helper). Each says why and writes nothing: no payment, no event, no change.
func TestApproveRefusals(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	waiting := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	approved := sendAs(t, s, claimant, "onboarding-buddy", "2027-03-02")
	rejected := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	withdrawn := sendAs(t, s, claimant, "external-certification", "2027-04-02")
	mustApprove(t, s, approved, nimal)
	if _, err := reject(s, rejected, kamal); err != nil {
		t.Fatal(err)
	}
	if _, err := withdraw(s, claimant, withdrawn.ClaimNo); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		t.Helper()
		return fmt.Sprint(
			scalar[string](t, db, `SELECT GROUP_CONCAT(CONCAT(claim_no, ':', status, ':', version) ORDER BY id) FROM rw_claims`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events`),
			scalar[string](t, db, `SELECT GROUP_CONCAT(CONCAT(claim_id, ':', attempts, ':', status) ORDER BY claim_id) FROM rw_payments`),
			scalar[int](t, db, `SELECT SUM(used) FROM rw_claim_quota`),
		)
	}
	before := snapshot()

	for name, tc := range map[string]struct {
		id      string
		version int
		want    error
	}{
		"approved already":          {approved.ID, 2, repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}},
		"approved, the old version": {approved.ID, 1, repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}},
		"rejected already":          {rejected.ID, 2, repository.ErrAlreadyDecided{Outcome: "REJECTED", ByName: "Kamal Silva"}},
		"withdrawn":                 {withdrawn.ID, 2, repository.ErrClaimWithdrawn},
		"waiting, a stale version":  {waiting.ID, 2, repository.ErrStateConflict},
		"waiting, version 0":        {waiting.ID, 0, repository.ErrStateConflict},
		"waiting, version past INT": {waiting.ID, 1<<32 + 1, repository.ErrStateConflict},
		"unknown":                   {"0192f3c4-0000-7000-8000-00000000dead", 1, repository.ErrNotFound},
	} {
		c, err := s.ApproveClaim(ctx, tc.id, tc.version, kamal, "rewards:claim:"+tc.id)
		if c != nil || !errors.Is(err, tc.want) {
			t.Errorf("%s: %+v, %v; want %v", name, c, err, tc.want)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("refusals changed the data:\nbefore %s\nafter  %s", before, after)
	}
	// The one waiting claim is still approvable at its own version.
	if _, err := approve(s, waiting, kamal); err != nil {
		t.Fatal(err)
	}
}

// An approval and a rejection, one after the other, in each order: the second is refused with who decided and how,
// and what the first did stands. An approved claim keeps its slot and its payment; a rejected one gave its slot
// back and has no payment.
func TestApproveAndRejectInEitherOrder(t *testing.T) {
	db, s := openClaims(t)
	approvedFirst := sendAs(t, s, claimant, "fire-marshal", "2027-03-02")
	rejectedFirst := sendAs(t, s, "other@example.com", "fire-marshal", "2027-03-02")

	mustApprove(t, s, approvedFirst, nimal)
	var decided repository.ErrAlreadyDecided
	if got, err := reject(s, approvedFirst, kamal); !errors.As(err, &decided) || got != nil || decided.Outcome != claims.StatusApproved || decided.ByName != "Nimal Perera" {
		t.Fatalf("the rejection after the approval = %+v, %v; want ErrAlreadyDecided{APPROVED, Nimal Perera}", got, err)
	}
	if _, err := reject(s, rejectedFirst, kamal); err != nil {
		t.Fatal(err)
	}
	if got, err := approve(s, rejectedFirst, nimal); !errors.As(err, &decided) || got != nil || decided.Outcome != claims.StatusRejected || decided.ByName != "Kamal Silva" {
		t.Fatalf("the approval after the rejection = %+v, %v; want ErrAlreadyDecided{REJECTED, Kamal Silva}", got, err)
	}

	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ?`, approvedFirst.ID); n != 1 {
		t.Errorf("%d payments on the approved claim, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ?`, rejectedFirst.ID); n != 0 {
		t.Errorf("%d payments on the rejected claim, want 0", n)
	}
	if n := used(t, db, claimant, "fire-marshal", 2027); n != 1 {
		t.Errorf("the approved claim's count = %d, want 1: it keeps its slot", n)
	}
	if n := used(t, db, "other@example.com", "fire-marshal", 2027); n != 0 {
		t.Errorf("the rejected claim's count = %d, want 0: it gave its slot back", n)
	}
}

// Approvals and rejections of one claim at the same moment, round after round: exactly one wins, every other call
// is ErrAlreadyDecided naming what the winner did, and there is a payment only when the winner approved, never
// two. The slot stays with an approved claim and goes back from a rejected one, once.
func TestApproveRacesReject(t *testing.T) {
	db, s := openClaims(t)
	approvedFirst, rejectedFirst := 0, 0
	for round := range 12 {
		email := fmt.Sprintf("racer%d@example.com", round)
		c := sendAs(t, s, email, "fire-marshal", "2027-03-02")
		out, errs := parallel(4, func(i int) (*repository.Claim, error) {
			if i%2 == 0 {
				return approve(s, c, nimal)
			}
			return reject(s, c, kamal)
		})
		winner := ""
		for i, err := range errs {
			if err == nil {
				if winner != "" {
					t.Fatalf("round %d: two calls won", round)
				}
				winner = out[i].Status
			}
		}
		for i, err := range errs {
			var decided repository.ErrAlreadyDecided
			if err != nil && (!errors.As(err, &decided) || out[i] != nil || decided.Outcome != winner) {
				t.Errorf("round %d call %d: %+v, %v (winner %q)", round, i, out[i], err, winner)
			}
		}
		payments := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ?`, c.ID)
		slot := used(t, db, email, "fire-marshal", 2027)
		switch winner {
		case claims.StatusApproved:
			approvedFirst++
			if payments != 1 || slot != 1 {
				t.Errorf("round %d: approved with %d payments and used %d, want 1 and 1", round, payments, slot)
			}
		case claims.StatusRejected:
			rejectedFirst++
			if payments != 0 || slot != 0 {
				t.Errorf("round %d: rejected with %d payments and used %d, want 0 and 0", round, payments, slot)
			}
		default:
			t.Fatalf("round %d: nobody won (%q)", round, winner)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type IN ('APPROVED', 'REJECTED')`, c.ID); n != 1 {
			t.Errorf("round %d: %d decision events, want 1", round, n)
		}
	}
	t.Logf("approved first %d times, rejected first %d times", approvedFirst, rejectedFirst)
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Errorf("drift: %v", d)
	}
}

// Parallel approvals of one claim: one wins, the rest see ErrAlreadyDecided naming the winner, and there is one
// payment, one event and one version bump.
func TestTwoApproves(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	deciders := []repository.Decider{nimal, kamal}
	out, errs := parallel(8, func(i int) (*repository.Claim, error) {
		return approve(s, c, deciders[i%2])
	})
	winner, ok := "", 0
	for i, err := range errs {
		if err == nil {
			ok++
			winner = out[i].DecidedByName
		}
	}
	for i, err := range errs {
		var decided repository.ErrAlreadyDecided
		if err != nil && (!errors.As(err, &decided) || out[i] != nil || decided.Outcome != claims.StatusApproved || decided.ByName != winner) {
			t.Errorf("approval %d: %+v, %v (winner %q)", i, out[i], err, winner)
		}
	}
	if ok != 1 {
		t.Fatalf("%d approvals won, want 1", ok)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ?`, c.ID); n != 1 {
		t.Errorf("%d payments, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type = 'APPROVED'`, c.ID); n != 1 {
		t.Errorf("%d APPROVED events, want 1", n)
	}
	if v := scalar[int](t, db, `SELECT version FROM rw_claims WHERE id = ?`, c.ID); v != c.Version+1 {
		t.Errorf("version = %d, want %d", v, c.Version+1)
	}
}

// Every read of an approved claim carries its payment: the claimant's by request id, by number and in the list; an
// approver's by number and in the decided list. A claim that is not approved has none, in every read, queues
// included.
func TestEveryReadCarriesPayment(t *testing.T) {
	ctx := context.Background()
	_, s := openClaims(t)
	paid := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	rejected := sendAs(t, s, claimant, "external-certification", "2027-03-03")
	waiting := sendAs(t, s, claimant, "fire-marshal", "2027-03-04")
	approved, pay := mustApprove(t, s, paid, nimal)
	if _, err := reject(s, rejected, nimal); err != nil {
		t.Fatal(err)
	}
	if pay == nil || approved.Payment == nil {
		t.Fatalf("the approval returned payment %+v, claim.Payment %+v", pay, approved.Payment)
	}

	carries := func(read string, c *repository.Claim, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", read, err)
		}
		if c.Payment == nil || !reflect.DeepEqual(*c.Payment, *pay) {
			t.Errorf("%s: payment = %+v, want %+v", read, c.Payment, *pay)
		}
	}
	byRequest, err := s.ClaimByRequest(ctx, claimant, paid.ClientRequestID)
	carries("ClaimByRequest", byRequest, err)
	detail, err := s.ClaimDetail(ctx, claimant, paid.ClaimNo)
	carries("ClaimDetail", detail, err)
	forApproval, err := s.ClaimForApproval(ctx, paid.ClaimNo)
	carries("ClaimForApproval", forApproval, err)

	mine, _, _, err := s.ListClaims(ctx, claimant, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	decided, total, err := s.DecidedBy(ctx, "lead@wso2.com", 50, 0)
	if err != nil || total != 2 {
		t.Fatalf("DecidedBy = %d claims, %v; want 2 (the approved and the rejected)", total, err)
	}
	for name, items := range map[string][]repository.Claim{"ListClaims": mine, "DecidedBy": decided} {
		seen := 0
		for i := range items {
			c := &items[i]
			switch c.ID {
			case paid.ID:
				seen++
				carries(name, c, nil)
			case rejected.ID, waiting.ID:
				seen++
				if c.Payment != nil {
					t.Errorf("%s: %s (%s) has payment %+v", name, c.ClaimNo, c.Status, c.Payment)
				}
			}
		}
		if want := map[string]int{"ListClaims": 3, "DecidedBy": 2}[name]; seen != want {
			t.Errorf("%s listed %d of the claims, want %d", name, seen, want)
		}
	}

	// A waiting claim has no payment in any read: the queues hold only waiting claims.
	flt := repository.QueueFilter{Email: "po@example.com", PeopleOps: true, Limit: 50}
	queues := map[string]func() ([]repository.Claim, int, error){
		"RoutedQueue":  func() ([]repository.Claim, int, error) { return s.RoutedQueue(ctx, flt) },
		"WaitingQueue": func() ([]repository.Claim, int, error) { return s.WaitingQueue(ctx, flt) },
	}
	for name, read := range queues {
		items, total, err := read()
		if err != nil || total == 0 {
			t.Fatalf("%s = %d claims, %v; want the waiting one", name, total, err)
		}
		for _, c := range items {
			if c.Payment != nil {
				t.Errorf("%s: %s has payment %+v", name, c.ClaimNo, c.Payment)
			}
		}
	}
	for name, read := range map[string]func() (*repository.Claim, error){
		"ClaimDetail of a waiting claim":  func() (*repository.Claim, error) { return s.ClaimDetail(ctx, claimant, waiting.ClaimNo) },
		"ClaimDetail of a rejected claim": func() (*repository.Claim, error) { return s.ClaimDetail(ctx, claimant, rejected.ClaimNo) },
	} {
		if c, err := read(); err != nil || c.Payment != nil {
			t.Errorf("%s = payment %+v, %v; want none", name, c, err)
		}
	}
}

// An approved claim's payment is due at once: next_attempt_at is the approval's instant and nobody holds it
// (leased_until is NULL), because the request does not pay it, the retry job does. DuePayments hands it over
// at that instant, and only once.
func TestApprovedPaymentIsDueAtOnce(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	c := sendAs(t, s, claimant, "external-certification", "2027-03-02")
	now := time.Date(2027, 3, 5, 9, 30, 15, 123456000, time.UTC)
	s.SetClock(func() time.Time { return now })

	_, pay := mustApprove(t, s, c, nimal)
	if pay.Status != repository.PaymentPending || pay.NextAttemptAt == nil || !pay.NextAttemptAt.Equal(now) || pay.LeasedUntil != nil {
		t.Fatalf("payment = %+v, want PENDING, due at %v and not leased", pay, now)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ? AND leased_until IS NULL AND next_attempt_at = ?`, c.ID, now); n != 1 {
		t.Fatalf("the stored row is not due at %v with no lease", now)
	}
	due, err := s.DuePayments(ctx, now, 10, time.Minute)
	if err != nil || len(due) != 1 || due[0].ClaimID != c.ID || due[0].Attempts != 0 {
		t.Fatalf("due at the approval's instant = %+v, %v; want the approved claim's payment, no attempt made", due, err)
	}
	if again, err := s.DuePayments(ctx, now, 10, time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("due again = %+v, %v; want none (the first claim leased it)", again, err)
	}
}
