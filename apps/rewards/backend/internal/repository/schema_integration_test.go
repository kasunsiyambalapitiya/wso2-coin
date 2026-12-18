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
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// errCheckViolated is MySQL's ER_CHECK_CONSTRAINT_VIOLATED.
const errCheckViolated = 3819

// A Lead or Organizer claim must name who decides it, and an Organizer claim the organizer the employee named:
// either one missing would leave the claim in nobody's queue. Other kinds need neither.
func TestClaimsNameTheirApprover(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, kind            string
		approver, organizer any
		refusedBy           string // "" = accepted
	}{
		{"c-lead", "LEAD", "lead@wso2.com", nil, ""},
		{"c-lead-nobody", "LEAD", nil, nil, "ck_claims_approver_named"},
		{"c-organizer", "ORGANIZER", "org@wso2.com", "org@wso2.com", ""},
		{"c-organizer-no-approver", "ORGANIZER", nil, "org@wso2.com", "ck_claims_approver_named"},
		{"c-organizer-not-named", "ORGANIZER", "org@wso2.com", nil, "ck_claims_organizer_named"},
		{"c-people-ops", "PEOPLE_OPS", nil, nil, ""},
		{"c-fallback", "PEOPLE_OPS", nil, "org@wso2.com", ""}, // an organizer named, but People Operations decides
	} {
		_, err := db.Exec(`INSERT INTO rw_claims (id, user_email, user_id, client_request_id, activity_id, activity_name,
			category_name, subcategory_name, coins, approver_kind, approver_email, organizer_email, date_completed, note,
			wallet_address, status)
			VALUES (?, 'you@wso2.com', 'u-1', ?, 'act', 'Act', 'Cat', 'Sub', 5, ?, ?, ?, '2027-03-02', 'n', '0xabc', 'WAITING')`,
			tc.id, tc.id, tc.kind, tc.approver, tc.organizer)
		switch {
		case tc.refusedBy == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.id, err)
		case tc.refusedBy != "" && (err == nil || !strings.Contains(err.Error(), tc.refusedBy)):
			t.Errorf("%s: %v, want a violation of %s", tc.id, err, tc.refusedBy)
		}
	}
}

// A claim has a decision time exactly when it is decided: APPROVED and REJECTED carry decided_at, WAITING and
// WITHDRAWN do not. Each state is tried with and without it; a mismatch is refused with MySQL error 3819.
func TestDecidedClaimsHaveDecisionTime(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status    string
		decidedAt any
		refused   bool
	}{
		{"WAITING", nil, false},
		{"WAITING", "2027-03-03 10:00:00", true},
		{"WITHDRAWN", nil, false},
		{"WITHDRAWN", "2027-03-03 10:00:00", true},
		{"APPROVED", "2027-03-03 10:00:00", false},
		{"APPROVED", nil, true},
		{"REJECTED", "2027-03-03 10:00:00", false},
		{"REJECTED", nil, true},
	} {
		label := tc.status + " without decided_at"
		if tc.decidedAt != nil {
			label = tc.status + " with decided_at"
		}
		id := strings.ToLower(strings.ReplaceAll(label, " ", "-"))
		_, err := db.Exec(`INSERT INTO rw_claims (id, user_email, user_id, client_request_id, activity_id, activity_name,
			category_name, subcategory_name, coins, approver_kind, date_completed, note, wallet_address, status, decided_at)
			VALUES (?, 'you@wso2.com', 'u-1', ?, 'act', 'Act', 'Cat', 'Sub', 5, 'PEOPLE_OPS', '2027-03-02', 'n', '0xabc', ?, ?)`,
			id, id, tc.status, tc.decidedAt)
		var me *mysql.MySQLError
		switch {
		case !tc.refused && err != nil:
			t.Errorf("%s: refused: %v", label, err)
		case tc.refused && (!errors.As(err, &me) || me.Number != errCheckViolated || !strings.Contains(me.Message, "'ck_claims_decided'")):
			t.Errorf("%s: %v, want error %d for ck_claims_decided", label, err, errCheckViolated)
		}
	}

	// The same rule holds for a state change: a decision that leaves decided_at NULL, and a withdrawal that
	// sets it, are both refused; a decision that sets it is accepted.
	for _, tc := range []struct {
		name    string
		update  string
		refused bool
	}{
		{"decide without a time", `UPDATE rw_claims SET status = 'APPROVED' WHERE id = 'waiting-without-decided_at'`, true},
		{"withdraw with a time", `UPDATE rw_claims SET status = 'WITHDRAWN', decided_at = UTC_TIMESTAMP(6) WHERE id = 'waiting-without-decided_at'`, true},
		{"decide with a time", `UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6) WHERE id = 'waiting-without-decided_at'`, false},
	} {
		_, err := db.Exec(tc.update)
		var me *mysql.MySQLError
		switch {
		case !tc.refused && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.refused && (!errors.As(err, &me) || me.Number != errCheckViolated || !strings.Contains(me.Message, "'ck_claims_decided'")):
			t.Errorf("%s: %v, want error %d for ck_claims_decided", tc.name, err, errCheckViolated)
		}
	}
}

// Every stored email is lower-cased: the columns compare byte for byte and the signed-in email is lower-cased, so a
// capital would hide the row from its owner or approver. The columns come from information_schema (every *_email),
// so a column a later migration adds is held to the same rule and to the constraint name ck_<table>_<column>_lower.
// Each table gets one valid row; each column is then set to a capitalised address, which must be refused, and to a
// lower-case one, which must not.
func TestStoredEmailsAreLowerCase(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	if err := insertClaim(db, "c-1", "you@wso2.com", "c-1", "n"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO rw_claim_events (claim_id, type, actor_email) VALUES ('c-1', 'SUBMITTED', 'you@wso2.com')`,
		`INSERT INTO rw_claim_quota (user_email, activity_id, year, used) VALUES ('you@wso2.com', 'act', 2027, 1)`,
		`INSERT INTO rw_claim_event_keys (user_email, event_group, event_key, year, claim_id)
			VALUES ('you@wso2.com', 'hackathon', 'key', 2027, 'c-1')`,
		`INSERT INTO rw_evidence_files (id, owner_email, blob_path, file_name, content_type, size_bytes)
			VALUES ('e-1', 'you@wso2.com', 'blob/e-1', 'f.pdf', 'application/pdf', 10)`,
		`INSERT INTO rw_email_outbox (template, to_email, payload_json, dedupe_key)
			VALUES ('claim_waiting', 'you@example.com', '{}', 'claim_waiting:c-1')`,
		`INSERT INTO rw_email_outbox_cc (outbox_id, cc_email)
			SELECT id, 'people-ops@example.com' FROM rw_email_outbox WHERE dedupe_key = 'claim_waiting:c-1'`,
		`INSERT INTO rw_catalog_audit (entity_type, entity_id, action, actor_email, after_json)
			VALUES ('ACTIVITY', 'act', 'created', 'you@example.com', '{}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	rows, err := db.Query(`SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = DATABASE() AND column_name LIKE '%\_email' ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type column struct{ table, name string }
	var cols []column
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.table, &c.name); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Eight at milestone 1, the outbox's to_email, the catalog audit's actor_email and the outbox copies' cc_email; a
	// lower bound keeps a query that matches nothing from passing.
	if len(cols) < 11 {
		t.Fatalf("found %d email columns, want at least 11", len(cols))
	}

	for _, c := range cols {
		// The names come from information_schema, not from input.
		if n := scalar[int](t, db, "SELECT COUNT(*) FROM `"+c.table+"`"); n == 0 {
			t.Errorf("%s has no row to test %s on; add one above", c.table, c.name)
			continue
		}
		want := "ck_" + strings.TrimPrefix(c.table, "rw_") + "_" + c.name + "_lower"
		_, err := db.Exec("UPDATE `" + c.table + "` SET `" + c.name + "` = 'You@wso2.com'")
		var me *mysql.MySQLError
		if !errors.As(err, &me) || me.Number != errCheckViolated || !strings.Contains(me.Message, "'"+want+"'") {
			t.Errorf("%s.%s = 'You@wso2.com': %v, want a violation of %s", c.table, c.name, err, want)
		}
		if _, err := db.Exec("UPDATE `" + c.table + "` SET `" + c.name + "` = 'you@wso2.com'"); err != nil {
			t.Errorf("%s.%s = 'you@wso2.com' was refused: %v", c.table, c.name, err)
		}
	}
}

// The milestone 2 approver queues read waiting claims by approver, by status and kind, and an approver's own
// decisions; each has an index from the start, so no queue scans rw_claims.
func TestApproverQueueIndexes(t *testing.T) {
	db := testdb.Open(t)
	for index, want := range map[string]string{
		"idx_claims_approver_status_created":  "approver_email,status,created_at",
		"idx_claims_organizer_status_created": "organizer_email,status,created_at",
		"idx_claims_status_kind_created":      "status,approver_kind,created_at",
		"idx_claims_decided_by_decided":       "decided_by_email,decided_at",
	} {
		var cols *string
		if err := db.QueryRow(`SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = 'rw_claims' AND index_name = ? AND non_unique = 1`, index).Scan(&cols); err != nil {
			t.Fatal(err)
		}
		if cols == nil || *cols != want {
			got := "<missing>"
			if cols != nil {
				got = *cols
			}
			t.Errorf("index %s covers %s, want %s", index, got, want)
		}
	}
}

// The catalog audit's slug and action compare byte for byte (ascii_bin, as every id does), its actor's email like
// every stored email, and it has no foreign key: a row outlives the item it describes. Its one secondary index
// serves an item's version and history; the list of every change is by id (the primary key), so there is no index on
// the time.
func TestCatalogAuditTable(t *testing.T) {
	db := testdb.Open(t)
	for column, want := range map[string]string{"entity_id": "ascii_bin", "action": "ascii_bin", "actor_email": "utf8mb4_0900_bin"} {
		got := scalar[string](t, db, `SELECT collation_name FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = 'rw_catalog_audit' AND column_name = ?`, column)
		if got != want {
			t.Errorf("rw_catalog_audit.%s is %s, want %s", column, got, want)
		}
	}
	if got := scalar[string](t, db, `SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = 'rw_catalog_audit' AND index_name = 'idx_catalog_audit_entity' AND non_unique = 1`); got != "entity_type,entity_id,id" {
		t.Errorf("index idx_catalog_audit_entity covers %s, want entity_type,entity_id,id", got)
	}
	if n := scalar[int](t, db, `SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = 'rw_catalog_audit'`); n != 2 {
		t.Errorf("rw_catalog_audit has %d indexes, want the primary key and idx_catalog_audit_entity only", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM information_schema.table_constraints
		WHERE table_schema = DATABASE() AND table_name = 'rw_catalog_audit' AND constraint_type = 'FOREIGN KEY'`); n != 0 {
		t.Errorf("rw_catalog_audit has %d foreign keys, want none", n)
	}
	// An action or slug that differs only by case is another one.
	for _, id := range []string{"act", "Act"} {
		if _, err := db.Exec(`INSERT INTO rw_catalog_audit (entity_type, entity_id, action, actor_email, after_json) VALUES ('ACTIVITY', ?, 'created', 'a@example.com', '{}')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit WHERE entity_type = 'ACTIVITY' AND entity_id = 'act'`); n != 1 {
		t.Errorf("entity_id = 'act' matched %d rows, want 1: the id is not compared byte for byte", n)
	}
}

// An audit row names one of the seven actions the code writes, and carries the JSON the action implies: a create has
// no before and every other action has one, a delete has no after and every other action has one. Each case is a row
// that breaks one rule or none; the accepted ones are the shapes the writes produce, the refused ones name the
// constraint (MySQL error 3819). Action is compared byte for byte, so a capital is another word.
func TestCatalogAuditActionAndJSONChecks(t *testing.T) {
	db := testdb.Open(t)
	const doc = `{"name": "x"}`
	var null any
	for _, tc := range []struct {
		action        string
		before, after any
		refusedBy     string // "" = accepted
	}{
		{"created", null, doc, ""},
		{"updated", doc, doc, ""},
		{"moved_up", doc, doc, ""},
		{"moved_down", doc, doc, ""},
		{"retired", doc, doc, ""},
		{"restored", doc, doc, ""},
		{"deleted", doc, null, ""},

		{"renamed", doc, doc, "ck_catalog_audit_action"},
		{"Updated", doc, doc, "ck_catalog_audit_action"},
		{"", doc, doc, "ck_catalog_audit_action"},

		{"created", doc, doc, "ck_catalog_audit_before_json"}, // a create has no before
		{"created", null, null, "ck_catalog_audit_after_json"},
		{"updated", null, doc, "ck_catalog_audit_before_json"},
		{"moved_up", null, doc, "ck_catalog_audit_before_json"},
		{"moved_down", null, doc, "ck_catalog_audit_before_json"},
		{"retired", null, doc, "ck_catalog_audit_before_json"},
		{"restored", null, doc, "ck_catalog_audit_before_json"},
		{"deleted", null, null, "ck_catalog_audit_before_json"},
		{"updated", doc, null, "ck_catalog_audit_after_json"},
		{"moved_up", doc, null, "ck_catalog_audit_after_json"},
		{"moved_down", doc, null, "ck_catalog_audit_after_json"},
		{"retired", doc, null, "ck_catalog_audit_after_json"},
		{"restored", doc, null, "ck_catalog_audit_after_json"},
		{"deleted", doc, doc, "ck_catalog_audit_after_json"}, // a delete has no after
	} {
		_, err := db.Exec(`INSERT INTO rw_catalog_audit (entity_type, entity_id, action, actor_email, before_json, after_json)
			VALUES ('ACTIVITY', 'act', ?, 'a@example.com', ?, ?)`, tc.action, tc.before, tc.after)
		label := fmt.Sprintf("%q with before %v, after %v", tc.action, tc.before != nil, tc.after != nil)
		var me *mysql.MySQLError
		switch {
		case tc.refusedBy == "" && err != nil:
			t.Errorf("%s: refused: %v", label, err)
		case tc.refusedBy != "" && (!errors.As(err, &me) || me.Number != errCheckViolated || !strings.Contains(me.Message, "'"+tc.refusedBy+"'")):
			t.Errorf("%s: %v, want error %d for %s", label, err, errCheckViolated, tc.refusedBy)
		}
	}

	// The same rules hold for a change to a row that is there (an audit row is never updated, but the table must not
	// allow it to stray either).
	for _, update := range []string{
		`UPDATE rw_catalog_audit SET action = 'renamed' WHERE action = 'updated'`,
		`UPDATE rw_catalog_audit SET before_json = NULL WHERE action = 'updated'`,
		`UPDATE rw_catalog_audit SET after_json = NULL WHERE action = 'updated'`,
	} {
		if _, err := db.Exec(update); err == nil {
			t.Errorf("%s was accepted", update)
		}
	}
}

// The two tables of evidence retention (0006): a claim has at most one deletion row, and only a claim that exists has
// one; an email's copies (CC) belong to an outbox row that exists, one row per address, and go with it.
func TestEvidenceRetentionTables(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	if err := insertClaim(db, "c-1", "you@example.com", "c-1", "n"); err != nil {
		t.Fatal(err)
	}
	var me *mysql.MySQLError
	if _, err := db.Exec(`INSERT INTO rw_claim_evidence_deletions (claim_id, deleted_at) VALUES ('c-1', UTC_TIMESTAMP(6))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rw_claim_evidence_deletions (claim_id, deleted_at) VALUES ('c-1', UTC_TIMESTAMP(6))`); !errors.As(err, &me) || me.Number != 1062 {
		t.Errorf("a second deletion row for one claim: %v, want a duplicate entry", err)
	}
	if _, err := db.Exec(`INSERT INTO rw_claim_evidence_deletions (claim_id, deleted_at) VALUES ('no-such-claim', UTC_TIMESTAMP(6))`); !errors.As(err, &me) || me.Number != 1452 ||
		!strings.Contains(me.Message, "fk_claim_evidence_deletions_claim") {
		t.Errorf("a deletion row for no claim: %v, want fk_claim_evidence_deletions_claim refused", err)
	}

	if _, err := db.Exec(`INSERT INTO rw_email_outbox (template, to_email, payload_json, dedupe_key)
		VALUES ('evidence_deleted', 'you@example.com', '{}', 'evidence_deleted:c-1')`); err != nil {
		t.Fatal(err)
	}
	id := scalar[int64](t, db, `SELECT id FROM rw_email_outbox WHERE dedupe_key = 'evidence_deleted:c-1'`)
	if _, err := db.Exec(`INSERT INTO rw_email_outbox_cc (outbox_id, cc_email) VALUES (?, 'people-ops@example.com'), (?, 'other@example.com')`, id, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rw_email_outbox_cc (outbox_id, cc_email) VALUES (?, 'people-ops@example.com')`, id); !errors.As(err, &me) || me.Number != 1062 {
		t.Errorf("one address twice on one email: %v, want a duplicate entry", err)
	}
	if _, err := db.Exec(`INSERT INTO rw_email_outbox_cc (outbox_id, cc_email) VALUES (?, 'people-ops@example.com')`, id+1000); !errors.As(err, &me) || me.Number != 1452 ||
		!strings.Contains(me.Message, "fk_email_outbox_cc_outbox") {
		t.Errorf("a copy of no email: %v, want fk_email_outbox_cc_outbox refused", err)
	}
	if _, err := db.Exec(`DELETE FROM rw_email_outbox WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox_cc`); n != 0 {
		t.Errorf("%d copies left after their email was deleted, want none", n)
	}
}
