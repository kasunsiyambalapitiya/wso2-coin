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

package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// EvidenceRetentionBatch is the most claims one evidence_retention run clears. Each one queues an email, so the first run
// after the job is turned on (or the retention is shortened) cannot email hundreds of people at once; the hourly runs
// that follow catch up.
const EvidenceRetentionBatch = 50

// EvidenceRetentionStore is the claims whose evidence is past the retention (repository.Store). DeleteRetainedEvidence
// deletes one claim's file rows, records the deletion and queues the evidence_deleted email in one transaction, and
// returns the blob paths; a claim another run has cleared returns none.
type EvidenceRetentionStore interface {
	ClaimsPastRetention(ctx context.Context, reachedBefore time.Time, limit int) ([]repository.RetentionClaim, error)
	DeleteRetainedEvidence(ctx context.Context, claimID string, days int, cc string) ([]string, error)
}

// BlobDeleter deletes one evidence blob (evidence.Client); a blob that is already gone counts as deleted.
type BlobDeleter interface {
	Delete(ctx context.Context, path string) error
}

// EvidenceRetention is the hourly job that deletes the uploaded evidence files of the claims approved, rejected or
// withdrawn more than days ago (REWARDS_EVIDENCE_RETENTION_DAYS; the store says which states, and from when), at most
// EvidenceRetentionBatch claims a run, the oldest first. For each one the store deletes the file rows, records the
// deletion on the claim and queues the evidence_deleted email to the claimant, worded for the claim's state and
// copied to peopleOps (REWARDS_PEOPLE_OPS_EMAIL; "" for no copy), in one transaction; then the job deletes
// the blobs. The row goes before its blob, as in evidence_cleanup: a crash, or a blob that cannot be deleted, leaves
// a blob with no row, which evidence_cleanup's sweep deletes once it is older than the orphan TTL. A claim cleared by
// another run in between returns no file and is skipped, so its email is queued once.
//
// One claim that cannot be cleared, or one blob that cannot be deleted, does not stop the rest; the run then returns
// an error, so the job's saved status is failed, and the next run picks up a claim whose rows are still there. The log
// carries claim numbers and counts only.
func EvidenceRetention(store EvidenceRetentionStore, blobs BlobDeleter, days int, peopleOps string, now func() time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		due, err := store.ClaimsPastRetention(ctx, now().Add(-time.Duration(days)*24*time.Hour), EvidenceRetentionBatch)
		if err != nil {
			return err
		}
		r := &evidenceRetention{claims: len(due)}
		for _, c := range due {
			if err := ctx.Err(); err != nil {
				r.fail(err)
				break
			}
			paths, err := store.DeleteRetainedEvidence(ctx, c.ID, days, peopleOps)
			if err != nil {
				r.claimsFailed++
				r.fail(err)
				slog.WarnContext(ctx, "evidence_retention: a claim's files could not be deleted; the next run tries again",
					"claimNo", c.ClaimNo, "err", apierror.LogSafe(err))
				continue
			}
			if len(paths) == 0 {
				continue // another run cleared it first
			}
			r.claimsDeleted++
			r.files += len(paths)
			failed := 0
			for _, p := range paths {
				if err := blobs.Delete(ctx, p); err != nil {
					failed++
					r.fail(err)
					continue
				}
				r.blobsDeleted++
			}
			r.blobsFailed += failed
			slog.InfoContext(ctx, "evidence_deleted", "claimNo", c.ClaimNo, "files", len(paths))
			if failed > 0 {
				slog.WarnContext(ctx, "evidence_retention: blobs left for the evidence_cleanup sweep", "claimNo", c.ClaimNo, "blobsFailed", failed)
			}
		}
		slog.InfoContext(ctx, "evidence_retention", "claims", r.claims, "claimsDeleted", r.claimsDeleted, "claimsFailed", r.claimsFailed,
			"files", r.files, "blobsDeleted", r.blobsDeleted, "blobsFailed", r.blobsFailed)
		return r.err()
	}
}

// retention is one run's counts and its first failure.
type evidenceRetention struct {
	claims, claimsDeleted, claimsFailed int
	files, blobsDeleted, blobsFailed    int
	first                               error
}

func (r *evidenceRetention) fail(err error) {
	if r.first == nil {
		r.first = err
	}
}

// err is nil when everything went through; otherwise the counts of what did not and the first cause, kept wrapped
// so the runner's log reduces a database error to its number.
func (r *evidenceRetention) err() error {
	if r.first == nil {
		return nil
	}
	return fmt.Errorf("evidence retention: %d claims and %d blobs failed: %w", r.claimsFailed, r.blobsFailed, r.first)
}
