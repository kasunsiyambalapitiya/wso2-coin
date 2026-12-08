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
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// adminHTTP is the catalog routes (the handler, as cmd/server mounts it) over the real store, for the caller ada.
type adminHTTP struct {
	t *testing.T
	r *gin.Engine
}

func newAdminHTTP(t *testing.T, s *repository.Store) *adminHTTP {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prev := slog.Default() // the catalog_changed line of each write stays out of the test output
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := handler.NewAdminCatalogHandler(s)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		u := &reqctx.User{Email: ada.Email, UserID: "u-ada", FirstName: "Ada", LastName: "Admin"}
		c.Request = c.Request.WithContext(reqctx.WithUser(c.Request.Context(), u))
	})
	r.GET("/admin/catalog", h.Tree)
	r.GET("/admin/catalog/audit", h.Audit)
	r.POST("/admin/categories", h.CreateCategory)
	r.PUT("/admin/categories/:id", h.UpdateCategory)
	r.POST("/admin/subcategories", h.CreateSubcategory)
	r.PUT("/admin/subcategories/:id", h.UpdateSubcategory)
	r.POST("/admin/activities", h.CreateActivity)
	r.PUT("/admin/activities/:id", h.UpdateActivity)
	for seg, k := range map[string]catalog.Kind{"categories": catalog.KindCategory, "subcategories": catalog.KindSubcategory, "activities": catalog.KindActivity} {
		r.POST("/admin/"+seg+"/:id/move", h.Move(k))
		r.POST("/admin/"+seg+"/:id/retirement", h.Retire(k))
		r.POST("/admin/"+seg+"/:id/restoration", h.Restore(k))
		r.DELETE("/admin/"+seg+"/:id", h.Delete(k))
	}
	return &adminHTTP{t, r}
}

// do serves one request and returns the status and the JSON object of the answer (nil for no body).
func (a *adminHTTP) do(method, path, body string) (int, map[string]any) {
	a.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.r.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			a.t.Fatalf("%s %s: answer %q: %v", method, path, rec.Body, err)
		}
	}
	return rec.Code, out
}

// expect fails unless the request answers status and, for a refusal, errorCode.
func (a *adminHTTP) expect(status int, code, method, path, body string) map[string]any {
	a.t.Helper()
	got, out := a.do(method, path, body)
	if got != status || (status >= 400 && out["errorCode"] != code && !(code == "" && out["errorCode"] == nil)) {
		a.t.Fatalf("%s %s: %d %v, want %d %q", method, path, got, out, status, code)
	}
	return out
}

// item finds a category, sub-category or activity by id in the tree the route answers.
func (a *adminHTTP) item(id string) map[string]any {
	a.t.Helper()
	_, tree := a.do(http.MethodGet, "/admin/catalog", "")
	var found map[string]any
	var walk func(nodes any)
	walk = func(nodes any) {
		for _, n := range nodes.([]any) {
			m := n.(map[string]any)
			if m["id"] == id {
				found = m
			}
			for _, key := range []string{"subcategories", "activities"} {
				if kids, ok := m[key]; ok {
					walk(kids)
				}
			}
		}
	}
	walk(tree["categories"])
	if found == nil {
		a.t.Fatalf("%s is not in the tree", id)
	}
	return found
}

func (a *adminHTTP) version(id string) int { return int(a.item(id)["version"].(float64)) }

// The catalog routes over the real store, one item through its whole life: every refusal the store makes comes out
// with the status and errorCode of the contract, a stale version is told from a missing one, a retire that
// changes nothing is 204 like one that does, and the history lists every change newest first.
func TestAdminCatalogRoutesOverTheStore(t *testing.T) {
	_, s := openAdmin(t)
	a := newAdminHTTP(t, s)

	// The tree: a seeded item is at version 0; tenure is automatic; nothing is claimed yet.
	if fm := a.item("fire-marshal"); fm["version"] != float64(0) || fm["claimed"] != false || fm["automatic"] != false || fm["active"] != true {
		t.Fatalf("fire-marshal = %v", fm)
	}
	if tenure := a.item("tenure-3-months"); tenure["automatic"] != true || tenure["approver"] != "AUTOMATIC" {
		t.Fatalf("tenure = %v", tenure)
	}

	// Create a category, a sub-category and an activity: 201, ids from the names, version 1.
	cat := a.expect(201, "", "POST", "/admin/categories", `{"name": "Learning", "caption": "Grow"}`)
	if cat["id"] != "learning" || cat["version"] != float64(1) || cat["active"] != true || len(cat["subcategories"].([]any)) != 0 {
		t.Fatalf("created category = %v", cat)
	}
	a.expect(201, "", "POST", "/admin/subcategories", `{"categoryId": "learning", "name": "Courses"}`)
	act := a.expect(201, "", "POST", "/admin/activities",
		`{"subcategoryId": "courses", "name": "Fire warden", "hint": " Ask your lead ", "coins": 5, "maxPerYear": 2, "limitText": null, "approver": "LEAD", "hackathon": false}`)
	if act["id"] != "fire-warden" || act["hint"] != "Ask your lead" || act["limitText"] != nil || act["maxPerYear"] != float64(2) || act["version"] != float64(1) || act["claimed"] != false {
		t.Fatalf("created activity = %v", act)
	}

	// Refusals: a rule (400 with its code), an unknown parent (404), a missing and a stale version, an automatic activity.
	a.expect(400, "name_required", "POST", "/admin/categories", `{"name": "   ", "caption": ""}`)
	// activity builds a complete body (every field the contract requires) with the given name, coins and approver.
	activity := func(name string, coins int, approver string) string {
		return fmt.Sprintf(`"name": %q, "hint": null, "coins": %d, "maxPerYear": null, "limitText": null, "approver": %q, "hackathon": false}`, name, coins, approver)
	}
	a.expect(400, "approver_not_allowed", "POST", "/admin/activities", `{"subcategoryId": "courses", `+activity("X", 1, "AUTOMATIC"))
	a.expect(400, "coins_out_of_range", "POST", "/admin/activities", `{"subcategoryId": "courses", `+activity("X", 0, "LEAD"))
	a.expect(404, "", "POST", "/admin/subcategories", `{"categoryId": "nowhere", "name": "X"}`)
	a.expect(404, "", "PUT", "/admin/activities/nowhere", `{"version": 0, `+activity("X", 1, "LEAD"))
	a.expect(400, "", "PUT", "/admin/activities/fire-warden", `{`+activity("X", 1, "LEAD"))                                  // no version
	a.expect(400, "", "PUT", "/admin/activities/fire-warden", `{"version": 1, "name": "X", "coins": 1, "approver": "LEAD"}`) // no hint, yearly limit, limit wording or hackathon
	a.expect(400, "", "POST", "/admin/categories", `{"name": "X"}`)                                                          // no caption
	a.expect(409, "automatic_activity", "PUT", "/admin/activities/tenure-3-months", `{"version": 0, `+activity("X", 1, "LEAD"))
	// The activity as GET /admin/catalog shows it, sent back unchanged (its approver is AUTOMATIC), and one the field
	// rules would refuse: 409 for the activity, not 400 for a field.
	a.expect(409, "automatic_activity", "PUT", "/admin/activities/tenure-3-months", `{"version": 0, `+activity("3 months of service (once)", 5, "AUTOMATIC"))
	a.expect(409, "automatic_activity", "PUT", "/admin/activities/tenure-3-months", `{"version": 0, `+activity("", 0, "AUTOMATIC"))
	a.expect(409, "automatic_activity", "POST", "/admin/activities/tenure-3-months/move", `{"direction": "up"}`)

	// An edit at the version read is 200 and bumps it; the same version again is a stale one.
	edit := `{"version": 1, "name": "Fire warden", "hint": null, "coins": 8, "maxPerYear": null, "limitText": "Often", "approver": "PEOPLE_OPS", "hackathon": true}`
	got := a.expect(200, "", "PUT", "/admin/activities/fire-warden", edit)
	if got["coins"] != float64(8) || got["version"] != float64(2) || got["hackathon"] != true || got["hint"] != nil || got["maxPerYear"] != nil {
		t.Fatalf("edited activity = %v", got)
	}
	stale := a.expect(409, "version_conflict", "PUT", "/admin/activities/fire-warden", edit)
	if stale["message"] != "Someone changed this activity. Reload to see their change." {
		t.Errorf("stale message = %v", stale["message"])
	}

	// Retire is 204 whether it changes anything or not, at any version; a category with an active child is refused;
	// a restore under a retired parent is refused.
	a.expect(204, "", "POST", "/admin/activities/fire-warden/retirement", `{"version": 2}`)
	a.expect(204, "", "POST", "/admin/activities/fire-warden/retirement", `{"version": 2}`)
	a.expect(204, "", "POST", "/admin/activities/fire-warden/retirement", `{"version": 0}`)
	if a.item("fire-warden")["active"] != false || a.version("fire-warden") != 3 {
		t.Fatalf("the retired activity = %v: want inactive, version 3 (one audit row for the two no-ops)", a.item("fire-warden"))
	}
	a.expect(409, "has_active_children", "POST", "/admin/categories/learning/retirement", fmt.Sprintf(`{"version": %d}`, a.version("learning")))
	a.expect(204, "", "POST", "/admin/subcategories/courses/retirement", fmt.Sprintf(`{"version": %d}`, a.version("courses")))
	a.expect(204, "", "POST", "/admin/categories/learning/retirement", fmt.Sprintf(`{"version": %d}`, a.version("learning")))
	a.expect(409, "parent_retired", "POST", "/admin/subcategories/courses/restoration", fmt.Sprintf(`{"version": %d}`, a.version("courses")))
	a.expect(409, "parent_retired", "POST", "/admin/subcategories", `{"categoryId": "learning", "name": "More"}`)
	a.expect(204, "", "POST", "/admin/categories/learning/restoration", fmt.Sprintf(`{"version": %d}`, a.version("learning")))
	a.expect(204, "", "POST", "/admin/categories/learning/restoration", `{"version": 0}`) // active already
	a.expect(204, "", "POST", "/admin/subcategories/courses/restoration", fmt.Sprintf(`{"version": %d}`, a.version("courses")))
	a.expect(204, "", "POST", "/admin/activities/fire-warden/restoration", `{"version": 3}`)

	// Order: the last category moved up and back; moved down at the edge it stays, and the answer is 204 all the same.
	a.expect(201, "", "POST", "/admin/categories", `{"name": "Wellbeing", "caption": ""}`)
	order := func() string {
		_, tree := a.do(http.MethodGet, "/admin/catalog", "")
		var ids []string
		for _, c := range tree["categories"].([]any) {
			ids = append(ids, c.(map[string]any)["id"].(string))
		}
		return strings.Join(ids, " ")
	}
	if got := order(); got != "culture sustainability tenure learning wellbeing" {
		t.Fatalf("shelf order = %s", got)
	}
	a.expect(204, "", "POST", "/admin/categories/wellbeing/move", `{"direction": "up"}`)
	if got := order(); got != "culture sustainability tenure wellbeing learning" {
		t.Fatalf("after moving up: %s", got)
	}
	a.expect(204, "", "POST", "/admin/categories/wellbeing/move", `{"direction": "down"}`)
	a.expect(204, "", "POST", "/admin/categories/wellbeing/move", `{"direction": "down"}`)
	if got := order(); got != "culture sustainability tenure learning wellbeing" {
		t.Fatalf("after moving down twice: %s", got)
	}
	a.expect(404, "", "POST", "/admin/categories/nowhere/move", `{"direction": "up"}`)

	// Delete from the bottom up: a parent with any child is refused; a stale version is told from the rest.
	a.expect(409, "has_children", "DELETE", fmt.Sprintf("/admin/categories/learning?version=%d", a.version("learning")), "")
	a.expect(409, "has_children", "DELETE", fmt.Sprintf("/admin/subcategories/courses?version=%d", a.version("courses")), "")
	a.expect(409, "version_conflict", "DELETE", "/admin/activities/fire-warden?version=0", "")
	a.expect(204, "", "DELETE", fmt.Sprintf("/admin/activities/fire-warden?version=%d", a.version("fire-warden")), "")
	a.expect(404, "", "DELETE", "/admin/activities/fire-warden?version=4", "")
	a.expect(204, "", "DELETE", fmt.Sprintf("/admin/subcategories/courses?version=%d", a.version("courses")), "")
	a.expect(204, "", "DELETE", fmt.Sprintf("/admin/categories/learning?version=%d", a.version("learning")), "")

	// An activity a claim used can be retired but never deleted.
	if _, err := send(s, newClaim(t, s, "sam@example.com", "fire-marshal", "2027-03-02")); err != nil {
		t.Fatal(err)
	}
	if fm := a.item("fire-marshal"); fm["claimed"] != true {
		t.Fatalf("fire-marshal after a claim = %v", fm)
	}
	a.expect(409, "in_use", "DELETE", "/admin/activities/fire-marshal?version=0", "")

	// The history of the deleted activity outlives it: created, updated, retired, restored, deleted, newest first; the
	// two retires that changed nothing wrote nothing.
	hist := a.expect(200, "", "GET", "/admin/catalog/audit?entityType=ACTIVITY&entityId=fire-warden", "")
	items := hist["items"].([]any)
	var actions []string
	for _, it := range items {
		actions = append(actions, it.(map[string]any)["action"].(string))
	}
	if hist["total"] != float64(5) || strings.Join(actions, " ") != "deleted restored retired updated created" {
		t.Fatalf("history of fire-warden: total %v, actions %v", hist["total"], actions)
	}
	deleted, created := items[0].(map[string]any), items[4].(map[string]any)
	if deleted["after"] != nil || deleted["before"] == nil || created["before"] != nil || created["after"] == nil ||
		deleted["actorName"] != "Ada Admin" || deleted["actorEmail"] != "ada@example.com" || deleted["entityType"] != "ACTIVITY" {
		t.Errorf("deleted %v, created %v", deleted, created)
	}
	if after := created["after"].(map[string]any); after["name"] != "Fire warden" || after["coins"] != float64(5) || after["approver"] != "LEAD" {
		t.Errorf("created.after = %v", after)
	}
	page := a.expect(200, "", "GET", "/admin/catalog/audit?entityType=ACTIVITY&entityId=fire-warden&limit=2&offset=1", "")
	if n := len(page["items"].([]any)); n != 2 || page["total"] != float64(5) || page["items"].([]any)[0].(map[string]any)["action"] != "restored" {
		t.Errorf("page of the history: %v", page)
	}
	if all := a.expect(200, "", "GET", "/admin/catalog/audit", ""); all["items"].([]any)[0].(map[string]any)["action"] != "deleted" || all["total"].(float64) < 5 {
		t.Errorf("whole history: newest first, total %v", all["total"])
	}
	a.expect(400, "", "GET", "/admin/catalog/audit?entityType=WIDGET", "")
}

// activityBody is the rest of an activity's request body (every field the contract requires, approver LEAD) after
// the part the caller writes first.
func activityBody(name string, coins int) string {
	return fmt.Sprintf(`"name": %q, "hint": null, "coins": %d, "maxPerYear": null, "limitText": null, "approver": "LEAD", "hackathon": false}`, name, coins)
}

// A write that takes the database's category lock (a create or a delete of any item, a move, retire or restore of a
// category) and cannot get it in time is 503 catalog_busy over the real store, writes nothing and leaves nothing
// held; the same request goes through once the lock is free. The wait is shortened to a second here (the server's is
// 10), and the lock is held on a connection of the test's own.
func TestCategoryWriteBusyOverTheStore(t *testing.T) {
	ctx := context.Background()
	db, s := openAdmin(t)
	s.SetCategoryWait(1)
	a := newAdminHTTP(t, s)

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

	audits := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`)
	start := time.Now()
	out := a.expect(503, "catalog_busy", "POST", "/admin/categories", `{"name": "Held up", "caption": ""}`)
	if out["message"] != "The catalog is busy. Try again in a moment." {
		t.Errorf("busy message = %v", out["message"])
	}
	if waited := time.Since(start); waited < 900*time.Millisecond || waited > 8*time.Second {
		t.Errorf("the write waited %v for the lock, want about the one second asked", waited)
	}
	a.expect(503, "catalog_busy", "POST", "/admin/categories/tenure/move", `{"direction": "up"}`)
	a.expect(503, "catalog_busy", "POST", "/admin/categories/tenure/retirement", `{"version": 0}`)
	// A create of a sub-category or an activity and a delete of any kind take it too, so that a create never takes
	// the slug of an item whose delete is under way (newSlug).
	a.expect(503, "catalog_busy", "POST", "/admin/subcategories", `{"categoryId": "culture", "name": "Held up"}`)
	a.expect(503, "catalog_busy", "POST", "/admin/activities", `{"subcategoryId": "safety", `+activityBody("Held up", 5))
	a.expect(503, "catalog_busy", "DELETE", "/admin/activities/fire-marshal?version=0", "")
	a.expect(503, "catalog_busy", "DELETE", "/admin/subcategories/safety?version=0", "")
	a.expect(503, "catalog_busy", "DELETE", "/admin/categories/culture?version=0", "")
	if _, err := s.CreateCategory(ctx, ada, catalog.CategoryFields{Name: "Held up"}); !errors.Is(err, repository.ErrCategorySetBusy) {
		t.Errorf("CreateCategory under a held lock = %v, want ErrCategorySetBusy", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_categories WHERE id = 'held-up'`); n != 0 {
		t.Errorf("a busy refusal left %d categories", n)
	}
	for _, table := range []string{"rw_subcategories", "rw_activities"} {
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM `+table+` WHERE id = 'held-up'`); n != 0 {
			t.Errorf("a busy refusal left %d rows in %s", n, table)
		}
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_activities WHERE id = 'fire-marshal'`); n != 1 {
		t.Error("a busy delete removed the activity")
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_catalog_audit`); n != audits {
		t.Errorf("a busy refusal wrote %d audit rows", n-audits)
	}

	// A write that takes no category lock is not held up: an edit of any item's fields, and the retire, restore and
	// move of a sub-category or an activity.
	a.expect(200, "", "PUT", "/admin/categories/culture", `{"version": 0, "name": "Culture", "caption": "Care"}`)
	a.expect(200, "", "PUT", "/admin/subcategories/safety", `{"version": 0, "name": "Safety first"}`)
	a.expect(200, "", "PUT", "/admin/activities/fire-marshal", `{"version": 0, `+activityBody("Fire Marshal", 6))
	a.expect(204, "", "POST", "/admin/activities/fire-marshal/retirement", `{"version": 1}`)
	a.expect(204, "", "POST", "/admin/activities/fire-marshal/restoration", `{"version": 2}`)

	if _, err := conn.ExecContext(ctx, `SELECT RELEASE_LOCK(?)`, name); err != nil {
		t.Fatal(err)
	}
	a.expect(201, "", "POST", "/admin/categories", `{"name": "Held up", "caption": ""}`)
}
