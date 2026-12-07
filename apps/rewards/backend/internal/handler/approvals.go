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
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// Messages and codes of the approver side (plan call 6). A claim the caller may not see is the ordinary 404.
const (
	ErrMsgOwnClaim          = "You can't decide your own claim."
	errMsgBadActivityFilter = "activityId must be an activity id."
	errMsgBadCategoryFilter = "categoryId must be a category id."

	CodeOwnClaim = "own_claim"
)

// ApprovalService is the approver detail (approvals.Service). Detail returns approvals.ErrOwnClaim for the
// viewer's own claim and repository.ErrNotFound for an unknown claim or one the viewer may not view.
type ApprovalService interface {
	Detail(ctx context.Context, v approvals.Viewer, claimNo string) (*repository.Claim, error)
}

// ApprovalQueues are the three lists an approver works from (repository.Store). Each answers one page and the
// number of claims in the list before paging. RoutedQueue is the waiting claims routed to the caller,
// WaitingQueue every waiting claim but the caller's (both oldest first), DecidedBy the claims an address
// decided, the newest decision first.
type ApprovalQueues interface {
	RoutedQueue(ctx context.Context, f repository.QueueFilter) ([]repository.Claim, int, error)
	WaitingQueue(ctx context.Context, f repository.QueueFilter) ([]repository.Claim, int, error)
	DecidedBy(ctx context.Context, email string, limit, offset int) ([]repository.Claim, int, error)
}

// ApprovalsHandler serves the approver side under /approvals: the queue, the list of every waiting claim, the
// caller's decisions and one claim. The route chain sets Cache-Control (NoStore); these handlers set no header.
type ApprovalsHandler struct {
	guard  *AccessGuard
	svc    ApprovalService
	queues ApprovalQueues
	urls   ReadSigner
}

// NewApprovalsHandler builds the handler. guard builds the approvals.Viewer from the token on every request.
func NewApprovalsHandler(guard *AccessGuard, svc ApprovalService, queues ApprovalQueues, urls ReadSigner) *ApprovalsHandler {
	return &ApprovalsHandler{guard: guard, svc: svc, queues: queues, urls: urls}
}

// approvalEmployeeJSON is the claimant, as an approver sees them: the name the token gave when the claim was
// sent (null when it gave none) and the address.
type approvalEmployeeJSON struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

// approvalItemJSON is a claim as an approver's list shows it. The approver is a kind and a name, never an
// address; version is what a decision will be checked against.
type approvalItemJSON struct {
	ClaimNo       string               `json:"claimNo"`
	Status        string               `json:"status"`
	Employee      approvalEmployeeJSON `json:"employee"`
	Activity      claimActivityJSON    `json:"activity"`
	Coins         int                  `json:"coins"`
	DateCompleted string               `json:"dateCompleted"`
	EventName     *string              `json:"eventName"`
	Approver      claimApproverJSON    `json:"approver"`
	Decision      *claimDecisionJSON   `json:"decision"`
	SentAt        time.Time            `json:"sentAt"`
	Version       int                  `json:"version"`
}

// approvalListJSON is the body of the three lists: one page and the size of the list before paging.
type approvalListJSON struct {
	Items []approvalItemJSON `json:"items"`
	Total int                `json:"total"`
}

// approvalClaimJSON is the approver's whole claim: the claimant's Claim and who sent it, the version a decision
// is checked against, and whether the caller can decide it now.
type approvalClaimJSON struct {
	claimJSON
	Employee  approvalEmployeeJSON `json:"employee"`
	Version   int                  `json:"version"`
	CanDecide bool                 `json:"canDecide"`
}

func approvalEmployee(c *repository.Claim) approvalEmployeeJSON {
	return approvalEmployeeJSON{Name: nullable(c.UserName), Email: c.UserEmail}
}

func approvalItem(c *repository.Claim) approvalItemJSON {
	s := claimSummary(c)
	return approvalItemJSON{
		ClaimNo: s.ClaimNo, Status: s.Status, Employee: approvalEmployee(c), Activity: s.Activity, Coins: s.Coins,
		DateCompleted: s.DateCompleted, EventName: s.EventName, Approver: s.Approver, Decision: s.Decision,
		SentAt: s.CreatedAt, Version: c.Version,
	}
}

// queueFilter reads ?activityId=&categoryId=&limit=&offset= and the caller from the token. A filter that is not
// a catalog id, or a page out of range, is 400 before the store is asked; an empty filter is none.
func (h *ApprovalsHandler) queueFilter(c *gin.Context) (repository.QueueFilter, bool) {
	activity, category := c.Query("activityId"), c.Query("categoryId")
	if activity != "" && !catalog.ValidSlug(activity) {
		writeError(c, http.StatusBadRequest, errMsgBadActivityFilter)
		return repository.QueueFilter{}, false
	}
	if category != "" && !catalog.ValidSlug(category) {
		writeError(c, http.StatusBadRequest, errMsgBadCategoryFilter)
		return repository.QueueFilter{}, false
	}
	limit, offset, ok := paging(c)
	if !ok {
		return repository.QueueFilter{}, false
	}
	v := h.guard.Viewer(reqctx.UserFrom(c.Request.Context()))
	return repository.QueueFilter{
		Email: v.Email, PeopleOps: v.PeopleOps, Houses: v.Houses, GroupedHouses: v.GroupedHouses,
		ActivityID: activity, CategoryID: category, Limit: limit, Offset: offset,
	}, true
}

// writeApprovalList answers a list: 200 {items, total}, or the fixed 500 (logged under msg) when the read failed.
func writeApprovalList(c *gin.Context, msg string, rows []repository.Claim, total int, err error) {
	if err != nil {
		writeInternal(c, msg, err)
		return
	}
	out := approvalListJSON{Items: make([]approvalItemJSON, 0, len(rows)), Total: total}
	for i := range rows {
		out.Items = append(out.Items, approvalItem(&rows[i]))
	}
	writeJSON(c, http.StatusOK, out)
}

// Queue answers GET /approvals/queue?activityId=&categoryId=&limit=&offset=: the waiting claims routed to the
// caller, oldest first. Who they are routed to is the caller's token and the claims table, read now.
func (h *ApprovalsHandler) Queue(c *gin.Context) {
	f, ok := h.queueFilter(c)
	if !ok {
		return
	}
	rows, total, err := h.queues.RoutedQueue(c.Request.Context(), f)
	writeApprovalList(c, "approvals: read the queue failed", rows, total, err)
}

// Waiting answers GET /approvals/waiting, the same filters and page: every waiting claim but the caller's,
// oldest first. The route needs People Operations.
func (h *ApprovalsHandler) Waiting(c *gin.Context) {
	f, ok := h.queueFilter(c)
	if !ok {
		return
	}
	rows, total, err := h.queues.WaitingQueue(c.Request.Context(), f)
	writeApprovalList(c, "approvals: read the waiting claims failed", rows, total, err)
}

// Decided answers GET /approvals/decided?limit=&offset=: the claims the caller approved or rejected, the newest
// decision first.
func (h *ApprovalsHandler) Decided(c *gin.Context) {
	limit, offset, ok := paging(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	rows, total, err := h.queues.DecidedBy(ctx, reqctx.UserFrom(ctx).Email, limit, offset)
	writeApprovalList(c, "approvals: read the decided claims failed", rows, total, err)
}

// Get answers GET /approvals/claims/{claimNo}: the claim with its claimant, version, evidence (each file with a
// 15-minute read URL, null when storage is off) and whether the caller can decide it now. A malformed number is
// 400 before the service is asked; the caller's own claim is 403 own_claim; one they may not view, and an
// unknown number, are the same 404.
func (h *ApprovalsHandler) Get(c *gin.Context) {
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	v := h.guard.Viewer(u)
	claim, err := h.svc.Detail(ctx, v, claimNo)
	switch {
	case errors.Is(err, approvals.ErrOwnClaim):
		writeErrorCode(c, http.StatusForbidden, ErrMsgOwnClaim, CodeOwnClaim)
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case err != nil:
		writeInternal(c, "approvals: read a claim failed", err)
	default:
		writeJSON(c, http.StatusOK, approvalClaimJSON{
			claimJSON: claimToJSON(claim, u.Email, h.readURL),
			Employee:  approvalEmployee(claim),
			Version:   claim.Version,
			CanDecide: claim.Status == claims.StatusWaiting && approvals.MayDecide(v, approvals.RouteOf(claim)),
		})
	}
}

// readURL is the 15-minute read URL of an evidence file (nil when evidence storage is off).
func (h *ApprovalsHandler) readURL(path, fileName string) *string {
	return h.urls.ReadURL(path, fileName, evidenceReadTTL)
}
