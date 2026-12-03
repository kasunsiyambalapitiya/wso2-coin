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
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// Upload is one evidence file's row. ClaimID is nil until a claim is sent with the file. The file itself is
// the blob at BlobPath; FileName is only the name shown back to people.
type Upload struct {
	ID          string
	OwnerEmail  string
	BlobPath    string
	FileName    string
	ContentType string
	SizeBytes   int64
	ClaimID     *string
	CreatedAt   time.Time
}

// CreateUpload writes an unattached upload. A zero CreatedAt means now; a row put back after a failed blob
// delete passes its old CreatedAt, so the cleanup job still counts it from the first upload.
func (s *Store) CreateUpload(ctx context.Context, u Upload) error {
	created := u.CreatedAt
	if created.IsZero() {
		created = s.now()
	}
	return s.q.CreateEvidenceFile(ctx, store.CreateEvidenceFileParams{
		ID: u.ID, OwnerEmail: u.OwnerEmail, BlobPath: u.BlobPath, FileName: u.FileName,
		ContentType: u.ContentType, SizeBytes: u.SizeBytes, CreatedAt: created.UTC(),
	})
}

// CountUnattached is how many uploads email holds that no claim has taken and that were created after the
// cutoff, which is the orphan TTL back from now: a send refuses an older upload, so an older one does not count
// toward the limit (it waits only for the cleanup job). An upload created exactly at the cutoff is refused too.
func (s *Store) CountUnattached(ctx context.Context, email string, after time.Time) (int, error) {
	n, err := s.q.CountUnattachedEvidence(ctx, store.CountUnattachedEvidenceParams{OwnerEmail: email, CreatedAt: after.UTC()})
	return int(n), err
}

// DeleteUnattached removes the upload id if email owns it and no claim has taken it, and returns what it
// removed, so the caller can delete the blob. Someone else's upload, an attached one and an unknown id are all
// ErrNotFound. The row is locked while it is read, so a claim that is taking it at the same moment either wins
// (the delete finds it attached) or finds it gone.
func (s *Store) DeleteUnattached(ctx context.Context, id, email string) (*Upload, error) {
	var out *Upload
	err := s.inTx(ctx, func(q *store.Queries) error {
		row, err := q.GetUnattachedEvidenceForUpdate(ctx, store.GetUnattachedEvidenceForUpdateParams{ID: id, OwnerEmail: email})
		if err != nil {
			return notFound(err)
		}
		if err := q.DeleteEvidenceFile(ctx, row.ID); err != nil {
			return err
		}
		out = &Upload{
			ID: row.ID, OwnerEmail: row.OwnerEmail, BlobPath: row.BlobPath, FileName: row.FileName,
			ContentType: row.ContentType, SizeBytes: row.SizeBytes, CreatedAt: row.CreatedAt,
		}
		if row.ClaimID.Valid {
			out.ClaimID = &row.ClaimID.String
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
