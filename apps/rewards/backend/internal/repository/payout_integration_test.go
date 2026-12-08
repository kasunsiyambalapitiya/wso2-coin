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

func (openTreasury) Allow(context.Context) bool  { return true }
func (openTreasury) State() payout.TreasuryState { return payout.TreasuryOK }
func (openTreasury) IsPin(addr string) bool      { return strings.EqualFold(addr, ledgerPin) }

// payoutRig is the payment fixture with a payout service over the store, on the fixture's clock.
type payoutRig struct {
	*payFixture
	ledger *ledger
	svc    *payout.Service
}

func newPayoutRig(t *testing.T) *payoutRig {
	t.Helper()
	f := newPayFixture(t)
	f.s.EnableEmail()
	emailLogs(t) // the payout's lines and the skipped emails of claims with no approver address stay out of the output
	l := newLedger()
	return &payoutRig{payFixture: f, ledger: l, svc: payout.New(f.s, l, openTreasury{}, func() time.Time { return f.now })}
}

// approve approves a new claim as the approvals service does: the claim's payout reference and payout.Lease.
func (r *payoutRig) approve() (*repository.Claim, *repository.Payment) {
	r.t.Helper()
	r.n++
	c := sendAs(r.t, r.s, claimant, "external-certification", fmt.Sprintf("2027-02-%02d", r.n))
	_, pay, err := r.s.ApproveClaim(context.Background(), c.ID, c.Version, nimal, payout.Reference(c.ID), payout.Lease)
	if err != nil {
		r.t.Fatalf("approve %s: %v", c.ClaimNo, err)
	}
	return c, pay
}

func (r *payoutRig) paidEmails() int {
	return len(outboxRows(r.t, r.db, "WHERE template = 'claim_paid'"))
}

// An approval whose attempt moved the coins but lost the answer (a timeout) leaves a FAILED payment with a back-off.
// The job does not touch it before the back-off, then looks the reference up, finds the transfer and records PAID
// without sending again: one move, one claim_paid email, a second run of the job does nothing.
func TestPayoutTimeoutAfterTheMoveIsSettledByTheJob(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	_, pay := r.approve()

	r.ledger.loseReply = true
	failed, err := r.svc.Pay(ctx, *pay) // the approval's own attempt
	if err != nil || failed.Status != repository.PaymentFailed || failed.FailureCode != payout.CodeServiceUnavailable || failed.Attempts != 1 {
		t.Fatalf("the approval's attempt = %+v, %v; want FAILED service_unavailable after one attempt", failed, err)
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

// An approval whose attempt died without recording anything (the process went away) leaves a PENDING payment under
// the approval's lease. The job leaves it until the lease has ended, then sends it; under a used reference that is a
// replay, so the coins that moved are not moved again.
func TestPayoutAttemptThatDiedIsPickedUpAfterItsLease(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	_, pay := r.approve()
	// The attempt moved the coins and the process died before it wrote anything.
	if _, err := r.ledger.Transfer(ctx, coins.TransferRequest{ToAddress: pay.ToAddress, Amount: fmt.Sprint(pay.Amount), Reference: pay.Reference}); err != nil {
		t.Fatal(err)
	}

	r.at(payout.Lease - time.Second)
	if n, err := r.svc.RunDue(ctx, 10); err != nil || n != 0 {
		t.Fatalf("the job inside the approval's lease = %d, %v; want nothing", n, err)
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
// for a FAILED payment: the job's attempt holds it, whatever its back-off says. When the job has paid it, a retry is
// ErrAlreadyPaid. The coins move once.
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

	// Run on its own goroutine: a retry that is not refused would wait at the transfer behind the job's.
	type result struct {
		got *repository.Payment
		err error
	}
	retried := make(chan result, 1)
	go func() {
		got, err := r.svc.Retry(ctx, c.ClaimNo)
		retried <- result{got, err}
	}()
	select {
	case res := <-retried:
		if !errors.Is(res.err, repository.ErrPaymentInProgress) || res.got != nil {
			t.Fatalf("Retry during the job's attempt = %+v, %v; want ErrPaymentInProgress", res.got, res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Retry during the job's attempt was not refused: it took the payment the job is sending")
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentFailed || got.LeasedUntil == nil || !got.LeasedUntil.Equal(t0.Add(time.Minute+payout.Lease)) {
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
	if got, err := r.svc.Retry(ctx, c.ClaimNo); !errors.Is(err, repository.ErrAlreadyPaid) || got != nil {
		t.Fatalf("Retry after the payment = %+v, %v; want ErrAlreadyPaid", got, err)
	}
	if _, moved, _ := r.ledger.counts(); moved != 1 {
		t.Fatalf("%d transfers moved coins, want 1", moved)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
	}
}

// Two retries by hand of one FAILED payment at once make one attempt: one is refused with ErrPaymentInProgress while
// the other is at the transfer, and the coins move once.
func TestPayoutParallelRetriesMakeOneAttempt(t *testing.T) {
	r := newPayoutRig(t)
	ctx := context.Background()
	c, pay := r.approve()
	r.at(5 * time.Minute)
	if _, err := r.s.MarkFailed(ctx, pay.ClaimID, payout.CodeWalletNotFound, nil); err != nil { // for a person: no retry is planned
		t.Fatal(err)
	}

	release := r.ledger.hold()
	defer release()
	type result struct {
		got *repository.Payment
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			got, err := r.svc.Retry(ctx, c.ClaimNo)
			results <- result{got, err}
		}()
	}
	// One retry is at the transfer; the other is refused at once, which is what comes back first.
	var first result
	select {
	case first = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("neither retry was refused while the other held the payment")
	}
	if !errors.Is(first.err, repository.ErrPaymentInProgress) || first.got != nil {
		t.Fatalf("the retry that came back first = %+v, %v; want ErrPaymentInProgress", first.got, first.err)
	}

	release()
	var second result
	select {
	case second = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("the retry that held the payment did not finish")
	}
	if second.err != nil || second.got == nil || second.got.Status != repository.PaymentPaid {
		t.Fatalf("the retry that held the payment = %+v, %v; want it paid", second.got, second.err)
	}
	if attempts, moved, _ := r.ledger.counts(); attempts != 1 || moved != 1 {
		t.Fatalf("ledger: %d transfers asked, %d moved; want one attempt and one move", attempts, moved)
	}
	if got := r.payment(pay.ClaimID); got.Status != repository.PaymentPaid || got.Attempts != 2 || got.LeasedUntil != nil {
		t.Fatalf("the payment = %+v, want PAID after two attempts (the failure and the retry)", got)
	}
	if n := r.paidEmails(); n != 1 {
		t.Fatalf("%d claim_paid emails, want 1", n)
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
