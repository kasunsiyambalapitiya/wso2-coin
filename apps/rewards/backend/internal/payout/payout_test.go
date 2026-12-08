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

type markedPaid struct{ claimID, from string }
type markedFailed struct {
	claimID, code string
	next          *time.Time
}

// fakeStore keeps the payment rows a test adds and settles them the way repository.Store does: one more attempt
// for every mark.
type fakeStore struct {
	rows       map[string]*repository.Payment
	paid       []markedPaid
	failed     []markedFailed
	markCtxErr []error          // ctx.Err() as each mark was called
	markErr    map[string]error // a mark of this claim fails

	due       []repository.Payment
	dueErr    error
	dueNow    time.Time
	dueLimit  int
	dueLease  time.Duration
	dueCalled bool

	leased     *repository.Payment
	leaseErr   error
	leaseNo    string
	leaseLease time.Duration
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
	s.failed = append(s.failed, markedFailed{claimID, code, next})
	p := s.rows[claimID]
	p.Status, p.FailureCode, p.NextAttemptAt = repository.PaymentFailed, code, next
	p.Attempts++
	out := *p
	return &out, nil
}

func (s *fakeStore) DuePayments(_ context.Context, now time.Time, limit int, lease time.Duration) ([]repository.Payment, error) {
	s.dueCalled, s.dueNow, s.dueLimit, s.dueLease = true, now, limit, lease
	return s.due, s.dueErr
}

func (s *fakeStore) LeasePaymentByClaimNo(_ context.Context, claimNo string, lease time.Duration) (*repository.Payment, error) {
	s.leaseNo, s.leaseLease = claimNo, lease
	return s.leased, s.leaseErr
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
	allow   bool
	state   TreasuryState
	allowed int
}

func (g *fakeGuard) Allow(context.Context) bool { g.allowed++; return g.allow }
func (g *fakeGuard) State() TreasuryState       { return g.state }
func (g *fakeGuard) IsPin(addr string) bool     { return strings.EqualFold(addr, testPin) }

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

func TestPayTreasuryGuardNoCall(t *testing.T) {
	cases := map[string]struct {
		state TreasuryState
		code  string
	}{
		"mismatch": {TreasuryMismatch, CodeTreasuryMismatch},
		"error":    {TreasuryError, CodeTreasuryUnavailable},
		"unknown":  {TreasuryUnknown, CodeTreasuryUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, payment(0))
			r.guard.allow, r.guard.state = false, tc.state
			got, err := r.svc.Pay(context.Background(), payment(0))
			if err != nil {
				t.Fatalf("Pay: %v", err)
			}
			if got.Status != repository.PaymentFailed || got.FailureCode != tc.code || !sameTime(got.NextAttemptAt, at(time.Minute)) {
				t.Fatalf("payment = %+v, want %s due in a minute", got, tc.code)
			}
			if len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 {
				t.Fatalf("transfers %v, lookups %v: nothing may be sent while the treasury is not confirmed", r.coins.transfers, r.coins.lookups)
			}
		})
	}
}

// The attempt after a mismatch also waits for the guard before it looks anything up.
func TestPayTreasuryMismatchNoCall(t *testing.T) {
	r := newRig(t, payment(2))
	r.guard.allow, r.guard.state = false, TreasuryMismatch
	got, err := r.svc.Pay(context.Background(), payment(2))
	if err != nil || got.FailureCode != CodeTreasuryMismatch || !sameTime(got.NextAttemptAt, at(15*time.Minute)) {
		t.Fatalf("Pay = %+v, %v", got, err)
	}
	if len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 {
		t.Fatalf("a mismatched treasury was called: %v %v", r.coins.transfers, r.coins.lookups)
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

func TestRunDue(t *testing.T) {
	second := payment(0)
	second.ClaimID, second.ClaimNo = "0192f3c4-0000-7000-8000-000000000002", "RW-0002"
	second.Reference = Reference(second.ClaimID)
	third := payment(2)
	third.ClaimID, third.ClaimNo = "0192f3c4-0000-7000-8000-000000000003", "RW-0003"
	third.Reference = Reference(third.ClaimID)
	rows := []repository.Payment{payment(0), second, third}

	t.Run("pays what is due", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = rows
		n, err := r.svc.RunDue(context.Background(), 20)
		if err != nil || n != 3 {
			t.Fatalf("RunDue = %d, %v", n, err)
		}
		if !r.store.dueNow.Equal(testNow) || r.store.dueLimit != 20 || r.store.dueLease != Lease {
			t.Fatalf("DuePayments(%v, %d, %v)", r.store.dueNow, r.store.dueLimit, r.store.dueLease)
		}
		if len(r.store.paid) != 3 || len(r.coins.transfers) != 3 {
			t.Fatalf("paid %v, transfers %v", r.store.paid, r.coins.transfers)
		}
		if len(r.coins.lookups) != 1 || r.coins.lookups[0] != third.Reference {
			t.Fatalf("lookups = %v: only the payment that had an attempt is looked up", r.coins.lookups)
		}
	})

	t.Run("nothing due", func(t *testing.T) {
		r := newRig(t)
		if n, err := r.svc.RunDue(context.Background(), 20); err != nil || n != 0 || !r.store.dueCalled {
			t.Fatalf("RunDue = %d, %v", n, err)
		}
	})

	t.Run("one row that cannot be settled does not stop the rest", func(t *testing.T) {
		boom := errors.New("database is down")
		r := newRig(t, rows...)
		r.store.due = rows
		r.store.markErr[second.ClaimID] = boom
		n, err := r.svc.RunDue(context.Background(), 20)
		if n != 2 || !errors.Is(err, boom) {
			t.Fatalf("RunDue = %d, %v, want 2 and the store error", n, err)
		}
		if len(r.store.paid) != 2 {
			t.Fatalf("paid %v: the rows after the failing one were dropped", r.store.paid)
		}
	})

	t.Run("a failed payment is a settled one", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = rows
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

	t.Run("a cancelled run starts no more payments", func(t *testing.T) {
		r := newRig(t, rows...)
		r.store.due = rows
		ctx, cancel := context.WithCancel(context.Background())
		move := r.coins.transfer
		r.coins.transfer = func(req coins.TransferRequest) (*coins.Transfer, error) { cancel(); return move(req) }
		n, err := r.svc.RunDue(ctx, 20)
		if n != 1 || !errors.Is(err, context.Canceled) || len(r.coins.transfers) != 1 {
			t.Fatalf("RunDue = %d, %v, transfers %v", n, err, r.coins.transfers)
		}
	})
}

func TestRetry(t *testing.T) {
	t.Run("leases the row and pays it", func(t *testing.T) {
		failed := payment(1)
		failed.Status, failed.FailureCode = repository.PaymentFailed, CodeServiceUnavailable
		r := newRig(t, failed)
		r.store.leased = &failed
		got, err := r.svc.Retry(context.Background(), "RW-0001")
		if err != nil || got.Status != repository.PaymentPaid {
			t.Fatalf("Retry = %+v, %v", got, err)
		}
		if r.store.leaseNo != "RW-0001" || r.store.leaseLease != Lease {
			t.Fatalf("lease(%q, %v)", r.store.leaseNo, r.store.leaseLease)
		}
		if len(r.coins.lookups) != 1 || len(r.coins.transfers) != 1 {
			t.Fatalf("lookups %v, transfers %v: a retry looks the reference up first", r.coins.lookups, r.coins.transfers)
		}
	})

	for name, leaseErr := range map[string]error{"unknown claim": repository.ErrNotFound, "already paid": repository.ErrAlreadyPaid,
		"being sent": repository.ErrPaymentInProgress} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.store.leaseErr = leaseErr
			got, err := r.svc.Retry(context.Background(), "RW-0009")
			if !errors.Is(err, leaseErr) || got != nil {
				t.Fatalf("Retry = %+v, %v", got, err)
			}
			if len(r.coins.transfers) != 0 || len(r.coins.lookups) != 0 || r.guard.allowed != 0 {
				t.Fatal("a refused retry reached the treasury")
			}
		})
	}
}
