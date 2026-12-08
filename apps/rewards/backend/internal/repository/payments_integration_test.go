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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

var t0 = time.Date(2027, 3, 5, 10, 0, 0, 0, time.UTC)

// payFixture is a store with a clock the test moves, and the payments it approves.
type payFixture struct {
	t   *testing.T
	db  *sql.DB
	s   *repository.Store
	now time.Time
	n   int // the claims sent so far
}

func newPayFixture(t *testing.T) *payFixture {
	t.Helper()
	db, s := openClaims(t)
	f := &payFixture{t: t, db: db, s: s, now: t0}
	s.SetClock(func() time.Time { return f.now })
	return f
}

// at moves the clock to t0 and d, and returns that instant.
func (f *payFixture) at(d time.Duration) time.Time {
	f.now = t0.Add(d)
	return f.now
}

// approved sends a claim (no yearly limit, so any number can be sent) and approves it at the clock's instant,
// holding its own attempt for payLease. It returns the claim as it was before the approval and its payment.
func (f *payFixture) approved() (*repository.Claim, *repository.Payment) {
	f.t.Helper()
	f.n++
	c := sendAs(f.t, f.s, claimant, "external-certification", fmt.Sprintf("2027-02-%02d", f.n))
	_, pay := mustApprove(f.t, f.s, c, nimal)
	return c, pay
}

// payment reads the stored payment of the claim id.
func (f *payFixture) payment(id string) repository.Payment {
	f.t.Helper()
	m, err := f.s.PaymentsForClaims(context.Background(), []string{id})
	if err != nil || len(m) != 1 {
		f.t.Fatalf("payment %s = %v, %v", id, m, err)
	}
	return m[id]
}

// equalTimes reports whether two optional instants are both nil or the same.
func equalTimes(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func claimIDs(ps []repository.Payment) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.ClaimID)
	}
	return out
}

// The sender's lease and outcomes. Two claims of due payments at the same moment never share a row, a leased row
// is not due until its lease ends (the lease is leased_until, and next_attempt_at is left as it was), an outcome
// counts one attempt and ends the lease, a second MarkPaid counts none, a PAID row is never moved by a failure, and
// failed_since stays at the first failure of a run until PAID clears it.
func TestPaymentLeaseAndMarks(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	var ids []string
	for range 6 {
		_, pay := f.approved()
		ids = append(ids, pay.ClaimID)
	}

	// The approvals hold their own attempt for a minute (lease and next attempt both): nothing is due before it ends.
	if due, err := f.s.DuePayments(ctx, t0.Add(30*time.Second), 10, 2*time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("due 30 s after the approvals = %v, %v; want none (their lease runs a minute)", claimIDs(due), err)
	}

	// Three claims at once, each taking at most 4 of the 6: no row twice, each leased to the new end. A claim that
	// finds the due rows locked by another takes none of them (the scan locks every due row, DuePaymentIDs), so what
	// the three take together is only bounded; the sweep after them finds the rest.
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[string]int{}
	check := func(due []repository.Payment) {
		for _, p := range due {
			got[p.ClaimID]++
			if p.LeasedUntil == nil || !p.LeasedUntil.Equal(t0.Add(3*time.Minute)) || p.NextAttemptAt == nil || !p.NextAttemptAt.Equal(t0.Add(time.Minute)) ||
				p.Status != repository.PaymentPending || p.Attempts != 0 {
				t.Errorf("a due payment = %+v, want PENDING, 0 attempts, leased until %v, its next attempt still %v", p, t0.Add(3*time.Minute), t0.Add(time.Minute))
			}
		}
	}
	start := make(chan struct{})
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			due, err := f.s.DuePayments(ctx, t0.Add(time.Minute), 4, 2*time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			check(due)
		}()
	}
	close(start)
	wg.Wait()
	if len(got) == 0 || len(got) > 6 {
		t.Fatalf("three claims took %d distinct rows: %v", len(got), got)
	}
	for {
		due, err := f.s.DuePayments(ctx, t0.Add(time.Minute), 4, 2*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if len(due) == 0 {
			break
		}
		check(due)
	}
	if len(got) != 6 {
		t.Fatalf("the claims and the sweep took %d distinct rows, want all 6: %v", len(got), got)
	}
	for id, n := range got {
		if n != 1 {
			t.Errorf("%s was taken %d times, want once", id, n)
		}
	}

	// Leased until t0+3m, then due again: a replica that died mid-send leaves a row that comes back.
	if due, err := f.s.DuePayments(ctx, t0.Add(150*time.Second), 10, 2*time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("due while leased = %v, %v; want none", claimIDs(due), err)
	}
	if due, err := f.s.DuePayments(ctx, t0.Add(3*time.Minute), 10, 2*time.Minute); err != nil || len(due) != 6 {
		t.Fatalf("due when the lease ends = %v, %v; want all 6", claimIDs(due), err)
	}

	id := ids[0]
	// A first failure, while the lease the sweep took (to t0+5m) still runs: counted, the code and the next attempt kept,
	// failed_since is now, and the lease ended.
	t1 := f.at(4 * time.Minute)
	failed, err := f.s.MarkFailed(ctx, id, "service_unavailable", ptr(t1.Add(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != repository.PaymentFailed || failed.Attempts != 1 || failed.FailureCode != "service_unavailable" ||
		failed.NextAttemptAt == nil || !failed.NextAttemptAt.Equal(t1.Add(time.Minute)) || failed.FailedSince == nil || !failed.FailedSince.Equal(t1) || failed.PaidAt != nil {
		t.Fatalf("after the first failure = %+v", failed)
	}
	if failed.LeasedUntil != nil {
		t.Fatalf("MarkFailed left the lease at %v; an outcome ends it", failed.LeasedUntil)
	}
	// A second one an hour later: failed_since stays at the first, the code and the next attempt follow the latest, and
	// no next attempt (nil) leaves the row for People Operations only.
	t2 := f.at(70 * time.Minute)
	failed, err = f.s.MarkFailed(ctx, id, "insufficient_funds", nil)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != repository.PaymentFailed || failed.Attempts != 2 || failed.FailureCode != "insufficient_funds" ||
		failed.NextAttemptAt != nil || failed.FailedSince == nil || !failed.FailedSince.Equal(t1) {
		t.Fatalf("after the second failure = %+v", failed)
	}
	if n := scalar[int](t, f.db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ? AND failed_since = ?`, id, t1); n != 1 {
		t.Errorf("failed_since in the table is not the first failure")
	}
	if due, err := f.s.DuePayments(ctx, t2.Add(24*time.Hour), 10, time.Minute); err != nil || slices.Contains(claimIDs(due), id) {
		t.Fatalf("a payment with no next attempt came due: %v, %v", claimIDs(due), err)
	}

	// Paid: counted, the failure forgotten, the treasury wallet and the time kept.
	t3 := f.at(80 * time.Minute)
	paid, err := f.s.MarkPaid(ctx, id, "0xTreasury")
	if err != nil {
		t.Fatal(err)
	}
	if paid.Status != repository.PaymentPaid || paid.Attempts != 3 || paid.PaidAt == nil || !paid.PaidAt.Equal(t3) || paid.FromAddress != "0xTreasury" ||
		paid.FailureCode != "" || paid.NextAttemptAt != nil || paid.FailedSince != nil || paid.LeasedUntil != nil {
		t.Fatalf("after MarkPaid = %+v", paid)
	}
	// A second MarkPaid, later and with another wallet, changes nothing, the attempt count included.
	f.at(90 * time.Minute)
	again, err := f.s.MarkPaid(ctx, id, "0xSomeoneElse")
	if err != nil || !reflect.DeepEqual(again, paid) {
		t.Fatalf("a second MarkPaid = %+v, %v; want the first one's row", again, err)
	}
	// A failure that arrives after the payment (a late outcome of another replica) never moves a PAID row.
	f.at(100 * time.Minute)
	late, err := f.s.MarkFailed(ctx, id, "service_unavailable", ptr(f.now.Add(time.Minute)))
	if err != nil || !reflect.DeepEqual(late, paid) {
		t.Fatalf("MarkFailed after PAID = %+v, %v; want the PAID row unchanged", late, err)
	}
	if n := scalar[int](t, f.db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ? AND status = 'PAID' AND attempts = 3 AND failure_code IS NULL AND failed_since IS NULL AND next_attempt_at IS NULL AND leased_until IS NULL`, id); n != 1 {
		t.Errorf("the PAID row in the table was changed")
	}

	// Paid at the first attempt: one attempt, no failure to forget.
	f.at(110 * time.Minute)
	first, err := f.s.MarkPaid(ctx, ids[1], "0xTreasury")
	if err != nil || first.Attempts != 1 || first.Status != repository.PaymentPaid || first.FailedSince != nil {
		t.Fatalf("MarkPaid at the first attempt = %+v, %v", first, err)
	}

	// An unknown claim, and a failure with no code (the CHECK would refuse it: a FAILED row always says why).
	unknown := "0192f3c4-0000-7000-8000-00000000dead"
	if p, err := f.s.MarkPaid(ctx, unknown, "0xTreasury"); !errors.Is(err, repository.ErrNotFound) || p != nil {
		t.Errorf("MarkPaid of an unknown claim = %+v, %v", p, err)
	}
	if p, err := f.s.MarkFailed(ctx, unknown, "rejected", nil); !errors.Is(err, repository.ErrNotFound) || p != nil {
		t.Errorf("MarkFailed of an unknown claim = %+v, %v", p, err)
	}
	if p, err := f.s.MarkFailed(ctx, ids[2], "", nil); err == nil || p != nil {
		t.Errorf("MarkFailed with no code = %+v, %v; want an error", p, err)
	}
	if st := f.payment(ids[2]); st.Status != repository.PaymentPending || st.Attempts != 0 {
		t.Errorf("a refused MarkFailed changed the row: %+v", st)
	}
}

// Due payments come longest-overdue first, at most the limit, FAILED ones as well as PENDING; a PAID one and one
// with no next attempt never.
func TestDuePaymentsOrderAndRules(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	f.at(0)
	_, a := f.approved() // next attempt t0+1m
	f.at(time.Minute)
	_, b := f.approved() // t0+2m
	f.at(2 * time.Minute)
	_, c := f.approved() // t0+3m
	f.at(3 * time.Minute)
	_, d := f.approved() // t0+4m
	f.at(4 * time.Minute)
	_, e := f.approved() // t0+5m

	f.at(5 * time.Minute)
	// c failed and is retried at t0+2.5m (overdue between a and b... after b), d was paid, e has no next attempt.
	if _, err := f.s.MarkFailed(ctx, c.ClaimID, "service_unavailable", ptr(t0.Add(150*time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkPaid(ctx, d.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkFailed(ctx, e.ClaimID, "wallet_not_found", nil); err != nil {
		t.Fatal(err)
	}

	due, err := f.s.DuePayments(ctx, t0.Add(10*time.Minute), 10, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{a.ClaimID, b.ClaimID, c.ClaimID}; !reflect.DeepEqual(claimIDs(due), want) {
		t.Fatalf("due = %v, want %v (a, b, then the failed c; not the paid d or e, which has no next attempt)", claimIDs(due), want)
	}
	if due[2].Status != repository.PaymentFailed || due[2].FailureCode != "service_unavailable" {
		t.Errorf("a FAILED payment came back as %+v", due[2])
	}
	// The three are leased to t0+15m; the limit is honoured and the longest overdue go first.
	if again, err := f.s.DuePayments(ctx, t0.Add(10*time.Minute), 10, time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("due again at once = %v, %v; want none", claimIDs(again), err)
	}
	limited, err := f.s.DuePayments(ctx, t0.Add(16*time.Minute), 2, time.Minute)
	if err != nil || !reflect.DeepEqual(claimIDs(limited), []string{a.ClaimID, b.ClaimID}) {
		t.Fatalf("limit 2 = %v, %v; want a and b", claimIDs(limited), err)
	}
	if none, err := f.s.DuePayments(ctx, t0.Add(time.Hour), 0, time.Minute); err != nil || len(none) != 0 {
		t.Fatalf("limit 0 = %v, %v", claimIDs(none), err)
	}
}

// A manual retry takes the lease on one claim's payment by the claim's number: the unknown number and a claim with
// no payment are not found, a PAID payment is refused and left as it is, and any other is leased from now. The lease
// is leased_until only: the back-off (next_attempt_at) is left as it was, so a FAILED row with no retry planned does
// not become due by being retried by hand.
func TestLeasePaymentByClaimNo(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	pendingClaim, pending := f.approved()
	failedClaim, failed := f.approved()
	paidClaim, paid := f.approved()
	waiting := sendAs(t, f.s, claimant, "fire-marshal", "2027-03-02")
	f.at(5 * time.Minute)
	if _, err := f.s.MarkFailed(ctx, failed.ClaimID, "insufficient_funds", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkPaid(ctx, paid.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}

	for name, no := range map[string]string{"unknown": "RW-9999", "no payment": waiting.ClaimNo, "empty": ""} {
		if p, err := f.s.LeasePaymentByClaimNo(ctx, no, 2*time.Minute); !errors.Is(err, repository.ErrNotFound) || p != nil {
			t.Errorf("%s: %+v, %v; want ErrNotFound", name, p, err)
		}
	}
	before := f.payment(paid.ClaimID)
	if p, err := f.s.LeasePaymentByClaimNo(ctx, paidClaim.ClaimNo, 2*time.Minute); !errors.Is(err, repository.ErrAlreadyPaid) || p != nil {
		t.Errorf("a PAID payment: %+v, %v; want ErrAlreadyPaid", p, err)
	}
	if after := f.payment(paid.ClaimID); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused lease changed the PAID row: %+v", after)
	}

	lease := t0.Add(7 * time.Minute)
	for name, tc := range map[string]struct {
		claim  *repository.Claim
		status string
		next   *time.Time
	}{"pending": {pendingClaim, repository.PaymentPending, ptr(t0.Add(payLease))}, "failed, no next attempt": {failedClaim, repository.PaymentFailed, nil}} {
		p, err := f.s.LeasePaymentByClaimNo(ctx, tc.claim.ClaimNo, 2*time.Minute)
		if err != nil || p.Status != tc.status || p.LeasedUntil == nil || !p.LeasedUntil.Equal(lease) || !equalTimes(p.NextAttemptAt, tc.next) {
			t.Errorf("%s: %+v, %v; want %s leased until %v with its next attempt still %v", name, p, err, tc.status, lease, tc.next)
		}
	}
	if p := f.payment(pending.ClaimID); p.Attempts != 0 {
		t.Errorf("a lease counted an attempt: %+v", p)
	}
	// The leased rows are not due before the lease ends, and the one with a next attempt is when it has; the FAILED one
	// has no retry planned, so a lease that lapses does not make it due.
	if due, err := f.s.DuePayments(ctx, t0.Add(6*time.Minute), 10, time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("due before the lease ends = %v, %v", claimIDs(due), err)
	}
	if due, err := f.s.DuePayments(ctx, lease, 10, time.Minute); err != nil || !reflect.DeepEqual(claimIDs(due), []string{pending.ClaimID}) {
		t.Fatalf("due when the lease ends = %v, %v; want only the PENDING one (a FAILED row with no retry planned is for a person)", claimIDs(due), err)
	}
}

// A manual retry takes only a payment nobody is sending: any that is not PAID and whose lease (leased_until) is not
// in the future, whatever its status and its back-off. A payment still under a lease (the approval's own attempt, the
// retry job's, or an earlier retry by hand) is ErrPaymentInProgress and is left as it is, so the same reference is
// never sent twice at once. The lease and the back-off are different columns: a retry leaves next_attempt_at alone.
func TestLeasePaymentRefusesAPaymentBeingSent(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	underLease, _ := f.approved()     // the approval's attempt holds it until t0+1m
	passedLease, _ := f.approved()    // the same, but looked at after it ended
	failedBackoff, fb := f.approved() // FAILED with its next attempt an hour away, which nobody holds
	lost, lp := f.approved()          // PENDING with no lease at all (a row nobody holds)

	f.at(30 * time.Second)
	before := f.payment(underLease.ID)
	if p, err := f.s.LeasePaymentByClaimNo(ctx, underLease.ClaimNo, 2*time.Minute); !errors.Is(err, repository.ErrPaymentInProgress) || p != nil {
		t.Fatalf("PENDING under its lease: %+v, %v; want ErrPaymentInProgress", p, err)
	}
	if after := f.payment(underLease.ID); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused lease changed the row: %+v", after)
	}

	f.at(10 * time.Minute)
	if _, err := f.s.MarkFailed(ctx, fb.ClaimID, "service_unavailable", ptr(t0.Add(70*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE rw_payments SET leased_until = NULL WHERE claim_id = ?`, lp.ClaimID); err != nil {
		t.Fatal(err)
	}
	lease := t0.Add(12 * time.Minute)
	for name, c := range map[string]*repository.Claim{"PENDING with its lease passed": passedLease, "FAILED, next attempt in an hour": failedBackoff,
		"PENDING with no lease": lost} {
		p, err := f.s.LeasePaymentByClaimNo(ctx, c.ClaimNo, 2*time.Minute)
		if err != nil || p.LeasedUntil == nil || !p.LeasedUntil.Equal(lease) {
			t.Errorf("%s: %+v, %v; want it leased until %v", name, p, err, lease)
		}
	}
	if p := f.payment(fb.ClaimID); !equalTimes(p.NextAttemptAt, ptr(t0.Add(70*time.Minute))) {
		t.Errorf("a retry moved the back-off of a FAILED payment: next attempt %v, want it left at %v", p.NextAttemptAt, t0.Add(70*time.Minute))
	}

	// What a retry just leased is being sent: a second retry by hand waits, and so does the job's claim.
	f.at(11 * time.Minute)
	if p, err := f.s.LeasePaymentByClaimNo(ctx, passedLease.ClaimNo, 2*time.Minute); !errors.Is(err, repository.ErrPaymentInProgress) || p != nil {
		t.Errorf("a second retry under the first one's lease = %+v, %v; want ErrPaymentInProgress", p, err)
	}
	if due, err := f.s.DuePayments(ctx, f.now, 10, time.Minute); err != nil || !reflect.DeepEqual(claimIDs(due), []string{underLease.ID}) {
		t.Errorf("due under the retry's lease = %v, %v; want only the payment nobody took (the first one)", claimIDs(due), err)
	}
}

// A FAILED payment is held like a PENDING one. While the retry job sends it (its back-off passed, the job leased it)
// a retry by hand is ErrPaymentInProgress and leaves the row as it is, and the job does not take it again; once that
// lease ends the row is retryable, and while a retry by hand holds it the job skips it even though its back-off has
// passed; and when that lease ends it is due for the job again.
func TestFailedPaymentIsHeldByWhoeverLeasedIt(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	c, p := f.approved()
	f.at(10 * time.Minute)
	if _, err := f.s.MarkFailed(ctx, p.ClaimID, "service_unavailable", ptr(t0.Add(11*time.Minute))); err != nil {
		t.Fatal(err)
	}

	// The job takes it at t0+12m, for two minutes. Its back-off (t0+11m) is not what protects it now.
	f.at(12 * time.Minute)
	if due, err := f.s.DuePayments(ctx, f.now, 10, 2*time.Minute); err != nil || !reflect.DeepEqual(claimIDs(due), []string{p.ClaimID}) {
		t.Fatalf("the job's claim = %v, %v; want the FAILED payment", claimIDs(due), err)
	}
	f.at(12*time.Minute + 30*time.Second)
	before := f.payment(p.ClaimID)
	if got, err := f.s.LeasePaymentByClaimNo(ctx, c.ClaimNo, 2*time.Minute); !errors.Is(err, repository.ErrPaymentInProgress) || got != nil {
		t.Fatalf("a retry by hand while the job sends it = %+v, %v; want ErrPaymentInProgress", got, err)
	}
	if after := f.payment(p.ClaimID); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused retry changed the row: %+v", after)
	}
	f.at(13 * time.Minute)
	if due, err := f.s.DuePayments(ctx, f.now, 10, 2*time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("the job's claim while it still holds the row = %v, %v; want none", claimIDs(due), err)
	}

	// The lease ends at t0+14m (a lease is over at the instant it names): a retry by hand takes it, until t0+16m.
	f.at(14 * time.Minute)
	taken, err := f.s.LeasePaymentByClaimNo(ctx, c.ClaimNo, 2*time.Minute)
	if err != nil || taken.LeasedUntil == nil || !taken.LeasedUntil.Equal(t0.Add(16*time.Minute)) || taken.Status != repository.PaymentFailed {
		t.Fatalf("a retry by hand after the job's lease = %+v, %v; want it leased until %v", taken, err, t0.Add(16*time.Minute))
	}
	// The row's back-off passed long ago, but the retry holds it: the job leaves it alone.
	f.at(15 * time.Minute)
	if due, err := f.s.DuePayments(ctx, f.now, 10, 2*time.Minute); err != nil || len(due) != 0 {
		t.Fatalf("the job's claim while a retry by hand holds the row = %v, %v; want none", claimIDs(due), err)
	}
	// When the retry's lease has lapsed (it died without recording) the row is due for the job again.
	f.at(16 * time.Minute)
	if due, err := f.s.DuePayments(ctx, f.now, 10, 2*time.Minute); err != nil || !reflect.DeepEqual(claimIDs(due), []string{p.ClaimID}) {
		t.Fatalf("the job's claim after the retry's lease = %v, %v; want the payment again", claimIDs(due), err)
	}
}

// Two retries by hand of one FAILED payment at once: one takes the lease, the others are refused (the row is locked
// while it is read and leased), so one attempt is made.
func TestParallelRetriesOfOnePaymentTakeOneLease(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	c, p := f.approved()
	f.at(5 * time.Minute)
	if _, err := f.s.MarkFailed(ctx, p.ClaimID, "wallet_not_found", nil); err != nil {
		t.Fatal(err)
	}
	const retries = 8
	errs := make([]error, retries)
	got := make([]*repository.Payment, retries)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range retries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = f.s.LeasePaymentByClaimNo(ctx, c.ClaimNo, 2*time.Minute)
		}()
	}
	close(start)
	wg.Wait()
	leased := 0
	for i := range retries {
		switch {
		case errs[i] == nil && got[i] != nil && got[i].LeasedUntil != nil && got[i].LeasedUntil.Equal(t0.Add(7*time.Minute)):
			leased++
		case errors.Is(errs[i], repository.ErrPaymentInProgress) && got[i] == nil:
		default:
			t.Errorf("retry %d = %+v, %v; want the lease or ErrPaymentInProgress", i, got[i], errs[i])
		}
	}
	if leased != 1 {
		t.Fatalf("%d of %d parallel retries took the lease, want exactly 1", leased, retries)
	}
}

// An outcome ends the lease: MarkPaid and MarkFailed set leased_until to NULL on a row that is leased, so the row is
// retryable by hand at once and, when it has a next attempt, due for the job at its back-off.
func TestMarksEndTheLease(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	failedClaim, failedPay := f.approved()
	_, paidPay := f.approved()
	f.at(30 * time.Second)
	held := func(id string) int {
		return scalar[int](t, f.db, `SELECT COUNT(*) FROM rw_payments WHERE claim_id = ? AND leased_until IS NOT NULL`, id)
	}
	if held(failedPay.ClaimID) != 1 || held(paidPay.ClaimID) != 1 {
		t.Fatal("the approvals do not hold their payments")
	}
	if _, err := f.s.MarkFailed(ctx, failedPay.ClaimID, "service_unavailable", ptr(f.now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkPaid(ctx, paidPay.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}
	if held(failedPay.ClaimID) != 0 || held(paidPay.ClaimID) != 0 {
		t.Errorf("an outcome left the lease: failed %d, paid %d", held(failedPay.ClaimID), held(paidPay.ClaimID))
	}
	if got, err := f.s.LeasePaymentByClaimNo(ctx, failedClaim.ClaimNo, 2*time.Minute); err != nil || got == nil {
		t.Errorf("a retry right after the outcome = %+v, %v; want it taken (the lease ended with the attempt)", got, err)
	}
}

// The email to the claimant is queued in the transaction that marks the payment PAID, only when that call changed the
// row: a repeat of MarkPaid, and a failure after the payment, queue nothing. It names the claim, the coins and the
// wallet the coins went to, and nothing of the claim's evidence. A payment that failed first and was paid later
// queues it then.
func TestMarkPaidQueuesEmail(t *testing.T) {
	f := newPayFixture(t)
	f.s.EnableEmail()
	logs := emailLogs(t) // the claims sent below have no approver address: their emails are skipped, with a warning
	ctx := context.Background()
	paidRows := func() []outboxRow { return outboxRows(t, f.db, "WHERE template = 'claim_paid'") }

	c, p := f.approved()
	if rows := paidRows(); len(rows) != 0 {
		t.Fatalf("the approval queued %+v; only the payment does", rows)
	}
	if _, err := f.s.MarkFailed(ctx, p.ClaimID, "insufficient_funds", nil); err != nil {
		t.Fatal(err)
	}
	if rows := paidRows(); len(rows) != 0 {
		t.Fatalf("a failure queued %+v", rows)
	}

	if _, err := f.s.MarkPaid(ctx, p.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}
	rows := paidRows()
	if len(rows) != 1 {
		t.Fatalf("%d claim_paid rows after the payment, want 1: %+v", len(rows), rows)
	}
	got := rows[0]
	if got.To != claimant || got.Status != "PENDING" || got.Dedupe != "claim_paid:"+c.ID {
		t.Fatalf("row = %+v, want to %s, PENDING, dedupe claim_paid:%s", got, claimant, c.ID)
	}
	var payload notifications.ClaimDecisionEmail
	if err := json.Unmarshal([]byte(got.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	want := notifications.ClaimDecisionEmail{ClaimNo: c.ClaimNo, FirstName: "Sam", ActivityName: c.ActivityName, Coins: c.Coins, WalletAddress: c.WalletAddress}
	if payload != want {
		t.Fatalf("payload = %+v, want %+v", payload, want)
	}
	for _, private := range []string{"Did it", "credly", "0xTreasury"} {
		if strings.Contains(got.Payload, private) {
			t.Errorf("the payload carries %q: %s", private, got.Payload)
		}
	}

	// A repeat and a late failure change nothing, so they queue nothing.
	if _, err := f.s.MarkPaid(ctx, p.ClaimID, "0xTreasury"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkFailed(ctx, p.ClaimID, "service_unavailable", nil); err != nil {
		t.Fatal(err)
	}
	if n := len(paidRows()); n != 1 {
		t.Fatalf("%d claim_paid rows after a repeat and a late failure, want 1", n)
	}

	// Eight settlements of one payment at once (two replicas finishing one transfer): one email.
	_, q := f.approved()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.s.MarkPaid(ctx, q.ClaimID, "0xTreasury"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(outboxRows(t, f.db, "WHERE dedupe_key = 'claim_paid:"+q.ClaimID+"'")); n != 1 {
		t.Fatalf("%d claim_paid rows for the claim after 8 parallel settlements, want 1", n)
	}

	// An unknown claim is ErrNotFound and queues nothing.
	if _, err := f.s.MarkPaid(ctx, "0192f3c4-0000-7000-8000-00000000dead", "0xTreasury"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("MarkPaid of an unknown claim: %v", err)
	}
	if n := len(paidRows()); n != 2 {
		t.Fatalf("%d claim_paid rows, want 2 (one per paid claim)", n)
	}
	if strings.Contains(logs.String(), "template=claim_paid") {
		t.Errorf("a claim_paid email was skipped: %s", logs)
	}
}

// A claimant whose address the outbox cannot take gets no email, and the payment is recorded all the same; the log
// names the template and the problem, never the address.
func TestMarkPaidSkipsAnUnusableAddress(t *testing.T) {
	f := newPayFixture(t)
	f.s.EnableEmail()
	logs := emailLogs(t)
	_, p := f.approved()
	if _, err := f.db.Exec(`UPDATE rw_claims SET user_email = 'not an address' WHERE id = ?`, p.ClaimID); err != nil {
		t.Fatal(err)
	}
	paid, err := f.s.MarkPaid(context.Background(), p.ClaimID, "0xTreasury")
	if err != nil || paid.Status != repository.PaymentPaid {
		t.Fatalf("MarkPaid = %+v, %v; want the payment recorded", paid, err)
	}
	if n := len(outboxRows(t, f.db, "WHERE template = 'claim_paid'")); n != 0 {
		t.Fatalf("%d claim_paid rows for an unusable address, want none", n)
	}
	assertSkipLog(t, logs.String(), "claim_paid", "not an address")
}

// While email is off nothing is queued, and a payment is marked paid all the same.
func TestMarkPaidQueuesNothingWhileEmailIsOff(t *testing.T) {
	f := newPayFixture(t)
	_, p := f.approved()
	paid, err := f.s.MarkPaid(context.Background(), p.ClaimID, "0xTreasury")
	if err != nil || paid.Status != repository.PaymentPaid {
		t.Fatalf("MarkPaid = %+v, %v", paid, err)
	}
	if n := outboxCount(t, f.db); n != 0 {
		t.Fatalf("%d outbox rows while email is off, want none", n)
	}
}

// PaymentsForClaims maps the approved claims among the ids to their payment, with the claim's own fields, and
// leaves out one with none. No id is an empty map.
func TestPaymentsForClaims(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	c1, p1 := f.approved()
	c2, p2 := f.approved()
	waiting := sendAs(t, f.s, claimant, "fire-marshal", "2027-03-02")

	got, err := f.s.PaymentsForClaims(ctx, []string{c1.ID, waiting.ID, c2.ID, "0192f3c4-0000-7000-8000-00000000dead"})
	if err != nil || len(got) != 2 || !reflect.DeepEqual(got[c1.ID], *p1) || !reflect.DeepEqual(got[c2.ID], *p2) {
		t.Fatalf("payments = %+v, %v; want the two approved claims'", got, err)
	}
	if p := got[c1.ID]; p.ClaimNo != c1.ClaimNo || p.UserName != "Sam Fernando" || p.UserEmail != claimant || p.ApprovedByName != "Nimal Perera" {
		t.Errorf("the payment's claim fields = %+v", p)
	}
	for name, ids := range map[string][]string{"nil": nil, "empty": {}} {
		if got, err := f.s.PaymentsForClaims(ctx, ids); err != nil || got == nil || len(got) != 0 {
			t.Errorf("%s ids = %v, %v; want an empty map", name, got, err)
		}
	}
}

// The People Operations list: PENDING and FAILED oldest first (by when the payment was written, which is not the
// order the claims were sent in), PAID newest first, one status on request, a page of either, and the counts of all
// three statuses whatever the filter. A status that is none of them is an error.
func TestListPayments(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	empty, total, counts, err := f.s.ListPayments(ctx, "", 50, 0)
	if err != nil || empty == nil || len(empty) != 0 || total != 0 || !reflect.DeepEqual(counts, map[string]int{"PENDING": 0, "FAILED": 0, "PAID": 0}) {
		t.Fatalf("no payments = %v, %d, %v, %v", empty, total, counts, err)
	}

	// Sent in the order A to E, approved (so written) in the order C, A, E, B, D.
	sent := map[string]*repository.Claim{}
	for i, name := range []string{"A", "B", "C", "D", "E"} {
		sent[name] = sendAs(t, f.s, claimant, "external-certification", fmt.Sprintf("2027-02-%02d", i+1))
	}
	pay := map[string]*repository.Payment{}
	for i, name := range []string{"C", "A", "E", "B", "D"} {
		f.at(time.Duration(i) * time.Hour)
		_, pay[name] = mustApprove(t, f.s, sent[name], nimal)
	}
	f.at(10 * time.Hour)
	if _, err := f.s.MarkFailed(ctx, pay["A"].ClaimID, "insufficient_funds", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"B", "D"} {
		if _, err := f.s.MarkPaid(ctx, pay[name].ClaimID, "0xTreasury"); err != nil {
			t.Fatal(err)
		}
	}
	// Written C, A, E, B, D; open: C (PENDING), A (FAILED), E (PENDING); paid: B, D.
	nos := func(ps []repository.Payment) string {
		out := make([]string, 0, len(ps))
		for _, p := range ps {
			out = append(out, p.ClaimNo)
		}
		return strings.Join(out, " ")
	}
	want := func(names ...string) string {
		out := make([]string, 0, len(names))
		for _, n := range names {
			out = append(out, sent[n].ClaimNo)
		}
		return strings.Join(out, " ")
	}
	wantCounts := map[string]int{"PENDING": 2, "FAILED": 1, "PAID": 2}
	for _, tc := range []struct {
		name, status  string
		limit, offset int
		items         string
		total         int
	}{
		{"open, oldest first", "", 50, 0, want("C", "A", "E"), 3},
		{"open, second page", "", 2, 1, want("A", "E"), 3},
		{"open, past the end", "", 2, 5, want(), 3},
		{"pending", "PENDING", 50, 0, want("C", "E"), 2},
		{"failed", "FAILED", 50, 0, want("A"), 1},
		{"paid, newest first", "PAID", 50, 0, want("D", "B"), 2},
		{"paid, a page", "PAID", 1, 1, want("B"), 2},
	} {
		items, total, counts, err := f.s.ListPayments(ctx, tc.status, tc.limit, tc.offset)
		if err != nil || nos(items) != tc.items || total != tc.total || !reflect.DeepEqual(counts, wantCounts) {
			t.Errorf("%s: %q, total %d, counts %v, %v; want %q, %d, %v", tc.name, nos(items), total, counts, err, tc.items, tc.total, wantCounts)
		}
	}
	items, _, _, err := f.s.ListPayments(ctx, "FAILED", 50, 0)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	if p := items[0]; p.Status != repository.PaymentFailed || p.FailureCode != "insufficient_funds" || p.UserName != "Sam Fernando" ||
		p.UserEmail != claimant || p.ActivityName != sent["A"].ActivityName || p.ApprovedByName != "Nimal Perera" || p.Amount != sent["A"].Coins || p.Attempts != 1 {
		t.Errorf("the listed payment = %+v", p)
	}
	if items, total, counts, err := f.s.ListPayments(ctx, "BOGUS", 50, 0); err == nil || items != nil || total != 0 || counts != nil {
		t.Errorf("an unknown status = %v, %d, %v, %v; want an error", items, total, counts, err)
	}
}

// The failed-payments digest reads the payments that have been failing since a time or before, the longest first.
// A failure after the first does not move failed_since; PAID clears it; a PENDING one has none.
func TestFailedPaymentsSince(t *testing.T) {
	f := newPayFixture(t)
	ctx := context.Background()
	_, p1 := f.approved()
	_, p2 := f.approved()
	_, p3 := f.approved()
	_, p4 := f.approved()
	f.at(0)
	mustFail := func(p *repository.Payment, d time.Duration) {
		t.Helper()
		f.at(d)
		if _, err := f.s.MarkFailed(ctx, p.ClaimID, "service_unavailable", nil); err != nil {
			t.Fatal(err)
		}
	}
	mustFail(p1, time.Hour)
	mustFail(p2, 2*time.Hour)
	mustFail(p2, 3*time.Hour) // a second failure: failed_since stays at 2 h
	mustFail(p3, time.Hour+30*time.Minute)
	f.at(4 * time.Hour)
	if _, err := f.s.MarkPaid(ctx, p3.ClaimID, "0xTreasury"); err != nil { // paid after failing: no longer failing
		t.Fatal(err)
	}
	_ = p4 // still PENDING

	for name, tc := range map[string]struct {
		before time.Time
		want   []string
	}{
		"before the first failure": {t0.Add(30 * time.Minute), nil},
		"at the first failure":     {t0.Add(time.Hour), []string{p1.ClaimID}},
		"between":                  {t0.Add(90 * time.Minute), []string{p1.ClaimID}},
		"at the second failure":    {t0.Add(2 * time.Hour), []string{p1.ClaimID, p2.ClaimID}},
		"long after":               {t0.Add(48 * time.Hour), []string{p1.ClaimID, p2.ClaimID}},
	} {
		got, err := f.s.FailedPaymentsSince(ctx, tc.before)
		if err != nil || got == nil || !reflect.DeepEqual(append([]string{}, claimIDs(got)...), append([]string{}, tc.want...)) {
			t.Errorf("%s: %v, %v; want %v", name, claimIDs(got), err, tc.want)
		}
	}
}

// What the schema itself holds: a payment's amount is positive, PAID exactly when it has a paid_at, FAILED exactly
// when it has a failure code, a reference that is exactly "rewards:claim:" and the claim's id (compared as bytes: the
// collation is ascii_bin, which ignores trailing spaces, so a plain comparison would let one through), one payment per
// claim, and only for a claim that exists. The checks are told apart by name. leased_until is a nullable DATETIME(6).
func TestPaymentsSchema(t *testing.T) {
	f := newPayFixture(t)
	c1 := sendAs(t, f.s, claimant, "external-certification", "2027-02-01")
	c2 := sendAs(t, f.s, claimant, "external-certification", "2027-02-02")
	ref := func(id string) string { return "rewards:claim:" + id }
	insert := func(claimID, reference string, amount int, status string, paidAt, code any) error {
		_, err := f.db.Exec(`INSERT INTO rw_payments (claim_id, reference, amount, to_address, status, paid_at, failure_code)
			VALUES (?, ?, ?, '0xabc', ?, ?, ?)`, claimID, reference, amount, status, paidAt, code)
		return err
	}
	now := "2027-03-03 10:00:00"
	// In order: the later rows depend on the first accepted one.
	for _, tc := range []struct {
		name    string
		err     func() error
		refusal string // "" = accepted
	}{
		{"zero coins", func() error { return insert(c1.ID, ref(c1.ID), 0, "PENDING", nil, nil) }, "ck_payments_amount"},
		{"PAID without paid_at", func() error { return insert(c1.ID, ref(c1.ID), 5, "PAID", nil, nil) }, "ck_payments_paid"},
		{"PENDING with paid_at", func() error { return insert(c1.ID, ref(c1.ID), 5, "PENDING", now, nil) }, "ck_payments_paid"},
		{"FAILED without a code", func() error { return insert(c1.ID, ref(c1.ID), 5, "FAILED", nil, nil) }, "ck_payments_failed"},
		{"PENDING with a code", func() error { return insert(c1.ID, ref(c1.ID), 5, "PENDING", nil, "rejected") }, "ck_payments_failed"},
		{"a claim that does not exist", func() error { return insert("no-such-claim", ref("no-such-claim"), 5, "PENDING", nil, nil) }, "fk_payments_claim"},
		{"a reference that is not the claim's", func() error { return insert(c1.ID, "r-6", 5, "PENDING", nil, nil) }, "ck_payments_reference"},
		{"another claim's reference", func() error { return insert(c2.ID, ref(c1.ID), 5, "PENDING", nil, nil) }, "ck_payments_reference"},
		{"no reference", func() error { return insert(c1.ID, "", 5, "PENDING", nil, nil) }, "ck_payments_reference"},
		{"the claim's reference in capitals", func() error { return insert(c1.ID, strings.ToUpper(ref(c1.ID)), 5, "PENDING", nil, nil) }, "ck_payments_reference"},
		{"the claim's reference and a trailing space", func() error { return insert(c1.ID, ref(c1.ID)+" ", 5, "PENDING", nil, nil) }, "ck_payments_reference"},
		{"PENDING", func() error { return insert(c1.ID, ref(c1.ID), 5, "PENDING", nil, nil) }, ""},
		{"a second payment, the claim", func() error { return insert(c1.ID, ref(c1.ID), 5, "PENDING", nil, nil) }, "PRIMARY"},
		{"FAILED with a code, another claim", func() error { return insert(c2.ID, ref(c2.ID), 5, "FAILED", nil, "rejected") }, ""},
	} {
		err := tc.err()
		var me *mysql.MySQLError
		switch {
		case tc.refusal == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.refusal != "" && (!errors.As(err, &me) || !strings.Contains(me.Message, tc.refusal)):
			t.Errorf("%s: %v, want a refusal by %s", tc.name, err, tc.refusal)
		}
	}

	// The lease column: nullable, with microseconds like the other instants, and empty unless a sender holds the row.
	var colType, nullable string
	if err := f.db.QueryRow(`SELECT column_type, is_nullable FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name = 'rw_payments' AND column_name = 'leased_until'`).Scan(&colType, &nullable); err != nil {
		t.Fatalf("leased_until: %v", err)
	}
	if colType != "datetime(6)" || nullable != "YES" {
		t.Errorf("leased_until is %s, nullable %s; want datetime(6), nullable", colType, nullable)
	}
	if n := scalar[int](t, f.db, `SELECT COUNT(*) FROM rw_payments WHERE leased_until IS NOT NULL`); n != 0 {
		t.Errorf("%d rows inserted with no lease have one", n)
	}
}
