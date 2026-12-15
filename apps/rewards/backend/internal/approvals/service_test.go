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
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// fakeStore answers ClaimForApproval with one claim, or err, RejectClaim with rejected, or rejectErr, and
// ApproveClaim with approved (which carries its payment), or approveErr. It records the numbers asked and every
// decision.
type fakeStore struct {
	claim *repository.Claim
	err   error
	asked []string

	rejected  *repository.Claim
	rejectErr error
	rejects   []rejectCall

	approved   *repository.Claim
	approveErr error
	approves   []approveCall
}

type approveCall struct {
	claimID   string
	version   int
	d         repository.Decider
	reference string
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

func (f *fakeStore) ApproveClaim(_ context.Context, claimID string, version int, d repository.Decider, reference string) (*repository.Claim, error) {
	f.approves = append(f.approves, approveCall{claimID, version, d, reference})
	return f.approved, f.approveErr
}

// fakeEmployees answers Refresh with emp, or err, and records the addresses asked.
type fakeEmployees struct {
	emp   *hr.Employee
	err   error
	asked []string
}

func (f *fakeEmployees) Refresh(_ context.Context, email string) (*hr.Employee, error) {
	f.asked = append(f.asked, email)
	return f.emp, f.err
}

// activeHR is HR that lists every claimant as Active.
func activeHR() *fakeEmployees { return &fakeEmployees{emp: &hr.Employee{EmployeeStatus: "Active"}} }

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
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@example.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // the error Detail returns; nil when it returns the claim
	}{
		{"routed lead", Viewer{Email: "lead@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@example.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@example.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"decider who left the group", Viewer{Email: "h3@example.com", GroupedHouses: grouped}, decided, nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant}, decided, ErrOwnClaim},
		{"stranger", Viewer{Email: "nobody@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@example.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"someone else decided it", Viewer{Email: "nobody@example.com"}, decided, repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
	} {
		st := &fakeStore{claim: tc.claim}
		got, err := NewService(st, activeHR()).Detail(context.Background(), tc.v, "RW-0012")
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
	v := Viewer{Email: "po@example.com", PeopleOps: true}
	if c, err := NewService(&fakeStore{err: repository.ErrNotFound}, activeHR()).Detail(context.Background(), v, "RW-0999"); !errors.Is(err, repository.ErrNotFound) || c != nil {
		t.Errorf("unknown claim: %+v, %v; want ErrNotFound", c, err)
	}
	boom := errors.New("connection refused")
	if c, err := NewService(&fakeStore{err: boom}, activeHR()).Detail(context.Background(), v, "RW-0012"); !errors.Is(err, boom) || c != nil {
		t.Errorf("store failure: %+v, %v; want %v", c, err, boom)
	}
}

var nimal = repository.Decider{Email: "lead@example.com", Name: "Nimal Perera"}

// A reason is checked before the store is asked anything: a bad one is the rule's *Error (its code and message
// are the answer), and neither the claim nor a rejection is read or written.
func TestRejectRules(t *testing.T) {
	v := Viewer{Email: "lead@example.com"}
	for _, tc := range []struct {
		name, reason, code string
	}{
		{"empty", "", CodeReasonRequired},
		{"blanks", " \t\n ", CodeReasonRequired},
		{"too long", strings.Repeat("ශ", MaxReasonLength+1), CodeReasonTooLong},
	} {
		st := &fakeStore{claim: waitingClaim(catalog.ApproverLead, "lead@example.com", nil)}
		c, err := NewService(st, activeHR()).Reject(context.Background(), v, nimal, "RW-0012", 1, tc.reason)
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
	claim := waitingClaim(catalog.ApproverLead, "lead@example.com", nil)
	claim.ID = "0192f3c4-0000-7000-8000-000000000001"
	done := &repository.Claim{ClaimNo: "RW-0012", Status: claims.StatusRejected}

	st, emps := &fakeStore{claim: claim, rejected: done}, activeHR()
	got, err := NewService(st, emps).Reject(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 7, "  Not job-related. \n")
	if err != nil || got != done {
		t.Fatalf("Reject = %+v, %v; want the store's claim", got, err)
	}
	if len(emps.asked) != 0 {
		t.Errorf("a rejection asked HR about %v; only an approval checks the claimant", emps.asked)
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
		if got, err := NewService(st, activeHR()).Reject(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 1, "No."); !errors.Is(err, refusal) || got != nil {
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
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@example.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // what Reject returns; nil when it hands over to the store
	}{
		{"routed lead", Viewer{Email: "lead@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@example.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@example.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant, PeopleOps: true}, decided, ErrOwnClaim},
		{"may view, may not decide", Viewer{Email: "h3@example.com", GroupedHouses: grouped}, decided, repository.ErrNotFound},
		{"stranger", Viewer{Email: "nobody@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@example.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
	} {
		st := &fakeStore{claim: tc.claim, rejected: &repository.Claim{}}
		got, err := NewService(st, activeHR()).Reject(context.Background(), tc.v, nimal, "RW-0012", 1, "Not job-related.")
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
		if got, err := NewService(st, activeHR()).Reject(context.Background(), Viewer{Email: "po@example.com", PeopleOps: true}, nimal, "RW-0999", 1, "No."); !errors.Is(err, e) || got != nil || len(st.rejects) != 0 {
			t.Errorf("reading the claim failed with %v: Reject = %+v, %v, %d rejections", e, got, err, len(st.rejects))
		}
	}
}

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
// version 2 with the payment the approval wrote, PENDING and due at once.
func approvedFixture() *repository.Claim {
	at := time.Date(2027, 3, 4, 9, 30, 0, 0, time.UTC)
	payment := &repository.Payment{
		ClaimID: "0192f3c4-0000-7000-8000-000000000001", ClaimNo: "RW-0012", Reference: payout.Reference("0192f3c4-0000-7000-8000-000000000001"),
		ToAddress: "0xAbC1", Amount: 10, Status: repository.PaymentPending, NextAttemptAt: &at, CreatedAt: at,
	}
	return &repository.Claim{
		ID: payment.ClaimID, ClaimNo: "RW-0012", UserEmail: claimant, Status: claims.StatusApproved, ActivityID: "external-certification",
		Coins: 10, Version: 2, DecidedAt: &at, DecidedByName: "Nimal Perera", DecidedByEmail: "lead@example.com", Payment: payment,
	}
}

// An approval by someone who may decide the claim hands the store the claim's id, the version the approver saw, the
// decider and the claim's payout reference, once, and returns the claim as the store left it: APPROVED, with the
// payment the store wrote, PENDING and not paid, once HR, asked about the claimant, lists them as Active. The service has
// no payer (NewService takes the store and HR): the retry job pays the payment, so the request answers at once and no
// payout error can reach it. One line records the approval, by claim number and activity: no name, address or wallet.
func TestApproveStoresThePaymentAndPaysNothing(t *testing.T) {
	logs := captureLogs(t)
	claim := waitingClaim(catalog.ApproverLead, "lead@example.com", nil)
	claim.ID = "0192f3c4-0000-7000-8000-000000000001"
	approved := approvedFixture()
	st, emps := &fakeStore{claim: claim, approved: approved}, activeHR()

	got, err := NewService(st, emps).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 1)
	if err != nil || got != approved {
		t.Fatalf("Approve = %+v, %v; want the store's claim", got, err)
	}
	if !reflect.DeepEqual(emps.asked, []string{claimant}) || len(st.rejects) != 0 {
		t.Errorf("HR was asked about %v and the store rejected %+v; want the claimant asked once and no rejection", emps.asked, st.rejects)
	}
	wantCalls := []approveCall{{claim.ID, 1, nimal, "rewards:claim:" + claim.ID}}
	if !reflect.DeepEqual(st.approves, wantCalls) || !reflect.DeepEqual(st.asked, []string{"RW-0012"}) {
		t.Errorf("store asked %v and approved %+v, want %+v", st.asked, st.approves, wantCalls)
	}
	if p := got.Payment; p == nil || p.Status != repository.PaymentPending || p.PaidAt != nil || p.Attempts != 0 {
		t.Errorf("the claim's payment = %+v, want PENDING, not paid, no attempt made", p)
	}
	if out := logs.String(); !strings.Contains(out, "claim_approved") || !strings.Contains(out, "RW-0012") || !strings.Contains(out, "external-certification") ||
		strings.Contains(out, "example.com") || strings.Contains(out, "wso2.com") || strings.Contains(out, "Nimal") || strings.Contains(out, "0x") {
		t.Errorf("log = %s", out)
	}
}

// Who may approve is who may reject (decidable): the caller's own claim is ErrOwnClaim, whatever their roles;
// a claim they may not decide, one they may only view, and an unknown number are ErrNotFound; neither HR nor the
// store is asked to do anything. The store's own refusals (a decision somebody else made, a withdrawal, a stale version, a
// failure) come back as they are.
func TestApproveRules(t *testing.T) {
	grouped := []int{3}
	decided := waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3))
	decided.Status, decided.DecidedByEmail = claims.StatusApproved, "h3@example.com"

	for _, tc := range []struct {
		name  string
		v     Viewer
		claim *repository.Claim
		err   error // what Approve returns; nil when it hands over to the store
	}{
		{"routed lead", Viewer{Email: "lead@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"people ops, any claim", Viewer{Email: "po@example.com", PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), nil},
		{"house organizer", Viewer{Email: "h3@example.com", Houses: []int{3}, GroupedHouses: grouped}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), nil},
		{"own claim", Viewer{Email: claimant, GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), ErrOwnClaim},
		{"own claim, people ops", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, waitingClaim(catalog.ApproverPeopleOps, "", nil), ErrOwnClaim},
		{"own claim, named as its approver too", Viewer{Email: claimant}, waitingClaim(catalog.ApproverLead, claimant, nil), ErrOwnClaim},
		{"own claim, decided", Viewer{Email: claimant, PeopleOps: true}, decided, ErrOwnClaim},
		{"may view, may not decide", Viewer{Email: "h3@example.com", GroupedHouses: grouped}, decided, repository.ErrNotFound},
		{"stranger", Viewer{Email: "nobody@example.com", GroupedHouses: grouped}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
		{"another house's organizer", Viewer{Email: "h4@example.com", Houses: []int{4}, GroupedHouses: []int{3, 4}}, waitingClaim(catalog.ApproverHouseOrPeopleOps, "", intp(3)), repository.ErrNotFound},
		{"no address", Viewer{}, waitingClaim(catalog.ApproverLead, "lead@example.com", nil), repository.ErrNotFound},
	} {
		st, emps := &fakeStore{claim: tc.claim, approved: approvedFixture()}, activeHR()
		got, err := NewService(st, emps).Approve(context.Background(), tc.v, nimal, "RW-0012", 1)
		if tc.err == nil {
			if err != nil || got == nil || len(st.approves) != 1 || len(emps.asked) != 1 {
				t.Errorf("%s: Approve = %+v, %v with %d approvals and %d HR reads; want one of each", tc.name, got, err, len(st.approves), len(emps.asked))
			}
			continue
		}
		if !errors.Is(err, tc.err) || got != nil || len(st.approves) != 0 || len(st.rejects) != 0 || len(emps.asked) != 0 {
			t.Errorf("%s: Approve = %+v, %v with %d approvals, %d rejections and %d HR reads; want %v and none", tc.name, got, err, len(st.approves), len(st.rejects), len(emps.asked), tc.err)
		}
	}

	// An unknown number and a failure of the read come back as they are.
	boom := errors.New("connection refused")
	for _, e := range []error{repository.ErrNotFound, boom} {
		st, emps := &fakeStore{err: e}, activeHR()
		if got, err := NewService(st, emps).Approve(context.Background(), Viewer{Email: "po@example.com", PeopleOps: true}, nimal, "RW-0999", 1); !errors.Is(err, e) || got != nil || len(st.approves) != 0 || len(emps.asked) != 0 {
			t.Errorf("reading the claim failed with %v: Approve = %+v, %v, %d approvals, %d HR reads", e, got, err, len(st.approves), len(emps.asked))
		}
	}

	// The store's refusals, as they are: the version, who decided first, a withdrawal.
	claim := waitingClaim(catalog.ApproverLead, "lead@example.com", nil)
	for _, refusal := range []error{
		repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}, repository.ErrAlreadyDecided{Outcome: "REJECTED"},
		repository.ErrClaimWithdrawn, repository.ErrStateConflict, repository.ErrNotFound, boom,
	} {
		st := &fakeStore{claim: claim, approveErr: refusal}
		if got, err := NewService(st, activeHR()).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 9); !errors.Is(err, refusal) || got != nil || len(st.approves) != 1 || st.approves[0].version != 9 {
			t.Errorf("a store refusal %v: Approve = %+v, %v", refusal, got, err)
		}
	}
}

// The claimant's HR status, read fresh at the approval, decides it: Active and Marked leaver (in any case, with blanks
// around it) are approved as usual; any other status rejects the claim instead, as the approver and with
// ReasonClaimantLeft, at the version the approver saw, writes no payment and returns
// ErrClaimantLeft. The rejection's log line names the claim and the activity, never the status or an address.
func TestApproveChecksTheClaimantNow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		emp     *hr.Employee
		approve bool
	}{
		{"active", &hr.Employee{EmployeeStatus: "Active"}, true},
		{"active, lower case", &hr.Employee{EmployeeStatus: "active"}, true},
		{"marked leaver", &hr.Employee{EmployeeStatus: "Marked leaver"}, true},
		{"marked leaver, blanks and capitals", &hr.Employee{EmployeeStatus: "  MARKED Leaver "}, true},
		{"left", &hr.Employee{EmployeeStatus: "Left"}, false},
		{"resigned", &hr.Employee{EmployeeStatus: "Resigned"}, false},
		{"no status", &hr.Employee{}, false},
	} {
		logs := captureLogs(t)
		claim := waitingClaim(catalog.ApproverLead, "lead@example.com", nil)
		claim.ID, claim.ActivityID = "0192f3c4-0000-7000-8000-000000000001", "external-certification"
		st := &fakeStore{claim: claim, approved: approvedFixture(), rejected: &repository.Claim{ClaimNo: "RW-0012", Status: claims.StatusRejected}}
		emps := &fakeEmployees{emp: tc.emp}

		got, err := NewService(st, emps).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 3)
		if !reflect.DeepEqual(emps.asked, []string{claimant}) {
			t.Errorf("%s: HR was asked about %v, want the claimant once", tc.name, emps.asked)
		}
		if tc.approve {
			if err != nil || got == nil || len(st.approves) != 1 || len(st.rejects) != 0 {
				t.Errorf("%s: Approve = %+v, %v with %d approvals and %d rejections; want the approval", tc.name, got, err, len(st.approves), len(st.rejects))
			}
			continue
		}
		if !errors.Is(err, ErrClaimantLeft) || got != nil || len(st.approves) != 0 {
			t.Errorf("%s: Approve = %+v, %v with %d approvals; want ErrClaimantLeft and no approval", tc.name, got, err, len(st.approves))
		}
		want := []rejectCall{{claim.ID, 3, nimal, ReasonClaimantLeft}}
		if !reflect.DeepEqual(st.rejects, want) {
			t.Errorf("%s: the store rejected %+v, want %+v", tc.name, st.rejects, want)
		}
		out := logs.String()
		if !strings.Contains(out, "claim_rejected_claimant_left") || !strings.Contains(out, "RW-0012") || !strings.Contains(out, "external-certification") ||
			strings.Contains(out, "claim_approved") || strings.Contains(out, "example.com") || strings.Contains(out, "Nimal") {
			t.Errorf("%s: log = %s", tc.name, out)
		}
		if tc.emp != nil && tc.emp.EmployeeStatus != "" && strings.Contains(out, tc.emp.EmployeeStatus) {
			t.Errorf("%s: the HR status is in the log: %s", tc.name, out)
		}
	}
}

// No HR record is not proof that the claimant left (an email or alias change, a gap in HR), so it never rejects the
// claim: Approve returns ErrClaimantNotFound, the store neither approves nor rejects, and the claim stays waiting.
// The log line names the claim and the activity, never an address.
func TestApproveNoHRRecordLeavesTheClaimWaiting(t *testing.T) {
	logs := captureLogs(t)
	claim := waitingClaim(catalog.ApproverLead, "lead@example.com", nil)
	claim.ActivityID = "external-certification"
	st := &fakeStore{claim: claim, approved: approvedFixture(), rejected: &repository.Claim{}}
	emps := &fakeEmployees{}
	got, err := NewService(st, emps).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 3)
	if !errors.Is(err, ErrClaimantNotFound) || errors.Is(err, ErrClaimantLeft) || got != nil {
		t.Fatalf("Approve = %+v, %v; want ErrClaimantNotFound", got, err)
	}
	if !reflect.DeepEqual(emps.asked, []string{claimant}) {
		t.Errorf("HR was asked about %v, want the claimant once", emps.asked)
	}
	if len(st.approves) != 0 || len(st.rejects) != 0 {
		t.Errorf("no HR record, yet the store approved %+v and rejected %+v", st.approves, st.rejects)
	}
	out := logs.String()
	if !strings.Contains(out, "claim_approval_refused_no_hr_record") || !strings.Contains(out, "RW-0012") || !strings.Contains(out, "external-certification") ||
		strings.Contains(out, "claim_approved") || strings.Contains(out, "claim_rejected") || strings.Contains(out, "example.com") {
		t.Errorf("log = %s", out)
	}
}

// HR that cannot be read fails the approval closed: ErrHRUnavailable, wrapping the cause, and the store neither
// approves nor rejects the claim.
func TestApproveHRDown(t *testing.T) {
	logs := captureLogs(t)
	down := errors.New("hr: connection refused")
	st := &fakeStore{claim: waitingClaim(catalog.ApproverLead, "lead@example.com", nil), approved: approvedFixture(), rejected: &repository.Claim{}}
	got, err := NewService(st, &fakeEmployees{err: down}).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 1)
	if !errors.Is(err, ErrHRUnavailable) || !errors.Is(err, down) || errors.Is(err, ErrClaimantLeft) || got != nil {
		t.Fatalf("Approve = %+v, %v; want ErrHRUnavailable wrapping the cause", got, err)
	}
	if len(st.approves) != 0 || len(st.rejects) != 0 {
		t.Errorf("HR was down, yet the store approved %+v and rejected %+v", st.approves, st.rejects)
	}
	if out := logs.String(); strings.Contains(out, "claim_approved") || strings.Contains(out, "claim_rejected") {
		t.Errorf("a decision was logged: %s", out)
	}
}

// A claimant who has left, whose claim the store will not reject (somebody decided it first, the employee withdrew
// it, it changed, it is gone, the database failed), gets the store's refusal as it is: not ErrClaimantLeft, no
// approval, and no rejection logged.
func TestApproveClaimantLeftRejectionRefused(t *testing.T) {
	for _, refusal := range []error{
		repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}, repository.ErrAlreadyDecided{Outcome: "REJECTED"},
		repository.ErrClaimWithdrawn, repository.ErrStateConflict, repository.ErrNotFound, errors.New("connection refused"),
	} {
		logs := captureLogs(t)
		st := &fakeStore{claim: waitingClaim(catalog.ApproverLead, "lead@example.com", nil), approved: approvedFixture(), rejectErr: refusal}
		got, err := NewService(st, &fakeEmployees{emp: &hr.Employee{EmployeeStatus: "Left"}}).Approve(context.Background(), Viewer{Email: "lead@example.com"}, nimal, "RW-0012", 1)
		if !errors.Is(err, refusal) || errors.Is(err, ErrClaimantLeft) || got != nil || len(st.approves) != 0 || len(st.rejects) != 1 {
			t.Errorf("a store refusal %v: Approve = %+v, %v with %d approvals and %d rejections", refusal, got, err, len(st.approves), len(st.rejects))
		}
		if out := logs.String(); strings.Contains(out, "claim_rejected_claimant_left") {
			t.Errorf("a store refusal %v: the rejection was logged: %s", refusal, out)
		}
	}
}

// The reason a claimant who left is rejected with is one CheckReason accepts as it stands, as an approver's is.
func TestReasonClaimantLeftIsAValidReason(t *testing.T) {
	if got, err := CheckReason(ReasonClaimantLeft); err != nil || got != ReasonClaimantLeft {
		t.Fatalf("CheckReason(ReasonClaimantLeft) = %q, %v", got, err)
	}
}
