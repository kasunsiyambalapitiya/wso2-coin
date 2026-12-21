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
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
)

// Messages and codes of sending a claim (backend-spec §6.1). The rule refusals carry their own message
// (*claims.Error); the hackathon refusal names the claim that holds the name, and the waiting cap's message names the
// cap (ErrMsgWaitingLimitReached, below).
const (
	ErrMsgUnknownActivity   = "activityId is not an activity in the catalog."
	ErrMsgEvidenceNotUsable = "One of the files can't be sent with this claim any more. Remove it and upload it again."
	ErrMsgNotActiveEmployee = "Only current employees can claim coins."
	ErrMsgWalletNotOwned    = "That wallet isn't one of yours any more. Pick another."
	ErrMsgNoWallet          = "You need a wallet to claim coins."
	ErrMsgNoLead            = "HR has no lead on your record, so no one can approve this claim. Ask People Operations to add your lead, then send it again."
	ErrMsgLimitReached      = "You have already used this activity's yearly limit for that year."
	ErrMsgActivityInactive  = "This activity can no longer be claimed."
	ErrMsgHRUnavailable     = "Your HR record can't be read right now, so the claim can't be sent. Please try again later."
	ErrMsgClaimBusy         = "Another claim of yours is still being sent. Try again in a moment."
	errMsgBadYear           = "year must be a year from 2000 to 2100."
	errMsgBadStatus         = "status must be WAITING, APPROVED, REJECTED or WITHDRAWN."
	errMsgBadClaimNo        = "Invalid claim number."
	ErrMsgStateConflict     = "This claim is no longer waiting, so it can't be withdrawn."

	CodeEvidenceNotUsable   = "evidence_not_usable"
	CodeNotActiveEmployee   = "not_active_employee"
	CodeWalletNotOwned      = "wallet_not_owned"
	CodeNoWallet            = "no_wallet"
	CodeNoLead              = "no_lead"
	CodeLimitReached        = "limit_reached"
	CodeWaitingLimitReached = "waiting_limit_reached"
	CodeEventAlreadyClaimed = "event_already_claimed"
	CodeActivityInactive    = "activity_inactive"
	CodeStateConflict       = "state_conflict"
	CodeClaimBusy           = "claim_busy"
)

// ErrMsgWaitingLimitReached is the waiting cap's message (repository.ErrWaitingLimitReached, 409
// waiting_limit_reached), formatted with the cap, REWARDS_MAX_WAITING_CLAIMS.
const ErrMsgWaitingLimitReached = "You have %d claims waiting for a decision. Withdraw one or wait for a decision, then send this claim."

// The years GET /users/me/limits answers for.
const (
	minLimitYear = 2000
	maxLimitYear = 2100
)

// ClaimSubmitter sends a claim (submit.Service).
type ClaimSubmitter interface {
	Submit(ctx context.Context, user *reqctx.User, req submit.Request) (*repository.Claim, bool, error)
}

// ClaimStore reads a user's claims and yearly limits (repository.Store). ListClaims answers one page of the
// claims in one state ("" for every state), the number in that list and the number in each state (the four
// states, whatever the filter). ClaimDetail returns repository.ErrNotFound for someone else's claim.
// WithdrawClaim moves a waiting claim to WITHDRAWN and returns it; it returns repository.ErrNotFound for
// someone else's claim and repository.ErrStateConflict for one that is no longer waiting.
type ClaimStore interface {
	Limits(ctx context.Context, email string, year int) ([]repository.Limit, error)
	ListClaims(ctx context.Context, email, status string, limit, offset int) ([]repository.Claim, int, map[string]int, error)
	ClaimDetail(ctx context.Context, email, claimNo string) (*repository.Claim, error)
	WithdrawClaim(ctx context.Context, email, claimNo, actorName string) (*repository.Claim, error)
}

// ReadSigner signs the read URL of an evidence file (evidence.Client). It answers nil when evidence storage is
// off or holds no signing key.
type ReadSigner interface {
	ReadURL(ctx context.Context, path, fileName string, ttl time.Duration) *string
}

// evidenceReadTTL is how long a read URL on GET /claims/{claimNo} works (backend-spec §8.4).
const evidenceReadTTL = 15 * time.Minute

// ClaimsHandler serves POST /claims, GET /claims, GET /claims/{claimNo}, POST /claims/{claimNo}/withdrawal and
// GET /users/me/limits.
type ClaimsHandler struct {
	submit ClaimSubmitter
	store  ClaimStore
	urls   ReadSigner
	now    func() time.Time
}

// NewClaimsHandler builds the handler.
func NewClaimsHandler(s ClaimSubmitter, store ClaimStore, urls ReadSigner) *ClaimsHandler {
	return &ClaimsHandler{submit: s, store: store, urls: urls, now: time.Now}
}

// createClaimJSON is the POST /claims body (backend-spec §6.3). Unknown fields are refused.
type createClaimJSON struct {
	ClientRequestID string   `json:"clientRequestId"`
	ActivityID      string   `json:"activityId"`
	DateCompleted   string   `json:"dateCompleted"`
	Note            string   `json:"note"`
	WalletAddress   string   `json:"walletAddress"`
	EvidenceIDs     []string `json:"evidenceIds"`
	Links           []string `json:"links"`
	OrganizerEmail  *string  `json:"organizerEmail"`
	EventName       *string  `json:"eventName"`
}

// Create sends a claim (POST /claims): 201 with the new claim, or 200 with the claim an earlier send of the same
// clientRequestId made. The field checks are the service's, so the body is handed over as decoded.
func (h *ClaimsHandler) Create(c *gin.Context) {
	var body createClaimJSON
	if !readJSON(c, &body) {
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	claim, replayed, err := h.submit.Submit(ctx, u, submit.Request{
		ClientRequestID: body.ClientRequestID, ActivityID: body.ActivityID, DateCompleted: body.DateCompleted,
		Note: body.Note, WalletAddress: body.WalletAddress, EvidenceIDs: body.EvidenceIDs, Links: body.Links,
		OrganizerEmail: body.OrganizerEmail, EventName: body.EventName,
	})
	if err != nil {
		writeSubmitError(c, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(c, status, claimToJSON(claim, u.Email, nil))
}

// writeSubmitError answers a refused send with the status and errorCode of backend-spec §6.1. An upstream
// failure is logged by its status only; anything unexpected is the fixed 500.
func writeSubmitError(c *gin.Context, err error) {
	var (
		rule    *claims.Error
		invalid *submit.InvalidError
		held    repository.ErrEventClaimed
		waiting repository.ErrWaitingLimitReached
	)
	switch {
	case errors.As(err, &rule):
		writeErrorCode(c, http.StatusBadRequest, rule.Message, rule.Code)
	case errors.As(err, &invalid):
		writeError(c, http.StatusBadRequest, invalid.Message)
	case errors.Is(err, submit.ErrUnknownActivity):
		writeError(c, http.StatusBadRequest, ErrMsgUnknownActivity)
	case errors.Is(err, repository.ErrEvidenceNotUsable):
		writeErrorCode(c, http.StatusBadRequest, ErrMsgEvidenceNotUsable, CodeEvidenceNotUsable)
	case errors.Is(err, submit.ErrNotActive):
		writeErrorCode(c, http.StatusForbidden, ErrMsgNotActiveEmployee, CodeNotActiveEmployee)
	case errors.Is(err, submit.ErrWalletNotOwned):
		writeErrorCode(c, http.StatusForbidden, ErrMsgWalletNotOwned, CodeWalletNotOwned)
	case errors.Is(err, repository.ErrLimitReached):
		writeErrorCode(c, http.StatusConflict, ErrMsgLimitReached, CodeLimitReached)
	case errors.As(err, &waiting):
		writeErrorCode(c, http.StatusConflict, fmt.Sprintf(ErrMsgWaitingLimitReached, waiting.Max), CodeWaitingLimitReached)
	case errors.As(err, &held):
		writeErrorCode(c, http.StatusConflict, held.Error(), CodeEventAlreadyClaimed)
	case errors.Is(err, submit.ErrNoWallet):
		writeErrorCode(c, http.StatusConflict, ErrMsgNoWallet, CodeNoWallet)
	case errors.Is(err, submit.ErrNoLead):
		writeErrorCode(c, http.StatusConflict, ErrMsgNoLead, CodeNoLead)
	case errors.Is(err, repository.ErrActivityInactive):
		writeErrorCode(c, http.StatusConflict, ErrMsgActivityInactive, CodeActivityInactive)
	case errors.Is(err, submit.ErrHRUnavailable):
		slog.ErrorContext(c.Request.Context(), "claims: HR failed while sending a claim", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgHRUnavailable, CodeHRUnavailable)
	case errors.Is(err, submit.ErrCoinsUnavailable):
		slog.ErrorContext(c.Request.Context(), "claims: transaction-service failed while sending a claim", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgCoinsUnavailable, CodeCoinsUnavailable)
	case errors.Is(err, repository.ErrClaimantBusy):
		// Nothing was stored, so a retry is safe, as with the catalog's lock (503 catalog_busy). A wait this long
		// means a send is stuck, so it is logged, without the sender.
		slog.WarnContext(c.Request.Context(), "claims: the sender's lock was busy for the whole wait")
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgClaimBusy, CodeClaimBusy)
	default:
		writeInternal(c, "claims: send failed", err)
	}
}

// limitJSON is one row of GET /users/me/limits.
type limitJSON struct {
	ActivityID string `json:"activityId"`
	MaxPerYear int    `json:"maxPerYear"`
	Used       int    `json:"used"`
}

// Limits answers GET /users/me/limits?year=: every active activity with a yearly limit and how many of its
// slots the caller's waiting and approved claims hold in that year. year defaults to the current UTC year.
func (h *ClaimsHandler) Limits(c *gin.Context) {
	year := h.now().UTC().Year()
	if raw, ok := c.GetQuery("year"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < minLimitYear || n > maxLimitYear {
			writeError(c, http.StatusBadRequest, errMsgBadYear)
			return
		}
		year = n
	}
	ctx := c.Request.Context()
	rows, err := h.store.Limits(ctx, reqctx.UserFrom(ctx).Email, year)
	if err != nil {
		writeInternal(c, "claims: read limits failed", err)
		return
	}
	out := make([]limitJSON, 0, len(rows))
	for _, r := range rows {
		out = append(out, limitJSON{ActivityID: r.ActivityID, MaxPerYear: r.MaxPerYear, Used: r.Used})
	}
	writeJSON(c, http.StatusOK, out)
}

// claimSummaryJSON is a claim as a list shows it: the Claim of backend-spec §6.3 without note, evidence, links
// and history. It never carries an email: not the approver's, the decider's or the claimant's. payment is set for
// an approved claim only.
type claimSummaryJSON struct {
	ClaimNo       string             `json:"claimNo"`
	Status        string             `json:"status"`
	Activity      claimActivityJSON  `json:"activity"`
	Coins         int                `json:"coins"`
	DateCompleted string             `json:"dateCompleted"`
	WalletAddress string             `json:"walletAddress"`
	Approver      claimApproverJSON  `json:"approver"`
	EventName     *string            `json:"eventName"`
	Decision      *claimDecisionJSON `json:"decision"`
	Payment       *claimPaymentJSON  `json:"payment"`
	CreatedAt     time.Time          `json:"createdAt"`
	UpdatedAt     time.Time          `json:"updatedAt"`
}

// claimJSON is the whole Claim: the summary and what a list leaves out. evidenceDeletedAt is when the evidence_retention
// job deleted the claim's uploaded files (evidence is empty then, and the history ends with EVIDENCE_DELETED); null for
// a claim that keeps its files.
type claimJSON struct {
	claimSummaryJSON
	Note              string              `json:"note"`
	Evidence          []claimEvidenceJSON `json:"evidence"`
	Links             []string            `json:"links"`
	History           []claimEventJSON    `json:"history"`
	EvidenceDeletedAt *time.Time          `json:"evidenceDeletedAt"`
}

type claimActivityJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Category    string `json:"category"`
	Subcategory string `json:"subcategory"`
}

// claimApproverJSON: name is set for a lead or an organizer, house for a House claim.
type claimApproverJSON struct {
	Kind  string  `json:"kind"`
	Name  *string `json:"name"`
	House *string `json:"house"`
}

type claimDecisionJSON struct {
	Outcome string    `json:"outcome"`
	Reason  *string   `json:"reason"`
	ByName  *string   `json:"byName"`
	At      time.Time `json:"at"`
}

// claimPaymentJSON is where an approved claim's coins are: PENDING until they arrive, then PAID with the time. A
// payment that failed is PENDING too (the coins are on the way until People Operations has dealt with it), and
// nothing else of it is told: not its wallets, its reference, its attempts or why one failed.
type claimPaymentJSON struct {
	Status string     `json:"status"`
	PaidAt *time.Time `json:"paidAt"`
}

// claimEvidenceJSON: url is a 15-minute read URL on GET /claims/{claimNo} only, else null.
type claimEvidenceJSON struct {
	ID          string  `json:"id"`
	FileName    string  `json:"fileName"`
	SizeBytes   int64   `json:"sizeBytes"`
	ContentType string  `json:"contentType"`
	URL         *string `json:"url"`
}

// claimEventJSON: by is "you" for the caller, else the actor's name; "" for EVIDENCE_DELETED, which no person made.
type claimEventJSON struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
	By   string    `json:"by"`
}

// claimSummary renders c as a list shows it.
func claimSummary(c *repository.Claim) claimSummaryJSON {
	out := claimSummaryJSON{
		ClaimNo: c.ClaimNo, Status: c.Status,
		Activity:      claimActivityJSON{ID: c.ActivityID, Name: c.ActivityName, Category: c.CategoryName, Subcategory: c.SubcategoryName},
		Coins:         c.Coins,
		DateCompleted: c.DateCompleted.Format(time.DateOnly),
		WalletAddress: c.WalletAddress,
		Approver:      claimApproverJSON{Kind: string(c.ApproverKind)},
		EventName:     nullable(c.EventName),
		Payment:       claimPayment(c),
		CreatedAt:     c.CreatedAt.UTC(), UpdatedAt: c.UpdatedAt.UTC(),
	}
	switch c.ApproverKind {
	case catalog.ApproverLead, catalog.ApproverOrganizer:
		out.Approver.Name = nullable(c.ApproverName)
	case catalog.ApproverHouseOrPeopleOps:
		out.Approver.House = nullable(c.HouseName)
	}
	if (c.Status == claims.StatusApproved || c.Status == claims.StatusRejected) && c.DecidedAt != nil {
		d := &claimDecisionJSON{Outcome: c.Status, ByName: nullable(c.DecidedByName), At: c.DecidedAt.UTC()}
		if c.Status == claims.StatusRejected {
			d.Reason = nullable(c.DecisionReason)
		}
		out.Decision = d
	}
	return out
}

// claimPayment is the payment of c as its claimant is told it: nil unless c is approved and has one.
func claimPayment(c *repository.Claim) *claimPaymentJSON {
	if c.Status != claims.StatusApproved || c.Payment == nil {
		return nil
	}
	if c.Payment.Status != repository.PaymentPaid {
		return &claimPaymentJSON{Status: repository.PaymentPending}
	}
	out := &claimPaymentJSON{Status: repository.PaymentPaid}
	if c.Payment.PaidAt != nil {
		at := c.Payment.PaidAt.UTC()
		out.PaidAt = &at
	}
	return out
}

// claimToJSON renders c for callerEmail, the claimant. Each file's url is what sign answers for its blob path
// and name; a nil sign leaves every url null, as a send and a list do (backend-spec §6.3).
func claimToJSON(c *repository.Claim, callerEmail string, sign func(path, fileName string) *string) claimJSON {
	out := claimJSON{
		claimSummaryJSON: claimSummary(c),
		Note:             c.Note,
		Evidence:         make([]claimEvidenceJSON, 0, len(c.Evidence)),
		Links:            make([]string, 0, len(c.Links)),
		History:          make([]claimEventJSON, 0, len(c.History)),
	}
	for _, f := range c.Evidence {
		e := claimEvidenceJSON{ID: f.ID, FileName: f.FileName, SizeBytes: f.SizeBytes, ContentType: f.ContentType}
		if sign != nil {
			e.URL = sign(f.BlobPath, f.FileName)
		}
		out.Evidence = append(out.Evidence, e)
	}
	out.Links = append(out.Links, c.Links...)
	for _, e := range c.History {
		by := e.ActorName
		if e.ActorEmail != "" && e.ActorEmail == callerEmail {
			by = "you"
		}
		out.History = append(out.History, claimEventJSON{Type: e.Type, At: e.At.UTC(), By: by})
	}
	if c.EvidenceDeletedAt != nil {
		at := c.EvidenceDeletedAt.UTC()
		out.EvidenceDeletedAt = &at
	}
	return out
}

// claimCountsJSON is how many claims the caller has in each state. The four keys are always there.
type claimCountsJSON struct {
	Waiting   int `json:"WAITING"`
	Approved  int `json:"APPROVED"`
	Rejected  int `json:"REJECTED"`
	Withdrawn int `json:"WITHDRAWN"`
}

// claimListJSON is the GET /claims body.
type claimListJSON struct {
	Items  []claimSummaryJSON `json:"items"`
	Total  int                `json:"total"`
	Counts claimCountsJSON    `json:"counts"`
}

// statusFilter reads ?status=: "" for none, else one of the four claim states, whatever its case.
func statusFilter(c *gin.Context) (string, bool) {
	raw := c.Query("status")
	if raw == "" {
		return "", true
	}
	switch status := strings.ToUpper(raw); status {
	case claims.StatusWaiting, claims.StatusApproved, claims.StatusRejected, claims.StatusWithdrawn:
		return status, true
	}
	writeError(c, http.StatusBadRequest, errMsgBadStatus)
	return "", false
}

// List answers GET /claims?status=&limit=&offset=: one page of the caller's claims, newest first, without
// their note, files, links or history (GET /claims/{claimNo} has those), the number of claims in the list
// and the number in each state. The answer is personal and changes as claims are decided, so it is not cached.
func (h *ClaimsHandler) List(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	status, ok := statusFilter(c)
	if !ok {
		return
	}
	limit, offset, ok := paging(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	rows, total, counts, err := h.store.ListClaims(ctx, reqctx.UserFrom(ctx).Email, status, limit, offset)
	if err != nil {
		writeInternal(c, "claims: list failed", err)
		return
	}
	out := claimListJSON{
		Items: make([]claimSummaryJSON, 0, len(rows)), Total: total,
		Counts: claimCountsJSON{
			Waiting: counts[claims.StatusWaiting], Approved: counts[claims.StatusApproved],
			Rejected: counts[claims.StatusRejected], Withdrawn: counts[claims.StatusWithdrawn],
		},
	}
	for i := range rows {
		out.Items = append(out.Items, claimSummary(&rows[i]))
	}
	writeJSON(c, http.StatusOK, out)
}

// Get answers GET /claims/{claimNo}: the caller's claim with its note, links, history and every file with a
// 15-minute read URL (null when evidence storage is off). A malformed number is 400 before the store is
// asked; someone else's claim and an unknown one are the same 404. Not cached: it carries signed URLs.
func (h *ClaimsHandler) Get(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	claim, err := h.store.ClaimDetail(ctx, u.Email, claimNo)
	if errors.Is(err, repository.ErrNotFound) {
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
		return
	}
	if err != nil {
		writeInternal(c, "claims: read failed", err)
		return
	}
	writeJSON(c, http.StatusOK, claimToJSON(claim, u.Email, h.readURL(ctx)))
}

// readURL signs 15-minute read URLs of evidence files for the request in ctx, which the log line of each names (nil
// when evidence storage is off).
func (h *ClaimsHandler) readURL(ctx context.Context) func(path, fileName string) *string {
	return func(path, fileName string) *string { return h.urls.ReadURL(ctx, path, fileName, evidenceReadTTL) }
}

// Withdraw answers POST /claims/{claimNo}/withdrawal (backend-spec §8.2): it withdraws the caller's waiting
// claim and returns the whole claim as GET does, read URLs included, so the page can replace what it holds. A
// malformed number is 400 before the store is asked; someone else's claim and an unknown number are the same
// 404; a claim that is no longer waiting, or was decided or withdrawn by a parallel request, is 409
// state_conflict. The event is by the caller, named as the token names them. Not cached.
func (h *ClaimsHandler) Withdraw(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	ctx := c.Request.Context()
	u := reqctx.UserFrom(ctx)
	claim, err := h.store.WithdrawClaim(ctx, u.Email, claimNo, displayName(u))
	switch {
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
		return
	case errors.Is(err, repository.ErrStateConflict):
		writeErrorCode(c, http.StatusConflict, ErrMsgStateConflict, CodeStateConflict)
		return
	case err != nil:
		writeInternal(c, "claims: withdraw failed", err)
		return
	}
	slog.InfoContext(ctx, "claim_withdrawn", "claimNo", claim.ClaimNo, "activityId", claim.ActivityID)
	writeJSON(c, http.StatusOK, claimToJSON(claim, u.Email, h.readURL(ctx)))
}

// displayName is the caller's "first last" as the token names them, trimmed; "" when it names neither.
func displayName(u *reqctx.User) string {
	return strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
}
