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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
)

type fakeSubmitter struct {
	claim    *repository.Claim
	replayed bool
	err      error
	got      []submit.Request
	user     *reqctx.User
}

func (f *fakeSubmitter) Submit(_ context.Context, u *reqctx.User, r submit.Request) (*repository.Claim, bool, error) {
	f.got = append(f.got, r)
	f.user = u
	return f.claim, f.replayed, f.err
}

// fakeStore is the claim store of the handler: the limits, the list and the one claim. err is what every method
// answers with.
type fakeStore struct {
	rows  []repository.Limit
	err   error
	asked []string

	items  []repository.Claim
	total  int
	counts map[string]int
	detail *repository.Claim
	lists  []listCall
	reads  []string // "email claimNo"

	withdrawn *repository.Claim
	withdraws []string // "email|claimNo|actorName"
}

type listCall struct {
	email, status string
	limit, offset int
}

func (f *fakeStore) Limits(_ context.Context, email string, year int) ([]repository.Limit, error) {
	f.asked = append(f.asked, fmt.Sprintf("%s %d", email, year))
	return f.rows, f.err
}

func (f *fakeStore) ListClaims(_ context.Context, email, status string, limit, offset int) ([]repository.Claim, int, map[string]int, error) {
	f.lists = append(f.lists, listCall{email, status, limit, offset})
	return f.items, f.total, f.counts, f.err
}

func (f *fakeStore) ClaimDetail(_ context.Context, email, claimNo string) (*repository.Claim, error) {
	f.reads = append(f.reads, email+" "+claimNo)
	return f.detail, f.err
}

func (f *fakeStore) WithdrawClaim(_ context.Context, email, claimNo, actorName string) (*repository.Claim, error) {
	f.withdraws = append(f.withdraws, email+"|"+claimNo+"|"+actorName)
	if f.err != nil {
		return nil, f.err
	}
	return f.withdrawn, nil
}

// fakeSigner is the evidence storage's read URLs: it answers with a URL that shows what it was asked to sign,
// or nil like storage that is off.
type fakeSigner struct {
	off   bool
	calls []string
}

func (f *fakeSigner) ReadURL(_ context.Context, path, fileName string, ttl time.Duration) *string {
	f.calls = append(f.calls, fmt.Sprintf("%s|%s|%s", path, fileName, ttl))
	if f.off {
		return nil
	}
	u := "https://blob.example/" + path + "?sig=abc"
	return &u
}

// noURLs is storage that is off: every read URL is nil.
func noURLs() *fakeSigner { return &fakeSigner{off: true} }

const sendBody = `{"clientRequestId":"6f1c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11","activityId":"external-certification",
	"dateCompleted":"2027-03-02","note":"Passed.","walletAddress":"0xAbC1","evidenceIds":["0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11"],
	"links":["https://www.credly.com/badges/3f2a"],"organizerEmail":null,"eventName":null}`

var sentAt = time.Date(2027, 3, 3, 3, 35, 0, 0, time.UTC)

func leadClaim() *repository.Claim {
	return &repository.Claim{
		ID: "0192f3c4-0000-7000-8000-000000000001", ClaimNo: "RW-0012", UserEmail: "you@wso2.com", Status: claims.StatusWaiting,
		ActivityID: "external-certification", ActivityName: "External certification passed (job-related)",
		CategoryName: "Learning", SubcategoryName: "Certifications", Coins: 10,
		DateCompleted: time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC), Note: "Passed.", WalletAddress: "0xAbC1",
		ApproverKind: catalog.ApproverLead, ApproverEmail: "lead@wso2.com", ApproverName: "Nimal Perera",
		Version: 1, CreatedAt: sentAt, UpdatedAt: sentAt,
		Links: []string{"https://www.credly.com/badges/3f2a"},
		Evidence: []repository.Upload{{ID: "0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11", OwnerEmail: "you@wso2.com",
			BlobPath: "claims/2027/03/0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11.pdf", FileName: "aws-certificate.pdf",
			ContentType: "application/pdf", SizeBytes: 319488}},
		History: []repository.Event{{Type: repository.EventSubmitted, ActorEmail: "you@wso2.com", ActorName: "Sam Fernando", At: sentAt}},
	}
}

func decodeString[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

func strPtr(s string) *string { return &s }

func send(h *ClaimsHandler, body string) (int, string) {
	rec := do(testRouter(employee, http.MethodPost, "/claims", h.Create), http.MethodPost, "/claims", body)
	return rec.Code, rec.Body.String()
}

// Every refusal of backend-spec §6.1 that sending can give, with its status and errorCode. 201 for a new
// claim, 200 for a replay.
func TestCreateClaimStatusMapping(t *testing.T) {
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'you@wso2.com-x' for key 'rw_claims.uq_claims_request'"}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"date":             {&claims.Error{Code: claims.CodeDateBeforeLaunch, Message: "Pick a date on or after 2027-01-01."}, 400, "date_before_launch"},
		"note":             {&claims.Error{Code: claims.CodeNoteTooLong, Message: "Keep the note short."}, 400, "note_too_long"},
		"not claimable":    {&claims.Error{Code: submit.CodeActivityNotClaimable, Message: "x"}, 400, "activity_not_claimable"},
		"organizer":        {&claims.Error{Code: submit.CodeOrganizerNotFound, Message: "x"}, 400, "organizer_not_found"},
		"organizer report": {&claims.Error{Code: submit.CodeOrganizerReportsToYou, Message: "x"}, 400, "organizer_reports_to_you"},
		"malformed field":  {&submit.InvalidError{Message: "clientRequestId must be a UUID."}, 400, ""},
		"unknown activity": {submit.ErrUnknownActivity, 400, ""},
		"evidence":         {repository.ErrEvidenceNotUsable, 400, "evidence_not_usable"},
		"not active":       {submit.ErrNotActive, 403, "not_active_employee"},
		"wallet not owned": {submit.ErrWalletNotOwned, 403, "wallet_not_owned"},
		"limit":            {repository.ErrLimitReached, 409, "limit_reached"},
		"waiting cap":      {repository.ErrWaitingLimitReached{Max: 20}, 409, "waiting_limit_reached"},
		"event claimed":    {repository.ErrEventClaimed{ClaimNo: "RW-0009"}, 409, "event_already_claimed"},
		"no wallet":        {submit.ErrNoWallet, 409, "no_wallet"},
		"no lead":          {submit.ErrNoLead, 409, "no_lead"},
		"inactive":         {repository.ErrActivityInactive, 409, "activity_inactive"},
		"hr down":          {fmt.Errorf("%w: %w", submit.ErrHRUnavailable, errors.New("dial tcp: refused")), 503, "hr_unavailable"},
		"coins down":       {fmt.Errorf("%w: %w", submit.ErrCoinsUnavailable, errors.New("timeout")), 503, "coins_unavailable"},
		"claimant busy":    {fmt.Errorf("insert: %w", repository.ErrClaimantBusy), 503, "claim_busy"},
		"database":         {fmt.Errorf("insert: %w", dup), 500, ""},
	} {
		h := NewClaimsHandler(&fakeSubmitter{err: tc.err}, &fakeStore{}, noURLs())
		status, body := send(h, sendBody)
		got := decodeString[errorBody](t, body)
		if status != tc.status || got.ErrorCode != tc.code || got.Message == "" {
			t.Errorf("%s: %d %s, want %d %q", name, status, body, tc.status, tc.code)
		}
		if strings.Contains(body, "wso2.com") {
			t.Errorf("%s: the answer holds an email: %s", name, body)
		}
	}
	// The hackathon refusal names the earlier claim, as the form shows the server's message.
	h := NewClaimsHandler(&fakeSubmitter{err: repository.ErrEventClaimed{ClaimNo: "RW-0009"}}, &fakeStore{}, noURLs())
	if _, body := send(h, sendBody); !strings.Contains(body, `"message":"You already claimed this hackathon in RW-0009."`) {
		t.Errorf("event_already_claimed body = %s", body)
	}
	// A send that could not get its sender's lock in time stored nothing, so its message says a retry is safe.
	h = NewClaimsHandler(&fakeSubmitter{err: fmt.Errorf("insert: %w", repository.ErrClaimantBusy)}, &fakeStore{}, noURLs())
	if _, body := send(h, sendBody); decodeString[errorBody](t, body).Message != "Another claim of yours is still being sent. Try again in a moment." {
		t.Errorf("claim_busy body = %s", body)
	}
	// The waiting cap's refusal names the cap the store counted against (REWARDS_MAX_WAITING_CLAIMS), however the
	// service wrapped it, and says what to do about it.
	for _, limit := range []int{1, 20} {
		h = NewClaimsHandler(&fakeSubmitter{err: fmt.Errorf("insert: %w", repository.ErrWaitingLimitReached{Max: limit})}, &fakeStore{}, noURLs())
		want := fmt.Sprintf("You have %d claims waiting for a decision. Withdraw one or wait for a decision, then send this claim.", limit)
		if status, body := send(h, sendBody); status != http.StatusConflict || decodeString[errorBody](t, body).Message != want {
			t.Errorf("waiting cap %d: %d %s, want 409 %q", limit, status, body, want)
		}
	}
	// The no-lead refusal tells the employee what to do about it.
	h = NewClaimsHandler(&fakeSubmitter{err: fmt.Errorf("lead: %w", submit.ErrNoLead)}, &fakeStore{}, noURLs())
	_, body := send(h, sendBody)
	if got := decodeString[errorBody](t, body); got.Message !=
		"HR has no lead on your record, so no one can approve this claim. Ask People Operations to add your lead, then send it again." {
		t.Errorf("no_lead body = %s", body)
	}
	if strings.Contains(logs.String(), "wso2.com") {
		t.Errorf("log holds an email:\n%s", logs)
	}

	for name, tc := range map[string]struct {
		replayed bool
		status   int
	}{"new": {false, http.StatusCreated}, "replay": {true, http.StatusOK}} {
		sub := &fakeSubmitter{claim: leadClaim(), replayed: tc.replayed}
		status, body := send(NewClaimsHandler(sub, &fakeStore{}, noURLs()), sendBody)
		if status != tc.status || !strings.Contains(body, `"claimNo":"RW-0012"`) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
}

// The body is decoded strictly and handed over as sent; the caller comes from the token.
func TestCreateClaimRequest(t *testing.T) {
	sub := &fakeSubmitter{claim: leadClaim()}
	h := NewClaimsHandler(sub, &fakeStore{}, noURLs())
	if status, body := send(h, sendBody); status != http.StatusCreated {
		t.Fatalf("send = %d %s", status, body)
	}
	want := submit.Request{
		ClientRequestID: "6f1c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11", ActivityID: "external-certification", DateCompleted: "2027-03-02",
		Note: "Passed.", WalletAddress: "0xAbC1", EvidenceIDs: []string{"0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11"},
		Links: []string{"https://www.credly.com/badges/3f2a"},
	}
	if len(sub.got) != 1 || !reflect.DeepEqual(sub.got[0], want) || sub.user != employee {
		t.Fatalf("submitted %+v as %+v", sub.got, sub.user)
	}
	for name, body := range map[string]string{
		"unknown field": `{"clientRequestId":"6f1c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11","coins":99}`,
		"wrong type":    `{"clientRequestId":"6f1c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11","links":"https://x"}`,
		"not json":      `{"clientRequestId":`,
		"two values":    `{} {}`,
	} {
		sub := &fakeSubmitter{claim: leadClaim()}
		if status, resp := send(NewClaimsHandler(sub, &fakeStore{}, noURLs()), body); status != http.StatusBadRequest || len(sub.got) != 0 {
			t.Errorf("%s: %d %s, %d submits", name, status, resp, len(sub.got))
		}
	}
}

type claimBody struct {
	ClaimNo  string `json:"claimNo"`
	Status   string `json:"status"`
	Activity struct {
		ID, Name, Category, Subcategory string
	} `json:"activity"`
	Coins         int     `json:"coins"`
	DateCompleted string  `json:"dateCompleted"`
	Note          string  `json:"note"`
	WalletAddress string  `json:"walletAddress"`
	EventName     *string `json:"eventName"`
	Approver      struct {
		Kind  string  `json:"kind"`
		Name  *string `json:"name"`
		House *string `json:"house"`
	} `json:"approver"`
	Decision *struct {
		Outcome string    `json:"outcome"`
		Reason  *string   `json:"reason"`
		ByName  *string   `json:"byName"`
		At      time.Time `json:"at"`
	} `json:"decision"`
	Evidence []struct {
		ID          string  `json:"id"`
		FileName    string  `json:"fileName"`
		SizeBytes   int64   `json:"sizeBytes"`
		ContentType string  `json:"contentType"`
		URL         *string `json:"url"`
	} `json:"evidence"`
	Links   []string `json:"links"`
	History []struct {
		Type string    `json:"type"`
		At   time.Time `json:"at"`
		By   string    `json:"by"`
	} `json:"history"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// The 201 body is the Claim of backend-spec §6.3. It never carries the approver's email, a blob path or a
// read URL (URLs come only with GET /claims/{claimNo}).
func TestCreateClaimShape(t *testing.T) {
	status, raw := send(NewClaimsHandler(&fakeSubmitter{claim: leadClaim()}, &fakeStore{}, noURLs()), sendBody)
	if status != http.StatusCreated {
		t.Fatalf("send = %d %s", status, raw)
	}
	for _, leak := range []string{"lead@wso2.com", "you@wso2.com", "claims/2027", "blob", "approverEmail", "0192f3c4-0000"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the body holds %q: %s", leak, raw)
		}
	}
	for _, key := range []string{`"eventName":null`, `"decision":null`, `"payment":null`, `"house":null`, `"url":null`} {
		if !strings.Contains(raw, key) {
			t.Errorf("the body lacks %s: %s", key, raw)
		}
	}
	got := decodeString[claimBody](t, raw)
	if got.ClaimNo != "RW-0012" || got.Status != "WAITING" || got.Coins != 10 || got.DateCompleted != "2027-03-02" ||
		got.Note != "Passed." || got.WalletAddress != "0xAbC1" || got.Activity.ID != "external-certification" ||
		got.Activity.Name != "External certification passed (job-related)" || got.Activity.Category != "Learning" ||
		got.Activity.Subcategory != "Certifications" || got.Approver.Kind != "LEAD" || got.Approver.Name == nil ||
		*got.Approver.Name != "Nimal Perera" || !got.CreatedAt.Equal(sentAt) || !got.UpdatedAt.Equal(sentAt) {
		t.Fatalf("claim = %+v", got)
	}
	if len(got.Evidence) != 1 || got.Evidence[0].FileName != "aws-certificate.pdf" || got.Evidence[0].SizeBytes != 319488 ||
		got.Evidence[0].ContentType != "application/pdf" || got.Evidence[0].ID != "0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11" ||
		got.Evidence[0].URL != nil {
		t.Fatalf("evidence = %+v", got.Evidence)
	}
	if !reflect.DeepEqual(got.Links, []string{"https://www.credly.com/badges/3f2a"}) {
		t.Fatalf("links = %v", got.Links)
	}
	if len(got.History) != 1 || got.History[0].Type != "SUBMITTED" || got.History[0].By != "you" || !got.History[0].At.Equal(sentAt) {
		t.Fatalf("history = %+v", got.History)
	}

	// A House claim shows the House name and no person; an organizer claim the organizer's name; People
	// Operations neither. A claim with no links or files still has both arrays.
	for kind, tc := range map[catalog.Approver]struct {
		c           func(*repository.Claim)
		name, house *string
	}{
		catalog.ApproverHouseOrPeopleOps: {func(c *repository.Claim) {
			id := 3
			c.ApproverEmail, c.ApproverName, c.HouseID, c.HouseName = "", "", &id, "Phoenix"
		}, nil, strPtr("Phoenix")},
		catalog.ApproverOrganizer: {func(c *repository.Claim) { c.ApproverEmail, c.ApproverName = "amaya@wso2.com", "Amaya Silva" },
			strPtr("Amaya Silva"), nil},
		catalog.ApproverPeopleOps: {func(c *repository.Claim) { c.ApproverEmail, c.ApproverName = "", "" }, nil, nil},
	} {
		c := leadClaim()
		c.ApproverKind = kind
		c.Links, c.Evidence = nil, nil
		tc.c(c)
		_, raw := send(NewClaimsHandler(&fakeSubmitter{claim: c}, &fakeStore{}, noURLs()), sendBody)
		got := decodeString[claimBody](t, raw)
		if got.Approver.Kind != string(kind) || !reflect.DeepEqual(got.Approver.Name, tc.name) || !reflect.DeepEqual(got.Approver.House, tc.house) {
			t.Errorf("%s: approver = %+v", kind, got.Approver)
		}
		if !strings.Contains(raw, `"links":[]`) || !strings.Contains(raw, `"evidence":[]`) || strings.Contains(raw, "amaya@") {
			t.Errorf("%s: body = %s", kind, raw)
		}
	}

	// A hackathon claim carries its name as typed; a decided claim its decision, by the decider's name.
	c := leadClaim()
	c.EventName = "WSO2 Hackathon, 2027"
	c.Status, c.DecisionReason, c.DecidedByName = claims.StatusRejected, "Not job-related.", "Kamal Dias"
	decided := sentAt.Add(time.Hour)
	c.DecidedAt = &decided
	c.History = append(c.History, repository.Event{Type: repository.EventRejected, ActorEmail: "po@wso2.com", ActorName: "Kamal Dias", At: decided})
	_, raw = send(NewClaimsHandler(&fakeSubmitter{claim: c}, &fakeStore{}, noURLs()), sendBody)
	got = decodeString[claimBody](t, raw)
	if got.EventName == nil || *got.EventName != "WSO2 Hackathon, 2027" || got.Decision == nil || got.Decision.Outcome != "REJECTED" ||
		got.Decision.Reason == nil || *got.Decision.Reason != "Not job-related." || got.Decision.ByName == nil ||
		*got.Decision.ByName != "Kamal Dias" || !got.Decision.At.Equal(decided) || len(got.History) != 2 || got.History[1].By != "Kamal Dias" {
		t.Fatalf("decided claim = %s", raw)
	}
	if strings.Contains(raw, "po@wso2.com") {
		t.Fatalf("the decider's email is in the body: %s", raw)
	}
}

// GET /users/me/limits: every active limited activity for the caller and a year, the current UTC year by
// default. A year that is not a number from 2000 to 2100 is 400 and never reaches the database.
func TestLimits(t *testing.T) {
	rows := []repository.Limit{{ActivityID: "house-role", MaxPerYear: 1, Used: 1}, {ActivityID: "onboarding-buddy", MaxPerYear: 2, Used: 0}}
	store := &fakeStore{rows: rows}
	h := NewClaimsHandler(&fakeSubmitter{}, store, noURLs())
	h.now = func() time.Time { return time.Date(2027, 12, 31, 23, 30, 0, 0, time.FixedZone("UTC-5", -5*60*60)) } // 2028 in UTC
	r := testRouter(employee, http.MethodGet, "/users/me/limits", h.Limits)

	rec := do(r, http.MethodGet, "/users/me/limits", "")
	if rec.Code != http.StatusOK || rec.Body.String() != `[{"activityId":"house-role","maxPerYear":1,"used":1},{"activityId":"onboarding-buddy","maxPerYear":2,"used":0}]` {
		t.Fatalf("limits = %d %s", rec.Code, rec.Body)
	}
	if rec = do(r, http.MethodGet, "/users/me/limits?year=2027", ""); rec.Code != http.StatusOK {
		t.Fatalf("year=2027: %d %s", rec.Code, rec.Body)
	}
	if want := []string{"you@wso2.com 2028", "you@wso2.com 2027"}; !reflect.DeepEqual(store.asked, want) {
		t.Fatalf("asked %v, want %v", store.asked, want)
	}
	for _, q := range []string{"year=", "year=twenty", "year=1999", "year=2101", "year=2027.5", "year=-2027"} {
		store.asked = nil
		if rec := do(r, http.MethodGet, "/users/me/limits?"+q, ""); rec.Code != http.StatusBadRequest || len(store.asked) != 0 {
			t.Errorf("%s: %d %s, store asked %v", q, rec.Code, rec.Body, store.asked)
		}
	}
	empty := NewClaimsHandler(&fakeSubmitter{}, &fakeStore{}, noURLs())
	if rec := do(testRouter(employee, http.MethodGet, "/users/me/limits", empty.Limits), http.MethodGet, "/users/me/limits", ""); rec.Body.String() != "[]" {
		t.Fatalf("no limits = %s, want []", rec.Body)
	}
	failing := NewClaimsHandler(&fakeSubmitter{}, &fakeStore{err: errors.New("db down")}, noURLs())
	if rec := do(testRouter(employee, http.MethodGet, "/users/me/limits", failing.Limits), http.MethodGet, "/users/me/limits", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("db down = %d", rec.Code)
	}
}

// --- reading claims: GET /claims and GET /claims/{claimNo} ---

func getClaims(h *ClaimsHandler, query string) *httptest.ResponseRecorder {
	return do(testRouter(employee, http.MethodGet, "/claims", h.List), http.MethodGet, "/claims"+query, "")
}

func getClaim(h *ClaimsHandler, claimNo string) *httptest.ResponseRecorder {
	return do(testRouter(employee, http.MethodGet, "/claims/:claimNo", h.Get), http.MethodGet, "/claims/"+claimNo, "")
}

// rejectedClaim is a decided claim of someone else's lead: a rejection with its reason, the decider's name and
// the two events of its history.
func rejectedClaim() *repository.Claim {
	c := leadClaim()
	c.ClaimNo, c.Status = "RW-0013", claims.StatusRejected
	c.DecisionReason, c.DecidedByName = "Not job-related.", "Kamal Dias"
	decided := sentAt.Add(time.Hour)
	c.DecidedAt = &decided
	c.UpdatedAt = decided
	c.History = append(c.History, repository.Event{Type: repository.EventRejected, ActorEmail: "po@wso2.com", ActorName: "Kamal Dias", At: decided})
	return c
}

type listBody struct {
	Items  []map[string]json.RawMessage `json:"items"`
	Total  int                          `json:"total"`
	Counts map[string]int               `json:"counts"`
}

// The list is {items, total, counts}. An item is the Claim without note, evidence, links and history: the
// keys are absent, not empty, whatever the store read. No read URL, no email, no blob path and no internal id
// is in it. counts always names all four states.
func TestListShape(t *testing.T) {
	logs := captureLogs(t)
	waiting, rejected := leadClaim(), rejectedClaim()
	store := &fakeStore{items: []repository.Claim{*rejected, *waiting}, total: 2,
		counts: map[string]int{claims.StatusWaiting: 1, claims.StatusRejected: 1}} // the store leaves two states out
	signer := &fakeSigner{}
	rec := getClaims(NewClaimsHandler(&fakeSubmitter{}, store, signer), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	raw := rec.Body.String()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	for _, leak := range []string{"lead@wso2.com", "you@wso2.com", "po@wso2.com", "claims/2027", "blob", "approverEmail", "0192f3c4-0000", "sig=", `"url"`, "Passed.", "aws-certificate", "credly"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the list holds %q: %s", leak, raw)
		}
	}
	if len(signer.calls) != 0 {
		t.Errorf("the list signed %v", signer.calls)
	}
	body := decodeString[listBody](t, raw)
	if body.Total != 2 || len(body.Items) != 2 {
		t.Fatalf("list = %s", raw)
	}
	wantCounts := map[string]int{"WAITING": 1, "APPROVED": 0, "REJECTED": 1, "WITHDRAWN": 0}
	if !reflect.DeepEqual(body.Counts, wantCounts) {
		t.Errorf("counts = %v, want %v", body.Counts, wantCounts)
	}
	for i, item := range body.Items {
		for _, absent := range []string{"note", "evidence", "links", "history", "evidenceDeletedAt"} {
			if _, ok := item[absent]; ok {
				t.Errorf("item %d has %q: %s", i, absent, raw)
			}
		}
		for _, present := range []string{"claimNo", "status", "activity", "coins", "dateCompleted", "walletAddress", "approver", "eventName", "decision", "payment", "createdAt", "updatedAt"} {
			if _, ok := item[present]; !ok {
				t.Errorf("item %d lacks %q: %s", i, present, raw)
			}
		}
	}
	// The items keep the store's order (newest first) and render as the Claim does.
	first := decodeString[claimBody](t, string(mustMarshal(t, body.Items[0])))
	if first.ClaimNo != "RW-0013" || first.Status != "REJECTED" || first.Decision == nil || first.Decision.Outcome != "REJECTED" ||
		first.Decision.Reason == nil || *first.Decision.Reason != "Not job-related." || *first.Decision.ByName != "Kamal Dias" ||
		first.Coins != 10 || first.DateCompleted != "2027-03-02" || first.WalletAddress != "0xAbC1" || *first.Approver.Name != "Nimal Perera" ||
		first.Activity.Name != "External certification passed (job-related)" || !first.UpdatedAt.Equal(sentAt.Add(time.Hour)) {
		t.Errorf("first item = %+v", first)
	}
	if second := decodeString[claimBody](t, string(mustMarshal(t, body.Items[1]))); second.ClaimNo != "RW-0012" || second.Decision != nil {
		t.Errorf("second item = %+v", second)
	}
	// A House claim shows its House, a hackathon its name.
	house := leadClaim()
	id := 3
	house.ApproverKind, house.ApproverEmail, house.ApproverName, house.HouseID, house.HouseName = catalog.ApproverHouseOrPeopleOps, "", "", &id, "Phoenix"
	house.EventName = "WSO2 Hackathon, 2027"
	rec = getClaims(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{items: []repository.Claim{*house}, total: 1}, noURLs()), "")
	got := decodeString[listBody](t, rec.Body.String())
	one := decodeString[claimBody](t, string(mustMarshal(t, got.Items[0])))
	if one.Approver.House == nil || *one.Approver.House != "Phoenix" || one.EventName == nil || *one.EventName != "WSO2 Hackathon, 2027" {
		t.Errorf("House claim = %+v", one)
	}
	if strings.Contains(logs.String(), "wso2.com") {
		t.Errorf("log holds an email:\n%s", logs)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// With nothing sent the list is an empty array, not null, and counts are all zero.
func TestListEmpty(t *testing.T) {
	rec := getClaims(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{}, noURLs()), "")
	if want := `{"items":[],"total":0,"counts":{"WAITING":0,"APPROVED":0,"REJECTED":0,"WITHDRAWN":0}}`; rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("empty list = %d %s, want %s", rec.Code, rec.Body, want)
	}
}

// status takes the four states in either case; limit and offset are the shared paging. Anything else is 400
// and never reaches the store.
func TestListQuery(t *testing.T) {
	for query, want := range map[string]listCall{
		"":                                     {"you@wso2.com", "", 50, 0},
		"?status=WAITING":                      {"you@wso2.com", "WAITING", 50, 0},
		"?status=waiting":                      {"you@wso2.com", "WAITING", 50, 0},
		"?status=Approved&limit=10":            {"you@wso2.com", "APPROVED", 10, 0},
		"?status=REJECTED&limit=100&offset=20": {"you@wso2.com", "REJECTED", 100, 20},
		"?status=withdrawn&offset=3":           {"you@wso2.com", "WITHDRAWN", 50, 3},
		"?status=":                             {"you@wso2.com", "", 50, 0},
		"?limit=1&offset=0":                    {"you@wso2.com", "", 1, 0},
	} {
		store := &fakeStore{}
		if rec := getClaims(NewClaimsHandler(&fakeSubmitter{}, store, noURLs()), query); rec.Code != http.StatusOK {
			t.Errorf("%q: %d %s", query, rec.Code, rec.Body)
			continue
		}
		if !reflect.DeepEqual(store.lists, []listCall{want}) {
			t.Errorf("%q: store asked %+v, want %+v", query, store.lists, want)
		}
	}
	for _, query := range []string{
		"?status=DONE", "?status=PAID", "?status=WAITING,APPROVED", "?status=%20WAITING", "?status=0", "?status=null",
		"?limit=0", "?limit=101", "?limit=x", "?limit=-1", "?offset=-1", "?offset=x", "?status=WAITING&limit=0",
	} {
		store := &fakeStore{}
		rec := getClaims(NewClaimsHandler(&fakeSubmitter{}, store, noURLs()), query)
		body := decodeString[errorBody](t, rec.Body.String())
		if rec.Code != http.StatusBadRequest || body.Message == "" || body.ErrorCode != "" || len(store.lists) != 0 {
			t.Errorf("%q: %d %s, store asked %+v", query, rec.Code, rec.Body, store.lists)
		}
	}
}

// A store failure is the fixed 500; the error text (which can quote an email) goes nowhere.
func TestListAndGetStoreFailure(t *testing.T) {
	logs := captureLogs(t)
	boom := fmt.Errorf("read: %w", &mysql.MySQLError{Number: 1146, Message: "Table 'you@wso2.com.rw_claims' doesn't exist"})
	h := NewClaimsHandler(&fakeSubmitter{}, &fakeStore{err: boom}, noURLs())
	for name, rec := range map[string]*httptest.ResponseRecorder{"list": getClaims(h, ""), "get": getClaim(h, "RW-0012")} {
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), ErrMsgInternal) || strings.Contains(rec.Body.String(), "wso2.com") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if strings.Contains(logs.String(), "wso2.com") || !strings.Contains(logs.String(), "1146") {
		t.Errorf("log = %s", logs)
	}
}

// {claimNo} is checked before any store call: RW- and at least four ASCII digits, nothing else (review
// focus 5).
func TestClaimNoParam(t *testing.T) {
	for _, claimNo := range []string{
		"rw-0012", "RW-12x", "RW-123", "RW-", "0012", "RW0012", "RW-0012-1", "RW-00%2012", "RW--0012", "XX-0012",
		"RW-0012%0A", // a trailing newline
		"RW-%EF%BC%90%EF%BC%90%EF%BC%91%EF%BC%92", // full-width digits
		"0192f3a4-5b6c-7d8e-9f01-23456789abcd",
	} {
		store, signer := &fakeStore{detail: leadClaim()}, &fakeSigner{}
		rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, store, signer), claimNo)
		body := decodeString[errorBody](t, rec.Body.String())
		if rec.Code != http.StatusBadRequest || body.Message == "" || body.ErrorCode != "" || len(store.reads) != 0 || len(signer.calls) != 0 {
			t.Errorf("%q: %d %s, store asked %v", claimNo, rec.Code, rec.Body, store.reads)
		}
	}
	for _, claimNo := range []string{"RW-0012", "RW-10000", "RW-000012"} {
		store := &fakeStore{detail: leadClaim()}
		if rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, store, noURLs()), claimNo); rec.Code != http.StatusOK || !reflect.DeepEqual(store.reads, []string{"you@wso2.com " + claimNo}) {
			t.Errorf("%q: %d %s, store asked %v", claimNo, rec.Code, rec.Body, store.reads)
		}
	}
}

// The detail is the full Claim: the note, links, history and every file with a 15-minute read URL. The
// approver has a kind, a name and a House, never an email. The caller's own events read "you".
func TestGetShape(t *testing.T) {
	logs := captureLogs(t)
	c := rejectedClaim()
	c.Evidence = append(c.Evidence, repository.Upload{ID: "7e1a0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b22", OwnerEmail: "you@wso2.com",
		BlobPath: "claims/2027/03/7e1a0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b22.png", FileName: "badge.png", ContentType: "image/png", SizeBytes: 2048})
	c.EventName = "WSO2 Hackathon, 2027"
	store, signer := &fakeStore{detail: c}, &fakeSigner{}
	rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, store, signer), "RW-0013")
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	raw := rec.Body.String()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if !reflect.DeepEqual(store.reads, []string{"you@wso2.com RW-0013"}) {
		t.Errorf("store asked %v", store.reads)
	}
	for _, leak := range []string{"lead@wso2.com", "you@wso2.com", "po@wso2.com", "approverEmail", "blobPath", "BlobPath", "0192f3c4-0000"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the body holds %q: %s", leak, raw)
		}
	}
	// Each file is signed on its own for 15 minutes, in stored order, with its own name.
	wantCalls := []string{
		"claims/2027/03/0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11.pdf|aws-certificate.pdf|15m0s",
		"claims/2027/03/7e1a0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b22.png|badge.png|15m0s",
	}
	if !reflect.DeepEqual(signer.calls, wantCalls) {
		t.Errorf("signed %v, want %v", signer.calls, wantCalls)
	}
	got := decodeString[claimBody](t, raw)
	if got.ClaimNo != "RW-0013" || got.Status != "REJECTED" || got.Note != "Passed." || got.EventName == nil || *got.EventName != "WSO2 Hackathon, 2027" ||
		got.Decision == nil || got.Decision.Outcome != "REJECTED" || *got.Decision.ByName != "Kamal Dias" || *got.Decision.Reason != "Not job-related." {
		t.Fatalf("claim = %+v", got)
	}
	if len(got.Evidence) != 2 || got.Evidence[0].URL == nil || *got.Evidence[0].URL != "https://blob.example/claims/2027/03/0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11.pdf?sig=abc" ||
		got.Evidence[1].URL == nil || *got.Evidence[1].URL != "https://blob.example/claims/2027/03/7e1a0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b22.png?sig=abc" ||
		got.Evidence[0].FileName != "aws-certificate.pdf" || got.Evidence[1].ContentType != "image/png" || got.Evidence[1].SizeBytes != 2048 {
		t.Fatalf("evidence = %+v", got.Evidence)
	}
	if !reflect.DeepEqual(got.Links, []string{"https://www.credly.com/badges/3f2a"}) {
		t.Errorf("links = %v", got.Links)
	}
	if len(got.History) != 2 || got.History[0].By != "you" || got.History[1].By != "Kamal Dias" || got.History[1].Type != "REJECTED" {
		t.Errorf("history = %+v", got.History)
	}
	top := decodeString[map[string]json.RawMessage](t, raw)
	approver := decodeString[map[string]json.RawMessage](t, string(top["approver"]))
	if len(approver) != 3 {
		t.Errorf("approver keys = %v, want kind, name, house", approver)
	}

	// A House claim names the House and no person.
	house := leadClaim()
	id := 3
	house.ApproverKind, house.ApproverEmail, house.ApproverName, house.HouseID, house.HouseName = catalog.ApproverHouseOrPeopleOps, "", "", &id, "Phoenix"
	rec = getClaim(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{detail: house}, &fakeSigner{}), "RW-0012")
	if one := decodeString[claimBody](t, rec.Body.String()); one.Approver.Kind != "HOUSE_OR_PEOPLE_OPS" || one.Approver.House == nil || *one.Approver.House != "Phoenix" || one.Approver.Name != nil {
		t.Errorf("House claim approver = %+v", one.Approver)
	}
	if strings.Contains(logs.String(), "wso2.com") || strings.Contains(logs.String(), "sig=") {
		t.Errorf("log holds an email or a URL:\n%s", logs)
	}
}

// With storage off (or no signing key) a file is listed with url null, and the claim is still served.
func TestGetStorageOff(t *testing.T) {
	signer := noURLs()
	rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{detail: leadClaim()}, signer), "RW-0012")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"url":null`) || strings.Contains(rec.Body.String(), "https://blob") {
		t.Fatalf("storage off: %d %s", rec.Code, rec.Body)
	}
	if got := decodeString[claimBody](t, rec.Body.String()); len(got.Evidence) != 1 || got.Evidence[0].URL != nil || got.Evidence[0].FileName != "aws-certificate.pdf" {
		t.Fatalf("evidence = %+v", got.Evidence)
	}
	if len(signer.calls) != 1 {
		t.Errorf("signed %v, want one try", signer.calls)
	}
	// A claim of links only has no files to sign.
	c := leadClaim()
	c.Evidence = nil
	signer = &fakeSigner{}
	rec = getClaim(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{detail: c}, signer), "RW-0012")
	if !strings.Contains(rec.Body.String(), `"evidence":[]`) || len(signer.calls) != 0 {
		t.Errorf("links only: %s, signed %v", rec.Body, signer.calls)
	}
}

// A claim whose files the retention deleted says so: evidenceDeletedAt is the time, the file list is empty (nothing to
// sign) and the history ends with EVIDENCE_DELETED, by nobody. A claim whose files were not deleted carries
// evidenceDeletedAt as null, never left out.
func TestGetEvidenceDeletedAtRetention(t *testing.T) {
	c := leadClaim()
	c.Status = claims.StatusApproved
	decided, deleted := sentAt.Add(time.Hour), sentAt.Add(31*24*time.Hour)
	c.DecidedAt, c.DecidedByName = &decided, "Nimal Perera"
	c.Evidence = nil
	c.EvidenceDeletedAt = &deleted
	c.History = append(c.History,
		repository.Event{Type: repository.EventApproved, ActorEmail: "lead@example.com", ActorName: "Nimal Perera", At: decided},
		repository.Event{Type: repository.EventEvidenceDeleted, At: deleted})
	signer := &fakeSigner{}
	rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{detail: c}, signer), "RW-0012")
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	raw := rec.Body.String()
	top := decodeString[map[string]json.RawMessage](t, raw)
	var at time.Time
	if err := json.Unmarshal(top["evidenceDeletedAt"], &at); err != nil || !at.Equal(deleted) {
		t.Fatalf("evidenceDeletedAt = %s, want %v", top["evidenceDeletedAt"], deleted)
	}
	if !strings.Contains(raw, `"evidence":[]`) || len(signer.calls) != 0 {
		t.Fatalf("evidence: %s, signed %v; want an empty list and nothing signed", raw, signer.calls)
	}
	got := decodeString[claimBody](t, raw)
	if n := len(got.History); n != 3 || got.History[2].Type != "EVIDENCE_DELETED" || got.History[2].By != "" || !got.History[2].At.Equal(deleted) {
		t.Fatalf("history = %+v, want it to end with EVIDENCE_DELETED at %v by nobody", got.History, deleted)
	}

	rec = getClaim(NewClaimsHandler(&fakeSubmitter{}, &fakeStore{detail: leadClaim()}, &fakeSigner{}), "RW-0012")
	if top := decodeString[map[string]json.RawMessage](t, rec.Body.String()); string(top["evidenceDeletedAt"]) != "null" {
		t.Fatalf("evidenceDeletedAt of a claim that keeps its files = %s, want null", top["evidenceDeletedAt"])
	}
}

// Someone else's claim and an unknown number are the same 404; the message tells nothing about which.
func TestGetNotFound(t *testing.T) {
	for name, err := range map[string]error{
		"not found": repository.ErrNotFound, "wrapped": fmt.Errorf("claim: %w", repository.ErrNotFound),
	} {
		store, signer := &fakeStore{err: err}, &fakeSigner{}
		rec := getClaim(NewClaimsHandler(&fakeSubmitter{}, store, signer), "RW-0099")
		body := decodeString[errorBody](t, rec.Body.String())
		if rec.Code != http.StatusNotFound || body.Message != ErrMsgNotFound || body.ErrorCode != "" || len(signer.calls) != 0 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// URLs come only with GET /claims/{claimNo} (backend-spec §6.3): a send answers with url null even when
// storage could sign it, and signs nothing.
func TestCreateClaimSignsNothing(t *testing.T) {
	signer := &fakeSigner{}
	h := NewClaimsHandler(&fakeSubmitter{claim: leadClaim()}, &fakeStore{}, signer)
	status, raw := send(h, sendBody)
	if status != http.StatusCreated || !strings.Contains(raw, `"url":null`) || strings.Contains(raw, "https://blob") || len(signer.calls) != 0 {
		t.Fatalf("send = %d %s, signed %v", status, raw, signer.calls)
	}
}

func postWithdrawal(h *ClaimsHandler, user *reqctx.User, claimNo string) *httptest.ResponseRecorder {
	return do(testRouter(user, http.MethodPost, "/claims/:claimNo/withdrawal", h.Withdraw), http.MethodPost, "/claims/"+claimNo+"/withdrawal", "")
}

// withdrawnClaim is leadClaim after its claimant withdrew it an hour later.
func withdrawnClaim() *repository.Claim {
	c := leadClaim()
	c.Status, c.Version = claims.StatusWithdrawn, 2
	at := sentAt.Add(time.Hour)
	c.UpdatedAt = at
	c.History = append(c.History, repository.Event{Type: repository.EventWithdrawn, ActorEmail: "you@wso2.com", ActorName: "Your Name", At: at})
	return c
}

// A withdrawal answers 200 with the whole claim, as GET /claims/{claimNo} does (read URLs included), so the UI
// can replace what it holds. The store is asked for the caller's email, the number and the caller's name; the
// answer is not cached and the log names the claim and activity, no person.
func TestWithdrawShape(t *testing.T) {
	logs := captureLogs(t)
	store, signer := &fakeStore{withdrawn: withdrawnClaim()}, &fakeSigner{}
	rec := postWithdrawal(NewClaimsHandler(&fakeSubmitter{}, store, signer), employee, "RW-0012")
	if rec.Code != http.StatusOK {
		t.Fatalf("withdraw = %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if !reflect.DeepEqual(store.withdraws, []string{"you@wso2.com|RW-0012|Your Name"}) || len(store.reads) != 0 {
		t.Errorf("store asked %v, read %v", store.withdraws, store.reads)
	}
	raw := rec.Body.String()
	for _, leak := range []string{"lead@wso2.com", "you@wso2.com", "approverEmail", "blobPath", "BlobPath", "0192f3c4-0000"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the body holds %q: %s", leak, raw)
		}
	}
	got := decodeString[claimBody](t, raw)
	if got.ClaimNo != "RW-0012" || got.Status != "WITHDRAWN" || got.Note != "Passed." || got.Decision != nil || !got.UpdatedAt.Equal(sentAt.Add(time.Hour)) {
		t.Fatalf("claim = %+v", got)
	}
	if len(got.History) != 2 || got.History[1].Type != "WITHDRAWN" || got.History[1].By != "you" {
		t.Errorf("history = %+v", got.History)
	}
	if len(got.Evidence) != 1 || got.Evidence[0].URL == nil || *got.Evidence[0].URL != "https://blob.example/claims/2027/03/0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11.pdf?sig=abc" ||
		!reflect.DeepEqual(signer.calls, []string{"claims/2027/03/0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11.pdf|aws-certificate.pdf|15m0s"}) {
		t.Errorf("evidence = %+v, signed %v", got.Evidence, signer.calls)
	}
	line := logs.String()
	if !strings.Contains(line, "claim_withdrawn") || !strings.Contains(line, "claimNo=RW-0012") || !strings.Contains(line, "activityId=external-certification") {
		t.Errorf("log lacks the event: %s", line)
	}
	for _, leak := range []string{"wso2.com", "Your", "Name", "Passed", "aws-certificate", "sig="} {
		if strings.Contains(line, leak) {
			t.Errorf("log holds %q: %s", leak, line)
		}
	}
}

// What the caller's display name is on the event: first and last joined and trimmed, empty when the token has
// neither (the claimant is shown as "you" anyway).
func TestWithdrawActorName(t *testing.T) {
	for name, tc := range map[string]struct{ first, last, want string }{
		"both":       {"Sam", "Fernando", "Sam Fernando"},
		"padded":     {" Sam ", " Fernando\t", "Sam Fernando"},
		"first only": {"Sam", "", "Sam"},
		"last only":  {"", "Fernando", "Fernando"},
		"neither":    {"", "", ""},
		"blank":      {"  ", " ", ""},
	} {
		store := &fakeStore{withdrawn: withdrawnClaim()}
		u := &reqctx.User{Email: "you@wso2.com", UserID: "u-1", FirstName: tc.first, LastName: tc.last}
		if rec := postWithdrawal(NewClaimsHandler(&fakeSubmitter{}, store, noURLs()), u, "RW-0012"); rec.Code != http.StatusOK ||
			!reflect.DeepEqual(store.withdraws, []string{"you@wso2.com|RW-0012|" + tc.want}) {
			t.Errorf("%s: %d, store asked %q, want name %q", name, rec.Code, store.withdraws, tc.want)
		}
	}
}

// 404 for someone else's claim and an unknown number alike, 409 state_conflict for a claim that is no longer
// waiting or was changed under the request, a fixed 500 for anything else. Only a withdrawal that happened is
// logged as one.
func TestWithdrawMapping(t *testing.T) {
	logs := captureLogs(t)
	boom := fmt.Errorf("withdraw: %w", &mysql.MySQLError{Number: 1146, Message: "Table 'you@wso2.com.rw_claims' doesn't exist"})
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"not found":         {repository.ErrNotFound, http.StatusNotFound, "", ErrMsgNotFound},
		"wrapped not found": {fmt.Errorf("claim: %w", repository.ErrNotFound), http.StatusNotFound, "", ErrMsgNotFound},
		"state conflict":    {repository.ErrStateConflict, http.StatusConflict, "state_conflict", ErrMsgStateConflict},
		"wrapped conflict":  {fmt.Errorf("claim: %w", repository.ErrStateConflict), http.StatusConflict, CodeStateConflict, ErrMsgStateConflict},
		"database":          {boom, http.StatusInternalServerError, "", ErrMsgInternal},
	} {
		store, signer := &fakeStore{err: tc.err}, &fakeSigner{}
		rec := postWithdrawal(NewClaimsHandler(&fakeSubmitter{}, store, signer), employee, "RW-0012")
		body := decodeString[errorBody](t, rec.Body.String())
		if rec.Code != tc.status || body.ErrorCode != tc.code || body.Message != tc.msg || len(signer.calls) != 0 {
			t.Errorf("%s: %d %s, want %d %q %q", name, rec.Code, rec.Body, tc.status, tc.code, tc.msg)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, got)
		}
		if strings.Contains(rec.Body.String(), "wso2.com") {
			t.Errorf("%s: the body names an email: %s", name, rec.Body)
		}
	}
	if strings.Contains(logs.String(), "claim_withdrawn") || strings.Contains(logs.String(), "wso2.com") || !strings.Contains(logs.String(), "1146") {
		t.Errorf("log = %s", logs)
	}
}

// {claimNo} is checked before the store is asked, as for GET (review focus 5).
func TestWithdrawClaimNoParam(t *testing.T) {
	for _, claimNo := range []string{
		"rw-0012", "RW-12x", "RW-123", "RW-", "0012", "RW0012", "RW-0012-1", "RW--0012", "XX-0012",
		"RW-0012%0A", "RW-%EF%BC%90%EF%BC%90%EF%BC%91%EF%BC%92", "0192f3a4-5b6c-7d8e-9f01-23456789abcd",
	} {
		store, signer := &fakeStore{withdrawn: withdrawnClaim()}, &fakeSigner{}
		rec := postWithdrawal(NewClaimsHandler(&fakeSubmitter{}, store, signer), employee, claimNo)
		body := decodeString[errorBody](t, rec.Body.String())
		if rec.Code != http.StatusBadRequest || body.Message == "" || body.ErrorCode != "" || len(store.withdraws) != 0 || len(signer.calls) != 0 {
			t.Errorf("%q: %d %s, store asked %v", claimNo, rec.Code, rec.Body, store.withdraws)
		}
	}
	for _, claimNo := range []string{"RW-0012", "RW-10000", "RW-000012"} {
		store := &fakeStore{withdrawn: withdrawnClaim()}
		if rec := postWithdrawal(NewClaimsHandler(&fakeSubmitter{}, store, noURLs()), employee, claimNo); rec.Code != http.StatusOK ||
			!reflect.DeepEqual(store.withdraws, []string{"you@wso2.com|" + claimNo + "|Your Name"}) {
			t.Errorf("%q: %d %s, store asked %v", claimNo, rec.Code, rec.Body, store.withdraws)
		}
	}
}

// approvedClaim is a decided claim of the caller's with the payment given (nil for none).
func approvedClaim(payment *repository.Payment) repository.Claim {
	c := *rejectedClaim()
	c.ClaimNo, c.Status, c.DecisionReason, c.Payment = "RW-0014", claims.StatusApproved, "", payment
	return c
}

// A claim's payment is for an approved claim only: null for every other state, even where a payment row exists
// by mistake. An approved claim's is PENDING until the coins arrived, whether the first attempt is still to be
// made or failed (the employee is told nothing of failures), and PAID with the time they arrived. It is the
// same on every shape that carries a claim: the employee's list and detail, and the approver's list and detail.
// Nothing else of the payment is told: not its wallets, reference, attempts or failure code.
func TestClaimPaymentShape(t *testing.T) {
	paidAt := time.Date(2027, 3, 4, 9, 30, 2, 0, time.FixedZone("x", 5*3600+1800)) // told in UTC
	waiting, withdrawn := *leadClaim(), *leadClaim()
	waiting.Payment = &repository.Payment{Status: repository.PaymentPending} // not an approved claim's
	withdrawn.Status = claims.StatusWithdrawn

	for name, tc := range map[string]struct {
		claim  repository.Claim
		status string // "" for a null payment
		paidAt string // "" for a null paidAt
	}{
		"waiting":                 {waiting, "", ""},
		"withdrawn":               {withdrawn, "", ""},
		"rejected":                {*rejectedClaim(), "", ""},
		"approved, no payment":    {approvedClaim(nil), "", ""},
		"approved, pending":       {approvedClaim(&repository.Payment{Status: repository.PaymentPending}), "PENDING", ""},
		"approved, failed":        {approvedClaim(&repository.Payment{Status: repository.PaymentFailed, FailureCode: "insufficient_funds", Attempts: 3}), "PENDING", ""},
		"approved, paid":          {approvedClaim(&repository.Payment{Status: repository.PaymentPaid, PaidAt: &paidAt, FromAddress: "0xTreasury", Attempts: 1}), "PAID", "2027-03-04T04:00:02Z"},
		"approved, paid, no time": {approvedClaim(&repository.Payment{Status: repository.PaymentPaid}), "PAID", ""},
	} {
		claim := tc.claim
		var raws []string

		store := &fakeStore{items: []repository.Claim{claim}, total: 1, detail: &claim}
		h := NewClaimsHandler(&fakeSubmitter{}, store, noURLs())
		list := decodeString[listBody](t, getClaims(h, "").Body.String())
		if len(list.Items) != 1 {
			t.Fatalf("%s: list = %+v", name, list)
		}
		raws = append(raws, string(list.Items[0]["payment"]), paymentOf(t, getClaim(h, claim.ClaimNo).Body.String()))

		queues := &fakeQueues{items: []repository.Claim{claim}, total: 1}
		ah := approvalsHandler(&fakeApprovalService{claim: &claim}, queues, noURLs())
		items := decodeString[struct {
			Items []map[string]json.RawMessage `json:"items"`
		}](t, ah.getAs(leadUser, "/approvals/decided", "/approvals/decided").Body.String())
		if len(items.Items) != 1 {
			t.Fatalf("%s: approver list = %+v", name, items)
		}
		raws = append(raws, string(items.Items[0]["payment"]),
			paymentOf(t, ah.getAs(leadUser, "/approvals/claims/:claimNo", "/approvals/claims/"+claim.ClaimNo).Body.String()))

		for i, raw := range raws {
			surface := []string{"claim list", "claim", "approver list", "approver claim"}[i]
			if tc.status == "" {
				if raw != "null" {
					t.Errorf("%s, %s: payment = %s, want null", name, surface, raw)
				}
				continue
			}
			want := `{"status":"` + tc.status + `","paidAt":null}`
			if tc.paidAt != "" {
				want = `{"status":"` + tc.status + `","paidAt":"` + tc.paidAt + `"}`
			}
			if raw != want {
				t.Errorf("%s, %s: payment = %s, want %s", name, surface, raw, want)
			}
		}
	}
}

// paymentOf is the raw "payment" member of a claim body, "missing" when there is none.
func paymentOf(t *testing.T, body string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	raw, ok := m["payment"]
	if !ok {
		return "missing"
	}
	return string(raw)
}
