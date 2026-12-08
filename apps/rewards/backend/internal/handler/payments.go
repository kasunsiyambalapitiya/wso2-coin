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
	"math/big"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Messages and codes of the payments side. A retry that finds the payment paid, or being sent, is a 409 that says so.
const (
	ErrMsgAlreadyPaid       = "This payment was already paid."
	ErrMsgPaymentInProgress = "This payment is being sent. Try again in a minute."
	errMsgBadPaymentStatus  = "status must be PENDING, FAILED or PAID."
	ErrMsgTreasuryDown      = "The treasury can't be reached right now. Please try again later."

	CodeAlreadyPaid       = "already_paid"
	CodePaymentInProgress = "payment_in_progress"
)

// PaymentStore lists the payments and queues one for the retry job (repository.Store). ListPayments returns limit of
// them from offset, in the status asked ("" for the open ones, PENDING and FAILED), the size of the list before
// paging, and how many payments there are in each status. QueuePayment makes the payment of a claim due now, for a
// retry by hand, and returns it as it then reads, or repository.ErrNotFound for an unknown claim or one with no
// payment, repository.ErrAlreadyPaid for one that was paid and repository.ErrPaymentInProgress for one the job is
// sending.
type PaymentStore interface {
	ListPayments(ctx context.Context, status string, limit, offset int) ([]repository.Payment, int, map[string]int, error)
	QueuePayment(ctx context.Context, claimNo string) (*repository.Payment, error)
}

// TreasuryReader reads the treasury wallet's balance (coins.Client).
type TreasuryReader interface {
	MasterBalance(ctx context.Context) (*coins.MasterBalance, error)
}

// TreasuryPin is the treasury guard (payout.TreasuryGuard): Allow runs its check when it is due, State is the result
// of the last one, Refresh runs it now and returns the new state, Pin is the wallet Rewards pays from and IsPin says
// whether an address is that wallet.
type TreasuryPin interface {
	Allow(ctx context.Context) bool
	State() payout.TreasuryState
	Refresh(ctx context.Context) payout.TreasuryState
	Pin() string
	IsPin(addr string) bool
}

// PaymentsHandler serves the People Operations payments under /admin: the list, a retry by hand (which queues the payment
// for the retry job) and the treasury. The route chain sets Cache-Control (NoStore); these handlers set no header.
type PaymentsHandler struct {
	payments   PaymentStore
	treasury   TreasuryReader
	pin        TreasuryPin
	lowBalance int
}

// NewPaymentsHandler builds the handler. lowBalance is REWARDS_TREASURY_LOW_BALANCE: the whole number of coins under
// which the treasury is called low (0 never does).
func NewPaymentsHandler(payments PaymentStore, treasury TreasuryReader, pin TreasuryPin, lowBalance int) *PaymentsHandler {
	return &PaymentsHandler{payments: payments, treasury: treasury, pin: pin, lowBalance: lowBalance}
}

// adminPaymentJSON is a payment as People Operations sees it. The claimant is an address and the name the token gave
// when the claim was sent. walletAddress is the claim's wallet, which the coins go to; the wallet that paid is not
// shown. failureCode is one of payout's codes, never what transaction-service answered.
type adminPaymentJSON struct {
	ClaimNo        string               `json:"claimNo"`
	Employee       approvalEmployeeJSON `json:"employee"`
	ActivityName   string               `json:"activityName"`
	Coins          int                  `json:"coins"`
	WalletAddress  string               `json:"walletAddress"`
	Reference      string               `json:"reference"`
	Status         string               `json:"status"`
	FailureCode    *string              `json:"failureCode"`
	Attempts       int                  `json:"attempts"`
	NextAttemptAt  *time.Time           `json:"nextAttemptAt"`
	FailedSince    *time.Time           `json:"failedSince"`
	PaidAt         *time.Time           `json:"paidAt"`
	ApprovedAt     time.Time            `json:"approvedAt"`
	ApprovedByName *string              `json:"approvedByName"`
}

func adminPayment(p *repository.Payment) adminPaymentJSON {
	return adminPaymentJSON{
		ClaimNo: p.ClaimNo, Employee: approvalEmployeeJSON{Name: nullable(p.UserName), Email: p.UserEmail}, ActivityName: p.ActivityName,
		Coins: p.Amount, WalletAddress: p.ToAddress, Reference: p.Reference, Status: p.Status, FailureCode: nullable(p.FailureCode),
		Attempts: p.Attempts, NextAttemptAt: inUTC(p.NextAttemptAt), FailedSince: inUTC(p.FailedSince), PaidAt: inUTC(p.PaidAt),
		ApprovedAt: p.ApprovedAt.UTC(), ApprovedByName: nullable(p.ApprovedByName),
	}
}

func inUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// paymentCountsJSON is how many payments there are in each status, whatever the list is filtered to.
type paymentCountsJSON struct {
	Pending int `json:"PENDING"`
	Failed  int `json:"FAILED"`
	Paid    int `json:"PAID"`
}

// paymentListJSON is the body of the list: one page, the size of the list before paging and the counts.
type paymentListJSON struct {
	Items  []adminPaymentJSON `json:"items"`
	Total  int                `json:"total"`
	Counts paymentCountsJSON  `json:"counts"`
}

// List answers GET /admin/payments?status=&limit=&offset=: the open payments (PENDING and FAILED) oldest first, or
// the one status asked for, PAID newest first. A status that is none of the three, and a page out of range, are 400
// with no code before the store is asked. An empty status is none.
func (h *PaymentsHandler) List(c *gin.Context) {
	status := c.Query("status")
	switch status {
	case "", repository.PaymentPending, repository.PaymentFailed, repository.PaymentPaid:
	default:
		writeError(c, http.StatusBadRequest, errMsgBadPaymentStatus)
		return
	}
	limit, offset, ok := paging(c)
	if !ok {
		return
	}
	rows, total, counts, err := h.payments.ListPayments(c.Request.Context(), status, limit, offset)
	if err != nil {
		writeInternal(c, "payments: read the list failed", err)
		return
	}
	out := paymentListJSON{
		Items: make([]adminPaymentJSON, 0, len(rows)), Total: total,
		Counts: paymentCountsJSON{Pending: counts[repository.PaymentPending], Failed: counts[repository.PaymentFailed], Paid: counts[repository.PaymentPaid]},
	}
	for i := range rows {
		out.Items = append(out.Items, adminPayment(&rows[i]))
	}
	writeJSON(c, http.StatusOK, out)
}

// Retry answers POST /admin/payments/{claimNo}/retry: it queues the claim's payment for the retry job, which pays it
// within a minute, and the answer is the payment as it now stands (200; a FAILED payment stays FAILED with its code,
// and its next attempt is about now). Nothing is paid in the request, so it answers at once whatever
// transaction-service is doing, and a repeat before the job runs is the same 200. A malformed number is 400 before the
// store is asked; an unknown number, or a claim with no payment, is 404; a payment that was paid is 409 already_paid, and
// one the job is sending 409 payment_in_progress. One line is logged for each queued retry, by claim number and the
// status it holds.
func (h *PaymentsHandler) Retry(c *gin.Context) {
	claimNo := c.Param("claimNo")
	if !claims.ParseClaimNo(claimNo) {
		writeError(c, http.StatusBadRequest, errMsgBadClaimNo)
		return
	}
	ctx := c.Request.Context()
	p, err := h.payments.QueuePayment(ctx, claimNo)
	switch {
	case errors.Is(err, repository.ErrNotFound):
		writeError(c, http.StatusNotFound, ErrMsgNotFound)
	case errors.Is(err, repository.ErrAlreadyPaid):
		writeErrorCode(c, http.StatusConflict, ErrMsgAlreadyPaid, CodeAlreadyPaid)
	case errors.Is(err, repository.ErrPaymentInProgress):
		writeErrorCode(c, http.StatusConflict, ErrMsgPaymentInProgress, CodePaymentInProgress)
	case err != nil:
		writeInternal(c, "payments: retry failed", err)
	default:
		slog.InfoContext(ctx, "payment_retry_queued", "claimNo", p.ClaimNo, "status", p.Status)
		writeJSON(c, http.StatusOK, adminPayment(p))
	}
}

// treasuryJSON is the treasury page. walletAddress is the pinned wallet. balance is a decimal string, and null unless
// the guard is ok and transaction-service reports that very wallet. low is whether the balance is under the
// threshold (false while the balance is null, and always false for a threshold of 0). pinState is the guard's state,
// or mismatch when transaction-service reports another wallet than the pinned one now.
type treasuryJSON struct {
	WalletAddress       string  `json:"walletAddress"`
	Balance             *string `json:"balance"`
	LowBalanceThreshold int     `json:"lowBalanceThreshold"`
	Low                 bool    `json:"low"`
	PinState            string  `json:"pinState"`
}

// Treasury answers GET /admin/treasury. It lets the guard run its check if one is due (one call) and reads its state,
// then reads the master wallet. When what the wallet shows disagrees with the state (a wallet that is not the pin
// while the guard is not in mismatch, or the pin while the guard is not ok) it makes the guard check again (Refresh),
// so the payments stop, or go on, at once and not at the guard's next check: the page must not say mismatch while
// the retry job keeps paying from the wrong wallet, or say it long after the mapping is fixed. The balance is shown
// only when the state is ok and the wallet reported is the pinned one; a reported wallet that is not the pinned one
// answers pinState mismatch, whatever the guard last saw, and no balance. transaction-service failing, or answering a
// balance that is no plain decimal (coins.IsDecimal: digits with an optional fraction, not a sign, an exponent, a ratio
// or a hexadecimal number), is 503 coins_unavailable; the log holds the status and never the body or the balance.
func (h *PaymentsHandler) Treasury(c *gin.Context) {
	ctx := c.Request.Context()
	h.pin.Allow(ctx)
	state := h.pin.State()
	master, err := h.treasury.MasterBalance(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "treasury: transaction-service failed", "err", apierror.LogSafe(err))
		writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgTreasuryDown, CodeCoinsUnavailable)
		return
	}
	seenPin := h.pin.IsPin(master.WalletAddress)
	agreed := payout.TreasuryMismatch // the state a guard that saw this wallet would be in
	if seenPin {
		agreed = payout.TreasuryOK
	}
	if state != agreed {
		state = h.pin.Refresh(ctx)
	}
	out := treasuryJSON{WalletAddress: h.pin.Pin(), LowBalanceThreshold: h.lowBalance, PinState: string(state)}
	switch {
	case !seenPin:
		out.PinState = string(payout.TreasuryMismatch)
	case state == payout.TreasuryOK:
		balance, ok := new(big.Rat).SetString(master.Balance)
		if !coins.IsDecimal(master.Balance) || !ok {
			slog.ErrorContext(ctx, "treasury: the master balance is not a decimal") // the value is a balance: kept out of the log
			writeErrorCode(c, http.StatusServiceUnavailable, ErrMsgTreasuryDown, CodeCoinsUnavailable)
			return
		}
		out.Balance = &master.Balance
		out.Low = h.lowBalance > 0 && balance.Cmp(new(big.Rat).SetInt64(int64(h.lowBalance))) < 0
	}
	writeJSON(c, http.StatusOK, out)
}
