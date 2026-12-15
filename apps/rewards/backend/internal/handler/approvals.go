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
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// Messages and codes of the approver side. The caller's own claim is 403 own_claim; a claim the caller may not see
// is the ordinary 404, as an unknown one is. The "already decided" messages name who decided when the token gave a
// name; they are formats for that name. An approval of a claim whose employee HR no longer lists as Active or Marked
// leaver rejects it instead (409 claimant_left), one whose employee HR has no record of is refused with nothing
// written (409 claimant_not_found), and one whose employee HR cannot read is 503 hr_unavailable.
const (
	ErrMsgOwnClaim              = "You can't decide your own claim."
	ErrMsgAlreadyApprovedBy     = "This claim was already approved by %s."
	ErrMsgAlreadyRejectedBy     = "This claim was already rejected by %s."
	ErrMsgAlreadyApproved       = "This claim was already approved."
	ErrMsgAlreadyRejected       = "This claim was already rejected."
	ErrMsgClaimWithdrawn        = "The employee withdrew this claim."
	ErrMsgDecisionStateConflict = "This claim changed since you opened it. Reload it and try again."
	ErrMsgClaimantLeft          = "This employee has left WSO2, so the claim was rejected and no coins will be paid."
	ErrMsgClaimantNotFound      = "HR has no record of this employee, so the claim can't be approved now. It is still waiting; check with People Operations."
	ErrMsgApprovalHRUnavailable = "The employee's HR record can't be read right now, so the claim can't be approved. Please try again later."
	errMsgBadActivityFilter     = "activityId must be an activity id."
	errMsgBadCategoryFilter     = "categoryId must be a category id."
	errMsgBadVersion            = "version is required and must be 1 or more."

	CodeOwnClaim         = "own_claim"
	CodeAlreadyDecided   = "already_decided"
	CodeClaimWithdrawn   = "claim_withdrawn"
	CodeClaimantLeft     = "claimant_left"
	CodeClaimantNotFound = "claimant_not_found"
)

// ApprovalService is the approver detail and the decisions on a claim (approvals.Service). Detail returns
// approvals.ErrOwnClaim for the viewer's own claim and repository.ErrNotFound for an unknown claim or one the
// viewer may not view. Reject rejects a claim the viewer saw at version: it returns the claim as it is
// afterwards, or an *approvals.Error for a reason that is missing or too long, approvals.ErrOwnClaim,
// repository.ErrNotFound for an unknown claim or one the viewer may not decide, and the store's refusals
// repository.ErrAlreadyDecided, repository.ErrClaimWithdrawn and repository.ErrStateConflict. Approve approves
// one the same way, without a reason: it returns the claim as it is afterwards, with its payment, PENDING (the retry
// job pays it after the answer), and the same refusals, and two of its own from the claimant's HR status, read fresh:
// approvals.ErrClaimantLeft when it rejected the claim instead, approvals.ErrClaimantNotFound when HR has no record of
// the employee (nothing written), and approvals.ErrHRUnavailable when HR failed.
type ApprovalService interface {
	Detail(ctx context.Context, v approvals.Viewer, claimNo string) (*repository.Claim, error)
	Reject(ctx context.Context, v approvals.Viewer, d repository.Decider, claimNo string, version int, rawReason string) (*repository.Claim, error)
	Approve(ctx context.Context, v approvals.Viewer, d repository.Decider, claimNo string, version int) (*repository.Claim, error)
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
// caller's decisions, one claim and the rejection or approval of one. The route chain sets Cache-Control (NoStore); these
// handlers set no header.
type ApprovalsHandler struct {
	guard  *AccessGuard
	svc    ApprovalService
	queues ApprovalQueues
	urls   ReadSigner
	now    func() time.Time
}

// NewApprovalsHandler builds the handler. guard builds the approvals.Viewer from the token on every request.
func NewApprovalsHandler(guard *AccessGuard, svc ApprovalService, queues ApprovalQueues, urls ReadSigner) *ApprovalsHandler {
	return &ApprovalsHandler{guard: guard, svc: svc, queues: queues, urls: urls, now: time.Now}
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
	Payment       *claimPaymentJSON    `json:"payment"`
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
		Payment: s.Payment, SentAt: s.CreatedAt, Version: c.Version,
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
// 15-minute read URL, null when storage is off or approvals.MayOpenEvidence says no) and whether the caller can
// decide it now. A malformed number is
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
		writeJSON(c, http.StatusOK, h.approvalClaim(c.Request.Context(), claim, u, v))
	}
}

// approvalClaim is claim as its approver u (the viewer v) sees it: the claimant's Claim with "you" on the caller's
// own history lines and its read URLs, which are null unless approvals.MayOpenEvidence lets v open the files now
// (security review TM-20), who sent it, its version and whether v can decide it now.
func (h *ApprovalsHandler) approvalClaim(ctx context.Context, claim *repository.Claim, u *reqctx.User, v approvals.Viewer) approvalClaimJSON {
	sign := noReadURL
	if approvals.MayOpenEvidence(v, claim, h.now()) {
		sign = h.readURL(ctx)
	}
	return approvalClaimJSON{
		claimJSON: claimToJSON(claim, u.Email, sign),
		Employee:  approvalEmployee(claim),
		Version:   claim.Version,
		CanDecide: claim.Status == claims.StatusWaiting && approvals.MayDecide(v, approvals.RouteOf(claim)),
	}
}

// rejectJSON is the POST /approvals/claims/{claimNo}/rejection body. version is the claim's version as the
// approver opened it; reason is checked (and trimmed) by the service.
type rejectJSON struct {
	Version *int   `json:"version"`
	Reason  string `json:"reason"`
}

func (b rejectJSON) validate() error {
	if b.Version == nil || *b.Version < 1 {
		return errors.New(errMsgBadVersion)
	}
	return nil
}

// Reject answers POST /approvals/claims/{claimNo}/rejection {version, reason}: the approver rejects a waiting
// claim they may decide, and the answer is the claim as GET /approvals/claims/{claimNo} returns it afterwards
// (REJECTED, with its decision). A malformed number, a body without a version of 1 or more and an unknown field
// are 400 before the service is asked; every other refusal is writeDecisionError's. The decider is the caller,
// named as the token names them. One line is logged for the decision, by claim number and activity.
func (h *ApprovalsHandler) Reject(c *gin.Context) {
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	var body rejectJSON
	if !readJSON(c, &body) {
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	v := h.guard.Viewer(u)
	claim, err := h.svc.Reject(ctx, v, repository.Decider{Email: u.Email, Name: displayName(u)}, claimNo, *body.Version, body.Reason)
	if err != nil {
		writeDecisionError(c, err)
		return
	}
	slog.InfoContext(ctx, "claim_rejected", "claimNo", claim.ClaimNo, "activityId", claim.ActivityID)
	writeJSON(c, http.StatusOK, h.approvalClaim(c.Request.Context(), claim, u, v))
}

// approveJSON is the POST /approvals/claims/{claimNo}/approval body: the claim's version as the approver opened it.
type approveJSON struct {
	Version *int `json:"version"`
}

func (b approveJSON) validate() error {
	if b.Version == nil || *b.Version < 1 {
		return errors.New(errMsgBadVersion)
	}
	return nil
}

// Approve answers POST /approvals/claims/{claimNo}/approval {version}: the approver approves a waiting claim they
// may decide, and the answer is the claim as GET /approvals/claims/{claimNo} returns it afterwards (APPROVED, with
// its decision and its payment, which is PENDING: the retry job pays it within a minute, so the request does not
// wait for transaction-service and the answer is 200 whatever the payout later does). A malformed number, a body
// without a version of 1 or more and an unknown field (a reason has no place here) are 400 before the service is
// asked; every other refusal is writeDecisionError's, among them the claim the service rejected instead because HR no
// longer lists its employee as Active or Marked leaver (409 claimant_left, the message the approver is shown), the
// approval refused because HR has no record of the employee (409 claimant_not_found) and HR down (503 hr_unavailable). The decider is the caller, named as the token names them. The service logs the decision,
// by claim number and activity.
func (h *ApprovalsHandler) Approve(c *gin.Context) {
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	var body approveJSON
	if !readJSON(c, &body) {
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	v := h.guard.Viewer(u)
	claim, err := h.svc.Approve(ctx, v, repository.Decider{Email: u.Email, Name: displayName(u)}, claimNo, *body.Version)
	if err != nil {
		writeDecisionError(c, err)
		return
	}
	writeJSON(c, http.StatusOK, h.approvalClaim(c.Request.Context(), claim, u, v))
}

// writeDecisionError answers a refused decision (a rejection or an approval) with its status, errorCode
// and fixed message: a reason the rule refused is 400 with the rule's own code and message; the caller's own
// claim is 403 own_claim; a claim they may not decide and an unknown one are the same 404; a claim somebody
// decided first is 409 already_decided (naming them when the token gave a name), one the employee withdrew 409
// claim_withdrawn, and one that changed under the approver 409 state_conflict. An approval the service turned into a
// rejection because the employee has left is 409 claimant_left, one it refused because HR has no record of the
// employee is 409 claimant_not_found, and one it could not check because HR failed is 503
// hr_unavailable (the cause logged through apierror.LogSafe). Anything else is the fixed 500.
func writeDecisionError(c *gin.Context, err error) {
	var (
		rule    *approvals.Error
		decided repository.ErrAlreadyDecided
	)
	switch {
	case errors.As(err, &rule):
		writeErrorCode(c, http.StatusBadRequest, rule.Message, rule.Code)
	case errors.Is(err, approvals.ErrOwnClaim):
		writeErrorCode(c, http.StatusForbidden, ErrMsgOwnClaim, CodeOwnClaim)
	case errors.Is(err, approvals.ErrHRUnavailable):
		slog.ErrorContext(c.Request.Context(), "approvals: HR failed while approving a claim", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgApprovalHRUnavailable, CodeHRUnavailable)
	case errors.Is(err, approvals.ErrClaimantLeft):
		writeErrorCode(c, http.StatusConflict, ErrMsgClaimantLeft, CodeClaimantLeft)
	case errors.Is(err, approvals.ErrClaimantNotFound):
		writeErrorCode(c, http.StatusConflict, ErrMsgClaimantNotFound, CodeClaimantNotFound)
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case errors.As(err, &decided):
		writeErrorCode(c, http.StatusConflict, alreadyDecidedMessage(decided), CodeAlreadyDecided)
	case errors.Is(err, repository.ErrClaimWithdrawn):
		writeErrorCode(c, http.StatusConflict, ErrMsgClaimWithdrawn, CodeClaimWithdrawn)
	case errors.Is(err, repository.ErrStateConflict):
		writeErrorCode(c, http.StatusConflict, ErrMsgDecisionStateConflict, CodeStateConflict)
	default:
		writeInternal(c, "approvals: decide a claim failed", err)
	}
}

// alreadyDecidedMessage says how a claim was decided and, when the token gave the decider a name, by whom.
func alreadyDecidedMessage(d repository.ErrAlreadyDecided) string {
	approved := d.Outcome == claims.StatusApproved
	switch {
	case approved && d.ByName != "":
		return fmt.Sprintf(ErrMsgAlreadyApprovedBy, d.ByName)
	case approved:
		return ErrMsgAlreadyApproved
	case d.ByName != "":
		return fmt.Sprintf(ErrMsgAlreadyRejectedBy, d.ByName)
	}
	return ErrMsgAlreadyRejected
}

// readURL signs 15-minute read URLs of evidence files for the request in ctx, which the log line of each names (nil
// when evidence storage is off).
func (h *ApprovalsHandler) readURL(ctx context.Context) func(path, fileName string) *string {
	return func(path, fileName string) *string { return h.urls.ReadURL(ctx, path, fileName, evidenceReadTTL) }
}

// noReadURL signs nothing: the files of a claim the caller may not open are listed with a null URL.
func noReadURL(string, string) *string { return nil }
