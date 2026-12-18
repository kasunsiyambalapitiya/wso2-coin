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
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// The refusals of the send transaction (backend-spec §8.1 step 8). Each leaves nothing behind: no claim, no
// quota slot, no attached upload.
var (
	// ErrLimitReached: the activity's yearly limit is used for the year of the date completed (409 limit_reached).
	ErrLimitReached = errors.New("yearly limit reached")
	// ErrEvidenceNotUsable: an upload is not the caller's, is already attached, or is older than the orphan TTL
	// (400 evidence_not_usable).
	ErrEvidenceNotUsable = errors.New("evidence not usable")
	// ErrActivityInactive: the activity was retired, or deleted while the claim was being sent (409 activity_inactive).
	ErrActivityInactive = errors.New("activity inactive")
	// ErrDuplicateRequest: the caller already has a claim with this clientRequestId, which a parallel send of the
	// same request committed first. The caller reads that claim (ClaimByRequest) and replays it.
	ErrDuplicateRequest = errors.New("a claim with this request id exists")
)

// ErrStateConflict refuses a withdrawal of a claim that is not WAITING: decided or withdrawn already, or changed
// by someone else between the read and the update (409 state_conflict). A decision answers it too, but only for
// a claim that is still waiting at another version than the decider saw; a decided or withdrawn claim has its
// own refusal there (ErrAlreadyDecided, ErrClaimWithdrawn).
var ErrStateConflict = errors.New("claim is not waiting")

// ErrEventClaimed refuses a second waiting or approved claim for one hackathon name in a year (design §5.9; 409
// event_already_claimed). ClaimNo is the claim that holds the name. The message is shown to the employee.
type ErrEventClaimed struct{ ClaimNo string }

func (e ErrEventClaimed) Error() string {
	return fmt.Sprintf("You already claimed this hackathon in %s.", e.ClaimNo)
}

// ErrWaitingLimitReached refuses a send when the claimant already has Max claims WAITING (NewClaim.MaxWaiting,
// REWARDS_MAX_WAITING_CLAIMS; 409 waiting_limit_reached). Every waiting claim emails the approver it names, so the cap
// is what keeps one person from filling an approver's inbox (security review). Max is the cap, which the handler's
// message names; it is a value rather than a plain sentinel for that reason, as ErrEventClaimed carries its claim. Like
// the other refusals of the send transaction it leaves nothing behind.
type ErrWaitingLimitReached struct{ Max int }

func (e ErrWaitingLimitReached) Error() string {
	return fmt.Sprintf("the claimant already has %d waiting claims", e.Max)
}

// The index names a duplicate-entry error is told apart by (the MySQL message ends "for key 'table.index'").
const (
	keyClaimRequest = "uq_claims_request"
	keyPrimary      = "PRIMARY"
)

// The foreign keys that point at rw_activities from the claim's own writes: the claim insert and the yearly count
// (fkConstraint reads them from the message of error 1452).
const (
	fkClaimsActivity = "fk_claims_activity"
	fkQuotaActivity  = "fk_claim_quota_activity"
)

// activityGone reports whether err is the foreign key violation of a claim for an activity that is no longer there (a
// delete got in between the read that checked it and the send). Any other foreign key violation, and the number
// alone, is not: it is an error like any other.
func activityGone(err error) bool {
	c := fkConstraint(err)
	return c == fkClaimsActivity || c == fkQuotaActivity
}

// Event types of a claim's history (rw_claim_events.type), and EVIDENCE_DELETED, which is not a row there: a claim
// whose files the retention deleted gets it from rw_claim_evidence_deletions (evidenceDeletion).
const (
	EventSubmitted       = "SUBMITTED"
	EventWithdrawn       = "WITHDRAWN"
	EventApproved        = "APPROVED"
	EventRejected        = "REJECTED"
	EventEvidenceDeleted = "EVIDENCE_DELETED"
)

// Event is one line of a claim's history. ActorEmail is for deciding who "you" is; it is never returned. An
// EVIDENCE_DELETED line has neither an email nor a name: no person made it.
type Event struct {
	Type       string
	ActorEmail string
	ActorName  string // "" when NULL
	At         time.Time
}

// NewClaim is a claim the send-claim service has checked, with the snapshot it is stored with (design D6):
// the activity's names and coins, and the resolved approver. MaxPerYear and EventGroup are the activity's limit
// and hackathon group at send time; they decide the quota and the name-key steps. EventName and EventKey are
// set exactly when EventGroup is. Emails are trimmed and lower-cased; the dates are civil dates as midnight UTC.
// NotifyTo is the address the approver is emailed at ("" for none: nothing is queued, and the send is unaffected);
// it is not stored on the claim. MaxWaiting is the waiting cap the send is counted against; it is not stored either.
type NewClaim struct {
	UserEmail       string
	UserID          string
	UserName        string // the claimant's display name, on the SUBMITTED event; "" for none
	ClientRequestID string

	ActivityID      string
	ActivityName    string
	CategoryName    string
	SubcategoryName string
	Coins           int
	MaxPerYear      *int // nil: no yearly limit

	// Approver is stored as it is: kind, email and name, and the House exactly for HOUSE_OR_PEOPLE_OPS, so the
	// schema's ck_claims_house holds.
	Approver catalog.Resolved

	EventGroup string // "" unless the activity has one (hackathon)
	EventName  string // as typed, trimmed
	EventKey   string // claims.EventKey(EventName)

	// EventNameAsSent is the event name the request carried, whatever the activity then took (nil: none). The send
	// transaction reads the activity again, and when its hackathon group is no longer the one the claim was checked
	// under it applies the event-name rule (claims.CheckEventName) to this, as the service would have.
	EventNameAsSent *string

	DateCompleted  time.Time
	Note           string
	WalletAddress  string
	OrganizerEmail string // "" when none was named

	NotifyTo string

	// MaxWaiting is how many WAITING claims the claimant may have once this one is stored (REWARDS_MAX_WAITING_CLAIMS),
	// at least 1: a claimant who already has MaxWaiting is refused with ErrWaitingLimitReached. The count is keyed on
	// UserEmail, the identity the yearly limit is counted by. There is no "no cap" value: below 1 InsertClaim refuses
	// the claim as a programming error, so a caller that forgets to set it fails loudly instead of lifting the cap.
	MaxWaiting int
}

// Claim is a stored claim: the fields of the API's Claim (backend-spec §6.3) and the internal ones a handler
// needs to decide what to show. ApproverEmail and DecidedByEmail are never returned to a client, and UserEmail
// only to an approver, in the claim's approver view. Strings are "" for NULL; HouseID and DecidedAt are nil for
// NULL. Links, Evidence and History are in their stored order.
type Claim struct {
	ID              string
	ClaimNo         string
	UserEmail       string
	UserName        string // the claimant's name: the SUBMITTED event's actor_name, "" when it has none
	ClientRequestID string
	Status          string // claims.Status*

	ActivityID      string
	ActivityName    string
	CategoryName    string
	SubcategoryName string
	Coins           int

	ApproverKind  catalog.Approver // LEAD, ORGANIZER, PEOPLE_OPS or HOUSE_OR_PEOPLE_OPS
	ApproverEmail string
	ApproverName  string
	HouseID       *int
	HouseName     string

	EventName         string
	DateCompleted     time.Time
	Note              string
	WalletAddress     string
	CountsTowardLimit bool

	DecisionReason string
	DecidedByName  string
	DecidedByEmail string // "" for NULL; decides who may still see a decided claim, never returned to a client
	DecidedAt      *time.Time

	Version   int
	CreatedAt time.Time
	UpdatedAt time.Time

	Links    []string
	Evidence []Upload
	History  []Event

	// EvidenceDeletedAt is when the evidence_retention job deleted the claim's uploaded files (Evidence is empty then);
	// nil for a claim whose files were not deleted. Set by withParts, so a list item has none.
	EvidenceDeletedAt *time.Time

	// Payment is the claim's payout, set only on an approved claim that has one (every approval writes it); nil for
	// every other claim. Every read fills it in one place: withParts for one claim, attachPayments for a list.
	Payment *Payment
}

// InsertClaim stores a checked claim in one transaction (backend-spec §8.1 step 8), in this order:
//
//  1. read the activity again under a shared lock (lockActivity) and apply it as it is now: it is ErrActivityInactive
//     when it was retired or deleted since the caller read it; a yearly limit or a hackathon group that changed since
//     is the one the claim is stored and counted under, with the rules the service applies (ErrLimitReached in step 3,
//     the event-name errors of claims.CheckEventName, ErrEventClaimed in step 7);
//  2. lock the uploads named in evidenceIDs; each must be the caller's, unattached and younger than orphanTTL,
//     else ErrEvidenceNotUsable;
//  3. refuse with ErrWaitingLimitReached when the claimant already has n.MaxWaiting claims WAITING (checkWaiting); with
//     a yearly limit, take a slot in rw_claim_quota for the year of the date completed, else ErrLimitReached;
//  4. insert the claim (WAITING) and set its number from its seq; a clash on uq_claims_request is
//     ErrDuplicateRequest;
//  5. queue the claim_waiting email to NotifyTo (enqueue: nothing while email is off, and an empty or unusable
//     address is skipped, with a warning once the claim is stored, so the email can never fail the send);
//  6. insert the links, attach the uploads and write the SUBMITTED event;
//  7. with an event group, insert the hackathon name key; a clash on its primary key is ErrEventClaimed with the
//     number of the claim that holds the name.
//
// The caller read the activity before the transaction, and a retire, an edit or a delete can commit in between. Step 1
// is what keeps a send from landing on a retired activity, or under a limit or a hackathon rule that was changed after
// the caller checked it: those writes take the row's exclusive lock, so each is before the send (seen by step 1, and
// its rules applied: the answers are the ones the rules already have) or waits for it. A delete that gets in first leaves no row; the foreign keys of steps 3 and 4 (fk_claim_quota_activity,
// fk_claims_activity, MySQL 1452) stay as the last guard and are ErrActivityInactive too, told by the name of the
// constraint; any other foreign key violation is an ordinary error. Any refusal rolls everything back, the queued
// email included, so the uploads stay usable for a corrected send and nobody is emailed about a claim that does not
// exist. The claim is read back in the same transaction, with its links, files and history.
//
// The transaction runs under the claimant's lock (withClaimantLock), so one person's sends are serial: the waiting
// count of step 3 has no row to lock, as the yearly limit has its quota row, and the lock is what keeps two parallel
// sends from both counting MaxWaiting-1. ErrClaimantBusy when another send of the same person held it for the whole
// wait.
func (s *Store) InsertClaim(ctx context.Context, n NewClaim, evidenceIDs, links []string, orphanTTL time.Duration) (*Claim, error) {
	if (n.EventGroup == "") != (n.EventKey == "") {
		return nil, errors.New("repository: a claim has an event key exactly when its activity has an event group")
	}
	if n.MaxWaiting < 1 {
		return nil, errors.New("repository: a claim needs a waiting cap of at least 1")
	}
	year := int16(n.DateCompleted.Year()) // #nosec G115 -- the date checks keep it between the launch and today
	var out *Claim
	var skipped string // the problem with the approver's address, when the email was skipped
	send := func(q *store.Queries) error {
		skipped = "" // a deadlock retry starts again
		now := s.now().UTC()
		n := n // a deadlock retry starts from the claim as it was handed in, not as the last try adjusted it
		n, err := lockActivity(ctx, q, n)
		if err != nil {
			return err
		}
		if err := lockUploads(ctx, q, n.UserEmail, evidenceIDs, now.Add(-orphanTTL)); err != nil {
			return err
		}
		if err := checkWaiting(ctx, q, n.UserEmail, n.MaxWaiting); err != nil {
			return err
		}
		if n.MaxPerYear != nil {
			if err := takeSlot(ctx, q, n.UserEmail, n.ActivityID, year, *n.MaxPerYear); err != nil {
				return err
			}
		}
		id := newID()
		seq, err := q.InsertClaim(ctx, insertParams(id, n, now))
		if duplicateKey(err) == keyClaimRequest {
			return ErrDuplicateRequest
		}
		if err != nil {
			return err
		}
		claimNo := claims.FormatClaimNo(uint64(seq)) // #nosec G115 -- an AUTO_INCREMENT value is positive
		if err := q.SetClaimNo(ctx, store.SetClaimNoParams{ClaimNo: nullStr(claimNo), ID: id}); err != nil {
			return err
		}
		if skipped, err = s.enqueue(ctx, q, notifications.TemplateClaimWaiting, n.NotifyTo, waitingEmail(n, claimNo), notifications.TemplateClaimWaiting+":"+id); err != nil {
			return err
		}
		for i, l := range links {
			if err := q.InsertClaimLink(ctx, store.InsertClaimLinkParams{ClaimID: id, Url: l, SortOrder: int32(i)}); err != nil { // #nosec G115 -- at most 3 links
				return err
			}
		}
		if len(evidenceIDs) > 0 {
			if err := q.AttachEvidence(ctx, store.AttachEvidenceParams{
				ClaimID: nullStr(id), AttachedAt: nullTime(&now), Ids: evidenceIDs,
			}); err != nil {
				return err
			}
		}
		if err := q.InsertClaimEvent(ctx, store.InsertClaimEventParams{
			ClaimID: id, Type: store.ClaimEventType(EventSubmitted), ActorEmail: n.UserEmail, ActorName: nullStr(n.UserName), At: now,
		}); err != nil {
			return err
		}
		if n.EventGroup != "" {
			if err := claimEventKey(ctx, q, n, year, id); err != nil {
				return err
			}
		}
		out, err = readClaim(ctx, q, id)
		return err
	}
	err := s.withClaimantLock(ctx, n.UserEmail, func(conn *sql.Conn) error { return s.inTxOn(ctx, conn, send) })
	if activityGone(err) {
		// The activity was deleted after lockActivity found it: not possible while its shared lock is held, so this
		// is the last guard. The foreign key fires in the quota upsert for a limited activity and in the claim insert
		// for any other, so the whole transaction's error is read, not one statement's, and told by the
		// constraint's name: another foreign key violation is not this. Nothing is left behind: the transaction
		// rolled back.
		return nil, ErrActivityInactive
	}
	if err != nil {
		return nil, err
	}
	logSkipped(ctx, notifications.TemplateClaimWaiting, skipped) // only now that the claim is stored
	return out, nil
}

// emailDate is how a date reads in an email: "2 Jan 2006".
const emailDate = "2 Jan 2006"

// waitingEmail is the payload of the claim_waiting email for the claim n just stored under claimNo. It names the
// claim, the employee and the activity, and carries no note, link, file or wallet. The approver kind is the
// catalog's own value (catalog.Approver*), which the template matches; the House's name is there for a House claim.
func waitingEmail(n NewClaim, claimNo string) notifications.ClaimWaitingEmail {
	e := notifications.ClaimWaitingEmail{
		ClaimNo: claimNo, EmployeeName: n.UserName, ActivityName: n.ActivityName, Coins: n.Coins,
		DateCompleted: n.DateCompleted.UTC().Format(emailDate), ApproverKind: string(n.Approver.Kind),
	}
	if h := n.Approver.House; h != nil {
		e.HouseName = h.Name
	}
	return e
}

// WithdrawClaim withdraws email's claim claimNo (backend-spec §8.2) in one transaction, in this order:
//
//  1. read the claim; someone else's and an unknown number are ErrNotFound, one that is not WAITING is
//     ErrStateConflict;
//  2. move it to WITHDRAWN, bumping its version, only while it is still WAITING at the version read: a parallel
//     withdrawal or decision that got there first leaves no row and is ErrStateConflict too;
//  3. give back what the claim holds (releaseHolds): its yearly slot and its hackathon name;
//  4. write the WITHDRAWN event by email, named actorName ("" for none).
//
// Evidence and links stay with the claim. The claim is read back in the same transaction.
func (s *Store) WithdrawClaim(ctx context.Context, email, claimNo, actorName string) (*Claim, error) {
	var out *Claim
	err := s.inTx(ctx, func(q *store.Queries) error {
		found, err := q.GetClaimByNo(ctx, store.GetClaimByNoParams{UserEmail: email, ClaimNo: nullStr(claimNo)})
		if err != nil {
			return notFound(err)
		}
		row := found.Claim
		if string(row.Status) != claims.StatusWaiting {
			return ErrStateConflict
		}
		now := s.now().UTC()
		changed, err := q.WithdrawClaim(ctx, store.WithdrawClaimParams{ID: row.ID, Version: row.Version, UpdatedAt: now})
		if err != nil {
			return err
		}
		if changed == 0 {
			return ErrStateConflict
		}
		if err := releaseHolds(ctx, q, row); err != nil {
			return err
		}
		if err := q.InsertClaimEvent(ctx, store.InsertClaimEventParams{
			ClaimID: row.ID, Type: store.ClaimEventType(EventWithdrawn), ActorEmail: email, ActorName: nullStr(actorName), At: now,
		}); err != nil {
			return err
		}
		out, err = readClaim(ctx, q, row.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// releaseHolds gives back what a waiting claim held when it leaves WAITING without being approved (a withdrawal
// or a rejection), in the transaction that moves it, so the count and the name keys never drift from the claims:
//
//   - when the claim took a yearly slot (counts_toward_limit, not what the catalog says now), the slot goes back
//     to the year of its date completed; a count that is already 0 stays at 0 and is logged as
//     quota_release_skipped, by claim and activity (never by person), because it is drift the release must not
//     turn into a failure;
//   - when it holds a hackathon name, the name key is deleted, so the name can be claimed again.
//
// row is the claim as read before the state change.
func releaseHolds(ctx context.Context, q *store.Queries, row store.Claim) error {
	if row.CountsTowardLimit {
		released, err := q.ReleaseQuotaSlot(ctx, store.ReleaseQuotaSlotParams{
			UserEmail: row.UserEmail, ActivityID: row.ActivityID, Year: int16(row.DateCompleted.Year()), // #nosec G115 -- the year the send stored it under
		})
		if err != nil {
			return err
		}
		if released == 0 { // the count was already 0: leave a trace of the drift and carry on
			slog.WarnContext(ctx, "quota_release_skipped", "claimNo", row.ClaimNo.String, "activityId", row.ActivityID)
		}
	}
	if row.EventKey.Valid {
		return q.DeleteEventKeyByClaim(ctx, row.ID)
	}
	return nil
}

// lockActivity reads n's activity again, with a shared lock that holds until the send transaction ends, and returns n
// as it is for the activity now. Gone or retired is ErrActivityInactive. A yearly limit that differs from n's is the
// one the claim is counted under (takeSlot then refuses it with ErrLimitReached when it is used up, and a claim for an
// activity with no limit any more takes no slot and does not count toward one). A hackathon group that differs gets
// the event-name rule of the new group applied to the name the request carried (claims.CheckEventName, as the service
// does: a name is required for a group, and not accepted without one), and the name key is taken, or not, under it.
// The errors are the ones those rules already have, so a send that raced an edit answers as one made just after it.
// A change to anything else (name, coins, hint, approver) does not matter here: the claim keeps the snapshot it was
// sent with (design D6).
func lockActivity(ctx context.Context, q *store.Queries, n NewClaim) (NewClaim, error) {
	row, err := q.LockActivityForClaim(ctx, n.ActivityID)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrActivityInactive
	}
	if err != nil {
		return n, err
	}
	if !row.Active {
		return n, ErrActivityInactive
	}
	n.MaxPerYear = int16Ptr(row.MaxPerYear)
	if group := row.EventGroup.String; group != n.EventGroup { // NULL reads as ""
		name, key, err := claims.CheckEventName(group, n.EventNameAsSent)
		if err != nil {
			return n, err
		}
		n.EventGroup, n.EventName, n.EventKey = group, name, key
	}
	return n, nil
}

// lockUploads locks the caller's uploads among ids and refuses the send unless every id is one of them, not yet
// attached, and created after cutoff.
func lockUploads(ctx context.Context, q *store.Queries, owner string, ids []string, cutoff time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.LockEvidenceForClaim(ctx, store.LockEvidenceForClaimParams{OwnerEmail: owner, Ids: ids})
	if err != nil {
		return err
	}
	if len(rows) != len(ids) { // someone else's, unknown, or the same id twice
		return ErrEvidenceNotUsable
	}
	for _, r := range rows {
		if r.ClaimID.Valid || !r.CreatedAt.After(cutoff) {
			return ErrEvidenceNotUsable
		}
	}
	return nil
}

// takeSlot takes one of max slots for (email, activity, year). The upsert makes sure the row exists and locks
// it; the conditional update is what refuses the slot past the limit.
func takeSlot(ctx context.Context, q *store.Queries, email, activityID string, year int16, max int) error {
	if err := q.EnsureQuota(ctx, store.EnsureQuotaParams{UserEmail: email, ActivityID: activityID, Year: year}); err != nil {
		return err
	}
	taken, err := q.TakeQuotaSlot(ctx, store.TakeQuotaSlotParams{
		UserEmail: email, ActivityID: activityID, Year: year, MaxPerYear: int8(max), // #nosec G115 -- max_per_year is a TINYINT
	})
	if err != nil {
		return err
	}
	if taken == 0 {
		return ErrLimitReached
	}
	return nil
}

// checkWaiting refuses the send with ErrWaitingLimitReached when email already has max claims WAITING; a claimant
// with max-1 waiting sends one more. It is keyed on the email the yearly limit is counted by, and counts WAITING claims
// only: a decided or withdrawn claim no longer emails anyone. The count is a plain read, which is enough because it
// runs under the claimant's lock (withClaimantLock): every send of this person that could add a waiting claim holds
// that lock until its transaction is over, so the read, a fresh snapshot under READ COMMITTED, sees each of them
// committed or rolled back. A withdrawal or a decision can only lower the count, so it takes no lock.
func checkWaiting(ctx context.Context, q *store.Queries, email string, max int) error {
	waiting, err := q.CountWaitingClaims(ctx, email)
	if err != nil {
		return err
	}
	if waiting >= int64(max) {
		return ErrWaitingLimitReached{Max: max}
	}
	return nil
}

// claimantLockPrefix starts the suffix of a claimant's lock (userLock): claimant: and the first 24 hex characters of
// SHA-256 of the claimant's email, 33 characters of the 39 a suffix may have. The address is hashed so that it is not
// in the lock's name, which MySQL lists in performance_schema; two addresses that shared a lock would only make their
// sends wait for each other.
const claimantLockPrefix = "claimant:"

// claimantWait is how many seconds a send waits for its claimant's lock (Store.claimantWait starts as this). A send
// holds it for one short transaction, so a wait this long means something is stuck; it is well inside the server's
// 60 s write timeout. A waiting send holds a pool connection for the wait (withClaimantLock takes the connection
// first), so one person's parallel sends can hold as many connections as the claims bucket lets through at once;
// DB_MAX_OPEN_CONNS needs headroom above that burst (README).
const claimantWait = 10

// ErrClaimantBusy: another send of the same claimant held the claimant's lock for the whole wait (claimantWait seconds).
// Nothing was written, so a retry is safe: the handler answers it 503 claim_busy, as the catalog's lock is 503
// catalog_busy.
var ErrClaimantBusy = errors.New("another send of the same claimant holds the claimant lock")

// claimantLockSuffix is the suffix of email's lock name.
func claimantLockSuffix(email string) string {
	sum := sha256.Sum256([]byte(email))
	return claimantLockPrefix + hex.EncodeToString(sum[:])[:24]
}

// withClaimantLock runs fn on a connection that holds email's claimant lock, and lets the lock go when fn returns, so
// the sends of one person are serial (the waiting cap, checkWaiting). The catalog's category lock is the other user
// lock; a send never waits for it while it holds this one, nor the reverse, so the two cannot wait for each other.
func (s *Store) withClaimantLock(ctx context.Context, email string, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	release, err := userLock(ctx, conn, claimantLockSuffix(email), s.claimantWait, ErrClaimantBusy)
	if err != nil {
		return err
	}
	defer release()
	return fn(conn)
}

// claimEventKey inserts the claim's hackathon name key. When the name is taken it reads the holder's number
// while this transaction still holds the lock the failed insert took on that key, so the holder cannot be
// withdrawn in between.
func claimEventKey(ctx context.Context, q *store.Queries, n NewClaim, year int16, claimID string) error {
	err := q.InsertEventKey(ctx, store.InsertEventKeyParams{
		UserEmail: n.UserEmail, EventGroup: n.EventGroup, EventKey: n.EventKey, Year: year, ClaimID: claimID,
	})
	if duplicateKey(err) != keyPrimary {
		return err
	}
	holder, herr := q.GetEventKeyHolder(ctx, store.GetEventKeyHolderParams{
		UserEmail: n.UserEmail, EventGroup: n.EventGroup, EventKey: n.EventKey, Year: year,
	})
	if herr != nil {
		return fmt.Errorf("read the claim that holds a hackathon name: %w", herr)
	}
	return ErrEventClaimed{ClaimNo: holder.String}
}

func insertParams(id string, n NewClaim, now time.Time) store.InsertClaimParams {
	p := store.InsertClaimParams{
		ID: id, UserEmail: n.UserEmail, UserID: n.UserID, ClientRequestID: n.ClientRequestID,
		ActivityID: n.ActivityID, ActivityName: n.ActivityName, CategoryName: n.CategoryName, SubcategoryName: n.SubcategoryName,
		Coins:         int32(n.Coins), // #nosec G115 -- catalog coins are checked by SyncCatalog
		ApproverKind:  store.ApproverKind(n.Approver.Kind),
		ApproverEmail: nullStr(n.Approver.Email), ApproverName: nullStr(n.Approver.Name),
		EventName: nullStr(n.EventName), EventKey: nullStr(n.EventKey),
		DateCompleted: n.DateCompleted, Note: n.Note, WalletAddress: n.WalletAddress,
		CountsTowardLimit: n.MaxPerYear != nil, OrganizerEmail: nullStr(n.OrganizerEmail), CreatedAt: now,
	}
	if h := n.Approver.House; h != nil {
		p.HouseID = nullInt(&h.ID)
		p.HouseName = nullStr(h.Name)
	}
	return p
}

// ClaimByRequest returns email's claim sent with requestID, with its links, files and history, or ErrNotFound.
func (s *Store) ClaimByRequest(ctx context.Context, email, requestID string) (*Claim, error) {
	row, err := s.q.GetClaimByRequest(ctx, store.GetClaimByRequestParams{UserEmail: email, ClientRequestID: requestID})
	if err != nil {
		return nil, notFound(err)
	}
	return withParts(ctx, s.q, claimFromRow(row.Claim, row.UserName))
}

// ListClaims returns email's claims, newest first (highest seq), limit of them from offset, with the number of
// claims email has in each state. status is "" for every state or one of claims.Status*; it narrows items and
// total, not counts. counts always has all four states; total is the size of the list before paging, so it is
// counts[status] (or the sum of all four) as read here. An item has no links, files or history: they are
// ClaimDetail's. An approved item has its payment.
func (s *Store) ListClaims(ctx context.Context, email, status string, limit, offset int) (items []Claim, total int, counts map[string]int, err error) {
	rows, err := s.q.CountClaimsByStatus(ctx, email)
	if err != nil {
		return nil, 0, nil, err
	}
	counts = map[string]int{claims.StatusWaiting: 0, claims.StatusApproved: 0, claims.StatusRejected: 0, claims.StatusWithdrawn: 0}
	for _, r := range rows {
		counts[string(r.Status)] = int(r.N)
	}
	if status == "" {
		for _, n := range counts {
			total += n
		}
	} else {
		total = counts[status]
	}
	list, err := s.q.ListClaims(ctx, store.ListClaimsParams{
		UserEmail: email, Status: store.NullClaimStatus{ClaimStatus: store.ClaimStatus(status), Valid: status != ""},
		Limit: capInt32(limit), Offset: capInt32(offset),
	})
	if err != nil {
		return nil, 0, nil, err
	}
	items = make([]Claim, 0, len(list))
	for _, r := range list {
		items = append(items, *claimFromRow(r.Claim, r.UserName))
	}
	if err := attachPayments(ctx, s.q, items); err != nil {
		return nil, 0, nil, err
	}
	return items, total, counts, nil
}

// capInt32 is n for the LIMIT and OFFSET of a query, held to what an INT holds: an offset past it is past the
// last row anyway, and it must not wrap to a small one.
func capInt32(n int) int32 { return int32(min(n, math.MaxInt32)) } // #nosec G115 -- held to MaxInt32 here

// ClaimDetail returns email's claim claimNo with its links, files and history, or ErrNotFound. Someone else's
// claim and an unknown number are the same ErrNotFound.
func (s *Store) ClaimDetail(ctx context.Context, email, claimNo string) (*Claim, error) {
	row, err := s.q.GetClaimByNo(ctx, store.GetClaimByNoParams{UserEmail: email, ClaimNo: nullStr(claimNo)})
	if err != nil {
		return nil, notFound(err)
	}
	return withParts(ctx, s.q, claimFromRow(row.Claim, row.UserName))
}

// readClaim reads the claim id with its links, files and history.
func readClaim(ctx context.Context, q *store.Queries, id string) (*Claim, error) {
	row, err := q.GetClaim(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	return withParts(ctx, q, claimFromRow(row.Claim, row.UserName))
}

// withParts fills c with its links, files, history, the retention's deletion of its files and payment, which are in
// their own tables.
func withParts(ctx context.Context, q *store.Queries, c *Claim) (*Claim, error) {
	var err error
	if c.Links, err = q.ListClaimLinks(ctx, c.ID); err != nil {
		return nil, err
	}
	files, err := q.ListClaimEvidence(ctx, nullStr(c.ID))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		c.Evidence = append(c.Evidence, uploadFromRow(f))
	}
	events, err := q.ListClaimEvents(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		c.History = append(c.History, Event{Type: string(e.Type), ActorEmail: e.ActorEmail, ActorName: e.ActorName.String, At: e.At})
	}
	if err := evidenceDeletion(ctx, q, c); err != nil {
		return nil, err
	}
	if c.Payment, err = paymentOf(ctx, q, c); err != nil {
		return nil, err
	}
	return c, nil
}

// claimFromRow is the claim of a row and the name its SUBMITTED event holds (NULL for none).
func claimFromRow(r store.Claim, userName sql.NullString) *Claim {
	return &Claim{
		ID: r.ID, ClaimNo: r.ClaimNo.String, UserEmail: r.UserEmail, UserName: userName.String, ClientRequestID: r.ClientRequestID, Status: string(r.Status),
		ActivityID: r.ActivityID, ActivityName: r.ActivityName, CategoryName: r.CategoryName, SubcategoryName: r.SubcategoryName,
		Coins: int(r.Coins), ApproverKind: catalog.Approver(r.ApproverKind), ApproverEmail: r.ApproverEmail.String,
		ApproverName: r.ApproverName.String, HouseID: intPtr(r.HouseID), HouseName: r.HouseName.String,
		EventName: r.EventName.String, DateCompleted: r.DateCompleted, Note: r.Note, WalletAddress: r.WalletAddress,
		CountsTowardLimit: r.CountsTowardLimit, DecisionReason: r.DecisionReason.String, DecidedByName: r.DecidedByName.String,
		DecidedByEmail: r.DecidedByEmail.String, DecidedAt: timePtr(r.DecidedAt), Version: int(r.Version), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func uploadFromRow(r store.EvidenceFile) Upload {
	u := Upload{
		ID: r.ID, OwnerEmail: r.OwnerEmail, BlobPath: r.BlobPath, FileName: r.FileName,
		ContentType: r.ContentType, SizeBytes: r.SizeBytes, CreatedAt: r.CreatedAt,
	}
	if r.ClaimID.Valid {
		claimID := r.ClaimID.String
		u.ClaimID = &claimID
	}
	return u
}
