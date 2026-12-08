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
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// The statement the README gives for queueing the FAILED emails of an outage again (the "After a long email outage"
// paragraph) is run as it is written there, so it cannot drift from the table. It picks a FAILED row by its last
// attempt, not by when it was queued: an email queued just before the outage can use its six tries up during it. A
// FAILED row keeps in next_attempt_at the end of the lease its last attempt took (five minutes after the attempt
// began), so the statement picks the rows whose last attempt was at the start of the outage or later. It leaves a row
// that failed earlier, a render failure, a row skipped because its claim was no longer waiting, a SENT row and a
// PENDING row as they are. A row it queues again has the full retry budget and is due now.
func TestReadmeRedriveStatement(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```sql\n(UPDATE rw_email_outbox.*?)```").FindSubmatch(readme)
	if m == nil {
		t.Fatal("README.md has no sql block that starts with UPDATE rw_email_outbox")
	}
	redrive := string(m[1])
	if !strings.Contains(redrive, "'2026-12-10 00:00:00'") {
		t.Fatalf("the README's statement does not name the outage start the test uses, 2026-12-10 00:00:00:\n%s", redrive)
	}

	db, s := openOutbox(t)
	queueDue(t, db, s, 11, "u")
	ids := scalarIDs(t, db)
	// The outage began at 2026-12-10 00:00:00 UTC. next is next_attempt_at, the end of the lease of the last attempt.
	rows := []struct {
		name, status, lastError, created, next string
		attempts                               int
		redriven                               bool
	}{
		{"queued and failed during it", "FAILED", "upstream returned 502", "2026-12-11 08:00:00", "2026-12-11 08:05:00", 6, true},
		{"first attempt in its first second", "FAILED", "dial tcp: connection refused", "2026-12-10 00:00:00", "2026-12-10 00:05:00", 6, true},
		{"queued before it, failed during it", "FAILED", "upstream returned 502", "2026-12-09 23:30:00", "2026-12-10 06:10:00", 6, true},
		{"queued long before it, failed during it", "FAILED", "upstream returned 502", "2026-11-20 09:00:00", "2026-12-10 14:35:00", 6, true},
		{"last attempt just before it, inside the lease", "FAILED", "upstream returned 502", "2026-12-09 20:00:00", "2026-12-10 00:03:00", 6, true},
		{"failed before it", "FAILED", "upstream returned 502", "2026-12-09 12:00:00", "2026-12-09 23:59:59", 6, false},
		{"queued before it, failed long before it", "FAILED", "upstream returned 502", "2026-12-01 00:00:00", "2026-12-04 15:00:00", 6, false},
		{"render failure during it", "FAILED", "render: unknown template", "2026-12-11 09:00:00", "2026-12-11 09:05:00", 1, false},
		{"skipped, its claim no longer waiting", "FAILED", repository.StaleWaitingReason, "2026-12-11 08:00:00", "2026-12-11 08:05:00", 1, false},
		{"delivered", "SENT", "", "2026-12-11 08:00:00", "2026-12-11 08:05:00", 1, false},
		{"still being retried", "PENDING", "upstream returned 502", "2026-12-11 08:00:00", "2026-12-11 08:05:00", 2, false},
	}
	for i, r := range rows {
		var lastError any
		if r.lastError != "" {
			lastError = r.lastError
		}
		if _, err := db.Exec(`UPDATE rw_email_outbox SET status = ?, last_error = ?, created_at = ?, attempts = ?,
			next_attempt_at = ? WHERE id = ?`, r.status, lastError, r.created, r.attempts, r.next, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(redrive); err != nil {
		t.Fatalf("the README's statement: %v\n%s", err, redrive)
	}
	for i, r := range rows {
		var status string
		var attempts int
		var next time.Time
		var due bool
		if err := db.QueryRow(`SELECT status, attempts, next_attempt_at, next_attempt_at <= UTC_TIMESTAMP(6) FROM rw_email_outbox WHERE id = ?`, ids[i]).
			Scan(&status, &attempts, &next, &due); err != nil {
			t.Fatal(err)
		}
		if r.redriven && (status != "PENDING" || attempts != 0 || !due) {
			t.Errorf("%s: now %s with %d attempts, due %v; want PENDING, 0 attempts, due now", r.name, status, attempts, due)
		}
		if !r.redriven && (status != r.status || attempts != r.attempts || next.Format(time.DateTime) != r.next) {
			t.Errorf("%s: now %s with %d attempts, next %s; want it left as it was (%s, %d, %s)", r.name, status, attempts, next.Format(time.DateTime), r.status, r.attempts, r.next)
		}
	}
	// The reason stays as the trace of what went wrong.
	if got := scalar[string](t, db, `SELECT last_error FROM rw_email_outbox WHERE id = ?`, ids[2]); got != "upstream returned 502" {
		t.Errorf("last_error = %q, want it kept", got)
	}
}
