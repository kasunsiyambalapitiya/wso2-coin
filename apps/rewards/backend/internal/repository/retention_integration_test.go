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

// The evidence retention: an approved, rejected or withdrawn claim's uploaded files are deleted once the retention
// (REWARDS_EVIDENCE_RETENTION_DAYS) has passed since the claim reached that state (the decision's decided_at, or the
// WITHDRAWN event's time), the deletion is recorded on the claim and the claimant is emailed with People Operations in
// CC, all in one transaction. The job deletes the blobs afterwards.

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

// withdrawnAgo moves the withdrawal of claim c (its WITHDRAWN event) back to age before retentionNow, and its
// created_at and updated_at to other times, so a test shows the retention counts from the event and from nothing else.
func withdrawnAgo(t *testing.T, db *sql.DB, c *repository.Claim, age, updatedAge time.Duration) {
	t.Helper()
	res, err := db.Exec(`UPDATE rw_claim_events SET at = ? WHERE claim_id = ? AND type = 'WITHDRAWN'`, retentionNow.Add(-age), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%s has %d WITHDRAWN events, want 1", c.ClaimNo, n)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET created_at = ?, updated_at = ? WHERE id = ?`,
		retentionNow.Add(-age-90*day), retentionNow.Add(-updatedAge), c.ID); err != nil {
		t.Fatal(err)
	}
}

// mustWithdraw withdraws claim c as its claimant.
func mustWithdraw(t *testing.T, s *repository.Store, c *repository.Claim) {
	t.Helper()
	if _, err := withdraw(s, c.UserEmail, c.ClaimNo); err != nil {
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

// A claim is chosen when it is approved, rejected or withdrawn, reached that state before the cutoff and still has an
// uploaded file: an approval or a rejection by its decided_at, a withdrawal by its WITHDRAWN event's time (never by
// created_at or updated_at). The oldest first, whatever the state, at most limit of them. Not one that reached its
// state since, or exactly at the cutoff, not one with links only, and never a waiting claim, however old.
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
	decidedAgo(t, db, rejected, 45*day)
	rejectedRecent := claimWithFiles(t, s, "rejected-recent@example.com", "onboarding-buddy", 7, 1)
	if _, err := reject(s, rejectedRecent, kamal); err != nil {
		t.Fatal(err)
	}
	decidedAgo(t, db, rejectedRecent, 20*day)
	// Withdrawn 35 days ago, its row last updated 2 days ago: chosen, by the event.
	withdrawn := claimWithFiles(t, s, "withdrawn@example.com", "onboarding-buddy", 8, 1)
	mustWithdraw(t, s, withdrawn)
	withdrawnAgo(t, db, withdrawn, 35*day, 2*day)
	// Withdrawn 10 days ago, sent and last updated 100 days ago: not chosen, by the event.
	withdrawnRecent := claimWithFiles(t, s, "withdrawn-recent@example.com", "onboarding-buddy", 9, 1)
	mustWithdraw(t, s, withdrawnRecent)
	withdrawnAgo(t, db, withdrawnRecent, 10*day, 100*day)
	withdrawnLinksOnly := claimWithFiles(t, s, "withdrawn-links@example.com", "onboarding-buddy", 10, 0)
	mustWithdraw(t, s, withdrawnLinksOnly)
	withdrawnAgo(t, db, withdrawnLinksOnly, 60*day, 60*day)
	waiting := claimWithFiles(t, s, "waiting@example.com", "onboarding-buddy", 11, 1)
	if _, err := db.Exec(`UPDATE rw_claims SET created_at = ?, updated_at = ? WHERE id = ?`, retentionNow.Add(-90*day), retentionNow.Add(-90*day), waiting.ID); err != nil {
		t.Fatal(err)
	}

	cutoff := retentionNow.Add(-30 * day)
	got, err := s.ClaimsPastRetention(ctx, cutoff, 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{oldest.ClaimNo, rejected.ClaimNo, old.ClaimNo, withdrawn.ClaimNo}; !slices.Equal(retentionIDs(got), want) {
		t.Fatalf("chosen %v, want %v (approved 50 days ago, rejected 45, approved 40, withdrawn 35)", retentionIDs(got), want)
	}
	if got[0].ID != oldest.ID || got[1].ID != rejected.ID || got[3].ID != withdrawn.ID {
		t.Fatalf("chosen ids %+v, want those of %s, %s, %s, %s", got, oldest.ClaimNo, rejected.ClaimNo, old.ClaimNo, withdrawn.ClaimNo)
	}
	if got, err := s.ClaimsPastRetention(ctx, cutoff, 2); err != nil || !slices.Equal(retentionIDs(got), []string{oldest.ClaimNo, rejected.ClaimNo}) {
		t.Fatalf("with a limit of 2: %v, %v; want only %s and %s", retentionIDs(got), err, oldest.ClaimNo, rejected.ClaimNo)
	}
	// A claim that reached its state exactly at the cutoff is not older than it, in each state.
	decidedAgo(t, db, old, 30*day)
	decidedAgo(t, db, rejected, 30*day)
	withdrawnAgo(t, db, withdrawn, 30*day, 90*day)
	if got, err := s.ClaimsPastRetention(ctx, cutoff, 50); err != nil || !slices.Equal(retentionIDs(got), []string{oldest.ClaimNo}) {
		t.Fatalf("with an approval, a rejection and a withdrawal exactly at the cutoff: %v, %v; want only %s", retentionIDs(got), err, oldest.ClaimNo)
	}
	// One microsecond earlier, each is chosen again.
	decidedAgo(t, db, rejected, 30*day+time.Microsecond)
	withdrawnAgo(t, db, withdrawn, 30*day+time.Microsecond, 0)
	if got, err := s.ClaimsPastRetention(ctx, cutoff, 50); err != nil || !slices.Equal(retentionIDs(got), []string{oldest.ClaimNo, rejected.ClaimNo, withdrawn.ClaimNo}) {
		t.Fatalf("just before the cutoff: %v, %v; want %s, %s and %s", retentionIDs(got), err, oldest.ClaimNo, rejected.ClaimNo, withdrawn.ClaimNo)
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

// A rejected and a withdrawn claim go the same way as an approved one: one transaction deletes the file rows, records
// the deletion and queues the evidence_deleted email to the claimant, with the copy, keyed by the claim, whose payload
// carries the claim's state for the wording. The claim keeps its state and its links, and reads with no file,
// evidenceDeletedAt and an EVIDENCE_DELETED line after its last event (the rejection, the withdrawal). A second call
// changes nothing.
func TestDeleteRetainedEvidenceOfRejectedAndWithdrawnClaims(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	rejected := claimWithFiles(t, s, "rejected@example.com", "onboarding-buddy", 1, 2)
	if _, err := reject(s, rejected, kamal); err != nil {
		t.Fatal(err)
	}
	decidedAgo(t, db, rejected, 31*day)
	withdrawn := claimWithFiles(t, s, "withdrawn@example.com", "onboarding-buddy", 3, 1)
	mustWithdraw(t, s, withdrawn)
	withdrawnAgo(t, db, withdrawn, 31*day, 31*day)

	deletedAt := retentionNow.Add(time.Hour)
	s.SetClock(func() time.Time { return deletedAt })
	for _, tc := range []struct {
		c      *repository.Claim
		status string
		paths  []string
	}{
		{rejected, "REJECTED", []string{upload(1, "").BlobPath, upload(2, "").BlobPath}},
		{withdrawn, "WITHDRAWN", []string{upload(3, "").BlobPath}},
	} {
		c := tc.c
		before := outboxCount(t, db)
		paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com")
		if err != nil || !slices.Equal(paths, tc.paths) {
			t.Fatalf("%s: paths %v, %v; want %v", tc.status, paths, err, tc.paths)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE claim_id = ?`, c.ID); n != 0 {
			t.Errorf("%s: %d file rows left, want none", tc.status, n)
		}
		if at := scalar[time.Time](t, db, `SELECT deleted_at FROM rw_claim_evidence_deletions WHERE claim_id = ?`, c.ID); !at.Equal(deletedAt) {
			t.Errorf("%s: deleted_at = %v, want %v", tc.status, at, deletedAt)
		}
		if st := scalar[string](t, db, `SELECT status FROM rw_claims WHERE id = ?`, c.ID); st != tc.status {
			t.Errorf("%s: the claim is now %s, want it kept", tc.status, st)
		}
		rows := outboxRows(t, db, "WHERE dedupe_key = 'evidence_deleted:"+c.ID+"'")
		if len(rows) != 1 || outboxCount(t, db) != before+1 || rows[0].To != c.UserEmail || rows[0].Status != "PENDING" {
			t.Fatalf("%s: emails %+v (%d new), want one evidence_deleted email to %s", tc.status, rows, outboxCount(t, db)-before, c.UserEmail)
		}
		var payload notifications.EvidenceDeletedEmail
		if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if want := (notifications.EvidenceDeletedEmail{ClaimNo: c.ClaimNo, FirstName: "Sam", ActivityName: c.ActivityName, Status: tc.status, Days: 30}); payload != want {
			t.Errorf("%s: payload %+v, want %+v", tc.status, payload, want)
		}
		if cc := scalar[string](t, db, `SELECT cc.cc_email FROM rw_email_outbox_cc cc JOIN rw_email_outbox o ON o.id = cc.outbox_id
			WHERE o.dedupe_key = ?`, "evidence_deleted:"+c.ID); cc != "people-ops@example.com" {
			t.Errorf("%s: copy = %q, want people-ops@example.com", tc.status, cc)
		}
		read, err := s.ClaimDetail(ctx, c.UserEmail, c.ClaimNo)
		if err != nil {
			t.Fatal(err)
		}
		last := read.History[len(read.History)-1]
		if types := historyTypes(read); len(read.Evidence) != 0 || !slices.Equal(read.Links, links) || read.EvidenceDeletedAt == nil ||
			!read.EvidenceDeletedAt.Equal(deletedAt) || !slices.Equal(types, []string{"SUBMITTED", tc.status, repository.EventEvidenceDeleted}) ||
			last.ActorEmail != "" {
			t.Errorf("%s: read with %d files, links %v, deleted at %v, history %v ending %+v; want no file, the links, %v and "+
				"SUBMITTED, %s, EVIDENCE_DELETED by nobody", tc.status, len(read.Evidence), read.Links, read.EvidenceDeletedAt, types, last, deletedAt, tc.status)
		}
		if paths, err := s.DeleteRetainedEvidence(ctx, c.ID, 30, "people-ops@example.com"); err != nil || len(paths) != 0 || outboxCount(t, db) != before+1 {
			t.Errorf("%s: a second call %v, %v, %d new emails; want nothing", tc.status, paths, err, outboxCount(t, db)-before)
		}
	}
}

// A claim that is not in a retention status (a waiting one) is refused, and keeps its files, with no deletion recorded
// and no email: the store does not take the job's word for it.
func TestDeleteRetainedEvidenceRefusesAClaimOutOfScope(t *testing.T) {
	db, s := openEmailClaims(t)
	s.SetClock(func() time.Time { return retentionNow })
	ctx := context.Background()
	waiting := claimWithFiles(t, s, "waiting@example.com", "onboarding-buddy", 1, 1)
	before := outboxCount(t, db)
	for _, c := range []*repository.Claim{waiting} {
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
