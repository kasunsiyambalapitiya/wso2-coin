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
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

// storeAsUser is the store on a MySQL user made for the test, with the grants given (each "PRIVILEGES ON table") on the
// test's database and nothing else. The user is dropped when the test ends. Its sessions are set up as the service's
// are (READ COMMITTED, UTC, strict mode).
func storeAsUser(t *testing.T, db *sql.DB, grants ...string) *repository.Store {
	t.Helper()
	base, err := mysql.ParseDSN(os.Getenv(testdb.EnvVar))
	if err != nil {
		t.Fatal(err)
	}
	dbName := scalar[string](t, db, `SELECT DATABASE()`)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	user, password := "rw_test_"+hex.EncodeToString(b[:4]), hex.EncodeToString(b[4:])
	// The names are hex made here, so they can be written into the statements (an account name is no parameter).
	mustExec(t, db, "CREATE USER '"+user+"'@'%' IDENTIFIED BY '"+password+"'")
	t.Cleanup(func() { _, _ = db.Exec("DROP USER IF EXISTS '" + user + "'@'%'") })
	for _, g := range grants {
		mustExec(t, db, "GRANT "+g[:len(g)-len(tableOf(g))]+"`"+dbName+"`."+tableOf(g)+" TO '"+user+"'@'%'")
	}
	cfg := base.Clone()
	cfg.User, cfg.Passwd, cfg.DBName = user, password, dbName
	cfg.ParseTime, cfg.Loc = true, time.UTC
	cfg.Params = map[string]string{
		"time_zone":             "'+00:00'",
		"transaction_isolation": "'READ-COMMITTED'",
		"sql_mode":              "'STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION,ONLY_FULL_GROUP_BY'",
	}
	pool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return repository.New(pool)
}

// tableOf is the table a grant of storeAsUser names: its last word.
func tableOf(grant string) string {
	for i := len(grant) - 1; i >= 0; i-- {
		if grant[i] == ' ' {
			return grant[i+1:]
		}
	}
	return grant
}

// mustExec runs a statement of the test's own on db, or fails the test.
func mustExec(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.Exec(statement); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

// denied reports whether err is MySQL's refusal of a statement for want of a table privilege (1142).
func denied(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1142
}

// The service's database user needs on rw_category_icons only what its statements touch: SELECT for every read and
// every catalog write (the reads and LockCategory join the table, and LockCategory locks the category's row only),
// INSERT and UPDATE to give a category an icon or change it, DELETE to clear one. A user with SELECT alone there, and
// the README's grants on the other catalog tables, can still make, edit, move, retire, restore and delete categories
// (a category's delete takes its icon by the foreign key's cascade) and their sub-categories and activities, and read
// both catalogs; giving a category an icon is what it is refused.
func TestCatalogWritesNeedOnlySelectOnIconsWhenNoIconChanges(t *testing.T) {
	ctx := context.Background()
	db, admin := openAdmin(t)
	s := storeAsUser(t, db,
		"SELECT, INSERT, UPDATE, DELETE ON rw_categories",
		"SELECT, INSERT, UPDATE, DELETE ON rw_subcategories",
		"SELECT, INSERT, UPDATE, DELETE ON rw_activities",
		"SELECT, INSERT ON rw_catalog_audit",
		"SELECT ON rw_claims",
		"SELECT ON rw_category_icons",
	)
	step := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s with SELECT only on rw_category_icons: %v", what, err)
		}
	}

	c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Plain"})
	step("create a category with no icon", err)
	_, _, err = s.UpdateCategory(ctx, ada, c.ID, 1, catalog.CategoryFields{Name: "Plain shelf", KeepIcon: true})
	step("edit it, the icon left out", err)
	_, _, err = s.UpdateCategory(ctx, ada, c.ID, 2, catalog.CategoryFields{Name: "Plain shelf", Caption: "Kept plain"})
	step("edit it, the icon null (there is none)", err)
	_, err = s.MoveCatalogItem(ctx, ada, catalog.KindCategory, c.ID, true)
	step("move it", err)
	_, err = s.RetireCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 4)
	step("retire it", err)
	_, err = s.RestoreCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 5)
	step("restore it", err)
	sub, err := s.CreateSubcategory(ctx, ada, c.ID, catalog.SubcategoryFields{Name: "Shelf"})
	step("create a sub-category under it", err)
	act, err := s.CreateActivity(ctx, ada, sub.ID, fields("Plain activity"))
	step("create an activity", err)
	_, err = s.CreateSubcategory(ctx, ada, "culture", catalog.SubcategoryFields{Name: "Under a seeded category"})
	step("create a sub-category under a seeded category", err)
	_, err = s.AdminCatalog(ctx)
	step("read the manager's catalog", err)
	_, err = s.Catalog(ctx)
	step("read the employee's catalog", err)
	step("delete the activity", s.DeleteCatalogItem(ctx, ada, catalog.KindActivity, act.ID, 1))
	step("delete the sub-category", s.DeleteCatalogItem(ctx, ada, catalog.KindSubcategory, sub.ID, 1))
	step("delete the category", s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 6))
	// The delete of a category that has an icon takes the icon's row by the foreign key's cascade, which needs no
	// privilege of the user's on rw_category_icons.
	iconic, err := admin.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Iconic", Icon: ptr("heart")})
	if err != nil {
		t.Fatal(err)
	}
	step("delete a category that has an icon", s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, iconic.ID, 1))
	if n := iconRows(t, db); n != 0 {
		t.Errorf("%d icon rows after the delete, want none", n)
	}

	// Giving a category an icon is a write of the icons' table: refused without INSERT there, and nothing is left.
	if _, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Iconic", Icon: ptr("heart")}); !denied(err) {
		t.Errorf("create with an icon = %v, want MySQL error 1142", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE id = 'iconic'`); n != 0 {
		t.Error("a refused create left its category")
	}
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 0, catalog.CategoryFields{Name: "Culture", Caption: "Onboarding, safety", Icon: ptr("users")}); !denied(err) {
		t.Errorf("edit that sets an icon = %v, want MySQL error 1142", err)
	}
}

// LockCategory locks the category's row only and reads its icon without a lock. That read is current because every
// icon write holds the category's row lock first: a write that waits for the lock reads the icon as the holder
// committed it, so its audit row shows the icon as it was when it ran, not as it was when it started to wait.
func TestCategoryLockReadsTheIconTheHolderCommitted(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Learning"}) // no children, so it can be retired
	if err != nil {
		t.Fatal(err)
	}

	// Another writer holds the category's row and gives it an icon, as an icon edit does.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT id FROM rw_categories WHERE id = ? FOR UPDATE`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rw_category_icons (category_id, icon) VALUES (?, 'heart')`, c.ID); err != nil {
		t.Fatal(err)
	}

	// A retire of the category waits for the row, then runs once the holder commits.
	var wg sync.WaitGroup
	var retireErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, retireErr = s.RetireCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 1)
	}()
	// It waits inside LockCategory (the holder has the row); innodb_trx does not always list a wait that is still in
	// the optimizer's read of the row, so the process list is what shows it.
	deadline := time.Now().Add(20 * time.Second)
	for scalar[int](t, db, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
		WHERE DB = DATABASE() AND INFO LIKE '-- name: LockCategory %'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the retire never waited for the category's row")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // it is in the statement; make sure it is waiting there, not just starting
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if retireErr != nil {
		t.Fatalf("retire: %v", retireErr)
	}
	rows := audit(t, db, catalog.KindCategory, c.ID)
	if len(rows) != 2 || rows[1].Action != "retired" {
		t.Fatalf("audit = %+v, want created, then retired", rows)
	}
	if before, after := auditIcon(t, db, rows[1].Before.String), auditIcon(t, db, rows[1].After.String); before != "heart" || after != "heart" {
		t.Errorf("the retire's audit icon = %s -> %s, want heart -> heart (the icon the holder committed)", before, after)
	}
}
