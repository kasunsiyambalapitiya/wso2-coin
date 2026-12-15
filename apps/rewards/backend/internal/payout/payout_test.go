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

package payout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

const (
	testPin    = "0xTREASURY00000000000000000000000000000AA"
	testWallet = "0xAbC1230000000000000000000000000000000001"
	testClaim  = "0192f3c4-0000-7000-8000-000000000001"
)

var testNow = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// dueCall is what one DuePayments call was asked.
type dueCall struct {
	now   time.Time
	limit int
	lease time.Duration
}

type markedPaid struct{ claimID, from string }
type markedFailed struct {
	claimID, code string
	next          *time.Time
}
type markedHeld struct {
	claimID, code string
	next          time.Time
}

// fakeStore keeps the payment rows a test adds and settles them the way repository.Store does: one more attempt
// for every mark.
type fakeStore struct {
	rows       map[string]*repository.Payment
	paid       []markedPaid
	failed     []markedFailed
	held       []markedHeld
	markCtxErr []error          // ctx.Err() as each mark was called
	markErr    map[string]error // a mark of this claim fails

	due       []repository.Payment // what is due: DuePayments hands out up to its limit of them, each once
	dueErr    error
	dueErrAt  int // the call (from 1) that fails with dueErr; 0 for every call
	dueCalls  []dueCall
	dueCalled bool
	events    []string // "due" for each DuePayments call and "paid:<claim>" or "failed:<claim>" for each mark, in order
}

func newFakeStore(ps ...repository.Payment) *fakeStore {
	s := &fakeStore{rows: map[string]*repository.Payment{}, markErr: map[string]error{}}
	for _, p := range ps {
		p := p
		s.rows[p.ClaimID] = &p
	}
	return s
}

func (s *fakeStore) MarkPaid(ctx context.Context, claimID, from string) (*repository.Payment, error) {
	s.markCtxErr = append(s.markCtxErr, ctx.Err())
	if err := s.markErr[claimID]; err != nil {
		return nil, err
	}
	s.events = append(s.events, "paid:"+claimID)
	s.paid = append(s.paid, markedPaid{claimID, from})
	p := s.rows[claimID]
	p.Status, p.FromAddress, p.FailureCode, p.NextAttemptAt = repository.PaymentPaid, from, "", nil
	p.Attempts++
	out := *p
	return &out, nil
}

func (s *fakeStore) MarkFailed(ctx context.Context, claimID, code string, next *time.Time) (*repository.Payment, error) {
	s.markCtxErr = append(s.markCtxErr, ctx.Err())
	if err := s.markErr[claimID]; err != nil {
		return nil, err
	}
	s.events = append(s.events, "failed:"+claimID)
	s.failed = append(s.failed, markedFailed{claimID, code, next})
	p := s.rows[claimID]
	p.Status, p.FailureCode, p.NextAttemptAt = repository.PaymentFailed, code, next
	p.Attempts++
	out := *p
	return &out, nil
}

// MarkHeld is a hold of the treasury guard: FAILED with the code and the next attempt, the attempts as they were, and
// failed_since kept or set (the fake's clock is testNow).
func (s *fakeStore) MarkHeld(ctx context.Context, claimID, code string, next time.Time) (*repository.Payment, error) {
	s.markCtxErr = append(s.markCtxErr, ctx.Err())
	if err := s.markErr[claimID]; err != nil {
		return nil, err
	}
	s.events = append(s.events, "held:"+claimID)
	s.held = append(s.held, markedHeld{claimID, code, next})
	p := s.rows[claimID]
	p.Status, p.FailureCode, p.NextAttemptAt = repository.PaymentFailed, code, &next
	if p.FailedSince == nil {
		since := testNow
		p.FailedSince = &since
	}
	out := *p
	return &out, nil
}

func (s *fakeStore) DuePayments(_ context.Context, now time.Time, limit int, lease time.Duration) ([]repository.Payment, error) {
	s.dueCalled = true
	s.dueCalls = append(s.dueCalls, dueCall{now, limit, lease})
	s.events = append(s.events, "due")
	if s.dueErr != nil && (s.dueErrAt == 0 || s.dueErrAt == len(s.dueCalls)) {
		return nil, s.dueErr
	}
	n := min(limit, len(s.due))
	out := append([]repository.Payment(nil), s.due[:n]...)
	s.due = s.due[n:]
	return out, nil
}

// fakeCoins answers Transfer and Transaction with the test's functions and records what it was asked.
type fakeCoins struct {
	transfer    func(coins.TransferRequest) (*coins.Transfer, error)
	transaction func(ref string) (*coins.Transaction, error)
	transfers   []coins.TransferRequest
	lookups     []string
}

func (c *fakeCoins) Transfer(_ context.Context, req coins.TransferRequest) (*coins.Transfer, error) {
	c.transfers = append(c.transfers, req)
	return c.transfer(req)
}

func (c *fakeCoins) Transaction(_ context.Context, ref string) (*coins.Transaction, error) {
	c.lookups = append(c.lookups, ref)
	if c.transaction == nil {
		return nil, nil
	}
	return c.transaction(ref)
}

type fakeGuard struct {
	allow      bool
	state      TreasuryState
	allowed    int
	mismatches int // SourceMismatch calls
}

func (g *fakeGuard) Allow(context.Context) bool { g.allowed++; return g.allow }
func (g *fakeGuard) State() TreasuryState       { return g.state }
func (g *fakeGuard) IsPin(addr string) bool     { return strings.EqualFold(addr, testPin) }
func (g *fakeGuard) SourceMismatch(context.Context) {
	g.mismatches++
	g.allow, g.state = false, TreasuryMismatch
}

type rig struct {
	svc   *Service
	store *fakeStore
	coins *fakeCoins
	guard *fakeGuard
	logs  *bytes.Buffer // what the service logged: the default logger is the rig's until the test ends
}

// newRig pays from testPin: an open guard and a transfer that answers as transaction-service does, from the pin and with
// nine decimals. Logs are captured, so a test's output stays clean. A test that wants another answer replaces the field.
func newRig(t *testing.T, ps ...repository.Payment) *rig {
	t.Helper()
	r := &rig{store: newFakeStore(ps...), coins: &fakeCoins{}, guard: &fakeGuard{allow: true, state: TreasuryOK}, logs: captureLogs(t)}
	r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
		return &coins.Transfer{Reference: req.Reference, FromAddress: testPin, ToAddress: req.ToAddress,
			Amount: req.Amount + ".000000000"}, nil
	}
	r.svc = New(r.store, r.coins, r.guard, func() time.Time { return testNow })
	return r
}

func payment(attempts int) repository.Payment {
	return repository.Payment{ClaimID: testClaim, ClaimNo: "RW-0001", Reference: Reference(testClaim),
		ToAddress: testWallet, Amount: 10, Status: repository.PaymentPending, Attempts: attempts}
}

// upstream is what transaction-service answers with: a status and a JSON message, wrapped as the client wraps it.
func upstream(status int, message string) error {
	return fmt.Errorf("coins: POST /wallets/master/transfer: %w",
		apierror.New(status, []byte(fmt.Sprintf(`{"message":%q}`, message))))
}

var errTimeout = fmt.Errorf("coins: POST /wallets/master/transfer: %w", context.DeadlineExceeded)

func at(d time.Duration) *time.Time { t := testNow.Add(d); return &t }

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func TestReference(t *testing.T) {
	got := Reference("0192f3c4-0000-7000-8000-000000000001")
	if got != "rewards:claim:0192f3c4-0000-7000-8000-000000000001" {
		t.Fatalf("Reference = %q", got)
	}
	if len(got) != 50 {
		t.Fatalf("a reference is %d characters, want 50", len(got))
	}
}

func TestPayHappy(t *testing.T) {
	r := newRig(t, payment(0))
	got, err := r.svc.Pay(context.Background(), payment(0))
	if err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if got.Status != repository.PaymentPaid || got.FromAddress != testPin {
		t.Fatalf("payment = %+v", got)
	}
	want := coins.TransferRequest{ToAddress: testWallet, Amount: "10", Reference: Reference(testClaim)}
	if len(r.coins.transfers) != 1 || r.coins.transfers[0] != want {
		t.Fatalf("transfers = %+v, want one of %+v", r.coins.transfers, want)
	}
	if len(r.coins.lookups) != 0 {
		t.Fatalf("a first attempt looked the reference up: %v", r.coins.lookups)
	}
	if len(r.store.paid) != 1 || r.store.paid[0] != (markedPaid{testClaim, testPin}) || len(r.store.failed) != 0 {
		t.Fatalf("marks: paid %+v failed %+v", r.store.paid, r.store.failed)
	}
}

func TestPayReplayed(t *testing.T) {
	r := newRig(t, payment(0))
	r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
		return &coins.Transfer{Reference: req.Reference, FromAddress: testPin, ToAddress: req.ToAddress, Amount: "10.000000000", Replayed: true}, nil
	}
	got, err := r.svc.Pay(context.Background(), payment(0))
	if err != nil || got.Status != repository.PaymentPaid {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if !strings.Contains(r.logs.String(), "result=replayed") {
		t.Fatalf("the log does not say replayed:\n%s", r.logs)
	}
}

func TestPayTimeoutThenLookupFindsTransfer(t *testing.T) {
	r := newRig(t, payment(0))
	r.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) { return nil, errTimeout }

	first, err := r.svc.Pay(context.Background(), payment(0))
	if err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if first.Status != repository.PaymentFailed || first.FailureCode != CodeServiceUnavailable || !sameTime(first.NextAttemptAt, at(time.Minute)) {
		t.Fatalf("after the timeout: %+v", first)
	}

	// The transfer did go through. The second attempt looks it up and pays nothing.
	r.coins.transaction = func(ref string) (*coins.Transaction, error) {
		return &coins.Transaction{Reference: ref, FromAddress: testPin, ToAddress: testWallet, Amount: "10.000000000"}, nil
	}
	second, err := r.svc.Pay(context.Background(), *first)
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if second.Status != repository.PaymentPaid || second.FromAddress != testPin || second.Attempts != 2 {
		t.Fatalf("after the lookup: %+v", second)
	}
	if len(r.coins.transfers) != 1 {
		t.Fatalf("Transfer called %d times, want once: the coins had moved", len(r.coins.transfers))
	}
	if len(r.coins.lookups) != 1 || r.coins.lookups[0] != Reference(testClaim) {
		t.Fatalf("lookups = %v", r.coins.lookups)
	}
}

func TestPayLookupNotFoundRetriesSameReference(t *testing.T) {
	r := newRig(t, payment(1))
	r.coins.transaction = func(string) (*coins.Transaction, error) { return nil, nil }

	got, err := r.svc.Pay(context.Background(), payment(1))
	if err != nil || got.Status != repository.PaymentPaid {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if len(r.coins.lookups) != 1 || len(r.coins.transfers) != 1 {
		t.Fatalf("lookups %v, transfers %v", r.coins.lookups, r.coins.transfers)
	}
	if r.coins.transfers[0].Reference != Reference(testClaim) || r.coins.lookups[0] != r.coins.transfers[0].Reference {
		t.Fatalf("the retry changed the reference: looked up %q, sent %q", r.coins.lookups[0], r.coins.transfers[0].Reference)
	}
}

// A treasury guard that does not confirm the treasury holds the payment: nothing is sent or looked up, and the hold is
// not an attempt. The payment is FAILED with the treasury code, so People Operations sees why it waits, with its
// attempts as they were, due again in a minute whatever it had before (HoldRetryAfter, not the growing back-off), and
// the hold is written with MarkHeld, never MarkFailed, which counts an attempt.
func TestPayTreasuryGuardHoldsThePayment(t *testing.T) {
	cases := map[string]struct {
		state TreasuryState
		code  string
	}{
		"mismatch": {TreasuryMismatch, CodeTreasuryMismatch},
		"error":    {TreasuryError, CodeTreasuryUnavailable},
		"unknown":  {TreasuryUnknown, CodeTreasuryUnavailable},
	}
	for name, tc := range cases {
		for _, attempts := range []int{0, 2, 9} {
			t.Run(fmt.Sprintf("%s after %d attempts", name, attempts), func(t *testing.T) {
				r := newRig(t, payment(attempts))
				r.guard.allow, r.guard.state = false, tc.state
				got, err := r.svc.Pay(context.Background(), payment(attempts))
				if err != nil {
					t.Fatalf("Pay: %v", err)
				}
				if got.Status != repository.PaymentFailed || got.FailureCode != tc.code || got.Attempts != attempts || !sameTime(got.NextAttemptAt, at(time.Minute)) {
					t.Fatalf("payment = %+v, want FAILED %s after the same %d attempts, due in a minute", got, tc.code, attempts)
				}
				if got.FailedSince == nil {
					t.Fatalf("payment = %+v: a hold sets failed_since, so a hold of a day reaches the daily digest", got)
				}
				if len(r.store.failed) != 0 || len(r.store.held) != 1 || r.store.held[0].code != tc.code {
					t.Fatalf("failed %v, held %v: a hold is written as a hold, not as an attempt", r.store.failed, r.store.held)
				}
				if len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 {
					t.Fatalf("transfers %v, lookups %v: nothing may be sent while the treasury is not confirmed", r.coins.transfers, r.coins.lookups)
				}
			})
		}
	}
}

// Hold after hold, run after run, the payment keeps its attempts and waits a minute each time (a growing back-off
// would put it hours out after a few of them, and People Operations would retry every payment by hand once the pin was
// fixed). Once the guard passes the payment is paid at its next run, by a lookup and a transfer as any payment that
// was attempted before.
func TestHeldPaymentKeepsItsAttemptsAndIsPaidOnceTheGuardPasses(t *testing.T) {
	r := newRig(t, payment(2))
	r.guard.allow, r.guard.state = false, TreasuryMismatch
	p := payment(2)
	for run := 1; run <= 6; run++ {
		got, err := r.svc.Pay(context.Background(), p)
		if err != nil || got.Attempts != 2 || got.FailureCode != CodeTreasuryMismatch || !sameTime(got.NextAttemptAt, at(time.Minute)) {
			t.Fatalf("hold %d = %+v, %v; want the same 2 attempts and a minute", run, got, err)
		}
		p = *got // the next run reads the row as the hold left it
	}
	if len(r.store.failed) != 0 || len(r.store.held) != 6 || len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 {
		t.Fatalf("failed %v, held %d, transfers %v, lookups %v", r.store.failed, len(r.store.held), r.coins.transfers, r.coins.lookups)
	}

	r.guard.allow, r.guard.state = true, TreasuryOK
	got, err := r.svc.Pay(context.Background(), p)
	if err != nil || got.Status != repository.PaymentPaid || got.Attempts != 3 {
		t.Fatalf("Pay once the guard passes = %+v, %v; want PAID after the 2 attempts and this one", got, err)
	}
	if len(r.coins.lookups) != 1 || len(r.coins.transfers) != 1 {
		t.Fatalf("lookups %v, transfers %v; want the lookup of a payment that was attempted, then the transfer", r.coins.lookups, r.coins.transfers)
	}
}

// The hold is written on a context of its own, like every outcome: a run cancelled at the shutdown deadline, with the
// guard not confirmed, still records the hold.
func TestPayHoldIsWrittenAfterTheCallerIsCancelled(t *testing.T) {
	r := newRig(t, payment(0))
	r.guard.allow, r.guard.state = false, TreasuryError
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := r.svc.Pay(ctx, payment(0)); err != nil || got.FailureCode != CodeTreasuryUnavailable {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if len(r.store.markCtxErr) != 1 || r.store.markCtxErr[0] != nil {
		t.Fatalf("the hold ran on a cancelled context: %v", r.store.markCtxErr)
	}
}

func TestPayLookupErrorRetries(t *testing.T) {
	r := newRig(t, payment(1))
	r.coins.transaction = func(string) (*coins.Transaction, error) {
		return nil, fmt.Errorf("coins: GET /transactions/x: %w", apierror.New(http.StatusBadGateway, []byte("bad gateway")))
	}
	got, err := r.svc.Pay(context.Background(), payment(1))
	if err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if got.Status != repository.PaymentFailed || got.FailureCode != CodeServiceUnavailable || !sameTime(got.NextAttemptAt, at(5*time.Minute)) {
		t.Fatalf("payment = %+v", got)
	}
	if len(r.coins.transfers) != 0 {
		t.Fatal("a payment whose lookup failed was sent again: the coins may have moved")
	}
}

// A lookup that is refused is recorded with the code of its refusal, the one a transfer's refusal gets (FailureCode),
// not always service_unavailable: a 403 on GET /transactions/{reference} (the app may transfer but not read) is
// not_registered and a 400 is rejected, so People Operations sees the real cause. The attempt still stops before the
// transfer, since the coins may have moved. What a code allows is the code's: a refusal that is rejected is not
// retried by itself, the others wait out their back-off.
func TestPayLookupErrorIsRecordedWithItsOwnCode(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		code      string
		retriedIn time.Duration // 0: not retried by itself
	}{
		"401 unauthorized":    {apierror.New(http.StatusUnauthorized, []byte(`{"message":"no"}`)), CodeServiceUnavailable, 5 * time.Minute},
		"403 forbidden":       {apierror.New(http.StatusForbidden, []byte(`{"message":"no"}`)), CodeNotRegistered, 5 * time.Minute},
		"400 bad request":     {apierror.New(http.StatusBadRequest, []byte(`{"message":"bad reference"}`)), CodeRejected, 0},
		"422 unprocessable":   {apierror.New(http.StatusUnprocessableEntity, []byte(`{}`)), CodeRejected, 0},
		"429 too many":        {apierror.New(http.StatusTooManyRequests, nil), CodeServiceUnavailable, 5 * time.Minute},
		"502 bad gateway":     {apierror.New(http.StatusBadGateway, []byte("bad gateway")), CodeServiceUnavailable, 5 * time.Minute},
		"a network error":     {errors.New("dial tcp: connection refused"), CodeServiceUnavailable, 5 * time.Minute},
		"a wrapped 403 error": {fmt.Errorf("coins: GET /transactions/x: %w", apierror.New(http.StatusForbidden, nil)), CodeNotRegistered, 5 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			captureLogs(t)
			r := newRig(t, payment(1))
			r.coins.transaction = func(string) (*coins.Transaction, error) { return nil, tc.err }
			got, err := r.svc.Pay(context.Background(), payment(1))
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if got.Status != repository.PaymentFailed || got.FailureCode != tc.code {
				t.Fatalf("payment = %+v, want FAILED with %s", got, tc.code)
			}
			if tc.retriedIn == 0 && got.NextAttemptAt != nil || tc.retriedIn != 0 && !sameTime(got.NextAttemptAt, at(tc.retriedIn)) {
				t.Errorf("next attempt = %v, want in %v", got.NextAttemptAt, tc.retriedIn)
			}
			if len(r.coins.transfers) != 0 {
				t.Error("a payment whose lookup was refused was sent: the coins may have moved")
			}
		})
	}
}

func TestPayLookupFoundMatches(t *testing.T) {
	r := newRig(t, payment(1))
	// The ledger writes the addresses in lower case and the amount with nine decimals; neither matters.
	r.coins.transaction = func(ref string) (*coins.Transaction, error) {
		return &coins.Transaction{Reference: ref, FromAddress: strings.ToLower(testPin), ToAddress: strings.ToLower(testWallet), Amount: "10.000000000"}, nil
	}
	got, err := r.svc.Pay(context.Background(), payment(1))
	if err != nil || got.Status != repository.PaymentPaid {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if len(r.store.paid) != 1 || r.store.paid[0].from != strings.ToLower(testPin) {
		t.Fatalf("paid = %+v: the payer is what the ledger says", r.store.paid)
	}
	if len(r.coins.transfers) != 0 {
		t.Fatal("a transfer already in the ledger was sent again")
	}
}

// What a reference holds that is not this payment is never paid and never retried.
func TestPayReferenceHoldsAnotherTransfer(t *testing.T) {
	other := "0xFFFF000000000000000000000000000000000002"
	cases := map[string]coins.Transaction{
		"another payer":     {FromAddress: other, ToAddress: testWallet, Amount: "10.000000000"},
		"another recipient": {FromAddress: testPin, ToAddress: other, Amount: "10.000000000"},
		"another amount":    {FromAddress: testPin, ToAddress: testWallet, Amount: "11.000000000"},
		"a fraction":        {FromAddress: testPin, ToAddress: testWallet, Amount: "10.500000000"},
		"unreadable amount": {FromAddress: testPin, ToAddress: testWallet, Amount: "ten"},
	}
	for name, tx := range cases {
		tx := tx
		t.Run("lookup, "+name, func(t *testing.T) {
			r := newRig(t, payment(1))
			r.coins.transaction = func(ref string) (*coins.Transaction, error) { tx.Reference = ref; return &tx, nil }
			got, err := r.svc.Pay(context.Background(), payment(1))
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if got.Status != repository.PaymentFailed || got.FailureCode != CodeReferenceConflict || got.NextAttemptAt != nil {
				t.Fatalf("payment = %+v", got)
			}
			if len(r.coins.transfers) != 0 || len(r.store.paid) != 0 {
				t.Fatalf("transfers %v, paid %v", r.coins.transfers, r.store.paid)
			}
			if !strings.Contains(r.logs.String(), "level=ERROR") || strings.Contains(r.logs.String(), other) {
				t.Fatalf("want an error log without the address:\n%s", r.logs)
			}
			// A lookup can find a transfer made before the pin was changed on purpose: it pauses nothing (TM-8).
			if r.guard.mismatches != 0 {
				t.Fatalf("a lookup paused payments (%d SourceMismatch calls)", r.guard.mismatches)
			}
		})
		t.Run("transfer, "+name, func(t *testing.T) {
			r := newRig(t, payment(0))
			r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
				return &coins.Transfer{Reference: req.Reference, FromAddress: tx.FromAddress, ToAddress: tx.ToAddress, Amount: tx.Amount, Replayed: true}, nil
			}
			got, err := r.svc.Pay(context.Background(), payment(0))
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if got.Status != repository.PaymentFailed || got.FailureCode != CodeReferenceConflict || got.NextAttemptAt != nil {
				t.Fatalf("payment = %+v", got)
			}
			if len(r.store.paid) != 0 {
				t.Fatalf("a reply that is not this payment was settled as paid: %v", r.store.paid)
			}
			// A replay can show a transfer made before the pin was changed on purpose: it pauses nothing (TM-8).
			if r.guard.mismatches != 0 {
				t.Fatalf("a replay paused payments (%d SourceMismatch calls)", r.guard.mismatches)
			}
		})
	}
}

// TM-8: once a transfer is seen to come from another wallet, the next payment of the same run is held, not sent from
// that wallet too.
func TestPayFromAnotherWalletHoldsTheNext(t *testing.T) {
	other := "0xFFFF000000000000000000000000000000000002"
	r := newRig(t, payment(0))
	r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
		return &coins.Transfer{Reference: req.Reference, FromAddress: other, ToAddress: req.ToAddress, Amount: "10.000000000"}, nil
	}
	first, err := r.svc.Pay(context.Background(), payment(0))
	if err != nil || first.FailureCode != CodeReferenceConflict || r.guard.mismatches != 1 {
		t.Fatalf("first: %+v, %v, %d mismatches; want a reference conflict that pauses payments", first, err, r.guard.mismatches)
	}
	second, err := r.svc.Pay(context.Background(), payment(0))
	if err != nil || second.FailureCode != CodeTreasuryMismatch || len(r.coins.transfers) != 1 {
		t.Fatalf("second: %+v, %v, %d transfers; want it held for the treasury, nothing sent", second, err, len(r.coins.transfers))
	}
}

// Pay sends nothing for a payment whose reference is not its claim's: an empty one would make transaction-service
// invent its own (a transfer that is no longer idempotent) and another claim's would find or pay that claim's
// transfer. The payment is FAILED rejected, which no job retries, before the treasury, the lookup and the transfer.
func TestPayRefusesAReferenceThatIsNotTheClaims(t *testing.T) {
	for name, ref := range map[string]string{
		"empty":                     "",
		"another claim's":           Reference("0192f3c4-0000-7000-8000-0000000000ff"),
		"the claim id alone":        testClaim,
		"a trailing space":          Reference(testClaim) + " ",
		"capitals":                  strings.ToUpper(Reference(testClaim)),
		"transaction-service's own": "0x" + strings.Repeat("ab", 32),
	} {
		for _, attempts := range []int{0, 3} {
			t.Run(fmt.Sprintf("%s, attempt %d", name, attempts+1), func(t *testing.T) {
				p := payment(attempts)
				p.Reference = ref
				r := newRig(t, p)
				got, err := r.svc.Pay(context.Background(), p)
				if err != nil {
					t.Fatalf("Pay: %v", err)
				}
				if got.Status != repository.PaymentFailed || got.FailureCode != CodeRejected || got.NextAttemptAt != nil {
					t.Fatalf("payment = %+v, want FAILED rejected with no next attempt (a person looks at it)", got)
				}
				if len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 || r.guard.allowed != 0 {
					t.Fatalf("transfers %v, lookups %v, guard asked %d times: nothing may be sent or asked for a bad reference", r.coins.transfers, r.coins.lookups, r.guard.allowed)
				}
				out := r.logs.String()
				if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "payout_bad_reference") || !strings.Contains(out, "claimNo=RW-0001") {
					t.Fatalf("want an error log naming the claim number:\n%s", out)
				}
				if ref != "" && strings.Contains(out, ref) {
					t.Fatalf("the log holds the reference %q:\n%s", ref, out)
				}
			})
		}
	}
	if Retryable(CodeRejected) {
		t.Fatal("rejected retries by itself")
	}
}

// A service that answers under another reference than the one sent (or under none) did not record this payment's
// transfer: it is never paid, and never retried by itself, however well the rest of the answer matches.
func TestPayServiceAnswersAnotherReference(t *testing.T) {
	for name, answered := range map[string]string{
		"none":            "",
		"another claim's": Reference("0192f3c4-0000-7000-8000-0000000000ff"),
		"capitals":        strings.ToUpper(Reference(testClaim)),
	} {
		t.Run("lookup, "+name, func(t *testing.T) {
			r := newRig(t, payment(1))
			r.coins.transaction = func(string) (*coins.Transaction, error) {
				return &coins.Transaction{Reference: answered, FromAddress: testPin, ToAddress: testWallet, Amount: "10.000000000"}, nil
			}
			got, err := r.svc.Pay(context.Background(), payment(1))
			if err != nil || got.Status != repository.PaymentFailed || got.FailureCode != CodeReferenceConflict || got.NextAttemptAt != nil {
				t.Fatalf("Pay = %+v, %v; want FAILED reference_conflict", got, err)
			}
			if len(r.coins.transfers) != 0 || len(r.store.paid) != 0 {
				t.Fatalf("transfers %v, paid %v", r.coins.transfers, r.store.paid)
			}
		})
		t.Run("transfer, "+name, func(t *testing.T) {
			r := newRig(t, payment(0))
			r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
				return &coins.Transfer{Reference: answered, FromAddress: testPin, ToAddress: req.ToAddress, Amount: "10.000000000"}, nil
			}
			got, err := r.svc.Pay(context.Background(), payment(0))
			if err != nil || got.Status != repository.PaymentFailed || got.FailureCode != CodeReferenceConflict || got.NextAttemptAt != nil {
				t.Fatalf("Pay = %+v, %v; want FAILED reference_conflict", got, err)
			}
			if len(r.store.paid) != 0 {
				t.Fatalf("an answer under another reference was settled as paid: %v", r.store.paid)
			}
		})
	}
}

func TestPayFailureCodes(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		code     string
		retrying bool
	}{
		{"400 insufficient funds", upstream(400, "Insufficient funds."), CodeInsufficientFunds, true},
		{"400 recipient not found", upstream(400, "Recipient wallet not found."), CodeWalletNotFound, false},
		{"400 other refusal", upstream(400, "Invalid amount."), CodeRejected, false},
		{"401", upstream(401, "expired"), CodeServiceUnavailable, true},
		{"403", upstream(403, "client is not registered"), CodeNotRegistered, true},
		{"404", upstream(404, "not found"), CodeRejected, false},
		{"408", upstream(408, "timeout"), CodeServiceUnavailable, true},
		{"409", upstream(409, "reference used"), CodeReferenceConflict, false},
		{"422", upstream(422, "unprocessable"), CodeRejected, false},
		{"425", upstream(425, "too early"), CodeServiceUnavailable, true},
		{"429", upstream(429, "slow down"), CodeServiceUnavailable, true},
		{"500", upstream(500, "boom"), CodeServiceUnavailable, true},
		{"502", upstream(502, "bad gateway"), CodeServiceUnavailable, true},
		{"timeout", errTimeout, CodeServiceUnavailable, true},
		{"connection refused", errors.New("coins: POST /wallets/master/transfer: dial tcp: connection refused"), CodeServiceUnavailable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, payment(0))
			r.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) { return nil, tc.err }
			got, err := r.svc.Pay(context.Background(), payment(0))
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if got.Status != repository.PaymentFailed || got.FailureCode != tc.code {
				t.Fatalf("payment = %+v, want FAILED %s", got, tc.code)
			}
			var want *time.Time
			if tc.retrying {
				want = at(time.Minute)
			}
			if !sameTime(got.NextAttemptAt, want) {
				t.Fatalf("next attempt = %v, want %v", got.NextAttemptAt, want)
			}
			if len(r.store.paid) != 0 || FailureCode(tc.err) != tc.code || Retryable(tc.code) != tc.retrying {
				t.Fatalf("paid %v, FailureCode %q, Retryable %v", r.store.paid, FailureCode(tc.err), Retryable(tc.code))
			}
		})
	}
}

func TestFailureCodeReadsTheMessageOfA400Only(t *testing.T) {
	body := func(s string) error { return apierror.New(http.StatusBadRequest, []byte(s)) }
	cases := map[string]struct {
		err  error
		want string
	}{
		"mixed case, in a sentence": {body(`{"message":"The wallet has INSUFFICIENT FUNDS for 10"}`), CodeInsufficientFunds},
		"not JSON":                  {body(`insufficient funds`), CodeRejected},
		"no message":                {body(`{"error":"insufficient funds"}`), CodeRejected},
		"empty body":                {body(``), CodeRejected},
		"the phrase on a 500":       {apierror.New(500, []byte(`{"message":"insufficient funds"}`)), CodeServiceUnavailable},
		"the phrase on a 422":       {apierror.New(422, []byte(`{"message":"insufficient funds"}`)), CodeRejected},
		"wrapped twice":             {fmt.Errorf("payout: %w", fmt.Errorf("coins: %w", body(`{"message":"Recipient wallet not found."}`))), CodeWalletNotFound},
		"no error":                  {nil, CodeServiceUnavailable},
		"a redirect refused as 3xx": {apierror.New(302, nil), CodeServiceUnavailable},
		"a cancelled context":       {context.Canceled, CodeServiceUnavailable},
	}
	for name, tc := range cases {
		if got := FailureCode(tc.err); got != tc.want {
			t.Errorf("%s: FailureCode = %q, want %q", name, got, tc.want)
		}
	}
}

func TestRetryable(t *testing.T) {
	for _, code := range []string{CodeWalletNotFound, CodeReferenceConflict, CodeRejected} {
		if Retryable(code) {
			t.Errorf("%s retries by itself", code)
		}
	}
	for _, code := range []string{CodeInsufficientFunds, CodeTreasuryMismatch, CodeTreasuryUnavailable, CodeNotRegistered, CodeServiceUnavailable} {
		if !Retryable(code) {
			t.Errorf("%s does not retry", code)
		}
	}
}

func TestNextAttempt(t *testing.T) {
	steps := map[int]time.Duration{
		1: time.Minute, 2: 5 * time.Minute, 3: 15 * time.Minute, 4: time.Hour, 5: 3 * time.Hour, 6: 6 * time.Hour,
		7: 12 * time.Hour, 8: 12 * time.Hour, 30: 12 * time.Hour,
		0: time.Minute, // no attempt has ended: the first step
	}
	for attempts, d := range steps {
		got := NextAttempt(attempts, CodeServiceUnavailable, testNow)
		if got == nil || !got.Equal(testNow.Add(d)) {
			t.Errorf("NextAttempt(%d) = %v, want %v", attempts, got, testNow.Add(d))
		}
	}
	for _, code := range []string{CodeWalletNotFound, CodeReferenceConflict, CodeRejected} {
		if got := NextAttempt(1, code, testNow); got != nil {
			t.Errorf("NextAttempt(1, %s) = %v, want nil", code, got)
		}
	}
}

// The wait grows with the attempts the payment has had: the sixth failure waits six hours.
func TestPayBackoffFollowsTheAttempts(t *testing.T) {
	r := newRig(t, payment(5))
	r.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) { return nil, upstream(500, "boom") }
	got, err := r.svc.Pay(context.Background(), payment(5))
	if err != nil || got.Attempts != 6 || !sameTime(got.NextAttemptAt, at(6*time.Hour)) {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
}

// Once the coins moved, the caller going away must not stop the row from being settled.
func TestPaySettlesAfterTheCallerIsCancelled(t *testing.T) {
	r := newRig(t, payment(0))
	ctx, cancel := context.WithCancel(context.Background())
	move := r.coins.transfer
	r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) {
		cancel() // the request is cut after the coins moved
		return move(req)
	}
	got, err := r.svc.Pay(ctx, payment(0))
	if err != nil || got.Status != repository.PaymentPaid {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if len(r.store.markCtxErr) != 1 || r.store.markCtxErr[0] != nil {
		t.Fatalf("the mark ran on a cancelled context: %v", r.store.markCtxErr)
	}
}

func TestPayStoreErrorIsReturned(t *testing.T) {
	boom := errors.New("database is down")
	for name, setup := range map[string]func(*rig){
		"paid": func(*rig) {},
		"failed": func(r *rig) {
			r.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) { return nil, errTimeout }
		},
		"held": func(r *rig) { r.guard.allow, r.guard.state = false, TreasuryMismatch },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, payment(0))
			setup(r)
			r.store.markErr[testClaim] = boom
			got, err := r.svc.Pay(context.Background(), payment(0))
			if !errors.Is(err, boom) || got != nil {
				t.Fatalf("Pay = %+v, %v: the row is still leased, so the caller must hear of it", got, err)
			}
		})
	}
}

// A log line names the claim and the outcome; never an address, a balance or an upstream body.
func TestPayLogsNoAddressOrBody(t *testing.T) {
	const body = `{"message":"Insufficient funds. Balance of 0xBODYADDR0000000000000000000000000000CC is 3"}`
	paid := newRig(t, payment(0))
	if _, err := paid.svc.Pay(context.Background(), payment(0)); err != nil {
		t.Fatal(err)
	}
	failing := payment(1)
	failing.ClaimNo = "RW-0002"
	failing.ClaimID = "0192f3c4-0000-7000-8000-000000000002"
	failing.Reference = Reference(failing.ClaimID)
	refused := newRig(t, failing)
	refused.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) {
		return nil, fmt.Errorf("coins: POST: %w", apierror.New(http.StatusBadRequest, []byte(body)))
	}
	if _, err := refused.svc.Pay(context.Background(), failing); err != nil {
		t.Fatal(err)
	}

	out := paid.logs.String() + refused.logs.String() // each rig's logger was the default while its payment was paid
	for _, want := range []string{"payout_result", "claimNo=RW-0001", "result=paid", "attempts=1",
		"claimNo=RW-0002", "result=failed", "failureCode=insufficient_funds", "attempts=2", "upstream returned 400"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{testPin, testWallet, strings.ToLower(testPin), strings.ToLower(testWallet), "0xBODYADDR", "Balance of", "0x"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds %q:\n%s", secret, out)
		}
	}
}

// The log line of a hold names the claim and the treasury code, and shows the attempts as they were: the hold is
// no attempt. It is a warning, as a failed attempt is. No address, as for every outcome.
func TestPayHoldLogShowsTheAttemptsAsTheyWere(t *testing.T) {
	r := newRig(t, payment(4))
	r.guard.allow, r.guard.state = false, TreasuryMismatch
	if _, err := r.svc.Pay(context.Background(), payment(4)); err != nil {
		t.Fatal(err)
	}
	out := r.logs.String()
	for _, want := range []string{"level=WARN", "msg=payout_result", "claimNo=RW-0001", "result=held", "failureCode=treasury_mismatch", "attempts=4"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{testPin, testWallet, strings.ToLower(testPin), strings.ToLower(testWallet), "0x"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds %q:\n%s", secret, out)
		}
	}
}

func TestRunDue(t *testing.T) {
	second := payment(0)
	second.ClaimID, second.ClaimNo = "0192f3c4-0000-7000-8000-000000000002", "RW-0002"
	second.Reference = Reference(second.ClaimID)
	third := payment(2)
	third.ClaimID, third.ClaimNo = "0192f3c4-0000-7000-8000-000000000003", "RW-0003"
	third.Reference = Reference(third.ClaimID)
	rows := []repository.Payment{payment(0), second, third}

	t.Run("pays what is due, leasing one payment at a time", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		n, err := r.svc.RunDue(context.Background(), 20)
		if err != nil || n != 3 {
			t.Fatalf("RunDue = %d, %v", n, err)
		}
		// Each payment is taken with its own claim, for the whole lease, after the one before it was settled: a row
		// is never paid after its lease ended, however long the rows before it took.
		want := []string{"due", "paid:" + testClaim, "due", "paid:" + second.ClaimID, "due", "paid:" + third.ClaimID, "due"}
		if !slices.Equal(r.store.events, want) {
			t.Fatalf("events = %v, want %v", r.store.events, want)
		}
		for i, c := range r.store.dueCalls {
			if !c.now.Equal(testNow) || c.limit != 1 || c.lease != Lease {
				t.Fatalf("DuePayments call %d = %+v, want (%v, 1, %v)", i+1, c, testNow, Lease)
			}
		}
		if len(r.store.paid) != 3 || len(r.coins.transfers) != 3 {
			t.Fatalf("paid %v, transfers %v", r.store.paid, r.coins.transfers)
		}
		if len(r.coins.lookups) != 1 || r.coins.lookups[0] != third.Reference {
			t.Fatalf("lookups = %v: only the payment that had an attempt is looked up", r.coins.lookups)
		}
	})

	t.Run("pays at most the limit", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		n, err := r.svc.RunDue(context.Background(), 2)
		if err != nil || n != 2 || len(r.store.paid) != 2 || len(r.store.dueCalls) != 2 || len(r.store.due) != 1 {
			t.Fatalf("RunDue = %d, %v; paid %v, DuePayments called %d times, %d left due; want 2 paid and the third left", n, err, r.store.paid, len(r.store.dueCalls), len(r.store.due))
		}
	})

	t.Run("nothing due", func(t *testing.T) {
		r := newRig(t)
		if n, err := r.svc.RunDue(context.Background(), 20); err != nil || n != 0 || len(r.store.dueCalls) != 1 {
			t.Fatalf("RunDue = %d, %v after %d DuePayments calls; want 0 after one", n, err, len(r.store.dueCalls))
		}
	})

	t.Run("a limit of 0 asks for nothing", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		if n, err := r.svc.RunDue(context.Background(), 0); err != nil || n != 0 || r.store.dueCalled {
			t.Fatalf("RunDue = %d, %v, called %v", n, err, r.store.dueCalled)
		}
	})

	t.Run("one row that cannot be settled does not stop the rest", func(t *testing.T) {
		boom := errors.New("database is down")
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		r.store.markErr[second.ClaimID] = boom
		n, err := r.svc.RunDue(context.Background(), 20)
		if n != 2 || !errors.Is(err, boom) {
			t.Fatalf("RunDue = %d, %v, want 2 and the store error", n, err)
		}
		if len(r.store.paid) != 2 {
			t.Fatalf("paid %v: the rows after the failing one were dropped", r.store.paid)
		}
		if !strings.Contains(err.Error(), "1 of 3 payments not recorded") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("a held payment is a settled one, and no attempt", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		r.guard.allow, r.guard.state = false, TreasuryError
		if n, err := r.svc.RunDue(context.Background(), 20); err != nil || n != 3 || len(r.store.held) != 3 || len(r.store.failed) != 0 {
			t.Fatalf("RunDue = %d, %v, held %v, failed %v", n, err, r.store.held, r.store.failed)
		}
		for _, h := range r.store.held {
			if h.code != CodeTreasuryUnavailable || !h.next.Equal(testNow.Add(HoldRetryAfter)) {
				t.Errorf("hold = %+v, want %s due in %v", h, CodeTreasuryUnavailable, HoldRetryAfter)
			}
		}
	})
	t.Run("a failed payment is a settled one", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		r.coins.transfer = func(coins.TransferRequest) (*coins.Transfer, error) { return nil, upstream(500, "boom") }
		if n, err := r.svc.RunDue(context.Background(), 20); err != nil || n != 3 || len(r.store.failed) != 3 {
			t.Fatalf("RunDue = %d, %v, failed %v", n, err, r.store.failed)
		}
	})

	t.Run("the list cannot be read", func(t *testing.T) {
		boom := errors.New("database is down")
		r := newRig(t)
		r.store.dueErr = boom
		if n, err := r.svc.RunDue(context.Background(), 20); n != 0 || !errors.Is(err, boom) {
			t.Fatalf("RunDue = %d, %v", n, err)
		}
	})

	t.Run("a claim that fails after payments were settled keeps their count and any earlier error", func(t *testing.T) {
		boom, down := errors.New("database is down"), errors.New("claim failed")
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		r.store.markErr[testClaim] = boom
		r.store.dueErr, r.store.dueErrAt = down, 3 // the third claim fails: the first row was not recorded, the second was paid
		n, err := r.svc.RunDue(context.Background(), 20)
		if n != 1 || !errors.Is(err, down) || !errors.Is(err, boom) {
			t.Fatalf("RunDue = %d, %v; want 1 settled and both errors", n, err)
		}
	})

	t.Run("a cancelled run starts no more payments", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		ctx, cancel := context.WithCancel(context.Background())
		move := r.coins.transfer
		r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) { cancel(); return move(req) }
		n, err := r.svc.RunDue(ctx, 20)
		if n != 1 || !errors.Is(err, context.Canceled) || len(r.coins.transfers) != 1 || len(r.store.dueCalls) != 1 {
			t.Fatalf("RunDue = %d, %v, transfers %v, DuePayments called %d times", n, err, r.coins.transfers, len(r.store.dueCalls))
		}
	})

	t.Run("a cancelled run still reports a payment it could not record", func(t *testing.T) {
		boom := errors.New("database is down")
		r := newRig(t, rows...)
		r.store.due = append([]repository.Payment(nil), rows...)
		r.store.markErr[testClaim] = boom
		ctx, cancel := context.WithCancel(context.Background())
		move := r.coins.transfer
		r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) { cancel(); return move(req) }
		n, err := r.svc.RunDue(ctx, 20)
		if n != 0 || !errors.Is(err, context.Canceled) || !errors.Is(err, boom) {
			t.Fatalf("RunDue = %d, %v; want the cancellation and the store error", n, err)
		}
	})
}
