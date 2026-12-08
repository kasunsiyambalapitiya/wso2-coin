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

package sqlscripts_test

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalogseed"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/sqlscripts"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

// committed reads one of the scripts DevOps run, from resources/, not from the generator.
func committed(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "resources", name)) // #nosec G304 -- a fixed directory and a script name
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// source runs a script the way the mysql client does for a DevOps engineer, on one connection (a user variable
// belongs to its session) and from a session that is not the application's: the client character set is latin1,
// and the zone is not UTC. The script's own SET statements have to put both right.
func source(t *testing.T, db *sql.DB, script string) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, pre := range []string{"SET NAMES latin1", "SET time_zone = '+05:30'"} {
		if _, err := conn.ExecContext(ctx, pre); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.ExecContext(ctx, script); err != nil { // the test pools allow multiple statements
		t.Fatalf("source script: %v", err)
	}
}

// query returns every row of a query as one string per row, NULL spelled out.
func query(t *testing.T, db *sql.DB, q string) []string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			parts[i] = "NULL"
			if v.Valid {
				parts[i] = v.String
			}
		}
		out = append(out, strings.Join(parts, " | "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// schema maps every table to its SHOW CREATE TABLE text.
func schema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range query(t, db, "SHOW TABLES") {
		var name, ddl string
		if err := db.QueryRow("SHOW CREATE TABLE `"+table+"`").Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		out[table] = ddl
	}
	return out
}

func sameSchema(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d tables, want %d", what, len(got), len(want))
	}
	for table, ddl := range want {
		if got[table] != ddl {
			t.Errorf("%s: table %s differs:\n%s\nwant:\n%s", what, table, got[table], ddl)
		}
	}
}

// The catalog as the tests compare it: every column but the two timestamps.
var catalogQueries = []string{
	"SELECT id, name, caption, sort_order, active FROM rw_categories ORDER BY id",
	"SELECT id, category_id, name, sort_order, active FROM rw_subcategories ORDER BY id",
	"SELECT id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active FROM rw_activities ORDER BY id",
}

func sameCatalog(t *testing.T, what string, got, want *sql.DB) {
	t.Helper()
	for _, q := range catalogQueries {
		g, w := query(t, got, q), query(t, want, q)
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s: %s\ngot:  %q\nwant: %q", what, q, g, w)
		}
	}
}

// reference is a database made the way make migrate and make seed make one, from the given migrations.
func reference(t *testing.T, fsys fs.FS) *sql.DB {
	t.Helper()
	db := testdb.OpenEmpty(t)
	if _, err := migrate.Apply(context.Background(), db, fsys); err != nil {
		t.Fatal(err)
	}
	if err := repository.New(db).SyncCatalog(context.Background(), catalogseed.Catalog); err != nil {
		t.Fatal(err)
	}
	return db
}

func migrationNames(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	names, err := migrate.Files(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// A new, empty database made from the creation script is the database make migrate and make seed make: the same
// tables, the same catalog rows, every migration recorded, and the service's startup checks pass.
func TestCreationScriptMakesWhatMigrateAndSeedMake(t *testing.T) {
	ctx := context.Background()
	want := reference(t, migrations.FS)
	got := testdb.OpenEmpty(t)
	source(t, got, committed(t, sqlscripts.CreationName))

	sameSchema(t, "creation script", schema(t, got), schema(t, want))
	sameCatalog(t, "creation script", got, want)

	// The two timestamps come from column defaults and are UTC, as make seed writes them, although the sourcing
	// session was at +05:30.
	if n := query(t, got, "SELECT COUNT(*) FROM rw_activities WHERE ABS(TIMESTAMPDIFF(MINUTE, created_at, UTC_TIMESTAMP(6))) > 5")[0]; n != "0" {
		t.Errorf("%s activities have a created_at that is not UTC now", n)
	}

	recorded := query(t, got, "SELECT filename FROM rw_applied_migrations ORDER BY filename")
	if !reflect.DeepEqual(recorded, migrationNames(t, migrations.FS)) {
		t.Errorf("recorded migrations = %v, want %v", recorded, migrationNames(t, migrations.FS))
	}

	// The startup checks of cmd/server: the newest migration recorded, and a usable install id.
	if err := migrate.CheckCurrent(ctx, got, migrations.FS); err != nil {
		t.Errorf("startup schema check: %v", err)
	}
	id, err := repository.New(got).InstallID(ctx)
	if err != nil || !evidence.ValidInstallID(id) {
		t.Errorf("install id = %q, %v", id, err)
	}
	// make migrate after the script finds nothing to do.
	if applied, err := migrate.Apply(ctx, got, migrations.FS); err != nil || len(applied) != 0 {
		t.Errorf("make migrate after the script applied %v, %v", applied, err)
	}
}

// The test above would pass for a script that ignored the client's character set only if MySQL stored the
// CHECK constraints' literals in utf8mb4 whatever the client says. It does not: without its SET NAMES a latin1
// client stores them in latin1, so the table definitions differ from the migrator's.
func TestCreationScriptNeedsItsCharacterSet(t *testing.T) {
	want := schema(t, reference(t, migrations.FS))
	got := testdb.OpenEmpty(t)
	script := committed(t, sqlscripts.CreationName)
	const setNames = "SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;\n"
	if !strings.Contains(script, setNames) {
		t.Fatal("the creation script has no SET NAMES")
	}
	source(t, got, strings.Replace(script, setNames, "", 1))
	g := schema(t, got)
	same := true
	for table, ddl := range want {
		same = same && g[table] == ddl
	}
	if same {
		t.Error("a latin1 client without SET NAMES made the same schema: this test no longer shows what SET NAMES is for")
	}
}

// snapshot is every table's definition and every row, timestamps included.
func snapshot(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := schema(t, db)
	for table := range out {
		out[table] += "\n" + strings.Join(query(t, db, "SELECT * FROM `"+table+"` ORDER BY 1"), "\n")
	}
	return out
}

func TestSecondRunChangesNothing(t *testing.T) {
	db := testdb.OpenEmpty(t)
	script := committed(t, sqlscripts.CreationName)
	source(t, db, script)
	first := snapshot(t, db)
	source(t, db, script)
	if second := snapshot(t, db); !reflect.DeepEqual(first, second) {
		for table := range first {
			if first[table] != second[table] {
				t.Errorf("table %s changed on the second run:\n%s\nthen:\n%s", table, first[table], second[table])
			}
		}
	}
}

// A catalog row that was deleted or changed after the first run stays that way: the catalog is loaded only into
// an empty one.
func TestRerunDoesNotBringBackADeletedOrChangedRow(t *testing.T) {
	db := testdb.OpenEmpty(t)
	script := committed(t, sqlscripts.CreationName)
	source(t, db, script)

	for _, stmt := range []string{
		"DELETE FROM rw_activities WHERE id = 'fire-marshal'",
		"UPDATE rw_activities SET coins = 99 WHERE id = 'house-win'",
		"UPDATE rw_categories SET name = 'Renamed' WHERE id = 'house'",
		"UPDATE rw_activities SET active = FALSE WHERE id = 'mentor'",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	source(t, db, script)

	for _, tc := range []struct{ q, want string }{
		{"SELECT COUNT(*) FROM rw_activities", "15"},
		{"SELECT COUNT(*) FROM rw_activities WHERE id = 'fire-marshal'", "0"},
		{"SELECT coins FROM rw_activities WHERE id = 'house-win'", "99"},
		{"SELECT name FROM rw_categories WHERE id = 'house'", "Renamed"},
		{"SELECT active FROM rw_activities WHERE id = 'mentor'", "0"},
	} {
		if got := query(t, db, tc.q); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s = %v, want %s", tc.q, got, tc.want)
		}
	}
}

// With a migration after the first, the scripts the generator writes do the same as make migrate: the creation
// script makes a new database, and an existing one takes the new migration's update script.
func TestUpdateScriptBringsAnExistingDatabaseToTheNewestMigration(t *testing.T) {
	first, err := fs.ReadFile(migrations.FS, "0001_rewards_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	both := fstest.MapFS{
		"0001_rewards_schema.sql": {Data: first},
		"0002_probe.sql": {Data: []byte(`-- Copyright (c) 2026 WSO2 LLC.

-- A probe table, for the generator's test.
CREATE TABLE IF NOT EXISTS rw_probe (
    id   INT NOT NULL,
    note VARCHAR(20) NOT NULL DEFAULT 'ok',
    PRIMARY KEY (id),
    CONSTRAINT ck_probe_note CHECK (note <> 'bad')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
`)},
	}
	files, err := sqlscripts.Generate(both, catalogseed.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	script := map[string]string{}
	for _, f := range files {
		script[f.Name] = f.Content
	}
	update := script[sqlscripts.UpdateName("0002_probe.sql")]
	if update == "" {
		t.Fatalf("no update script for 0002_probe.sql in %d files", len(files))
	}
	want := reference(t, both)

	// A new database from the creation script.
	fresh := testdb.OpenEmpty(t)
	source(t, fresh, script[sqlscripts.CreationName])
	sameSchema(t, "creation script with two migrations", schema(t, fresh), schema(t, want))
	sameCatalog(t, "creation script with two migrations", fresh, want)

	// An existing database, made from the committed creation script (one migration), then updated.
	existing := testdb.OpenEmpty(t)
	source(t, existing, committed(t, sqlscripts.CreationName))
	if err := migrate.CheckCurrent(context.Background(), existing, both); err == nil {
		t.Fatal("the database already has 0002")
	}
	source(t, existing, update)
	sameSchema(t, "update script", schema(t, existing), schema(t, want))
	sameCatalog(t, "update script", existing, want)
	recorded := query(t, existing, "SELECT filename FROM rw_applied_migrations ORDER BY filename")
	names := migrationNames(t, both)
	sort.Strings(names)
	if !reflect.DeepEqual(recorded, names) {
		t.Errorf("recorded migrations = %v, want %v", recorded, names)
	}
	if err := migrate.CheckCurrent(context.Background(), existing, both); err != nil {
		t.Errorf("startup schema check after the update: %v", err)
	}
	if applied, err := migrate.Apply(context.Background(), existing, both); err != nil || len(applied) != 0 {
		t.Errorf("make migrate after the update applied %v, %v", applied, err)
	}
}
