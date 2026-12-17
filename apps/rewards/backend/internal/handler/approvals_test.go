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
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// fakeApprovalService is the approver detail and the two decisions: one claim or one error for each. It records
// who asked for which number, and every rejection and approval it was handed.
type fakeApprovalService struct {
	claim   *repository.Claim
	err     error
	viewers []approvals.Viewer
	asked   []string

	rejected  *repository.Claim
	rejectErr error
	rejects   []rejectCall

	approved   *repository.Claim
	approveErr error
	approves   []approveCall
}

// approveCall is what Approve was handed.
type approveCall struct {
	viewer  approvals.Viewer
	d       repository.Decider
	claimNo string
	version int
}

// rejectCall is what Reject was handed. The reason is as the body carried it: trimming is the service's.
type rejectCall struct {
	viewer  approvals.Viewer
	d       repository.Decider
	claimNo string
	version int
	reason  string
}

func (f *fakeApprovalService) Detail(_ context.Context, v approvals.Viewer, claimNo string) (*repository.Claim, error) {
	f.viewers = append(f.viewers, v)
	f.asked = append(f.asked, claimNo)
	return f.claim, f.err
}

func (f *fakeApprovalService) Reject(_ context.Context, v approvals.Viewer, d repository.Decider, claimNo string, version int, reason string) (*repository.Claim, error) {
	f.rejects = append(f.rejects, rejectCall{v, d, claimNo, version, reason})
	return f.rejected, f.rejectErr
}

func (f *fakeApprovalService) Approve(_ context.Context, v approvals.Viewer, d repository.Decider, claimNo string, version int) (*repository.Claim, error) {
	f.approves = append(f.approves, approveCall{v, d, claimNo, version})
	return f.approved, f.approveErr
}

// fakeQueues are the three lists. It records every call; err fails them all.
type fakeQueues struct {
	items []repository.Claim
	total int
	err   error

	routed, waiting []repository.QueueFilter
	decided         []decidedCall
}

type decidedCall struct {
	email         string
	limit, offset int
}

func (f *fakeQueues) RoutedQueue(_ context.Context, q repository.QueueFilter) ([]repository.Claim, int, error) {
	f.routed = append(f.routed, q)
	return f.items, f.total, f.err
}

func (f *fakeQueues) WaitingQueue(_ context.Context, q repository.QueueFilter) ([]repository.Claim, int, error) {
	f.waiting = append(f.waiting, q)
	return f.items, f.total, f.err
}

func (f *fakeQueues) DecidedBy(_ context.Context, email string, limit, offset int) ([]repository.Claim, int, error) {
	f.decided = append(f.decided, decidedCall{email, limit, offset})
	return f.items, f.total, f.err
}

func (f *fakeQueues) calls() int { return len(f.routed) + len(f.waiting) + len(f.decided) }

var (
	// leadUser is the lead the fixture claim names. It holds no group.
	leadUser = &reqctx.User{Email: "lead@wso2.com", UserID: "u-2", FirstName: "Nimal", LastName: "Perera"}
	// peopleOpsHouse is People Operations and the organizer of House 3 (testAccess).
	peopleOpsHouse = &reqctx.User{Email: "po@wso2.com", UserID: "u-3", Groups: []string{"po-a", "house-phoenix-organizers"}}
)

// waitingItem is the claim of leadClaim with its claimant's name, as the store reads it for an approver.
func waitingItem() repository.Claim {
	c := *leadClaim()
	c.UserName = "Sam Fernando"
	return c
}

// decidedItem is a claim lead@wso2.com rejected.
func decidedItem() repository.Claim {
	c := waitingItem()
	at := time.Date(2027, 3, 4, 9, 30, 0, 0, time.UTC)
	c.ClaimNo, c.Status, c.Version, c.UpdatedAt = "RW-0013", claims.StatusRejected, 2, at
	c.DecisionReason, c.DecidedByName, c.DecidedByEmail, c.DecidedAt = "Not job-related.", "Nimal Perera", "lead@wso2.com", &at
	c.History = append(c.History, repository.Event{Type: repository.EventRejected, ActorEmail: "lead@wso2.com", ActorName: "Nimal Perera", At: at})
	return c
}

// approvalsNow is the handlers' clock: six days after decidedItem's decision, so its files are still open.
var approvalsNow = time.Date(2027, 3, 10, 9, 30, 0, 0, time.UTC)

func approvalsHandler(svc ApprovalService, queues ApprovalQueues, urls ReadSigner) *ApprovalsHandler {
	h := NewApprovalsHandler(NewAccessGuard(testAccess()), svc, queues, urls)
	h.now = func() time.Time { return approvalsNow }
	return h
}

// getAs serves path (with its query) through h's route for it, as user.
func (h *ApprovalsHandler) getAs(user *reqctx.User, route, path string) *httptest.ResponseRecorder {
	handlers := map[string]gin.HandlerFunc{
		"/approvals/queue": h.Queue, "/approvals/waiting": h.Waiting, "/approvals/decided": h.Decided,
		"/approvals/claims/:claimNo": h.Get,
	}
	return do(testRouter(user, http.MethodGet, route, handlers[route]), http.MethodGet, path, "")
}

// An item carries its claimant (name and email), the approver without an email, the version the decision will
// be checked against and the time it was sent; the answer is {items, total}, never null. The handler sets no
// Cache-Control of its own: the route chain does.
func TestApprovalQueueShape(t *testing.T) {
	queues := &fakeQueues{items: []repository.Claim{waitingItem()}, total: 7}
	h := approvalsHandler(&fakeApprovalService{}, queues, noURLs())
	rec := h.getAs(leadUser, "/approvals/queue", "/approvals/queue")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("the handler set Cache-Control %q; NoStore does", cc)
	}
	body := decode[map[string]any](t, rec)
	if len(body) != 2 || body["total"] != float64(7) {
		t.Fatalf("body = %s", rec.Body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", body["items"])
	}
	item, _ := items[0].(map[string]any)
	keys := []string{}
	for k := range item {
		keys = append(keys, k)
	}
	wantKeys := []string{"claimNo", "status", "employee", "activity", "coins", "dateCompleted", "eventName", "approver", "decision", "payment", "sentAt", "version"}
	if len(keys) != len(wantKeys) {
		t.Errorf("item keys = %v, want %v", keys, wantKeys)
	}
	for _, k := range wantKeys {
		if _, ok := item[k]; !ok {
			t.Errorf("item has no %q: %v", k, item)
		}
	}
	if item["claimNo"] != "RW-0012" || item["status"] != "WAITING" || item["coins"] != float64(10) || item["dateCompleted"] != "2027-03-02" ||
		item["eventName"] != nil || item["decision"] != nil || item["payment"] != nil || item["version"] != float64(1) || item["sentAt"] != "2027-03-03T03:35:00Z" {
		t.Errorf("item = %v", item)
	}
	if emp, _ := item["employee"].(map[string]any); len(emp) != 2 || emp["name"] != "Sam Fernando" || emp["email"] != "you@wso2.com" {
		t.Errorf("employee = %v", item["employee"])
	}
	if act, _ := item["activity"].(map[string]any); act["id"] != "external-certification" || act["category"] != "Learning" || act["subcategory"] != "Certifications" ||
		act["name"] != "External certification passed (job-related)" {
		t.Errorf("activity = %v", item["activity"])
	}
	// The approver is a kind and a name, never an address.
	if ap, _ := item["approver"].(map[string]any); len(ap) != 3 || ap["kind"] != "LEAD" || ap["name"] != "Nimal Perera" || ap["house"] != nil {
		t.Errorf("approver = %v", item["approver"])
	}
	if raw := rec.Body.String(); strings.Contains(raw, "lead@wso2.com") || strings.Count(raw, "@") != 1 {
		t.Errorf("an address other than the claimant's is in the list: %s", raw)
	}

	// A claimant with no name on record is null, and an empty list is [].
	nameless := waitingItem()
	nameless.UserName = ""
	queues.items, queues.total = []repository.Claim{nameless}, 1
	rec = h.getAs(leadUser, "/approvals/queue", "/approvals/queue")
	if emp := decode[struct {
		Items []struct {
			Employee struct {
				Name  *string `json:"name"`
				Email string  `json:"email"`
			} `json:"employee"`
		} `json:"items"`
	}](t, rec).Items[0].Employee; emp.Name != nil || emp.Email != "you@wso2.com" {
		t.Errorf("a claimant with no name = %+v", emp)
	}
	queues.items, queues.total = nil, 0
	if rec = h.getAs(leadUser, "/approvals/queue", "/approvals/queue"); rec.Body.String() != `{"items":[],"total":0}` {
		t.Errorf("an empty queue = %s", rec.Body)
	}
}

// A decided claim shows its decision: who, when and why.
func TestApprovalDecidedShape(t *testing.T) {
	queues := &fakeQueues{items: []repository.Claim{decidedItem()}, total: 1}
	h := approvalsHandler(&fakeApprovalService{}, queues, noURLs())
	rec := h.getAs(leadUser, "/approvals/decided", "/approvals/decided")
	got := decode[struct {
		Items []struct {
			Status   string `json:"status"`
			Version  int    `json:"version"`
			Decision struct {
				Outcome string  `json:"outcome"`
				Reason  *string `json:"reason"`
				ByName  *string `json:"byName"`
				At      string  `json:"at"`
			} `json:"decision"`
		} `json:"items"`
		Total int `json:"total"`
	}](t, rec)
	if rec.Code != 200 || got.Total != 1 || len(got.Items) != 1 {
		t.Fatalf("decided = %d %s", rec.Code, rec.Body)
	}
	d := got.Items[0]
	if d.Status != "REJECTED" || d.Version != 2 || d.Decision.Outcome != "REJECTED" || d.Decision.Reason == nil || *d.Decision.Reason != "Not job-related." ||
		d.Decision.ByName == nil || *d.Decision.ByName != "Nimal Perera" || d.Decision.At != "2027-03-04T09:30:00Z" {
		t.Errorf("decided item = %+v", d)
	}
	if strings.Contains(rec.Body.String(), "lead@wso2.com") {
		t.Errorf("the decider's address is in the list: %s", rec.Body)
	}
}

// The queue and the waiting list read the caller from the token: their email, People Operations, the Houses
// they organize and every House that has a group. The decided list reads the caller's email.
func TestApprovalListsAskForTheCaller(t *testing.T) {
	queues := &fakeQueues{}
	h := approvalsHandler(&fakeApprovalService{}, queues, noURLs())

	h.getAs(peopleOpsHouse, "/approvals/queue", "/approvals/queue?activityId=fire-marshal&categoryId=culture&limit=2&offset=4")
	want := repository.QueueFilter{
		Email: "po@wso2.com", PeopleOps: true, Houses: []int{3}, GroupedHouses: []int{3, 4},
		ActivityID: "fire-marshal", CategoryID: "culture", Limit: 2, Offset: 4,
	}
	if len(queues.routed) != 1 || !reflect.DeepEqual(queues.routed[0], want) {
		t.Errorf("queue asked %+v, want %+v", queues.routed, want)
	}

	h.getAs(leadUser, "/approvals/waiting", "/approvals/waiting")
	wantWaiting := repository.QueueFilter{Email: "lead@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}, Limit: 50}
	if len(queues.waiting) != 1 || !reflect.DeepEqual(queues.waiting[0], wantWaiting) {
		t.Errorf("waiting asked %+v, want %+v", queues.waiting, wantWaiting)
	}

	h.getAs(leadUser, "/approvals/decided", "/approvals/decided?limit=10&offset=20")
	if want := []decidedCall{{"lead@wso2.com", 10, 20}}; !reflect.DeepEqual(queues.decided, want) {
		t.Errorf("decided asked %+v, want %+v", queues.decided, want)
	}
	if queues.calls() != 3 {
		t.Errorf("%d store calls, want 3", queues.calls())
	}
}

// A filter that is not a catalog id, or a page out of range, is 400 before the store is asked. An empty filter
// is none.
func TestApprovalFiltersValidated(t *testing.T) {
	for _, route := range []string{"/approvals/queue", "/approvals/waiting"} {
		for _, query := range []string{
			"activityId=Bad%20Slug", "activityId=Fire", "activityId=a--b", "activityId=" + strings.Repeat("a", 65),
			"categoryId=x_y", "categoryId=-a", "categoryId=%E0%B6%B1", "activityId=fire-marshal&categoryId=x_y",
			"limit=101", "limit=0", "limit=-1", "limit=x", "offset=-1", "offset=x",
		} {
			queues := &fakeQueues{}
			rec := approvalsHandler(&fakeApprovalService{}, queues, noURLs()).getAs(leadUser, route, route+"?"+query)
			if rec.Code != http.StatusBadRequest || queues.calls() != 0 {
				t.Errorf("%s?%s: %d, %d store calls; want 400 and none", route, query, rec.Code, queues.calls())
			}
			if got := decode[errorBody](t, rec); got.Message == "" || got.ErrorCode != "" {
				t.Errorf("%s?%s: body %s, want a message and no errorCode", route, query, rec.Body)
			}
		}
		queues := &fakeQueues{}
		for _, query := range []string{"", "activityId=&categoryId=", "activityId=fire-marshal", "categoryId=culture", "limit=100&offset=0"} {
			if rec := approvalsHandler(&fakeApprovalService{}, queues, noURLs()).getAs(leadUser, route, route+"?"+query); rec.Code != http.StatusOK {
				t.Errorf("%s?%s: %d %s, want 200", route, query, rec.Code, rec.Body)
			}
		}
	}
	// The decided list has no filters, only a page.
	for _, query := range []string{"limit=101", "limit=0", "offset=-1", "limit=x"} {
		queues := &fakeQueues{}
		rec := approvalsHandler(&fakeApprovalService{}, queues, noURLs()).getAs(leadUser, "/approvals/decided", "/approvals/decided?"+query)
		if rec.Code != http.StatusBadRequest || queues.calls() != 0 {
			t.Errorf("decided?%s: %d, %d store calls; want 400 and none", query, rec.Code, queues.calls())
		}
	}
	queues := &fakeQueues{}
	if rec := approvalsHandler(&fakeApprovalService{}, queues, noURLs()).getAs(leadUser, "/approvals/decided", "/approvals/decided?activityId=Bad%20Slug"); rec.Code != http.StatusOK || len(queues.decided) != 1 {
		t.Errorf("decided ignores a filter it does not have: %d, %d calls", rec.Code, len(queues.decided))
	}
}

// A failing store is the fixed 500, and the log holds the failure without an address.
func TestApprovalListStoreFailure(t *testing.T) {
	logs := captureLogs(t)
	queues := &fakeQueues{err: fmt.Errorf("select: %w", &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'lead@wso2.com' for key 'rw_claims.x'"})}
	h := approvalsHandler(&fakeApprovalService{}, queues, noURLs())
	for _, route := range []string{"/approvals/queue", "/approvals/waiting", "/approvals/decided"} {
		rec := h.getAs(leadUser, route, route)
		if got := decode[errorBody](t, rec); rec.Code != 500 || got.Message != ErrMsgInternal || got.ErrorCode != "" {
			t.Errorf("%s: %d %s", route, rec.Code, rec.Body)
		}
	}
	if out := logs.String(); strings.Contains(out, "lead@wso2.com") || !strings.Contains(out, "mysql error 1062") {
		t.Errorf("the log should hold the error number and no address: %s", out)
	}
}

// The approver detail is the Claim with its claimant, its version and whether the caller can decide it now:
// the files carry 15-minute read URLs, and the caller's own history lines say "you".
func TestApprovalDetail(t *testing.T) {
	const route = "/approvals/claims/:claimNo"
	type detail struct {
		ClaimNo  string `json:"claimNo"`
		Status   string `json:"status"`
		Employee struct {
			Name  *string `json:"name"`
			Email string  `json:"email"`
		} `json:"employee"`
		Version   int      `json:"version"`
		CanDecide *bool    `json:"canDecide"`
		Note      string   `json:"note"`
		Links     []string `json:"links"`
		Evidence  []struct {
			ID  string  `json:"id"`
			URL *string `json:"url"`
		} `json:"evidence"`
		History []struct {
			Type string `json:"type"`
			By   string `json:"by"`
		} `json:"history"`
	}

	waiting := waitingItem()
	decided := decidedItem()
	withdrawn := waitingItem()
	withdrawn.Status = claims.StatusWithdrawn
	// TM-20: a claim decided 30 days ago or more is shown without its files, and so is one decided by someone who
	// may no longer decide it (a People Operations claim decided by a member who has left the group).
	old := decidedItem()
	longAgo := approvalsNow.Add(-30 * 24 * time.Hour)
	old.DecidedAt = &longAgo
	formerPO := &reqctx.User{Email: "former-po@wso2.com", UserID: "u-9", FirstName: "Kamal", LastName: "Silva"}
	lostRole := decidedItem()
	lostRole.ApproverKind, lostRole.ApproverEmail, lostRole.ApproverName = catalog.ApproverPeopleOps, "", ""
	lostRole.DecidedByEmail, lostRole.DecidedByName = formerPO.Email, "Kamal Silva"
	lostRole.History[1].ActorEmail, lostRole.History[1].ActorName = formerPO.Email, "Kamal Silva"
	for name, tc := range map[string]struct {
		user      *reqctx.User
		claim     repository.Claim
		canDecide bool
		by        []string // history[].by, in order
		files     bool     // the files are signed
	}{
		"a routed waiting claim":                 {leadUser, waiting, true, []string{"Sam Fernando"}, true},
		"people ops, a waiting claim not theirs": {peopleOpsHouse, waiting, true, []string{"Sam Fernando"}, true},
		"a decided claim, by the caller":         {leadUser, decided, false, []string{"Sam Fernando", "you"}, true},
		"a decided claim, seen by someone else":  {peopleOpsHouse, decided, false, []string{"Sam Fernando", "Nimal Perera"}, true},
		"a withdrawn claim":                      {peopleOpsHouse, withdrawn, false, []string{"Sam Fernando"}, false},
		"a claim decided 30 days ago":            {leadUser, old, false, []string{"Sam Fernando", "you"}, false},
		"a decider who lost the role":            {formerPO, lostRole, false, []string{"Sam Fernando", "you"}, false},
	} {
		signer := &fakeSigner{}
		svc := &fakeApprovalService{claim: &tc.claim}
		rec := approvalsHandler(svc, &fakeQueues{}, signer).getAs(tc.user, route, "/approvals/claims/RW-0012")
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			continue
		}
		got := decode[detail](t, rec)
		if got.ClaimNo != tc.claim.ClaimNo || got.Status != tc.claim.Status || got.Employee.Email != "you@wso2.com" || got.Employee.Name == nil ||
			*got.Employee.Name != "Sam Fernando" || got.Version != tc.claim.Version || got.Note != "Passed." ||
			!reflect.DeepEqual(got.Links, []string{"https://www.credly.com/badges/3f2a"}) {
			t.Errorf("%s: detail = %+v", name, got)
		}
		if got.CanDecide == nil || *got.CanDecide != tc.canDecide {
			t.Errorf("%s: canDecide = %v, want %v", name, got.CanDecide, tc.canDecide)
		}
		var by []string
		for _, e := range got.History {
			by = append(by, e.By)
		}
		if !reflect.DeepEqual(by, tc.by) {
			t.Errorf("%s: history by %v, want %v", name, by, tc.by)
		}
		// The files are signed for 15 minutes, each once, or listed with a null URL and never signed.
		switch {
		case tc.files && (len(got.Evidence) != 1 || got.Evidence[0].URL == nil || !strings.HasPrefix(*got.Evidence[0].URL, "https://blob.example/claims/2027/03/0d5c0e5e") ||
			len(signer.calls) != 1 || !strings.HasSuffix(signer.calls[0], "|aws-certificate.pdf|15m0s")):
			t.Errorf("%s: evidence %+v, signed %v", name, got.Evidence, signer.calls)
		case !tc.files && (len(got.Evidence) != 1 || got.Evidence[0].ID != "0d5c0e5e-6a1d-4b0e-9a8e-0f6c2a3d9b11" || got.Evidence[0].URL != nil || len(signer.calls) != 0):
			t.Errorf("%s: evidence %+v, signed %v; want the file listed with no URL", name, got.Evidence, signer.calls)
		}
		// No address in the answer: not the approver's, the decider's or the caller's.
		if raw := rec.Body.String(); strings.Contains(raw, "lead@wso2.com") || strings.Contains(raw, "po@wso2.com") || strings.Contains(raw, formerPO.Email) {
			t.Errorf("%s: an address is in the answer: %s", name, raw)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "" {
			t.Errorf("%s: the handler set Cache-Control %q; NoStore does", name, cc)
		}
	}

	// The service is asked for the number in the path, as the viewer the token makes: no roles for a plain
	// approver, and People Operations and the Houses of the groups for the other.
	svc := &fakeApprovalService{claim: &waiting}
	h := approvalsHandler(svc, &fakeQueues{}, noURLs())
	h.getAs(leadUser, route, "/approvals/claims/RW-0012")
	h.getAs(peopleOpsHouse, route, "/approvals/claims/RW-12345")
	wantViewers := []approvals.Viewer{
		{Email: "lead@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}},
		{Email: "po@wso2.com", PeopleOps: true, Houses: []int{3}, GroupedHouses: []int{3, 4}},
	}
	if !reflect.DeepEqual(svc.viewers, wantViewers) || !reflect.DeepEqual(svc.asked, []string{"RW-0012", "RW-12345"}) {
		t.Errorf("service asked %v as %+v, want %v as %+v", svc.asked, svc.viewers, []string{"RW-0012", "RW-12345"}, wantViewers)
	}

	// Storage that is off leaves every url null.
	rec := approvalsHandler(&fakeApprovalService{claim: &waiting}, &fakeQueues{}, noURLs()).getAs(leadUser, route, "/approvals/claims/RW-0012")
	if got := decode[detail](t, rec); len(got.Evidence) != 1 || got.Evidence[0].URL != nil {
		t.Errorf("evidence with storage off = %+v", got.Evidence)
	}
	if !strings.Contains(rec.Body.String(), `"evidenceDeletedAt":null`) {
		t.Errorf("a claim that keeps its files: %s, want evidenceDeletedAt null", rec.Body)
	}

	// A claim whose files the retention deleted shows the approver the same as its claimant: no file, the time, and
	// the EVIDENCE_DELETED line by nobody.
	gone := decidedItem()
	deletedAt := approvalsNow.Add(-time.Hour)
	gone.Status, gone.DecisionReason = claims.StatusApproved, ""
	gone.History[1].Type = repository.EventApproved
	gone.Evidence, gone.EvidenceDeletedAt = nil, &deletedAt
	gone.History = append(gone.History, repository.Event{Type: repository.EventEvidenceDeleted, At: deletedAt})
	rec = approvalsHandler(&fakeApprovalService{claim: &gone}, &fakeQueues{}, &fakeSigner{}).getAs(leadUser, route, "/approvals/claims/RW-0012")
	got := decode[detail](t, rec)
	if len(got.Evidence) != 0 || !strings.Contains(rec.Body.String(), `"evidenceDeletedAt":"`+deletedAt.UTC().Format(time.RFC3339Nano)+`"`) {
		t.Errorf("deleted at retention: %s", rec.Body)
	}
	if last := got.History[len(got.History)-1]; last.Type != "EVIDENCE_DELETED" || last.By != "" {
		t.Errorf("deleted at retention: history %+v, want it to end with EVIDENCE_DELETED by nobody", got.History)
	}
}

// A number that is not RW- and four digits or more is 400 before the service is asked. A claim the caller may
// not see, and an unknown one, are the same 404; the caller's own is 403 own_claim; anything else is the fixed
// 500.
func TestApprovalDetailRefusals(t *testing.T) {
	const route = "/approvals/claims/:claimNo"
	for _, claimNo := range []string{"RW-12x", "RW-123", "RW-", "12", "rw-0012", "RW-0012x", "%20RW-0012"} {
		svc := &fakeApprovalService{claim: &repository.Claim{}}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).getAs(leadUser, route, "/approvals/claims/"+url.PathEscape(claimNo))
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message != errMsgBadClaimNo || got.ErrorCode != "" || len(svc.asked) != 0 {
			t.Errorf("%q: %d %s, asked %v; want 400 and no service call", claimNo, rec.Code, rec.Body, svc.asked)
		}
	}
	logs := captureLogs(t)
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"not found":          {repository.ErrNotFound, 404, "", ErrMsgNotFound},
		"not found, wrapped": {fmt.Errorf("read: %w", repository.ErrNotFound), 404, "", ErrMsgNotFound},
		"own claim":          {approvals.ErrOwnClaim, 403, "own_claim", "You can't decide your own claim."},
		"own claim, wrapped": {fmt.Errorf("detail: %w", approvals.ErrOwnClaim), 403, "own_claim", "You can't decide your own claim."},
		"database":           {fmt.Errorf("select: %w", &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'lead@wso2.com' for key 'rw_claims.x'"}), 500, "", ErrMsgInternal},
	} {
		svc := &fakeApprovalService{err: tc.err}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).getAs(leadUser, route, "/approvals/claims/RW-0012")
		if got := decode[errorBody](t, rec); rec.Code != tc.status || got.ErrorCode != tc.code || got.Message != tc.msg {
			t.Errorf("%s: %d %s, want %d %q %q", name, rec.Code, rec.Body, tc.status, tc.code, tc.msg)
		}
		if strings.Contains(rec.Body.String(), "example.com") || strings.Contains(rec.Body.String(), "wso2.com") {
			t.Errorf("%s: an address is in the answer: %s", name, rec.Body)
		}
	}
	if out := logs.String(); strings.Contains(out, "lead@wso2.com") || !strings.Contains(out, "mysql error 1062") {
		t.Errorf("the log should hold the error number and no address: %s", out)
	}
}

// The one rule that tells an approver's view from a claimant's is in Viewer: it carries what the token says
// and nothing more, and a missing user is nobody.
func TestGuardViewer(t *testing.T) {
	g := NewAccessGuard(testAccess())
	cases := []struct {
		name string
		user *reqctx.User
		want approvals.Viewer
	}{
		{"employee", employee, approvals.Viewer{Email: "you@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}}},
		{"people ops", inGroups("po-b"), approvals.Viewer{Email: "you@wso2.com", PeopleOps: true, Houses: []int{}, GroupedHouses: []int{3, 4}}},
		{"house organizer", inGroups("phoenix-captains"), approvals.Viewer{Email: "you@wso2.com", Houses: []int{3}, GroupedHouses: []int{3, 4}}},
		{"both", inGroups("po-a", "house-phoenix-organizers", "house-griffin-organizers"), approvals.Viewer{Email: "you@wso2.com", PeopleOps: true, Houses: []int{3, 4}, GroupedHouses: []int{3, 4}}},
		{"catalog manager only", inGroups("cat"), approvals.Viewer{Email: "you@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}}},
		{"nobody", nil, approvals.Viewer{Houses: []int{}, GroupedHouses: []int{3, 4}}},
	}
	for _, tc := range cases {
		if got := g.Viewer(tc.user); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: Viewer = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// rejectedItem is the claim of decidedItem as the store returns it straight after lead@wso2.com rejected it:
// REJECTED at version 2, with the reason, the decider and the REJECTED line in its history.
func rejectedItem() *repository.Claim {
	c := decidedItem()
	c.ClaimNo = "RW-0012"
	return &c
}

// reject posts body to /approvals/claims/{claimNo}/rejection as user.
func (h *ApprovalsHandler) rejectAs(user *reqctx.User, claimNo, body string) *httptest.ResponseRecorder {
	const route = "/approvals/claims/:claimNo/rejection"
	return do(testRouter(user, http.MethodPost, route, h.Reject), http.MethodPost, "/approvals/claims/"+claimNo+"/rejection", body)
}

const rejectBody = `{"version": 1, "reason": "Not job-related."}`

// A rejection answers the claim as the approver sees it afterwards: REJECTED, with its decision (outcome,
// reason, who, when), its new version and canDecide false, the history line "you" for the decider, and every
// file with a read URL, as GET does. The service is handed the viewer the token makes, the decider (the token's
// address and name), the claim number, the version and the reason as sent. The handler sets no Cache-Control.
func TestRejectSucceeds(t *testing.T) {
	logs := captureLogs(t)
	signer := &fakeSigner{}
	svc := &fakeApprovalService{rejected: rejectedItem()}
	rec := approvalsHandler(svc, &fakeQueues{}, signer).rejectAs(leadUser, "RW-0012", `{"version": 1, "reason": "  Not job-related.  "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := decode[struct {
		ClaimNo  string `json:"claimNo"`
		Status   string `json:"status"`
		Employee struct {
			Name  *string `json:"name"`
			Email string  `json:"email"`
		} `json:"employee"`
		Version   int   `json:"version"`
		CanDecide *bool `json:"canDecide"`
		Decision  struct {
			Outcome string  `json:"outcome"`
			Reason  *string `json:"reason"`
			ByName  *string `json:"byName"`
			At      string  `json:"at"`
		} `json:"decision"`
		Evidence []struct {
			URL *string `json:"url"`
		} `json:"evidence"`
		History []struct {
			Type string `json:"type"`
			By   string `json:"by"`
		} `json:"history"`
	}](t, rec)
	if got.ClaimNo != "RW-0012" || got.Status != "REJECTED" || got.Version != 2 || got.CanDecide == nil || *got.CanDecide ||
		got.Employee.Email != "you@wso2.com" || got.Employee.Name == nil || *got.Employee.Name != "Sam Fernando" {
		t.Errorf("claim = %+v", got)
	}
	if d := got.Decision; d.Outcome != "REJECTED" || d.Reason == nil || *d.Reason != "Not job-related." || d.ByName == nil ||
		*d.ByName != "Nimal Perera" || d.At != "2027-03-04T09:30:00Z" {
		t.Errorf("decision = %+v", d)
	}
	if len(got.History) != 2 || got.History[1].Type != "REJECTED" || got.History[1].By != "you" || got.History[0].By != "Sam Fernando" {
		t.Errorf("history = %+v", got.History)
	}
	if len(got.Evidence) != 1 || got.Evidence[0].URL == nil || len(signer.calls) != 1 || !strings.HasSuffix(signer.calls[0], "|15m0s") {
		t.Errorf("evidence %+v, signed %v", got.Evidence, signer.calls)
	}
	if raw := rec.Body.String(); strings.Contains(raw, "lead@wso2.com") || strings.Contains(raw, "po@wso2.com") {
		t.Errorf("an approver's address is in the answer: %s", raw)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("the handler set Cache-Control %q; NoStore does", cc)
	}
	want := []rejectCall{{
		viewer: approvals.Viewer{Email: "lead@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}},
		d:      repository.Decider{Email: "lead@wso2.com", Name: "Nimal Perera"}, claimNo: "RW-0012", version: 1, reason: "  Not job-related.  ",
	}}
	if !reflect.DeepEqual(svc.rejects, want) {
		t.Errorf("service was handed %+v, want %+v", svc.rejects, want)
	}
	// One line for the decision, by claim number and activity: no name, address or reason.
	if out := logs.String(); !strings.Contains(out, "claim_rejected") || !strings.Contains(out, "RW-0012") || !strings.Contains(out, "external-certification") ||
		strings.Contains(out, "wso2.com") || strings.Contains(out, "Nimal") || strings.Contains(out, "job-related") {
		t.Errorf("log = %s", out)
	}

	// A decider with no name on the token is handed over with none, not with a blank.
	svc = &fakeApprovalService{rejected: rejectedItem()}
	approvalsHandler(svc, &fakeQueues{}, noURLs()).rejectAs(peopleOpsHouse, "RW-0012", rejectBody)
	if len(svc.rejects) != 1 || svc.rejects[0].d != (repository.Decider{Email: "po@wso2.com"}) || !svc.rejects[0].viewer.PeopleOps {
		t.Errorf("a nameless People Operations decider: %+v", svc.rejects)
	}
}

// Every refusal of a rejection, with the status, errorCode and message of the contract. The messages are the
// handler's fixed ones; the answer never carries an address.
func TestRejectMapping(t *testing.T) {
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'lead@wso2.com' for key 'rw_claims.x'"}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"reason required":    {&approvals.Error{Code: approvals.CodeReasonRequired, Message: "Add a reason for rejecting this claim."}, 400, "reason_required", "Add a reason for rejecting this claim."},
		"reason too long":    {&approvals.Error{Code: approvals.CodeReasonTooLong, Message: "Keep the reason to 500 characters or fewer."}, 400, "reason_too_long", "Keep the reason to 500 characters or fewer."},
		"reason, wrapped":    {fmt.Errorf("reject: %w", &approvals.Error{Code: approvals.CodeReasonRequired, Message: "Add a reason for rejecting this claim."}), 400, "reason_required", "Add a reason for rejecting this claim."},
		"own claim":          {approvals.ErrOwnClaim, 403, "own_claim", "You can't decide your own claim."},
		"own claim, wrapped": {fmt.Errorf("reject: %w", approvals.ErrOwnClaim), 403, "own_claim", "You can't decide your own claim."},
		"not found":          {repository.ErrNotFound, 404, "", ErrMsgNotFound},
		"not found, wrapped": {fmt.Errorf("read: %w", repository.ErrNotFound), 404, "", ErrMsgNotFound},
		"rejected by":        {repository.ErrAlreadyDecided{Outcome: "REJECTED", ByName: "Nimal Perera"}, 409, "already_decided", "This claim was already rejected by Nimal Perera."},
		"rejected, no name":  {repository.ErrAlreadyDecided{Outcome: "REJECTED"}, 409, "already_decided", "This claim was already rejected."},
		"approved by":        {repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}, 409, "already_decided", "This claim was already approved by Kamal Silva."},
		"approved, no name":  {repository.ErrAlreadyDecided{Outcome: "APPROVED"}, 409, "already_decided", "This claim was already approved."},
		"decided, wrapped":   {fmt.Errorf("reject: %w", repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Kamal Silva"}), 409, "already_decided", "This claim was already approved by Kamal Silva."},
		"withdrawn":          {repository.ErrClaimWithdrawn, 409, "claim_withdrawn", "The employee withdrew this claim."},
		"state conflict":     {repository.ErrStateConflict, 409, "state_conflict", "This claim changed since you opened it. Reload it and try again."},
		"database":           {fmt.Errorf("update: %w", dup), 500, "", ErrMsgInternal},
	} {
		svc := &fakeApprovalService{rejectErr: tc.err}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).rejectAs(leadUser, "RW-0012", rejectBody)
		if got := decode[errorBody](t, rec); rec.Code != tc.status || got.ErrorCode != tc.code || got.Message != tc.msg {
			t.Errorf("%s: %d %s, want %d %q %q", name, rec.Code, rec.Body, tc.status, tc.code, tc.msg)
		}
		if strings.Contains(rec.Body.String(), "example.com") || strings.Contains(rec.Body.String(), "wso2.com") {
			t.Errorf("%s: an address is in the answer: %s", name, rec.Body)
		}
	}
	if out := logs.String(); strings.Contains(out, "lead@wso2.com") || !strings.Contains(out, "mysql error 1062") || strings.Contains(out, "claim_rejected") {
		t.Errorf("the log should hold the error number, no address and no claim_rejected line: %s", out)
	}
}

// The body is checked before the service is asked: the claim number is RW- and four digits or more, version is
// there and 1 or more, and nothing unknown is in it. A missing reason is the service's to refuse (reason_required).
func TestRejectBodyRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ claimNo, body string }{
		"bad claim number":  {"RW-12x", rejectBody},
		"short number":      {"RW-123", rejectBody},
		"lower case number": {"rw-0012", rejectBody},
		"no body":           {"RW-0012", ""},
		"not json":          {"RW-0012", "version=1"},
		"empty object":      {"RW-0012", `{}`},
		"no version":        {"RW-0012", `{"reason": "Not job-related."}`},
		"null version":      {"RW-0012", `{"version": null, "reason": "No."}`},
		"version 0":         {"RW-0012", `{"version": 0, "reason": "No."}`},
		"negative version":  {"RW-0012", `{"version": -1, "reason": "No."}`},
		"text version":      {"RW-0012", `{"version": "1", "reason": "No."}`},
		"fraction version":  {"RW-0012", `{"version": 1.5, "reason": "No."}`},
		"reason not text":   {"RW-0012", `{"version": 1, "reason": 7}`},
		"unknown field":     {"RW-0012", `{"version": 1, "reason": "No.", "outcome": "APPROVED"}`},
		"trailing data":     {"RW-0012", `{"version": 1, "reason": "No."} {}`},
	} {
		svc := &fakeApprovalService{rejected: rejectedItem()}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).rejectAs(leadUser, tc.claimNo, tc.body)
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message == "" || got.ErrorCode != "" || len(svc.rejects) != 0 {
			t.Errorf("%s: %d %s, %d service calls; want 400 with no errorCode and no service call", name, rec.Code, rec.Body, len(svc.rejects))
		}
	}
	// An absent reason is handed over as "": the service refuses it with its own code.
	svc := &fakeApprovalService{rejected: rejectedItem()}
	approvalsHandler(svc, &fakeQueues{}, noURLs()).rejectAs(leadUser, "RW-0012", `{"version": 3}`)
	if len(svc.rejects) != 1 || svc.rejects[0].reason != "" || svc.rejects[0].version != 3 {
		t.Errorf("a body with no reason: %+v", svc.rejects)
	}
}

// approvedItem is the claim of decidedItem as the store returns it straight after lead@wso2.com approved it:
// APPROVED at version 2, with the decision, the APPROVED line in its history and its payment, which nothing has paid.
func approvedItem(payment *repository.Payment) *repository.Claim {
	c := decidedItem()
	c.ClaimNo, c.Status, c.DecisionReason, c.Payment = "RW-0012", claims.StatusApproved, "", payment
	c.History[1].Type = repository.EventApproved
	return &c
}

// approve posts body to /approvals/claims/{claimNo}/approval as user.
func (h *ApprovalsHandler) approveAs(user *reqctx.User, claimNo, body string) *httptest.ResponseRecorder {
	const route = "/approvals/claims/:claimNo/approval"
	return do(testRouter(user, http.MethodPost, route, h.Approve), http.MethodPost, "/approvals/claims/"+claimNo+"/approval", body)
}

const approveBody = `{"version": 1}`

// An approval answers the claim as the approver sees it afterwards: APPROVED, with its decision (outcome, who,
// when, no reason), its new version, canDecide false, the history line "you" for the decider and its payment,
// which is always PENDING with no paid time: the retry job pays it after the answer, so the request never waits for
// the coins. The service is handed the viewer the token makes, the decider (the token's address and name), the
// claim number and the version as sent.
func TestApproveSucceeds(t *testing.T) {
	type answer struct {
		ClaimNo   string `json:"claimNo"`
		Status    string `json:"status"`
		Version   int    `json:"version"`
		CanDecide *bool  `json:"canDecide"`
		Decision  struct {
			Outcome string  `json:"outcome"`
			Reason  *string `json:"reason"`
			ByName  *string `json:"byName"`
			At      string  `json:"at"`
		} `json:"decision"`
		Payment *struct {
			Status string  `json:"status"`
			PaidAt *string `json:"paidAt"`
		} `json:"payment"`
		History []struct {
			Type string `json:"type"`
			By   string `json:"by"`
		} `json:"history"`
	}
	svc := &fakeApprovalService{approved: approvedItem(&repository.Payment{Status: repository.PaymentPending})}
	rec := approvalsHandler(svc, &fakeQueues{}, &fakeSigner{}).approveAs(leadUser, "RW-0012", approveBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := decode[answer](t, rec)
	if got.ClaimNo != "RW-0012" || got.Status != "APPROVED" || got.Version != 2 || got.CanDecide == nil || *got.CanDecide {
		t.Errorf("claim = %+v", got)
	}
	if d := got.Decision; d.Outcome != "APPROVED" || d.Reason != nil || d.ByName == nil || *d.ByName != "Nimal Perera" || d.At != "2027-03-04T09:30:00Z" {
		t.Errorf("decision = %+v", d)
	}
	if got.Payment == nil || got.Payment.Status != "PENDING" || got.Payment.PaidAt != nil {
		t.Errorf("payment = %+v, want PENDING with no paid time", got.Payment)
	}
	if len(got.History) != 2 || got.History[1].Type != "APPROVED" || got.History[1].By != "you" {
		t.Errorf("history = %+v", got.History)
	}
	// The payment is its status and paid time and nothing else: a fresh one is PENDING with a null time.
	if raw := rec.Body.String(); !strings.Contains(raw, `"payment":{"status":"PENDING","paidAt":null}`) {
		t.Errorf("the answer's payment is not PENDING with no paid time: %s", raw)
	}
	// It says nothing about the wallets, the reference, the attempts or why one failed.
	if raw := rec.Body.String(); strings.Contains(raw, "insufficient") || strings.Contains(raw, "failureCode") || strings.Contains(raw, "reference") ||
		strings.Contains(raw, "lead@wso2.com") || strings.Contains(raw, "po@wso2.com") {
		t.Errorf("more than the payment's state is in the answer: %s", raw)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("the handler set Cache-Control %q; NoStore does", cc)
	}

	svc = &fakeApprovalService{approved: approvedItem(&repository.Payment{Status: repository.PaymentPending})}
	approvalsHandler(svc, &fakeQueues{}, noURLs()).approveAs(leadUser, "RW-0012", `{"version": 4}`)
	approvalsHandler(svc, &fakeQueues{}, noURLs()).approveAs(peopleOpsHouse, "RW-0012", approveBody)
	want := []approveCall{
		{viewer: approvals.Viewer{Email: "lead@wso2.com", Houses: []int{}, GroupedHouses: []int{3, 4}}, d: repository.Decider{Email: "lead@wso2.com", Name: "Nimal Perera"}, claimNo: "RW-0012", version: 4},
		{viewer: approvals.Viewer{Email: "po@wso2.com", PeopleOps: true, Houses: []int{3}, GroupedHouses: []int{3, 4}}, d: repository.Decider{Email: "po@wso2.com"}, claimNo: "RW-0012", version: 1},
	}
	if !reflect.DeepEqual(svc.approves, want) {
		t.Errorf("service was handed %+v, want %+v (a decider with no name on the token is handed over with none)", svc.approves, want)
	}
}

// Every refusal of an approval, with the status, errorCode and message of a rejection's: the same function maps
// both, and three that only an approval has: the claim the service rejected instead because its employee has left
// (409 claimant_left, the message the approver is shown), the approval refused because HR has no record of the
// employee (409 claimant_not_found) and HR down (503 hr_unavailable). The messages are the handler's
// fixed ones; the answer never carries an address, and the log holds the error number of a database failure and the
// status of HR's, no address and no claim_approved line (the service logs that, once the approval is stored).
func TestApproveMapping(t *testing.T) {
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'lead@example.com' for key 'rw_payments.uq_payments_reference'"}
	hrDown := fmt.Errorf("%w: %w", approvals.ErrHRUnavailable, &apierror.Error{StatusCode: 502, Body: "no employee lead@example.com"})
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"own claim":          {approvals.ErrOwnClaim, 403, "own_claim", "You can't decide your own claim."},
		"own claim, wrapped": {fmt.Errorf("approve: %w", approvals.ErrOwnClaim), 403, "own_claim", "You can't decide your own claim."},
		"not found":          {repository.ErrNotFound, 404, "", ErrMsgNotFound},
		"not found, wrapped": {fmt.Errorf("read: %w", repository.ErrNotFound), 404, "", ErrMsgNotFound},
		"approved by":        {repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}, 409, "already_decided", "This claim was already approved by Nimal Perera."},
		"approved, no name":  {repository.ErrAlreadyDecided{Outcome: "APPROVED"}, 409, "already_decided", "This claim was already approved."},
		"rejected by":        {repository.ErrAlreadyDecided{Outcome: "REJECTED", ByName: "Kamal Silva"}, 409, "already_decided", "This claim was already rejected by Kamal Silva."},
		"rejected, no name":  {repository.ErrAlreadyDecided{Outcome: "REJECTED"}, 409, "already_decided", "This claim was already rejected."},
		"decided, wrapped":   {fmt.Errorf("approve: %w", repository.ErrAlreadyDecided{Outcome: "APPROVED", ByName: "Nimal Perera"}), 409, "already_decided", "This claim was already approved by Nimal Perera."},
		"withdrawn":          {repository.ErrClaimWithdrawn, 409, "claim_withdrawn", "The employee withdrew this claim."},
		"state conflict":     {repository.ErrStateConflict, 409, "state_conflict", "This claim changed since you opened it. Reload it and try again."},
		"claimant left":      {approvals.ErrClaimantLeft, 409, "claimant_left", "This employee has left WSO2, so the claim was rejected and no coins will be paid."},
		"left, wrapped":      {fmt.Errorf("approve: %w", approvals.ErrClaimantLeft), 409, "claimant_left", "This employee has left WSO2, so the claim was rejected and no coins will be paid."},
		"no HR record":       {approvals.ErrClaimantNotFound, 409, "claimant_not_found", "HR has no record of this employee, so the claim can't be approved now. It is still waiting; check with People Operations."},
		"HR down":            {hrDown, 503, "hr_unavailable", "The employee's HR record can't be read right now, so the claim can't be approved. Please try again later."},
		"database":           {fmt.Errorf("insert: %w", dup), 500, "", ErrMsgInternal},
	} {
		svc := &fakeApprovalService{approveErr: tc.err}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).approveAs(leadUser, "RW-0012", approveBody)
		if got := decode[errorBody](t, rec); rec.Code != tc.status || got.ErrorCode != tc.code || got.Message != tc.msg {
			t.Errorf("%s: %d %s, want %d %q %q", name, rec.Code, rec.Body, tc.status, tc.code, tc.msg)
		}
		if strings.Contains(rec.Body.String(), "example.com") || strings.Contains(rec.Body.String(), "wso2.com") {
			t.Errorf("%s: an address is in the answer: %s", name, rec.Body)
		}
	}
	if out := logs.String(); strings.Contains(out, "lead@example.com") || !strings.Contains(out, "mysql error 1062") || strings.Contains(out, "claim_approved") {
		t.Errorf("the log should hold the error number, no address and no claim_approved line: %s", out)
	}
	if out := logs.String(); !strings.Contains(out, "approvals: HR failed while approving a claim") || !strings.Contains(out, "upstream returned 502") {
		t.Errorf("the HR failure should be logged by its status, never its body: %s", out)
	}
}

// The body is checked before the service is asked: the claim number is RW- and four digits or more, version is
// there and 1 or more, and nothing unknown is in it (a reason has no place in an approval).
func TestApproveBodyRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ claimNo, body string }{
		"bad claim number":  {"RW-12x", approveBody},
		"short number":      {"RW-123", approveBody},
		"lower case number": {"rw-0012", approveBody},
		"no body":           {"RW-0012", ""},
		"not json":          {"RW-0012", "version=1"},
		"empty object":      {"RW-0012", `{}`},
		"null version":      {"RW-0012", `{"version": null}`},
		"version 0":         {"RW-0012", `{"version": 0}`},
		"negative version":  {"RW-0012", `{"version": -1}`},
		"text version":      {"RW-0012", `{"version": "1"}`},
		"fraction version":  {"RW-0012", `{"version": 1.5}`},
		"a reason":          {"RW-0012", `{"version": 1, "reason": "Fine."}`},
		"unknown field":     {"RW-0012", `{"version": 1, "outcome": "APPROVED"}`},
		"trailing data":     {"RW-0012", `{"version": 1} {}`},
	} {
		svc := &fakeApprovalService{approved: approvedItem(nil)}
		rec := approvalsHandler(svc, &fakeQueues{}, noURLs()).approveAs(leadUser, tc.claimNo, tc.body)
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message == "" || got.ErrorCode != "" || len(svc.approves) != 0 {
			t.Errorf("%s: %d %s, %d service calls; want 400 with no errorCode and no service call", name, rec.Code, rec.Body, len(svc.approves))
		}
	}
}
