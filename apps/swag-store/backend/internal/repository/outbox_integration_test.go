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
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/testdb"
)

// queueDue queues n emails and makes them due whatever the clocks say; it returns their ids, in order.
func queueDue(t *testing.T, db *sql.DB, s *repository.Store, n int) []int64 {
	t.Helper()
	ctx := context.Background()
	for i := range n {
		if err := s.QueueEmail(ctx, notifications.TemplateOrderConfirmed, "you@wso2.com", map[string]string{}, fmt.Sprintf("outbox-test:%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE swag_notification_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT id FROM swag_notification_outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) != n {
		t.Fatalf("queued %d rows, %v; want %d", len(ids), err, n)
	}
	return ids
}

type outboxRow struct {
	status    string
	attempts  int
	next      time.Time
	lastError sql.NullString
	sentAt    sql.NullTime
}

func readOutbox(t *testing.T, db *sql.DB, id int64) outboxRow {
	t.Helper()
	var o outboxRow
	if err := db.QueryRow(`SELECT status, attempts, next_attempt_at, last_error, sent_at FROM swag_notification_outbox WHERE id = ?`, id).
		Scan(&o.status, &o.attempts, &o.next, &o.lastError, &o.sentAt); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o outboxRow) equal(p outboxRow) bool {
	return o.status == p.status && o.attempts == p.attempts && o.next.Equal(p.next) && o.lastError == p.lastError &&
		o.sentAt.Valid == p.sentAt.Valid && o.sentAt.Time.Equal(p.sentAt.Time)
}

func claimedIDs(rows []repository.OutboxEmail) []int64 {
	var ids []int64
	for _, e := range rows {
		ids = append(ids, e.ID)
	}
	return ids
}

// An outcome settles a row that is still PENDING: a replica whose lease ran out can finish a send another replica
// already settled, and a late retry or failure must not turn a delivered email into a retry, nor move a row that
// has failed. A SENT row is never moved again, not even by a second mark. (A late mark on a FAILED row is the one
// outcome that moves a settled row: TestOutboxLateSentReplacesAFailure.)
func TestOutboxOutcomesSettleAPendingRowAndNothingElse(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	ctx := context.Background()
	queueDue(t, db, s, 4)
	rows, err := s.ClaimDueEmails(ctx)
	if err != nil || len(rows) != 4 {
		t.Fatalf("claim = %v, %v", claimedIDs(rows), err)
	}
	sent, failed, retried, kept := rows[0].ID, rows[1].ID, rows[2].ID, rows[3].ID
	lease := rows[0].LeasedUntil

	// On a PENDING row each outcome does its work.
	later := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	if err := s.EmailSent(ctx, sent); err != nil {
		t.Fatal(err)
	}
	if err := s.EmailFailed(ctx, failed, lease, "email-service returned 400"); err != nil {
		t.Fatal(err)
	}
	if err := s.EmailRetry(ctx, retried, lease, later, "email-service returned 502"); err != nil {
		t.Fatal(err)
	}
	if got := readOutbox(t, db, sent); got.status != "SENT" || !got.sentAt.Valid {
		t.Errorf("sent row = %+v, want SENT with a time", got)
	}
	if got := readOutbox(t, db, failed); got.status != "FAILED" || got.lastError.String != "email-service returned 400" {
		t.Errorf("failed row = %+v, want FAILED with its reason", got)
	}
	if got := readOutbox(t, db, retried); got.status != "PENDING" || !got.next.Equal(later) || got.lastError.String != "email-service returned 502" {
		t.Errorf("retried row = %+v, want PENDING due at %v with its reason", got, later)
	}

	// The late outcomes: every one that does not match the row's state, each naming the lease the claim took.
	sentBefore, failedBefore := readOutbox(t, db, sent), readOutbox(t, db, failed)
	for _, late := range []struct {
		name string
		run  func(id int64) error
		ids  []int64
	}{
		{"sent again", func(id int64) error { return s.EmailSent(ctx, id) }, []int64{sent}},
		{"a late retry", func(id int64) error {
			return s.EmailRetry(ctx, id, lease, later.Add(time.Hour), "email-service returned 503")
		}, []int64{sent, failed}},
		{"a late failure", func(id int64) error { return s.EmailFailed(ctx, id, lease, "email-service returned 503") }, []int64{sent, failed}},
	} {
		for _, id := range late.ids {
			if err := late.run(id); err != nil {
				t.Fatalf("%s on row %d: %v", late.name, id, err)
			}
		}
	}
	if got := readOutbox(t, db, sent); !got.equal(sentBefore) || got.status != "SENT" {
		t.Errorf("the SENT row = %+v, want it unchanged %+v", got, sentBefore)
	}
	if got := readOutbox(t, db, failed); !got.equal(failedBefore) || got.status != "FAILED" {
		t.Errorf("the FAILED row = %+v, want it unchanged %+v", got, failedBefore)
	}
	if got := readOutbox(t, db, kept); got.status != "PENDING" {
		t.Errorf("the untouched row = %+v, want PENDING", got)
	}
}

// ReleaseEmails hands back rows a run claimed and never tried: it returns the try the lease counted and makes the
// row due now, so the retry budget counts real sends only (a service that hangs must not use it up). It touches
// only a PENDING row with a try to return: a row settled meanwhile is not reopened, and a count never goes below
// zero.
func TestOutboxReleaseGivesBackTheAttempt(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	ctx := context.Background()
	ids := queueDue(t, db, s, 5)
	// Row 1 already failed twice; the claim counts a third try.
	if _, err := db.Exec(`UPDATE swag_notification_outbox SET attempts = 2 WHERE id = ?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimDueEmails(ctx)
	if err != nil || len(claimed) != 5 {
		t.Fatalf("claim = %v, %v", claimedIDs(claimed), err)
	}
	if err := s.EmailSent(ctx, ids[2]); err != nil { // settled by the run before the hand-back
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE swag_notification_outbox SET attempts = 0 WHERE id = ?`, ids[4]); err != nil { // nothing to give back
		t.Fatal(err)
	}
	settled := readOutbox(t, db, ids[2])

	// The claim returns the lease it set: every row of the batch holds it, to the microsecond.
	for _, e := range claimed {
		if got := readOutbox(t, db, e.ID).next; !got.Equal(e.LeasedUntil) {
			t.Errorf("row %d: next_attempt_at = %v, want the lease the claim returned, %v", e.ID, got, e.LeasedUntil)
		}
	}

	if err := s.ReleaseEmails(ctx, nil, claimed[0].LeasedUntil); err != nil { // no ids: nothing to do
		t.Fatal(err)
	}
	if err := s.ReleaseEmails(ctx, []int64{ids[0], ids[1], ids[2], ids[4]}, claimed[0].LeasedUntil); err != nil { // ids[3] stays leased
		t.Fatal(err)
	}
	for id, want := range map[int64]int{ids[0]: 0, ids[1]: 2, ids[3]: 1, ids[4]: 0} {
		if got := readOutbox(t, db, id); got.attempts != want || got.status != "PENDING" {
			t.Errorf("row %d: %d tries, %s; want %d, PENDING", id, got.attempts, got.status, want)
		}
	}
	if got := readOutbox(t, db, ids[2]); !got.equal(settled) || got.status != "SENT" {
		t.Errorf("the settled row = %+v, want it left as it was, %+v", got, settled)
	}

	// The two handed-back rows are due again at once, with the tries made before: 0 and 2. The row left leased is
	// not due, and neither is the one with no try to give back.
	again, err := s.ClaimDueEmails(ctx)
	if err != nil || !slices.Equal(claimedIDs(again), []int64{ids[0], ids[1]}) {
		t.Fatalf("next claim = %v, %v; want the two handed-back rows %v", claimedIDs(again), err, []int64{ids[0], ids[1]})
	}
	if again[0].Attempts != 0 || again[1].Attempts != 2 {
		t.Errorf("tries made before the next claim: %d and %d, want 0 and 2", again[0].Attempts, again[1].Attempts)
	}
}

// claimTwice is a run A that claims n due rows and stalls past its lease, and a run B that claims the same rows
// once A's lease has run out (a second try counted). It returns both claims; B's lease ends later than A's.
func claimTwice(t *testing.T, db *sql.DB, s *repository.Store, n int) (a, b []repository.OutboxEmail) {
	t.Helper()
	ctx := context.Background()
	a, err := s.ClaimDueEmails(ctx)
	if err != nil || len(a) != n {
		t.Fatalf("run A's claim = %v, %v", claimedIDs(a), err)
	}
	// A's lease runs out.
	if _, err := db.Exec(`UPDATE swag_notification_outbox SET next_attempt_at = '2000-01-01 00:00:00' WHERE status = 'PENDING'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // B's lease ends later than A's, as it does in life
	b, err = s.ClaimDueEmails(ctx)
	if err != nil || len(b) != n {
		t.Fatalf("run B's claim = %v, %v", claimedIDs(b), err)
	}
	if a[0].LeasedUntil.Equal(b[0].LeasedUntil) {
		t.Fatalf("both runs hold the lease %v, want B's to end later than A's", a[0].LeasedUntil)
	}
	return a, b
}

// A hand-back that arrives late must not touch a row another run has leased since. Run A leases two rows and goes
// quiet; its lease runs out, run B claims them (a second try counted), and A, which resumes while the database is
// reachable, hands its rows back. The rows are B's now: their tries and their lease stay as B left them, where
// returning A's try gave B's back and made the row due at once, so it lost its backoff and its count ran one short.
// B's own hand-back, which holds the lease it took, still works.
func TestOutboxLateReleaseLeavesAnotherRunsRowAlone(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	ctx := context.Background()
	ids := queueDue(t, db, s, 2)
	a, b := claimTwice(t, db, s, 2)
	// B tries the first row, which fails and waits out its backoff; the second stays leased to B.
	retryAt := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	if err := s.EmailRetry(ctx, ids[0], b[0].LeasedUntil, retryAt, "email-service returned 503"); err != nil {
		t.Fatal(err)
	}
	before := []outboxRow{readOutbox(t, db, ids[0]), readOutbox(t, db, ids[1])}
	if !before[0].next.Equal(retryAt) {
		t.Fatalf("row %d due at %v after B's retry, want %v: B holds the lease, so its retry lands", ids[0], before[0].next, retryAt)
	}
	if before[0].attempts != 2 || before[1].attempts != 2 {
		t.Fatalf("tries before the late hand-back: %d and %d, want 2 and 2 (A's claim and B's)", before[0].attempts, before[1].attempts)
	}

	if err := s.ReleaseEmails(ctx, claimedIDs(a), a[0].LeasedUntil); err != nil { // A, late
		t.Fatal(err)
	}
	for i, id := range ids {
		if got := readOutbox(t, db, id); !got.equal(before[i]) {
			t.Errorf("row %d after A's late hand-back = %+v, want it as B left it, %+v", id, got, before[i])
		}
	}
	if due, err := s.ClaimDueEmails(ctx); err != nil || len(due) != 0 {
		t.Fatalf("a claim after A's late hand-back took %v (%v), want nothing: both rows are B's", claimedIDs(due), err)
	}

	// B hands back the row it never tried: a try returned, due at once.
	if err := s.ReleaseEmails(ctx, []int64{ids[1]}, b[0].LeasedUntil); err != nil {
		t.Fatal(err)
	}
	if got := readOutbox(t, db, ids[1]); got.attempts != 1 || got.status != "PENDING" {
		t.Errorf("row %d after B's own hand-back: %d tries, %s; want 1, PENDING", ids[1], got.attempts, got.status)
	}
	if due, err := s.ClaimDueEmails(ctx); err != nil || !slices.Equal(claimedIDs(due), []int64{ids[1]}) {
		t.Errorf("a claim after B's own hand-back took %v (%v), want row %d, due at once", claimedIDs(due), err, ids[1])
	}
}

// A retry or a failure that arrives late must not touch a row another run has claimed since: each names the lease the
// run took and changes the row only while it holds it, as the hand-back does. Run A claims two rows and stalls past
// its lease; run B claims them and starts sending. A's sends then fail. Its late failure must not make row 0 FAILED
// (B's send of it goes through, and the delivered email would be recorded as FAILED with A's reason), and its late
// retry must not move row 1 off B's lease (B's own hand-back would then match nothing, and B's try would stay
// counted). B's outcomes, which hold the lease, still land.
func TestOutboxLateFailureOrRetryLeavesAnotherRunsClaimAlone(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	ctx := context.Background()
	ids := queueDue(t, db, s, 2)
	a, b := claimTwice(t, db, s, 2)
	before := []outboxRow{readOutbox(t, db, ids[0]), readOutbox(t, db, ids[1])}

	// A, late: its sends failed, the first for good, the second for a retry.
	if err := s.EmailFailed(ctx, ids[0], a[0].LeasedUntil, "email-service returned 400"); err != nil {
		t.Fatal(err)
	}
	if err := s.EmailRetry(ctx, ids[1], a[0].LeasedUntil, time.Now().UTC().Add(time.Hour), "email-service returned 503"); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if got := readOutbox(t, db, id); !got.equal(before[i]) || got.status != "PENDING" || !got.next.Equal(b[0].LeasedUntil) {
			t.Errorf("row %d after A's late outcome = %+v, want it as B claimed it, %+v, under B's lease %v", id, got, before[i], b[0].LeasedUntil)
		}
	}

	// B sends row 0, and hands back row 1, which it did not try: both land.
	if err := s.EmailSent(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseEmails(ctx, []int64{ids[1]}, b[0].LeasedUntil); err != nil {
		t.Fatal(err)
	}
	if got := readOutbox(t, db, ids[0]); got.status != "SENT" || !got.sentAt.Valid || got.lastError.Valid {
		t.Errorf("row %d after B's send = %+v, want SENT, with a time and no error", ids[0], got)
	}
	if got := readOutbox(t, db, ids[1]); got.status != "PENDING" || got.attempts != 1 || got.lastError.Valid {
		t.Errorf("row %d after B's hand-back = %+v, want PENDING with A's try only and no error", ids[1], got)
	}
}

// A delivered email is SENT, whichever run sent it: the mark names no lease, and it replaces a FAILED row. Run A claims
// a row and stalls past its lease; run B claims it, its send fails on the last try, and it fails the row (B holds the
// lease, so the failure lands). A's send, still in flight, then goes through: the email reached its recipient, so
// A's late mark makes the row SENT and clears B's reason. A SENT row is never moved again: a second mark changes
// nothing, and neither does a late failure or retry.
func TestOutboxLateSentReplacesAFailure(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	ctx := context.Background()
	ids := queueDue(t, db, s, 1)
	a, b := claimTwice(t, db, s, 1)

	if err := s.EmailFailed(ctx, ids[0], b[0].LeasedUntil, "email-service returned 400"); err != nil { // B
		t.Fatal(err)
	}
	failed := readOutbox(t, db, ids[0])
	if failed.status != "FAILED" || failed.lastError.String != "email-service returned 400" || failed.sentAt.Valid {
		t.Fatalf("row after B's failure = %+v, want FAILED with B's reason", failed)
	}

	if err := s.EmailSent(ctx, ids[0]); err != nil { // A, late: its send went through
		t.Fatal(err)
	}
	sent := readOutbox(t, db, ids[0])
	if sent.status != "SENT" || !sent.sentAt.Valid || sent.lastError.Valid {
		t.Fatalf("row after A's late mark = %+v, want SENT with a time and no error", sent)
	}

	// Settled for good: neither a second mark nor a late failure or retry, with either run's lease, moves it.
	for _, lease := range []time.Time{a[0].LeasedUntil, b[0].LeasedUntil} {
		if err := s.EmailFailed(ctx, ids[0], lease, "email-service returned 503"); err != nil {
			t.Fatal(err)
		}
		if err := s.EmailRetry(ctx, ids[0], lease, time.Now().UTC().Add(time.Hour), "email-service returned 503"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.EmailSent(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	if got := readOutbox(t, db, ids[0]); !got.equal(sent) {
		t.Errorf("the SENT row = %+v, want it unchanged, %+v", got, sent)
	}
}
