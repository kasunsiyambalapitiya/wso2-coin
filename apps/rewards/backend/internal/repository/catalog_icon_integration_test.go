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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// storedIcon is the category's icon column: "NULL" for none.
func storedIcon(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	v := scalar[sql.NullString](t, db, `SELECT icon FROM rw_categories WHERE id = ?`, id)
	if !v.Valid {
		return "NULL"
	}
	return v.String
}

// auditIcon is the icon key of an audit row's JSON: "NULL" for a JSON null, "MISSING" when the key is not there.
func auditIcon(t *testing.T, db *sql.DB, doc string) string {
	t.Helper()
	if scalar[int](t, db, `SELECT JSON_CONTAINS_PATH(CAST(? AS JSON), 'one', '$.icon')`, doc) != 1 {
		return "MISSING"
	}
	if scalar[string](t, db, `SELECT JSON_TYPE(JSON_EXTRACT(CAST(? AS JSON), '$.icon'))`, doc) == "NULL" {
		return "NULL"
	}
	return jsonValue(t, db, doc, "$.icon")
}

// adminCategory is one category of the manager's tree.
func adminCategory(t *testing.T, s *repository.Store, id string) repository.AdminCategory {
	t.Helper()
	tree, err := s.AdminCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range tree {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("category %s is not in the admin catalog", id)
	return repository.AdminCategory{}
}

// 0005 adds rw_categories.icon after caption: an ASCII name of up to 64 characters compared byte for byte, NULL for
// none, with no default; the seeded categories have none (no backfill).
func TestCategoryIconColumn(t *testing.T) {
	db, _ := openAdmin(t)
	var after, typ, charset, collation, nullable string
	var dflt sql.NullString
	err := db.QueryRow(`SELECT
		(SELECT c2.COLUMN_NAME FROM information_schema.COLUMNS c2
		 WHERE c2.TABLE_SCHEMA = c.TABLE_SCHEMA AND c2.TABLE_NAME = c.TABLE_NAME AND c2.ORDINAL_POSITION = c.ORDINAL_POSITION - 1),
		c.COLUMN_TYPE, c.CHARACTER_SET_NAME, c.COLLATION_NAME, c.IS_NULLABLE, c.COLUMN_DEFAULT
		FROM information_schema.COLUMNS c
		WHERE c.TABLE_SCHEMA = DATABASE() AND c.TABLE_NAME = 'rw_categories' AND c.COLUMN_NAME = 'icon'`).
		Scan(&after, &typ, &charset, &collation, &nullable, &dflt)
	if err != nil {
		t.Fatalf("rw_categories.icon: %v", err)
	}
	if after != "caption" || typ != "varchar(64)" || charset != "ascii" || collation != "ascii_bin" || nullable != "YES" || dflt.Valid {
		t.Errorf("icon is after %s, %s %s %s, nullable %s, default %v; want after caption, varchar(64) ascii ascii_bin, NULL, no default",
			after, typ, charset, collation, nullable, dflt)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE icon IS NOT NULL`); n != 0 {
		t.Errorf("%d seeded categories have an icon, want none", n)
	}
}

// A create stores the icon it is given, or NULL; the answer, the manager's tree and the employee's catalog carry it,
// and the created audit row has it under "icon" (null for none). A bad icon is refused before anything is written.
func TestCreateCategoryIcon(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)

	withIcon, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Learning", Caption: "Grow", Icon: ptr("graduation-cap")})
	if err != nil || withIcon.Icon != "graduation-cap" || withIcon.Version != 1 {
		t.Fatalf("create with an icon = %+v, %v; want icon graduation-cap at version 1", withIcon, err)
	}
	plain, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Wellbeing"})
	if err != nil || plain.Icon != "" {
		t.Fatalf("create with no icon = %+v, %v; want no icon", plain, err)
	}
	// A create has no icon to keep, so KeepIcon makes none.
	kept, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Kept", Icon: ptr("ignored"), KeepIcon: true})
	if err != nil || kept.Icon != "" {
		t.Fatalf("create with KeepIcon = %+v, %v; want no icon", kept, err)
	}
	for id, want := range map[string]string{withIcon.ID: "graduation-cap", plain.ID: "NULL", kept.ID: "NULL"} {
		if got := storedIcon(t, db, id); got != want {
			t.Errorf("%s: stored icon %s, want %s", id, got, want)
		}
		rows := audit(t, db, catalog.KindCategory, id)
		if len(rows) != 1 || rows[0].Action != "created" {
			t.Fatalf("%s: audit %+v, want one created row", id, rows)
		}
		if got := auditIcon(t, db, rows[0].After.String); got != want {
			t.Errorf("%s: created audit icon %s, want %s", id, got, want)
		}
	}
	if got := adminCategory(t, s, withIcon.ID).Icon; got != "graduation-cap" {
		t.Errorf("admin tree icon = %q, want graduation-cap", got)
	}
	if got := adminCategory(t, s, "culture").Icon; got != "" {
		t.Errorf("a seeded category's icon = %q, want none", got)
	}

	// The employee's catalog shows a category with an active activity: give the new one a shelf.
	mustActivity(t, s, mustSubcategory(t, s, withIcon.ID, "Courses"), "External course")
	tree, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	icons := map[string]string{}
	for _, c := range tree {
		icons[c.ID] = c.Icon
	}
	if icons[withIcon.ID] != "graduation-cap" || icons["culture"] != "" {
		t.Errorf("employee catalog icons = %v, want graduation-cap for %s and none for culture", icons, withIcon.ID)
	}

	var fe *catalog.FieldError
	if _, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Bad icon", Icon: ptr("Graduation Cap")}); !errors.As(err, &fe) || fe.Code != catalog.CodeIconInvalid {
		t.Errorf("create with a bad icon = %v, want icon_invalid", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE id = 'bad-icon'`); n != 0 {
		t.Error("a refused create left a row")
	}
}

// An edit that leaves the icon out (KeepIcon) keeps it; null (Icon nil) clears it; a name sets it. An edit that changes
// only the icon is an edit: one updated audit row with the icon before and after, and a version. An edit that leaves
// the icon as it is (kept, or set to the one it has, or cleared when there is none) with the same name and caption
// changes nothing.
func TestUpdateCategoryIcon(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	edit := func(version int, f catalog.CategoryFields) (*repository.AdminCategory, bool) {
		t.Helper()
		c, changed, err := s.UpdateCategory(ctx, ada, "culture", version, f)
		if err != nil {
			t.Fatalf("edit at version %d with %+v: %v", version, f, err)
		}
		return c, changed
	}
	same := func(icon *string, keep bool) catalog.CategoryFields {
		return catalog.CategoryFields{Name: "Culture", Caption: "Onboarding, safety", Icon: icon, KeepIcon: keep}
	}
	rows := func() []auditRow { return audit(t, db, catalog.KindCategory, "culture") }

	// No icon yet: leaving it out or clearing it, with the same name and caption, changes nothing.
	if c, changed := edit(0, same(nil, true)); changed || c.Version != 0 || c.Icon != "" {
		t.Fatalf("kept no icon = %+v, changed %v; want unchanged at version 0", c, changed)
	}
	if c, changed := edit(0, same(nil, false)); changed || c.Version != 0 || c.Icon != "" {
		t.Fatalf("cleared no icon = %+v, changed %v; want unchanged at version 0", c, changed)
	}
	if n := len(rows()); n != 0 {
		t.Fatalf("%d audit rows after edits that changed nothing", n)
	}

	// Only the icon set: an edit.
	c, changed := edit(0, same(ptr("users"), false))
	if !changed || c.Version != 1 || c.Icon != "users" || storedIcon(t, db, "culture") != "users" {
		t.Fatalf("set the icon = %+v, changed %v; want icon users at version 1", c, changed)
	}
	r := rows()
	if len(r) != 1 || r[0].Action != "updated" || auditIcon(t, db, r[0].Before.String) != "NULL" || auditIcon(t, db, r[0].After.String) != "users" {
		t.Fatalf("audit after setting the icon = %+v, want one updated row, icon null -> users", r)
	}
	if jsonValue(t, db, r[0].Before.String, "$.name") != "Culture" || jsonValue(t, db, r[0].After.String, "$.caption") != "Onboarding, safety" {
		t.Errorf("the audit row lost the other fields: %+v", r[0])
	}

	// The same icon again, or the icon left out, with the same name and caption: nothing.
	if c, changed := edit(1, same(ptr("users"), false)); changed || c.Version != 1 || c.Icon != "users" {
		t.Fatalf("set the same icon = %+v, changed %v; want unchanged at version 1", c, changed)
	}
	if c, changed := edit(1, same(ptr("Not An Icon"), true)); changed || c.Version != 1 || c.Icon != "users" {
		t.Fatalf("kept the icon = %+v, changed %v; want unchanged at version 1 with icon users", c, changed)
	}

	// The icon left out while the name changes: the icon stays.
	c, changed = edit(1, catalog.CategoryFields{Name: "Culture and care", Caption: "Onboarding, safety", KeepIcon: true})
	if !changed || c.Version != 2 || c.Name != "Culture and care" || c.Icon != "users" || storedIcon(t, db, "culture") != "users" {
		t.Fatalf("rename keeping the icon = %+v, changed %v; want icon users at version 2", c, changed)
	}
	r = rows()
	if len(r) != 2 || auditIcon(t, db, r[1].Before.String) != "users" || auditIcon(t, db, r[1].After.String) != "users" {
		t.Fatalf("audit of the rename = %+v, want icon users before and after", r)
	}

	// Another icon, then null: each an edit.
	if c, _ := edit(2, catalog.CategoryFields{Name: "Culture and care", Caption: "Onboarding, safety", Icon: ptr("heart-handshake")}); c.Version != 3 || c.Icon != "heart-handshake" {
		t.Fatalf("change the icon = %+v; want heart-handshake at version 3", c)
	}
	c, changed = edit(3, catalog.CategoryFields{Name: "Culture and care", Caption: "Onboarding, safety"})
	if !changed || c.Version != 4 || c.Icon != "" || storedIcon(t, db, "culture") != "NULL" {
		t.Fatalf("clear the icon = %+v, changed %v; want no icon at version 4", c, changed)
	}
	r = rows()
	if len(r) != 4 || auditIcon(t, db, r[3].Before.String) != "heart-handshake" || auditIcon(t, db, r[3].After.String) != "NULL" {
		t.Fatalf("audit of the clear = %+v, want icon heart-handshake -> null", r)
	}
	if got := adminCategory(t, s, "culture"); got.Icon != "" || got.Version != 4 {
		t.Errorf("admin tree = %+v, want no icon at version 4", got)
	}

	// A bad icon is refused before anything is written, and a stale version is stale whatever the icon.
	var fe *catalog.FieldError
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 4, catalog.CategoryFields{Name: "Culture", Icon: ptr("")}); !errors.As(err, &fe) || fe.Code != catalog.CodeIconInvalid {
		t.Errorf("edit with an empty icon = %v, want icon_invalid", err)
	}
	if _, _, err := s.UpdateCategory(ctx, ada, "culture", 3, catalog.CategoryFields{Name: "Culture", Icon: ptr("users")}); !errors.Is(err, repository.ErrVersionConflict) {
		t.Errorf("stale edit of the icon = %v, want ErrVersionConflict", err)
	}
	if n := len(rows()); n != 4 {
		t.Errorf("%d audit rows after two refused edits, want 4", n)
	}
}

// A retire, a restore and a move keep the icon, and their audit rows carry it like the other fields.
func TestCategoryIconSurvivesOtherWrites(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	c, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Learning", Icon: ptr("graduation-cap")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveCatalogItem(ctx, ada, catalog.KindCategory, c.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := storedIcon(t, db, c.ID); got != "graduation-cap" {
		t.Errorf("icon after retire, restore and move = %s, want graduation-cap", got)
	}
	for _, r := range audit(t, db, catalog.KindCategory, c.ID)[1:] {
		if auditIcon(t, db, r.Before.String) != "graduation-cap" || auditIcon(t, db, r.After.String) != "graduation-cap" {
			t.Errorf("%s audit row icon = %s -> %s, want graduation-cap both", r.Action, auditIcon(t, db, r.Before.String), auditIcon(t, db, r.After.String))
		}
	}
	if err := s.DeleteCatalogItem(ctx, ada, catalog.KindCategory, c.ID, 4); err != nil {
		t.Fatal(err)
	}
	r := audit(t, db, catalog.KindCategory, c.ID)
	if last := r[len(r)-1]; last.Action != "deleted" || auditIcon(t, db, last.Before.String) != "graduation-cap" {
		t.Errorf("deleted audit row = %+v, want the icon before", last)
	}
}

// The icon over the routes and the real store: a create with an icon, with null and with none; a bad icon is 400
// icon_invalid and writes nothing; an edit that leaves the icon out keeps it, null clears it, a name sets it, and one
// that changes only the icon is an edit with a version and a history entry that shows it. GET /admin/catalog and
// GET /catalog always carry icon, null for none.
func TestCategoryIconOverTheRoutes(t *testing.T) {
	_, s := openAdmin(t)
	a := newAdminHTTP(t, s)

	if cat := a.expect(201, "", "POST", "/admin/categories", `{"name": "Learning", "caption": "Grow", "icon": "graduation-cap"}`); cat["icon"] != "graduation-cap" {
		t.Fatalf("created with an icon = %v", cat)
	}
	for _, body := range []string{`{"name": "Wellbeing", "caption": "", "icon": null}`, `{"name": "Giving", "caption": ""}`} {
		if cat := a.expect(201, "", "POST", "/admin/categories", body); cat["icon"] != nil {
			t.Fatalf("%s: created = %v, want icon null", body, cat)
		} else if _, present := cat["icon"]; !present {
			t.Fatalf("%s: created = %v, want icon present as null", body, cat)
		}
	}
	for _, bad := range []string{`""`, `"Graduation-Cap"`, `"graduation cap"`, `"-cap"`, `"cap-"`, `"a--b"`, `"` + strings.Repeat("a", 65) + `"`} {
		out := a.expect(400, "icon_invalid", "POST", "/admin/categories", `{"name": "Refused", "caption": "", "icon": `+bad+`}`)
		if out["message"] != "Choose an icon from the list, or none." {
			t.Errorf("icon %s: message %v", bad, out["message"])
		}
	}
	a.expect(400, "", "POST", "/admin/categories", `{"name": "Refused", "caption": "", "icon": 7}`)
	a.expect(400, "icon_invalid", "PUT", "/admin/categories/learning", `{"version": 1, "name": "Learning", "caption": "Grow", "icon": "UPPER"}`)
	if a.version("learning") != 1 {
		t.Fatalf("a refused edit wrote: %v", a.item("learning"))
	}

	// Left out: kept, and with the same name and caption nothing changes.
	if got := a.expect(200, "", "PUT", "/admin/categories/learning", `{"version": 1, "name": "Learning", "caption": "Grow"}`); got["icon"] != "graduation-cap" || got["version"] != float64(1) {
		t.Fatalf("edit with the icon left out = %v, want it kept at version 1", got)
	}
	// Only the icon: an edit.
	if got := a.expect(200, "", "PUT", "/admin/categories/learning", `{"version": 1, "name": "Learning", "caption": "Grow", "icon": "book-open"}`); got["icon"] != "book-open" || got["version"] != float64(2) {
		t.Fatalf("edit of the icon alone = %v, want book-open at version 2", got)
	}
	// A rename that leaves it out keeps it; null clears it.
	if got := a.expect(200, "", "PUT", "/admin/categories/learning", `{"version": 2, "name": "Learning and growth", "caption": "Grow"}`); got["icon"] != "book-open" || got["version"] != float64(3) {
		t.Fatalf("rename with the icon left out = %v, want book-open at version 3", got)
	}
	got := a.expect(200, "", "PUT", "/admin/categories/learning", `{"version": 3, "name": "Learning and growth", "caption": "Grow", "icon": null}`)
	if v, present := got["icon"]; !present || v != nil || got["version"] != float64(4) {
		t.Fatalf("edit with icon null = %v, want icon null at version 4", got)
	}
	a.expect(409, "version_conflict", "PUT", "/admin/categories/learning", `{"version": 3, "name": "Learning and growth", "caption": "Grow", "icon": "heart"}`)

	// The history of the icon-only edit shows the icon before and after.
	hist := a.expect(200, "", "GET", "/admin/catalog/audit?entityType=CATEGORY&entityId=learning", "")
	items := hist["items"].([]any)
	if hist["total"] != float64(4) {
		t.Fatalf("history of learning: %v", hist)
	}
	iconOnly := items[2].(map[string]any) // newest first: cleared, renamed, icon only, created
	before, after := iconOnly["before"].(map[string]any), iconOnly["after"].(map[string]any)
	if iconOnly["action"] != "updated" || before["icon"] != "graduation-cap" || after["icon"] != "book-open" || before["name"] != after["name"] {
		t.Errorf("icon-only edit in the history = %v", iconOnly)
	}
	if created := items[3].(map[string]any)["after"].(map[string]any); created["icon"] != "graduation-cap" {
		t.Errorf("created.after = %v", created)
	}
	if cleared := items[0].(map[string]any)["after"].(map[string]any); cleared["icon"] != nil {
		t.Errorf("cleared.after = %v", cleared)
	}

	// The manager's tree: every category carries icon.
	a.expect(200, "", "PUT", "/admin/categories/culture", `{"version": 0, "name": "Culture", "caption": "Onboarding, safety", "icon": "users"}`)
	_, tree := a.do(http.MethodGet, "/admin/catalog", "")
	for _, c := range tree["categories"].([]any) {
		cat := c.(map[string]any)
		want := map[string]any{"culture": "users"}[cat["id"].(string)]
		if v, present := cat["icon"]; !present || v != want {
			t.Errorf("admin tree %s icon = %v (present %v), want %v", cat["id"], v, present, want)
		}
	}

	// The employee's catalog: the same, for the categories it shows.
	h := handler.NewCatalogHandler(s, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0)
	r := gin.New()
	r.GET("/catalog", h.Get)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/catalog", nil))
	var catalogBody struct {
		Categories []map[string]any `json:"categories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catalogBody); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("GET /catalog: %d %s, %v", rec.Code, rec.Body, err)
	}
	seen := 0
	for _, cat := range catalogBody.Categories {
		want := map[string]any{"culture": "users"}[cat["id"].(string)]
		if v, present := cat["icon"]; !present || v != want {
			t.Errorf("catalog %s icon = %v (present %v), want %v", cat["id"], v, present, want)
		}
		seen++
	}
	if seen != 3 {
		t.Errorf("GET /catalog showed %d categories, want the 3 seeded ones", seen)
	}
}
