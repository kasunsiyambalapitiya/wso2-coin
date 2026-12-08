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
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// The statement the README gives for queueing the FAILED emails of an outage again (the "After a long email outage"
// paragraph) is run as it is written there, so it cannot drift from the table. It touches only FAILED rows created
// since the outage began and not failed by a render problem or skipped because its claim was no longer waiting: a SENT row, a PENDING row, an earlier FAILED row and a
// render failure stay as they are. A row it queues again has the full retry budget and is due now.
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

	db, s := openOutbox(t)
	queueDue(t, db, s, 7, "u")
	ids := scalarIDs(t, db)
	rows := []struct {
		status, lastError, created string
		attempts                   int
		redriven                   bool
	}{
		{"FAILED", "upstream returned 502", "2026-12-11 08:00:00", 6, true},        // during the outage
		{"FAILED", "dial tcp: connection refused", "2026-12-10 00:00:00", 6, true}, // the first second of it
		{"FAILED", "render: unknown template", "2026-12-11 09:00:00", 1, false},    // would fail again
		{"FAILED", "upstream returned 502", "2026-12-09 23:59:59", 6, false},       // before it
		{"SENT", "", "2026-12-11 08:00:00", 1, false},                              // delivered
		{"PENDING", "upstream returned 502", "2026-12-11 08:00:00", 2, false},      // still being retried
		{"FAILED", repository.StaleWaitingReason, "2026-12-11 08:00:00", 1, false}, // its claim was no longer waiting
	}
	for i, r := range rows {
		var lastError any
		if r.lastError != "" {
			lastError = r.lastError
		}
		if _, err := db.Exec(`UPDATE rw_email_outbox SET status = ?, last_error = ?, created_at = ?, attempts = ?,
			next_attempt_at = '2040-01-01 00:00:00' WHERE id = ?`, r.status, lastError, r.created, r.attempts, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(redrive); err != nil {
		t.Fatalf("the README's statement: %v\n%s", err, redrive)
	}
	for i, r := range rows {
		var status string
		var attempts int
		var due bool
		if err := db.QueryRow(`SELECT status, attempts, next_attempt_at <= UTC_TIMESTAMP(6) FROM rw_email_outbox WHERE id = ?`, ids[i]).
			Scan(&status, &attempts, &due); err != nil {
			t.Fatal(err)
		}
		if r.redriven && (status != "PENDING" || attempts != 0 || !due) {
			t.Errorf("row %d (%s, %s): now %s with %d attempts, due %v; want PENDING, 0 attempts, due now", i, r.status, r.created, status, attempts, due)
		}
		if !r.redriven && (status != r.status || attempts != r.attempts || due) {
			t.Errorf("row %d (%s, %s): now %s with %d attempts, due %v; want it left as it was (%s, %d, not due)", i, r.status, r.created, status, attempts, due, r.status, r.attempts)
		}
	}
	// The reason stays as the trace of what went wrong.
	if got := scalar[string](t, db, `SELECT last_error FROM rw_email_outbox WHERE id = ?`, ids[0]); got != "upstream returned 502" {
		t.Errorf("last_error = %q, want it kept", got)
	}
}
