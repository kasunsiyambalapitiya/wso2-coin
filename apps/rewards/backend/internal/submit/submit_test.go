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

package submit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// --- fakes for every dependency; each counts its calls so a test can say what was never reached ---

type fakeActivities struct {
	byID  map[string]*repository.Activity
	calls int
}

func (f *fakeActivities) Activity(_ context.Context, id string) (*repository.Activity, error) {
	f.calls++
	a, ok := f.byID[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	cp := *a
	return &cp, nil
}

type fakeEmployees struct {
	byEmail map[string]*hr.Employee
	errFor  map[string]error // per email
	asked   []string
}

func (f *fakeEmployees) Lookup(_ context.Context, email string) (*hr.Employee, error) {
	f.asked = append(f.asked, email)
	if err := f.errFor[email]; err != nil {
		return nil, err
	}
	return f.byEmail[email], nil
}

type fakeDirectory struct {
	people map[string]*hr.Person
	err    error
	asked  []string
}

func (f *fakeDirectory) Find(_ context.Context, email string) (*hr.Person, error) {
	f.asked = append(f.asked, email)
	if f.err != nil {
		return nil, f.err
	}
	return f.people[email], nil
}

type fakeWallets struct {
	wallets []coins.Wallet
	err     error
	calls   int
}

func (f *fakeWallets) Wallets(context.Context) ([]coins.Wallet, error) {
	f.calls++
	return f.wallets, f.err
}

type insertCall struct {
	claim       repository.NewClaim
	evidenceIDs []string
	links       []string
	orphanTTL   time.Duration
}

type fakeClaims struct {
	byRequest   map[string]*repository.Claim // key: email + " " + request id
	insertErr   error
	afterInsert *repository.Claim // stored under the request when insertErr is set: a parallel send that won
	inserted    []insertCall
	lookups     int
}

func (f *fakeClaims) ClaimByRequest(_ context.Context, email, requestID string) (*repository.Claim, error) {
	f.lookups++
	if c, ok := f.byRequest[email+" "+requestID]; ok {
		return c, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeClaims) InsertClaim(_ context.Context, n repository.NewClaim, evidenceIDs, links []string, ttl time.Duration) (*repository.Claim, error) {
	f.inserted = append(f.inserted, insertCall{n, evidenceIDs, links, ttl})
	if f.insertErr != nil {
		if f.afterInsert != nil {
			if f.byRequest == nil {
				f.byRequest = map[string]*repository.Claim{}
			}
			f.byRequest[n.UserEmail+" "+n.ClientRequestID] = f.afterInsert
		}
		return nil, f.insertErr
	}
	return &repository.Claim{
		ID: "claim-1", ClaimNo: "RW-0012", UserEmail: n.UserEmail, ClientRequestID: n.ClientRequestID,
		Status: claims.StatusWaiting, ActivityID: n.ActivityID, ActivityName: n.ActivityName, Coins: n.Coins,
	}, nil
}

// --- the world the tests run in ---

const (
	reqID    = "6f1c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11"
	uploadA  = "0192f3c4-7d1e-7a40-9b2c-000000000001"
	uploadB  = "0192f3c4-7d1e-7a40-9b2c-000000000002"
	myWallet = "0xAbC1"
)

var (
	now    = time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)
	launch = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	you    = &reqctx.User{Email: "you@example.com", UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
)

func perYear(n int) *int { return &n }

func activity(id string, approver catalog.Approver) *repository.Activity {
	return &repository.Activity{
		ID: id, SubcategoryID: "sub", CategoryID: "cat", CategoryName: "Learning", SubcategoryName: "Certifications",
		Name: "Activity " + id, Coins: 10, Approver: approver, Automatic: approver == catalog.ApproverAutomatic, Active: true,
	}
}

type world struct {
	activities *fakeActivities
	employees  *fakeEmployees
	directory  *fakeDirectory
	wallets    *fakeWallets
	claims     *fakeClaims
	svc        *Service
}

func newWorld() *world {
	limited := activity("fire-marshal", catalog.ApproverPeopleOps)
	limited.MaxPerYear = perYear(1)
	hackathon := activity("hackathon-take-part", catalog.ApproverPeopleOps)
	hackathon.EventGroup = "hackathon"
	retired := activity("retired", catalog.ApproverPeopleOps)
	retired.Active = false
	retiredTenure := activity("old-tenure", catalog.ApproverAutomatic)
	retiredTenure.Active = false
	houseID := 3
	w := &world{
		activities: &fakeActivities{byID: map[string]*repository.Activity{
			"external-certification": activity("external-certification", catalog.ApproverLead),
			"green-office-lead":      activity("green-office-lead", catalog.ApproverPeopleOps),
			"house-role":             activity("house-role", catalog.ApproverHouseOrPeopleOps),
			"volunteer":              activity("volunteer", catalog.ApproverOrganizer),
			"csr-lead":               activity("csr-lead", catalog.ApproverOrganizerOrPeopleOps),
			"tenure-anniversary":     activity("tenure-anniversary", catalog.ApproverAutomatic),
			"fire-marshal":           limited,
			"hackathon-take-part":    hackathon,
			"retired":                retired,
			"old-tenure":             retiredTenure,
		}},
		employees: &fakeEmployees{byEmail: map[string]*hr.Employee{
			"you@example.com": {WorkEmail: "you@example.com", FirstName: "Sam", LastName: "Fernando", EmployeeStatus: "Active",
				ManagerEmail: " Lead@Example.com ", HouseID: &houseID, House: "Phoenix"},
			"lead@example.com":  {WorkEmail: "lead@example.com", FirstName: " Nimal", LastName: "Perera ", EmployeeStatus: "Active"},
			"amaya@example.com": {WorkEmail: "amaya@example.com", FirstName: "Amaya", LastName: "Silva", EmployeeStatus: "Active"},
		}},
		directory: &fakeDirectory{people: map[string]*hr.Person{
			"amaya@example.com": {Email: "amaya@example.com", FirstName: "Amaya", LastName: "Silva"},
		}},
		wallets: &fakeWallets{wallets: []coins.Wallet{{Address: myWallet, BalanceText: "12.5", Default: true}, {Address: "0xdef2"}}},
		claims:  &fakeClaims{},
	}
	w.svc = New(Deps{
		Activities: w.activities, Employees: w.employees, Directory: w.directory, Wallets: w.wallets, Claims: w.claims,
		OrphanTTL: 24 * time.Hour, MaxWaiting: 20,
	}, launch, 0, func() time.Time { return now })
	return w
}

func request(activityID string) Request {
	return Request{
		ClientRequestID: reqID, ActivityID: activityID, DateCompleted: "2027-03-02",
		Note: "  Passed the exam.  ", WalletAddress: myWallet, Links: []string{"https://www.credly.com/badges/3f2a"},
	}
}

func strPtr(s string) *string { return &s }

// upstream calls counts every call to HR, the directory and transaction-service.
func (w *world) upstreamCalls() int {
	return len(w.employees.asked) + len(w.directory.asked) + w.wallets.calls
}

func (w *world) onlyInsert(t *testing.T) insertCall {
	t.Helper()
	if len(w.claims.inserted) != 1 {
		t.Fatalf("%d inserts, want 1", len(w.claims.inserted))
	}
	return w.claims.inserted[0]
}

func code(err error) string {
	var ce *claims.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// --- tests ---

// Cheap checks run first, upstream calls next, the transaction last (backend-spec §8.1). A refused date, note
// or link never reaches HR, the directory or transaction-service, and nothing is stored.
func TestSubmitOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Request)
		code   string // a *claims.Error code, or "" for an *InvalidError
	}{
		"date before launch":   {func(r *Request) { r.DateCompleted = "2026-12-31" }, claims.CodeDateBeforeLaunch},
		"date in the future":   {func(r *Request) { r.DateCompleted = "2027-03-12" }, claims.CodeDateInFuture},
		"malformed date":       {func(r *Request) { r.DateCompleted = "02/03/2027" }, ""},
		"no date":              {func(r *Request) { r.DateCompleted = "" }, ""},
		"blank note":           {func(r *Request) { r.Note = "   " }, claims.CodeNoteRequired},
		"no evidence":          {func(r *Request) { r.Links = nil }, claims.CodeEvidenceRequired},
		"http link":            {func(r *Request) { r.Links = []string{"http://example.com"} }, claims.CodeInvalidLink},
		"four files":           {func(r *Request) { r.EvidenceIDs = []string{uploadA, uploadB, uploadA[:35] + "3", uploadA[:35] + "4"} }, claims.CodeTooManyFiles},
		"organizer not taken":  {func(r *Request) { r.OrganizerEmail = strPtr("amaya@example.com") }, claims.CodeOrganizerNotAllowed},
		"event name not taken": {func(r *Request) { r.EventName = strPtr("WSO2 Hackathon") }, claims.CodeEventNameNotAllowed},
		"malformed request id": {func(r *Request) { r.ClientRequestID = "not-a-uuid" }, ""},
		"malformed upload id":  {func(r *Request) { r.EvidenceIDs = []string{"../etc"} }, ""},
		"same upload twice":    {func(r *Request) { r.EvidenceIDs = []string{uploadA, strings.ToUpper(uploadA)} }, ""},
		"no wallet named":      {func(r *Request) { r.WalletAddress = " " }, ""},
	} {
		w := newWorld()
		req := request("external-certification")
		tc.mutate(&req)
		_, _, err := w.svc.Submit(context.Background(), you, req)
		var inv *InvalidError
		switch {
		case tc.code == "" && !errors.As(err, &inv):
			t.Errorf("%s: err = %v, want an InvalidError", name, err)
		case tc.code != "" && code(err) != tc.code:
			t.Errorf("%s: err = %v, want %s", name, err, tc.code)
		}
		if n := w.upstreamCalls(); n != 0 {
			t.Errorf("%s: %d upstream calls before the refusal", name, n)
		}
		if len(w.claims.inserted) != 0 {
			t.Errorf("%s: a refused claim was stored", name)
		}
	}

	// HR is read before transaction-service: a claimant HR refuses never reaches the wallets.
	w := newWorld()
	w.employees.byEmail["you@example.com"].EmployeeStatus = "Resigned"
	if _, _, err := w.svc.Submit(context.Background(), you, request("external-certification")); !errors.Is(err, ErrNotActive) {
		t.Fatalf("err = %v, want ErrNotActive", err)
	}
	if w.wallets.calls != 0 {
		t.Fatal("the wallets were read for a claimant HR refused")
	}
}

// HR down means the claim is not sent (fails closed): the employee lookup, the lead lookup, the organizer
// directory and the organizer's own lookup all answer 503 hr_unavailable, and nothing is stored or asked of
// transaction-service.
func TestSubmitHRDownFailsClosed(t *testing.T) {
	down := fmt.Errorf("hr: employee: %w", apierror.New(http.StatusBadGateway, []byte(`{"error":"no you@example.com"}`)))
	for name, tc := range map[string]struct {
		activity string
		breakIt  func(*world)
		mutate   func(*Request)
	}{
		"employee lookup": {"green-office-lead", func(w *world) { w.employees.errFor = map[string]error{"you@example.com": down} }, nil},
		"lead lookup":     {"external-certification", func(w *world) { w.employees.errFor = map[string]error{"lead@example.com": down} }, nil},
		"directory": {"volunteer", func(w *world) { w.directory.err = fmt.Errorf("%w: %w", hr.ErrUnavailable, down) },
			func(r *Request) { r.OrganizerEmail = strPtr("amaya@example.com") }},
		"organizer lookup": {"volunteer", func(w *world) { w.employees.errFor = map[string]error{"amaya@example.com": down} },
			func(r *Request) { r.OrganizerEmail = strPtr("amaya@example.com") }},
	} {
		w := newWorld()
		tc.breakIt(w)
		req := request(tc.activity)
		if tc.mutate != nil {
			tc.mutate(&req)
		}
		_, _, err := w.svc.Submit(context.Background(), you, req)
		if !errors.Is(err, ErrHRUnavailable) || errors.Is(err, ErrNoLead) {
			t.Errorf("%s: err = %v, want ErrHRUnavailable and not ErrNoLead", name, err)
		}
		if w.wallets.calls != 0 || len(w.claims.inserted) != 0 {
			t.Errorf("%s: went on after HR failed (wallet calls %d, inserts %d)", name, w.wallets.calls, len(w.claims.inserted))
		}
	}
}

// A gap in the HR record falls back to People Operations (House, organizer) or refuses: no lead for a Lead
// activity is no_lead, a status that does not allow claiming, or no record at all, is not_active_employee.
// Never a 500.
func TestSubmitHRGaps(t *testing.T) {
	// A Lead claim needs a lead who can still approve it: no managerEmail, the claimant's own, one HR has no
	// record of, or a lead who has left refuses it before the wallets are read and before anything is stored (so
	// the uploads stay unattached for a corrected send).
	for name, tc := range map[string]struct {
		mutate func(*world)
		asked  int // HR lookups made: the claimant, and the lead when there is a managerEmail of someone else
	}{
		"no managerEmail":      {func(w *world) { w.employees.byEmail["you@example.com"].ManagerEmail = "" }, 1},
		"blank managerEmail":   {func(w *world) { w.employees.byEmail["you@example.com"].ManagerEmail = "  " }, 1},
		"lead unknown to HR":   {func(w *world) { delete(w.employees.byEmail, "lead@example.com") }, 2},
		"lead has left":        {func(w *world) { w.employees.byEmail["lead@example.com"].EmployeeStatus = "Left" }, 2},
		"lead has no status":   {func(w *world) { w.employees.byEmail["lead@example.com"].EmployeeStatus = "" }, 2},
		"lead is the claimant": {func(w *world) { w.employees.byEmail["you@example.com"].ManagerEmail = " YOU@example.com " }, 1},
	} {
		t.Run("LEAD activity, "+name, func(t *testing.T) {
			w := newWorld()
			tc.mutate(w)
			req := request("external-certification")
			req.EvidenceIDs = []string{uploadA}
			claim, replayed, err := w.svc.Submit(context.Background(), you, req)
			if !errors.Is(err, ErrNoLead) || claim != nil || replayed {
				t.Fatalf("got (%v, %v, %v), want ErrNoLead", claim, replayed, err)
			}
			if len(w.employees.asked) != tc.asked {
				t.Fatalf("HR asked %v, want %d lookups", w.employees.asked, tc.asked)
			}
			if w.wallets.calls != 0 || len(w.claims.inserted) != 0 {
				t.Fatalf("went on after the refusal (wallet calls %d, inserts %d)", w.wallets.calls, len(w.claims.inserted))
			}
		})
	}
	t.Run("a lead who is a marked leaver still approves", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["lead@example.com"].EmployeeStatus = "Marked leaver"
		if _, _, err := w.svc.Submit(context.Background(), you, request("external-certification")); err != nil {
			t.Fatal(err)
		}
		want := catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@example.com", Name: "Nimal Perera"}
		if got := w.onlyInsert(t).claim.Approver; !reflect.DeepEqual(got, want) {
			t.Fatalf("approver = %+v, want %+v", got, want)
		}
	})
	t.Run("no lead, but not an active employee", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["you@example.com"].ManagerEmail = ""
		w.employees.byEmail["you@example.com"].EmployeeStatus = "Resigned"
		if _, _, err := w.svc.Submit(context.Background(), you, request("external-certification")); !errors.Is(err, ErrNotActive) {
			t.Fatalf("err = %v, want ErrNotActive before ErrNoLead", err)
		}
	})
	// Only a Lead activity needs a lead: the other kinds never read the managerEmail. A named organizer is the
	// one other HR lookup.
	for name, tc := range map[string]struct {
		activity string
		mutate   func(*Request)
		want     catalog.Resolved
		asked    []string
	}{
		"PEOPLE_OPS":                          {"green-office-lead", nil, catalog.Resolved{Kind: catalog.ApproverPeopleOps}, nil},
		"HOUSE_OR_PEOPLE_OPS, no House":       {"house-role", nil, catalog.Resolved{Kind: catalog.ApproverPeopleOps}, nil},
		"ORGANIZER, left blank":               {"volunteer", nil, catalog.Resolved{Kind: catalog.ApproverPeopleOps}, nil},
		"ORGANIZER_OR_PEOPLE_OPS, left blank": {"csr-lead", nil, catalog.Resolved{Kind: catalog.ApproverPeopleOps}, nil},
		"ORGANIZER, named": {"volunteer", func(r *Request) { r.OrganizerEmail = strPtr("amaya@example.com") },
			catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "amaya@example.com", Name: "Amaya Silva"}, []string{"amaya@example.com"}},
	} {
		t.Run("no lead, "+name+" activity still sends", func(t *testing.T) {
			w := newWorld()
			emp := w.employees.byEmail["you@example.com"]
			emp.ManagerEmail, emp.HouseID, emp.House = "", nil, ""
			req := request(tc.activity)
			if tc.mutate != nil {
				tc.mutate(&req)
			}
			if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
				t.Fatal(err)
			}
			if got := w.onlyInsert(t).claim.Approver; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("approver = %+v, want %+v", got, tc.want)
			}
			if want := append([]string{"you@example.com"}, tc.asked...); !reflect.DeepEqual(w.employees.asked, want) {
				t.Fatalf("HR asked %v, want %v: never the lead", w.employees.asked, want)
			}
		})
	}
	t.Run("houseId null on a HOUSE activity", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["you@example.com"].HouseID = nil
		if _, _, err := w.svc.Submit(context.Background(), you, request("house-role")); err != nil {
			t.Fatal(err)
		}
		if got := w.onlyInsert(t).claim.Approver; !reflect.DeepEqual(got, catalog.Resolved{Kind: catalog.ApproverPeopleOps}) {
			t.Fatalf("approver = %+v, want PEOPLE_OPS", got)
		}
	})
	t.Run("houseId without a house name", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["you@example.com"].House = ""
		if _, _, err := w.svc.Submit(context.Background(), you, request("house-role")); err != nil {
			t.Fatal(err)
		}
		got := w.onlyInsert(t).claim.Approver
		if got.Kind != catalog.ApproverHouseOrPeopleOps || got.House == nil || *got.House != (catalog.House{ID: 3}) {
			t.Fatalf("approver = %+v, want the House with id 3 and no name", got)
		}
	})
	for name, status := range map[string]string{"resigned": "Resigned", "unknown status": "Sabbatical", "no status": ""} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			w.employees.byEmail["you@example.com"].EmployeeStatus = status
			if _, _, err := w.svc.Submit(context.Background(), you, request("green-office-lead")); !errors.Is(err, ErrNotActive) {
				t.Fatalf("err = %v, want ErrNotActive", err)
			}
		})
	}
	t.Run("no HR record", func(t *testing.T) {
		w := newWorld()
		delete(w.employees.byEmail, "you@example.com")
		if _, _, err := w.svc.Submit(context.Background(), you, request("green-office-lead")); !errors.Is(err, ErrNotActive) {
			t.Fatalf("err = %v, want ErrNotActive", err)
		}
	})
	t.Run("marked leaver may claim", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["you@example.com"].EmployeeStatus = "Marked leaver"
		if _, _, err := w.svc.Submit(context.Background(), you, request("green-office-lead")); err != nil {
			t.Fatal(err)
		}
	})
}

// The wallet must be one of the caller's own (design §5.6). It is checked after HR, against the list
// transaction-service returns.
func TestSubmitWalletChecks(t *testing.T) {
	down := apierror.New(http.StatusServiceUnavailable, []byte("busy"))
	for name, tc := range map[string]struct {
		wallets []coins.Wallet
		err     error
		address string
		want    error
	}{
		"no wallets":        {nil, nil, myWallet, ErrNoWallet},
		"someone else's":    {[]coins.Wallet{{Address: myWallet}}, nil, "0xNotMine", ErrWalletNotOwned},
		"other case":        {[]coins.Wallet{{Address: myWallet}}, nil, strings.ToLower(myWallet), ErrWalletNotOwned},
		"coins down":        {nil, down, myWallet, ErrCoinsUnavailable},
		"second own wallet": {[]coins.Wallet{{Address: myWallet, Default: true}, {Address: "0xdef2"}}, nil, "0xdef2", nil},
		"own, with spaces":  {[]coins.Wallet{{Address: myWallet}}, nil, " " + myWallet + " ", nil},
	} {
		w := newWorld()
		w.wallets.wallets, w.wallets.err = tc.wallets, tc.err
		req := request("green-office-lead")
		req.WalletAddress = tc.address
		_, _, err := w.svc.Submit(context.Background(), you, req)
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
			continue
		}
		if tc.want != nil && len(w.claims.inserted) != 0 {
			t.Errorf("%s: a refused claim was stored", name)
		}
		if tc.want == nil {
			if got := w.onlyInsert(t).claim.WalletAddress; got != strings.TrimSpace(tc.address) {
				t.Errorf("%s: stored wallet %q", name, got)
			}
		}
	}
}

// Tenure is added automatically and never claimed: refused before the date and evidence checks, HR, the
// wallets and approver resolution.
func TestSubmitAutomaticRefused(t *testing.T) {
	for _, id := range []string{"tenure-anniversary", "old-tenure"} {
		w := newWorld()
		req := request(id)
		req.DateCompleted = "1999-01-01" // would be date_before_launch if the date were checked first
		_, _, err := w.svc.Submit(context.Background(), you, req)
		if code(err) != CodeActivityNotClaimable {
			t.Errorf("%s: err = %v, want %s", id, err, CodeActivityNotClaimable)
		}
		if w.upstreamCalls() != 0 || len(w.claims.inserted) != 0 {
			t.Errorf("%s: went on after the refusal", id)
		}
	}
}

// A retired activity is 409 activity_inactive; an unknown one is a plain 400.
func TestSubmitInactive(t *testing.T) {
	w := newWorld()
	if _, _, err := w.svc.Submit(context.Background(), you, request("retired")); !errors.Is(err, repository.ErrActivityInactive) {
		t.Fatalf("retired: err = %v, want ErrActivityInactive", err)
	}
	if _, _, err := w.svc.Submit(context.Background(), you, request("no-such-activity")); !errors.Is(err, ErrUnknownActivity) {
		t.Fatalf("unknown: err = %v, want ErrUnknownActivity", err)
	}
	if w.upstreamCalls() != 0 || len(w.claims.inserted) != 0 {
		t.Fatal("went on after the refusal")
	}
}

// The organizer is optional, looked up in the HR directory, confirmed with HR, and never the caller.
func TestSubmitOrganizer(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		w := newWorld()
		req := request("volunteer")
		req.OrganizerEmail = strPtr("  Amaya@Example.com ")
		if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
			t.Fatal(err)
		}
		got := w.onlyInsert(t).claim
		want := catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "amaya@example.com", Name: "Amaya Silva"}
		if !reflect.DeepEqual(got.Approver, want) || got.OrganizerEmail != "amaya@example.com" {
			t.Fatalf("approver = %+v, organizer %q", got.Approver, got.OrganizerEmail)
		}
		if !reflect.DeepEqual(w.directory.asked, []string{"amaya@example.com"}) {
			t.Fatalf("directory asked %v", w.directory.asked)
		}
		if !reflect.DeepEqual(w.employees.asked, []string{"you@example.com", "amaya@example.com"}) {
			t.Fatalf("HR asked %v, want the claimant, then the organizer", w.employees.asked)
		}
	})
	// The directory is a copy up to HR_DIRECTORY_TTL old, so HR confirms the organizer it found.
	for name, mutate := range map[string]func(*world){
		"left since the directory load": func(w *world) { w.employees.byEmail["amaya@example.com"].EmployeeStatus = "Left" },
		"HR has no record":              func(w *world) { delete(w.employees.byEmail, "amaya@example.com") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			mutate(w)
			req := request("volunteer")
			req.OrganizerEmail = strPtr("amaya@example.com")
			if _, _, err := w.svc.Submit(context.Background(), you, req); code(err) != CodeOrganizerNotFound {
				t.Fatalf("err = %v, want %s", err, CodeOrganizerNotFound)
			}
			if w.wallets.calls != 0 || len(w.claims.inserted) != 0 {
				t.Fatal("went on after organizer_not_found")
			}
		})
	}
	// RW-R8: someone HR lists as reporting to the claimant cannot decide the claim, on either organizer kind.
	for _, activityID := range []string{"volunteer", "csr-lead"} {
		t.Run("a direct report is refused on "+activityID, func(t *testing.T) {
			w := newWorld()
			w.employees.byEmail["amaya@example.com"].ManagerEmail = " YOU@Example.com "
			req := request(activityID)
			req.OrganizerEmail = strPtr("amaya@example.com")
			_, _, err := w.svc.Submit(context.Background(), you, req)
			if code(err) != CodeOrganizerReportsToYou {
				t.Fatalf("err = %v, want %s", err, CodeOrganizerReportsToYou)
			}
			var ce *claims.Error
			if !errors.As(err, &ce) || !strings.Contains(ce.Message, "People Operations") {
				t.Fatalf("message = %v, want one that offers leaving it to People Operations", err)
			}
			if w.wallets.calls != 0 || len(w.claims.inserted) != 0 {
				t.Fatal("went on after organizer_reports_to_you")
			}
		})
	}
	t.Run("a peer with another lead may organize", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["amaya@example.com"].ManagerEmail = "lead@example.com"
		req := request("volunteer")
		req.OrganizerEmail = strPtr("amaya@example.com")
		if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
			t.Fatal(err)
		}
		if got := w.onlyInsert(t).claim.Approver; got.Kind != catalog.ApproverOrganizer || got.Email != "amaya@example.com" {
			t.Fatalf("approver = %+v, want the organizer", got)
		}
	})

	t.Run("a marked leaver may still organize", func(t *testing.T) {
		w := newWorld()
		w.employees.byEmail["amaya@example.com"].EmployeeStatus = "Marked leaver"
		req := request("volunteer")
		req.OrganizerEmail = strPtr("amaya@example.com")
		if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
			t.Fatal(err)
		}
		if got := w.onlyInsert(t).claim.Approver; got.Kind != catalog.ApproverOrganizer || got.Email != "amaya@example.com" {
			t.Fatalf("approver = %+v, want the organizer", got)
		}
	})
	t.Run("not found", func(t *testing.T) {
		w := newWorld()
		req := request("csr-lead")
		req.OrganizerEmail = strPtr("gone@example.com")
		if _, _, err := w.svc.Submit(context.Background(), you, req); code(err) != CodeOrganizerNotFound {
			t.Fatalf("err = %v, want %s", err, CodeOrganizerNotFound)
		}
		if w.wallets.calls != 0 || len(w.claims.inserted) != 0 {
			t.Fatal("went on after organizer_not_found")
		}
	})
	t.Run("self", func(t *testing.T) {
		w := newWorld()
		req := request("volunteer")
		req.OrganizerEmail = strPtr(" YOU@example.com")
		if _, _, err := w.svc.Submit(context.Background(), you, req); code(err) != claims.CodeOrganizerIsSelf {
			t.Fatalf("err = %v, want %s", err, claims.CodeOrganizerIsSelf)
		}
		if w.upstreamCalls() != 0 {
			t.Fatal("HR or the directory was asked about a refused organizer")
		}
	})
	t.Run("blank is none", func(t *testing.T) {
		w := newWorld()
		req := request("csr-lead")
		req.OrganizerEmail = strPtr("   ")
		if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
			t.Fatal(err)
		}
		got := w.onlyInsert(t).claim
		if got.Approver.Kind != catalog.ApproverPeopleOps || got.OrganizerEmail != "" || len(w.directory.asked) != 0 {
			t.Fatalf("approver = %+v, organizer %q, directory asked %v", got.Approver, got.OrganizerEmail, w.directory.asked)
		}
	})
}

// The House comes from the HR record and is stored on the claim (design §5.5).
func TestSubmitHouseStored(t *testing.T) {
	w := newWorld()
	if _, _, err := w.svc.Submit(context.Background(), you, request("house-role")); err != nil {
		t.Fatal(err)
	}
	got := w.onlyInsert(t).claim.Approver
	if got.Kind != catalog.ApproverHouseOrPeopleOps || got.House == nil || *got.House != (catalog.House{ID: 3, Name: "Phoenix"}) || got.Email != "" {
		t.Fatalf("approver = %+v, want House 3 Phoenix", got)
	}
}

// What the service hands the repository: the activity's snapshot, the cleaned values and the resolved lead.
func TestSubmitBuildsTheClaim(t *testing.T) {
	w := newWorld()
	req := request("external-certification")
	req.EvidenceIDs = []string{strings.ToUpper(uploadA), uploadB}
	req.ClientRequestID = strings.ToUpper(reqID)
	claim, replayed, err := w.svc.Submit(context.Background(), you, req)
	if err != nil || replayed || claim == nil || claim.ClaimNo != "RW-0012" {
		t.Fatalf("Submit = %+v, %v, %v", claim, replayed, err)
	}
	call := w.onlyInsert(t)
	want := repository.NewClaim{
		UserEmail: "you@example.com", UserID: "u-1", UserName: "Sam Fernando", ClientRequestID: reqID,
		ActivityID: "external-certification", ActivityName: "Activity external-certification", CategoryName: "Learning",
		SubcategoryName: "Certifications", Coins: 10,
		Approver:      catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@example.com", Name: "Nimal Perera"},
		DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Passed the exam.", WalletAddress: myWallet,
		MaxWaiting: 20, // Deps.MaxWaiting, REWARDS_MAX_WAITING_CLAIMS: the store counts the send against it
	}
	if !reflect.DeepEqual(call.claim, want) {
		t.Fatalf("claim =\n%+v\nwant\n%+v", call.claim, want)
	}
	if !reflect.DeepEqual(call.evidenceIDs, []string{uploadA, uploadB}) || !reflect.DeepEqual(call.links, req.Links) || call.orphanTTL != 24*time.Hour {
		t.Fatalf("evidence %v, links %v, ttl %v", call.evidenceIDs, call.links, call.orphanTTL)
	}

	// A hackathon carries its name, key and group; a limited activity its limit.
	w = newWorld()
	req = request("hackathon-take-part")
	req.EventName = strPtr("  WSO2 Hackathon, 2027 ")
	if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
		t.Fatal(err)
	}
	got := w.onlyInsert(t).claim
	if got.EventGroup != "hackathon" || got.EventName != "WSO2 Hackathon, 2027" || got.EventKey != "wso2 hackathon 2027" || got.MaxPerYear != nil {
		t.Fatalf("hackathon claim = %+v", got)
	}
	// The name as the request carried it goes along too: the send transaction applies the event-name rule to it when the
	// activity's hackathon switch changed after the service read it.
	if got.EventNameAsSent == nil || *got.EventNameAsSent != "  WSO2 Hackathon, 2027 " {
		t.Fatalf("EventNameAsSent = %v, want the name as typed", got.EventNameAsSent)
	}
	w = newWorld()
	if _, _, err := w.svc.Submit(context.Background(), you, request("fire-marshal")); err != nil {
		t.Fatal(err)
	}
	if got := w.onlyInsert(t).claim.MaxPerYear; got == nil || *got != 1 {
		t.Fatalf("MaxPerYear = %v, want 1", got)
	}
}

// A repeated clientRequestId returns the first claim (200) and runs nothing else. A parallel send of the same
// request that loses in the transaction — on the request key, or on a slot, a hackathon name or an upload the
// winner took — is also a replay, because the winner's claim exists by then.
func TestSubmitReplay(t *testing.T) {
	first := &repository.Claim{ID: "claim-0", ClaimNo: "RW-0009", ActivityID: "fire-marshal", Coins: 5}

	w := newWorld()
	w.claims.byRequest = map[string]*repository.Claim{"you@example.com " + reqID: first}
	req := request("fire-marshal")
	req.ClientRequestID = strings.ToUpper(reqID)
	req.DateCompleted = "not even a date" // nothing past the replay check runs
	got, replayed, err := w.svc.Submit(context.Background(), you, req)
	if err != nil || !replayed || got != first {
		t.Fatalf("sequential replay = %+v, %v, %v", got, replayed, err)
	}
	if w.activities.calls != 0 || w.upstreamCalls() != 0 || len(w.claims.inserted) != 0 {
		t.Fatal("a replay ran more than the lookup")
	}

	// An activity retired or changed after the winner's send committed is the same: the winner's claim exists (a change
	// of the hackathon switch makes an event-name rule refuse the repeat).
	for _, lost := range []error{repository.ErrDuplicateRequest, repository.ErrLimitReached, repository.ErrWaitingLimitReached{Max: 20},
		repository.ErrEvidenceNotUsable, repository.ErrEventClaimed{ClaimNo: "RW-0009"},
		repository.ErrActivityInactive, &claims.Error{Code: claims.CodeEventNameRequired, Message: "Enter the hackathon's name."}} {
		w := newWorld()
		w.claims.insertErr, w.claims.afterInsert = lost, first
		got, replayed, err := w.svc.Submit(context.Background(), you, request("fire-marshal"))
		if err != nil || !replayed || got != first {
			t.Errorf("lost with %v: %+v, %v, %v; want the winner's claim as a replay", lost, got, replayed, err)
		}
	}

	// The same refusals for a request nobody else sent are the refusal itself.
	for _, refusal := range []error{repository.ErrLimitReached, repository.ErrWaitingLimitReached{Max: 20}, repository.ErrEvidenceNotUsable,
		repository.ErrEventClaimed{ClaimNo: "RW-0009"}, repository.ErrActivityInactive, &claims.Error{Code: claims.CodeEventNameRequired, Message: "Enter the hackathon's name."}} {
		w := newWorld()
		w.claims.insertErr = refusal
		_, _, err := w.svc.Submit(context.Background(), you, request("fire-marshal"))
		if !errors.Is(err, refusal) {
			t.Errorf("err = %v, want %v", err, refusal)
		}
	}
	// A request-key clash whose claim cannot then be found is an internal error, not a success.
	w = newWorld()
	w.claims.insertErr = repository.ErrDuplicateRequest
	if _, _, err := w.svc.Submit(context.Background(), you, request("fire-marshal")); err == nil {
		t.Fatal("a vanished duplicate was reported as sent")
	}
}

// The log keys of backend-spec §11, with the claim number, activity and coins only: never an email, a note,
// a link, a name or a wallet.
func TestSubmitLogs(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	w := newWorld()
	req := request("external-certification")
	if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
		t.Fatal(err)
	}
	w.claims.byRequest = map[string]*repository.Claim{"you@example.com " + reqID: {ClaimNo: "RW-0012", ActivityID: "external-certification", Coins: 10}}
	if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
		t.Fatal(err)
	}
	w = newWorld()
	w.claims.insertErr = repository.ErrLimitReached
	_, _, _ = w.svc.Submit(context.Background(), you, request("fire-marshal"))
	w = newWorld()
	w.claims.insertErr = repository.ErrWaitingLimitReached{Max: 20}
	_, _, _ = w.svc.Submit(context.Background(), you, request("green-office-lead"))

	out := buf.String()
	for _, want := range []string{"msg=claim_submitted claimNo=RW-0012 activityId=external-certification coins=10",
		"msg=claim_replayed claimNo=RW-0012 activityId=external-certification coins=10",
		"msg=limit_reached activityId=fire-marshal",
		// The waiting cap is logged like the yearly limit: INFO, the activity only (no person, no count).
		"level=INFO msg=waiting_limit_reached activityId=green-office-lead\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"example.com", "Passed the exam", "credly", "Nimal", "Sam", myWallet} {
		if strings.Contains(out, secret) {
			t.Errorf("log holds %q:\n%s", secret, out)
		}
	}
}

// quietLogs keeps a test's log lines (claim_submitted and the like) out of the test output.
func quietLogs(t *testing.T) {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// The claim carries the address its approver is emailed at (NotifyTo), resolved by Deps.Recipients from the
// approver the claim recorded: the lead or organizer by name, the House's mailing list for a House with a group,
// People Operations' address for the rest.
func TestSubmitNotifyTo(t *testing.T) {
	quietLogs(t)
	recipients := approvals.Recipients{
		PeopleOps:     "people-ops@example.com",
		HouseEmails:   map[int]string{3: "house-3@example.com"},
		GroupedHouses: map[int]bool{3: true},
	}
	for name, tc := range map[string]struct {
		activity   string
		recipients approvals.Recipients
		mutate     func(*Request)
		want       string
	}{
		"lead": {"external-certification", recipients, nil, "lead@example.com"}, // the world's lead (newWorld)
		"named organizer": {"volunteer", recipients, func(r *Request) { r.OrganizerEmail = strPtr("Amaya@example.com") },
			"amaya@example.com"}, // an employee of the world (newWorld), by the lower-cased address
		"people ops":                  {"green-office-lead", recipients, nil, "people-ops@example.com"},
		"organizer left blank":        {"volunteer", recipients, nil, "people-ops@example.com"},
		"House with a group":          {"house-role", recipients, nil, "house-3@example.com"},
		"House with no group":         {"house-role", approvals.Recipients{PeopleOps: "people-ops@example.com"}, nil, "people-ops@example.com"},
		"people ops with no address":  {"green-office-lead", approvals.Recipients{}, nil, ""},
		"lead, no People Ops address": {"external-certification", approvals.Recipients{}, nil, "lead@example.com"},
	} {
		w := newWorld()
		w.svc.deps.Recipients = tc.recipients
		req := request(tc.activity)
		if tc.mutate != nil {
			tc.mutate(&req)
		}
		if _, _, err := w.svc.Submit(context.Background(), you, req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := w.onlyInsert(t).claim.NotifyTo; got != tc.want {
			t.Errorf("%s: NotifyTo = %q, want %q", name, got, tc.want)
		}
	}
}

// Existing Deps constructions leave Recipients out: a nil one means nobody is notified, and the send goes on.
func TestSubmitNilRecipients(t *testing.T) {
	quietLogs(t)
	w := newWorld()
	if w.svc.deps.Recipients != nil {
		t.Fatal("newWorld sets Recipients; this test needs the zero value")
	}
	for _, activity := range []string{"external-certification", "green-office-lead", "house-role"} {
		w.claims.inserted = nil
		if _, replayed, err := w.svc.Submit(context.Background(), you, request(activity)); err != nil || replayed {
			t.Fatalf("%s: Submit = %v, %v with no Recipients", activity, replayed, err)
		}
		if got := w.onlyInsert(t).claim.NotifyTo; got != "" {
			t.Errorf("%s: NotifyTo = %q with no Recipients, want none", activity, got)
		}
	}
}
