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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// These tests drive payout.Service over the real Store on MySQL, the two together: the lease the store keeps and the
// attempts the service makes. The unit tests of each side use a fake of the other.

const ledgerPin = "0xTREASURY00000000000000000000000000000AA"

// ledger is transaction-service as the payout meets it (wso2-coin #56): one transfer per reference, a transfer under
// a used reference answered as a replay and never moved again, and a lookup by reference. A test makes it lose one
// answer (the coins move, the call times out) or hold a transfer until it says so.
type ledger struct {
	mu        sync.Mutex
	byRef     map[string]coins.Transfer
	attempts  int // transfers asked for, replays included
	moved     int // transfers that moved coins
	lookups   int
	loseReply bool          // the next new transfer moves the coins and then times out
	gate      chan struct{} // when set, a transfer waits for it to be closed before it does anything
	entered   chan struct{} // a transfer says here that it has begun waiting at the gate
}

func newLedger() *ledger {
	return &ledger{byRef: map[string]coins.Transfer{}, entered: make(chan struct{}, 16)}
}

func (l *ledger) Transfer(_ context.Context, req coins.TransferRequest) (*coins.Transfer, error) {
	l.mu.Lock()
	gate := l.gate
	l.mu.Unlock()
	if gate != nil {
		l.entered <- struct{}{}
		<-gate
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempts++
	if prev, used := l.byRef[req.Reference]; used {
		prev.Replayed = true
		return &prev, nil
	}
	t := coins.Transfer{Reference: req.Reference, FromAddress: ledgerPin, ToAddress: req.ToAddress, Amount: req.Amount + ".000000000"}
	l.byRef[req.Reference] = t
	l.moved++
	if l.loseReply {
		l.loseReply = false
		return nil, fmt.Errorf("coins: POST /wallets/master/transfer: %w", context.DeadlineExceeded)
	}
	return &t, nil
}

func (l *ledger) Transaction(_ context.Context, reference string) (*coins.Transaction, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lookups++
	t, ok := l.byRef[reference]
	if !ok {
		return nil, nil
	}
	return &coins.Transaction{Reference: t.Reference, FromAddress: t.FromAddress, ToAddress: t.ToAddress, Amount: t.Amount}, nil
}

func (l *ledger) counts() (attempts, moved, lookups int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.attempts, l.moved, l.lookups
}

// hold makes every transfer from now on wait at a gate until the returned release is called.
func (l *ledger) hold() (release func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	gate := make(chan struct{})
	l.gate = gate
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.gate = nil
			l.mu.Unlock()
			close(gate)
		})
	}
}

// openTreasury is a guard that confirms the treasury, and knows the pin.
type openTreasury struct{}

func (openTreasury) Allow(context.Context) bool     { return true }
func (openTreasury) State() payout.TreasuryState    { return payout.TreasuryOK }
func (openTreasury) IsPin(addr string) bool         { return strings.EqualFold(addr, ledgerPin) }
func (openTreasury) SourceMismatch(context.Context) {}

// payoutRig is the payment fixture with a payout service over the store, on the fixture's clock.
type payoutRig struct {
	*payFixture
	ledger *ledger
	svc    *payout.Service
}

func newPayoutRig(t *testing.T) *payoutRig { return newGuardedPayoutRig(t, openTreasury{}) }

// newGuardedPayoutRig is a payout rig whose payments go through guard.
func newGuardedPayoutRig(t *testing.T, guard payout.Guard) *payoutRig {
	t.Helper()
	f := newPayFixture(t)
	f.s.EnableEmail()
	emailLogs(t) // the payout's lines and the skipped emails of claims with no approver address stay out of the output
	l := newLedger()
	return &payoutRig{payFixture: f, ledger: l, svc: payout.New(f.s, l, guard, func() time.Time { return f.now })}
}

// switchTreasury is a guard a test opens and closes: closed, it answers as the real one does for the state it is given
// (a mismatch of the pin, or a failed check).
type switchTreasury struct {
	mu    sync.Mutex
	state payout.TreasuryState
}

func (g *switchTreasury) set(state payout.TreasuryState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state = state
}
func (g *switchTreasury) Allow(context.Context) bool { return g.State() == payout.TreasuryOK }
func (g *switchTreasury) State() payout.TreasuryState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state
}
func (g *switchTreasury) IsPin(addr string) bool { return strings.EqualFold(addr, ledgerPin) }
func (g *switchTreasury) SourceMismatch(context.Context) {
	g.set(payout.TreasuryMismatch)
}

// approve approves a new claim as the approvals service does, with the claim's payout reference. Nothing is paid: the
// payment is PENDING and due at once, for the job.
func (r *payoutRig) approve() (*repository.Claim, *repository.Payment) {
	r.t.Helper()
	r.n++
	c := sendAs(r.t, r.s, claimant, "external-certification", fmt.Sprintf("2027-02-%02d", r.n))
	approved, err := r.s.ApproveClaim(context.Background(), c.ID, c.Version, nimal, payout.Reference(c.ID))
	if err != nil {
		r.t.Fatalf("approve %s: %v", c.ClaimNo, err)
	}
	return c, approved.Payment
}

func (r *payoutRig) paidEmails() int {
	return len(outboxRows(r.t, r.db, "WHERE template = 'claim_paid'"))
}

// An approved claim is paid by the retry job, not by the approval. When the job's attempt moves the coins but loses
// the answer (a timeout) the payment is FAILED with a back-off; the job does not touch it before the back-off, then
// looks the reference up, finds the transfer and records PAID without sending again: one move, one claim_paid email,
// a second run of the job does nothing.
func TestPayoutTimeoutAfterTheMoveIsSettledByTheJob(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	_, pay := r.approve()
	if attempts, moved, lookups := r.ledger.counts(); attempts != 0 || moved != 0 || lookups != 0 {
		t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups after the approval; want none, the job pays", attempts, moved, lookups)
	}

	r.ledger.loseReply = true
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 { // the job's first attempt, the instant of the approval
		t.Fatalf("the job's first run = %d, %v; want the payment settled (as failed)", n, err)
	}
	failed := r.payment(pay.ClaimID)
	if failed.Status != repository.PaymentFailed || failed.FailureCode != payout.CodeServiceUnavailable || failed.Attempts != 1 {
		t.Fatalf("after the first run = %+v; want FAILED service_unavailable after one attempt", failed)
	}

	r.at(30 * time.Second)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 {
		t.Fatalf("the job inside the back-off = %d, %v; want nothing", n, err)
	}
	r.at(time.Minute)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
		t.Fatalf("the job after the back-off = %d, %v; want one payment settled", n, err)
	}
	got := r.payment(pay.ClaimID)
	if got.Status != repository.PaymentPaid || got.Attempts != 2 || got.FromAddress != ledgerPin || got.LeasedUntil != nil || got.NextAttemptAt != nil {
		t.Fatalf("after the job = %+v, want PAID after two attempts, with no lease and no next attempt", got)
	}
	if attempts, moved, lookups := r.ledger.counts(); attempts != 1 || moved != 1 || lookups != 1 {
		t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups; want 1, 1 and 1 (found by the lookup, never sent again)", attempts, moved, lookups)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
	}
	r.at(10 * time.Minute)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 || r.paidEmails() != 1 {
		t.Fatalf("a later run of the job = %d, %v with %d emails; want nothing more", n, err, r.paidEmails())
	}
}

// The job pays an approved claim at its first run, with one transfer and no lookup (nothing was attempted before), and
// queues the claim_paid email with the payment: the approval itself paid nothing and queued nothing.
func TestPayoutApprovedClaimIsPaidByTheJob(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	_, pay := r.approve()
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentPending || got.Attempts != 0 || r.paidEmails() != 0 {
		t.Fatalf("after the approval = %+v with %d claim_paid emails; want PENDING, no attempt, no email", got, r.paidEmails())
	}

	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
		t.Fatalf("the job at the approval's instant = %d, %v; want the payment settled", n, err)
	}
	got := r.payment(pay.ClaimID)
	if got.Status != repository.PaymentPaid || got.Attempts != 1 || got.FromAddress != ledgerPin || got.PaidAt == nil || got.LeasedUntil != nil {
		t.Fatalf("after the job = %+v, want PAID after one attempt", got)
	}
	if attempts, moved, lookups := r.ledger.counts(); attempts != 1 || moved != 1 || lookups != 0 {
		t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups; want 1, 1 and 0", attempts, moved, lookups)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
	}
}

// A job attempt that died without recording anything (the process went away) leaves the payment under the lease the
// job took. The job leaves it until the lease has ended, then sends it; under a used reference that is a replay, so the
// coins that moved are not moved again.
func TestPayoutAttemptThatDiedIsPickedUpAfterItsLease(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	_, pay := r.approve()
	// The job took the payment, the attempt moved the coins and the process died before it wrote anything.
	if due, err := r.s.DuePayments(ctx, r.now, 1, payout.Lease); err != nil || len(due) != 1 {
		t.Fatalf("the job's claim = %v, %v; want the payment", claimIDs(due), err)
	}
	if _, err := r.ledger.Transfer(ctx, coins.TransferRequest{ToAddress: pay.ToAddress, Amount: fmt.Sprint(pay.Amount), Reference: pay.Reference}); err != nil {
		t.Fatal(err)
	}

	r.at(payout.Lease - time.Second)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 {
		t.Fatalf("the job inside the dead attempt's lease = %d, %v; want nothing", n, err)
	}
	r.at(payout.Lease)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
		t.Fatalf("the job when the lease has ended = %d, %v; want the payment settled", n, err)
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentPaid || got.Attempts != 1 || got.LeasedUntil != nil {
		t.Fatalf("after the job = %+v, want PAID after one attempt", got)
	}
	if _, moved, _ := r.ledger.counts(); moved != 1 {
		t.Fatalf("%d transfers moved coins, want 1", moved)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
	}
}

// A retry by hand while the job is sending the same payment is 409 payment_in_progress (ErrPaymentInProgress), also
// for a FAILED payment: the job's attempt holds it, whatever its back-off says, and the row is left as it is. When the
// job has paid it, a retry is ErrAlreadyPaid. The coins move once.
func TestPayoutRetryDuringTheJobsAttemptIsRefused(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	c, pay := r.approve()
	if _, err := r.s.MarkFailed(ctx, pay.ClaimID, payout.CodeServiceUnavailable, ptr(t0.Add(time.Minute))); err != nil { // an attempt that moved nothing
		t.Fatal(err)
	}
	r.at(time.Minute) // its back-off has come

	release := r.ledger.hold()
	defer release()
	var wg sync.WaitGroup
	var jobN int
	var jobErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		jobN, jobErr = r.svc.RunDue(ctx, 10)
	}()
	select {
	case <-r.ledger.entered: // the job holds the row and is at the transfer
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not reach the transfer")
	}

	if got, err := r.s.QueuePayment(ctx, c.ClaimNo); !errors.Is(err, repository.ErrPaymentInProgress) || got != nil {
		t.Fatalf("a retry during the job's attempt = %+v, %v; want ErrPaymentInProgress", got, err)
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentFailed || got.LeasedUntil == nil || !got.LeasedUntil.Equal(t0.Add(time.Minute+payout.Lease)) ||
		got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("the refused retry changed the row: %+v", got)
	}

	release()
	wg.Wait()
	if jobErr != nil || jobN != 1 {
		t.Fatalf("the job = %d, %v; want one payment settled", jobN, jobErr)
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentPaid || got.Attempts != 2 || got.LeasedUntil != nil {
		t.Fatalf("after the job = %+v, want PAID after two attempts", got)
	}
	if got, err := r.s.QueuePayment(ctx, c.ClaimNo); !errors.Is(err, repository.ErrAlreadyPaid) || got != nil {
		t.Fatalf("a retry after the payment = %+v, %v; want ErrAlreadyPaid", got, err)
	}
	if _, moved, _ := r.ledger.counts(); moved != 1 {
		t.Fatalf("%d transfers moved coins, want 1", moved)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
	}
}

// A FAILED payment that waits for a person (no retry planned) is not touched by the job, however long it waits. Two
// retries by hand of it at once both queue it, and the job then makes one attempt, pays it and queues one email: the
// coins move once, and a run after that does nothing.
func TestPayoutRetriesByHandQueueOneAttemptForTheJob(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	c, pay := r.approve()
	r.at(5 * time.Minute)
	if _, err := r.s.MarkFailed(ctx, pay.ClaimID, payout.CodeWalletNotFound, nil); err != nil { // for a person: no retry is planned
		t.Fatal(err)
	}
	r.at(time.Hour)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 {
		t.Fatalf("the job with nothing queued = %d, %v; want nothing: the payment waits for a person", n, err)
	}

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := r.s.QueuePayment(ctx, c.ClaimNo); err != nil || got.Status != repository.PaymentFailed {
				t.Errorf("a retry by hand = %+v, %v; want the FAILED payment, queued", got, err)
			}
		}()
	}
	wg.Wait()
	if attempts, _, _ := r.ledger.counts(); attempts != 0 {
		t.Fatalf("%d transfers asked by the retries; a retry pays nothing", attempts)
	}

	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
		t.Fatalf("the job after the retries = %d, %v; want one payment settled", n, err)
	}
	if attempts, moved, lookups := r.ledger.counts(); attempts != 1 || moved != 1 || lookups != 1 {
		t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups; want one attempt and one move (after one lookup, the payment had been tried)", attempts, moved, lookups)
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentPaid || got.Attempts != 2 || got.LeasedUntil != nil {
		t.Fatalf("the payment = %+v, want PAID after two attempts (the failure and the job's)", got)
	}
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 || r.paidEmails() != 1 {
		t.Fatalf("a later run of the job = %d, %v with %d emails; want nothing more and one email", n, err, r.paidEmails())
	}
}

// The job leases the payments one at a time: while it sends the first, the second is not leased yet (its attempt will
// start under a lease of its own, whenever its turn comes, and not under one that has been running since the run began).
// Both are paid in the end.
func TestPayoutJobLeasesOnePaymentAtATime(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	var ids []string
	for range 2 {
		_, pay := r.approve()
		ids = append(ids, pay.ClaimID)
		if _, err := r.s.MarkFailed(ctx, pay.ClaimID, payout.CodeServiceUnavailable, ptr(t0.Add(time.Minute))); err != nil { // moved nothing
			t.Fatal(err)
		}
	}
	r.at(time.Minute)

	release := r.ledger.hold()
	defer release()
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := r.svc.RunDue(ctx, 10)
		done <- result{n, err}
	}()
	select {
	case <-r.ledger.entered: // the job is at the first payment's transfer
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not reach the transfer")
	}
	if n := scalar[int](t, r.db, `SELECT COUNT(*) FROM rw_payments WHERE leased_until IS NOT NULL`); n != 1 {
		t.Errorf("%d payments are leased while the job sends the first, want 1 (the second is not its turn yet)", n)
	}

	release()
	select {
	case res := <-done:
		if res.err != nil || res.n != 2 {
			t.Fatalf("the job = %d, %v; want both payments settled", res.n, res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the job did not finish")
	}
	for _, id := range ids {
		if got := r.payment(id); got.Status != repository.PaymentPaid || got.Attempts != 2 || got.LeasedUntil != nil {
			t.Errorf("payment %s = %+v, want PAID after two attempts with no lease", id, got)
		}
	}
	if _, moved, _ := r.ledger.counts(); moved != 2 {
		t.Errorf("%d transfers moved coins, want 2", moved)
	}
}

// A payment the treasury guard holds is not failing: nothing is sent, so run after run it keeps its attempts and is due
// again a minute later (a growing back-off would put it hours out after a few runs, and People Operations would have to
// retry every payment by hand once the pin was fixed), with the treasury code on it so a person sees why it waits, and
// the job does not touch it inside the minute. As soon as the guard passes the next run pays it, with the lookup of the
// reference that a payment which was attempted before gets, and the coins move once.
func TestPayoutHeldPaymentKeepsItsAttemptsAndIsPaidOnceTheGuardPasses(t *testing.T) {
	for name, state := range map[string]payout.TreasuryState{"mismatch": payout.TreasuryMismatch, "unavailable": payout.TreasuryError} {
		for _, earlier := range []int{0, 2} { // attempts that ended before the holds
			t.Run(fmt.Sprintf("%s after %d earlier attempts", name, earlier), func(t *testing.T) {
				guard := &switchTreasury{state: state}
				r := newGuardedPayoutRig(t, guard)
				ctx := context.Background()
				_, pay := r.approve()
				code := payout.CodeTreasuryMismatch
				if state == payout.TreasuryError {
					code = payout.CodeTreasuryUnavailable
				}
				// The earlier attempts failed for another reason, at the approval's instant (the clock has not moved).
				for i := range earlier {
					if _, err := r.s.MarkFailed(ctx, pay.ClaimID, payout.CodeServiceUnavailable, ptr(t0.Add(time.Duration(i+1)*time.Minute))); err != nil {
						t.Fatal(err)
					}
				}
				r.at(time.Duration(earlier) * time.Minute) // the last earlier back-off has come

				for run := 0; run < 5; run++ {
					if run > 0 {
						// Inside the minute the job takes nothing: the payment is not due.
						r.now = r.now.Add(payout.HoldRetryAfter / 2)
						if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 {
							t.Fatalf("run %d inside the minute = %d, %v; want nothing due", run, n, err)
						}
						r.now = r.now.Add(payout.HoldRetryAfter / 2)
					}
					at := r.now
					if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
						t.Fatalf("run %d = %d, %v; want the held payment settled", run, n, err)
					}
					got := r.payment(pay.ClaimID)
					if got.Status != repository.PaymentFailed || got.FailureCode != code || got.Attempts != earlier ||
						got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(at.Add(payout.HoldRetryAfter)) || got.LeasedUntil != nil {
						t.Fatalf("after hold %d (at %v) = %+v; want FAILED %s with the same %d attempts, due in %v, no lease", run, at, got, code, earlier, payout.HoldRetryAfter)
					}
					// The run of failures began at t0: with the first earlier attempt, or with the first hold.
					if got.FailedSince == nil || !got.FailedSince.Equal(t0) {
						t.Fatalf("after hold %d: failed_since = %v, want %v kept from the first failure", run, got.FailedSince, t0)
					}
				}
				if attempts, moved, lookups := r.ledger.counts(); attempts != 0 || moved != 0 || lookups != 0 {
					t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups while the guard held; want none", attempts, moved, lookups)
				}

				guard.set(payout.TreasuryOK)
				if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 { // still inside the last hold's minute
					t.Fatalf("a run right after the guard passed = %d, %v; want nothing: the payment waits out its minute", n, err)
				}
				r.now = r.now.Add(payout.HoldRetryAfter)
				if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
					t.Fatalf("the run when the minute is over = %d, %v; want the payment paid", n, err)
				}
				got := r.payment(pay.ClaimID)
				if got.Status != repository.PaymentPaid || got.Attempts != earlier+1 || got.FailureCode != "" || got.FailedSince != nil || got.NextAttemptAt != nil || got.LeasedUntil != nil {
					t.Fatalf("after the guard passed = %+v; want PAID, one attempt more than before, the failure forgotten", got)
				}
				wantLookups := 0
				if earlier > 0 {
					wantLookups = 1
				}
				if attempts, moved, lookups := r.ledger.counts(); attempts != 1 || moved != 1 || lookups != wantLookups {
					t.Fatalf("ledger: %d transfers asked, %d moved, %d lookups; want 1, 1 and %d", attempts, moved, lookups, wantLookups)
				}
				if n := r.paidEmails(); n != 1 {
					t.Fatalf("%d claim_paid emails, want 1", n)
				}
			})
		}
	}
}

// A hold that lasts a day is a payment that needs a person, so it is in the daily digest: failed_since is set by the
// first hold and kept by every one after it, and the digest asks for the payments failing since 24 hours ago. A hold of
// 23 hours is not in its list yet.
func TestPayoutHoldOfADayReachesTheDigest(t *testing.T) {
	guard := &switchTreasury{state: payout.TreasuryMismatch}
	r := newGuardedPayoutRig(t, guard)
	ctx := context.Background()
	_, pay := r.approve()
	digestList := func() []string {
		t.Helper()
		failing, err := r.s.FailedPaymentsSince(ctx, r.now.Add(-jobs.FailingFor))
		if err != nil {
			t.Fatal(err)
		}
		return claimIDs(failing)
	}
	for minutes := 0; minutes <= 25*60; minutes += 30 { // a run every half hour, for 25 hours
		r.at(time.Duration(minutes) * time.Minute)
		if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 1 {
			t.Fatalf("run at minute %d = %d, %v; want the held payment settled", minutes, n, err)
		}
		got := r.payment(pay.ClaimID)
		if got.Attempts != 0 || got.FailedSince == nil || !got.FailedSince.Equal(t0) {
			t.Fatalf("at minute %d = %+v; want no attempt and failed_since at the first hold, %v", minutes, got, t0)
		}
		switch listed := digestList(); {
		case minutes < 24*60 && len(listed) != 0:
			t.Fatalf("at minute %d the digest lists %v, want nothing: the hold is under a day old", minutes, listed)
		case minutes >= 24*60 && (len(listed) != 1 || listed[0] != pay.ClaimID):
			t.Fatalf("at minute %d the digest lists %v, want the held payment", minutes, listed)
		}
	}
}
