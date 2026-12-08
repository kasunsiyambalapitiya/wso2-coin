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

package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Payment statuses (rw_payments.status).
const (
	PaymentPending = "PENDING"
	PaymentPaid    = "PAID"
	PaymentFailed  = "FAILED"
)

// ErrAlreadyPaid refuses a retry by hand of a payment that was paid (409 already_paid).
var ErrAlreadyPaid = errors.New("payment already paid")

// ErrPaymentInProgress refuses a retry by hand of a payment the retry job holds, PENDING or FAILED, whose lease has not
// ended (409 payment_in_progress): queueing it now would make a second attempt on a reference that is being sent.
var ErrPaymentInProgress = errors.New("payment is being sent")

// Payment is the payout of an approved claim, with the claim's own fields the payout and the People Operations list
// need. Strings are "" for NULL; NextAttemptAt, LeasedUntil, FailedSince and PaidAt are nil for NULL. Amount and
// ToAddress are the claim's coins and wallet at the approval; Reference is the transfer's caller reference
// ("rewards:claim:" and the claim id). FromAddress is the treasury wallet that paid, once it is known. FailureCode is
// set exactly while Status is FAILED, and it is never what an upstream service answered. Attempts counts the attempts
// that ended. NextAttemptAt is only the back-off, when the next attempt is due (an approval and a retry by hand set it
// to the instant they happen: the retry job pays what is due), and LeasedUntil only the lease: the end of the time the
// retry job holds the row while it pays (nil when nobody does, or when an outcome ended it). A lease whose time has
// passed holds nothing. ApprovedByName and ApprovedAt are the claim's decider and decision time;
// UserEmail and UserName the claimant's. The address and the names are never logged.
type Payment struct {
	ClaimID, ClaimNo, Reference, ToAddress, FromAddress string
	Amount                                              int
	Status, FailureCode                                 string
	Attempts                                            int
	NextAttemptAt, LeasedUntil, FailedSince, PaidAt     *time.Time
	CreatedAt                                           time.Time

	UserEmail, UserName, ActivityName, ApprovedByName string
	ApprovedAt                                        time.Time
}

// paymentFromRow is the payment of a row, joined to its claim and to the name its SUBMITTED event holds (NULL for
// none). The claim of a payment is always approved, so its decision time is there.
func paymentFromRow(p store.Payment, c store.Claim, userName sql.NullString) Payment {
	return Payment{
		ClaimID: p.ClaimID, ClaimNo: c.ClaimNo.String, Reference: p.Reference, ToAddress: p.ToAddress, FromAddress: p.FromAddress.String,
		Amount: int(p.Amount), Status: string(p.Status), FailureCode: p.FailureCode.String, Attempts: int(p.Attempts),
		NextAttemptAt: timePtr(p.NextAttemptAt), LeasedUntil: timePtr(p.LeasedUntil), FailedSince: timePtr(p.FailedSince), PaidAt: timePtr(p.PaidAt),
		CreatedAt: p.CreatedAt,
		UserEmail: c.UserEmail, UserName: userName.String, ActivityName: c.ActivityName, ApprovedByName: c.DecidedByName.String,
		ApprovedAt: c.DecidedAt.Time,
	}
}

// paymentsByClaims reads the payments of the claims ids, by claim id. A claim that has none is not in the map.
func paymentsByClaims(ctx context.Context, q *store.Queries, ids []string) (map[string]Payment, error) {
	out := make(map[string]Payment, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.PaymentsByClaims(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.Payment.ClaimID] = paymentFromRow(r.Payment, r.Claim, r.UserName)
	}
	return out, nil
}

// readPayment reads the payment of the claim id, or ErrNotFound when the claim has none.
func readPayment(ctx context.Context, q *store.Queries, claimID string) (*Payment, error) {
	m, err := paymentsByClaims(ctx, q, []string{claimID})
	if err != nil {
		return nil, err
	}
	p, ok := m[claimID]
	if !ok {
		return nil, ErrNotFound
	}
	return &p, nil
}

// paymentOf is the payment of c, or nil: only an approved claim has one, so a claim in another state is not asked.
func paymentOf(ctx context.Context, q *store.Queries, c *Claim) (*Payment, error) {
	if c.Status != claims.StatusApproved {
		return nil, nil
	}
	p, err := readPayment(ctx, q, c.ID)
	if errors.Is(err, ErrNotFound) { // approved some other way than ApproveClaim: nothing to pay
		return nil, nil
	}
	return p, err
}

// attachPayments sets the payment of every approved claim in items that has one: one query for the lot.
func attachPayments(ctx context.Context, q *store.Queries, items []Claim) error {
	var ids []string
	for _, c := range items {
		if c.Status == claims.StatusApproved {
			ids = append(ids, c.ID)
		}
	}
	byClaim, err := paymentsByClaims(ctx, q, ids)
	if err != nil {
		return err
	}
	for i := range items {
		if p, ok := byClaim[items[i].ID]; ok {
			items[i].Payment = &p
		}
	}
	return nil
}

// PaymentsForClaims returns the payments of the claims ids, by claim id; a claim with none is not in the map.
func (s *Store) PaymentsForClaims(ctx context.Context, ids []string) (map[string]Payment, error) {
	return paymentsByClaims(ctx, s.q, ids)
}

// DuePayments takes up to limit payments that are due at now, PENDING or FAILED with a next_attempt_at (the back-off)
// that has come and no lease in the future (leased_until empty or passed), the one due longest ago first, with FOR
// UPDATE SKIP LOCKED, and leases them until now + lease in the same transaction, so the work happens outside it. An
// approved claim's payment is due at once (the approval sets next_attempt_at to its own instant), as is one a retry by
// hand has queued, so this is what pays them. The lease does not count an attempt (an outcome does) and does not move
// next_attempt_at, and a row whose sender died comes due again when the lease ends. What keeps two replicas from paying
// one row is the lease and, behind it, the transfer reference, which transaction-service replays. A row with no
// next_attempt_at is never due. The scan locks every due row (DuePaymentIDs), so a claim that runs while another holds
// them takes none of them; the rows past the first one's limit come in the next claim. A caller that pays what it
// takes one by one asks for one row at a time, so each attempt starts with the whole lease.
func (s *Store) DuePayments(ctx context.Context, now time.Time, limit int, lease time.Duration) ([]Payment, error) {
	if limit <= 0 {
		return nil, nil
	}
	now = now.UTC()
	var out []Payment
	err := s.inTx(ctx, func(q *store.Queries) error {
		out = nil // a deadlock retry starts the claim again
		ids, err := q.DuePaymentIDs(ctx, store.DuePaymentIDsParams{Now: nullTime(&now), Limit: capInt32(limit)})
		if err != nil || len(ids) == 0 {
			return err
		}
		leased := now.Add(lease)
		if err := q.LeasePayments(ctx, store.LeasePaymentsParams{LeasedUntil: nullTime(&leased), ClaimIds: ids}); err != nil {
			return err
		}
		byClaim, err := paymentsByClaims(ctx, q, ids)
		if err != nil {
			return err
		}
		for _, id := range ids { // the order they were due in
			out = append(out, byClaim[id])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// QueuePayment makes the payment of the claim claimNo due now, for a retry by hand, and returns it as it then reads:
// the retry job pays it at its next run, and nothing is paid here. A claim that does not exist or has no payment is
// ErrNotFound and a payment that was paid is ErrAlreadyPaid, left as it is. A payment, PENDING or FAILED, whose lease
// has not ended is being sent by the job and is ErrPaymentInProgress, also left as it is; any other is queued: its
// next_attempt_at (the back-off, nothing else) becomes now, whether it was due already, hours away or never (a FAILED
// row for a person), and its status, failure code, attempts and lease stay as they were. A second call before the job
// runs queues it again, with the same answer in kind. The row is locked while it is read and updated, so a queue and the
// job's claim never both act on it.
func (s *Store) QueuePayment(ctx context.Context, claimNo string) (*Payment, error) {
	var out *Payment
	err := s.inTx(ctx, func(q *store.Queries) error {
		out = nil // a deadlock retry starts again
		row, err := q.LockPaymentByClaimNo(ctx, nullStr(claimNo))
		if err != nil {
			return notFound(err)
		}
		now := s.now().UTC()
		switch {
		case row.Status == store.RwPaymentsStatusPAID:
			return ErrAlreadyPaid
		case row.LeasedUntil.Valid && row.LeasedUntil.Time.After(now):
			return ErrPaymentInProgress
		}
		if err := q.QueuePayment(ctx, store.QueuePaymentParams{NextAttemptAt: nullTime(&now), UpdatedAt: now, ClaimID: row.ClaimID}); err != nil {
			return err
		}
		out, err = readPayment(ctx, q, row.ClaimID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkPaid settles the payment of claimID as paid from the treasury wallet fromAddress ("" when it is not known):
// one more attempt, PAID, the time it was paid, the lease ended, and the failure, the next attempt and failed_since
// forgotten.
// It touches a row that is not PAID and nothing else, so a second call, or a replica whose lease ran out finishing
// a transfer another replica already settled, changes nothing and gets the row as it is. An unknown claim is
// ErrNotFound. It returns the payment as it reads afterwards.
//
// The claim_paid email to the claimant is queued in the same transaction, only when this call changed the row, so
// it exists exactly when the payment was recorded and never twice (nothing while email is off; an address that
// cannot be used skips the email with a warning once the payment is stored, and never fails the payment).
func (s *Store) MarkPaid(ctx context.Context, claimID, fromAddress string) (*Payment, error) {
	var out *Payment
	var skipped string // the problem with the claimant's address, when the email was skipped
	err := s.inTx(ctx, func(q *store.Queries) error {
		skipped = "" // a deadlock retry starts again
		now := s.now().UTC()
		changed, err := q.MarkPaymentPaid(ctx, store.MarkPaymentPaidParams{
			FromAddress: nullStr(fromAddress), PaidAt: nullTime(&now), UpdatedAt: now, ClaimID: claimID,
		})
		if err != nil {
			return err
		}
		out, err = readPayment(ctx, q, claimID)
		if err != nil || changed == 0 {
			return err
		}
		skipped, err = s.enqueue(ctx, q, notifications.TemplateClaimPaid, out.UserEmail, paidEmail(out), notifications.TemplateClaimPaid+":"+out.ClaimID)
		return err
	})
	if err != nil {
		return nil, err
	}
	logSkipped(ctx, notifications.TemplateClaimPaid, skipped) // only now that the payment is stored
	return out, nil
}

// paidEmail is the payload of the claim_paid email for the payment p as it reads once paid: the claim, its coins and
// the wallet they went to as the email shows it (ShortWallet, its last four characters, never the address, since the
// outbox keeps the row for 30 days), and the claimant's first name. It carries no note, link or file.
func paidEmail(p *Payment) notifications.ClaimDecisionEmail {
	wallet := ""
	if p.ToAddress != "" {
		wallet = notifications.ShortWallet(p.ToAddress)
	}
	return notifications.ClaimDecisionEmail{
		ClaimNo: p.ClaimNo, FirstName: firstName(p.UserName), ActivityName: p.ActivityName, Coins: p.Amount, Wallet: wallet,
	}
}

// firstName is the first word of a full name, or "" when there is none.
func firstName(full string) string {
	if words := strings.Fields(full); len(words) > 0 {
		return words[0]
	}
	return ""
}

// MarkFailed settles an attempt that did not move the money: one more attempt, FAILED with code, the lease ended, and
// the next attempt at next (nil for none: only a person retries it; the back-off is next_attempt_at only). failed_since is kept from the first failure of the run,
// or set now when there was none. It never touches a PAID row, so a failure that arrives after the payment changes
// nothing and gets the row as it is. code is the short code the payout chose, never an upstream answer, and is
// required: a FAILED row always says why. An unknown claim is ErrNotFound. It returns the payment as it reads
// afterwards.
func (s *Store) MarkFailed(ctx context.Context, claimID, code string, next *time.Time) (*Payment, error) {
	if code == "" {
		return nil, errors.New("repository: a failed payment needs a failure code")
	}
	var out *Payment
	err := s.inTx(ctx, func(q *store.Queries) error {
		now := s.now().UTC()
		if _, err := q.MarkPaymentFailed(ctx, store.MarkPaymentFailedParams{
			FailureCode: nullStr(code), NextAttemptAt: nullTime(utcPtr(next)), FailedAt: nullTime(&now), UpdatedAt: now, ClaimID: claimID,
		}); err != nil {
			return err
		}
		var err error
		out, err = readPayment(ctx, q, claimID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkHeld records that the treasury guard held the payment of claimID: nothing was sent, so it is not an attempt. The
// payment is FAILED with code (the guard's, so a person sees why it waits), its attempts exactly as they were, the
// lease ended, and the next attempt at next (the caller's fixed wait, not the back-off, which follows the attempts).
// failed_since is kept from the first failure of the run, or set now when there was none, so a hold that lasts a day
// is in the daily digest. It never touches a PAID row, so a hold that arrives after the payment changes nothing and gets
// the row as it is. code is required, as for MarkFailed. An unknown claim is ErrNotFound. It returns the payment as it
// reads afterwards.
func (s *Store) MarkHeld(ctx context.Context, claimID, code string, next time.Time) (*Payment, error) {
	if code == "" {
		return nil, errors.New("repository: a held payment needs a failure code")
	}
	var out *Payment
	err := s.inTx(ctx, func(q *store.Queries) error {
		now := s.now().UTC()
		nextAt := next.UTC()
		if _, err := q.MarkPaymentHeld(ctx, store.MarkPaymentHeldParams{
			FailureCode: nullStr(code), NextAttemptAt: nullTime(&nextAt), FailedAt: nullTime(&now), UpdatedAt: now, ClaimID: claimID,
		}); err != nil {
			return err
		}
		var err error
		out, err = readPayment(ctx, q, claimID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// utcPtr is t in UTC, or nil.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// ListPayments returns the payments for People Operations, limit of them from offset, with how many there are in
// each status. status is "" for the open ones (PENDING and FAILED), oldest first, or one of PaymentPending,
// PaymentFailed (the open ones narrowed to that status) and PaymentPaid (newest first); any other status is an
// error. counts always has all three statuses and total is the size of the list before paging.
func (s *Store) ListPayments(ctx context.Context, status string, limit, offset int) (items []Payment, total int, counts map[string]int, err error) {
	switch status {
	case "", PaymentPending, PaymentFailed, PaymentPaid:
	default:
		return nil, 0, nil, fmt.Errorf("repository: unknown payment status %q", status)
	}
	rows, err := s.q.CountPaymentsByStatus(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	counts = map[string]int{PaymentPending: 0, PaymentFailed: 0, PaymentPaid: 0}
	for _, r := range rows {
		counts[string(r.Status)] = int(r.N)
	}
	if status == "" {
		total = counts[PaymentPending] + counts[PaymentFailed]
	} else {
		total = counts[status]
	}
	if status == PaymentPaid {
		list, err := s.q.ListPaidPayments(ctx, store.ListPaidPaymentsParams{Limit: capInt32(limit), Offset: capInt32(offset)})
		if err != nil {
			return nil, 0, nil, err
		}
		items = make([]Payment, 0, len(list))
		for _, r := range list {
			items = append(items, paymentFromRow(r.Payment, r.Claim, r.UserName))
		}
		return items, total, counts, nil
	}
	list, err := s.q.ListOpenPayments(ctx, store.ListOpenPaymentsParams{
		Status: store.NullPaymentStatus{PaymentStatus: store.PaymentStatus(status), Valid: status != ""},
		Limit:  capInt32(limit), Offset: capInt32(offset),
	})
	if err != nil {
		return nil, 0, nil, err
	}
	items = make([]Payment, 0, len(list))
	for _, r := range list {
		items = append(items, paymentFromRow(r.Payment, r.Claim, r.UserName))
	}
	return items, total, counts, nil
}

// FailedPaymentsSince returns the FAILED payments whose current run of failures began at before or earlier, the
// longest first: what the daily digest tells People Operations about.
func (s *Store) FailedPaymentsSince(ctx context.Context, before time.Time) ([]Payment, error) {
	before = before.UTC()
	rows, err := s.q.FailedPaymentsSince(ctx, nullTime(&before))
	if err != nil {
		return nil, err
	}
	out := make([]Payment, 0, len(rows))
	for _, r := range rows {
		out = append(out, paymentFromRow(r.Payment, r.Claim, r.UserName))
	}
	return out, nil
}
