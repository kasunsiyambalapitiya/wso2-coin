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

type fakeLimits struct {
	rows  []repository.Limit
	err   error
	asked []string
}

func (f *fakeLimits) Limits(_ context.Context, email string, year int) ([]repository.Limit, error) {
	f.asked = append(f.asked, fmt.Sprintf("%s %d", email, year))
	return f.rows, f.err
}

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
		"malformed field":  {&submit.InvalidError{Message: "clientRequestId must be a UUID."}, 400, ""},
		"unknown activity": {submit.ErrUnknownActivity, 400, ""},
		"evidence":         {repository.ErrEvidenceNotUsable, 400, "evidence_not_usable"},
		"not active":       {submit.ErrNotActive, 403, "not_active_employee"},
		"wallet not owned": {submit.ErrWalletNotOwned, 403, "wallet_not_owned"},
		"limit":            {repository.ErrLimitReached, 409, "limit_reached"},
		"event claimed":    {repository.ErrEventClaimed{ClaimNo: "RW-0009"}, 409, "event_already_claimed"},
		"no wallet":        {submit.ErrNoWallet, 409, "no_wallet"},
		"inactive":         {repository.ErrActivityInactive, 409, "activity_inactive"},
		"hr down":          {fmt.Errorf("%w: %w", submit.ErrHRUnavailable, errors.New("dial tcp: refused")), 503, "hr_unavailable"},
		"coins down":       {fmt.Errorf("%w: %w", submit.ErrCoinsUnavailable, errors.New("timeout")), 503, "coins_unavailable"},
		"database":         {fmt.Errorf("insert: %w", dup), 500, ""},
	} {
		h := NewClaimsHandler(&fakeSubmitter{err: tc.err}, &fakeLimits{})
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
	h := NewClaimsHandler(&fakeSubmitter{err: repository.ErrEventClaimed{ClaimNo: "RW-0009"}}, &fakeLimits{})
	if _, body := send(h, sendBody); !strings.Contains(body, `"message":"You already claimed this hackathon in RW-0009."`) {
		t.Errorf("event_already_claimed body = %s", body)
	}
	if strings.Contains(logs.String(), "wso2.com") {
		t.Errorf("log holds an email:\n%s", logs)
	}

	for name, tc := range map[string]struct {
		replayed bool
		status   int
	}{"new": {false, http.StatusCreated}, "replay": {true, http.StatusOK}} {
		sub := &fakeSubmitter{claim: leadClaim(), replayed: tc.replayed}
		status, body := send(NewClaimsHandler(sub, &fakeLimits{}), sendBody)
		if status != tc.status || !strings.Contains(body, `"claimNo":"RW-0012"`) {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
}

// The body is decoded strictly and handed over as sent; the caller comes from the token.
func TestCreateClaimRequest(t *testing.T) {
	sub := &fakeSubmitter{claim: leadClaim()}
	h := NewClaimsHandler(sub, &fakeLimits{})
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
		if status, resp := send(NewClaimsHandler(sub, &fakeLimits{}), body); status != http.StatusBadRequest || len(sub.got) != 0 {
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
	status, raw := send(NewClaimsHandler(&fakeSubmitter{claim: leadClaim()}, &fakeLimits{}), sendBody)
	if status != http.StatusCreated {
		t.Fatalf("send = %d %s", status, raw)
	}
	for _, leak := range []string{"lead@wso2.com", "you@wso2.com", "claims/2027", "blob", "approverEmail", "0192f3c4-0000"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the body holds %q: %s", leak, raw)
		}
	}
	for _, key := range []string{`"eventName":null`, `"decision":null`, `"house":null`, `"url":null`} {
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
		_, raw := send(NewClaimsHandler(&fakeSubmitter{claim: c}, &fakeLimits{}), sendBody)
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
	_, raw = send(NewClaimsHandler(&fakeSubmitter{claim: c}, &fakeLimits{}), sendBody)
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
	store := &fakeLimits{rows: rows}
	h := NewClaimsHandler(&fakeSubmitter{}, store)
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
	empty := NewClaimsHandler(&fakeSubmitter{}, &fakeLimits{})
	if rec := do(testRouter(employee, http.MethodGet, "/users/me/limits", empty.Limits), http.MethodGet, "/users/me/limits", ""); rec.Body.String() != "[]" {
		t.Fatalf("no limits = %s, want []", rec.Body)
	}
	failing := NewClaimsHandler(&fakeSubmitter{}, &fakeLimits{err: errors.New("db down")})
	if rec := do(testRouter(employee, http.MethodGet, "/users/me/limits", failing.Limits), http.MethodGet, "/users/me/limits", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("db down = %d", rec.Code)
	}
}
