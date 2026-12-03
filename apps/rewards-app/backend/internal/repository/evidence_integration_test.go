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
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/testdb"
)

func upload(n int, owner string) repository.Upload {
	id := fmt.Sprintf("0192f3c4-7d1e-7a40-9b2c-%012d", n)
	return repository.Upload{
		ID: id, OwnerEmail: owner, BlobPath: "claims/2027/03/" + id + ".pdf",
		FileName: fmt.Sprintf("receipt %d.pdf", n), ContentType: "application/pdf", SizeBytes: int64(1000 + n),
	}
}

// An upload is written unattached, counted for its owner only until a claim takes it, and deleted only by
// its owner while it is still unattached. Anything else is "not found", so nothing tells another user
// whether an id exists.
func TestEvidenceUploads(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)
	if err := s.SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}

	// Round trip, with a created_at the caller chose, microseconds and all, and a multi-byte name.
	made := time.Date(2027, 3, 10, 9, 8, 7, 123456000, time.UTC)
	first := upload(1, "you@wso2.com")
	first.FileName = "රිසිට්පත 🎉.pdf"
	first.CreatedAt = made
	if err := s.CreateUpload(ctx, first); err != nil {
		t.Fatal(err)
	}
	got, err := s.DeleteUnattached(ctx, first.ID, "you@wso2.com")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(made) {
		t.Fatalf("created_at = %v, want %v", got.CreatedAt, made)
	}
	got.CreatedAt = first.CreatedAt
	if !reflect.DeepEqual(*got, first) { // ClaimID is nil on both
		t.Fatalf("read back %+v, want %+v", *got, first)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files`); n != 0 {
		t.Fatalf("%d rows after a delete", n)
	}

	// Without a created_at the row gets the store's clock.
	before := time.Now().UTC().Add(-time.Minute)
	plain := upload(2, "you@wso2.com")
	if err := s.CreateUpload(ctx, plain); err != nil {
		t.Fatal(err)
	}
	stamped := scalar[time.Time](t, db, `SELECT created_at FROM rw_evidence_files WHERE id = ?`, plain.ID)
	if stamped.Before(before) || stamped.After(time.Now().UTC().Add(time.Minute)) {
		t.Fatalf("created_at = %v", stamped)
	}
	if scalar[bool](t, db, `SELECT attached_at IS NOT NULL OR claim_id IS NOT NULL FROM rw_evidence_files WHERE id = ?`, plain.ID) {
		t.Fatal("a new upload is attached")
	}

	// The same id or blob path twice is refused; so is a file of no bytes.
	if err := s.CreateUpload(ctx, plain); err == nil {
		t.Error("the same upload twice was accepted")
	}
	clash := upload(3, "you@wso2.com")
	clash.BlobPath = plain.BlobPath
	if err := s.CreateUpload(ctx, clash); err == nil {
		t.Error("two uploads on one blob path were accepted")
	}
	empty := upload(4, "you@wso2.com")
	empty.SizeBytes = 0
	if err := s.CreateUpload(ctx, empty); err == nil {
		t.Error("an empty file was accepted")
	}

	// Counting: the owner's own unattached rows only. Emails compare byte for byte.
	for n := 10; n < 13; n++ {
		if err := s.CreateUpload(ctx, upload(n, "you@wso2.com")); err != nil {
			t.Fatal(err)
		}
	}
	for n := 20; n < 22; n++ {
		if err := s.CreateUpload(ctx, upload(n, "other@wso2.com")); err != nil {
			t.Fatal(err)
		}
	}
	count := func(email string) int {
		t.Helper()
		n, err := s.CountUnattached(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count("you@wso2.com"); n != 4 { // plain + 10, 11, 12
		t.Fatalf("you = %d, want 4", n)
	}
	if n, o := count("other@wso2.com"), count("nobody@wso2.com"); n != 2 || o != 0 {
		t.Fatalf("other = %d, nobody = %d", n, o)
	}
	if n := count("You@wso2.com"); n != 0 {
		t.Fatalf("a differently cased email counted %d", n)
	}

	// An upload taken by a claim stops counting and cannot be deleted.
	if err := insertClaim(db, "claim-1", "you@wso2.com", "req-1", "n"); err != nil {
		t.Fatal(err)
	}
	attached := upload(10, "you@wso2.com")
	if _, err := db.Exec(`UPDATE rw_evidence_files SET claim_id = 'claim-1', attached_at = UTC_TIMESTAMP(6) WHERE id = ?`, attached.ID); err != nil {
		t.Fatal(err)
	}
	if n := count("you@wso2.com"); n != 3 {
		t.Fatalf("you after an attach = %d, want 3", n)
	}
	if _, err := s.DeleteUnattached(ctx, attached.ID, "you@wso2.com"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("delete of an attached upload = %v, want ErrNotFound", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ?`, attached.ID); n != 1 {
		t.Fatal("an attached upload was deleted")
	}

	// Someone else's: the same answer, and the row stays.
	theirs := upload(20, "other@wso2.com")
	for _, email := range []string{"you@wso2.com", "OTHER@wso2.com", ""} {
		if _, err := s.DeleteUnattached(ctx, theirs.ID, email); !errors.Is(err, repository.ErrNotFound) {
			t.Errorf("delete as %q = %v, want ErrNotFound", email, err)
		}
	}
	if _, err := s.DeleteUnattached(ctx, "0192f3c4-7d1e-7a40-9b2c-999999999999", "you@wso2.com"); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("delete of an unknown id = %v, want ErrNotFound", err)
	}
	if n := count("other@wso2.com"); n != 2 {
		t.Fatalf("other = %d after refused deletes, want 2", n)
	}

	// The owner's own delete returns what it removed (the blob path is what the caller needs next).
	del, err := s.DeleteUnattached(ctx, theirs.ID, "other@wso2.com")
	if err != nil || del.BlobPath != theirs.BlobPath || del.OwnerEmail != "other@wso2.com" || del.SizeBytes != theirs.SizeBytes {
		t.Fatalf("delete = %+v, %v", del, err)
	}
	if n := count("other@wso2.com"); n != 1 {
		t.Fatalf("other = %d after a delete, want 1", n)
	}
	if _, err := s.DeleteUnattached(ctx, theirs.ID, "other@wso2.com"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}

	// A row put back after a failed blob delete has the same id, path and created_at as before.
	if err := s.CreateUpload(ctx, *del); err != nil {
		t.Fatalf("put back: %v", err)
	}
	if n := count("other@wso2.com"); n != 2 {
		t.Fatalf("other = %d after a put back, want 2", n)
	}
}

// A delete and an attach race for the same upload: whichever wins, the other sees "not found" and the row is
// never both deleted and attached.
func TestEvidenceDeleteRacesAttach(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)
	if err := s.SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	if err := insertClaim(db, "claim-1", "you@wso2.com", "req-1", "n"); err != nil {
		t.Fatal(err)
	}
	var deleted, attached atomic.Int32
	for round := range 20 {
		u := upload(round, "you@wso2.com")
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := s.DeleteUnattached(ctx, u.ID, "you@wso2.com"); err == nil {
				deleted.Add(1)
			} else if !errors.Is(err, repository.ErrNotFound) {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			res, err := db.ExecContext(ctx, `UPDATE rw_evidence_files SET claim_id = 'claim-1', attached_at = UTC_TIMESTAMP(6)
				WHERE id = ? AND owner_email = 'you@wso2.com' AND claim_id IS NULL`, u.ID)
			if err != nil {
				t.Error(err)
				return
			}
			if n, _ := res.RowsAffected(); n == 1 {
				attached.Add(1)
			}
		}()
		wg.Wait()
		rows := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ?`, u.ID)
		if rows != 1 && rows != 0 {
			t.Fatalf("round %d: %d rows", round, rows)
		}
		// Exactly one side won: deleted (no row) or attached (a row with its claim).
		if (rows == 0) == (scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ? AND claim_id IS NOT NULL`, u.ID) == 1) {
			t.Fatalf("round %d: delete and attach both won or both lost (rows %d)", round, rows)
		}
	}
	if deleted.Load()+attached.Load() != 20 {
		t.Fatalf("deleted %d + attached %d, want 20 winners", deleted.Load(), attached.Load())
	}
}
