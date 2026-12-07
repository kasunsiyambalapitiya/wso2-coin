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

package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// ageUpload moves an upload's created_at back, as time would.
func ageUpload(t *testing.T, db *sql.DB, id string, age time.Duration) {
	t.Helper()
	if _, err := db.Exec(`UPDATE rw_evidence_files SET created_at = ? WHERE id = ?`, time.Now().UTC().Add(-age), id); err != nil {
		t.Fatal(err)
	}
}

func uploadIDs(ups []repository.Upload) []string {
	out := make([]string, 0, len(ups))
	for _, u := range ups {
		out = append(out, u.ID)
	}
	return out
}

// The cleanup job reads unattached uploads older than a cutoff, oldest first and at most limit of them, and
// deletes a row only while no claim has taken it. Attached and young uploads stay.
func TestEvidenceCleanupRows(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	const owner = "you@wso2.com"
	oldest, older, young, taken := upload(1, owner), upload(2, owner), upload(3, owner), upload(4, "other@wso2.com")
	for _, u := range []repository.Upload{oldest, older, young, taken} {
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	// A claim takes its upload while it is young, then time passes: an attached file is never an orphan.
	claim, err := send(s, newClaim(t, s, "other@wso2.com", "external-certification", "2027-03-02"), taken.ID)
	if err != nil {
		t.Fatal(err)
	}
	ageUpload(t, db, oldest.ID, 72*time.Hour)
	ageUpload(t, db, older.ID, 30*time.Hour)
	ageUpload(t, db, young.ID, time.Hour)
	ageUpload(t, db, taken.ID, 96*time.Hour)
	cutoff := time.Now().UTC().Add(-25 * time.Hour)

	got, err := s.OrphanUploads(ctx, cutoff, 500)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{oldest.ID, older.ID}; !slices.Equal(uploadIDs(got), want) {
		t.Fatalf("orphans = %v, want %v: old unattached only, oldest first", uploadIDs(got), want)
	}
	if got[0].BlobPath != oldest.BlobPath || got[0].OwnerEmail != owner || got[0].ClaimID != nil {
		t.Fatalf("orphan row = %+v", got[0])
	}
	if one, err := s.OrphanUploads(ctx, cutoff, 1); err != nil || !slices.Equal(uploadIDs(one), []string{oldest.ID}) {
		t.Fatalf("limit 1 = %v, %v", uploadIDs(one), err)
	}

	// Deleting: the old unattached row goes, and an id that is already gone is fine. A row a claim took is left
	// alone and reported as attached, so the job can say its blob was deleted under a claim.
	for _, id := range []string{oldest.ID, "0192f3c4-7d1e-7a40-9b2c-999999999999"} {
		if err := s.DeleteUpload(ctx, id); err != nil {
			t.Fatalf("DeleteUpload(%s) = %v", id, err)
		}
	}
	if err := s.DeleteUpload(ctx, taken.ID); !errors.Is(err, repository.ErrUploadAttached) {
		t.Fatalf("DeleteUpload of an attached upload = %v, want ErrUploadAttached", err)
	}
	rows := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files`)
	if rows != 3 {
		t.Fatalf("%d rows after the delete, want 3", rows)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ?`, oldest.ID); n != 0 {
		t.Fatal("the old unattached row is still there")
	}
	if owner := scalar[string](t, db, `SELECT claim_id FROM rw_evidence_files WHERE id = ?`, taken.ID); owner != claim.ID {
		t.Fatalf("the attached upload belongs to %q after the cleanup, want its claim", owner)
	}
}

// A row that a claim took after the cleanup chose it is not deleted: the delete itself checks claim_id. It is
// reported, not ignored: the caller then keeps the blob, and replicas disagree on the TTL.
func TestEvidenceCleanupDeleteChecksTheClaim(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	u := upload(1, "you@wso2.com")
	if err := s.CreateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"), u.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUpload(ctx, u.ID); !errors.Is(err, repository.ErrUploadAttached) {
		t.Fatalf("DeleteUpload = %v, want ErrUploadAttached", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ?`, u.ID); n != 1 {
		t.Fatalf("an attached upload was deleted by the cleanup")
	}
}

// KnownBlobPaths says which of the given blob paths have a row, attached or not, for the sweep of blobs that
// have none.
func TestKnownBlobPaths(t *testing.T) {
	_, s := openClaims(t)
	ctx := context.Background()
	a, b := upload(1, "you@wso2.com"), upload(2, "you@wso2.com")
	for _, u := range []repository.Upload{a, b} {
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "external-certification", "2027-03-02"), b.ID); err != nil {
		t.Fatal(err)
	}
	stray := "claims/2027/03/0192f3c4-7d1e-7a40-9b2c-999999999999.pdf"
	got, err := s.KnownBlobPaths(ctx, []string{a.BlobPath, b.BlobPath, stray})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[a.BlobPath] || !got[b.BlobPath] || got[stray] {
		t.Fatalf("known = %v, want the two rows' paths and not the stray", got)
	}
	if none, err := s.KnownBlobPaths(ctx, nil); err != nil || len(none) != 0 {
		t.Fatalf("no paths = %v, %v", none, err)
	}
}

// A job that never ran has a zero state; a saved run reads back, and a second save replaces it.
func TestJobState(t *testing.T) {
	s := repository.New(testdb.Open(t))
	ctx := context.Background()
	st, err := s.GetJobState(ctx, "evidence_cleanup")
	if err != nil || st.LastRunAt != nil || st.Status != "" || st.Cursor != "" {
		t.Fatalf("a job that never ran = %+v, %v", st, err)
	}
	ran := time.Date(2027, 3, 10, 9, 8, 7, 123456000, time.UTC)
	if err := s.SaveJobState(ctx, "evidence_cleanup", repository.JobState{Cursor: "c1", LastRunAt: &ran, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	st, err = s.GetJobState(ctx, "evidence_cleanup")
	if err != nil || st.Cursor != "c1" || st.Status != "ok" || st.LastRunAt == nil || !st.LastRunAt.Equal(ran) {
		t.Fatalf("saved state = %+v, %v", st, err)
	}
	if err := s.SaveJobState(ctx, "evidence_cleanup", repository.JobState{LastRunAt: &ran, Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	if st, _ = s.GetJobState(ctx, "evidence_cleanup"); st.Status != "failed" || st.Cursor != "" {
		t.Fatalf("second save = %+v", st)
	}
}

// One replica at a time: while one holds a job's lock another is told no, without waiting, and a different
// job's lock is free. The lock is gone when the run ends.
func TestWithJobLock(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	s.UseLockPool(testdb.SecondPool(t, db))
	other := repository.New(db)
	other.UseLockPool(testdb.SecondPool(t, db)) // another replica: its own connections
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	holding, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ran, err := s.WithJobLock(ctx, "evidence_cleanup", func(context.Context) error {
			close(holding)
			<-release
			return nil
		})
		if !ran || err != nil {
			t.Errorf("first holder: ran = %v, err = %v", ran, err)
		}
	}()
	<-holding
	ran, err := other.WithJobLock(ctx, "evidence_cleanup", func(context.Context) error {
		t.Error("ran while another replica held the lock")
		return nil
	})
	if ran || err != nil {
		t.Fatalf("while held: ran = %v, err = %v; want a quiet skip", ran, err)
	}
	ranOther, err := other.WithJobLock(ctx, "another-job", func(context.Context) error { return nil })
	if !ranOther || err != nil {
		t.Fatalf("a different job: ran = %v, err = %v", ranOther, err)
	}
	close(release)
	wg.Wait()
	again, err := other.WithJobLock(ctx, "evidence_cleanup", func(context.Context) error { return nil })
	if !again || err != nil {
		t.Fatalf("after release: ran = %v, err = %v", again, err)
	}
}

// MySQL user locks belong to the server, so the lock name carries the database: two environments on one server
// run the same job at once, each under its own name, rewards:<16 hex of SHA2(DATABASE())>:job:<name>.
func TestJobLockIsPerDatabase(t *testing.T) {
	dbA, dbB := testdb.Open(t), testdb.Open(t)
	a, b := repository.New(dbA), repository.New(dbB)
	a.UseLockPool(testdb.SecondPool(t, dbA))
	b.UseLockPool(testdb.SecondPool(t, dbB))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ran, err := a.WithJobLock(ctx, "evidence_cleanup", func(ctx context.Context) error {
		var name string
		if err := dbA.QueryRowContext(ctx,
			"SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':job:evidence_cleanup')").Scan(&name); err != nil {
			return err
		}
		var holder, unscoped sql.NullInt64
		if err := dbA.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?), IS_USED_LOCK('rewards:job:evidence_cleanup')", name).
			Scan(&holder, &unscoped); err != nil {
			return err
		}
		if !holder.Valid || unscoped.Valid {
			t.Errorf("lock %q held = %v, unscoped name held = %v; want only the scoped name", name, holder.Valid, unscoped.Valid)
		}
		ranB, err := b.WithJobLock(ctx, "evidence_cleanup", func(context.Context) error { return nil })
		if !ranB || err != nil {
			t.Errorf("the other database's job: ran = %v, err = %v; want it to run", ranB, err)
		}
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("ran = %v, err = %v", ran, err)
	}
}

// A job holds its lock connection while it runs and works on the main pool, so a one-connection main pool must
// not stall it.
func TestJobLockWorksWithAOneConnectionPool(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	db.SetMaxOpenConns(1)
	s.UseLockPool(testdb.SecondPool(t, db))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ran, err := s.WithJobLock(ctx, "evidence_cleanup", func(ctx context.Context) error {
		if _, err := s.GetJobState(ctx, "evidence_cleanup"); err != nil {
			return err
		}
		return s.SaveJobState(ctx, "evidence_cleanup", repository.JobState{Status: "ok"})
	})
	if !ran || err != nil {
		t.Fatalf("ran = %v, err = %v", ran, err)
	}
}
