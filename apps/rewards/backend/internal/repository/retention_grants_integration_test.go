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
	"sync"
	"testing"
	"time"
)

// The evidence retention runs with the grants the README lists for it, and no more: SELECT, INSERT and DELETE on
// rw_evidence_files, SELECT and INSERT on rw_claim_evidence_deletions and on rw_email_outbox_cc, the outbox's DML, and
// SELECT on the claim tables it reads. MySQL checks UPDATE for an INSERT ... ON DUPLICATE KEY UPDATE even when no key
// is duplicated, so a deletion record written that way would fail with 1142 on such a user and the job would delete
// nothing.
func TestRetentionNeedsOnlyTheReadmeGrants(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	c := claimWithFiles(t, s, "you@example.com", "onboarding-buddy", 1, 2)
	mustApprove(t, s, c, kamal)
	decidedAgo(t, db, c, 31*day)

	r := storeAsUser(t, db,
		"SELECT, INSERT, DELETE ON rw_evidence_files",
		"SELECT ON rw_claims",
		"SELECT ON rw_claim_events",
		"SELECT, INSERT ON rw_claim_evidence_deletions",
		"SELECT, INSERT, UPDATE, DELETE ON rw_email_outbox",
		"SELECT, INSERT ON rw_email_outbox_cc",
	)
	r.EnableEmail()
	r.SetClock(func() time.Time { return retentionNow })

	due, err := r.ClaimsPastRetention(ctx, retentionNow.Add(-30*day), 50)
	if err != nil || len(due) != 1 || due[0].ID != c.ID {
		t.Fatalf("claims past the retention: %+v, %v; want %s alone", due, err, c.ClaimNo)
	}
	paths, err := r.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com")
	if denied(err) {
		t.Fatalf("the retention needs a privilege the README does not list: %v", err)
	}
	if err != nil || len(paths) != 2 {
		t.Fatalf("delete: %v, %v; want the claim's 2 blobs", paths, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_evidence_deletions WHERE claim_id = ?`, c.ID); n != 1 {
		t.Fatalf("deletion rows = %d, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 1 {
		t.Fatalf("email copies = %d, want 1", n)
	}
	if paths, err := r.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com"); err != nil || len(paths) != 0 {
		t.Fatalf("a second call: %v, %v; want nothing to delete", paths, err)
	}
}

// Two runs that reach the same claim at the same moment (two replicas, if the job's lock ever let them) delete its
// files and queue its email once: both wait for the claim's file rows, the first to get them clears the claim, and the
// second then finds no file and does nothing.
func TestDeleteRetainedEvidenceTwiceAtOnce(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	c := claimWithFiles(t, s, "you@example.com", "onboarding-buddy", 1, 2)
	mustApprove(t, s, c, kamal)
	decidedAgo(t, db, c, 31*day)
	before := outboxCount(t, db)

	// A holder takes the claim's file rows first, so that both runs are inside their transaction, waiting for the
	// same rows, before either can go on.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT id FROM rw_evidence_files WHERE claim_id = ? FOR UPDATE`, c.ID); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	got := make([][]string, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = s.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com")
		}()
	}
	deadline := time.Now().Add(20 * time.Second)
	for scalar[int](t, db, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
		WHERE DB = DATABASE() AND INFO LIKE '-- name: LockClaimEvidence %'`) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the two runs never both waited for the claim's file rows")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // both are in the statement; make sure they wait there, not just start it
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if n0, n1 := len(got[0]), len(got[1]); n0+n1 != 2 || (n0 != 0 && n1 != 0) {
		t.Fatalf("blobs per run = %d and %d, want one run with the claim's 2 and the other with none", n0, n1)
	}
	if n := outboxCount(t, db); n != before+1 {
		t.Fatalf("outbox rows = %d, want %d: one email for the claim", n, before+1)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_evidence_deletions WHERE claim_id = ?`, c.ID); n != 1 {
		t.Fatalf("deletion rows = %d, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 1 {
		t.Fatalf("email copies = %d, want 1", n)
	}
}
