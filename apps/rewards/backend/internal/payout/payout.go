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

// Package payout pays an approved claim's coins from Rewards' treasury wallet, once per claim. The transfer carries a
// reference derived from the claim id, which transaction-service records, so a repeat of the same transfer is
// answered as a replay and never moves coins twice. An attempt that follows an attempt that was recorded (a timeout, a
// 5xx) first looks the reference up, and a transfer under a used reference is replayed in any case.
package payout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// Lease is how long the retry job holds a payment: DuePayments sets leased_until this far out, so another replica, the
// next run of the job or a retry by hand (which only queues, and is refused while the lease runs) leaves the row alone
// while it is being paid. It is longer than one attempt, whose slowest parts are the treasury check, the lookup, the
// transfer and the mark, each bounded to well under a minute, so an attempt that starts under a fresh lease ends inside
// it (RunDue leases one payment at a time for that reason).
const Lease = 2 * time.Minute

// SettleTimeout bounds the write that records an outcome. That write runs on a context of its own: once coins have
// moved, a caller that went away (the job's run, cancelled at a shutdown) must not leave the row unrecorded. It is
// exported because the job runner's grace at a shutdown (jobs.stopGrace) has to cover it.
const SettleTimeout = 10 * time.Second

// Failure codes (plan call 11). A code says why the last attempt did not pay; it is never what the upstream
// service answered.
const (
	CodeInsufficientFunds   = "insufficient_funds"
	CodeWalletNotFound      = "wallet_not_found"
	CodeTreasuryMismatch    = "treasury_mismatch"
	CodeTreasuryUnavailable = "treasury_unavailable"
	CodeNotRegistered       = "not_registered"
	CodeReferenceConflict   = "reference_conflict"
	CodeServiceUnavailable  = "service_unavailable"
	CodeRejected            = "rejected"
)

// Results of an attempt, as payout_result logs them.
const (
	resultPaid     = "paid"
	resultReplayed = "replayed"
	resultFailed   = "failed"
	resultHeld     = "held" // the treasury guard did not confirm the treasury: nothing sent, not an attempt
)

// HoldRetryAfter is how long a payment held by the treasury guard waits for its next try. It is fixed: a hold is not a
// failed attempt, so the growing back-off does not apply, and the payment is paid as soon as the guard passes, within
// about a minute of it.
const HoldRetryAfter = time.Minute

// backoff is the wait after the first, second, ... failed attempt; every attempt after the last waits as long as it.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour}

// Reference is the transfer reference of a claim: one per claim, 50 characters, inside transaction-service's pattern.
func Reference(claimID string) string { return "rewards:claim:" + claimID }

// FailureCode is the code of a transfer that transaction-service refused or that could not be asked. A 400 is told
// apart by the message it carries, which has no code of its own yet; this is the only place that reads an upstream
// message, and it keeps none of it.
func FailureCode(err error) string {
	status := apierror.Status(err)
	switch {
	case status == http.StatusBadRequest:
		return badRequestCode(err)
	case status == http.StatusUnauthorized, status == http.StatusRequestTimeout, status == http.StatusTooEarly,
		status == http.StatusTooManyRequests:
		return CodeServiceUnavailable
	case status == http.StatusForbidden:
		return CodeNotRegistered
	case status == http.StatusConflict:
		return CodeReferenceConflict
	case status >= 400 && status < 500:
		return CodeRejected
	}
	return CodeServiceUnavailable // 5xx, a timeout, a network error, a status that is no refusal
}

// badRequestCode reads the JSON message of a 400.
func badRequestCode(err error) string {
	var e *apierror.Error
	if !errors.As(err, &e) {
		return CodeRejected
	}
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(e.Body), &body) != nil {
		return CodeRejected
	}
	msg := strings.ToLower(body.Message)
	switch {
	case strings.Contains(msg, "insufficient funds"):
		return CodeInsufficientFunds
	case strings.Contains(msg, "recipient wallet not found"):
		return CodeWalletNotFound
	}
	return CodeRejected
}

// Retryable reports whether a payment that failed with code is tried again by itself. A wallet that is not found, a
// reference that holds another transfer and a refusal do not change by waiting: a person decides.
func Retryable(code string) bool {
	switch code {
	case CodeWalletNotFound, CodeReferenceConflict, CodeRejected:
		return false
	}
	return true
}

// NextAttempt is when a payment whose attempts-th attempt just failed with code is due again, or nil when it is not
// retried by itself.
func NextAttempt(attempts int, code string, now time.Time) *time.Time {
	if !Retryable(code) {
		return nil
	}
	i := min(max(attempts, 1), len(backoff)) - 1
	next := now.Add(backoff[i])
	return &next
}

// Store is the part of repository.Store the payout uses. MarkHeld records a hold of the treasury guard, which is not an
// attempt (MarkFailed counts one).
type Store interface {
	MarkPaid(ctx context.Context, claimID, fromAddress string) (*repository.Payment, error)
	MarkFailed(ctx context.Context, claimID, code string, next *time.Time) (*repository.Payment, error)
	MarkHeld(ctx context.Context, claimID, code string, next time.Time) (*repository.Payment, error)
	DuePayments(ctx context.Context, now time.Time, limit int, lease time.Duration) ([]repository.Payment, error)
}

// Coins is the part of coins.Client the payout uses.
type Coins interface {
	Transfer(ctx context.Context, req coins.TransferRequest) (*coins.Transfer, error)
	Transaction(ctx context.Context, reference string) (*coins.Transaction, error)
}

// Guard is the treasury check (TreasuryGuard). SourceMismatch pauses payments at once, when a transfer is seen to
// come from a wallet other than the pin.
type Guard interface {
	Allow(ctx context.Context) bool
	State() TreasuryState
	IsPin(addr string) bool
	SourceMismatch(ctx context.Context)
}

// Service pays claims.
type Service struct {
	store Store
	coins Coins
	guard Guard
	now   func() time.Time
}

// New builds the service. now is time.Now outside tests.
func New(store Store, coins Coins, guard Guard, now func() time.Time) *Service {
	return &Service{store: store, coins: coins, guard: guard, now: now}
}

// Pay makes one attempt to pay p and records how it ended. A payment that does not go through is not an error: it is
// returned FAILED, with the code and the next attempt. The error is a store failure, which leaves the row as it was
// under its lease, so it comes due again. The caller holds the lease on p (RunDue, for the retry job).
//
// The attempt is: nothing at all unless p's reference is its claim's (payout_bad_reference; FAILED rejected, which waits
// for a person): an empty reference would make transaction-service invent its own, so the transfer would no longer be
// idempotent, and another claim's could find or pay that claim's transfer; no payment while the treasury is not
// confirmed, which holds the payment instead of failing an attempt (hold); after an attempt that was recorded, a lookup of the reference, because that attempt may have moved the
// coins (an attempt that died before it recorded anything is not counted, and the transfer under a used reference is a
// replay in any case); then the transfer, which transaction-service answers as a replay when the reference was already
// used with the same recipient and amount. A reference that holds another transfer is never paid and never retried by
// itself.
func (s *Service) Pay(ctx context.Context, p repository.Payment) (*repository.Payment, error) {
	if p.Reference != Reference(p.ClaimID) {
		slog.ErrorContext(ctx, "payout_bad_reference", "claimNo", p.ClaimNo,
			"detail", "the payment's reference is not its claim's; nothing is sent")
		return s.fail(ctx, p, CodeRejected, nil)
	}
	if !s.guard.Allow(ctx) {
		code := CodeTreasuryUnavailable
		if s.guard.State() == TreasuryMismatch {
			code = CodeTreasuryMismatch
		}
		return s.hold(ctx, p, code)
	}
	if p.Attempts > 0 {
		tx, err := s.coins.Transaction(ctx, p.Reference)
		switch {
		case err != nil:
			// The code of the refusal, as a transfer's is (FailureCode): a 403 or a 400 on the lookup is not "service
			// unavailable", and People Operations should see the cause. The attempt still stops here, since the coins
			// may have moved.
			return s.fail(ctx, p, FailureCode(err), err)
		case tx != nil:
			return s.settle(ctx, p, found{tx.Reference, tx.FromAddress, tx.ToAddress, tx.Amount, false}, resultPaid)
		}
	}
	t, err := s.coins.Transfer(ctx, coins.TransferRequest{ToAddress: p.ToAddress, Amount: strconv.Itoa(p.Amount), Reference: p.Reference})
	if err != nil {
		return s.fail(ctx, p, FailureCode(err), err)
	}
	result := resultPaid
	if t.Replayed {
		result = resultReplayed
	}
	return s.settle(ctx, p, found{t.Reference, t.FromAddress, t.ToAddress, t.Amount, !t.Replayed}, result)
}

// found is the transfer transaction-service holds under a reference, as a transfer or a lookup answered it.
// fresh is a transfer this attempt made (not a lookup's or a replay's answer, which may predate a change of the pin).
type found struct {
	reference, from, to, amount string
	fresh                       bool
}

// settle records the transfer transaction-service holds under p's reference: paid when it is this payment (under the
// reference that was sent, from the treasury, to the claim's wallet, for the claim's coins), a reference conflict when
// it is not. A service that answers under another reference, or under none, did not record this payment's transfer.
// A transfer this attempt made under this reference from a wallet other than the pin also pauses every payment at
// once (Guard.SourceMismatch): transaction-service now pays Rewards' transfers from another wallet, and the next
// payment would go out from it too. A lookup or a replay does not: it can show a transfer made before the pin was
// changed on purpose, which says nothing about where new transfers go out from.
func (s *Service) settle(ctx context.Context, p repository.Payment, t found, result string) (*repository.Payment, error) {
	if t.fresh && t.reference == p.Reference && t.from != "" && !s.guard.IsPin(t.from) {
		s.guard.SourceMismatch(ctx)
	}
	if t.reference != p.Reference || !s.guard.IsPin(t.from) || !strings.EqualFold(t.to, p.ToAddress) || !coins.AmountEquals(t.amount, p.Amount) {
		slog.ErrorContext(ctx, "payout_reference_conflict", "claimNo", p.ClaimNo,
			"detail", "the reference holds a transfer that is not this payment; it is not paid again")
		return s.fail(ctx, p, CodeReferenceConflict, nil)
	}
	wctx, cancel := settleContext(ctx)
	defer cancel()
	out, err := s.store.MarkPaid(wctx, p.ClaimID, t.from)
	if err != nil {
		return nil, err
	}
	logResult(ctx, p, result, "", nil)
	return out, nil
}

// fail records an attempt that did not pay, with the next attempt its code allows. cause is the upstream error, if any.
func (s *Service) fail(ctx context.Context, p repository.Payment, code string, cause error) (*repository.Payment, error) {
	wctx, cancel := settleContext(ctx)
	defer cancel()
	out, err := s.store.MarkFailed(wctx, p.ClaimID, code, NextAttempt(p.Attempts+1, code, s.now()))
	if err != nil {
		return nil, err
	}
	logResult(ctx, p, resultFailed, code, cause)
	return out, nil
}

// hold records a payment the treasury guard did not let through (a mismatch of the pin, or a check that failed or has
// not run). Nothing was sent, so it is not an attempt: the attempts stay as they were and the next try is a fixed
// HoldRetryAfter away, not the next step of the back-off, which a long hold would grow to hours. The payment is FAILED
// with the treasury code, so People Operations sees why it waits, and its failed_since is kept or set, so a hold that
// lasts a day reaches the daily digest. As soon as the guard passes, the next run pays it.
func (s *Service) hold(ctx context.Context, p repository.Payment, code string) (*repository.Payment, error) {
	wctx, cancel := settleContext(ctx)
	defer cancel()
	out, err := s.store.MarkHeld(wctx, p.ClaimID, code, s.now().Add(HoldRetryAfter))
	if err != nil {
		return nil, err
	}
	logResult(ctx, p, resultHeld, code, nil)
	return out, nil
}

// settleContext is a context for the write that records an outcome: the caller's values, not its cancellation.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), SettleTimeout)
}

// logResult logs how an attempt ended: the claim, the result and the code, never a wallet address or a balance.
// attempts is how many attempts the payment has had, this one included; a hold is no attempt, so it shows the attempts
// as they were. An upstream error is logged by its status (apierror.LogSafe).
func logResult(ctx context.Context, p repository.Payment, result, code string, cause error) {
	attempts := p.Attempts + 1
	if result == resultHeld {
		attempts = p.Attempts
	}
	attrs := []any{"claimNo", p.ClaimNo, "result", result, "attempts", attempts}
	if code != "" {
		attrs = append(attrs, "failureCode", code)
	}
	if cause != nil {
		attrs = append(attrs, "err", apierror.LogSafe(cause))
	}
	level := slog.LevelInfo
	if result == resultFailed || result == resultHeld {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "payout_result", attrs...)
}

// RunDue pays up to limit payments that are due, one after another, and returns how many it settled (paid, failed or
// held by the treasury guard).
// It takes one payment at a time (DuePayments with a limit of 1), pays it, and only then takes the next, so every
// attempt starts under a lease of its own and ends inside it, however long the attempts before it took: when
// transaction-service hangs, a payment is never left waiting for its turn with its lease running out, where another
// run could take it while this one is about to send it. The run stops when nothing is due, after limit payments, or
// when ctx is done. A payment that failed waits out its back-off (a minute at least), one held by the treasury guard
// waits HoldRetryAfter (it is the same payment each run, with the same attempts), and one whose outcome could not
// be recorded is logged and skipped and stays leased, so it comes due after the lease; the first such error is
// returned after the rest were tried. A cancelled ctx stops the run before the next payment, and its error is
// returned together with that first one.
func (s *Service) RunDue(ctx context.Context, limit int) (int, error) {
	var firstErr error
	settled, unsettled := 0, 0
	// unrecorded is the error of the payments whose outcome could not be recorded, nil when there was none.
	unrecorded := func() error {
		if firstErr == nil {
			return nil
		}
		return fmt.Errorf("payout: %d of %d payments not recorded: %w", unsettled, settled+unsettled, firstErr)
	}
	for range limit {
		if err := ctx.Err(); err != nil {
			return settled, errors.Join(err, unrecorded())
		}
		due, err := s.store.DuePayments(ctx, s.now(), 1, Lease)
		if err != nil {
			return settled, errors.Join(err, unrecorded())
		}
		if len(due) == 0 {
			break
		}
		p := due[0]
		if _, err := s.Pay(ctx, p); err != nil {
			slog.ErrorContext(ctx, "payout_unsettled", "claimNo", p.ClaimNo, "err", apierror.LogSafe(err))
			unsettled++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		settled++
	}
	return settled, unrecorded()
}
