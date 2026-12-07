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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

const testTTL = 24 * time.Hour

// testInstall is this database's install id; otherInstall is another database's, in the same container.
const (
	testInstall  = "6ccd780c-baba-1026-9564-5b8c656024db"
	otherInstall = "7ddd780c-baba-1026-9564-5b8c656024db"
)

var cleanupNow = time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)

// cutoffAge is how old an upload must be before the job touches it: the TTL plus the margin.
const cutoffAge = testTTL + CleanupMargin

// fakeStore is the upload rows. ops records every call in order, shared with fakeBlobs, so a test can check
// that a row goes before its blob and the sweep comes after the rows.
type fakeStore struct {
	ops         *[]string
	orphans     []repository.Upload
	orphanErr   error
	deleteErr   map[string]error // by upload id
	knownRows   map[string]bool  // blob paths that have a row
	knownErr    error
	asked       []time.Time
	limits      []int
	knownCalls  []int // how many paths each KnownBlobPaths call carried
	deletedRows []string
}

func (f *fakeStore) OrphanUploads(_ context.Context, cutoff time.Time, limit int) ([]repository.Upload, error) {
	*f.ops = append(*f.ops, "orphans")
	f.asked, f.limits = append(f.asked, cutoff), append(f.limits, limit)
	if f.orphanErr != nil {
		return nil, f.orphanErr
	}
	out := f.orphans
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeStore) DeleteUpload(_ context.Context, id string) error {
	*f.ops = append(*f.ops, "row "+id)
	if err := f.deleteErr[id]; err != nil {
		return err
	}
	f.deletedRows = append(f.deletedRows, id)
	return nil
}

func (f *fakeStore) KnownBlobPaths(_ context.Context, paths []string) (map[string]bool, error) {
	f.knownCalls = append(f.knownCalls, len(paths))
	if f.knownErr != nil {
		return nil, f.knownErr
	}
	out := map[string]bool{}
	for _, p := range paths {
		if f.knownRows[p] {
			out[p] = true
		}
	}
	return out, nil
}

// fakeBlobs is the container: listed is what List returns. Delete of a path it does not hold succeeds, as the
// real client's does (a blob already gone counts as deleted).
type fakeBlobs struct {
	ops       *[]string
	listed    []evidence.StoredBlob
	listErr   error
	deleteErr map[string]error // by blob path
	prefixes  []string
	deleted   []string
}

func (f *fakeBlobs) Delete(_ context.Context, path string) error {
	*f.ops = append(*f.ops, "blob "+path)
	if err := f.deleteErr[path]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, path)
	return nil
}

func (f *fakeBlobs) List(_ context.Context, prefix string) ([]evidence.StoredBlob, error) {
	*f.ops = append(*f.ops, "list")
	f.prefixes = append(f.prefixes, prefix)
	return f.listed, f.listErr
}

func newCleanup() (*fakeStore, *fakeBlobs, func(context.Context) error) {
	ops := &[]string{}
	s, b := &fakeStore{ops: ops, deleteErr: map[string]error{}, knownRows: map[string]bool{}}, &fakeBlobs{ops: ops, deleteErr: map[string]error{}}
	return s, b, EvidenceCleanup(s, b, testInstall, testTTL, func() time.Time { return cleanupNow })
}

func uploadAt(n int) repository.Upload {
	id := fmt.Sprintf("0192f3c4-7d1e-7a40-9b2c-%012d", n)
	return repository.Upload{ID: id, OwnerEmail: "you@wso2.com", BlobPath: "claims/" + testInstall + "/2027/03/" + id + ".pdf", FileName: "receipt.pdf"}
}

func blobAt(n int, age time.Duration) evidence.StoredBlob {
	return evidence.StoredBlob{Path: uploadAt(n).BlobPath, Modified: cleanupNow.Add(-age)}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestEvidenceCleanup(t *testing.T) {
	t.Run("the cutoff is the TTL plus the margin, a batch is 500", func(t *testing.T) {
		captureLogs(t) // the job logs its counts; this case is about its cutoff
		store, _, run := newCleanup()
		if err := run(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := cleanupNow.Add(-(testTTL + time.Hour))
		if len(store.asked) != 1 || !store.asked[0].Equal(want) || store.limits[0] != 500 {
			t.Fatalf("asked for before %v limit %v, want %v and 500", store.asked, store.limits, want)
		}
	})

	t.Run("the row goes before its blob", func(t *testing.T) {
		captureLogs(t) // the job logs its counts; this case is about the order of its calls
		store, blobs, run := newCleanup()
		a, b := uploadAt(1), uploadAt(2)
		store.orphans = []repository.Upload{a, b}
		if err := run(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := []string{"orphans", "row " + a.ID, "blob " + a.BlobPath, "row " + b.ID, "blob " + b.BlobPath, "list"}
		if got := *store.ops; !slices.Equal(got, want) {
			t.Fatalf("calls = %v\nwant    %v", got, want)
		}
		if len(store.deletedRows) != 2 || len(blobs.deleted) != 2 {
			t.Fatalf("rows %v, blobs %v", store.deletedRows, blobs.deleted)
		}
	})

	t.Run("a blob already gone counts as deleted", func(t *testing.T) {
		store, blobs, run := newCleanup()
		gone := uploadAt(1)
		store.orphans = []repository.Upload{gone} // blobs holds nothing; its Delete succeeds, as the client's does
		logs := captureLogs(t)
		if err := run(context.Background()); err != nil {
			t.Fatalf("a missing blob failed the run: %v", err)
		}
		if !slices.Equal(store.deletedRows, []string{gone.ID}) || !slices.Equal(blobs.deleted, []string{gone.BlobPath}) {
			t.Fatalf("rows %v, blobs %v: the row of a missing blob must go", store.deletedRows, blobs.deleted)
		}
		if !strings.Contains(logs.String(), "rowsDeleted=1") || !strings.Contains(logs.String(), "rowsFailed=0") ||
			!strings.Contains(logs.String(), "rowsAttached=0") {
			t.Errorf("log = %s", logs)
		}
	})

	// The row is gone by then, so the blob is one with no row: the sweep deletes it, in this run or the next.
	t.Run("a blob error leaves the blob to the sweep", func(t *testing.T) {
		store, blobs, run := newCleanup()
		a, b, c := uploadAt(1), uploadAt(2), uploadAt(3)
		store.orphans = []repository.Upload{a, b, c}
		blobs.deleteErr[b.BlobPath] = errors.New("evidence: delete failed: 503 ServerBusy")
		logs := captureLogs(t)
		err := run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "503 ServerBusy") {
			t.Fatalf("run = %v, want the failure reported so the job shows failed", err)
		}
		if !slices.Equal(store.deletedRows, []string{a.ID, b.ID, c.ID}) || !slices.Equal(blobs.deleted, []string{a.BlobPath, c.BlobPath}) {
			t.Fatalf("rows deleted %v, blobs deleted %v: every row goes, b's blob stays", store.deletedRows, blobs.deleted)
		}
		if !strings.Contains(logs.String(), "rowsDeleted=2") || !strings.Contains(logs.String(), "rowsFailed=1") {
			t.Errorf("log = %s", logs)
		}

		// The next run: b has no row now, and the storage answers again.
		store.orphans, blobs.deleteErr = nil, map[string]error{}
		blobs.listed = []evidence.StoredBlob{{Path: b.BlobPath, Modified: cleanupNow.Add(-(cutoffAge + time.Hour))}}
		if err := run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(blobs.deleted, b.BlobPath) {
			t.Fatalf("blobs deleted %v: the sweep must take b's blob", blobs.deleted)
		}
	})

	t.Run("a row error does not stop the rest", func(t *testing.T) {
		store, blobs, run := newCleanup()
		a, b := uploadAt(1), uploadAt(2)
		store.orphans = []repository.Upload{a, b}
		store.deleteErr[a.ID] = errors.New("db down")
		if err := run(context.Background()); err == nil {
			t.Fatal("a failed row delete was not reported")
		}
		if !slices.Equal(store.deletedRows, []string{b.ID}) || !slices.Equal(blobs.deleted, []string{b.BlobPath}) {
			t.Fatalf("rows deleted %v, blobs deleted %v: a's blob stays with its row", store.deletedRows, blobs.deleted)
		}
	})

	// The cutoff keeps this from happening while every replica has the same EVIDENCE_ORPHAN_TTL and the clocks
	// agree to within the margin. If it does happen (a TTL raised on some replicas only), the row goes first, so
	// the claim keeps its file. The run goes on, but ends failed, so the mismatch is seen.
	t.Run("a claim that took the upload meanwhile keeps its file, and the run ends failed", func(t *testing.T) {
		store, blobs, run := newCleanup()
		a, b, c := uploadAt(1), uploadAt(2), uploadAt(3)
		store.orphans = []repository.Upload{a, b, c}
		store.deleteErr[b.ID] = repository.ErrUploadAttached
		stray := blobAt(9, cutoffAge+time.Hour)
		blobs.listed = []evidence.StoredBlob{stray}
		logs := captureLogs(t)
		err := run(context.Background())
		if !errors.Is(err, repository.ErrUploadAttached) {
			t.Fatalf("run = %v, want the attached upload reported so the job shows failed", err)
		}
		if !slices.Equal(store.deletedRows, []string{a.ID, c.ID}) {
			t.Fatalf("rows deleted %v, want a's and c's", store.deletedRows)
		}
		if !slices.Equal(blobs.deleted, []string{a.BlobPath, c.BlobPath, stray.Path}) {
			t.Fatalf("blobs deleted %v: b's file must stay with its claim, the rest and the sweep go on", blobs.deleted)
		}
		out := logs.String()
		for _, want := range []string{"level=WARN", "uploadID=" + b.ID, "rowsAttached=1", "rowsDeleted=2", "rowsFailed=0"} {
			if !strings.Contains(out, want) {
				t.Errorf("log lacks %q: %s", want, out)
			}
		}
		if strings.Contains(out, "claims/") {
			t.Errorf("the log carries a blob path: %s", out)
		}
	})

	t.Run("at most 500 rows a run", func(t *testing.T) {
		store, blobs, run := newCleanup()
		for i := range 700 {
			store.orphans = append(store.orphans, uploadAt(i+1))
		}
		if err := run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store.deletedRows) != 500 || len(blobs.deleted) != 500 {
			t.Fatalf("deleted %d rows and %d blobs, want 500", len(store.deletedRows), len(blobs.deleted))
		}
	})

	t.Run("a database error on the listing stops the run before any sweep", func(t *testing.T) {
		store, blobs, run := newCleanup()
		store.orphanErr = errors.New("db down")
		if err := run(context.Background()); err == nil {
			t.Fatal("no error")
		}
		if len(blobs.prefixes) != 0 || len(blobs.deleted) != 0 {
			t.Fatalf("storage was touched: lists %v deletes %v", blobs.prefixes, blobs.deleted)
		}
	})
}

// After the rows, the job lists its own claims/{installId}/ and deletes the blobs that are older than the same
// cutoff, look like an upload and have no row: what a crash between the upload and its insert leaves behind.
// Another database's blobs in the same container are never touched, even if a listing returned them.
func TestEvidenceCleanupSweepsBlobsWithoutRows(t *testing.T) {
	store, blobs, run := newCleanup()
	old := cleanupNow.Add(-90 * 24 * time.Hour)
	stray := blobAt(1, cutoffAge+time.Minute)                                                        // old, no row: goes
	withRow := blobAt(2, 90*24*time.Hour)                                                            // old, has a row (a claim's file): stays
	young := blobAt(3, cutoffAge-time.Minute)                                                        // inside the margin: stays
	justUploaded := blobAt(4, time.Minute)                                                           // stays
	foreign := evidence.StoredBlob{Path: evidence.Prefix(testInstall) + "readme.txt", Modified: old} // not an upload's name: never touched
	otherDB := evidence.StoredBlob{Path: "claims/" + otherInstall + "/2027/03/" + uploadAt(5).ID + ".pdf", Modified: old}
	beforeInstallIDs := evidence.StoredBlob{Path: "claims/2027/03/" + uploadAt(6).ID + ".pdf", Modified: old}
	store.knownRows[withRow.Path] = true
	blobs.listed = []evidence.StoredBlob{stray, withRow, young, justUploaded, foreign, otherDB, beforeInstallIDs}
	logs := captureLogs(t)

	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"claims/" + testInstall + "/"}; !slices.Equal(blobs.prefixes, want) {
		t.Fatalf("listed %v, want %v only", blobs.prefixes, want)
	}
	if !slices.Equal(blobs.deleted, []string{stray.Path}) {
		t.Fatalf("deleted %v, want only %s", blobs.deleted, stray.Path)
	}
	out := logs.String()
	if !strings.Contains(out, "blobsListed=7") || !strings.Contains(out, "blobsDeleted=1") || !strings.Contains(out, "blobsFailed=0") {
		t.Errorf("log = %s", out)
	}
	if len(store.deletedRows) != 0 {
		t.Fatalf("the sweep deleted rows: %v", store.deletedRows)
	}
}

func TestEvidenceCleanupSweepsAfterTheRows(t *testing.T) {
	store, blobs, run := newCleanup()
	a := uploadAt(1)
	store.orphans = []repository.Upload{a}
	blobs.listed = []evidence.StoredBlob{blobAt(2, cutoffAge+time.Hour)}
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"orphans", "row " + a.ID, "blob " + a.BlobPath, "list", "blob " + blobs.listed[0].Path}
	if got := *store.ops; !slices.Equal(got, want) {
		t.Fatalf("calls = %v\nwant    %v", got, want)
	}
}

// At most 500 blobs a run, however many are stray, and the rows are asked about in batches, not one by one.
func TestEvidenceCleanupSweepIsBounded(t *testing.T) {
	store, blobs, run := newCleanup()
	for i := range 1300 {
		blobs.listed = append(blobs.listed, blobAt(i+1, cutoffAge+time.Hour))
	}
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(blobs.deleted) != 500 {
		t.Fatalf("deleted %d blobs, want 500", len(blobs.deleted))
	}
	if len(store.knownCalls) == 0 || len(store.knownCalls) > 3 {
		t.Fatalf("asked the database %d times, want a few batches", len(store.knownCalls))
	}
	for _, n := range store.knownCalls {
		if n > 500 {
			t.Fatalf("a batch of %d paths", n)
		}
	}
}

// Old blobs that have a row are never counted against the 500: the sweep reads on until it has found its
// batch or run out of blobs.
func TestEvidenceCleanupSweepSkipsKnownBlobsWithoutSpendingTheBatch(t *testing.T) {
	store, blobs, run := newCleanup()
	for i := range 600 {
		b := blobAt(i+1, cutoffAge+time.Hour)
		blobs.listed = append(blobs.listed, b)
		store.knownRows[b.Path] = true
	}
	stray := blobAt(9000, cutoffAge+time.Hour)
	blobs.listed = append(blobs.listed, stray)
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(blobs.deleted, []string{stray.Path}) {
		t.Fatalf("deleted %v, want the one stray blob after 600 known ones", blobs.deleted)
	}
}

func TestEvidenceCleanupSweepFailures(t *testing.T) {
	t.Run("a failed delete is counted and reported, the rest go on", func(t *testing.T) {
		_, blobs, run := newCleanup()
		a, b := blobAt(1, cutoffAge+time.Hour), blobAt(2, cutoffAge+time.Hour)
		blobs.listed = []evidence.StoredBlob{a, b}
		blobs.deleteErr[a.Path] = errors.New("evidence: delete failed: 503 ServerBusy")
		logs := captureLogs(t)
		if err := run(context.Background()); err == nil {
			t.Fatal("a failed blob delete was not reported")
		}
		if !slices.Equal(blobs.deleted, []string{b.Path}) || !strings.Contains(logs.String(), "blobsFailed=1") {
			t.Fatalf("deleted %v, log %s", blobs.deleted, logs)
		}
	})
	t.Run("a failed listing is reported after the rows were done", func(t *testing.T) {
		store, blobs, run := newCleanup()
		a := uploadAt(1)
		store.orphans = []repository.Upload{a}
		blobs.listErr = errors.New("evidence: list failed: 503 ServerBusy")
		if err := run(context.Background()); err == nil || !strings.Contains(err.Error(), "list failed") {
			t.Fatalf("run = %v", err)
		}
		if !slices.Equal(store.deletedRows, []string{a.ID}) {
			t.Fatalf("the rows were not cleaned before the listing failed: %v", store.deletedRows)
		}
	})
	t.Run("a database error on the row check deletes nothing", func(t *testing.T) {
		store, blobs, run := newCleanup()
		blobs.listed = []evidence.StoredBlob{blobAt(1, cutoffAge+time.Hour)}
		store.knownErr = errors.New("db down")
		if err := run(context.Background()); err == nil {
			t.Fatal("no error")
		}
		if len(blobs.deleted) != 0 {
			t.Fatalf("deleted %v without knowing which blobs have a row", blobs.deleted)
		}
	})
}

// The log carries counts only: no path, upload id, file name or email, and a failure's text is its cause.
func TestEvidenceCleanupLogsCountsOnly(t *testing.T) {
	store, blobs, run := newCleanup()
	a := uploadAt(1)
	store.orphans = []repository.Upload{a}
	blobs.listed = []evidence.StoredBlob{blobAt(2, cutoffAge+time.Hour)}
	logs := captureLogs(t)
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "evidence_cleanup") {
		t.Fatalf("no evidence_cleanup line: %s", out)
	}
	for _, leak := range []string{"claims/", a.ID, "receipt.pdf", "you@wso2.com", "0192f3c4"} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %s", leak, out)
		}
	}
}

// A run that was cancelled (shutdown past its deadline) stops at the next item and reports why.
func TestEvidenceCleanupStopsWhenCancelled(t *testing.T) {
	store, blobs, run := newCleanup()
	for i := range 5 {
		store.orphans = append(store.orphans, uploadAt(i+1))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run = %v, want the cancellation", err)
	}
	if len(blobs.deleted) != 0 {
		t.Fatalf("deleted %v after the cancel", blobs.deleted)
	}
}
