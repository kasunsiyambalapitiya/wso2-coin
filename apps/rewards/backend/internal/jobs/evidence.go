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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

const (
	// CleanupBatch is the most unattached uploads, and the most blobs without a row, one run deletes.
	CleanupBatch = 500

	// CleanupMargin is added to EVIDENCE_ORPHAN_TTL before anything is deleted. A send refuses an upload older
	// than the TTL, so an upload past the TTL can no longer be attached; the margin keeps a replica whose
	// clock runs behind from taking one the job is about to delete.
	CleanupMargin = time.Hour

	// evidencePrefix is where every upload's blob lives (evidence.BlobPath).
	evidencePrefix = "claims/"
)

// OrphanStore is the upload rows the cleanup reads and deletes (repository.Store). DeleteUpload removes a row
// only while no claim has taken it. KnownBlobPaths says which of the blob paths have a row, attached or not.
type OrphanStore interface {
	OrphanUploads(ctx context.Context, cutoff time.Time, limit int) ([]repository.Upload, error)
	DeleteUpload(ctx context.Context, id string) error
	KnownBlobPaths(ctx context.Context, paths []string) (map[string]bool, error)
}

// Blobs is the evidence container (evidence.Client). Delete treats a blob that is already gone as deleted.
type Blobs interface {
	Delete(ctx context.Context, path string) error
	List(ctx context.Context, prefix string) ([]evidence.StoredBlob, error)
}

// EvidenceCleanup is the hourly job that deletes evidence nobody will use (backend-spec §9). Everything it
// touches is older than ttl plus CleanupMargin, so no send can still attach it.
//
//  1. Unattached uploads, oldest first: the blob first, then the row (only while it is unattached). A blob
//     that is already gone counts as deleted. A blob that cannot be deleted keeps its row, so the next run
//     finds it again.
//  2. Blobs under claims/ with the shape of an upload that have no row: what a crash between the upload and
//     its insert leaves behind.
//
// Each step handles at most CleanupBatch items. One failed delete does not stop the rest; the run then
// returns an error, so the job's saved status is failed. The log line carries counts only.
func EvidenceCleanup(store OrphanStore, blobs Blobs, ttl time.Duration, now func() time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		cutoff := now().Add(-(ttl + CleanupMargin))
		c := &cleanup{ctx: ctx, store: store, blobs: blobs, cutoff: cutoff}
		rows, err := store.OrphanUploads(ctx, cutoff, CleanupBatch)
		if err != nil {
			return err
		}
		c.rows = len(rows)
		for _, u := range rows {
			if c.cancelled() {
				break
			}
			c.deleteRow(u)
		}
		if c.ctx.Err() == nil {
			c.sweep()
		}
		slog.InfoContext(ctx, "evidence_cleanup", "rows", c.rows, "rowsDeleted", c.rowsDeleted, "rowsFailed", c.rowsFailed,
			"blobsListed", c.listed, "blobsDeleted", c.blobsDeleted, "blobsFailed", c.blobsFailed)
		return c.err()
	}
}

// cleanup is one run's counts and its first failure.
type cleanup struct {
	ctx    context.Context
	store  OrphanStore
	blobs  Blobs
	cutoff time.Time

	rows, rowsDeleted, rowsFailed     int
	listed, blobsDeleted, blobsFailed int
	first                             error
}

func (c *cleanup) fail(err error) {
	if c.first == nil {
		c.first = err
	}
}

// cancelled reports whether the run's context ended, and remembers it as the failure.
func (c *cleanup) cancelled() bool {
	if err := c.ctx.Err(); err != nil {
		c.fail(err)
		return true
	}
	return false
}

// deleteRow deletes one upload's blob, then its row.
func (c *cleanup) deleteRow(u repository.Upload) {
	if err := c.blobs.Delete(c.ctx, u.BlobPath); err != nil {
		c.rowsFailed++
		c.fail(err)
		return
	}
	if err := c.store.DeleteUpload(c.ctx, u.ID); err != nil {
		c.rowsFailed++
		c.fail(err)
		return
	}
	c.rowsDeleted++
}

// sweep deletes old blobs of the upload shape that have no row, at most CleanupBatch of them. It asks the
// database about the old blobs in batches and reads on until it has its batch or runs out of blobs, so blobs
// that have rows (every claim's file) never use up the batch.
func (c *cleanup) sweep() {
	stored, err := c.blobs.List(c.ctx, evidencePrefix)
	if err != nil {
		c.fail(err)
		return
	}
	c.listed = len(stored)
	var old []string
	for _, b := range stored {
		if b.Modified.Before(c.cutoff) && evidence.ValidPath(b.Path) {
			old = append(old, b.Path)
		}
	}
	for len(old) > 0 && c.blobsDeleted+c.blobsFailed < CleanupBatch && !c.cancelled() {
		n := min(len(old), CleanupBatch)
		batch := old[:n]
		old = old[n:]
		known, err := c.store.KnownBlobPaths(c.ctx, batch)
		if err != nil {
			c.fail(err)
			return
		}
		for _, p := range batch {
			if known[p] {
				continue
			}
			if c.blobsDeleted+c.blobsFailed >= CleanupBatch || c.cancelled() {
				return
			}
			if err := c.blobs.Delete(c.ctx, p); err != nil {
				c.blobsFailed++
				c.fail(err)
				continue
			}
			c.blobsDeleted++
		}
	}
}

// err is nil when everything went through; otherwise the counts of what did not and the first cause. The
// cause stays wrapped, so the runner's log reduces a database error to its number.
func (c *cleanup) err() error {
	if c.first == nil {
		return nil
	}
	return fmt.Errorf("evidence cleanup: %d rows and %d blobs failed: %w", c.rowsFailed, c.blobsFailed, c.first)
}
