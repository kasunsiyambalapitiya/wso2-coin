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
	"log/slog"
	"net/http"
	"strconv"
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
// (*claims.Error); the hackathon refusal names the claim that holds the name.
const (
	ErrMsgUnknownActivity   = "activityId is not an activity in the catalog."
	ErrMsgEvidenceNotUsable = "One of the files can't be sent with this claim any more. Remove it and upload it again."
	ErrMsgNotActiveEmployee = "Only current employees can claim coins."
	ErrMsgWalletNotOwned    = "That wallet isn't one of yours any more. Pick another."
	ErrMsgNoWallet          = "You need a wallet to claim coins."
	ErrMsgLimitReached      = "You have already used this activity's yearly limit for that year."
	ErrMsgActivityInactive  = "This activity can no longer be claimed."
	ErrMsgHRUnavailable     = "Your HR record can't be read right now, so the claim can't be sent. Please try again later."
	errMsgBadYear           = "year must be a year from 2000 to 2100."

	CodeEvidenceNotUsable   = "evidence_not_usable"
	CodeNotActiveEmployee   = "not_active_employee"
	CodeWalletNotOwned      = "wallet_not_owned"
	CodeNoWallet            = "no_wallet"
	CodeLimitReached        = "limit_reached"
	CodeEventAlreadyClaimed = "event_already_claimed"
	CodeActivityInactive    = "activity_inactive"
)

// The years GET /users/me/limits answers for.
const (
	minLimitYear = 2000
	maxLimitYear = 2100
)

// ClaimSubmitter sends a claim (submit.Service).
type ClaimSubmitter interface {
	Submit(ctx context.Context, user *reqctx.User, req submit.Request) (*repository.Claim, bool, error)
}

// LimitReader reads a user's yearly limits (repository.Store).
type LimitReader interface {
	Limits(ctx context.Context, email string, year int) ([]repository.Limit, error)
}

// ClaimsHandler serves POST /claims and GET /users/me/limits.
type ClaimsHandler struct {
	submit ClaimSubmitter
	limits LimitReader
	now    func() time.Time
}

// NewClaimsHandler builds the handler.
func NewClaimsHandler(s ClaimSubmitter, l LimitReader) *ClaimsHandler {
	return &ClaimsHandler{submit: s, limits: l, now: time.Now}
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
	writeJSON(c, status, claimToJSON(claim, u.Email))
}

// writeSubmitError answers a refused send with the status and errorCode of backend-spec §6.1. An upstream
// failure is logged by its status only; anything unexpected is the fixed 500.
func writeSubmitError(c *gin.Context, err error) {
	var (
		rule    *claims.Error
		invalid *submit.InvalidError
		held    repository.ErrEventClaimed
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
	case errors.As(err, &held):
		writeErrorCode(c, http.StatusConflict, held.Error(), CodeEventAlreadyClaimed)
	case errors.Is(err, submit.ErrNoWallet):
		writeErrorCode(c, http.StatusConflict, ErrMsgNoWallet, CodeNoWallet)
	case errors.Is(err, repository.ErrActivityInactive):
		writeErrorCode(c, http.StatusConflict, ErrMsgActivityInactive, CodeActivityInactive)
	case errors.Is(err, submit.ErrHRUnavailable):
		slog.ErrorContext(c.Request.Context(), "claims: HR failed while sending a claim", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgHRUnavailable, CodeHRUnavailable)
	case errors.Is(err, submit.ErrCoinsUnavailable):
		slog.ErrorContext(c.Request.Context(), "claims: transaction-service failed while sending a claim", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgCoinsUnavailable, CodeCoinsUnavailable)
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
	rows, err := h.limits.Limits(ctx, reqctx.UserFrom(ctx).Email, year)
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

// claimJSON is the Claim of backend-spec §6.3. It never carries an email: not the approver's, the decider's
// or the claimant's.
type claimJSON struct {
	ClaimNo       string              `json:"claimNo"`
	Status        string              `json:"status"`
	Activity      claimActivityJSON   `json:"activity"`
	Coins         int                 `json:"coins"`
	DateCompleted string              `json:"dateCompleted"`
	Note          string              `json:"note"`
	WalletAddress string              `json:"walletAddress"`
	Approver      claimApproverJSON   `json:"approver"`
	EventName     *string             `json:"eventName"`
	Decision      *claimDecisionJSON  `json:"decision"`
	Evidence      []claimEvidenceJSON `json:"evidence"`
	Links         []string            `json:"links"`
	History       []claimEventJSON    `json:"history"`
	CreatedAt     time.Time           `json:"createdAt"`
	UpdatedAt     time.Time           `json:"updatedAt"`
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

// claimEvidenceJSON: url is a 15-minute read URL on GET /claims/{claimNo} only, else null.
type claimEvidenceJSON struct {
	ID          string  `json:"id"`
	FileName    string  `json:"fileName"`
	SizeBytes   int64   `json:"sizeBytes"`
	ContentType string  `json:"contentType"`
	URL         *string `json:"url"`
}

// claimEventJSON: by is "you" for the caller, else the actor's name.
type claimEventJSON struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
	By   string    `json:"by"`
}

// claimToJSON renders c for callerEmail, the claimant. Evidence carries no read URL.
func claimToJSON(c *repository.Claim, callerEmail string) claimJSON {
	out := claimJSON{
		ClaimNo: c.ClaimNo, Status: c.Status,
		Activity:      claimActivityJSON{ID: c.ActivityID, Name: c.ActivityName, Category: c.CategoryName, Subcategory: c.SubcategoryName},
		Coins:         c.Coins,
		DateCompleted: c.DateCompleted.Format(time.DateOnly),
		Note:          c.Note, WalletAddress: c.WalletAddress,
		Approver:  claimApproverJSON{Kind: string(c.ApproverKind)},
		EventName: nullable(c.EventName),
		Evidence:  make([]claimEvidenceJSON, 0, len(c.Evidence)),
		Links:     make([]string, 0, len(c.Links)),
		History:   make([]claimEventJSON, 0, len(c.History)),
		CreatedAt: c.CreatedAt.UTC(), UpdatedAt: c.UpdatedAt.UTC(),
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
	for _, f := range c.Evidence {
		out.Evidence = append(out.Evidence, claimEvidenceJSON{ID: f.ID, FileName: f.FileName, SizeBytes: f.SizeBytes, ContentType: f.ContentType})
	}
	out.Links = append(out.Links, c.Links...)
	for _, e := range c.History {
		by := e.ActorName
		if e.ActorEmail == callerEmail {
			by = "you"
		}
		out.History = append(out.History, claimEventJSON{Type: e.Type, At: e.At.UTC(), By: by})
	}
	return out
}
