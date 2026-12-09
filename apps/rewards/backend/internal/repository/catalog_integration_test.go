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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

func scalar[T any](t *testing.T, db *sql.DB, query string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// TestMigrationsApplyOnEmptyDB: the schema of backend-spec §7 lands on an empty database, every table is
// InnoDB utf8mb4, the named unique indexes exist, and replaying the file is harmless.
func TestMigrationsApplyOnEmptyDB(t *testing.T) {
	ctx := context.Background()
	db := testdb.OpenEmpty(t)
	if _, err := migrate.Apply(ctx, db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	tables := []string{"rw_categories", "rw_subcategories", "rw_activities", "rw_claims", "rw_claim_links",
		"rw_claim_events", "rw_claim_quota", "rw_claim_event_keys", "rw_evidence_files", "rw_job_state", "rw_install",
		"rw_email_outbox", "rw_catalog_audit", "rw_payments", "rw_applied_migrations"}
	for _, name := range tables {
		engine := scalar[string](t, db, `SELECT engine FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, name)
		collation := scalar[string](t, db, `SELECT table_collation FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, name)
		if engine != "InnoDB" || (name != "rw_applied_migrations" && collation != "utf8mb4_0900_ai_ci") {
			t.Errorf("%s is %s / %s, want InnoDB / utf8mb4_0900_ai_ci", name, engine, collation)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name NOT LIKE 'rw\_%'`); n != 0 {
		t.Errorf("%d tables without the rw_ prefix", n)
	}
	for index, want := range map[string]string{
		"uq_claims_request":  "user_email,client_request_id",
		"uq_claims_claim_no": "claim_no",
	} {
		cols := scalar[string](t, db, `SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = 'rw_claims' AND index_name = ? AND non_unique = 0`, index)
		if cols != want {
			t.Errorf("unique index %s covers %q, want %q", index, cols, want)
		}
	}
	// A run stopped halfway is replayed in full: every file must be safe to run again, but for the ones listed here.
	// Each is one ALTER TABLE that MySQL applies whole or not at all and cannot repeat; its header says so and how to
	// record it by hand after a run that stopped before the migrator recorded it. Its replay must meet exactly that
	// error and change nothing.
	notReplayable := map[string]uint16{
		"0005_rewards_category_icon.sql": 1060, // ER_DUP_FIELDNAME: ADD COLUMN icon again
	}
	files, err := migrate.Files(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		raw, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		want, listed := notReplayable[name]
		if !listed {
			if _, err := db.ExecContext(ctx, string(raw)); err != nil {
				t.Errorf("replaying %s: %v", name, err)
			}
			continue
		}
		before := showCreateTables(t, db)
		var myErr *mysql.MySQLError
		if _, err := db.ExecContext(ctx, string(raw)); !errors.As(err, &myErr) || myErr.Number != want {
			t.Errorf("replaying %s = %v, want MySQL error %d", name, err, want)
		}
		if after := showCreateTables(t, db); !reflect.DeepEqual(after, before) {
			t.Errorf("a refused replay of %s changed the schema", name)
		}
	}
	for name := range notReplayable {
		if !slices.Contains(files, name) {
			t.Errorf("notReplayable lists %s, which is not a migration", name)
		}
	}
}

// showCreateTables is SHOW CREATE TABLE of every table of the database, by name.
func showCreateTables(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(names))
	for _, n := range names {
		var table, ddl string
		if err := db.QueryRow("SHOW CREATE TABLE `"+n+"`").Scan(&table, &ddl); err != nil {
			t.Fatal(err)
		}
		out[n] = ddl
	}
	return out
}

var schemaSeed = repository.CatalogSeed{
	Categories:    []repository.SeedCategory{{ID: "cat", Name: "Cat", Caption: "Things"}},
	Subcategories: []repository.SeedSubcategory{{ID: "sub", CategoryID: "cat", Name: "Sub"}},
	Activities: []repository.SeedActivity{
		{ID: "act", SubcategoryID: "sub", Name: "Act", Coins: 5, Approver: catalog.ApproverPeopleOps},
	},
}

func insertClaim(db *sql.DB, id, email, requestID, note string) error {
	_, err := db.Exec(`INSERT INTO rw_claims (id, user_email, user_id, client_request_id, activity_id, activity_name,
		category_name, subcategory_name, coins, approver_kind, date_completed, note, wallet_address, status, version)
		VALUES (?, ?, 'u-1', ?, 'act', 'Act', 'Cat', 'Sub', 5, 'PEOPLE_OPS', '2027-03-02', ?, '0xabc', 'WAITING', 1)`,
		id, email, requestID, note)
	return err
}

// The rules the schema itself enforces: notes count characters, the two unique indexes are told apart by name
// (the claim flow depends on it), and an automatic activity is exactly an AUTOMATIC approver.
func TestSchemaConstraints(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}

	// 500 characters, not 500 bytes: emoji (4 bytes), Sinhala and Tamil (3 bytes each).
	for i, glyph := range []string{"😀", "අ", "த"} {
		id := strings.Repeat(string(rune('a'+i)), 36)
		if err := insertClaim(db, id, "you@wso2.com", id, strings.Repeat(glyph, 500)); err != nil {
			t.Errorf("a 500-character note of %q was refused: %v", glyph, err)
		}
		id2 := strings.Repeat(string(rune('A'+i)), 36)
		if err := insertClaim(db, id2, "you@wso2.com", id2, strings.Repeat(glyph, 501)); err == nil {
			t.Errorf("a 501-character note of %q was accepted", glyph)
		}
	}

	const req = "11111111-1111-1111-1111-111111111111"
	if err := insertClaim(db, "id-1", "dup@wso2.com", req, "n"); err != nil {
		t.Fatal(err)
	}
	if err := insertClaim(db, "id-2", "dup@wso2.com", req, "n"); err == nil || !strings.Contains(err.Error(), "uq_claims_request") {
		t.Errorf("the same request twice: %v, want a duplicate on uq_claims_request", err)
	}
	if err := insertClaim(db, "id-3", "other@wso2.com", req, "n"); err != nil {
		t.Errorf("the same request id for another user was refused: %v", err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET claim_no = 'RW-0001' WHERE id = 'id-1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET claim_no = 'RW-0001' WHERE id = 'id-3'`); err == nil || !strings.Contains(err.Error(), "uq_claims_claim_no") {
		t.Errorf("the same claim number twice: %v, want a duplicate on uq_claims_claim_no", err)
	}
	seqs := scalar[int](t, db, `SELECT COUNT(DISTINCT seq) FROM rw_claims`)
	if total := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`); seqs != total {
		t.Errorf("%d distinct seq values for %d claims", seqs, total)
	}

	insertActivity := func(approver string, automatic int) error {
		_, err := db.Exec(`INSERT INTO rw_activities (id, subcategory_id, name, coins, approver, automatic, sort_order, active)
			VALUES (UUID(), 'sub', 'X', 1, ?, ?, 9, 1)`, approver, automatic)
		return err
	}
	if err := insertActivity("AUTOMATIC", 1); err != nil {
		t.Errorf("automatic with AUTOMATIC refused: %v", err)
	}
	if err := insertActivity("LEAD", 0); err != nil {
		t.Errorf("manual with LEAD refused: %v", err)
	}
	if err := insertActivity("LEAD", 1); err == nil {
		t.Error("automatic = true with approver LEAD was accepted")
	}
	if err := insertActivity("AUTOMATIC", 0); err == nil {
		t.Error("automatic = false with approver AUTOMATIC was accepted")
	}
	if _, err := db.Exec(`INSERT INTO rw_activities (id, subcategory_id, name, coins, approver, automatic, sort_order, active)
		VALUES ('zero', 'sub', 'X', 0, 'LEAD', 0, 9, 1)`); err == nil {
		t.Error("an activity worth 0 coins was accepted")
	}
}

// A claim has a House exactly when its approver kind is HOUSE_OR_PEOPLE_OPS (a missing House falls back to
// PEOPLE_OPS at send time), and an evidence upload is attached to a claim exactly when attached_at is set.
// Each rule is a CHECK, so a bug in the claim flow fails loudly instead of leaving a half-set row.
func TestSchemaChecksKeepRowsConsistent(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	if err := repository.New(db).SyncCatalog(ctx, schemaSeed); err != nil {
		t.Fatal(err)
	}
	claim := func(id, kind string, houseID any) error {
		_, err := db.Exec(`INSERT INTO rw_claims (id, user_email, user_id, client_request_id, activity_id, activity_name,
			category_name, subcategory_name, coins, approver_kind, house_id, date_completed, note, wallet_address, status)
			VALUES (?, 'you@wso2.com', 'u-1', ?, 'act', 'Act', 'Cat', 'Sub', 5, ?, ?, '2027-03-02', 'n', '0xabc', 'WAITING')`,
			id, id, kind, houseID)
		return err
	}
	refused := func(err error, name string) bool { return err != nil && strings.Contains(err.Error(), name) }

	if err := claim("c-house", "HOUSE_OR_PEOPLE_OPS", 3); err != nil {
		t.Errorf("a House approver with a House was refused: %v", err)
	}
	if err := claim("c-plain", "PEOPLE_OPS", nil); err != nil {
		t.Errorf("People Operations without a House was refused: %v", err)
	}
	if err := claim("c-nohouse", "HOUSE_OR_PEOPLE_OPS", nil); !refused(err, "ck_claims_house") {
		t.Errorf("HOUSE_OR_PEOPLE_OPS without a house_id: %v, want a violation of ck_claims_house", err)
	}
	if err := claim("c-stray", "PEOPLE_OPS", 3); !refused(err, "ck_claims_house") {
		t.Errorf("a house_id on a PEOPLE_OPS claim: %v, want a violation of ck_claims_house", err)
	}

	upload := func(id string, claimID, attachedAt any) error {
		_, err := db.Exec(`INSERT INTO rw_evidence_files (id, owner_email, claim_id, blob_path, file_name, content_type, size_bytes, attached_at)
			VALUES (?, 'you@wso2.com', ?, ?, 'f.pdf', 'application/pdf', 10, ?)`, id, claimID, "blob/"+id, attachedAt)
		return err
	}
	if err := upload("e-free", nil, nil); err != nil {
		t.Errorf("an unattached upload was refused: %v", err)
	}
	if err := upload("e-bound", "c-house", "2027-03-02 10:00:00"); err != nil {
		t.Errorf("an attached upload was refused: %v", err)
	}
	if err := upload("e-no-time", "c-house", nil); !refused(err, "ck_evidence_files_attached") {
		t.Errorf("a claim_id without attached_at: %v, want a violation of ck_evidence_files_attached", err)
	}
	if err := upload("e-no-claim", nil, "2027-03-02 10:00:00"); !refused(err, "ck_evidence_files_attached") {
		t.Errorf("attached_at without a claim_id: %v, want a violation of ck_evidence_files_attached", err)
	}

	// The quota marker (backend-spec §7) starts false; the claim flow sets it when a claim takes a slot.
	if got := scalar[bool](t, db, `SELECT counts_toward_limit FROM rw_claims WHERE id = 'c-plain'`); got {
		t.Error("counts_toward_limit is not false by default")
	}
}

// Every stored email and event key compares byte for byte with a NO PAD binary collation (utf8mb4_0900_bin; plain
// utf8mb4_bin is PAD SPACE, so 'a@x.com' = 'a@x.com '), see the header of 0001. The query covers every column named
// *_email, so a column a later migration adds is held to the same rule.
func TestEmailColumnsAreBinary(t *testing.T) {
	db := testdb.Open(t)
	rows, err := db.Query(`SELECT table_name, column_name, collation_name FROM information_schema.columns
		WHERE table_schema = DATABASE() AND (column_name LIKE '%\_email' OR column_name = 'event_key')
		ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var table, column string
		var collation sql.NullString
		if err := rows.Scan(&table, &column, &collation); err != nil {
			t.Fatal(err)
		}
		seen++
		if collation.String != "utf8mb4_0900_bin" {
			t.Errorf("%s.%s has collation %q, want utf8mb4_0900_bin", table, column, collation.String)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Ten at milestone 1; a lower bound keeps a query that matches nothing from passing.
	if seen < 10 {
		t.Errorf("found %d email and event_key columns, want at least 10", seen)
	}
}

// The collation name is not the behaviour: against real columns, a trailing space and a different case are each a
// different value. A temporary copy of rw_claim_event_keys (its user_email and event_key columns and primary
// key and CHECKs, no foreign key) on one pinned connection takes the probe rows; under PAD SPACE or a
// case-insensitive collation the second insert of a pair would collide with the first on the primary key. An email
// can only be stored lower-cased (ck_claim_event_keys_user_email_lower), so its case is probed by a lookup instead:
// a capitalised address must match none of the lower-case rows.
func TestEmailAndEventKeyDistinguishTrailingSpaceAndCase(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	conn, err := db.Conn(ctx) // temporary tables belong to one connection
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE TEMPORARY TABLE rw_collation_probe LIKE rw_claim_event_keys`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `DROP TEMPORARY TABLE rw_collation_probe`) }()

	insert := func(email, eventKey string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, `INSERT INTO rw_collation_probe (user_email, event_group, event_key, year, claim_id)
			VALUES (?, 'hackathon', ?, 2027, 'claim-1')`, email, eventKey); err != nil {
			t.Fatalf("insert (%q, %q): %v; a value that differs only by a trailing space or case collided with another", email, eventKey, err)
		}
	}
	insert("a@x.com", "event one")
	insert("a@x.com ", "event one") // trailing space in the email
	insert("a@x.com", "event one ") // trailing space in the event key
	insert("a@x.com", "Event one")  // different case in the event key

	count := func(column, value string) int {
		t.Helper()
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM rw_collation_probe WHERE `+column+` = ?`, value).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Each lookup finds only the rows stored with exactly that value: three rows hold a@x.com (the first, third and
	// fourth), one holds each variant, and none holds A@x.com.
	for _, tc := range []struct {
		column, value string
		want          int
	}{
		{"user_email", "a@x.com", 3},
		{"user_email", "a@x.com ", 1},
		{"user_email", "A@x.com", 0},
		{"event_key", "event one", 2},
		{"event_key", "event one ", 1},
		{"event_key", "Event one", 1},
	} {
		if got := count(tc.column, tc.value); got != tc.want {
			t.Errorf("%s = %q matched %d rows, want %d", tc.column, tc.value, got, tc.want)
		}
	}
}

func activityIDs(tree []repository.CategoryTree) []string {
	var ids []string
	for _, c := range tree {
		for _, s := range c.Subcategories {
			for _, a := range s.Activities {
				ids = append(ids, a.ID)
			}
		}
	}
	return ids
}

func fullSeed() repository.CatalogSeed {
	two := 2
	return repository.CatalogSeed{
		// Listed in an order that is neither alphabetical by id nor by name: the order is the list's.
		Categories: []repository.SeedCategory{
			{ID: "z-first", Name: "Zeta", Caption: "Listed first"},
			{ID: "a-second", Name: "Alpha", Caption: "Listed second"},
			{ID: "m-third", Name: "Mu", Caption: "Listed third"},
		},
		Subcategories: []repository.SeedSubcategory{
			{ID: "z-sub", CategoryID: "z-first", Name: "Zeta sub"},
			{ID: "a-sub-1", CategoryID: "a-second", Name: "Alpha sub 1"},
			{ID: "a-sub-2", CategoryID: "a-second", Name: "Alpha sub 2"},
			{ID: "m-sub", CategoryID: "m-third", Name: "Mu sub"},
		},
		Activities: []repository.SeedActivity{
			{ID: "z-act", SubcategoryID: "z-sub", Name: "Zeta act", Coins: 10, Approver: catalog.ApproverLead},
			{ID: "hack", SubcategoryID: "a-sub-1", Name: "Hack", Hint: "Mind the name.", Coins: 8, Approver: catalog.ApproverPeopleOps, EventGroup: "hackathon"},
			{ID: "buddy", SubcategoryID: "a-sub-1", Name: "Buddy", Coins: 5, MaxPerYear: &two, Approver: catalog.ApproverPeopleOps},
			{ID: "tenure", SubcategoryID: "a-sub-2", Name: "Tenure", Coins: 3, LimitText: "Once", Approver: catalog.ApproverAutomatic},
			{ID: "m-act", SubcategoryID: "m-sub", Name: "Mu act", Coins: 15, Approver: catalog.ApproverOrganizerOrPeopleOps},
		},
	}
}

func TestCatalogOrderAndActive(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)

	if err := s.SyncCatalog(ctx, fullSeed()); err != nil {
		t.Fatal(err)
	}
	first, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := activityIDs(first), []string{"z-act", "hack", "buddy", "tenure", "m-act"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog order = %v, want the seed's order %v", got, want)
	}
	if len(first) != 3 || first[0].ID != "z-first" || first[1].ID != "a-second" || first[1].Caption != "Listed second" ||
		len(first[1].Subcategories) != 2 || first[1].Subcategories[1].ID != "a-sub-2" {
		t.Fatalf("catalog tree = %+v", first)
	}

	// Seeded twice = the same rows, and the second run touches none of them.
	counts := func() [3]int {
		return [3]int{scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`), scalar[int](t, db, `SELECT COUNT(*) FROM rw_subcategories`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities`)}
	}
	stamp := func() string {
		return scalar[string](t, db, `SELECT GROUP_CONCAT(CAST(updated_at AS CHAR) ORDER BY id) FROM rw_activities`)
	}
	before, stampBefore := counts(), stamp()
	if err := s.SyncCatalog(ctx, fullSeed()); err != nil {
		t.Fatal(err)
	}
	second, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after := counts(); after != before || before != [3]int{3, 4, 5} {
		t.Errorf("row counts %v then %v, want {3 4 5} both times", before, after)
	}
	if !reflect.DeepEqual(first, second) {
		t.Error("the second run changed the catalog")
	}
	if got := stamp(); got != stampBefore {
		t.Errorf("the second run rewrote rows: updated_at %s then %s", stampBefore, got)
	}

	// Every field comes back through Activity.
	buddy, err := s.Activity(ctx, "buddy")
	if err != nil {
		t.Fatal(err)
	}
	two := 2
	wantBuddy := repository.Activity{ID: "buddy", SubcategoryID: "a-sub-1", CategoryID: "a-second", CategoryName: "Alpha",
		SubcategoryName: "Alpha sub 1", Name: "Buddy", Coins: 5, MaxPerYear: &two, Approver: catalog.ApproverPeopleOps, Active: true}
	if !reflect.DeepEqual(*buddy, wantBuddy) {
		t.Errorf("Activity(buddy) = %+v, want %+v", *buddy, wantBuddy)
	}
	for id, check := range map[string]func(a *repository.Activity) bool{
		"hack": func(a *repository.Activity) bool {
			return a.EventGroup == "hackathon" && a.Hint == "Mind the name." && !a.Automatic
		},
		"tenure": func(a *repository.Activity) bool {
			return a.Automatic && a.LimitText == "Once" && a.Approver == catalog.ApproverAutomatic
		},
	} {
		a, err := s.Activity(ctx, id)
		if err != nil || !check(a) {
			t.Errorf("Activity(%s) = %+v, %v", id, a, err)
		}
	}
	if _, err := s.Activity(ctx, "no-such-activity"); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("Activity(missing) error = %v, want ErrNotFound", err)
	}

	// A slug that is no longer listed becomes inactive: out of Catalog, still readable by id for old claims.
	// The catalog's other rows are updated by slug, never deleted.
	next := fullSeed()
	next.Activities = append(next.Activities[:2:2], next.Activities[3:]...) // drop "buddy"
	next.Activities[0].Coins = 12
	next.Activities[0].Name = "Zeta act, renamed"
	if err := s.SyncCatalog(ctx, next); err != nil {
		t.Fatal(err)
	}
	tree, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := activityIDs(tree), []string{"z-act", "hack", "tenure", "m-act"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after dropping buddy: %v, want %v", got, want)
	}
	if after := counts(); after != before {
		t.Errorf("dropping a slug deleted rows: %v, want %v", after, before)
	}
	gone, err := s.Activity(ctx, "buddy")
	if err != nil || gone.Active || gone.Name != "Buddy" || gone.Coins != 5 {
		t.Errorf("Activity(buddy) after the drop = %+v, %v; want the old row, inactive", gone, err)
	}
	renamed, err := s.Activity(ctx, "z-act")
	if err != nil || renamed.Coins != 12 || renamed.Name != "Zeta act, renamed" || !renamed.Active {
		t.Errorf("Activity(z-act) = %+v, %v; want the new name and coins", renamed, err)
	}

	// Dropping a whole sub-category and category retires them too, and nothing shows an empty shelf.
	last := fullSeed()
	last.Categories = last.Categories[:2]
	last.Subcategories = last.Subcategories[:3]
	last.Activities = last.Activities[:4]
	if err := s.SyncCatalog(ctx, last); err != nil {
		t.Fatal(err)
	}
	tree, err = s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := activityIDs(tree), []string{"z-act", "hack", "buddy", "tenure"}; !reflect.DeepEqual(got, want) {
		t.Errorf("after dropping Mu: %v, want %v", got, want)
	}
	for _, c := range tree {
		if c.ID == "m-third" {
			t.Error("a retired category is still in the catalog")
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE active = 0`) + scalar[int](t, db, `SELECT COUNT(*) FROM rw_subcategories WHERE active = 0`); n != 2 {
		t.Errorf("%d retired category and sub-category rows, want 2", n)
	}

	// Listing a slug again brings it back.
	if err := s.SyncCatalog(ctx, fullSeed()); err != nil {
		t.Fatal(err)
	}
	back, err := s.Activity(ctx, "m-act")
	if err != nil || !back.Active || back.CategoryID != "m-third" {
		t.Errorf("Activity(m-act) after listing it again = %+v, %v", back, err)
	}
	if tree, _ = s.Catalog(ctx); len(activityIDs(tree)) != 5 {
		t.Errorf("catalog after relisting = %v", activityIDs(tree))
	}
}

// A seed that points at a sub-category or category it does not list is refused, and nothing is written.
func TestSyncCatalogRefusesDanglingParents(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)

	bad := fullSeed()
	bad.Activities = append(bad.Activities, repository.SeedActivity{ID: "stray", SubcategoryID: "nope", Name: "Stray", Coins: 1, Approver: catalog.ApproverLead})
	if err := s.SyncCatalog(ctx, bad); err == nil {
		t.Error("an activity in an unlisted sub-category was accepted")
	}
	bad = fullSeed()
	bad.Subcategories = append(bad.Subcategories, repository.SeedSubcategory{ID: "stray", CategoryID: "nope", Name: "Stray"})
	if err := s.SyncCatalog(ctx, bad); err == nil {
		t.Error("a sub-category in an unlisted category was accepted")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`); n != 0 {
		t.Errorf("a refused seed left %d categories behind", n)
	}
}

// SeedCatalog fills an empty catalog and then leaves it alone: a second call, with a seed that differs, writes
// nothing, retires nothing and adds no audit row. Any category row makes the catalog non-empty, a retired one and
// one a manager made included (an audit row does too: TestSeedCatalogSkipsACatalogThatOnceHadItems).
func TestSeedCatalogSkipsNonEmpty(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)

	seeded, err := s.SeedCatalog(ctx, fullSeed())
	if err != nil || !seeded {
		t.Fatalf("seed of an empty catalog = %v, %v, want true", seeded, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities`); n != 5 {
		t.Fatalf("%d activities after the seed, want 5", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Errorf("the seed wrote %d audit rows, want none (seeded items start at version 0)", n)
	}
	tree, err := s.AdminCatalog(ctx)
	if err != nil || len(tree) != 3 {
		t.Fatalf("seeded catalog = %d categories, %v; want 3", len(tree), err)
	}
	if tree[0].Version != 0 {
		t.Errorf("a seeded category is at version %d, want 0", tree[0].Version)
	}

	// The second call has a changed name and a coin value, an extra activity and a category fewer.
	next := fullSeed()
	next.Categories = next.Categories[:2]
	next.Subcategories = next.Subcategories[:3]
	next.Activities = append(next.Activities[:3:3], repository.SeedActivity{
		ID: "extra", SubcategoryID: "z-sub", Name: "Extra", Coins: 1, Approver: catalog.ApproverLead})
	next.Activities[0].Name, next.Activities[0].Coins = "Renamed", 99
	if seeded, err = s.SeedCatalog(ctx, next); err != nil || seeded {
		t.Fatalf("seed of a non-empty catalog = %v, %v, want false and no error", seeded, err)
	}
	got, err := s.Activity(ctx, "z-act")
	if err != nil || got.Name != "Zeta act" || got.Coins != 10 {
		t.Errorf("z-act after the skipped seed = %+v, %v; want it untouched", got, err)
	}
	if _, err := s.Activity(ctx, "extra"); !errors.Is(err, repository.ErrNotFound) {
		t.Errorf("extra after the skipped seed: err = %v, want ErrNotFound", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE active`) + scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities WHERE active`); n != 8 {
		t.Errorf("%d active categories and activities after the skipped seed, want 3 + 5", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Errorf("the skipped seed wrote %d audit rows", n)
	}

	// A catalog whose only category is retired, or was made by a manager, is not empty either.
	for name, prepare := range map[string]func(db *sql.DB, s *repository.Store){
		"only a retired category": func(db *sql.DB, _ *repository.Store) {
			if _, err := db.Exec(`INSERT INTO rw_categories (id, name, caption, sort_order, active) VALUES ('old', 'Old', 'Gone', 1, FALSE)`); err != nil {
				t.Fatal(err)
			}
		},
		"made by a manager": func(_ *sql.DB, s *repository.Store) {
			if _, err := s.CreateCategory(ctx, repository.Actor{Email: "m@example.com"}, catalog.CategoryFields{Name: "Made", Caption: "By hand"}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		db := testdb.Open(t)
		s := repository.New(db)
		prepare(db, s)
		if seeded, err := s.SeedCatalog(ctx, fullSeed()); err != nil || seeded {
			t.Errorf("%s: seed = %v, %v, want false and no error", name, seeded, err)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities`); n != 0 {
			t.Errorf("%s: the skipped seed left %d activities", name, n)
		}
	}
}

// A catalog that once had an item is not seeded, though it has no category now: the audit rows outlive the items
// they describe, and the seed would give a seeded item the slug of a deleted one, so the new item would start at the
// deleted item's version with its history attached. The catalog here is one a manager emptied (every activity,
// sub-category and category deleted, as the reviewer's scenario has it), and one with only an audit row left (the
// state the first leaves, reached by deleting the rows by hand). A catalog that never had an item is seeded, and its
// seeded items start at version 0 with no history.
func TestSeedCatalogSkipsACatalogThatOnceHadItems(t *testing.T) {
	ctx := context.Background()
	manager := repository.Actor{Email: "m@example.com"}
	for name, prepare := range map[string]func(db *sql.DB, s *repository.Store){
		"every item deleted by a manager": func(_ *sql.DB, s *repository.Store) {
			c, err := s.CreateCategory(ctx, manager, catalog.CategoryFields{Name: "House"})
			if err != nil {
				t.Fatal(err)
			}
			sc, err := s.CreateSubcategory(ctx, manager, c.ID, catalog.SubcategoryFields{Name: "Roles"})
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.CreateActivity(ctx, manager, sc.ID, catalog.ActivityFields{Name: "Captain", Coins: 5, Approver: catalog.ApproverLead})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteCatalogItem(ctx, manager, catalog.KindActivity, a.ID, a.Version); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteCatalogItem(ctx, manager, catalog.KindSubcategory, sc.ID, sc.Version); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteCatalogItem(ctx, manager, catalog.KindCategory, c.ID, c.Version); err != nil {
				t.Fatal(err)
			}
		},
		"only an audit row": func(db *sql.DB, _ *repository.Store) {
			if _, err := db.Exec(`INSERT INTO rw_catalog_audit (entity_type, entity_id, action, actor_email, before_json, after_json)
				VALUES ('CATEGORY', 'house', 'deleted', 'm@example.com', '{"name": "House"}', NULL)`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := testdb.Open(t)
			s := repository.New(db)
			prepare(db, s)
			if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`); n != 0 {
				t.Fatalf("test setup: %d categories, want none", n)
			}
			audits := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`)
			if seeded, err := s.SeedCatalog(ctx, fullSeed()); err != nil || seeded {
				t.Fatalf("seed = %v, %v, want false and no error", seeded, err)
			}
			if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`) + scalar[int](t, db, `SELECT COUNT(*) FROM rw_subcategories`) +
				scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities`); n != 0 {
				t.Errorf("the skipped seed left %d rows", n)
			}
			if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != audits {
				t.Errorf("the skipped seed wrote %d audit rows", n-audits)
			}
		})
	}

	// A catalog that never had an item is seeded, at version 0 with no history.
	db := testdb.Open(t)
	s := repository.New(db)
	if seeded, err := s.SeedCatalog(ctx, fullSeed()); err != nil || !seeded {
		t.Fatalf("seed of a new catalog = %v, %v, want true", seeded, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != 0 {
		t.Errorf("the seed wrote %d audit rows", n)
	}
}

// SeedCatalog refuses a seed that SyncCatalog would, before it reads the catalog, so a bad seed is an error on an
// empty catalog and on a full one alike, and nothing is written.
func TestSeedCatalogRefusesABadSeed(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)

	bad := fullSeed()
	bad.Activities = append(bad.Activities, repository.SeedActivity{ID: "stray", SubcategoryID: "nope", Name: "Stray", Coins: 1, Approver: catalog.ApproverLead})
	if seeded, err := s.SeedCatalog(ctx, bad); err == nil || seeded {
		t.Errorf("a seed with a dangling parent = %v, %v, want false and an error", seeded, err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`); n != 0 {
		t.Errorf("a refused seed left %d categories behind", n)
	}
	if _, err := s.SeedCatalog(ctx, fullSeed()); err != nil {
		t.Fatal(err)
	}
	if seeded, err := s.SeedCatalog(ctx, bad); err == nil || seeded {
		t.Errorf("a bad seed on a non-empty catalog = %v, %v, want false and an error", seeded, err)
	}
}

// SeedCatalog takes the database's category lock, as every write to the set of categories does, so it cannot read an
// empty catalog while a manager's create of the first category is under way and then seed over it. With the lock
// held elsewhere it waits, and refuses with ErrCategorySetBusy when the wait is over, writing nothing; once the lock
// is free it seeds. (The wait is shortened to a second; the server's is 10.)
func TestSeedCatalogTakesTheCategoryLock(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	s := repository.New(db)
	s.SetCategoryWait(1)

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	name := catalogSetLock(t, conn)
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 0)`, name).Scan(&got); err != nil || got.Int64 != 1 {
		t.Fatalf("test could not take the lock: %v, %v", got, err)
	}

	start := time.Now()
	if seeded, err := s.SeedCatalog(ctx, fullSeed()); !errors.Is(err, repository.ErrCategorySetBusy) || seeded {
		t.Fatalf("seed under a held category lock = %v, %v, want ErrCategorySetBusy", seeded, err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond || waited > 8*time.Second {
		t.Errorf("the seed waited %v for the lock, want about the one second asked", waited)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories`); n != 0 {
		t.Errorf("a refused seed left %d categories behind", n)
	}

	if _, err := conn.ExecContext(ctx, `SELECT RELEASE_LOCK(?)`, name); err != nil {
		t.Fatal(err)
	}
	if seeded, err := s.SeedCatalog(ctx, fullSeed()); err != nil || !seeded {
		t.Fatalf("seed once the lock is free = %v, %v, want true", seeded, err)
	}
	// The lock is let go when the seed is over: a create of a category (which takes it) goes straight through.
	if _, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "After the seed"}); err != nil {
		t.Errorf("create after the seed: %v", err)
	}
}
