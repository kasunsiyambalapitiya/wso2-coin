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
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

const orphanTTL = 24 * time.Hour

// testMaxWaiting is the waiting cap newClaim and the services of these tests send under: far above what any test
// keeps waiting for one person (the race tests send dozens for one), so only the waiting-cap tests, which set their own
// cap, ever meet it.
const testMaxWaiting = 1000

func perYear(n int) *int { return &n }

// claimSeed is the part of design §4 these tests send claims for: two limited activities, the two hackathon
// rows that share an event group, a House activity and a Lead activity.
func claimSeed() repository.CatalogSeed {
	return repository.CatalogSeed{
		Categories: []repository.SeedCategory{
			{ID: "house", Name: "House"}, {ID: "learning", Name: "Learning"}, {ID: "culture", Name: "Culture"},
		},
		Subcategories: []repository.SeedSubcategory{
			{ID: "house-roles", CategoryID: "house", Name: "Roles"},
			{ID: "certifications", CategoryID: "learning", Name: "Certifications"},
			{ID: "hackathons", CategoryID: "learning", Name: "Hackathons"},
			{ID: "onboarding", CategoryID: "culture", Name: "Onboarding"},
			{ID: "safety", CategoryID: "culture", Name: "Safety"},
		},
		Activities: []repository.SeedActivity{
			{ID: "house-role", SubcategoryID: "house-roles", Name: "House Captain or Committee role (for the year)",
				Coins: 5, MaxPerYear: perYear(1), Approver: catalog.ApproverHouseOrPeopleOps},
			{ID: "external-certification", SubcategoryID: "certifications", Name: "External certification passed (job-related)",
				Coins: 10, Approver: catalog.ApproverLead},
			{ID: "hackathon-take-part", SubcategoryID: "hackathons", Name: "Take part in a hackathon",
				Coins: 8, Approver: catalog.ApproverPeopleOps, EventGroup: "hackathon"},
			{ID: "hackathon-win", SubcategoryID: "hackathons", Name: "Win a hackathon",
				Coins: 10, Approver: catalog.ApproverPeopleOps, EventGroup: "hackathon"},
			{ID: "onboarding-buddy", SubcategoryID: "onboarding", Name: "Onboarding buddy for a new joiner (up to twice a year)",
				Coins: 5, MaxPerYear: perYear(2), Approver: catalog.ApproverPeopleOps},
			{ID: "fire-marshal", SubcategoryID: "safety", Name: "Fire Marshal (for the year)",
				Coins: 5, MaxPerYear: perYear(1), Approver: catalog.ApproverPeopleOps},
		},
	}
}

func openClaims(t *testing.T) (*sql.DB, *repository.Store) {
	t.Helper()
	db := testdb.Open(t)
	s := repository.New(db)
	if err := s.SyncCatalog(context.Background(), claimSeed()); err != nil {
		t.Fatal(err)
	}
	return db, s
}

// newClaim is what the send-claim service would hand the store for email's claim on activityID, completed on
// date, with a fresh request id and a link as its evidence.
func newClaim(t *testing.T, s *repository.Store, email, activityID, date string) repository.NewClaim {
	t.Helper()
	a, err := s.Activity(context.Background(), activityID)
	if err != nil {
		t.Fatal(err)
	}
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		t.Fatal(err)
	}
	n := repository.NewClaim{
		UserEmail: email, UserID: "u-" + email, UserName: "Sam Fernando", ClientRequestID: uuid.NewString(),
		ActivityID: a.ID, ActivityName: a.Name, CategoryName: a.CategoryName, SubcategoryName: a.SubcategoryName,
		Coins: a.Coins, MaxPerYear: a.MaxPerYear, EventGroup: a.EventGroup,
		Approver:      catalog.Resolved{Kind: catalog.ApproverPeopleOps},
		DateCompleted: d, Note: "Did it. 🎉", WalletAddress: "0xAbC1", MaxWaiting: testMaxWaiting,
	}
	switch a.Approver {
	case catalog.ApproverHouseOrPeopleOps:
		n.Approver = catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: &catalog.House{ID: 3, Name: "Phoenix"}}
	case catalog.ApproverLead:
		n.Approver = catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@wso2.com", Name: "Nimal Perera"}
	}
	if a.EventGroup != "" {
		n.EventName, n.EventKey = "WSO2 Hackathon, 2027", claims.EventKey("WSO2 Hackathon, 2027")
	}
	return n
}

var links = []string{"https://www.credly.com/badges/3f2a"}

func send(s *repository.Store, n repository.NewClaim, evidenceIDs ...string) (*repository.Claim, error) {
	return s.InsertClaim(context.Background(), n, evidenceIDs, links, orphanTTL)
}

// parallel runs n sends at once and returns their results in order.
func parallel(n int, f func(i int) (*repository.Claim, error)) ([]*repository.Claim, []error) {
	out, errs := make([]*repository.Claim, n), make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i], errs[i] = f(i)
		}()
	}
	close(start)
	wg.Wait()
	return out, errs
}

// Ten Fire Marshal claims for one user and year at the same moment: the conditional quota update lets exactly
// one through. Only that claim is stored, and it is marked as holding the slot.
func TestLimitRace(t *testing.T) {
	db, s := openClaims(t)
	marshals := make([]repository.NewClaim, 10)
	for i := range marshals {
		marshals[i] = newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-03-02")
	}
	_, errs := parallel(len(marshals), func(i int) (*repository.Claim, error) { return send(s, marshals[i]) })
	ok, limited := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, repository.ErrLimitReached):
			limited++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || limited != 9 {
		t.Fatalf("%d accepted, %d limit_reached; want 1 and 9", ok, limited)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE activity_id = 'fire-marshal'`); n != 1 {
		t.Fatalf("%d claims stored", n)
	}
	if used := scalar[int](t, db, `SELECT used FROM rw_claim_quota WHERE user_email = 'you@wso2.com' AND activity_id = 'fire-marshal' AND year = 2027`); used != 1 {
		t.Fatalf("used = %d", used)
	}
	if !scalar[bool](t, db, `SELECT counts_toward_limit FROM rw_claims WHERE activity_id = 'fire-marshal'`) {
		t.Fatal("the claim that took the slot is not marked")
	}
	// The year is the year of the date completed; another user has a quota of their own.
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2026-12-31")); err != nil {
		t.Fatalf("another year: %v", err)
	}
	if _, err := send(s, newClaim(t, s, "other@wso2.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatalf("another user: %v", err)
	}
	// A limit of two takes two; an activity without a limit is never counted.
	for i, want := range []error{nil, nil, repository.ErrLimitReached} {
		if _, err := send(s, newClaim(t, s, "you@wso2.com", "onboarding-buddy", "2027-03-02")); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("onboarding buddy %d: %v, want %v", i+1, err, want)
		}
	}
	unlimited, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"))
	if err != nil || unlimited.CountsTowardLimit {
		t.Fatalf("unlimited claim: %+v, %v", unlimited, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_quota WHERE activity_id = 'external-certification'`); n != 0 {
		t.Fatalf("%d quota rows for an activity without a limit", n)
	}
}

// One claim per hackathon name and year, across Take part and Win (design §5.9). The refusal names the claim
// that holds the name. The primary key is what settles parallel claims.
func TestHackathonOncePerName(t *testing.T) {
	db, s := openClaims(t)
	first, err := send(s, newClaim(t, s, "you@wso2.com", "hackathon-take-part", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	win := newClaim(t, s, "you@wso2.com", "hackathon-win", "2027-05-10")
	win.EventName, win.EventKey = "wso2  HACKATHON 2027!", claims.EventKey("wso2  HACKATHON 2027!")
	_, err = send(s, win)
	var held repository.ErrEventClaimed
	if !errors.As(err, &held) || held.ClaimNo != first.ClaimNo || err.Error() != "You already claimed this hackathon in "+first.ClaimNo+"." {
		t.Fatalf("Win with the same name: %v, want ErrEventClaimed{%s}", err, first.ClaimNo)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`); n != 1 {
		t.Fatalf("%d claims after a refusal, want 1", n)
	}
	// Another year, another user and another name are other hackathons.
	nextYear := newClaim(t, s, "you@wso2.com", "hackathon-win", "2028-01-10")
	nextYear.EventName, nextYear.EventKey = win.EventName, win.EventKey
	for name, n := range map[string]repository.NewClaim{
		"next year":  nextYear,
		"other user": newClaim(t, s, "other@wso2.com", "hackathon-win", "2027-05-10"),
	} {
		if _, err := send(s, n); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	rows := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys k JOIN rw_claims c ON c.id = k.claim_id
		WHERE k.event_group = 'hackathon' AND k.event_key = 'wso2 hackathon 2027' AND k.user_email = c.user_email`)
	if rows != 3 {
		t.Fatalf("%d event key rows, want 3", rows)
	}
	if y := scalar[int](t, db, `SELECT year FROM rw_claim_event_keys WHERE claim_id = ?`, first.ID); y != 2027 {
		t.Fatalf("event key year = %d", y)
	}

	// Five parallel claims for a new name: exactly one wins, the others are told which claim holds it.
	fest := make([]repository.NewClaim, 5)
	for i := range fest {
		fest[i] = newClaim(t, s, "you@wso2.com", []string{"hackathon-take-part", "hackathon-win"}[i%2], "2027-08-01")
		fest[i].EventName, fest[i].EventKey = "Code Fest", claims.EventKey("Code Fest")
	}
	_, errs := parallel(len(fest), func(i int) (*repository.Claim, error) { return send(s, fest[i]) })
	ok := 0
	for _, err := range errs {
		var held repository.ErrEventClaimed
		switch {
		case err == nil:
			ok++
		case errors.As(err, &held) && regexp.MustCompile(`^RW-\d{4,}$`).MatchString(held.ClaimNo):
		default:
			t.Errorf("parallel: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d parallel claims accepted, want 1", ok)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE event_key = 'code fest'`); n != 1 {
		t.Fatalf("%d Code Fest claims stored", n)
	}
}

// The same clientRequestId twice makes one claim, in sequence and in parallel. The store reports the clash on
// the request key; the send-claim service turns it, and any refusal a parallel copy of the request meets, into
// a replay of the first claim.
func TestSubmitIdempotent(t *testing.T) {
	db, s := openClaims(t)
	n := newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02")
	if _, err := send(s, n); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, n); !errors.Is(err, repository.ErrDuplicateRequest) {
		t.Fatalf("second insert: %v, want ErrDuplicateRequest", err)
	}
	got, err := s.ClaimByRequest(context.Background(), "you@wso2.com", n.ClientRequestID)
	if err != nil || got.ClientRequestID != n.ClientRequestID {
		t.Fatalf("ClaimByRequest = %+v, %v", got, err)
	}
	if _, err := s.ClaimByRequest(context.Background(), "other@wso2.com", n.ClientRequestID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("another user's request: %v, want ErrNotFound", err)
	}

	// Parallel copies of one request at the store, with no upload: they race on uq_claims_request itself. One
	// stores the claim; every other one is ErrDuplicateRequest, and a loser that took a slot first gives it back.
	for _, activityID := range []string{"external-certification", "onboarding-buddy"} {
		n := newClaim(t, s, "store-"+activityID+"@wso2.com", activityID, "2027-03-02")
		_, errs := parallel(8, func(int) (*repository.Claim, error) { return send(s, n) })
		if ok, dup := countErrs(errs, nil), countErrs(errs, repository.ErrDuplicateRequest); ok != 1 || dup != 7 {
			t.Fatalf("%s: %d stored, %d ErrDuplicateRequest, want 1 and 7: %v", activityID, ok, dup, errs)
		}
		if c := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE client_request_id = ?`, n.ClientRequestID); c != 1 {
			t.Fatalf("%s: %d claims for one request", activityID, c)
		}
	}
	if used := scalar[int](t, db, `SELECT used FROM rw_claim_quota WHERE user_email = 'store-onboarding-buddy@wso2.com'`); used != 1 {
		t.Fatalf("onboarding buddy used = %d after one claim, want 1", used)
	}

	// Through the service. The gate holds every copy at InsertClaim until all eight are there, so none of them is
	// answered by the replay check before the transaction: each loser is answered by the refusal it meets in the
	// transaction, which the service turns into a replay of the winner's claim. Without an upload that refusal is
	// the request key (§8.1 step 8.5); with one, the upload lock comes first, so it is the taken upload.
	for _, tc := range []struct {
		activity string
		upload   bool
		loserErr error
	}{
		{"external-certification", false, repository.ErrDuplicateRequest},
		{"onboarding-buddy", false, repository.ErrDuplicateRequest},
		{"fire-marshal", true, repository.ErrEvidenceNotUsable},
	} {
		const copies = 8
		email := "svc-" + tc.activity + "@wso2.com"
		gate := newGate(s, copies)
		svc := submit.New(submit.Deps{
			Activities: s, Employees: activeEmployees{}, Directory: noDirectory{}, Claims: gate, OrphanTTL: orphanTTL,
			Wallets: ownWallets{{Address: "0xAbC1", Default: true}}, MaxWaiting: testMaxWaiting,
		}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0, func() time.Time { return time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC) })
		req := submit.Request{
			ClientRequestID: uuid.NewString(), ActivityID: tc.activity, DateCompleted: "2027-03-02", Note: "Did it.",
			WalletAddress: "0xAbC1", Links: links,
		}
		if tc.upload {
			u := upload(1, email)
			if err := s.CreateUpload(context.Background(), u); err != nil {
				t.Fatal(err)
			}
			req.Links, req.EvidenceIDs = nil, []string{u.ID}
		}
		user := &reqctx.User{Email: email, UserID: "u-1"}
		var replays sync.Map
		claimsOut, errs := parallel(copies, func(i int) (*repository.Claim, error) {
			c, replayed, err := svc.Submit(context.Background(), user, req)
			replays.Store(i, replayed)
			return c, err
		})
		fresh := 0
		for i, err := range errs {
			if err != nil {
				t.Fatalf("%s: parallel send %d: %v", tc.activity, i, err)
			}
			if claimsOut[i].ClaimNo != claimsOut[0].ClaimNo {
				t.Fatalf("%s: send %d got %s, send 0 got %s", tc.activity, i, claimsOut[i].ClaimNo, claimsOut[0].ClaimNo)
			}
			if r, _ := replays.Load(i); r == false {
				fresh++
			}
		}
		if fresh != 1 {
			t.Fatalf("%s: %d sends made a claim, want 1 (and %d replays)", tc.activity, fresh, copies-1)
		}
		// Every copy reached the transaction, and every loser was refused there for the expected reason.
		outcomes := gate.outcomes()
		if ok, lost := countErrs(outcomes, nil), countErrs(outcomes, tc.loserErr); ok != 1 || lost != copies-1 {
			t.Fatalf("%s: in the transaction %d stored and %d refused with %v, want 1 and %d: %v",
				tc.activity, ok, lost, tc.loserErr, copies-1, outcomes)
		}
		if c, replayed, err := svc.Submit(context.Background(), user, req); err != nil || !replayed || c.ClaimNo != claimsOut[0].ClaimNo {
			t.Fatalf("%s: sequential replay = %+v, %v, %v", tc.activity, c, replayed, err)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE client_request_id = ?`, req.ClientRequestID); n != 1 {
			t.Fatalf("%s: %d claims for one request", tc.activity, n)
		}
		if tc.activity != "external-certification" {
			if used := scalar[int](t, db, `SELECT used FROM rw_claim_quota WHERE user_email = ?`, email); used != 1 {
				t.Fatalf("%s: used = %d after one claim, want 1", tc.activity, used)
			}
		}
	}
}

// countErrs counts the errors that are target (nil counts successes).
func countErrs(errs []error, target error) int {
	n := 0
	for _, err := range errs {
		if (target == nil && err == nil) || (target != nil && errors.Is(err, target)) {
			n++
		}
	}
	return n
}

// gate is the store with a barrier in front of InsertClaim: no call goes on until n have arrived (or ten
// seconds pass, so a copy that never arrives fails the test instead of hanging it). It records how each ended.
type gate struct {
	*repository.Store
	n       int
	mu      sync.Mutex
	arrived int
	open    chan struct{}
	ended   []error
}

func newGate(s *repository.Store, n int) *gate {
	return &gate{Store: s, n: n, open: make(chan struct{})}
}

func (g *gate) InsertClaim(ctx context.Context, c repository.NewClaim, evidenceIDs, links []string, ttl time.Duration) (*repository.Claim, error) {
	g.mu.Lock()
	if g.arrived++; g.arrived == g.n {
		close(g.open)
	}
	g.mu.Unlock()
	select {
	case <-g.open:
	case <-time.After(10 * time.Second):
		return nil, errors.New("gate: not every copy reached InsertClaim")
	}
	out, err := g.Store.InsertClaim(ctx, c, evidenceIDs, links, ttl)
	g.mu.Lock()
	g.ended = append(g.ended, err)
	g.mu.Unlock()
	return out, err
}

func (g *gate) outcomes() []error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]error(nil), g.ended...)
}

// activeEmployees answers every email as an active employee with a lead, so a Lead-approved activity sends
// (an employee with no lead is refused with no_lead).
type activeEmployees struct{}

func (activeEmployees) Lookup(_ context.Context, email string) (*hr.Employee, error) {
	return &hr.Employee{WorkEmail: email, EmployeeStatus: "Active", ManagerEmail: "lead@example.com"}, nil
}

type noDirectory struct{}

func (noDirectory) Find(context.Context, string) (*hr.Person, error) { return nil, nil }

type ownWallets []coins.Wallet

func (w ownWallets) Wallets(context.Context) ([]coins.Wallet, error) { return w, nil }

// An upload can be sent only by its owner, only once, and only before the orphan TTL. Anything else is
// evidence_not_usable and stores nothing.
func TestEvidenceOwnership(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	theirs, taken, old, unknown := upload(1, "other@wso2.com"), upload(2, "you@wso2.com"), upload(3, "you@wso2.com"), upload(4, "")
	old.CreatedAt = time.Now().UTC().Add(-orphanTTL - time.Minute)
	for _, u := range []repository.Upload{theirs, taken, old} {
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	first, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"), taken.ID)
	if err != nil {
		t.Fatal(err)
	}
	mine := upload(5, "you@wso2.com")
	if err := s.CreateUpload(ctx, mine); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"another user's": theirs.ID, "attached": taken.ID, "expired": old.ID, "unknown": unknown.ID} {
		if _, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"), mine.ID, id); !errors.Is(err, repository.ErrEvidenceNotUsable) {
			t.Errorf("%s upload: %v, want ErrEvidenceNotUsable", name, err)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`); n != 1 {
		t.Fatalf("%d claims after refusals, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id IS NOT NULL`); n != 1 {
		t.Fatalf("%d attached uploads, want 1", n)
	}
	if owner := scalar[string](t, db, `SELECT claim_id FROM rw_evidence_files WHERE id = ?`, taken.ID); owner != first.ID {
		t.Fatalf("the taken upload belongs to %s", owner)
	}
}

// A send that is refused in the transaction attaches nothing, so the employee can fix the claim and send the
// same uploads again (review focus 2).
func TestRefusedSendKeepsUploads(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatal(err)
	}
	a, b := upload(1, "you@wso2.com"), upload(2, "you@wso2.com")
	for _, u := range []repository.Upload{a, b} {
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-06-01"), a.ID, b.ID); !errors.Is(err, repository.ErrLimitReached) {
		t.Fatalf("second Fire Marshal: %v, want ErrLimitReached", err)
	}
	if n, err := s.CountUnattached(ctx, "you@wso2.com", longAgo); err != nil || n != 2 {
		t.Fatalf("unattached after a refusal = %d, %v; want 2", n, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE attached_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d uploads stamped as attached", n)
	}
	fixed, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2028-01-15"), a.ID, b.ID)
	if err != nil {
		t.Fatalf("corrected send: %v", err)
	}
	if n, _ := s.CountUnattached(ctx, "you@wso2.com", longAgo); n != 0 {
		t.Fatalf("unattached after the corrected send = %d", n)
	}
	if len(fixed.Evidence) != 2 || fixed.Evidence[0].ID != a.ID || fixed.Evidence[1].ID != b.ID || fixed.Evidence[0].ClaimID == nil ||
		*fixed.Evidence[0].ClaimID != fixed.ID || fixed.Evidence[0].FileName != a.FileName {
		t.Fatalf("evidence = %+v", fixed.Evidence)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ? AND attached_at IS NOT NULL`, fixed.ID); n != 2 {
		t.Fatalf("%d uploads attached to the corrected claim", n)
	}
}

// A sent claim keeps the activity, coins, approver and House it was sent with when the catalog changes
// (design D6, review focus 3). Everything the service handed over reads back.
func TestClaimKeepsSnapshot(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	n := newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02")
	n.Note = "ප්‍රතිඵලය 🎉 தமிழ்"
	sent, err := send(s, n)
	if err != nil {
		t.Fatal(err)
	}
	house := newClaim(t, s, "you@wso2.com", "house-role", "2027-03-02")
	if _, err := send(s, house); err != nil {
		t.Fatal(err)
	}
	nameless := newClaim(t, s, "you@wso2.com", "house-role", "2028-03-02")
	nameless.Approver.House = &catalog.House{ID: 4}
	if _, err := send(s, nameless); err != nil {
		t.Fatalf("a House with no name: %v", err)
	}

	seed := claimSeed()
	seed.Categories[1].Name = "Growth"
	seed.Activities[1].Name, seed.Activities[1].Coins = "External certification", 12
	if err := s.SyncCatalog(ctx, seed); err != nil {
		t.Fatal(err)
	}

	got, err := s.ClaimByRequest(ctx, "you@wso2.com", n.ClientRequestID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Coins != 10 || got.ActivityName != "External certification passed (job-related)" || got.CategoryName != "Learning" {
		t.Fatalf("the claim followed the catalog: %+v", got)
	}
	want := *sent
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("read back\n%+v\nwant\n%+v", *got, want)
	}
	if got.ID == "" || got.UserEmail != "you@wso2.com" || got.ClientRequestID != n.ClientRequestID || got.Status != claims.StatusWaiting ||
		got.ActivityID != "external-certification" || got.SubcategoryName != "Certifications" || got.Note != n.Note ||
		!got.DateCompleted.Equal(n.DateCompleted) || got.WalletAddress != "0xAbC1" || got.ApproverKind != catalog.ApproverLead ||
		got.ApproverEmail != "lead@wso2.com" || got.ApproverName != "Nimal Perera" || got.HouseID != nil || got.HouseName != "" ||
		got.EventName != "" || got.DecidedAt != nil || got.Version != 1 || got.CreatedAt.IsZero() || !got.UpdatedAt.Equal(got.CreatedAt) {
		t.Fatalf("claim = %+v", got)
	}
	if !reflect.DeepEqual(got.Links, links) || len(got.Evidence) != 0 {
		t.Fatalf("links %v, evidence %v", got.Links, got.Evidence)
	}
	if len(got.History) != 1 || got.History[0].Type != repository.EventSubmitted || got.History[0].ActorEmail != "you@wso2.com" ||
		got.History[0].ActorName != "Sam Fernando" || !got.History[0].At.Equal(got.CreatedAt) {
		t.Fatalf("history = %+v", got.History)
	}

	gotHouse, err := s.ClaimByRequest(ctx, "you@wso2.com", house.ClientRequestID)
	if err != nil || gotHouse.ApproverKind != catalog.ApproverHouseOrPeopleOps || gotHouse.HouseID == nil || *gotHouse.HouseID != 3 ||
		gotHouse.HouseName != "Phoenix" || gotHouse.ApproverEmail != "" || gotHouse.ApproverName != "" {
		t.Fatalf("House claim = %+v, %v", gotHouse, err)
	}
	if hid := scalar[int](t, db, `SELECT house_id FROM rw_claims WHERE client_request_id = ? AND house_name IS NULL`, nameless.ClientRequestID); hid != 4 {
		t.Fatalf("nameless House id = %d", hid)
	}

	// A House on a non-House kind, or no House on a House kind, is refused by the schema, not stored.
	broken := newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-03")
	broken.Approver.House = &catalog.House{ID: 3, Name: "Phoenix"}
	if _, err := send(s, broken); err == nil {
		t.Fatal("a LEAD claim with a House was stored")
	}
}

// Claim numbers are RW- and the row's seq, four digits at least, in sending order and unique under parallel
// sends.
func TestClaimNumbers(t *testing.T) {
	db, s := openClaims(t)
	for _, want := range []string{"RW-0001", "RW-0002"} {
		c, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"))
		if err != nil || c.ClaimNo != want {
			t.Fatalf("claim = %+v, %v; want %s", c, err, want)
		}
	}
	many := make([]repository.NewClaim, 12)
	for i := range many {
		many[i] = newClaim(t, s, fmt.Sprintf("user%d@wso2.com", i), "external-certification", "2027-03-02")
	}
	out, errs := parallel(len(many), func(i int) (*repository.Claim, error) { return send(s, many[i]) })
	seen := map[string]bool{}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("parallel send %d: %v", i, err)
		}
		if !claims.ParseClaimNo(out[i].ClaimNo) || seen[out[i].ClaimNo] {
			t.Fatalf("claim number %q repeated or malformed", out[i].ClaimNo)
		}
		seen[out[i].ClaimNo] = true
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE claim_no IS NULL OR claim_no <> CONCAT('RW-', LPAD(seq, 4, '0'))`); n != 0 {
		t.Fatalf("%d claims whose number is not their seq", n)
	}
}

// GET /users/me/limits reads the quota: waiting and approved claims count, per year of the date completed,
// for every active activity with a limit, 0 where nothing was sent.
func TestLimitsEndpointCounts(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	for _, date := range []string{"2027-02-01", "2027-11-30", "2028-01-02"} {
		if _, err := send(s, newClaim(t, s, "you@wso2.com", "onboarding-buddy", date)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := send(s, newClaim(t, s, "other@wso2.com", "fire-marshal", "2027-02-01")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6) WHERE user_email = 'you@wso2.com' AND date_completed = '2027-02-01'`); err != nil {
		t.Fatal(err)
	}
	limits := func(email string, year int) []repository.Limit {
		t.Helper()
		got, err := s.Limits(ctx, email, year)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want2027 := []repository.Limit{
		{ActivityID: "house-role", MaxPerYear: 1, Used: 0},
		{ActivityID: "onboarding-buddy", MaxPerYear: 2, Used: 2},
		{ActivityID: "fire-marshal", MaxPerYear: 1, Used: 0},
	}
	if got := limits("you@wso2.com", 2027); !reflect.DeepEqual(got, want2027) {
		t.Fatalf("2027 = %+v, want %+v", got, want2027)
	}
	if got := limits("you@wso2.com", 2028); got[1].Used != 1 || got[0].Used != 0 || got[2].Used != 0 {
		t.Fatalf("2028 = %+v", got)
	}
	if got := limits("other@wso2.com", 2027); got[2].Used != 1 || got[1].Used != 0 {
		t.Fatalf("other user 2027 = %+v", got)
	}
	if got := limits("nobody@wso2.com", 2027); len(got) != 3 || got[0].Used+got[1].Used+got[2].Used != 0 {
		t.Fatalf("nobody = %+v", got)
	}

	// A retired limited activity is no longer listed.
	seed := claimSeed()
	seed.Activities = seed.Activities[:len(seed.Activities)-1] // drops fire-marshal
	if err := s.SyncCatalog(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if got := limits("you@wso2.com", 2027); len(got) != 2 || got[0].ActivityID != "house-role" || got[1].ActivityID != "onboarding-buddy" {
		t.Fatalf("after retiring fire-marshal = %+v", got)
	}
}

// sendAs sends a claim of activityID for email with a fresh request id and returns it.
func sendAs(t *testing.T, s *repository.Store, email, activityID, date string) *repository.Claim {
	t.Helper()
	c, err := send(s, newClaim(t, s, email, activityID, date))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func claimNos(items []repository.Claim) []string {
	out := make([]string, 0, len(items))
	for _, c := range items {
		out = append(out, c.ClaimNo)
	}
	return out
}

// GET /claims reads the caller's claims, newest first (by seq), a page at a time. counts has all four states
// and ignores the status filter; total is the size of the filtered list. Nobody else's claim is in any of it.
func TestListClaims(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	var mine []*repository.Claim
	for _, date := range []string{"2027-03-01", "2027-03-02", "2027-03-03", "2027-03-04", "2027-03-05"} {
		mine = append(mine, sendAs(t, s, "you@wso2.com", "external-certification", date))
		sendAs(t, s, "other@wso2.com", "external-certification", date) // interleaved: seq alone does not make a page
	}
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_by_name = 'Kamal Dias', decided_by_email = 'kamal@wso2.com', decided_at = NOW(6) WHERE id IN (?, ?)`, mine[0].ID, mine[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'REJECTED', decision_reason = 'Not job-related.', decided_at = UTC_TIMESTAMP(6) WHERE id = ?`, mine[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'WITHDRAWN' WHERE id = ?`, mine[3].ID); err != nil {
		t.Fatal(err)
	}
	// The mid-test update of an "other" claim must not leak into the caller's counts.
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6) WHERE user_email = 'other@wso2.com'`); err != nil {
		t.Fatal(err)
	}
	allNos := []string{mine[4].ClaimNo, mine[3].ClaimNo, mine[2].ClaimNo, mine[1].ClaimNo, mine[0].ClaimNo}
	allCounts := map[string]int{"WAITING": 1, "APPROVED": 2, "REJECTED": 1, "WITHDRAWN": 1}

	items, total, counts, err := s.ListClaims(ctx, "you@wso2.com", "", 50, 0)
	if err != nil || total != 5 || !reflect.DeepEqual(claimNos(items), allNos) || !reflect.DeepEqual(counts, allCounts) {
		t.Fatalf("all = %v total %d counts %v, %v; want %v 5 %v", claimNos(items), total, counts, err, allNos, allCounts)
	}
	// An item carries the claim's own fields, not its links, files or history.
	top := items[0]
	if top.ID != mine[4].ID || top.UserEmail != "you@wso2.com" || top.Status != "WAITING" || top.Coins != 10 || top.ActivityID != "external-certification" ||
		top.ActivityName != "External certification passed (job-related)" || top.CategoryName != "Learning" || top.SubcategoryName != "Certifications" ||
		top.ApproverKind != catalog.ApproverLead || top.ApproverName != "Nimal Perera" || top.WalletAddress != "0xAbC1" || top.Note != "Did it. 🎉" ||
		!top.DateCompleted.Equal(mine[4].DateCompleted) || top.CreatedAt.IsZero() || top.DecidedAt != nil || top.DecidedByEmail != "" {
		t.Fatalf("top item = %+v", top)
	}
	if top.Links != nil || top.Evidence != nil || top.History != nil {
		t.Fatalf("a list item read its parts: %+v", top)
	}
	if decided := items[3]; decided.Status != "APPROVED" || decided.DecidedByName != "Kamal Dias" || decided.DecidedByEmail != "kamal@wso2.com" || decided.DecidedAt == nil {
		t.Fatalf("decided item = %+v", decided)
	}
	if rejected := items[2]; rejected.Status != "REJECTED" || rejected.DecisionReason != "Not job-related." {
		t.Fatalf("rejected item = %+v", rejected)
	}

	// Paging: a page of two, the next, and past the end. Total and counts do not move.
	for _, tc := range []struct {
		limit, offset int
		want          []string
	}{
		{2, 0, allNos[:2]}, {2, 2, allNos[2:4]}, {2, 4, allNos[4:]}, {2, 5, []string{}}, {1, 4, allNos[4:]}, {50, 3, allNos[3:]},
		{2, 1<<32 + 1, []string{}}, // an offset past an INT must not wrap back onto a real page
	} {
		items, total, counts, err := s.ListClaims(ctx, "you@wso2.com", "", tc.limit, tc.offset)
		if err != nil || total != 5 || !reflect.DeepEqual(claimNos(items), tc.want) || !reflect.DeepEqual(counts, allCounts) {
			t.Errorf("limit %d offset %d: %v total %d counts %v, %v; want %v", tc.limit, tc.offset, claimNos(items), total, counts, err, tc.want)
		}
	}

	// A status filter narrows the items and the total, not the counts.
	for status, want := range map[string][]string{
		"WAITING":   {mine[4].ClaimNo},
		"APPROVED":  {mine[1].ClaimNo, mine[0].ClaimNo},
		"REJECTED":  {mine[2].ClaimNo},
		"WITHDRAWN": {mine[3].ClaimNo},
	} {
		items, total, counts, err := s.ListClaims(ctx, "you@wso2.com", status, 50, 0)
		if err != nil || total != len(want) || !reflect.DeepEqual(claimNos(items), want) || !reflect.DeepEqual(counts, allCounts) {
			t.Errorf("%s: %v total %d counts %v, %v; want %v", status, claimNos(items), total, counts, err, want)
		}
	}
	items, total, _, err = s.ListClaims(ctx, "you@wso2.com", "APPROVED", 1, 1)
	if err != nil || total != 2 || !reflect.DeepEqual(claimNos(items), []string{mine[0].ClaimNo}) {
		t.Errorf("APPROVED page 2 = %v total %d, %v", claimNos(items), total, err)
	}

	// Nobody with no claims gets an empty list (not nil) and zero counts for all four states.
	items, total, counts, err = s.ListClaims(ctx, "nobody@wso2.com", "", 50, 0)
	zero := map[string]int{"WAITING": 0, "APPROVED": 0, "REJECTED": 0, "WITHDRAWN": 0}
	if err != nil || total != 0 || len(items) != 0 || !reflect.DeepEqual(counts, zero) {
		t.Errorf("nobody = %v total %d counts %v, %v", claimNos(items), total, counts, err)
	}
	// Another user sees only their own five.
	if _, total, counts, _ := s.ListClaims(ctx, "other@wso2.com", "", 50, 0); total != 5 || counts["APPROVED"] != 5 || counts["WAITING"] != 0 {
		t.Errorf("other: total %d counts %v", total, counts)
	}
}

// The newest claim is the highest claim number, past RW-9999 too: seq is what orders the list, not the text of
// the number.
func TestListClaimsOrderPastFourDigits(t *testing.T) {
	db, s := openClaims(t)
	first := sendAs(t, s, "you@wso2.com", "external-certification", "2027-03-02")
	if _, err := db.Exec(`ALTER TABLE rw_claims AUTO_INCREMENT = 9999`); err != nil {
		t.Fatal(err)
	}
	nine := sendAs(t, s, "you@wso2.com", "external-certification", "2027-03-03")
	ten := sendAs(t, s, "you@wso2.com", "external-certification", "2027-03-04")
	if nine.ClaimNo != "RW-9999" || ten.ClaimNo != "RW-10000" {
		t.Fatalf("numbers %s %s", nine.ClaimNo, ten.ClaimNo)
	}
	items, _, _, err := s.ListClaims(context.Background(), "you@wso2.com", "", 50, 0)
	if want := []string{"RW-10000", "RW-9999", first.ClaimNo}; err != nil || !reflect.DeepEqual(claimNos(items), want) {
		t.Fatalf("order = %v, %v; want %v", claimNos(items), err, want)
	}
}

// GET /claims/{claimNo} reads one of the caller's claims with its links, files (with the blob path the read
// URL is signed from) and history. Someone else's claim and an unknown number are the same ErrNotFound.
func TestOtherUsersClaim404(t *testing.T) {
	_, s := openClaims(t)
	ctx := context.Background()
	f1, f2 := upload(1, "you@wso2.com"), upload(2, "you@wso2.com")
	for _, u := range []repository.Upload{f1, f2} {
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	n := newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02")
	sent, err := send(s, n, f1.ID, f2.ID)
	if err != nil {
		t.Fatal(err)
	}
	theirs := sendAs(t, s, "other@wso2.com", "external-certification", "2027-03-02")

	got, err := s.ClaimDetail(ctx, "you@wso2.com", sent.ClaimNo)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, sent) {
		t.Fatalf("detail\n%+v\nwant what the send returned\n%+v", got, sent)
	}
	if !reflect.DeepEqual(got.Links, links) || len(got.Evidence) != 2 || got.Evidence[0].BlobPath != f1.BlobPath || got.Evidence[1].BlobPath != f2.BlobPath ||
		got.Evidence[0].FileName != f1.FileName || len(got.History) != 1 || got.History[0].Type != repository.EventSubmitted || got.History[0].ActorName != "Sam Fernando" {
		t.Fatalf("parts = links %v, evidence %+v, history %+v", got.Links, got.Evidence, got.History)
	}

	for name, tc := range map[string]struct{ email, claimNo string }{
		"another user's":   {"you@wso2.com", theirs.ClaimNo},
		"the other's own":  {"other@wso2.com", sent.ClaimNo},
		"unknown":          {"you@wso2.com", "RW-0999"},
		"unknown, 5 digit": {"you@wso2.com", "RW-12345"},
		"nobody":           {"nobody@wso2.com", sent.ClaimNo},
		"no number":        {"you@wso2.com", ""},
	} {
		if c, err := s.ClaimDetail(ctx, tc.email, tc.claimNo); !errors.Is(err, repository.ErrNotFound) || c != nil {
			t.Errorf("%s: %+v, %v; want ErrNotFound", name, c, err)
		}
	}
	if c, err := s.ClaimDetail(ctx, "other@wso2.com", theirs.ClaimNo); err != nil || c.ID != theirs.ID {
		t.Errorf("the other user's own claim: %+v, %v", c, err)
	}
}
