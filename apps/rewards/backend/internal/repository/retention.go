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
	"slices"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// retentionStatuses are the claim states whose uploaded evidence files the evidence_retention job deletes once the
// retention (REWARDS_EVIDENCE_RETENTION_DAYS) has passed since the claim reached the state: an approval or a rejection
// at its decided_at, a withdrawal at its WITHDRAWN event's time (a withdrawn claim has no decided_at,
// ck_claims_decided; ListClaimsPastRetention reads the event). It is the one place that says which:
// ClaimsPastRetention chooses by it and DeleteRetainedEvidence refuses any other claim. Every state here is final, so
// a claim once chosen stays chosen. The evidence_deleted email words its sentence by the state
// (notifications.RenderEvidenceDeletedEmail), so a state added here needs its wording there, and a time in the query
// if it has no decided_at.
var retentionStatuses = []string{claims.StatusApproved, claims.StatusRejected, claims.StatusWithdrawn}

// errNotRetained is DeleteRetainedEvidence's refusal of a claim that is not in a retention status.
var errNotRetained = errors.New("repository: the claim's evidence is not subject to retention")

// RetentionClaim is a claim whose evidence files are due for deletion: its id and its number (for the log).
type RetentionClaim struct {
	ID      string
	ClaimNo string
}

// ClaimsPastRetention lists up to limit claims whose evidence files are due for deletion: in a retention status
// (retentionStatuses), in it since before reachedBefore (decided_at, or the WITHDRAWN event's time) and with at least
// one uploaded file left, the oldest first. Links are not files: a claim with links only is never listed.
func (s *Store) ClaimsPastRetention(ctx context.Context, reachedBefore time.Time, limit int) ([]RetentionClaim, error) {
	statuses := make([]store.ClaimStatus, 0, len(retentionStatuses))
	for _, st := range retentionStatuses {
		statuses = append(statuses, store.ClaimStatus(st))
	}
	rows, err := s.q.ListClaimsPastRetention(ctx, store.ListClaimsPastRetentionParams{
		Statuses: statuses, ReachedBefore: sql.NullTime{Time: reachedBefore.UTC(), Valid: true}, Limit: capInt32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]RetentionClaim, 0, len(rows))
	for _, r := range rows {
		out = append(out, RetentionClaim{ID: r.ID, ClaimNo: r.ClaimNo.String})
	}
	return out, nil
}

// DeleteRetainedEvidence deletes the uploaded evidence files of the claim claimID, which ClaimsPastRetention chose, in
// one transaction, in this order:
//
//  1. lock the claim's file rows (none: another run got there first, and nothing is done);
//  2. read the claim, which must be in a retention status (else errNotRetained, and nothing is done);
//  3. delete the file rows;
//  4. record the deletion at the store's clock (rw_claim_evidence_deletions; a claim that has its row keeps its time);
//  5. queue the evidence_deleted email to the claimant, copied to cc (People Operations; "" for no copy), saying the
//     files were deleted days after the claim was approved, rejected or withdrawn, by the state read in step 2
//     (enqueueCC: nothing while email is off, an unusable address skips the email with a warning once the deletion is
//     stored, and the email can never fail it; keyed by the claim's id).
//
// It returns the blob paths of the deleted rows, in upload order, for the caller to delete afterwards: the row goes
// before its blob, as in the cleanup job, so a crash or a failed blob delete leaves a blob with no row, which the
// cleanup's sweep deletes. Links, the claim and its payment are not touched. A second call finds no file and changes
// nothing, so the email is queued once.
func (s *Store) DeleteRetainedEvidence(ctx context.Context, claimID string, days int, cc string) ([]string, error) {
	var paths []string
	var skipped string // the problem with the claimant's address, when the email was skipped
	err := s.inTx(ctx, func(q *store.Queries) error {
		paths, skipped = nil, "" // a deadlock retry starts again
		files, err := q.LockClaimEvidence(ctx, nullStr(claimID))
		if err != nil || len(files) == 0 {
			return err
		}
		row, err := q.GetClaim(ctx, claimID)
		if err != nil {
			return notFound(err)
		}
		c := claimFromRow(row.Claim, row.UserName)
		if !slices.Contains(retentionStatuses, c.Status) {
			return fmt.Errorf("%w: %s is %s", errNotRetained, c.ClaimNo, c.Status)
		}
		if err := q.DeleteClaimEvidence(ctx, nullStr(claimID)); err != nil {
			return err
		}
		if err := q.InsertEvidenceDeletion(ctx, store.InsertEvidenceDeletionParams{ClaimID: claimID, DeletedAt: s.now().UTC()}); err != nil {
			return err
		}
		skipped, err = s.enqueueCC(ctx, q, notifications.TemplateEvidenceDeleted, c.UserEmail, []string{cc},
			evidenceDeletedEmail(c, days), notifications.TemplateEvidenceDeleted+":"+c.ID)
		if err != nil {
			return err
		}
		for _, f := range files {
			paths = append(paths, f.BlobPath)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	logSkipped(ctx, notifications.TemplateEvidenceDeleted, skipped) // only now that the deletion is stored
	return paths, nil
}

// evidenceDeletedEmail is the payload of the evidence_deleted email for the claim c: its number and activity, the
// claimant's first name (the first word of the name their SUBMITTED event holds), its state, which the wording
// follows, and the retention in days. It names no file, note, link or wallet.
func evidenceDeletedEmail(c *Claim, days int) notifications.EvidenceDeletedEmail {
	return notifications.EvidenceDeletedEmail{ClaimNo: c.ClaimNo, FirstName: firstName(c.UserName), ActivityName: c.ActivityName,
		Status: c.Status, Days: days}
}

// evidenceDeletion fills c's EvidenceDeletedAt when the retention deleted its files, and adds the EVIDENCE_DELETED line
// at the end of its history (the deletion comes after the decision or the withdrawal, the claim's last event). The line is made here, not
// read from rw_claim_events, whose type is an M1 ENUM that is never altered; no person made it, so it has no actor.
func evidenceDeletion(ctx context.Context, q *store.Queries, c *Claim) error {
	at, err := q.GetEvidenceDeletion(ctx, c.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	c.EvidenceDeletedAt = &at
	c.History = append(c.History, Event{Type: EventEvidenceDeleted, At: at})
	return nil
}
