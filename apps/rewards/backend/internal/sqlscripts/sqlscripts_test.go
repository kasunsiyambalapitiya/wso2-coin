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

package sqlscripts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalogseed"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

// The committed scripts under resources/ are what DevOps run, so they must be exactly what the generator
// writes from the migrations and the catalog; a migration or a catalog change without make sql fails here.
func TestCommittedScriptsMatchTheGenerator(t *testing.T) {
	want, err := Generate(migrations.FS, catalogseed.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("..", "..", "resources")
	have, err := filepath.Glob(filepath.Join(dir, generatedGlob))
	if err != nil {
		t.Fatal(err)
	}
	wantNames := map[string]bool{}
	for _, f := range want {
		wantNames[f.Name] = true
		got, err := os.ReadFile(filepath.Join(dir, f.Name)) // #nosec G304 -- a fixed directory and a generated name
		switch {
		case os.IsNotExist(err):
			t.Errorf("resources/%s is missing: run make sql", f.Name)
		case err != nil:
			t.Fatal(err)
		case string(got) != f.Content:
			t.Errorf("resources/%s differs from the generator's output: run make sql", f.Name)
		}
	}
	for _, path := range have {
		if name := filepath.Base(path); !wantNames[name] {
			t.Errorf("resources/%s is not generated any more: run make sql", name)
		}
	}
}

func TestQuoteEscapesWhatMySQLReadsAsSyntax(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain", `'plain'`},
		{"", `''`},
		{"it's", `'it''s'`},
		{`''`, `''''''`},
		{`a\b`, `'a\\b'`},
		{`end\`, `'end\\'`},
		{`\'`, `'\\'''`},
		{"two\nlines", `'two\nlines'`},
		{"cr\r", `'cr\r'`},
		{"nul\x00", `'nul\0'`},
		{"ctrl-z\x1a", `'ctrl-z\Z'`},
		{`Won it? Claim "Win a hackathon" instead.`, `'Won it? Claim "Win a hackathon" instead.'`},
		{"සිංහල – 🎉", "'සිංහල – 🎉'"},
	} {
		if got := quote(tc.in); got != tc.want {
			t.Errorf("quote(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestOptionalValuesAreNULLWhenAbsent(t *testing.T) {
	three := 3
	if got := optText(""); got != "NULL" {
		t.Errorf("optText(empty) = %s, want NULL", got)
	}
	if got := optText("Once"); got != "'Once'" {
		t.Errorf("optText(Once) = %s", got)
	}
	if got := optInt(nil); got != "NULL" {
		t.Errorf("optInt(nil) = %s, want NULL", got)
	}
	if got := optInt(&three); got != "3" {
		t.Errorf("optInt(3) = %s", got)
	}
	if got, want := boolean(true)+boolean(false), "TRUEFALSE"; got != want {
		t.Errorf("boolean = %s, want %s", got, want)
	}
}

func miniSeed() repository.CatalogSeed {
	one := 1
	return repository.CatalogSeed{
		Categories: []repository.SeedCategory{
			{ID: "house", Name: "House", Caption: "Roles and wins"},
			{ID: "odd", Name: `O'Neil \ Co`, Caption: ""},
		},
		Subcategories: []repository.SeedSubcategory{
			{ID: "house-roles", CategoryID: "house", Name: "Roles"},
		},
		Activities: []repository.SeedActivity{
			{ID: "plain", SubcategoryID: "house-roles", Name: "Plain", Coins: 5, Approver: catalog.ApproverPeopleOps},
			{ID: "everything", SubcategoryID: "house-roles", Name: "It's a \"name\"\nwith a break", Hint: `a\b 'c'`,
				LimitText: "Once", Coins: 8, MaxPerYear: &one, Approver: catalog.ApproverAutomatic, EventGroup: "hackathon"},
		},
	}
}

func TestCatalogSQLIsGuardedAndTakesTheSeedsValues(t *testing.T) {
	got, err := catalogSQL(miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	const want = `SET @rw_catalog_empty = (SELECT COUNT(*) = 0 FROM rw_categories);
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'house', 'House', 'Roles and wins', 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_categories (id, name, caption, sort_order, active)
SELECT 'odd', 'O''Neil \\ Co', '', 2, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_subcategories (id, category_id, name, sort_order, active)
SELECT 'house-roles', 'house', 'Roles', 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'plain', 'house-roles', 'Plain', NULL, 5, NULL, NULL, 'PEOPLE_OPS', NULL, FALSE, 1, TRUE
FROM DUAL WHERE @rw_catalog_empty;
INSERT INTO rw_activities (id, subcategory_id, name, hint, coins, max_per_year, limit_text, approver, event_group, automatic, sort_order, active)
SELECT 'everything', 'house-roles', 'It''s a "name"\nwith a break', 'a\\b ''c''', 8, 1, 'Once', 'AUTOMATIC', 'hackathon', TRUE, 2, TRUE
FROM DUAL WHERE @rw_catalog_empty;
`
	if got != want {
		t.Errorf("catalog SQL:\n%s\nwant:\n%s", got, want)
	}
}

// Every insert of the catalog carries the guard, so a re-run cannot bring back a deleted or changed row, and the
// variable is read before the first insert (the first insert makes the catalog non-empty).
func TestEveryCatalogInsertIsGuarded(t *testing.T) {
	got, err := catalogSQL(catalogseed.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	stmts := strings.Split(strings.TrimSuffix(got, ";\n"), ";\n")
	if !strings.HasPrefix(stmts[0], "SET @rw_catalog_empty = (SELECT COUNT(*) = 0 FROM rw_categories)") {
		t.Fatalf("first statement is %q, want the capture of @rw_catalog_empty", stmts[0])
	}
	c := catalogseed.Catalog
	if want := 1 + len(c.Categories) + len(c.Subcategories) + len(c.Activities); len(stmts) != want {
		t.Fatalf("%d statements, want %d", len(stmts), want)
	}
	for _, s := range stmts[1:] {
		if !strings.HasPrefix(s, "INSERT INTO rw_") || !strings.HasSuffix(s, "\nFROM DUAL WHERE @rw_catalog_empty") {
			t.Errorf("statement is not a guarded insert:\n%s", s)
		}
	}
}

func TestCatalogSQLRefusesAnInvalidSeed(t *testing.T) {
	if _, err := catalogSQL(repository.CatalogSeed{}); err == nil {
		t.Error("an empty seed was accepted")
	}
	bad := miniSeed()
	bad.Activities[0].Coins = 0
	if _, err := catalogSQL(bad); err == nil || !strings.Contains(err.Error(), "plain") {
		t.Errorf("err = %v, want one that names the activity", err)
	}
}

const licenceStart = "-- Copyright (c) 2026 WSO2 LLC."

func twoMigrations() fstest.MapFS {
	return fstest.MapFS{
		"0001_first.sql":  {Data: []byte(licenceStart + " (https://www.wso2.com).\n--\n-- Licensed.\n\n-- First schema.\nCREATE TABLE IF NOT EXISTS rw_a (id INT);\n")},
		"0002_second.sql": {Data: []byte("-- Second change.\nCREATE TABLE IF NOT EXISTS rw_b (id INT);\n-- trailing note\n")},
		"0003_third.sql":  {Data: []byte("CREATE TABLE IF NOT EXISTS rw_c (id INT);\nALTER TABLE rw_c ADD COLUMN x INT;")},
		"embed.go":        {Data: []byte("package migrations")},
	}
}

func byName(t *testing.T, files []File) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, f := range files {
		if _, dup := m[f.Name]; dup {
			t.Fatalf("file %s generated twice", f.Name)
		}
		m[f.Name] = f.Content
	}
	return m
}

// inOrder reports whether every needle appears in text, in the given order, and the first one that does not.
func inOrder(text string, needles ...string) (missing string, ok bool) {
	pos := 0
	for _, n := range needles {
		i := strings.Index(text[pos:], n)
		if i < 0 {
			return n, false
		}
		pos += i + len(n)
	}
	return "", true
}

func TestCreationScript(t *testing.T) {
	files, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	creation, ok := byName(t, files)[CreationName]
	if !ok {
		t.Fatalf("no %s in %v", CreationName, files)
	}
	if !strings.HasPrefix(creation, licenceStart) {
		t.Errorf("no licence header: %.80q", creation)
	}
	cat, _ := catalogSQL(miniSeed())
	if missing, ok := inOrder(creation,
		"SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;\n",
		"SET time_zone = '+00:00';\n",
		migrate.TrackingTable+";\n",
		"CREATE TABLE IF NOT EXISTS rw_a (id INT);\n",
		"INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0001_first.sql');\n",
		"CREATE TABLE IF NOT EXISTS rw_b (id INT);\n",
		"INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0002_second.sql');\n",
		"ALTER TABLE rw_c ADD COLUMN x INT;\n",
		"INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('0003_third.sql');\n",
		cat,
	); !ok {
		t.Errorf("creation script lacks %q in its place:\n%s", missing, creation)
	}
	if !strings.HasSuffix(creation, cat) {
		t.Errorf("creation script does not end with the catalog: %.200q", creation[len(creation)-200:])
	}
	for _, want := range []string{"0003_third.sql", "run `make sql`", "schema owner", "rw_applied_migrations"} {
		if !strings.Contains(creation, want) {
			t.Errorf("header does not mention %q", want)
		}
	}
}

// A migration's own licence block is dropped (the script carries one at its head); anything else of the file is
// kept, comments included.
func TestMigrationBodiesKeepTheirCommentsButNotTheirLicence(t *testing.T) {
	files, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	creation := byName(t, files)[CreationName]
	if n := strings.Count(creation, licenceStart); n != 1 {
		t.Errorf("licence appears %d times, want 1", n)
	}
	for _, want := range []string{"-- First schema.\n", "-- Second change.\n", "-- trailing note\n"} {
		if !strings.Contains(creation, want) {
			t.Errorf("comment %q was dropped", want)
		}
	}
}

func TestUpdateScripts(t *testing.T) {
	files, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	got := byName(t, files)
	if len(got) != 3 {
		t.Fatalf("generated %d files, want the creation script and two update scripts: %v", len(got), files)
	}
	for _, tc := range []struct {
		name, migration, body, other string
	}{
		{"wso2_coin_rewards_table_update_0002_second.sql", "0002_second.sql", "CREATE TABLE IF NOT EXISTS rw_b (id INT);\n", "rw_c"},
		{"wso2_coin_rewards_table_update_0003_third.sql", "0003_third.sql", "ALTER TABLE rw_c ADD COLUMN x INT;\n", "rw_b"},
	} {
		text, ok := got[tc.name]
		if !ok {
			t.Errorf("no %s", tc.name)
			continue
		}
		if !strings.HasPrefix(text, licenceStart) {
			t.Errorf("%s: no licence header", tc.name)
		}
		if missing, ok := inOrder(text,
			"SET NAMES utf8mb4 COLLATE utf8mb4_0900_ai_ci;\n",
			migrate.TrackingTable+";\n",
			tc.body,
			"INSERT IGNORE INTO rw_applied_migrations (filename) VALUES ('"+tc.migration+"');\n",
		); !ok {
			t.Errorf("%s lacks %q in its place:\n%s", tc.name, missing, text)
		}
		if strings.Contains(text, tc.other) || strings.Contains(text, "rw_a (id") || strings.Contains(text, "@rw_catalog_empty") {
			t.Errorf("%s holds more than its own migration:\n%s", tc.name, text)
		}
		for _, want := range []string{tc.migration, "run `make sql`", "schema owner", "safe to run twice only as far as the migration itself is"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: header does not mention %q", tc.name, want)
			}
		}
	}
}

func TestOneMigrationHasNoUpdateScript(t *testing.T) {
	files, err := Generate(fstest.MapFS{"0001_first.sql": twoMigrations()["0001_first.sql"]}, miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name != CreationName {
		t.Errorf("files = %v, want only %s", files, CreationName)
	}
}

func TestGenerateIsDeterministicAndSorted(t *testing.T) {
	a, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) {
		t.Fatalf("%d files, then %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Errorf("file %s differs between two runs", a[i].Name)
		}
		if i > 0 && a[i-1].Name >= a[i].Name {
			t.Errorf("files not sorted: %s before %s", a[i-1].Name, a[i].Name)
		}
	}
}

func TestGenerateRefusesWhatCannotBeScripted(t *testing.T) {
	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
		want string
	}{
		{"no migrations", fstest.MapFS{}, "no migration"},
		{"a bad file name", fstest.MapFS{"first.sql": {Data: []byte("SELECT 1;")}}, "NNNN_lower_snake.sql"},
		{"two files with one number", fstest.MapFS{"0001_a.sql": {Data: []byte("SELECT 1;")}, "0001_b.sql": {Data: []byte("SELECT 1;")}}, "share number"},
		// The migrator runs a file as one batch, but the script runs them one after another: a file with no final
		// semicolon would run into the tracking insert that follows it.
		{"no final semicolon", fstest.MapFS{"0001_a.sql": {Data: []byte("SELECT 1")}}, "0001_a.sql"},
		{"only comments after the last statement", fstest.MapFS{"0001_a.sql": {Data: []byte("SELECT 1\n-- done;\n")}}, "0001_a.sql"},
		{"an empty file", fstest.MapFS{"0001_a.sql": {Data: []byte("-- nothing here\n")}}, "0001_a.sql"},
	} {
		if _, err := Generate(tc.fsys, miniSeed()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", tc.name, err, tc.want)
		}
	}
	if _, err := Generate(twoMigrations(), repository.CatalogSeed{}); err == nil {
		t.Error("an empty catalog was accepted")
	}
}

func TestWriteReplacesGeneratedFilesAndLeavesOthers(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "wso2_coin_rewards_table_update_0009_gone.sql")
	other := filepath.Join(dir, "notes.sql")
	for _, p := range []string{stale, other, filepath.Join(dir, CreationName)} {
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := Generate(twoMigrations(), miniSeed())
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, files); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale generated file kept: %v", err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "old" { // #nosec G304 -- a temp dir
		t.Errorf("a file that is not generated was touched: %q, %v", b, err)
	}
	for _, f := range files {
		if b, err := os.ReadFile(filepath.Join(dir, f.Name)); err != nil || string(b) != f.Content { // #nosec G304 -- a temp dir
			t.Errorf("%s not written as generated: %v", f.Name, err)
		}
	}
}
