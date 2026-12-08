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
	"math"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// IsNamedApprover reports whether any claim names email as its approver: its lead, or the organizer the
// employee picked. The column compares exactly, so email is the trimmed, lower-case address the token carries.
// An empty email names nobody.
func (s *Store) IsNamedApprover(ctx context.Context, email string) (bool, error) {
	return s.q.IsNamedApprover(ctx, nullStr(email))
}

// noHouse is the id put in a query's list of grouped Houses so the list is never empty: NOT IN an empty list is
// NOT IN (NULL), which is never true, and People Operations would lose the Houses that have no group. No House
// has this id (a House id is 1 or more).
const noHouse = -1

// QueueFilter is who asks for a queue and what they narrow it to. Email, PeopleOps, Houses and GroupedHouses are
// the caller as the token says it (approvals.Viewer): the address, whether they hold People Operations, the
// Houses whose group they are in, and every House that has a group. ActivityID and CategoryID are "" for no
// filter. Limit and Offset are the page; the caller has checked them.
type QueueFilter struct {
	Email                  string
	PeopleOps              bool
	Houses, GroupedHouses  []int
	ActivityID, CategoryID string
	Limit, Offset          int
}

// RoutedQueue returns the waiting claims routed to the caller, oldest first, and how many there are before
// paging. It is approvals.RoutedTo in SQL (queries/approvals.sql): never the caller's own claim, a claim named
// for them by address (lead, organizer), a House claim of a House they organize and, for People Operations,
// People Operations' own claims and the House claims of a House with no group. A claim is listed once.
// An item has no links, files or history: ClaimForApproval has those.
func (s *Store) RoutedQueue(ctx context.Context, f QueueFilter) ([]Claim, int, error) {
	count := store.CountRoutedQueueParams{
		Caller: f.Email, ActivityID: nullStr(f.ActivityID), CategoryID: nullStr(f.CategoryID),
		ApproverEmail: nullStr(f.Email), MyHouses: houseIDs(f.Houses), PeopleOps: f.PeopleOps,
		GroupedHouses: append(houseIDs(f.GroupedHouses), sql.NullInt32{Int32: noHouse, Valid: true}),
	}
	total, err := s.q.CountRoutedQueue(ctx, count)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.RoutedQueue(ctx, store.RoutedQueueParams{
		Caller: count.Caller, ActivityID: count.ActivityID, CategoryID: count.CategoryID, ApproverEmail: count.ApproverEmail,
		MyHouses: count.MyHouses, PeopleOps: count.PeopleOps, GroupedHouses: count.GroupedHouses,
		Limit: capInt32(f.Limit), Offset: capInt32(f.Offset),
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	if err := attachPayments(ctx, s.q, items); err != nil {
		return nil, 0, err
	}
	return items, int(total), nil
}

// WaitingQueue returns every waiting claim but the caller's own, whoever it is routed to, oldest first, and how
// many there are before paging. Only Email, ActivityID, CategoryID, Limit and Offset of f are read; who may ask
// is the route's permission, not this method's.
func (s *Store) WaitingQueue(ctx context.Context, f QueueFilter) ([]Claim, int, error) {
	count := store.CountWaitingQueueParams{Caller: f.Email, ActivityID: nullStr(f.ActivityID), CategoryID: nullStr(f.CategoryID)}
	total, err := s.q.CountWaitingQueue(ctx, count)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.WaitingQueue(ctx, store.WaitingQueueParams{
		Caller: count.Caller, ActivityID: count.ActivityID, CategoryID: count.CategoryID,
		Limit: capInt32(f.Limit), Offset: capInt32(f.Offset),
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	if err := attachPayments(ctx, s.q, items); err != nil {
		return nil, 0, err
	}
	return items, int(total), nil
}

// DecidedBy returns the claims email decided, approved or rejected, the newest decision first, and how many
// there are before paging. email is the trimmed, lower-case address the token carries; an empty one decided
// nothing.
func (s *Store) DecidedBy(ctx context.Context, email string, limit, offset int) ([]Claim, int, error) {
	by := nullStr(email)
	total, err := s.q.CountDecidedBy(ctx, by)
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.q.DecidedByList(ctx, store.DecidedByListParams{DecidedByEmail: by, Limit: capInt32(limit), Offset: capInt32(offset)})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Claim, 0, len(rows))
	for _, r := range rows {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	if err := attachPayments(ctx, s.q, items); err != nil {
		return nil, 0, err
	}
	return items, int(total), nil
}

// ClaimForApproval returns anyone's claim by its number, with its links, files and history, or ErrNotFound for
// an unknown number. Whether the caller may see it is the approvals service's to decide.
func (s *Store) ClaimForApproval(ctx context.Context, claimNo string) (*Claim, error) {
	row, err := s.q.GetClaimForApproval(ctx, nullStr(claimNo))
	if err != nil {
		return nil, notFound(err)
	}
	return withParts(ctx, s.q, claimFromRow(row.Claim, row.UserName))
}

// houseIDs is ids as a query's list of Houses. An id that is not an INT cannot be a claim's House, so it is
// left out.
func houseIDs(ids []int) []sql.NullInt32 {
	out := make([]sql.NullInt32, 0, len(ids)+1) // room for noHouse
	for _, id := range ids {
		if id >= math.MinInt32 && id <= math.MaxInt32 {
			out = append(out, sql.NullInt32{Int32: int32(id), Valid: true}) // #nosec G115 -- range checked above
		}
	}
	return out
}

// Decider is who decides a claim: the address and the name the token gives them. Email is the trimmed,
// lower-case address, as for every stored email; Name is "" when the token names nobody.
type Decider struct {
	Email, Name string
}

// ErrAlreadyDecided refuses a decision on a claim somebody decided first (409 already_decided). Outcome is how
// it was decided (claims.StatusApproved or claims.StatusRejected) and ByName the decider's name, "" when the
// token gave none. The name is the approver's to see, so it stays in the field: Error() is fixed text, and a log
// line made from the error never carries it.
type ErrAlreadyDecided struct{ Outcome, ByName string }

func (ErrAlreadyDecided) Error() string { return "claim already decided" }

// ErrClaimWithdrawn refuses a decision on a claim its employee withdrew (409 claim_withdrawn).
var ErrClaimWithdrawn = errors.New("claim was withdrawn")

// decidable is why a claim row cannot be decided at version, or nil when it can: it is waiting and at that
// version. A decided claim is ErrAlreadyDecided and a withdrawn one ErrClaimWithdrawn, whatever version the
// decider saw (the first thing they need to know is that it is over); a waiting claim at another version is
// ErrStateConflict.
func decidable(row store.Claim, version int) error {
	switch string(row.Status) {
	case claims.StatusWaiting:
		if int(row.Version) != version {
			return ErrStateConflict
		}
		return nil
	case claims.StatusWithdrawn:
		return ErrClaimWithdrawn
	default:
		return ErrAlreadyDecided{Outcome: string(row.Status), ByName: row.DecidedByName.String}
	}
}

// decide moves the waiting claim claimID, which the decider saw at version, to status (claims.StatusApproved or
// claims.StatusRejected): one UPDATE sets the status, the reason ("" for none), the decider and the decision
// time (ck_claims_decided), bumps the version and is conditional on the claim still being WAITING at that
// version; then the APPROVED or REJECTED event by d is written, at the same instant. Every refusal is told apart
// as decidable does, an unknown claim is ErrNotFound, and a parallel change that wins between the read and the
// update is read again and refused the same way (a claim that is somehow still waiting is ErrStateConflict).
// The re-read sees the winner's row only because inTx pins READ COMMITTED, where every plain read takes a fresh
// snapshot; under REPEATABLE READ it would return the snapshot of the first read, still WAITING, and every lost
// race would answer ErrStateConflict instead of who won. It returns the claim as it was read before the update,
// for the caller to give back what it held (rejecting) or to pay for it (approving). It runs in the caller's
// transaction.
func decide(ctx context.Context, q *store.Queries, claimID string, version int, status string, d Decider, reason string, now time.Time) (store.Claim, error) {
	found, err := q.GetClaim(ctx, claimID)
	if err != nil {
		return store.Claim{}, notFound(err)
	}
	row := found.Claim
	if err := decidable(row, version); err != nil {
		return store.Claim{}, err
	}
	changed, err := q.DecideClaim(ctx, store.DecideClaimParams{
		Status: store.ClaimStatus(status), Reason: nullStr(reason),
		DecidedByEmail: nullStr(d.Email), DecidedByName: nullStr(d.Name),
		DecidedAt: sql.NullTime{Time: now, Valid: true}, UpdatedAt: now,
		ID: row.ID, Version: row.Version,
	})
	if err != nil {
		return store.Claim{}, err
	}
	if changed == 0 { // a parallel decision, withdrawal or change got there first
		again, err := q.GetClaim(ctx, claimID)
		if err != nil {
			return store.Claim{}, notFound(err)
		}
		if err := decidable(again.Claim, version); err != nil {
			return store.Claim{}, err
		}
		return store.Claim{}, ErrStateConflict
	}
	if err := q.InsertClaimEvent(ctx, store.InsertClaimEventParams{
		ClaimID: row.ID, Type: store.ClaimEventType(status), ActorEmail: d.Email, ActorName: nullStr(d.Name), At: now,
	}); err != nil {
		return store.Claim{}, err
	}
	return row, nil
}

// ApproveClaim approves the waiting claim claimID, which the decider saw at version, and writes its payment in one
// transaction, in this order:
//
//  1. decide it APPROVED (decide: the refusals, the one conditional UPDATE, the APPROVED event by d);
//  2. insert its payment, PENDING, for the claim's coins to the claim's wallet, under reference (the transfer's
//     caller reference, "rewards:claim:" and the claim id; the table refuses any other), leased for lease and due when
//     the lease ends: the approval's own attempt holds the row for that long, so the retry job and a retry by hand
//     leave it alone, and an attempt that dies before it records anything is picked up by the job afterwards.
//
// An approved claim keeps what it holds, its yearly slot and its hackathon name (it is a count of waiting and
// approved claims), so releaseHolds is not called. The claim is approved exactly when its payment exists: the
// refusals are RejectClaim's (ErrAlreadyDecided with who and how, ErrClaimWithdrawn, ErrStateConflict, ErrNotFound),
// each leaves nothing behind, and two approvals or an approval and a rejection at once leave one winner and at most
// one payment. The claim is read back in the same transaction, as an approver sees it, with the payment (also the
// second result), which the caller pays after the commit.
func (s *Store) ApproveClaim(ctx context.Context, claimID string, version int, d Decider, reference string, lease time.Duration) (*Claim, *Payment, error) {
	var out *Claim
	err := s.inTx(ctx, func(q *store.Queries) error {
		now := s.now().UTC()
		row, err := decide(ctx, q, claimID, version, claims.StatusApproved, d, "", now)
		if err != nil {
			return err
		}
		leaseEnd := now.Add(lease)
		if err := q.InsertPayment(ctx, store.InsertPaymentParams{
			ClaimID: row.ID, Reference: reference, Amount: row.Coins, ToAddress: row.WalletAddress,
			NextAttemptAt: nullTime(&leaseEnd), LeasedUntil: nullTime(&leaseEnd), CreatedAt: now,
		}); err != nil {
			return err
		}
		out, err = readClaim(ctx, q, row.ID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return out, out.Payment, nil
}

// RejectClaim rejects the waiting claim claimID, which the decider saw at version, with reason (already checked
// and trimmed) in one transaction, in this order:
//
//  1. decide it REJECTED (decide: the refusals, the one conditional UPDATE, the REJECTED event by d);
//  2. give back what it held (releaseHolds): its yearly slot and its hackathon name, as a withdrawal does;
//  3. queue the claim_rejected email to the claimant (enqueue: nothing while email is off, and an unusable
//     address is skipped, with a warning once the rejection is stored, so the email can never fail it).
//
// A claim somebody else decided is ErrAlreadyDecided (with who and how), a withdrawn one ErrClaimWithdrawn, a
// waiting one at another version ErrStateConflict, an unknown id ErrNotFound; each leaves nothing behind. Two
// rejections at once: one succeeds. The claim is read back in the same transaction, as an approver sees it.
func (s *Store) RejectClaim(ctx context.Context, claimID string, version int, d Decider, reason string) (*Claim, error) {
	var out *Claim
	var skipped string // the problem with the claimant's address, when the email was skipped
	err := s.inTx(ctx, func(q *store.Queries) error {
		skipped = "" // a deadlock retry starts again
		row, err := decide(ctx, q, claimID, version, claims.StatusRejected, d, reason, s.now().UTC())
		if err != nil {
			return err
		}
		if err := releaseHolds(ctx, q, row); err != nil {
			return err
		}
		out, err = readClaim(ctx, q, row.ID)
		if err != nil {
			return err
		}
		skipped, err = s.enqueue(ctx, q, notifications.TemplateClaimRejected, out.UserEmail, rejectedEmail(out, d), notifications.TemplateClaimRejected+":"+out.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	logSkipped(ctx, notifications.TemplateClaimRejected, skipped) // only now that the rejection is stored
	return out, nil
}

// rejectedEmail is the payload of the claim_rejected email for the claim c as it reads after the rejection by d:
// the reason and who decided, and the claimant's first name (the first word of the name their SUBMITTED event
// holds). It carries no note, link, file or wallet.
func rejectedEmail(c *Claim, d Decider) notifications.ClaimDecisionEmail {
	return notifications.ClaimDecisionEmail{
		ClaimNo: c.ClaimNo, FirstName: firstName(c.UserName), ActivityName: c.ActivityName, Coins: c.Coins,
		Reason: c.DecisionReason, DeciderName: d.Name,
	}
}
