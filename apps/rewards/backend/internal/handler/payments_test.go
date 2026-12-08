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

package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

var poUser = &reqctx.User{Email: "po@example.com", UserID: "u-po", FirstName: "People", LastName: "Ops"}

// fakePayments is the payments store: one answer for ListPayments and one for QueuePayment, and what each was asked.
type fakePayments struct {
	items  []repository.Payment
	total  int
	counts map[string]int
	err    error

	asked []paymentsAsk

	queued   *repository.Payment
	queueErr error

	queuedNos []string
	queueCtx  context.Context
}

type paymentsAsk struct {
	status        string
	limit, offset int
}

func (f *fakePayments) ListPayments(_ context.Context, status string, limit, offset int) ([]repository.Payment, int, map[string]int, error) {
	f.asked = append(f.asked, paymentsAsk{status, limit, offset})
	return f.items, f.total, f.counts, f.err
}

func (f *fakePayments) QueuePayment(ctx context.Context, claimNo string) (*repository.Payment, error) {
	f.queuedNos = append(f.queuedNos, claimNo)
	f.queueCtx = ctx
	return f.queued, f.queueErr
}

// fakeTreasuryReader is the master wallet: one answer.
type fakeTreasuryReader struct {
	balance *coins.MasterBalance
	err     error
	calls   int
}

func (f *fakeTreasuryReader) MasterBalance(context.Context) (*coins.MasterBalance, error) {
	f.calls++
	return f.balance, f.err
}

// fakePin is the treasury guard: its state is set by the test, and it counts its calls in order.
type fakePin struct {
	pin       string
	state     payout.TreasuryState
	refreshTo payout.TreasuryState // the state a Refresh settles on
	log       []string
}

func (f *fakePin) Allow(context.Context) bool {
	f.log = append(f.log, "Allow")
	return f.state == payout.TreasuryOK
}
func (f *fakePin) State() payout.TreasuryState { f.log = append(f.log, "State"); return f.state }

// Refresh is the guard's forced check; it settles on refreshTo.
func (f *fakePin) Refresh(context.Context) payout.TreasuryState {
	f.log = append(f.log, "Refresh")
	f.state = f.refreshTo
	return f.state
}
func (f *fakePin) Pin() string            { return f.pin }
func (f *fakePin) IsPin(addr string) bool { return strings.EqualFold(strings.TrimSpace(addr), f.pin) }

const treasuryPin = "0xAbC0000000000000000000000000000000000001"

type paymentsRig struct {
	h        *PaymentsHandler
	payments *fakePayments
	reader   *fakeTreasuryReader
	pin      *fakePin
}

func newPaymentsRig(lowBalance int) *paymentsRig {
	r := &paymentsRig{
		payments: &fakePayments{},
		reader:   &fakeTreasuryReader{balance: &coins.MasterBalance{WalletAddress: treasuryPin, Balance: "5000.000000000"}},
		pin:      &fakePin{pin: treasuryPin, state: payout.TreasuryOK},
	}
	r.h = NewPaymentsHandler(r.payments, r.reader, r.pin, lowBalance)
	return r
}

func (r *paymentsRig) get(path string) *httptest.ResponseRecorder {
	route, _, _ := strings.Cut(path, "?")
	return do(testRouter(poUser, http.MethodGet, route, r.route(route)), http.MethodGet, path, "")
}

func (r *paymentsRig) route(path string) gin.HandlerFunc {
	if path == "/admin/treasury" {
		return r.h.Treasury
	}
	return r.h.List
}

func (r *paymentsRig) retry(claimNo string) *httptest.ResponseRecorder {
	return do(testRouter(poUser, http.MethodPost, "/admin/payments/:claimNo/retry", r.h.Retry), http.MethodPost, "/admin/payments/"+claimNo+"/retry", "")
}

var (
	failedSince = time.Date(2027, 3, 4, 21, 30, 0, 0, time.UTC)
	nextAttempt = time.Date(2027, 3, 5, 9, 30, 0, 0, time.UTC)
	approvedAt  = time.Date(2027, 3, 4, 9, 30, 0, 0, time.UTC)
	paidAt      = time.Date(2027, 3, 4, 9, 30, 2, 0, time.UTC)
)

func failedPayment() repository.Payment {
	return repository.Payment{
		ClaimID: "0192f3c4-0000-7000-8000-000000000001", ClaimNo: "RW-0012", Reference: "rewards:claim:0192f3c4-0000-7000-8000-000000000001",
		ToAddress: "0xAbC1", FromAddress: treasuryPin, Amount: 150, Status: repository.PaymentFailed, FailureCode: "insufficient_funds",
		Attempts: 2, NextAttemptAt: &nextAttempt, FailedSince: &failedSince, CreatedAt: approvedAt,
		UserEmail: "sam@example.com", UserName: "Sam Fernando", ActivityName: "External certification", ApprovedByName: "Nimal Perera", ApprovedAt: approvedAt,
	}
}

func paidPayment() repository.Payment {
	return repository.Payment{
		ClaimID: "0192f3c4-0000-7000-8000-000000000002", ClaimNo: "RW-0013", Reference: "rewards:claim:0192f3c4-0000-7000-8000-000000000002",
		ToAddress: "0xAbC2", FromAddress: treasuryPin, Amount: 10, Status: repository.PaymentPaid, Attempts: 1, PaidAt: &paidAt, CreatedAt: approvedAt,
		UserEmail: "tom@example.com", ActivityName: "Fire Marshal", ApprovedAt: approvedAt,
	}
}

// The list is the payments as People Operations needs them: each with its claimant, the wallet it is for, why it
// failed and when it is tried again. Nulls are present as null; the treasury wallet that paid is not in it.
func TestPaymentsList(t *testing.T) {
	r := newPaymentsRig(0)
	r.payments.items = []repository.Payment{failedPayment(), paidPayment()}
	r.payments.total = 7
	r.payments.counts = map[string]int{"PENDING": 1, "FAILED": 2, "PAID": 4}

	rec := r.get("/admin/payments")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	body := decode[map[string]any](t, rec)
	if body["total"] != float64(7) {
		t.Errorf("total = %v, want the store's 7 (the size of the list before paging)", body["total"])
	}
	if got := fmt.Sprint(body["counts"]); got != "map[FAILED:2 PAID:4 PENDING:1]" {
		t.Errorf("counts = %s", got)
	}
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	failed := items[0].(map[string]any)
	want := map[string]any{
		"claimNo": "RW-0012", "activityName": "External certification", "coins": float64(150), "walletAddress": "0xAbC1",
		"reference": "rewards:claim:0192f3c4-0000-7000-8000-000000000001", "status": "FAILED", "failureCode": "insufficient_funds",
		"attempts": float64(2), "nextAttemptAt": "2027-03-05T09:30:00Z", "failedSince": "2027-03-04T21:30:00Z", "paidAt": nil,
		"approvedAt": "2027-03-04T09:30:00Z", "approvedByName": "Nimal Perera",
		"employee": map[string]any{"name": "Sam Fernando", "email": "sam@example.com"},
	}
	if fmt.Sprint(failed) != fmt.Sprint(want) {
		t.Errorf("failed payment =\n%v\nwant\n%v", failed, want)
	}
	// A paid one: no failure, no next attempt, the time it was paid; no name for the claimant or the approver is null.
	paid := items[1].(map[string]any)
	wantPaid := map[string]any{
		"claimNo": "RW-0013", "activityName": "Fire Marshal", "coins": float64(10), "walletAddress": "0xAbC2",
		"reference": "rewards:claim:0192f3c4-0000-7000-8000-000000000002", "status": "PAID", "failureCode": nil,
		"attempts": float64(1), "nextAttemptAt": nil, "failedSince": nil, "paidAt": "2027-03-04T09:30:02Z",
		"approvedAt": "2027-03-04T09:30:00Z", "approvedByName": nil,
		"employee": map[string]any{"name": nil, "email": "tom@example.com"},
	}
	if fmt.Sprint(paid) != fmt.Sprint(wantPaid) {
		t.Errorf("paid payment =\n%v\nwant\n%v", paid, wantPaid)
	}
	for _, key := range []string{"fromAddress", "failedAt", "userEmail"} {
		if _, ok := failed[key]; ok {
			t.Errorf("the item has %q", key)
		}
	}
	if strings.Contains(rec.Body.String(), treasuryPin) {
		t.Errorf("the treasury wallet is in the list: %s", rec.Body)
	}
}

// No status is the open payments; a status is passed as given; the page defaults to 50 from 0. An empty list is [],
// never null.
func TestPaymentsListAsksTheStore(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  paymentsAsk
	}{
		{"", paymentsAsk{"", 50, 0}},
		{"?status=", paymentsAsk{"", 50, 0}},
		{"?status=PENDING", paymentsAsk{"PENDING", 50, 0}},
		{"?status=FAILED&limit=10&offset=20", paymentsAsk{"FAILED", 10, 20}},
		{"?status=PAID&limit=100", paymentsAsk{"PAID", 100, 0}},
	} {
		r := newPaymentsRig(0)
		r.payments.counts = map[string]int{"PENDING": 0, "FAILED": 0, "PAID": 0}
		rec := r.get("/admin/payments" + tc.query)
		if rec.Code != http.StatusOK || len(r.payments.asked) != 1 || r.payments.asked[0] != tc.want {
			t.Errorf("%q: %d, asked %v, want %v", tc.query, rec.Code, r.payments.asked, tc.want)
		}
		if got := decode[map[string]any](t, rec); fmt.Sprint(got["items"]) != "[]" || got["total"] != float64(0) {
			t.Errorf("%q: items %v total %v, want [] and 0", tc.query, got["items"], got["total"])
		}
	}
}

func TestPaymentsListRefusals(t *testing.T) {
	for _, q := range []string{
		"?status=DONE", "?status=pending", "?status=PENDING,FAILED", "?status=%20", "?limit=0", "?limit=101", "?limit=x",
		"?offset=-1", "?offset=x", "?status=PAID&limit=0",
	} {
		r := newPaymentsRig(0)
		rec := r.get("/admin/payments" + q)
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.ErrorCode != "" || got.Message == "" || len(r.payments.asked) != 0 {
			t.Errorf("%q: %d %s, asked %v; want 400 with no code before the store is asked", q, rec.Code, rec.Body, r.payments.asked)
		}
	}
	// A bad status names the field.
	if got := decode[errorBody](t, newPaymentsRig(0).get("/admin/payments?status=DONE")); got.Message != errMsgBadPaymentStatus {
		t.Errorf("message = %q, want %q", got.Message, errMsgBadPaymentStatus)
	}
}

func TestPaymentsListStoreFailure(t *testing.T) {
	logs := captureLogs(t)
	r := newPaymentsRig(0)
	r.payments.err = fmt.Errorf("select: %w", &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'sam@example.com' for key 'rw_payments.x'"})
	rec := r.get("/admin/payments")
	if got := decode[errorBody](t, rec); rec.Code != 500 || got.Message != ErrMsgInternal || got.ErrorCode != "" {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	if out := logs.String(); strings.Contains(out, "sam@example.com") || !strings.Contains(out, "mysql error 1062") {
		t.Errorf("the log should hold the error number and no address: %s", out)
	}
}

// A retry answers 200 with the payment as it now stands, queued for the retry job: its status and failure code are
// what they were (FAILED stays FAILED, with its code) and the next attempt is about now. Nothing is paid in the request.
// The claim number in the path is what the store is asked to queue, on the request's own context (the caller is in
// it), and a repeat is the same 200.
func TestPaymentRetry(t *testing.T) {
	logs := captureLogs(t)
	r := newPaymentsRig(0)
	queued := failedPayment()
	queued.Attempts, queued.FailureCode = 3, "service_unavailable"
	now := time.Date(2027, 3, 5, 9, 45, 0, 0, time.UTC)
	queued.NextAttemptAt = &now
	r.payments.queued = &queued

	for range 2 { // a repeat before the job runs answers the same way
		rec := r.retry("RW-0012")
		if rec.Code != http.StatusOK {
			t.Fatalf("retry = %d %s", rec.Code, rec.Body)
		}
		got := decode[map[string]any](t, rec)
		if got["claimNo"] != "RW-0012" || got["status"] != "FAILED" || got["failureCode"] != "service_unavailable" || got["attempts"] != float64(3) ||
			got["nextAttemptAt"] != "2027-03-05T09:45:00Z" || got["paidAt"] != nil {
			t.Errorf("retry body = %v", got)
		}
	}
	if len(r.payments.queuedNos) != 2 || r.payments.queuedNos[0] != "RW-0012" || r.payments.queuedNos[1] != "RW-0012" {
		t.Errorf("queued %v, want RW-0012 twice", r.payments.queuedNos)
	}
	if reqctx.UserFrom(r.payments.queueCtx) != poUser {
		t.Errorf("the queue's context lost the caller")
	}

	// A payment that is PENDING (an approved claim the job has not reached yet) is queued the same way.
	pending := failedPayment()
	pending.ClaimNo, pending.Status, pending.FailureCode, pending.Attempts, pending.FailedSince = "RW-0013", repository.PaymentPending, "", 0, nil
	r.payments.queued = &pending
	rec := r.retry("RW-0013")
	if got := decode[map[string]any](t, rec); rec.Code != 200 || got["status"] != "PENDING" || got["failureCode"] != nil || got["attempts"] != float64(0) {
		t.Errorf("pending retry = %d %v", rec.Code, got)
	}

	// One line per retry, by claim number and status; no wallet, name or address.
	out := logs.String()
	if strings.Count(out, "msg=payment_retry_queued") != 3 || !strings.Contains(out, "claimNo=RW-0012") || !strings.Contains(out, "status=FAILED") ||
		!strings.Contains(out, "claimNo=RW-0013") || !strings.Contains(out, "status=PENDING") {
		t.Errorf("log = %s, want a payment_retry_queued line per retry with the claim number and status", out)
	}
	for _, private := range []string{"0xAbC", "example.com", "wso2.com", "Sam", "Fernando"} {
		if strings.Contains(out, private) {
			t.Errorf("the log carries %q: %s", private, out)
		}
	}
}

func TestPaymentRetryMapping(t *testing.T) {
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'sam@example.com' for key 'rw_payments.x'"}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"not found":             {repository.ErrNotFound, 404, "", ErrMsgNotFound},
		"not found, wrapped":    {fmt.Errorf("queue: %w", repository.ErrNotFound), 404, "", ErrMsgNotFound},
		"already paid":          {repository.ErrAlreadyPaid, 409, "already_paid", "This payment was already paid."},
		"already paid, wrapped": {fmt.Errorf("queue: %w", repository.ErrAlreadyPaid), 409, "already_paid", "This payment was already paid."},
		"in progress":           {repository.ErrPaymentInProgress, 409, "payment_in_progress", "This payment is being sent. Try again in a minute."},
		"in progress, wrapped":  {fmt.Errorf("queue: %w", repository.ErrPaymentInProgress), 409, "payment_in_progress", "This payment is being sent. Try again in a minute."},
		"database":              {fmt.Errorf("queue: %w", dup), 500, "", ErrMsgInternal},
	} {
		r := newPaymentsRig(0)
		r.payments.queueErr = tc.err
		rec := r.retry("RW-0012")
		if got := decode[errorBody](t, rec); rec.Code != tc.status || got.ErrorCode != tc.code || got.Message != tc.msg {
			t.Errorf("%s: %d %s, want %d %q %q", name, rec.Code, rec.Body, tc.status, tc.code, tc.msg)
		}
	}
	if out := logs.String(); strings.Contains(out, "sam@example.com") || !strings.Contains(out, "mysql error 1062") || strings.Contains(out, "msg=payment_retry_queued") {
		t.Errorf("the log should hold the error number, no address and no payment_retry_queued line: %s", out)
	}
}

// The number is RW- and four digits or more, as everywhere: anything else is 400 before the store is asked.
func TestPaymentRetryRefusesABadClaimNo(t *testing.T) {
	for _, no := range []string{"RW-1", "rw-0012", "0012", "RW-00x2", "RW-0012%20"} {
		r := newPaymentsRig(0)
		rec := r.retry(no)
		if got := decode[errorBody](t, rec); rec.Code != 400 || got.Message != errMsgBadClaimNo || got.ErrorCode != "" || len(r.payments.queuedNos) != 0 {
			t.Errorf("%q: %d %s, asked %v", no, rec.Code, rec.Body, r.payments.queuedNos)
		}
	}
}

func treasuryOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("treasury = %d %s", rec.Code, rec.Body)
	}
	return decode[map[string]any](t, rec)
}

// The treasury page: the pinned wallet, its balance, the threshold, whether the balance is under it and the guard's
// state. The balance is shown only while the guard is ok and transaction-service reports the pinned wallet.
func TestTreasury(t *testing.T) {
	// The balance is under the threshold: low. The wallet is the pin, as pinned, not as reported.
	r := newPaymentsRig(1000)
	r.reader.balance = &coins.MasterBalance{WalletAddress: strings.ToLower(treasuryPin), Balance: "950"}
	got := treasuryOf(t, r.get("/admin/treasury"))
	want := map[string]any{"walletAddress": treasuryPin, "balance": "950", "lowBalanceThreshold": float64(1000), "low": true, "pinState": "ok"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("treasury = %v, want %v", got, want)
	}
	// The guard is asked once, and before its state is read.
	if fmt.Sprint(r.pin.log) != "[Allow State]" || r.reader.calls != 1 {
		t.Errorf("guard calls %v, balance reads %d; want [Allow State] and 1", r.pin.log, r.reader.calls)
	}

	for name, tc := range map[string]struct {
		balance   string
		threshold int
		low       bool
	}{
		"just under":         {"999.999999999", 1000, true},
		"at the threshold":   {"1000", 1000, false},
		"at it, with zeroes": {"1000.000000000", 1000, false},
		"over":               {"5000.5", 1000, false},
		"empty":              {"0", 1000, true},
		"threshold off":      {"5", 0, false},
		"threshold off, 0":   {"0", 0, false},
	} {
		r := newPaymentsRig(tc.threshold)
		r.reader.balance.Balance = tc.balance
		got := treasuryOf(t, r.get("/admin/treasury"))
		if got["low"] != tc.low || got["balance"] != tc.balance || got["lowBalanceThreshold"] != float64(tc.threshold) {
			t.Errorf("%s: %v, want low %v", name, got, tc.low)
		}
	}
}

// No balance, and no warning about one, unless the guard is ok and transaction-service reports the pinned wallet:
// the wallet it reports instead is not Rewards' treasury, and its balance is nobody's business here.
func TestTreasuryWithoutAConfirmedPin(t *testing.T) {
	const other = "0xDeAd000000000000000000000000000000000002"
	for name, tc := range map[string]struct {
		state    payout.TreasuryState
		reported string
		pinState string
	}{
		"the guard found a mismatch":      {payout.TreasuryMismatch, other, "mismatch"},
		"mismatch, the pin reported now":  {payout.TreasuryMismatch, treasuryPin, "mismatch"},
		"ok, another wallet reported now": {payout.TreasuryOK, other, "mismatch"},
		"the guard's check failed":        {payout.TreasuryError, treasuryPin, "error"},
		"never checked":                   {payout.TreasuryUnknown, treasuryPin, "unknown"},
		"failed check, another wallet":    {payout.TreasuryError, other, "mismatch"},
	} {
		r := newPaymentsRig(1000)
		r.pin.state = tc.state
		r.pin.refreshTo = tc.state // the page may make the guard check again; here the check settles on the same state
		r.reader.balance = &coins.MasterBalance{WalletAddress: tc.reported, Balance: "1"}
		rec := r.get("/admin/treasury")
		got := treasuryOf(t, rec)
		if got["pinState"] != tc.pinState || got["walletAddress"] != treasuryPin {
			t.Errorf("%s: %v, want pinState %q and the pinned wallet", name, got, tc.pinState)
		}
		if v, ok := got["balance"]; !ok || v != nil || got["low"] != false {
			t.Errorf("%s: balance %v (present %v), low %v; want null and false", name, v, ok, got["low"])
		}
		if strings.Contains(rec.Body.String(), other) || strings.Contains(rec.Body.String(), `"1"`) {
			t.Errorf("%s: the other wallet or its balance is in the answer: %s", name, rec.Body)
		}
	}
}

// The page reads the master wallet itself, so when what it sees disagrees with the guard's state it makes the guard
// check again (Refresh), and the payments stop, or go on, at once and not at the guard's next check: a wallet that is
// not the pin means the guard must not be ok, and the pin again means it must not stay in mismatch, error or unknown.
// When the page and the guard agree nothing is refreshed, so a page that is read often calls transaction-service once.
func TestTreasuryRefreshesTheGuardWhenItDisagrees(t *testing.T) {
	const other = "0xDeAd000000000000000000000000000000000002"
	for name, tc := range map[string]struct {
		state    payout.TreasuryState
		reported string
		refresh  bool
	}{
		"ok, the pin reported":              {payout.TreasuryOK, treasuryPin, false},
		"ok, another wallet reported":       {payout.TreasuryOK, other, true},
		"mismatch, another wallet reported": {payout.TreasuryMismatch, other, false},
		"mismatch, the pin reported":        {payout.TreasuryMismatch, treasuryPin, true},
		"error, the pin reported":           {payout.TreasuryError, treasuryPin, true},
		"error, another wallet reported":    {payout.TreasuryError, other, true},
		"unknown, the pin reported":         {payout.TreasuryUnknown, treasuryPin, true},
		"unknown, another wallet reported":  {payout.TreasuryUnknown, other, true},
	} {
		r := newPaymentsRig(1000)
		r.pin.state = tc.state
		r.pin.refreshTo = payout.TreasuryMismatch
		if strings.EqualFold(tc.reported, treasuryPin) {
			r.pin.refreshTo = payout.TreasuryOK
		}
		r.reader.balance = &coins.MasterBalance{WalletAddress: tc.reported, Balance: "1"}
		r.get("/admin/treasury")
		refreshed := slices.Contains(r.pin.log, "Refresh")
		if refreshed != tc.refresh {
			t.Errorf("%s: guard calls %v, refreshed %v, want %v", name, r.pin.log, refreshed, tc.refresh)
		}
		if refreshed && r.pin.state != r.pin.refreshTo {
			t.Errorf("%s: the guard is %s after the page, want %s", name, r.pin.state, r.pin.refreshTo)
		}
	}
}

// remapped is transaction-service's master wallet, which a test can remap: the guard's lookup and the page's balance
// read both answer with it.
type remapped struct {
	mu     sync.Mutex
	wallet string
}

func (r *remapped) set(w string) { r.mu.Lock(); r.wallet = w; r.mu.Unlock() }

func (r *remapped) get() string { r.mu.Lock(); defer r.mu.Unlock(); return r.wallet }

func (r *remapped) Treasury(context.Context) (string, error) { return r.get(), nil }

func (r *remapped) MasterBalance(context.Context) (*coins.MasterBalance, error) {
	return &coins.MasterBalance{WalletAddress: r.get(), Balance: "5000"}, nil
}

// With the real guard: after Rewards' client is remapped to a wallet that is not the pin, the first read of the
// treasury page stops the payments (the guard's Allow, which RunDue asks before every payment, is false at once), not
// ten minutes later at the guard's next check; and when the mapping is fixed the next read of the page lets them go
// on at once, and shows the balance again.
func TestTreasuryPageStopsAndResumesPayments(t *testing.T) {
	captureLogs(t)
	const other = "0xDeAd000000000000000000000000000000000002"
	ctx := context.Background()
	wallet := &remapped{wallet: treasuryPin}
	guard := payout.NewTreasuryGuard(treasuryPin, wallet)
	h := NewPaymentsHandler(&fakePayments{}, wallet, guard, 1000)
	page := func() map[string]any {
		t.Helper()
		return treasuryOf(t, do(testRouter(poUser, http.MethodGet, "/admin/treasury", h.Treasury), http.MethodGet, "/admin/treasury", ""))
	}

	if got := page(); got["pinState"] != "ok" || got["balance"] != "5000" || !guard.Allow(ctx) {
		t.Fatalf("before the remap: %v, allowed %v; want ok and payments allowed", got, guard.Allow(ctx))
	}

	wallet.set(other) // ops remap Rewards' client to a wallet that is not the pin, two minutes after the last check
	if got := page(); got["pinState"] != "mismatch" || got["balance"] != nil {
		t.Fatalf("after the remap: %v, want mismatch and no balance", got)
	}
	if guard.Allow(ctx) || guard.State() != payout.TreasuryMismatch {
		t.Fatalf("after the page saw the other wallet the guard is %s and allows %v; want mismatch and no payment", guard.State(), guard.Allow(ctx))
	}

	wallet.set(treasuryPin) // the mapping is fixed
	if got := page(); got["pinState"] != "ok" || got["balance"] != "5000" {
		t.Fatalf("after the fix: %v, want ok and the balance", got)
	}
	if !guard.Allow(ctx) || guard.State() != payout.TreasuryOK {
		t.Fatalf("after the page saw the pin again the guard is %s and allows %v; want ok and payments allowed", guard.State(), guard.Allow(ctx))
	}
}

// transaction-service down is 503 coins_unavailable, with nothing it said in the answer or the log but its status.
func TestTreasuryUpstreamDown(t *testing.T) {
	logs := captureLogs(t)
	r := newPaymentsRig(1000)
	r.reader.balance = nil
	r.reader.err = fmt.Errorf("coins: GET /wallets/master/balance: %w", apierror.New(http.StatusServiceUnavailable,
		[]byte(`{"message":"wallet 0xAbC0000000000000000000000000000000000001 has balance 950"}`)))
	rec := r.get("/admin/treasury")
	if got := decode[errorBody](t, rec); rec.Code != http.StatusServiceUnavailable || got.ErrorCode != CodeCoinsUnavailable || got.Message != ErrMsgTreasuryDown {
		t.Fatalf("down = %d %s", rec.Code, rec.Body)
	}
	if out := logs.String(); !strings.Contains(out, "503") || strings.Contains(out, "0xAbC") || strings.Contains(out, "950") {
		t.Errorf("the log should hold the status only: %s", out)
	}
}

// A balance that is no plain decimal (digits with an optional fraction) is a broken answer, like the wallets': 503, and
// the value is not logged. big.Rat would take a sign, an exponent, a ratio and a hexadecimal number, and the page would
// answer 200 with it (low for -5), so the shape is checked first.
func TestTreasuryBalanceNotADecimal(t *testing.T) {
	for _, bad := range []string{"lots-12ab", "-5", "1e3", "1/3", "0x10", "+5", " 5", "5 ", "", "1.2.3", "NaN"} {
		t.Run(bad, func(t *testing.T) {
			logs := captureLogs(t)
			r := newPaymentsRig(1000)
			r.reader.balance.Balance = bad
			rec := r.get("/admin/treasury")
			if got := decode[errorBody](t, rec); rec.Code != http.StatusServiceUnavailable || got.ErrorCode != CodeCoinsUnavailable || got.Message != ErrMsgTreasuryDown {
				t.Fatalf("balance %q = %d %s", bad, rec.Code, rec.Body)
			}
			if bad != "" && strings.Contains(logs.String(), bad) {
				t.Errorf("the balance is in the log: %s", logs)
			}
		})
	}
}
