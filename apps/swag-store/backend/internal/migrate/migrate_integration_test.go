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

package migrate_test

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/testdb"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/migrations"
)

func TestMigrationsApplyOnEmptyDB(t *testing.T) {
	db := testdb.OpenEmpty(t)
	ctx := context.Background()

	if err := migrate.CheckCurrent(ctx, db, migrations.FS); err == nil {
		t.Fatal("empty schema passed the startup check")
	}
	applied, err := migrate.Apply(ctx, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) == 0 {
		t.Fatal("nothing applied")
	}
	again, err := migrate.Apply(ctx, db, migrations.FS)
	if err != nil || len(again) != 0 {
		t.Fatalf("re-run applied %v, %v", again, err)
	}
	if err := migrate.CheckCurrent(ctx, db, migrations.FS); err != nil {
		t.Fatalf("current schema failed the check: %v", err)
	}
}

func TestConcurrentApplyRunsEachFileOnce(t *testing.T) {
	db := testdb.OpenEmpty(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	applied := make([][]string, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			applied[i], errs[i] = migrate.Apply(ctx, db, migrations.FS)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if len(applied[0])+len(applied[1]) != len(mustFiles(t)) {
		t.Fatalf("applied %v and %v; want each file once", applied[0], applied[1])
	}
}

// MySQL commits each CREATE TABLE on its own, so a run stopped halfway leaves
// some tables and no record. The next run must finish the job.
func TestInterruptedBootstrapReplays(t *testing.T) {
	db := testdb.OpenEmpty(t)
	ctx := context.Background()
	if _, err := migrate.Apply(ctx, db, migrations.FS); err != nil {
		t.Fatal(err)
	}
	first := mustFiles(t)[0]
	for _, q := range []string{
		"DELETE FROM swag_applied_migrations WHERE filename = '" + first + "'",
		"DROP TABLE swag_admin_actions",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	again, err := migrate.Apply(ctx, db, migrations.FS)
	if err != nil {
		t.Fatalf("replay after an interrupted run: %v", err)
	}
	if len(again) != 1 || again[0] != first {
		t.Fatalf("replayed %v, want %s", again, first)
	}
	if _, err := db.ExecContext(ctx, "SELECT 1 FROM swag_admin_actions LIMIT 1"); err != nil {
		t.Fatalf("missing table not created: %v", err)
	}
}

func mustFiles(t *testing.T) []string {
	t.Helper()
	files, err := migrate.Files(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Stage is already on 0001 and 0002, so the e-mail collation change reaches it as an upgrade: the three user_email
// columns move from utf8mb4_bin (PAD SPACE) to utf8mb4_0900_bin (NO PAD) and nothing else about the schema or the
// rows changes.
func TestEmailCollationMigrationKeepsSchemaAndRows(t *testing.T) {
	db := testdb.OpenEmpty(t)
	ctx := context.Background()

	// The files before 0003 are what Stage had; 0003 is the upgrade. Later files are left out, so the schema
	// comparison sees 0003 alone.
	const emailMigration = "0003_email_columns_no_pad.sql"
	through := filesUpTo(t, emailMigration)
	if _, err := migrate.Apply(ctx, db, filesBefore(t, emailMigration)); err != nil {
		t.Fatal(err)
	}
	emailCollations := func() map[string]string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT table_name, collation_name FROM information_schema.columns
			WHERE table_schema = DATABASE() AND column_name = 'user_email'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var table, collation string
			if err := rows.Scan(&table, &collation); err != nil {
				t.Fatal(err)
			}
			got[table] = collation
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for table, collation := range emailCollations() {
		if collation != "utf8mb4_bin" {
			t.Fatalf("before 0003, %s.user_email has collation %q, want utf8mb4_bin", table, collation)
		}
	}

	for _, q := range []string{
		`INSERT INTO swag_products (id, slug, name, price_coins) VALUES ('p-1', 'hoodie', 'Hoodie', 90)`,
		`INSERT INTO swag_variants (id, product_id, sku) VALUES ('v-1', 'p-1', 'HOODIE-1')`,
		`INSERT INTO swag_pickup_offices (id, name, hr_locations_json) VALUES ('o-1', 'Colombo', '[]')`,
		`INSERT INTO swag_cart_lines (id, user_email, variant_id, quantity) VALUES ('c-1', 'You@example.com', 'v-1', 2)`,
		`INSERT INTO swag_stock_alerts (id, user_email, variant_id) VALUES ('s-1', 'You@example.com', 'v-1')`,
		`INSERT INTO swag_orders (id, order_no, user_email, user_id, status, pickup_office_id, office_name, wallet_address,
			total_coins, payment_reference, idempotency_key) VALUES ('r-1', 'SW-1', 'You@example.com', 'u-1', 'CONFIRMED', 'o-1',
			'Colombo', '0xuser', 90, 'ref-1', 'idem-1')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	schemaBefore := snapshotSchema(t, db)

	applied, err := migrate.Apply(ctx, db, through)
	if err != nil || len(applied) != 1 || applied[0] != emailMigration {
		t.Fatalf("upgrade applied %v, %v; want %s first", applied, err, emailMigration)
	}
	for table, collation := range emailCollations() {
		if collation != "utf8mb4_0900_bin" {
			t.Errorf("after 0003, %s.user_email has collation %q, want utf8mb4_0900_bin", table, collation)
		}
	}
	// Type, NULL-ness, default, character set, key and index layout are all as before; only the three
	// collations differ.
	schemaAfter := snapshotSchema(t, db)
	for key, was := range schemaBefore {
		now, ok := schemaAfter[key]
		switch {
		case !ok:
			t.Errorf("%s is gone after 0003", key)
		case was != now && !(strings.HasSuffix(key, ".user_email") && strings.Replace(was, "utf8mb4_bin", "utf8mb4_0900_bin", 1) == now):
			t.Errorf("%s changed: %s -> %s", key, was, now)
		}
	}
	if len(schemaAfter) != len(schemaBefore) {
		t.Errorf("schema entries: %d before, %d after", len(schemaBefore), len(schemaAfter))
	}
	// A run stopped inside the file is replayed: the same MODIFY again leaves the schema as it is.
	if _, err := db.ExecContext(ctx, "DELETE FROM swag_applied_migrations WHERE filename = ?", emailMigration); err != nil {
		t.Fatal(err)
	}
	if again, err := migrate.Apply(ctx, db, through); err != nil || len(again) != 1 {
		t.Fatalf("replay of %s applied %v, %v", emailMigration, again, err)
	}
	if replayed := snapshotSchema(t, db); fmt.Sprint(replayed) != fmt.Sprint(schemaAfter) {
		t.Errorf("replay changed the schema:\n%v\n%v", schemaAfter, replayed)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM swag_cart_lines WHERE user_email = 'You@example.com' AND quantity = 2`,
		`SELECT COUNT(*) FROM swag_stock_alerts WHERE user_email = 'You@example.com' AND status = 'PENDING'`,
		`SELECT COUNT(*) FROM swag_orders WHERE user_email = 'You@example.com' AND order_no = 'SW-1'`,
	} {
		var n int
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s = %d, %v; want the seeded row", q, n, err)
		}
	}
}

// filesBefore is the embedded migrations named before name; filesUpTo also has name itself.
func filesBefore(t *testing.T, name string) fstest.MapFS {
	return migrationFiles(t, func(p string) bool { return p < name })
}
func filesUpTo(t *testing.T, name string) fstest.MapFS {
	return migrationFiles(t, func(p string) bool { return p <= name })
}

func migrationFiles(t *testing.T, keep func(path string) bool) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	err := fs.WalkDir(migrations.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !keep(path) || !strings.HasSuffix(path, ".sql") {
			return err
		}
		body, err := fs.ReadFile(migrations.FS, path)
		out[path] = &fstest.MapFile{Data: body}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Pickup offices move to HR's office list as an upgrade: hr_office_id arrives (nullable, unique), the unique key on
// the name goes (two HR offices may share a name), an empty collection point becomes Reception, and the rows
// survive. The HR location list stays, with an empty list as its default, so the build before this one still reads
// and writes it and this one adds offices without it. A replay changes nothing.
func TestPickupOfficesFromHRMigration(t *testing.T) {
	db := testdb.OpenEmpty(t)
	ctx := context.Background()
	const officesMigration = "0004_pickup_offices_from_hr.sql"
	if _, err := migrate.Apply(ctx, db, filesBefore(t, officesMigration)); err != nil {
		t.Fatal(err)
	}
	const nameKey = "index swag_pickup_offices.pickup_offices_name_uq#1"
	if _, ok := snapshotSchema(t, db)[nameKey]; !ok {
		t.Fatalf("before %s: no %s, so the test can't see it go", officesMigration, nameKey)
	}
	for _, q := range []string{
		`INSERT INTO swag_pickup_offices (id, name, collection_point, hr_locations_json) VALUES ('o-1', 'Colombo', '', '["Colombo"]')`,
		`INSERT INTO swag_pickup_offices (id, name, collection_point, hr_locations_json) VALUES ('o-2', 'London', 'Lobby', '[]')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	through := filesUpTo(t, officesMigration)
	applied, err := migrate.Apply(ctx, db, through)
	if err != nil || len(applied) != 1 || applied[0] != officesMigration {
		t.Fatalf("upgrade applied %v, %v; want %s", applied, err, officesMigration)
	}
	schema := snapshotSchema(t, db)
	if col, ok := schema["swag_pickup_offices.hr_office_id"]; !ok || !strings.Contains(col, " int null=YES ") {
		t.Errorf("hr_office_id = %q, want a nullable int", col)
	}
	if key, ok := schema["index swag_pickup_offices.pickup_offices_hr_office_uq#1"]; !ok || key != "hr_office_id unique=true" {
		t.Errorf("HR office key = %q, want unique on hr_office_id", key)
	}
	if key, ok := schema[nameKey]; ok {
		t.Errorf("name key still there: %q", key)
	}
	if col := strings.ToLower(schema["swag_pickup_offices.hr_locations_json"]); !strings.Contains(col, " json null=no default=json_array() ") {
		t.Errorf("hr_locations_json = %q, want it kept, not null, with an empty list as its default", col)
	}
	if col := schema["swag_pickup_offices.collection_point"]; !strings.Contains(col, "default=Reception ") {
		t.Errorf("collection_point = %q, want default Reception", col)
	}
	for id, want := range map[string]string{"o-1": "Reception", "o-2": "Lobby"} {
		var got string
		var hrID sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT collection_point, hr_office_id FROM swag_pickup_offices WHERE id = ?`, id).Scan(&got, &hrID); err != nil {
			t.Fatal(err)
		}
		if got != want || hrID.Valid {
			t.Errorf("%s: collection point %q, hr office %v; want %q and NULL", id, got, hrID, want)
		}
	}
	for _, q := range []string{
		`INSERT INTO swag_pickup_offices (id, hr_office_id, name) VALUES ('o-3', 7, 'Colombo Office')`,
		`INSERT INTO swag_pickup_offices (id, name) VALUES ('o-4', 'Typed by hand')`,
		// The name is no longer unique: o-1 is "Colombo", and HR may have two offices of one name.
		`INSERT INTO swag_pickup_offices (id, hr_office_id, name) VALUES ('o-7', 8, 'COLOMBO')`,
		`INSERT INTO swag_pickup_offices (id, hr_office_id, name) VALUES ('o-8', 9, 'Colombo Office')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO swag_pickup_offices (id, hr_office_id, name) VALUES ('o-5', 7, 'Again')`); err == nil {
		t.Error("the same HR office was added twice")
	}
	var cp string
	if err := db.QueryRowContext(ctx, `SELECT collection_point FROM swag_pickup_offices WHERE id = 'o-3'`).Scan(&cp); err != nil || cp != "Reception" {
		t.Errorf("new office collection point = %q, %v; want Reception", cp, err)
	}
	// The build before this one names hr_locations_json in its office queries: it still writes it, and reads the
	// list it kept and the empty one an office added by this build gets.
	if _, err := db.ExecContext(ctx, `INSERT INTO swag_pickup_offices (id, name, address, country, collection_point, hours,
		lead_time_days, hr_locations_json, active, sort) VALUES ('o-6', 'Kandy', '', '', 'Desk', '', 2, '["Kandy"]', TRUE, 0)`); err != nil {
		t.Errorf("an insert by the build before this one: %v", err)
	}
	for id, want := range map[string]string{"o-1": `["Colombo"]`, "o-3": `[]`, "o-6": `["Kandy"]`} {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT hr_locations_json FROM swag_pickup_offices WHERE id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("%s: hr_locations_json = %q, %v; want %q", id, got, err, want)
		}
	}

	if _, err := db.ExecContext(ctx, "DELETE FROM swag_applied_migrations WHERE filename = ?", officesMigration); err != nil {
		t.Fatal(err)
	}
	if again, err := migrate.Apply(ctx, db, through); err != nil || len(again) != 1 {
		t.Fatalf("replay of %s applied %v, %v", officesMigration, again, err)
	}
	if replayed := snapshotSchema(t, db); fmt.Sprint(replayed) != fmt.Sprint(schema) {
		t.Errorf("replay changed the schema:\n%v\n%v", schema, replayed)
	}
}

// snapshotSchema lists every column (type, NULL-ness, default, extra, character set, collation) and every index
// column of the test database, one entry each, keyed by table and column or index.
func snapshotSchema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	got := map[string]string{}
	cols, err := db.Query(`SELECT table_name, column_name, ordinal_position, column_type, is_nullable,
		IFNULL(column_default, '<none>'), extra, IFNULL(character_set_name, ''), IFNULL(collation_name, '')
		FROM information_schema.columns WHERE table_schema = DATABASE()`)
	if err != nil {
		t.Fatal(err)
	}
	defer cols.Close()
	for cols.Next() {
		var table, column, ctype, nullable, def, extra, charset, collation string
		var pos int
		if err := cols.Scan(&table, &column, &pos, &ctype, &nullable, &def, &extra, &charset, &collation); err != nil {
			t.Fatal(err)
		}
		got[table+"."+column] = fmt.Sprintf("#%d %s null=%s default=%s extra=%s charset=%s collation=%s", pos, ctype, nullable, def, extra, charset, collation)
	}
	if err := cols.Err(); err != nil {
		t.Fatal(err)
	}
	idx, err := db.Query(`SELECT table_name, index_name, seq_in_index, column_name, non_unique
		FROM information_schema.statistics WHERE table_schema = DATABASE()`)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	for idx.Next() {
		var table, index, column string
		var seq, nonUnique int
		if err := idx.Scan(&table, &index, &seq, &column, &nonUnique); err != nil {
			t.Fatal(err)
		}
		got[fmt.Sprintf("index %s.%s#%d", table, index, seq)] = fmt.Sprintf("%s unique=%t", column, nonUnique == 0)
	}
	if err := idx.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// resources/dbscripts/schema.sql must build the same database as the migrations: the same tables, each exactly as
// SHOW CREATE TABLE shows it (columns, collations, keys, foreign keys and the AUTO_INCREMENT=10001 that numbers
// orders from SS-10001), and the same rows in swag_applied_migrations, so the service starts on it and make migrate
// finds nothing to do. A second run must change nothing.
func TestSchemaScriptMatchesTheMigrations(t *testing.T) {
	ctx := context.Background()
	script, err := os.ReadFile(schemaScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	fromScript := testdb.OpenEmpty(t)
	for range 2 {
		if _, err := fromScript.ExecContext(ctx, string(script)); err != nil {
			t.Fatalf("run schema.sql: %v", err)
		}
	}
	fromMigrations := testdb.OpenEmpty(t)
	if _, err := migrate.Apply(ctx, fromMigrations, migrations.FS); err != nil {
		t.Fatal(err)
	}

	want, got := createStatements(t, fromMigrations), createStatements(t, fromScript)
	for table, stmt := range want {
		if got[table] != stmt {
			t.Errorf("%s differs.\nschema.sql:\n%s\nmigrations:\n%s", table, got[table], stmt)
		}
	}
	for table := range got {
		if _, ok := want[table]; !ok {
			t.Errorf("schema.sql creates %s, which the migrations do not", table)
		}
	}
	if w, g := appliedFiles(t, fromMigrations), appliedFiles(t, fromScript); strings.Join(g, ",") != strings.Join(w, ",") {
		t.Fatalf("schema.sql records %v, migrations record %v", g, w)
	}
	if err := migrate.CheckCurrent(ctx, fromScript, migrations.FS); err != nil {
		t.Fatalf("the startup check refuses a database built by schema.sql: %v", err)
	}
	if applied, err := migrate.Apply(ctx, fromScript, migrations.FS); err != nil || len(applied) != 0 {
		t.Fatalf("make migrate after schema.sql applied %v, %v; want nothing", applied, err)
	}
}

// schemaScriptPath is resources/dbscripts/schema.sql, from this package's folder.
const schemaScriptPath = "../../resources/dbscripts/schema.sql"

// createStatements maps each table of the test database to its SHOW CREATE TABLE text. Both databases are new and
// hold no rows but the tracking ones, so their AUTO_INCREMENT counters are the starting values and compare too.
func createStatements(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query("SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, table := range tables {
		var name, stmt string
		if err := db.QueryRow("SHOW CREATE TABLE `"+table+"`").Scan(&name, &stmt); err != nil {
			t.Fatal(err)
		}
		out[table] = stmt
	}
	return out
}

func appliedFiles(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query("SELECT filename FROM swag_applied_migrations ORDER BY filename")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var files []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return files
}

// schema.sql is for a new database. On one it did not build (Stage, at 0001 and 0002; or tables that no migration
// recorded) it must stop before it changes anything, rather than record migrations that never ran there.
func TestSchemaScriptRefusesADatabaseItDidNotBuild(t *testing.T) {
	ctx := context.Background()
	script, err := os.ReadFile(schemaScriptPath)
	if err != nil {
		t.Fatal(err)
	}
	files := mustFiles(t)

	stage := testdb.OpenEmpty(t)
	upTo0002 := fstest.MapFS{}
	for _, f := range files {
		if f >= "0003" {
			break
		}
		body, err := fs.ReadFile(migrations.FS, f)
		if err != nil {
			t.Fatal(err)
		}
		upTo0002[f] = &fstest.MapFile{Data: body}
	}
	if _, err := migrate.Apply(ctx, stage, upTo0002); err != nil {
		t.Fatal(err)
	}
	unrecorded := testdb.OpenEmpty(t)
	first, err := fs.ReadFile(migrations.FS, files[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unrecorded.ExecContext(ctx, string(first)); err != nil {
		t.Fatal(err)
	}

	for name, db := range map[string]*sql.DB{"a database at 0002": stage, "tables no migration recorded": unrecorded} {
		tables := createStatements(t, db)
		var before []string
		if _, ok := tables["swag_applied_migrations"]; ok {
			before = appliedFiles(t, db)
		}
		_, err := db.ExecContext(ctx, string(script))
		if err == nil || !strings.Contains(err.Error(), "schema_sql_needs_a_new_database") {
			t.Fatalf("%s: schema.sql returned %v, want the guard's error", name, err)
		}
		if after := appliedFiles(t, db); strings.Join(after, ",") != strings.Join(before, ",") {
			t.Errorf("%s: swag_applied_migrations went from %v to %v", name, before, after)
		}
		after := createStatements(t, db)
		// The script creates swag_applied_migrations before its guard runs, when it is missing.
		delete(after, "swag_applied_migrations")
		delete(tables, "swag_applied_migrations")
		if len(after) != len(tables) {
			t.Errorf("%s: the tables went from %d to %d", name, len(tables), len(after))
		}
		for table, stmt := range tables {
			if after[table] != stmt {
				t.Errorf("%s: %s changed", name, table)
			}
		}
	}
}
