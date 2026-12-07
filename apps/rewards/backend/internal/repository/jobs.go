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
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/store"
)

// ErrUploadAttached is DeleteUpload's answer for a row a claim has taken.
var ErrUploadAttached = errors.New("upload attached to a claim")

// JobState is a job's last run and cursor (rw_job_state).
type JobState struct {
	Cursor    string
	LastRunAt *time.Time
	Status    string
}

// GetJobState reads a job's state; a job that never ran has a zero state.
func (s *Store) GetJobState(ctx context.Context, job string) (JobState, error) {
	r, err := s.q.GetJobState(ctx, job)
	if errors.Is(err, sql.ErrNoRows) {
		return JobState{}, nil
	}
	if err != nil {
		return JobState{}, err
	}
	return JobState{Cursor: r.JobCursor.String, LastRunAt: timePtr(r.LastRunAt), Status: r.LastStatus.String}, nil
}

// SaveJobState records a run.
func (s *Store) SaveJobState(ctx context.Context, job string, st JobState) error {
	return s.q.SaveJobState(ctx, store.SaveJobStateParams{Job: job, JobCursor: nullStr(st.Cursor),
		LastRunAt: nullTime(st.LastRunAt), LastStatus: nullStr(st.Status)})
}

// WithJobLock runs fn only if this replica gets the job's GET_LOCK(name, 0) on a dedicated connection from the
// lock pool; otherwise it returns (false, nil). The lock is released when fn returns.
//
// A MySQL user lock belongs to the server, not to a database, so the name carries the database:
// rewards:<the first 16 hex characters of SHA2(DATABASE(), 256)>:job:<name>. Two environments whose databases
// share one MySQL server then never block each other's jobs. MySQL allows 64 characters, so name may have 35.
func (s *Store) WithJobLock(ctx context.Context, name string, fn func(ctx context.Context) error) (bool, error) {
	conn, err := s.locks.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var lock string
	if err := conn.QueryRowContext(ctx,
		"SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':job:', ?)", name).Scan(&lock); err != nil {
		return false, err
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lock).Scan(&got); err != nil {
		return false, err
	}
	if !got.Valid || got.Int64 != 1 {
		return false, nil
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SELECT RELEASE_LOCK(?)", lock)
	}()
	return true, fn(ctx)
}

// OrphanUploads lists up to limit uploads that no claim has taken and that were made before cutoff, oldest
// first: the cleanup job's candidates. The caller picks a cutoff old enough that a send can no longer take them
// (EVIDENCE_ORPHAN_TTL plus a margin), so a listed upload stays unattached.
func (s *Store) OrphanUploads(ctx context.Context, cutoff time.Time, limit int) ([]Upload, error) {
	rows, err := s.q.ListOrphanUploads(ctx, store.ListOrphanUploadsParams{CreatedAt: cutoff.UTC(), Limit: int32(limit)}) // #nosec G115 -- the job passes 500
	if err != nil {
		return nil, err
	}
	out := make([]Upload, 0, len(rows))
	for _, r := range rows {
		out = append(out, Upload{
			ID: r.ID, OwnerEmail: r.OwnerEmail, BlobPath: r.BlobPath, FileName: r.FileName,
			ContentType: r.ContentType, SizeBytes: r.SizeBytes, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// DeleteUpload removes the row of an upload that no claim has taken. The row goes only while it is unattached
// (a conditional delete). An id that is already gone is fine: nil. A row a claim took meanwhile is left as it is
// and answers ErrUploadAttached: the cleanup job deletes the row before the blob, so it then keeps the blob,
// and the claim its file. That cannot happen while every replica has the same EVIDENCE_ORPHAN_TTL and the clocks
// agree to within the cleanup margin, since a send refuses uploads older than the TTL, so the job reports it.
func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	n, err := s.q.DeleteOrphanUpload(ctx, id)
	if err != nil || n > 0 {
		return err
	}
	attached, err := s.q.UploadIsAttached(ctx, id)
	if err != nil {
		return err
	}
	if attached > 0 {
		return ErrUploadAttached
	}
	return nil
}

// KnownBlobPaths returns which of paths have a row in rw_evidence_files, attached or not. The cleanup job's
// sweep deletes blobs whose path is not in the result.
func (s *Store) KnownBlobPaths(ctx context.Context, paths []string) (map[string]bool, error) {
	known := make(map[string]bool, len(paths))
	if len(paths) == 0 {
		return known, nil
	}
	found, err := s.q.ListKnownBlobPaths(ctx, paths)
	if err != nil {
		return nil, err
	}
	for _, p := range found {
		known[p] = true
	}
	return known, nil
}
