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
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// The evidence retention: an approved claim's uploaded files are deleted once the retention has passed since its
// approval (REWARDS_EVIDENCE_RETENTION_DAYS), the deletion is recorded on the claim and the claimant is emailed with
// People Operations in CC, all in one transaction. The job deletes the blobs afterwards.

// retentionNow is the store clock of the retention tests.
var retentionNow = time.Date(2027, 6, 1, 9, 30, 0, 0, time.UTC)

// claimWithFiles sends a claim by email on activityID with n uploaded files (numbered from first) and the link of
// send, and returns it as stored.
func claimWithFiles(t *testing.T, s *repository.Store, email, activityID string, first, n int) *repository.Claim {
	t.Helper()
	ctx := context.Background()
	var ids []string
	for i := range n {
		u := upload(first+i, email)
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}
	c, err := send(s, newClaim(t, s, email, activityID, "2027-03-02"), ids...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// decidedAgo moves the decision of claim c back to age before retentionNow.
func decidedAgo(t *testing.T, db *sql.DB, c *repository.Claim, age time.Duration) {
	t.Helper()
	if _, err := db.Exec(`UPDATE rw_claims SET decided_at = ? WHERE id = ?`, retentionNow.Add(-age), c.ID); err != nil {
		t.Fatal(err)
	}
}

func retentionIDs(rs []repository.RetentionClaim) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.ClaimNo)
	}
	return out
}

const day = 24 * time.Hour

// Only an approved claim whose approval is older than the cutoff and that still has an uploaded file is chosen,
// the oldest approval first, at most limit of them: not one approved since, one with links only, a rejected, a
// withdrawn or a waiting claim, however old.
func TestClaimsPastRetention(t *testing.T) {
	db, s := openClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()

	old := claimWithFiles(t, s, "old@example.com", "onboarding-buddy", 1, 2)
	mustApprove(t, s, old, kamal)
	decidedAgo(t, db, old, 40*day)
	oldest := claimWithFiles(t, s, "oldest@example.com", "onboarding-buddy", 3, 1)
	mustApprove(t, s, oldest, kamal)
	decidedAgo(t, db, oldest, 50*day)
	recent := claimWithFiles(t, s, "recent@example.com", "onboarding-buddy", 4, 1)
	mustApprove(t, s, recent, kamal)
	decidedAgo(t, db, recent, 29*day)
	linksOnly := claimWithFiles(t, s, "links@example.com", "onboarding-buddy", 5, 0)
	mustApprove(t, s, linksOnly, kamal)
	decidedAgo(t, db, linksOnly, 60*day)
	rejected := claimWithFiles(t, s, "rejected@example.com", "onboarding-buddy", 6, 1)
	if _, err := reject(s, rejected, kamal); err != nil {
		t.Fatal(err)
	}
	decidedAgo(t, db, rejected, 60*day)
	withdrawn := claimWithFiles(t, s, "withdrawn@example.com", "onboarding-buddy", 7, 1)
	if _, err := s.WithdrawClaim(ctx, "withdrawn@example.com", withdrawn.ClaimNo, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET created_at = ?, updated_at = ? WHERE id = ?`, retentionNow.Add(-90*day), retentionNow.Add(-90*day), withdrawn.ID); err != nil {
		t.Fatal(err)
	}
	waiting := claimWithFiles(t, s, "waiting@example.com", "onboarding-buddy", 8, 1)
	if _, err := db.Exec(`UPDATE rw_claims SET created_at = ? WHERE id = ?`, retentionNow.Add(-90*day), waiting.ID); err != nil {
		t.Fatal(err)
	}

	cutoff := retentionNow.Add(-30 * day)
	got, err := s.ClaimsPastRetention(ctx, cutoff, 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{oldest.ClaimNo, old.ClaimNo}; !slices.Equal(retentionIDs(got), want) {
		t.Fatalf("chosen %v, want %v (the two approvals older than 30 days that have files, the oldest first)", retentionIDs(got), want)
	}
	if got[0].ID != oldest.ID {
		t.Fatalf("chosen id %s, want %s", got[0].ID, oldest.ID)
	}
	if got, err := s.ClaimsPastRetention(ctx, cutoff, 1); err != nil || !slices.Equal(retentionIDs(got), []string{oldest.ClaimNo}) {
		t.Fatalf("with a limit of 1: %v, %v; want only %s", retentionIDs(got), err, oldest.ClaimNo)
	}
	// An approval exactly at the cutoff is not older than it.
	decidedAgo(t, db, old, 30*day)
	if got, err := s.ClaimsPastRetention(ctx, cutoff, 50); err != nil || !slices.Equal(retentionIDs(got), []string{oldest.ClaimNo}) {
		t.Fatalf("with an approval exactly at the cutoff: %v, %v; want only %s", retentionIDs(got), err, oldest.ClaimNo)
	}
}

// One transaction deletes the claim's file rows, records the deletion at the store's clock and queues the
// evidence_deleted email to the claimant, with the copy, keyed by the claim. It returns the blob paths for the job
// to delete. The claim reads with no file, its links, evidenceDeletedAt and an EVIDENCE_DELETED line at the end of its
// history, by nobody, for the claimant and for an approver. Another claim's files stay. A second call finds no file
// and changes nothing: no email, no new time.
func TestDeleteRetainedEvidence(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	c := claimWithFiles(t, s, "you@example.com", "onboarding-buddy", 1, 2)
	mustApprove(t, s, c, kamal)
	decidedAgo(t, db, c, 31*day)
	other := claimWithFiles(t, s, "other@example.com", "onboarding-buddy", 3, 1)
	mustApprove(t, s, other, kamal)
	decidedAgo(t, db, other, 31*day)
	before := outboxCount(t, db)

	deletedAt := retentionNow.Add(time.Hour)
	s.SetClock(func() time.Time { return deletedAt })
	paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 30, " People-Ops@Example.com ")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{upload(1, "").BlobPath, upload(2, "").BlobPath}; !slices.Equal(paths, want) {
		t.Fatalf("blob paths %v, want %v", paths, want)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ?`, c.ID); n != 0 {
		t.Fatalf("%d file rows left on the claim, want none", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ?`, other.ID); n != 1 {
		t.Fatalf("%d file rows left on the other claim, want its 1", n)
	}
	if at := scalar[time.Time](t, db, `SELECT deleted_at FROM rw_claim_evidence_deletions WHERE claim_id = ?`, c.ID); !at.Equal(deletedAt) {
		t.Fatalf("deleted_at = %v, want the store's clock %v", at, deletedAt)
	}

	rows := outboxRows(t, db, "WHERE template = 'evidence_deleted'")
	if len(rows) != 1 || outboxCount(t, db) != before+1 {
		t.Fatalf("outbox rows %+v (%d in all, %d before), want one evidence_deleted email", rows, outboxCount(t, db), before)
	}
	if r := rows[0]; r.To != "you@example.com" || r.Dedupe != "evidence_deleted:"+c.ID || r.Status != "PENDING" {
		t.Fatalf("email %+v, want to you@example.com, keyed evidence_deleted:<claim id>, PENDING", r)
	}
	var payload notifications.EvidenceDeletedEmail
	if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if want := (notifications.EvidenceDeletedEmail{ClaimNo: c.ClaimNo, FirstName: "Sam", ActivityName: c.ActivityName, Status: "APPROVED", Days: 30}); payload != want {
		t.Fatalf("payload %+v, want %+v", payload, want)
	}
	for _, private := range []string{"receipt", ".pdf", "claims/", "Did it", "credly", "0xAbC1"} {
		if strings.Contains(rows[0].Payload, private) {
			t.Errorf("the payload holds %q: %s", private, rows[0].Payload)
		}
	}
	if cc := scalar[string](t, db, `SELECT cc.cc_email FROM rw_email_outbox_cc cc JOIN rw_email_outbox o ON o.id = cc.outbox_id
		WHERE o.dedupe_key = ?`, "evidence_deleted:"+c.ID); cc != "people-ops@example.com" {
		t.Fatalf("copy = %q, want people-ops@example.com", cc)
	}

	mine, err := s.ClaimDetail(ctx, "you@example.com", c.ClaimNo)
	if err != nil {
		t.Fatal(err)
	}
	asApprover, err := s.ClaimForApproval(ctx, c.ClaimNo)
	if err != nil {
		t.Fatal(err)
	}
	for who, read := range map[string]*repository.Claim{"claimant": mine, "approver": asApprover} {
		if len(read.Evidence) != 0 || !slices.Equal(read.Links, links) {
			t.Errorf("%s read: %d files, links %v; want none and the links kept", who, len(read.Evidence), read.Links)
		}
		if read.EvidenceDeletedAt == nil || !read.EvidenceDeletedAt.Equal(deletedAt) {
			t.Errorf("%s read: evidence deleted at %v, want %v", who, read.EvidenceDeletedAt, deletedAt)
		}
		last := read.History[len(read.History)-1]
		if types := historyTypes(read); !slices.Equal(types, []string{"SUBMITTED", "APPROVED", repository.EventEvidenceDeleted}) ||
			!last.At.Equal(deletedAt) || last.ActorEmail != "" || last.ActorName != "" {
			t.Errorf("%s read: history %v ending %+v, want SUBMITTED, APPROVED, EVIDENCE_DELETED at %v by nobody", who, types, last, deletedAt)
		}
	}
	if read, err := s.ClaimDetail(ctx, "other@example.com", other.ClaimNo); err != nil || read.EvidenceDeletedAt != nil || len(read.Evidence) != 1 ||
		slices.Contains(historyTypes(read), repository.EventEvidenceDeleted) {
		t.Fatalf("the other claim: %+v, %v; want its file, no deletion and no EVIDENCE_DELETED line", read, err)
	}

	s.SetClock(func() time.Time { return deletedAt.Add(time.Hour) })
	if paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com"); err != nil || len(paths) != 0 {
		t.Fatalf("a second call: %v, %v; want nothing to delete", paths, err)
	}
	if outboxCount(t, db) != before+1 {
		t.Fatalf("a second call queued another email: %d rows, want %d", outboxCount(t, db), before+1)
	}
	if at := scalar[time.Time](t, db, `SELECT deleted_at FROM rw_claim_evidence_deletions WHERE claim_id = ?`, c.ID); !at.Equal(deletedAt) {
		t.Fatalf("a second call moved deleted_at to %v, want %v", at, deletedAt)
	}
}

// Without a People Operations address the email goes to the claimant alone; with email off nothing is queued, but the
// files go and the deletion is recorded all the same.
func TestDeleteRetainedEvidenceWithoutCopyOrEmail(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	c := claimWithFiles(t, s, "you@example.com", "onboarding-buddy", 1, 1)
	mustApprove(t, s, c, kamal)
	if paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 45, ""); err != nil || len(paths) != 1 {
		t.Fatalf("no copy: %v, %v; want the one path", paths, err)
	}
	rows := outboxRows(t, db, "WHERE template = 'evidence_deleted'")
	if len(rows) != 1 {
		t.Fatalf("no copy: emails %+v, want one", rows)
	}
	var payload notifications.EvidenceDeletedEmail
	if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil || payload.Days != 45 {
		t.Fatalf("no copy: payload %+v, %v; want 45 days", payload, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 0 {
		t.Fatalf("no copy: %d copies stored, want none", n)
	}

	off := repository.New(db)
	off.SetClock(func() time.Time { return retentionNow })
	quiet := claimWithFiles(t, off, "quiet@example.com", "onboarding-buddy", 2, 1)
	mustApprove(t, off, quiet, kamal)
	before := outboxCount(t, db)
	if paths, err := off.DeleteRetainedEvidence(ctx, quiet.ID, 30, "people-ops@example.com"); err != nil || len(paths) != 1 {
		t.Fatalf("email off: %v, %v; want the one path", paths, err)
	}
	if outboxCount(t, db) != before {
		t.Fatalf("email off: %d rows queued, want none", outboxCount(t, db)-before)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_evidence_deletions WHERE claim_id = ?`, quiet.ID); n != 1 {
		t.Fatalf("email off: %d deletion rows, want 1", n)
	}
}

// A claim that is not in a retention status (waiting, rejected) is refused, and keeps its files, with no deletion
// recorded and no email: the store does not take the job's word for it.
func TestDeleteRetainedEvidenceRefusesAClaimOutOfScope(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	waiting := claimWithFiles(t, s, "waiting@example.com", "onboarding-buddy", 1, 1)
	rejected := claimWithFiles(t, s, "rejected@example.com", "onboarding-buddy", 2, 1)
	if _, err := reject(s, rejected, kamal); err != nil {
		t.Fatal(err)
	}
	before := outboxCount(t, db)
	for _, c := range []*repository.Claim{waiting, rejected} {
		if paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com"); err == nil || len(paths) != 0 {
			t.Errorf("%s: %v, %v; want a refusal", c.ClaimNo, paths, err)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ?`, c.ID); n != 1 {
			t.Errorf("%s: %d file rows left, want its 1", c.ClaimNo, n)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_evidence_deletions`); n != 0 || outboxCount(t, db) != before {
		t.Fatalf("%d deletion rows and %d emails written, want none", n, outboxCount(t, db)-before)
	}
}

func historyTypes(c *repository.Claim) []string {
	out := make([]string, 0, len(c.History))
	for _, e := range c.History {
		out = append(out, e.Type)
	}
	return out
}
