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

package approvals

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// fakeStore answers ClaimForApproval with one claim, or err, RejectClaim with rejected, or rejectErr, and
// ApproveClaim with approved and its payment, or approveErr. It records the numbers asked and every decision.
type fakeStore struct {
	claim *repository.Claim
	err   error
	asked []string

	rejected  *repository.Claim
	rejectErr error
	rejects   []rejectCall

	approved   *repository.Claim
	payment    *repository.Payment
	approveErr error
	approves   []approveCall
	events     *[]string // when set, the store and the payer note what they did in it, in order
}

type approveCall struct {
	claimID   string
	version   int
	d         repository.Decider
	reference string
	lease     time.Duration
}

type rejectCall struct {
	claimID string
	version int
	d       repository.Decider
	reason  string
}

func (f *fakeStore) ClaimForApproval(_ context.Context, claimNo string) (*repository.Claim, error) {
	f.asked = append(f.asked, claimNo)
	return f.claim, f.err
}

func (f *fakeStore) RejectClaim(_ context.Context, claimID string, version int, d repository.Decider, reason string) (*repository.Claim, error) {
	f.rejects = append(f.rejects, rejectCall{claimID, version, d, reason})
	return f.rejected, f.rejectErr
}

func (f *fakeStore) ApproveClaim(_ context.Context, claimID string, version int, d repository.Decider, reference string, lease time.Duration) (*repository.Claim, *repository.Payment, error) {
	f.approves = append(f.approves, approveCall{claimID, version, d, reference, lease})
	if f.events != nil {
		*f.events = append(*f.events, "approve")
	}
	return f.approved, f.payment, f.approveErr
}

func waitingClaim(kind catalog.Approver, approverEmail string, house *int) *repository.Claim {
	return &repository.Claim{
		ClaimNo: "RW-0012", UserEmail: claimant, Status: claims.StatusWaiting,
		ApproverKind: kind, ApproverEmail: approverEmail, HouseID: house, Version: 1,
	}
}

// The approver detail of a claim: the caller's own is refused as such, a claim the caller may not view is not
// found (never forbidden, so nothing tells whether the number exists), and the rest is returned as stored.
func TestDetailRules(t *testing.T) {
	grouped := []int{3}
	decided := waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3))
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@wso2.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // the error Detail returns; nil when it returns the claim
	}{
		{"routed lead", Viewer{Email: "lead@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"decider who left the group", Viewer{Email: "h3@wso2.com", GroupedHouses: grouped}, decided, nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant}, decided, ErrOwnClaim},
		{"stranger", Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@wso2.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"someone else decided it", Viewer{Email: "nobody@wso2.com"}, decided, repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
	} {
		st := &fakeStore{claim: tc.claim}
		got, err := NewService(st, nil).Detail(context.Background(), tc.v, "RW-0012")
		if tc.err == nil {
			if err != nil || got != tc.claim {
				t.Errorf("%s: Detail = %+v, %v; want the claim", tc.name, got, err)
			}
		} else if !errors.Is(err, tc.err) || got != nil {
			t.Errorf("%s: Detail = %+v, %v; want %v", tc.name, got, err, tc.err)
		}
		if len(st.asked) != 1 || st.asked[0] != "RW-0012" {
			t.Errorf("%s: the store was asked for %v", tc.name, st.asked)
		}
	}
}

// What the store says is passed on: an unknown number is ErrNotFound as it is, and any other failure comes
// back for the handler to log, with no claim.
func TestDetailStoreErrors(t *testing.T) {
	v := Viewer{Email: "po@wso2.com", PeopleOps: true}
	if c, err := NewService(&fakeStore{err: repository.ErrNotFound}, nil).Detail(context.Background(), v, "RW-0999"); !errors.Is(err, repository.ErrNotFound) || c != nil {
		t.Errorf("unknown claim: %+v, %v; want ErrNotFound", c, err)
	}
	boom := errors.New("connection refused")
	if c, err := NewService(&fakeStore{err: boom}, nil).Detail(context.Background(), v, "RW-0012"); !errors.Is(err, boom) || c != nil {
		t.Errorf("store failure: %+v, %v; want %v", c, err, boom)
	}
}

var nimal = repository.Decider{Email: "lead@wso2.com", Name: "Nimal Perera"}

// A reason is checked before the store is asked anything: a bad one is the rule's *Error (its code and message
// are the answer), and neither the claim nor a rejection is read or written.
func TestRejectRules(t *testing.T) {
	v := Viewer{Email: "lead@wso2.com"}
	for _, tc := range []struct {
		name, reason, code string
	}{
		{"empty", "", CodeReasonRequired},
		{"blanks", " \t\n ", CodeReasonRequired},
		{"too long", strings.Repeat("ශ", MaxReasonLength+1), CodeReasonTooLong},
	} {
		st := &fakeStore{claim: waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil)}
		c, err := NewService(st, nil).Reject(context.Background(), v, nimal, "RW-0012", 1, tc.reason)
		var rule *Error
		if !errors.As(err, &rule) || rule.Code != tc.code || c != nil {
			t.Errorf("%s: Reject = %+v, %v; want a *Error %s", tc.name, c, err, tc.code)
		}
		if len(st.asked) != 0 || len(st.rejects) != 0 {
			t.Errorf("%s: the store was asked %v and rejected %v before the reason was checked", tc.name, st.asked, st.rejects)
		}
	}
}

// A rejection by someone who may decide the claim hands the store the claim's id, the version the approver saw,
// the decider and the trimmed reason, and returns what the store returns. A refusal or a failure of the store
// comes back as it is.
func TestRejectHandsOverToTheStore(t *testing.T) {
	claim := waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil)
	claim.ID = "0192f3c4-0000-7000-8000-000000000001"
	done := &repository.Claim{ClaimNo: "RW-0012", Status: claims.StatusRejected}

	st := &fakeStore{claim: claim, rejected: done}
	got, err := NewService(st, nil).Reject(context.Background(), Viewer{Email: "lead@wso2.com"}, nimal, "RW-0012", 7, "  Not job-related. \n")
	if err != nil || got != done {
		t.Fatalf("Reject = %+v, %v; want the store's claim", got, err)
	}
	want := []rejectCall{{claim.ID, 7, nimal, "Not job-related."}}
	if !reflect.DeepEqual(st.rejects, want) || !reflect.DeepEqual(st.asked, []string{"RW-0012"}) {
		t.Errorf("store asked %v and rejected %+v, want %+v", st.asked, st.rejects, want)
	}

	for _, refusal := range []error{
		repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}, repository.ErrClaimWithdrawn,
		repository.ErrStateConflict, repository.ErrNotFound, errors.New("connection refused"),
	} {
		st := &fakeStore{claim: claim, rejectErr: refusal}
		if got, err := NewService(st, nil).Reject(context.Background(), Viewer{Email: "lead@wso2.com"}, nimal, "RW-0012", 1, "No."); !errors.Is(err, refusal) || got != nil {
			t.Errorf("a store refusal %v: Reject = %+v, %v", refusal, got, err)
		}
	}
}

// Nobody rejects their own claim, People Operations included, and the store is never asked to. Someone who may
// view a claim but not decide it (the decider who left the group) gets the same ErrNotFound as a stranger and
// an unknown number: nothing tells them whether the claim exists.
func TestRejectOwnClaim(t *testing.T) {
	grouped := []int{3}
	decided := waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3))
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@wso2.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // what Reject returns; nil when it hands over to the store
	}{
		{"routed lead", Viewer{Email: "lead@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant, PeopleOps: true}, decided, ErrOwnClaim},
		{"may view, may not decide", Viewer{Email: "h3@wso2.com", GroupedHouses: grouped}, decided, repository.ErrNotFound},
		{"stranger", Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@wso2.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
	} {
		st := &fakeStore{claim: tc.claim, rejected: &repository.Claim{}}
		got, err := NewService(st, nil).Reject(context.Background(), tc.v, nimal, "RW-0012", 1, "Not job-related.")
		if tc.err == nil {
			if err != nil || got == nil || len(st.rejects) != 1 {
				t.Errorf("%s: Reject = %+v, %v with %d rejections; want one", tc.name, got, err, len(st.rejects))
			}
			continue
		}
		if !errors.Is(err, tc.err) || got != nil || len(st.rejects) != 0 {
			t.Errorf("%s: Reject = %+v, %v with %d rejections; want %v and none", tc.name, got, err, len(st.rejects), tc.err)
		}
	}

	// An unknown number and a store failure come back as they are, with nothing rejected.
	boom := errors.New("connection refused")
	for _, e := range []error{repository.ErrNotFound, boom} {
		st := &fakeStore{err: e}
		if got, err := NewService(st, nil).Reject(context.Background(), Viewer{Email: "po@wso2.com", PeopleOps: true}, nimal, "RW-0999", 1, "No."); !errors.Is(err, e) || got != nil || len(st.rejects) != 0 {
			t.Errorf("reading the claim failed with %v: Reject = %+v, %v, %d rejections", e, got, err, len(st.rejects))
		}
	}
}

// fakePayer answers Pay with paid, or payErr. It records every payment it was handed and the context it got.
type fakePayer struct {
	paid   *repository.Payment
	payErr error
	got    []repository.Payment
	ctxs   []context.Context
	events *[]string
}

func (f *fakePayer) Pay(ctx context.Context, p repository.Payment) (*repository.Payment, error) {
	f.got = append(f.got, p)
	f.ctxs = append(f.ctxs, ctx)
	if f.events != nil {
		*f.events = append(*f.events, "pay")
	}
	return f.paid, f.payErr
}

type ctxKey struct{}

// captureLogs sends the default logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// approvedFixture is what the store returns for the lead's approval of the claim of waitingClaim: APPROVED at
// version 2 with its payment, PENDING for now.
func approvedFixture() (claim *repository.Claim, payment *repository.Payment) {
	at := time.Date(2027, 3, 4, 9, 30, 0, 0, time.UTC)
	payment = &repository.Payment{
		ClaimID: "0192f3c4-0000-7000-8000-000000000001", ClaimNo: "RW-0012", Reference: payout.Reference("0192f3c4-0000-7000-8000-000000000001"),
		ToAddress: "0xAbC1", Amount: 10, Status: repository.PaymentPending, CreatedAt: at,
	}
	claim = &repository.Claim{
		ID: payment.ClaimID, ClaimNo: "RW-0012", UserEmail: claimant, Status: claims.StatusApproved, ActivityID: "external-certification",
		Coins: 10, Version: 2, DecidedAt: &at, DecidedByName: "Nimal Perera", DecidedByEmail: "lead@wso2.com", Payment: payment,
	}
	return claim, payment
}

// An approval by someone who may decide the claim hands the store the claim's id, the version the approver saw,
// the decider, the claim's payout reference and the lease. After the store call, and only then, the payer is
// handed the payment the store wrote, on a context that outlives the request (a client that goes away must not
// stop a payout that has begun), and the claim is returned with the payment as the payer left it. Payer
// failures are logged and never change the answer: the approval stands (M4). One line records the approval, by
// claim number and activity: no name, address or wallet.
func TestApproveThenPay(t *testing.T) {
	logs := captureLogs(t)
	claim := waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil)
	claim.ID = "0192f3c4-0000-7000-8000-000000000001"
	approved, payment := approvedFixture()
	at := time.Date(2027, 3, 4, 9, 30, 1, 0, time.UTC)
	settled := *payment
	settled.Status, settled.PaidAt, settled.FromAddress, settled.Attempts = repository.PaymentPaid, &at, "0xTreasury", 1

	var events []string
	st := &fakeStore{claim: claim, approved: approved, payment: payment, events: &events}
	pay := &fakePayer{paid: &settled, events: &events}

	// A request context that is cancelled before the payer runs, and that carries a value.
	reqCtx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "kept"))
	cancel()
	got, err := NewService(st, pay).Approve(reqCtx, Viewer{Email: "lead@wso2.com"}, nimal, "RW-0012", 1)
	if err != nil || got != approved {
		t.Fatalf("Approve = %+v, %v; want the store's claim", got, err)
	}
	wantCalls := []approveCall{{claim.ID, 1, nimal, "rewards:claim:" + claim.ID, payout.Lease}}
	if !reflect.DeepEqual(st.approves, wantCalls) || !reflect.DeepEqual(st.asked, []string{"RW-0012"}) {
		t.Errorf("store asked %v and approved %+v, want %+v", st.asked, st.approves, wantCalls)
	}
	if !reflect.DeepEqual(events, []string{"approve", "pay"}) || len(pay.got) != 1 || !reflect.DeepEqual(pay.got[0], *payment) {
		t.Errorf("events %v, payer handed %+v; want approve then one Pay of the new payment %+v", events, pay.got, *payment)
	}
	if ctx := pay.ctxs[0]; ctx.Err() != nil || ctx.Value(ctxKey{}) != "kept" {
		t.Errorf("the payer's context: err %v, value %v; want live, with the request's values", ctx.Err(), ctx.Value(ctxKey{}))
	}
	if got.Payment == nil || got.Payment.Status != repository.PaymentPaid || got.Payment.PaidAt == nil {
		t.Errorf("the claim's payment after paying = %+v, want PAID", got.Payment)
	}
	if out := logs.String(); !strings.Contains(out, "claim_approved") || !strings.Contains(out, "RW-0012") || !strings.Contains(out, "external-certification") ||
		strings.Contains(out, "wso2.com") || strings.Contains(out, "Nimal") || strings.Contains(out, "0x") {
		t.Errorf("log = %s", out)
	}

	// A payer that fails after the approval committed: the claim comes back, as the store left it, PENDING.
	logs.Reset()
	approved, payment = approvedFixture()
	boom := fmt.Errorf("mark paid: %w", &mysql.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock; 'lead@wso2.com'"})
	st = &fakeStore{claim: claim, approved: approved, payment: payment}
	pay = &fakePayer{payErr: boom}
	got, err = NewService(st, pay).Approve(context.Background(), Viewer{Email: "lead@wso2.com"}, nimal, "RW-0012", 1)
	if err != nil || got != approved || got.Payment == nil || got.Payment.Status != repository.PaymentPending || len(pay.got) != 1 {
		t.Fatalf("a payer error: Approve = %+v, %v with %d payments; want the claim with its PENDING payment and no error", got, err, len(pay.got))
	}
	if out := logs.String(); !strings.Contains(out, "claim_approved") || !strings.Contains(out, "mysql error 1213") ||
		strings.Contains(out, "wso2.com") || strings.Contains(out, "Deadlock") {
		t.Errorf("the log should say the payment was not recorded by error number, with no address: %s", out)
	}
}

// Who may approve is who may reject (decidable): the caller's own claim is ErrOwnClaim, whatever their roles;
// a claim they may not decide, one they may only view, and an unknown number are ErrNotFound; neither the store
// nor the payer is asked to do anything. The store's own refusals (a decision somebody else made, a withdrawal,
// a stale version, a failure) come back as they are, with no payment attempted.
func TestApproveRules(t *testing.T) {
	grouped := []int{3}
	decided := waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3))
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@wso2.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // what Approve returns; nil when it hands over to the store
	}{
		{"routed lead", Viewer{Email: "lead@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant, PeopleOps: true}, decided, ErrOwnClaim},
		{"may view, may not decide", Viewer{Email: "h3@wso2.com", GroupedHouses: grouped}, decided, repository.ErrNotFound},
		{"stranger", Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@wso2.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil), repository.ErrNotFound},
	} {
		approved, payment := approvedFixture()
		st := &fakeStore{claim: tc.claim, approved: approved, payment: payment}
		pay := &fakePayer{paid: payment}
		got, err := NewService(st, pay).Approve(context.Background(), tc.v, nimal, "RW-0012", 1)
		if tc.err == nil {
			if err != nil || got == nil || len(st.approves) != 1 || len(pay.got) != 1 {
				t.Errorf("%s: Approve = %+v, %v with %d approvals and %d payments; want one of each", tc.name, got, err, len(st.approves), len(pay.got))
			}
			continue
		}
		if !errors.Is(err, tc.err) || got != nil || len(st.approves) != 0 || len(pay.got) != 0 {
			t.Errorf("%s: Approve = %+v, %v with %d approvals and %d payments; want %v and none", tc.name, got, err, len(st.approves), len(pay.got), tc.err)
		}
	}

	// An unknown number and a failure of the read come back as they are.
	boom := errors.New("connection refused")
	for _, e := range []error{repository.ErrNotFound, boom} {
		st, pay := &fakeStore{err: e}, &fakePayer{}
		if got, err := NewService(st, pay).Approve(context.Background(), Viewer{Email: "po@wso2.com", PeopleOps: true}, nimal, "RW-0999", 1); !errors.Is(err, e) || got != nil || len(st.approves) != 0 || len(pay.got) != 0 {
			t.Errorf("reading the claim failed with %v: Approve = %+v, %v, %d approvals, %d payments", e, got, err, len(st.approves), len(pay.got))
		}
	}

	// The store's refusals, as they are: the version, who decided first, a withdrawal.
	claim := waitingClaim(catalog.ApproverLead, "lead@wso2.com", nil)
	for _, refusal := range []error{
		repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}, repository.ErrAlreadyDecided{Outcome: "REJECTED"},
		repository.ErrClaimWithdrawn, repository.ErrStateConflict, repository.ErrNotFound, boom,
	} {
		st, pay := &fakeStore{claim: claim, approveErr: refusal}, &fakePayer{}
		if got, err := NewService(st, pay).Approve(context.Background(), Viewer{Email: "lead@wso2.com"}, nimal, "RW-0012", 9); !errors.Is(err, refusal) || got != nil || len(st.approves) != 1 || st.approves[0].version != 9 || len(pay.got) != 0 {
			t.Errorf("a store refusal %v: Approve = %+v, %v, %d payments", refusal, got, err, len(pay.got))
		}
	}
}
