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
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

const waitingPayload = `{"claimNo":"RW-0001"}`

// openOutbox is a migrated database and a store with email on.
func openOutbox(t *testing.T) (*sql.DB, *repository.Store) {
	t.Helper()
	db := testdb.Open(t)
	s := repository.New(db)
	s.EnableEmail()
	return db, s
}

// queueDue queues n emails, each to its own address, and makes every row due now whatever the clock of the database
// server says.
func queueDue(t *testing.T, db *sql.DB, s *repository.Store, n int, prefix string) {
	t.Helper()
	for i := range n {
		if _, err := s.QueueEmail(context.Background(), "claim_waiting", fmt.Sprintf("%s%02d@example.com", prefix, i),
			map[string]string{"claimNo": fmt.Sprintf("RW-%04d", i)}, fmt.Sprintf("%s:%d", prefix, i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00' WHERE status = 'PENDING' AND attempts = 0`); err != nil {
		t.Fatal(err)
	}
}

func emailIDs(rows []repository.OutboxEmail) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// A claim takes at most 20 due rows and leases them for five minutes, so a second claim gets the rest and no row
// goes out twice; the lease is a later next_attempt_at and one counted attempt.
func TestOutboxClaimAndLease(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 25, "u")

	before := time.Now().UTC()
	first, err := s.ClaimDueEmails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()
	if len(first) != 20 {
		t.Fatalf("first claim took %d, want 20", len(first))
	}
	if first[0].Template != "claim_waiting" || first[0].To != "u00@example.com" || first[0].Attempts != 0 ||
		!strings.Contains(string(first[0].Payload), "RW-0000") {
		t.Fatalf("first row = %+v (payload %s), want the oldest, claim_waiting, to u00@example.com, no attempt yet", first[0], first[0].Payload)
	}

	// The lease: five minutes on, one attempt counted, still PENDING, so a crash mid-send retries after it.
	var next time.Time
	var attempts int
	var status string
	if err := db.QueryRow(`SELECT next_attempt_at, attempts, status FROM rw_email_outbox WHERE id = ?`, first[0].ID).Scan(&next, &attempts, &status); err != nil {
		t.Fatal(err)
	}
	if next.Before(before.Add(5*time.Minute-time.Second)) || next.After(after.Add(5*time.Minute+time.Second)) {
		t.Errorf("next_attempt_at = %v, want about 5 minutes after %v", next, before)
	}
	if attempts != 1 || status != "PENDING" {
		t.Errorf("leased row: attempts %d, status %s; want 1 and PENDING", attempts, status)
	}

	second, err := s.ClaimDueEmails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 5 {
		t.Fatalf("second claim took %d, want the other 5", len(second))
	}
	seen := map[int64]bool{}
	for _, id := range append(emailIDs(first), emailIDs(second)...) {
		if seen[id] {
			t.Errorf("row %d was claimed twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 25 {
		t.Errorf("%d rows claimed, want 25", len(seen))
	}
	if third, err := s.ClaimDueEmails(ctx); err != nil || len(third) != 0 {
		t.Fatalf("third claim = %v, %v; want nothing: every row is leased", emailIDs(third), err)
	}

	// The same dedupe key twice is one row; the address is stored trimmed and lower-case; "" is nothing.
	for range 2 {
		if _, err := s.QueueEmail(ctx, "claim_waiting", "  To@example.com ", map[string]string{"claimNo": "RW-9"}, "claim_waiting:c-9"); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox WHERE dedupe_key = 'claim_waiting:c-9'`); n != 1 {
		t.Errorf("the same dedupe key twice made %d rows, want 1", n)
	}
	if to := scalar[string](t, db, `SELECT to_email FROM rw_email_outbox WHERE dedupe_key = 'claim_waiting:c-9'`); to != "to@example.com" {
		t.Errorf("stored address = %q, want to@example.com", to)
	}
	rows := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`)
	logs := emailLogs(t)
	for _, blank := range []string{"", "   "} {
		if _, err := s.QueueEmail(ctx, "claim_waiting", blank, map[string]string{}, "claim_waiting:none"); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != rows {
		t.Errorf("an empty address wrote %d rows", n-rows)
	}
	if n := strings.Count(logs.String(), "msg=email_skipped template=claim_waiting problem=no_recipient"); n != 2 {
		t.Errorf("%d skip warnings for two empty addresses, want 2: %s", n, logs.String())
	}
}

// A row another claim has locked is skipped, not waited for (FOR UPDATE SKIP LOCKED): with a transaction holding the
// first 20 rows, a claim at the same moment gets the other 5 and does not block. Later, with the lock gone, it gets
// the 20 the first claim could not take.
func TestOutboxClaimSkipsLockedRows(t *testing.T) {
	db, s := openOutbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	queueDue(t, db, s, 25, "u")

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM rw_email_outbox ORDER BY id LIMIT 20 FOR UPDATE`)
	if err != nil {
		t.Fatal(err)
	}
	var held []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		held = append(held, id)
	}
	if err := rows.Close(); err != nil || len(held) != 20 {
		t.Fatalf("held %d rows, %v; want 20", len(held), err)
	}

	got, err := s.ClaimDueEmails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("a claim beside 20 locked rows took %d, want the other 5", len(got))
	}
	for _, id := range emailIDs(got) {
		if slices.Contains(held, id) {
			t.Errorf("claimed row %d, which another transaction held", id)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if rest, err := s.ClaimDueEmails(ctx); err != nil || len(rest) != 20 {
		t.Fatalf("after the lock: took %d, %v; want the 20", len(rest), err)
	}
}

// Replicas claiming at once never share a row: every row is taken by exactly one claimer, and by none twice.
func TestOutboxClaimsRaceWithoutSharingARow(t *testing.T) {
	db, s := openOutbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const rows, claimers = 90, 4
	queueDue(t, db, s, rows, "r")

	var mu sync.Mutex
	taken := map[int64]int{}
	var wg sync.WaitGroup
	for range claimers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				got, err := s.ClaimDueEmails(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if len(got) == 0 {
					return
				}
				mu.Lock()
				for _, id := range emailIDs(got) {
					taken[id]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(taken) != rows {
		t.Errorf("%d rows taken, want %d", len(taken), rows)
	}
	for id, n := range taken {
		if n != 1 {
			t.Errorf("row %d taken %d times", id, n)
		}
	}
}

// A lease that runs out (a replica died mid-send) makes the row due again, with its attempt already counted.
func TestOutboxLeaseExpires(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 1, "u")
	if got, err := s.ClaimDueEmails(ctx); err != nil || len(got) != 1 || got[0].Attempts != 0 {
		t.Fatalf("first claim = %+v, %v", got, err)
	}
	if got, err := s.ClaimDueEmails(ctx); err != nil || len(got) != 0 {
		t.Fatalf("while leased = %+v, %v; want nothing", got, err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	got, err := s.ClaimDueEmails(ctx)
	if err != nil || len(got) != 1 || got[0].Attempts != 1 {
		t.Fatalf("after the lease = %+v, %v; want the row again with 1 attempt made", got, err)
	}
}

// Sent, retry and failed each leave the row as the sender job needs it: SENT with a time and no error; PENDING with
// the next try and the reason; FAILED with the reason. A reason is cut to the column (256 characters), and bytes that
// are not UTF-8 are dropped, which a strict column would refuse; the attempts count only the claims.
func TestOutboxOutcomes(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 3, "u")
	rows, err := s.ClaimDueEmails(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("claim = %v, %v", emailIDs(rows), err)
	}
	sent, retry, failed := rows[0].ID, rows[1].ID, rows[2].ID

	if _, err := db.Exec(`UPDATE rw_email_outbox SET last_error = 'old' WHERE id = ?`, sent); err != nil {
		t.Fatal(err)
	}
	if err := s.EmailSent(ctx, sent); err != nil {
		t.Fatal(err)
	}
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	if err := s.EmailRetry(ctx, retry, next, "upstream returned 502"); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 300) + "\xff" // 300 characters, then a byte that is not UTF-8
	if err := s.EmailFailed(ctx, failed, long); err != nil {
		t.Fatal(err)
	}

	type outbox struct {
		status    string
		attempts  int
		next      time.Time
		lastError sql.NullString
		sentAt    sql.NullTime
	}
	read := func(id int64) (o outbox) {
		if err := db.QueryRow(`SELECT status, attempts, next_attempt_at, last_error, sent_at FROM rw_email_outbox WHERE id = ?`, id).
			Scan(&o.status, &o.attempts, &o.next, &o.lastError, &o.sentAt); err != nil {
			t.Fatal(err)
		}
		return o
	}
	if o := read(sent); o.status != "SENT" || !o.sentAt.Valid || o.lastError.Valid || o.attempts != 1 {
		t.Errorf("sent row = %+v, want SENT with a time, no error and 1 attempt", o)
	}
	if o := read(retry); o.status != "PENDING" || !o.next.Equal(next) || o.lastError.String != "upstream returned 502" || o.sentAt.Valid || o.attempts != 1 {
		t.Errorf("retry row = %+v, want PENDING at %v with the reason and 1 attempt", o, next)
	}
	o := read(failed)
	if o.status != "FAILED" || o.attempts != 1 || !o.lastError.Valid || utf8.RuneCountInString(o.lastError.String) != 256 {
		t.Errorf("failed row = %+v, want FAILED, 1 attempt and a reason cut to 256 characters", o)
	}
	// A sent or failed row is never claimed again.
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	again, err := s.ClaimDueEmails(ctx)
	if err != nil || !slices.Equal(emailIDs(again), []int64{retry}) {
		t.Errorf("after the outcomes a claim took %v, %v; want only the retried row %d", emailIDs(again), err, retry)
	}
}

// An outcome settles a row that is still PENDING, and no more: a row that is SENT or FAILED is never moved again. A
// replica whose lease ran out can finish a send another replica already settled, and a late retry or failure must
// not turn a delivered email into a retry, nor a late "sent" turn a given-up row into SENT.
func TestOutboxOutcomesLeaveASettledRowAlone(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 2, "u")
	rows, err := s.ClaimDueEmails(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("claim = %v, %v", emailIDs(rows), err)
	}
	sent, failed := rows[0].ID, rows[1].ID
	if err := s.EmailSent(ctx, sent); err != nil {
		t.Fatal(err)
	}
	if err := s.EmailFailed(ctx, failed, "upstream returned 400"); err != nil {
		t.Fatal(err)
	}

	type outbox struct {
		status    string
		next      time.Time
		lastError sql.NullString
		sentAt    sql.NullTime
	}
	read := func(id int64) (o outbox) {
		if err := db.QueryRow(`SELECT status, next_attempt_at, last_error, sent_at FROM rw_email_outbox WHERE id = ?`, id).
			Scan(&o.status, &o.next, &o.lastError, &o.sentAt); err != nil {
			t.Fatal(err)
		}
		return o
	}
	sentBefore, failedBefore := read(sent), read(failed)

	// The late outcomes, every combination that does not match the row's state.
	later := time.Now().UTC().Add(time.Hour)
	for _, late := range []struct {
		name string
		run  func(id int64) error
		ids  []int64
	}{
		{"sent again", func(id int64) error { return s.EmailSent(ctx, id) }, []int64{sent, failed}},
		{"a late retry", func(id int64) error { return s.EmailRetry(ctx, id, later, "upstream returned 502") }, []int64{sent, failed}},
		{"a late failure", func(id int64) error { return s.EmailFailed(ctx, id, "upstream returned 502") }, []int64{sent}},
	} {
		for _, id := range late.ids {
			if err := late.run(id); err != nil {
				t.Fatalf("%s on row %d: %v", late.name, id, err)
			}
		}
	}
	if got := read(sent); got != sentBefore || got.status != "SENT" {
		t.Errorf("the SENT row = %+v, want it unchanged %+v", got, sentBefore)
	}
	if got := read(failed); got != failedBefore || got.status != "FAILED" {
		t.Errorf("the FAILED row = %+v, want it unchanged %+v", got, failedBefore)
	}
}

// ReleaseEmails hands back rows a run claimed and never tried: it returns the attempt the lease counted and makes
// the row due now, so the retry budget counts real sends only (a service that hangs must not use it up). It touches
// only a PENDING row with an attempt to return: a row settled meanwhile is not reopened, and a count never goes
// below zero.
func TestOutboxReleaseGivesBackTheAttempt(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 5, "u")
	ids := scalarIDs(t, db)
	// Row 1 already failed twice; the claim counts a third attempt.
	if _, err := db.Exec(`UPDATE rw_email_outbox SET attempts = 2 WHERE id = ?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimDueEmails(ctx)
	if err != nil || len(claimed) != 5 {
		t.Fatalf("claim = %v, %v", emailIDs(claimed), err)
	}
	if err := s.EmailSent(ctx, ids[2]); err != nil { // settled by the run before the hand-back
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET attempts = 0 WHERE id = ?`, ids[4]); err != nil { // nothing to give back
		t.Fatal(err)
	}

	if err := s.ReleaseEmails(ctx, []int64{ids[0], ids[1], ids[2], ids[4]}, claimed[0].LeasedUntil); err != nil { // ids[3] stays leased
		t.Fatal(err)
	}
	attempts := func(id int64) int { return scalar[int](t, db, `SELECT attempts FROM rw_email_outbox WHERE id = ?`, id) }
	for id, want := range map[int64]int{ids[0]: 0, ids[1]: 2, ids[2]: 1, ids[3]: 1, ids[4]: 0} {
		if got := attempts(id); got != want {
			t.Errorf("row %d: attempts %d, want %d", id, got, want)
		}
	}
	if st := scalar[string](t, db, `SELECT status FROM rw_email_outbox WHERE id = ?`, ids[2]); st != "SENT" {
		t.Errorf("the settled row is %s, want it left SENT", st)
	}

	// The handed-back rows are due again at once, with the tries made before: 0 and 2. The leased row is not.
	again, err := s.ClaimDueEmails(ctx)
	if err != nil || !slices.Equal(emailIDs(again), []int64{ids[0], ids[1]}) {
		t.Fatalf("next claim = %v, %v; want the two handed-back rows %v", emailIDs(again), err, []int64{ids[0], ids[1]})
	}
	if again[0].Attempts != 0 || again[1].Attempts != 2 {
		t.Errorf("attempts made before the next claim: %d and %d, want 0 and 2", again[0].Attempts, again[1].Attempts)
	}
}

// QueueEmail says whether it wrote a row: true for a new one, false while email is off, for an address the outbox
// cannot take and for a dedupe key already there (the same email asked for twice is one row, and the second is not
// "queued"). The job that logs a digest relies on it to log only a digest that was queued.
func TestQueueEmailReportsWhetherARowWasWritten(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)
	queue := func(to, dedupe string) bool {
		t.Helper()
		queued, err := s.QueueEmail(ctx, "claim_waiting", to, map[string]string{"claimNo": "RW-1"}, dedupe)
		if err != nil {
			t.Fatal(err)
		}
		return queued
	}
	if queue("lead@example.com", "claim_waiting:r-1") {
		t.Error("email off: reported a row written")
	}
	s.EnableEmail()
	if !queue("lead@example.com", "claim_waiting:r-1") {
		t.Error("a new email: reported nothing written")
	}
	if queue("lead@example.com", "claim_waiting:r-1") {
		t.Error("the same dedupe key again: reported a row written")
	}
	if queue("  ", "claim_waiting:r-2") || queue("not an address", "claim_waiting:r-3") {
		t.Error("an address the outbox cannot take: reported a row written")
	}
	if !queue("other@example.com", "claim_waiting:r-4") {
		t.Error("another new email: reported nothing written")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != 2 {
		t.Errorf("%d rows, want the 2 that were reported written", n)
	}
}

// A hand-back that arrives late must not touch a row another run has leased since. Run A leases two rows and goes
// quiet; its lease runs out, run B claims them (a second attempt counted), and A, which resumes while the database is
// reachable, hands its rows back. The rows are B's now: their attempt and their lease stay as B left them, where
// returning A's attempt gave B's back and made the row due at once, so it lost its backoff and its count ran one
// short. B's own hand-back, which holds the lease it took, still works.
func TestOutboxLateReleaseLeavesAnotherRunsRowAlone(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 2, "u")
	ids := scalarIDs(t, db)

	a, err := s.ClaimDueEmails(ctx)
	if err != nil || len(a) != 2 {
		t.Fatalf("run A's claim = %v, %v", emailIDs(a), err)
	}
	// A's lease runs out.
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00' WHERE status = 'PENDING'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // B's lease ends later than A's, as it does in life
	b, err := s.ClaimDueEmails(ctx)
	if err != nil || len(b) != 2 {
		t.Fatalf("run B's claim = %v, %v", emailIDs(b), err)
	}
	// B tries the first row, which fails and waits out its backoff; the second stays leased to B.
	retryAt := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
	if err := s.EmailRetry(ctx, ids[0], retryAt, "upstream returned 503"); err != nil {
		t.Fatal(err)
	}
	type row struct {
		attempts int
		next     string // next_attempt_at, to the microsecond
	}
	read := func(id int64) row {
		var r row
		var next time.Time
		if err := db.QueryRow(`SELECT attempts, next_attempt_at FROM rw_email_outbox WHERE id = ?`, id).Scan(&r.attempts, &next); err != nil {
			t.Fatal(err)
		}
		r.next = next.UTC().Format("15:04:05.000000")
		return r
	}
	before := []row{read(ids[0]), read(ids[1])}

	if err := s.ReleaseEmails(ctx, emailIDs(a), a[0].LeasedUntil); err != nil { // A, late
		t.Fatal(err)
	}
	for i, id := range ids {
		if got := read(id); got != before[i] {
			t.Errorf("row %d after A's late hand-back = %+v, want it as B left it, %+v", i, got, before[i])
		}
	}
	if due, err := s.ClaimDueEmails(ctx); err != nil || len(due) != 0 {
		t.Fatalf("a claim after A's late hand-back took %v (%v), want nothing: both rows are B's", emailIDs(due), err)
	}

	// B hands back the row it never tried: attempt returned, due at once.
	if err := s.ReleaseEmails(ctx, []int64{ids[1]}, b[0].LeasedUntil); err != nil {
		t.Fatal(err)
	}
	if got := scalar[int](t, db, `SELECT attempts FROM rw_email_outbox WHERE id = ?`, ids[1]); got != 1 {
		t.Errorf("attempts after B's own hand-back = %d, want 1", got)
	}
	if due, err := s.ClaimDueEmails(ctx); err != nil || !slices.Equal(emailIDs(due), []int64{ids[1]}) {
		t.Errorf("a claim after B's own hand-back took %v (%v), want row %d, due at once", emailIDs(due), err, ids[1])
	}
}

// While email is off (a store that was never told to queue) QueueEmail writes nothing: no backlog can build up for
// the day email is switched on (plan's call 21).
func TestEnqueueOffWritesNothing(t *testing.T) {
	db := testdb.Open(t)
	s := repository.New(db)
	if _, err := s.QueueEmail(context.Background(), "claim_waiting", "lead@example.com", map[string]string{"claimNo": "RW-1"}, "claim_waiting:c-1"); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != 0 {
		t.Fatalf("a store with email off wrote %d rows", n)
	}
	s.EnableEmail()
	if _, err := s.QueueEmail(context.Background(), "claim_waiting", "lead@example.com", map[string]string{"claimNo": "RW-1"}, "claim_waiting:c-1"); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != 1 {
		t.Fatalf("after EnableEmail: %d rows, want 1", n)
	}
}

// The table's own rules: a negative attempt count is refused, and so is a capital in the address (also checked for
// every email column by TestStoredEmailsAreLowerCase); one dedupe key is one row.
func TestOutboxTableRules(t *testing.T) {
	db := testdb.Open(t)
	insert := `INSERT INTO rw_email_outbox (template, to_email, payload_json, dedupe_key, attempts) VALUES (?, ?, '{}', ?, ?)`
	// In order: the last case needs the first row to be there.
	for _, tc := range []struct {
		name, to, key string
		attempts      int
		refused       string // the constraint or key, "" = accepted
	}{
		{"a plain row", "a@example.com", "k-1", 0, ""},
		{"negative attempts", "a@example.com", "k-2", -1, "ck_email_outbox_attempts"},
		{"a capital", "A@example.com", "k-3", 0, "ck_email_outbox_to_email_lower"},
		{"the same dedupe key", "b@example.com", "k-1", 0, "uq_email_outbox_dedupe"},
	} {
		_, err := db.Exec(insert, "claim_waiting", tc.to, tc.key, tc.attempts)
		var me *mysql.MySQLError
		switch {
		case tc.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.refused != "" && (!errors.As(err, &me) || !strings.Contains(me.Message, tc.refused)):
			t.Errorf("%s: %v, want a violation of %s", tc.name, err, tc.refused)
		}
	}
}

// A claim takes the rows whose turn came first: by next_attempt_at, then by id, the order of idx_email_outbox_due
// (status, next_attempt_at). A row retried earlier than a newer one, with the higher id, is not behind it.
func TestOutboxClaimOrdersByDueTimeThenID(t *testing.T) {
	db, s := openOutbox(t)
	queueDue(t, db, s, 4, "u") // ids a < b < c < d, all due at the same instant
	ids := scalarIDs(t, db)
	for id, at := range map[int64]string{ids[0]: "2020-01-03 00:00:00", ids[1]: "2020-01-04 00:00:00", ids[2]: "2020-01-01 00:00:00", ids[3]: "2020-01-03 00:00:00"} {
		if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = ? WHERE id = ?`, at, id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ClaimDueEmails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ids[2], ids[0], ids[3], ids[1]}; !slices.Equal(emailIDs(got), want) {
		t.Fatalf("claimed %v, want %v: by next_attempt_at, then id", emailIDs(got), want)
	}
}

// scalarIDs is every outbox id, ascending.
func scalarIDs(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM rw_email_outbox ORDER BY id`)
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
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// DeleteSettledEmails removes SENT and FAILED rows created before the cutoff, oldest first, up to the limit, and
// says how many it removed. A PENDING row is not its to touch, however old (DeleteUnsentEmails' is), nor is a
// settled row from after the cutoff.
func TestDeleteSettledEmails(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 7, "u")
	ids := scalarIDs(t, db)
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	old, recent := cutoff.Add(-24*time.Hour), cutoff.Add(24*time.Hour)
	for i, tc := range []struct {
		status  string
		created time.Time
	}{
		{"SENT", old}, {"FAILED", old}, {"PENDING", old}, {"SENT", recent}, {"FAILED", recent}, {"SENT", old}, {"FAILED", old},
	} {
		if _, err := db.Exec(`UPDATE rw_email_outbox SET status = ?, created_at = ? WHERE id = ?`, tc.status, tc.created, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	remaining := func() []int64 { return scalarIDs(t, db) }

	// Four old settled rows (ids 0, 1, 5, 6); a batch of 3 takes the three oldest.
	n, err := s.DeleteSettledEmails(ctx, cutoff, 3)
	if err != nil || n != 3 {
		t.Fatalf("first batch: %d, %v; want 3", n, err)
	}
	if want := []int64{ids[2], ids[3], ids[4], ids[6]}; !slices.Equal(remaining(), want) {
		t.Fatalf("after a batch of 3: %v, want %v (the oldest three settled rows gone)", remaining(), want)
	}
	n, err = s.DeleteSettledEmails(ctx, cutoff, 500)
	if err != nil || n != 1 {
		t.Fatalf("second batch: %d, %v; want the last old settled row", n, err)
	}
	// What is left: the old PENDING row and the two settled rows from after the cutoff.
	if want := []int64{ids[2], ids[3], ids[4]}; !slices.Equal(remaining(), want) {
		t.Fatalf("left %v, want %v: PENDING and recent rows stay", remaining(), want)
	}
	if n, err := s.DeleteSettledEmails(ctx, cutoff, 500); err != nil || n != 0 {
		t.Fatalf("third batch: %d, %v; want 0", n, err)
	}
}

// DeleteUnsentEmails removes PENDING rows created before the cutoff, oldest first, up to the limit, and says how
// many it removed (TM-11). A settled row is not its to touch, however old, nor is a PENDING row from after the
// cutoff, and a row a sender holds the lease of goes like any other: the sender's outcome then changes nothing.
func TestDeleteUnsentEmails(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 6, "u")
	ids := scalarIDs(t, db)
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)
	old, recent := cutoff.Add(-24*time.Hour), cutoff.Add(24*time.Hour)
	for i, tc := range []struct {
		status  string
		created time.Time
	}{
		{"PENDING", old}, {"SENT", old}, {"FAILED", old}, {"PENDING", recent}, {"PENDING", old}, {"PENDING", old},
	} {
		if _, err := db.Exec(`UPDATE rw_email_outbox SET status = ?, created_at = ? WHERE id = ?`, tc.status, tc.created, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	// The last one is leased by a sender right now.
	if _, err := db.Exec(`UPDATE rw_email_outbox SET attempts = 1, next_attempt_at = ? WHERE id = ?`, time.Now().UTC().Add(5*time.Minute), ids[5]); err != nil {
		t.Fatal(err)
	}
	remaining := func() []int64 { return scalarIDs(t, db) }

	// Three old PENDING rows (ids 0, 4, 5); a batch of 2 takes the two oldest.
	n, err := s.DeleteUnsentEmails(ctx, cutoff, 2)
	if err != nil || n != 2 {
		t.Fatalf("first batch: %d, %v; want 2", n, err)
	}
	if want := []int64{ids[1], ids[2], ids[3], ids[5]}; !slices.Equal(remaining(), want) {
		t.Fatalf("after a batch of 2: %v, want %v (the oldest two unsent rows gone)", remaining(), want)
	}
	n, err = s.DeleteUnsentEmails(ctx, cutoff, 500)
	if err != nil || n != 1 {
		t.Fatalf("second batch: %d, %v; want the leased old row", n, err)
	}
	// What is left: the two old settled rows and the PENDING row from after the cutoff.
	if want := []int64{ids[1], ids[2], ids[3]}; !slices.Equal(remaining(), want) {
		t.Fatalf("left %v, want %v: settled and recent rows stay", remaining(), want)
	}
	// The sender that held the deleted row marks it SENT: no row changes.
	if err := s.EmailSent(ctx, ids[5]); err != nil {
		t.Fatalf("marking a deleted row: %v", err)
	}
	if want := []int64{ids[1], ids[2], ids[3]}; !slices.Equal(remaining(), want) {
		t.Fatalf("after the late mark: %v, want %v", remaining(), want)
	}
	if n, err := s.DeleteUnsentEmails(ctx, cutoff, 500); err != nil || n != 0 {
		t.Fatalf("third batch: %d, %v; want 0", n, err)
	}
}

// A due row queued more than 30 days ago is stale: the claim never takes it, so it is never sent, and it stays
// PENDING with no attempt counted until the retention deletes it (security review TM-11). A row a little younger
// than that is claimed as usual.
func TestClaimSkipsStaleEmails(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	queueDue(t, db, s, 3, "s")
	ids := scalarIDs(t, db)
	maxAge := time.Now().UTC().Add(-repository.OutboxMaxAge)
	for i, created := range []time.Time{maxAge.Add(-time.Hour), maxAge.Add(time.Hour), time.Now().UTC()} {
		if _, err := db.Exec(`UPDATE rw_email_outbox SET created_at = ? WHERE id = ?`, created, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ClaimDueEmails(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ids[1], ids[2]}; !slices.Equal(emailIDs(got), want) {
		t.Fatalf("claimed %v, want %v: the row older than %v is stale", emailIDs(got), want, repository.OutboxMaxAge)
	}
	var attempts int
	var status string
	if err := db.QueryRow(`SELECT attempts, status FROM rw_email_outbox WHERE id = ?`, ids[0]).Scan(&attempts, &status); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || status != "PENDING" {
		t.Fatalf("stale row: attempts %d, status %s; want 0 and PENDING, untouched", attempts, status)
	}
	if again, err := s.ClaimDueEmails(ctx); err != nil || len(again) != 0 {
		t.Fatalf("second claim = %v, %v; want nothing: the stale row is never taken", emailIDs(again), err)
	}
}

// An email can be copied (CC) to other addresses. They are stored trimmed and lower-cased, one row each, without
// blanks, repeats, the recipient itself or an address the outbox cannot take, and the claim hands them to the sender
// with the email, in address order. An email without copies has none; a replay of the dedupe key adds none; nothing
// is written while email is off; and the copies go with their email when the retention deletes it.
func TestOutboxCopies(t *testing.T) {
	db, s := openOutbox(t)
	ctx := context.Background()
	cc := []string{" People-Ops@Example.com ", "", "people-ops@example.com", "YOU@example.com", "not an address", "audit@example.com"}
	queued, err := s.QueueEmailWithCC(ctx, "evidence_deleted", "you@example.com", cc, map[string]string{"claimNo": "RW-0012"}, "evidence_deleted:c-1")
	if err != nil || !queued {
		t.Fatalf("queued %v, %v; want a row", queued, err)
	}
	if queued, err := s.QueueEmailWithCC(ctx, "evidence_deleted", "you@example.com", []string{"late@example.com"}, map[string]string{}, "evidence_deleted:c-1"); err != nil || queued {
		t.Fatalf("a replay of the dedupe key: queued %v, %v; want nothing", queued, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 2 {
		t.Fatalf("%d copies stored, want 2 (people-ops and audit, once each)", n)
	}
	if _, err := s.QueueEmail(ctx, "claim_waiting", "lead@example.com", map[string]string{"claimNo": "RW-0013"}, "claim_waiting:c-2"); err != nil {
		t.Fatal(err)
	}
	if queued, err := s.QueueEmailWithCC(ctx, "evidence_deleted", "other@example.com", []string{"", "  "}, map[string]string{}, "evidence_deleted:c-3"); err != nil || !queued {
		t.Fatalf("an email whose copies are all blank: queued %v, %v; want the email", queued, err)
	}
	if _, err := db.Exec(`UPDATE rw_email_outbox SET next_attempt_at = '2000-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}

	rows, err := s.ClaimDueEmails(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("claimed %d rows, %v; want 3", len(rows), err)
	}
	byTo := map[string]repository.OutboxEmail{}
	for _, r := range rows {
		byTo[r.To] = r
	}
	if got := byTo["you@example.com"].CC; !slices.Equal(got, []string{"audit@example.com", "people-ops@example.com"}) {
		t.Errorf("copies of the evidence_deleted email = %q, want audit@example.com and people-ops@example.com", got)
	}
	if got := byTo["lead@example.com"].CC; got != nil {
		t.Errorf("copies of an email queued without any = %q, want none", got)
	}
	if got := byTo["other@example.com"].CC; got != nil {
		t.Errorf("copies of an email whose copies were all blank = %q, want none", got)
	}

	off := repository.New(db)
	if queued, err := off.QueueEmailWithCC(ctx, "evidence_deleted", "you@example.com", []string{"people-ops@example.com"}, map[string]string{}, "evidence_deleted:c-4"); err != nil || queued {
		t.Fatalf("email off: queued %v, %v; want nothing", queued, err)
	}

	if _, err := db.Exec(`UPDATE rw_email_outbox SET status = 'SENT', created_at = '2000-01-01 00:00:00'`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteSettledEmails(ctx, time.Now().UTC().Add(-repository.OutboxMaxAge), 500); err != nil || n != 3 {
		t.Fatalf("retention deleted %d, %v; want the 3 emails", n, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 0 {
		t.Fatalf("%d copies left after the retention deleted their emails, want none", n)
	}
}
