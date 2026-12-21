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

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// adminCall is what the store was asked: the method, the actor, and the arguments that method takes.
type adminCall struct {
	op      string
	actor   repository.Actor
	kind    catalog.Kind
	id      string // the item, or the parent of a create
	version int
	up      bool
	cat     catalog.CategoryFields
	sub     catalog.SubcategoryFields
	act     catalog.ActivityFields
	limit   int
	offset  int
}

// fakeAdminCatalog is the catalog store: it answers the tree and the audit it is given, hands back the item it
// is given for a create or an edit, and fails every call with err when err is set. A move, retire, restore or edit
// reports a change unless unchanged is set (an edge move, a retire of a retired item, a PUT of the fields the item has).
// It records every call.
type fakeAdminCatalog struct {
	tree      []repository.AdminCategory
	entries   []repository.AuditEntry
	total     int
	cat       *repository.AdminCategory
	sub       *repository.AdminSubcategory
	act       *repository.AdminActivity
	err       error
	unchanged bool
	calls     []adminCall
}

func (f *fakeAdminCatalog) AdminCatalog(context.Context) ([]repository.AdminCategory, error) {
	f.calls = append(f.calls, adminCall{op: "AdminCatalog"})
	return f.tree, f.err
}

func (f *fakeAdminCatalog) CatalogAudit(_ context.Context, k catalog.Kind, id string, limit, offset int) ([]repository.AuditEntry, int, error) {
	f.calls = append(f.calls, adminCall{op: "CatalogAudit", kind: k, id: id, limit: limit, offset: offset})
	return f.entries, f.total, f.err
}

func (f *fakeAdminCatalog) CreateCategory(_ context.Context, a repository.Actor, fl catalog.CategoryFields) (*repository.AdminCategory, error) {
	f.calls = append(f.calls, adminCall{op: "CreateCategory", actor: a, cat: fl})
	return f.cat, f.err
}

func (f *fakeAdminCatalog) UpdateCategory(_ context.Context, a repository.Actor, id string, version int, fl catalog.CategoryFields) (*repository.AdminCategory, bool, error) {
	f.calls = append(f.calls, adminCall{op: "UpdateCategory", actor: a, id: id, version: version, cat: fl})
	return f.cat, f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) CreateSubcategory(_ context.Context, a repository.Actor, parent string, fl catalog.SubcategoryFields) (*repository.AdminSubcategory, error) {
	f.calls = append(f.calls, adminCall{op: "CreateSubcategory", actor: a, id: parent, sub: fl})
	return f.sub, f.err
}

func (f *fakeAdminCatalog) UpdateSubcategory(_ context.Context, a repository.Actor, id string, version int, fl catalog.SubcategoryFields) (*repository.AdminSubcategory, bool, error) {
	f.calls = append(f.calls, adminCall{op: "UpdateSubcategory", actor: a, id: id, version: version, sub: fl})
	return f.sub, f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) CreateActivity(_ context.Context, a repository.Actor, parent string, fl catalog.ActivityFields) (*repository.AdminActivity, error) {
	f.calls = append(f.calls, adminCall{op: "CreateActivity", actor: a, id: parent, act: fl})
	return f.act, f.err
}

func (f *fakeAdminCatalog) UpdateActivity(_ context.Context, a repository.Actor, id string, version int, fl catalog.ActivityFields) (*repository.AdminActivity, bool, error) {
	f.calls = append(f.calls, adminCall{op: "UpdateActivity", actor: a, id: id, version: version, act: fl})
	return f.act, f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) MoveCatalogItem(_ context.Context, a repository.Actor, k catalog.Kind, id string, up bool) (bool, error) {
	f.calls = append(f.calls, adminCall{op: "Move", actor: a, kind: k, id: id, up: up})
	return f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) RetireCatalogItem(_ context.Context, a repository.Actor, k catalog.Kind, id string, version int) (bool, error) {
	f.calls = append(f.calls, adminCall{op: "Retire", actor: a, kind: k, id: id, version: version})
	return f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) RestoreCatalogItem(_ context.Context, a repository.Actor, k catalog.Kind, id string, version int) (bool, error) {
	f.calls = append(f.calls, adminCall{op: "Restore", actor: a, kind: k, id: id, version: version})
	return f.err == nil && !f.unchanged, f.err
}

func (f *fakeAdminCatalog) DeleteCatalogItem(_ context.Context, a repository.Actor, k catalog.Kind, id string, version int) error {
	f.calls = append(f.calls, adminCall{op: "Delete", actor: a, kind: k, id: id, version: version})
	return f.err
}

// catalogManager is the signed-in user of these tests; the store is handed the address and the name as the token
// gives them.
var catalogManager = &reqctx.User{Email: "cat@example.com", UserID: "u-9", FirstName: "Cathy", LastName: "Manager"}

var catalogManagerActor = repository.Actor{Email: "cat@example.com", Name: "Cathy Manager"}

// serveAdmin serves one request through the 20 catalog routes, as cmd/server mounts them, with user injected.
func serveAdmin(h *AdminCatalogHandler, user *reqctx.User, method, path, body string) *httptest.ResponseRecorder {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(reqctx.WithUser(c.Request.Context(), user))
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
	return do(r, method, path, body)
}

func asMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	return decode[map[string]any](t, rec)
}

// adminTree is a catalog with a retired activity and sub-category, a claimed activity, a hackathon activity and an
// automatic one.
func adminTree() []repository.AdminCategory {
	return []repository.AdminCategory{
		{ID: "culture", Name: "Culture", Caption: "Onboarding, safety", Icon: "users", Active: true, Version: 1, Subcategories: []repository.AdminSubcategory{
			{ID: "safety", CategoryID: "culture", Name: "Safety", Active: true, Version: 0, Activities: []repository.AdminActivity{
				{ID: "fire-marshal", SubcategoryID: "safety", Active: true, Claimed: true, Version: 2, Fields: catalog.ActivityFields{
					Name: "Fire Marshal (for the year)", Hint: "Ask your lead", Coins: 5, MaxPerYear: intp(1), LimitText: "Once a year",
					Approver: catalog.ApproverPeopleOps}},
				{ID: "first-aid", SubcategoryID: "safety", Active: false, Version: 3, Fields: catalog.ActivityFields{
					Name: "First aid refresher", Coins: 3, Approver: catalog.ApproverLead, Hackathon: true}},
			}},
			{ID: "old-shelf", CategoryID: "culture", Name: "Old shelf", Active: false, Version: 4},
		}},
		{ID: "tenure", Name: "Tenure", Caption: "", Active: false, Version: 5, Subcategories: []repository.AdminSubcategory{
			{ID: "tenure-fixed-term", CategoryID: "tenure", Name: "Fixed term", Active: true, Activities: []repository.AdminActivity{
				{ID: "tenure-3-months", SubcategoryID: "tenure-fixed-term", Active: true, Automatic: true, Fields: catalog.ActivityFields{
					Name: "3 months of service (once)", Coins: 5, MaxPerYear: intp(1), LimitText: "Once", Approver: catalog.ApproverAutomatic}},
			}},
		}},
	}
}

// The tree answers every category, sub-category and activity, retired ones too, in the order the store gave them,
// each with its version; an activity also says whether a claim used it, whether it is a hackathon one and whether
// it is automatic. Absent text and limits are null, and a shelf with nothing on it answers [], never null.
func TestAdminCatalogTree(t *testing.T) {
	store := &fakeAdminCatalog{tree: adminTree()}
	rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodGet, "/admin/catalog", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("the handler set Cache-Control %q; NoStore does", cc)
	}
	got := decode[struct {
		Categories []map[string]any `json:"categories"`
	}](t, rec)
	if len(got.Categories) != 2 {
		t.Fatalf("categories = %v", got.Categories)
	}
	culture, tenure := got.Categories[0], got.Categories[1]
	wantCulture := map[string]any{"id": "culture", "name": "Culture", "caption": "Onboarding, safety", "icon": "users", "active": true, "version": float64(1)}
	for k, v := range wantCulture {
		if culture[k] != v {
			t.Errorf("culture.%s = %v, want %v", k, culture[k], v)
		}
	}
	if tenure["active"] != false || tenure["caption"] != "" || tenure["version"] != float64(5) {
		t.Errorf("retired category = %v", tenure)
	}
	// A category with no icon answers icon: null, never leaves it out or sends "".
	if v, present := tenure["icon"]; !present || v != nil {
		t.Errorf("tenure icon = %v (present %v), want null", v, present)
	}
	subs := culture["subcategories"].([]any)
	safety, oldShelf := subs[0].(map[string]any), subs[1].(map[string]any)
	if safety["id"] != "safety" || safety["categoryId"] != "culture" || safety["name"] != "Safety" || safety["active"] != true || safety["version"] != float64(0) {
		t.Errorf("sub-category = %v", safety)
	}
	if oldShelf["active"] != false || oldShelf["version"] != float64(4) {
		t.Errorf("retired sub-category = %v", oldShelf)
	}
	if empty, ok := oldShelf["activities"].([]any); !ok || len(empty) != 0 {
		t.Errorf("a sub-category with no activity answers %v, want []", oldShelf["activities"])
	}
	acts := safety["activities"].([]any)
	fire, firstAid := acts[0].(map[string]any), acts[1].(map[string]any)
	wantFire := map[string]any{
		"id": "fire-marshal", "subcategoryId": "safety", "name": "Fire Marshal (for the year)", "hint": "Ask your lead", "coins": float64(5),
		"maxPerYear": float64(1), "limitText": "Once a year", "approver": "PEOPLE_OPS", "hackathon": false, "automatic": false,
		"active": true, "claimed": true, "version": float64(2),
	}
	if !reflect.DeepEqual(fire, wantFire) {
		t.Errorf("fire-marshal = %v\n want %v", fire, wantFire)
	}
	// A retired hackathon activity with no hint, limit wording or yearly limit: present as null.
	for _, key := range []string{"hint", "limitText", "maxPerYear"} {
		if v, present := firstAid[key]; !present || v != nil {
			t.Errorf("first-aid %s = %v (present %v), want null", key, v, present)
		}
	}
	if firstAid["active"] != false || firstAid["hackathon"] != true || firstAid["claimed"] != false || firstAid["approver"] != "LEAD" {
		t.Errorf("first-aid = %v", firstAid)
	}
	auto := tenure["subcategories"].([]any)[0].(map[string]any)["activities"].([]any)[0].(map[string]any)
	if auto["automatic"] != true || auto["approver"] != "AUTOMATIC" {
		t.Errorf("automatic activity = %v", auto)
	}
	if !reflect.DeepEqual(store.calls, []adminCall{{op: "AdminCatalog"}}) {
		t.Errorf("store calls = %+v", store.calls)
	}
}

// An empty catalog is {"categories": []}.
func TestAdminCatalogTreeEmptyAndFailing(t *testing.T) {
	rec := serveAdmin(NewAdminCatalogHandler(&fakeAdminCatalog{}), catalogManager, http.MethodGet, "/admin/catalog", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"categories":[]}` {
		t.Errorf("empty catalog: %d %s", rec.Code, rec.Body)
	}
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1213, Message: "Deadlock found for 'ada@example.com'"}
	rec = serveAdmin(NewAdminCatalogHandler(&fakeAdminCatalog{err: fmt.Errorf("read: %w", dup)}), catalogManager, http.MethodGet, "/admin/catalog", "")
	if got := decode[errorBody](t, rec); rec.Code != http.StatusInternalServerError || got.Message != ErrMsgInternal || got.ErrorCode != "" {
		t.Errorf("failing store: %d %s", rec.Code, rec.Body)
	}
	if out := logs.String(); !strings.Contains(out, "mysql error 1213") || strings.Contains(out, "ada@example.com") {
		t.Errorf("the log should hold the error number only: %s", out)
	}
}

// adminOp is one write route with a body it accepts: its method and path, the status it answers, and the
// kind of item it is about (for the messages).
type adminOp struct {
	name          string
	method, path  string
	body          string
	status        int
	kind          catalog.Kind
	wantCall      adminCall
	wantLogID     string // the id the one catalog_changed line names
	wantLogAction string
}

const activityRequest = `{"name": "Fire warden", "hint": null, "coins": 5, "maxPerYear": null, "limitText": null, "approver": "LEAD", "hackathon": false}`

func adminOps() []adminOp {
	return []adminOp{
		{name: "create category", method: http.MethodPost, path: "/admin/categories", body: `{"name": "Learning", "caption": "Grow"}`,
			status: 201, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "created",
			wantCall: adminCall{op: "CreateCategory", cat: catalog.CategoryFields{Name: "Learning", Caption: "Grow"}}},
		{name: "update category", method: http.MethodPut, path: "/admin/categories/learning", body: `{"version": 3, "name": "Learning", "caption": "Grow"}`,
			status: 200, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "updated",
			wantCall: adminCall{op: "UpdateCategory", id: "learning", version: 3, cat: catalog.CategoryFields{Name: "Learning", Caption: "Grow", KeepIcon: true}}},
		{name: "create sub-category", method: http.MethodPost, path: "/admin/subcategories", body: `{"categoryId": "learning", "name": "Courses"}`,
			status: 201, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "created",
			wantCall: adminCall{op: "CreateSubcategory", id: "learning", sub: catalog.SubcategoryFields{Name: "Courses"}}},
		{name: "update sub-category", method: http.MethodPut, path: "/admin/subcategories/courses", body: `{"version": 0, "name": "Courses"}`,
			status: 200, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "updated",
			wantCall: adminCall{op: "UpdateSubcategory", id: "courses", version: 0, sub: catalog.SubcategoryFields{Name: "Courses"}}},
		{name: "create activity", method: http.MethodPost, path: "/admin/activities", body: `{"subcategoryId": "courses", ` + activityRequest[1:],
			status: 201, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "created",
			wantCall: adminCall{op: "CreateActivity", id: "courses", act: catalog.ActivityFields{Name: "Fire warden", Coins: 5, Approver: catalog.ApproverLead}}},
		{name: "update activity", method: http.MethodPut, path: "/admin/activities/fire-warden", body: `{"version": 2, ` + activityRequest[1:],
			status: 200, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "updated",
			wantCall: adminCall{op: "UpdateActivity", id: "fire-warden", version: 2, act: catalog.ActivityFields{Name: "Fire warden", Coins: 5, Approver: catalog.ApproverLead}}},
		{name: "move category up", method: http.MethodPost, path: "/admin/categories/learning/move", body: `{"direction": "up"}`,
			status: 204, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "moved_up",
			wantCall: adminCall{op: "Move", kind: catalog.KindCategory, id: "learning", up: true}},
		{name: "move sub-category down", method: http.MethodPost, path: "/admin/subcategories/courses/move", body: `{"direction": "down"}`,
			status: 204, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "moved_down",
			wantCall: adminCall{op: "Move", kind: catalog.KindSubcategory, id: "courses"}},
		{name: "move activity up", method: http.MethodPost, path: "/admin/activities/fire-warden/move", body: `{"direction": "up"}`,
			status: 204, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "moved_up",
			wantCall: adminCall{op: "Move", kind: catalog.KindActivity, id: "fire-warden", up: true}},
		{name: "retire category", method: http.MethodPost, path: "/admin/categories/learning/retirement", body: `{"version": 1}`,
			status: 204, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "retired",
			wantCall: adminCall{op: "Retire", kind: catalog.KindCategory, id: "learning", version: 1}},
		{name: "retire sub-category", method: http.MethodPost, path: "/admin/subcategories/courses/retirement", body: `{"version": 0}`,
			status: 204, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "retired",
			wantCall: adminCall{op: "Retire", kind: catalog.KindSubcategory, id: "courses", version: 0}},
		{name: "retire activity", method: http.MethodPost, path: "/admin/activities/fire-warden/retirement", body: `{"version": 4}`,
			status: 204, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "retired",
			wantCall: adminCall{op: "Retire", kind: catalog.KindActivity, id: "fire-warden", version: 4}},
		{name: "restore category", method: http.MethodPost, path: "/admin/categories/learning/restoration", body: `{"version": 2}`,
			status: 204, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "restored",
			wantCall: adminCall{op: "Restore", kind: catalog.KindCategory, id: "learning", version: 2}},
		{name: "restore sub-category", method: http.MethodPost, path: "/admin/subcategories/courses/restoration", body: `{"version": 2}`,
			status: 204, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "restored",
			wantCall: adminCall{op: "Restore", kind: catalog.KindSubcategory, id: "courses", version: 2}},
		{name: "restore activity", method: http.MethodPost, path: "/admin/activities/fire-warden/restoration", body: `{"version": 2}`,
			status: 204, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "restored",
			wantCall: adminCall{op: "Restore", kind: catalog.KindActivity, id: "fire-warden", version: 2}},
		{name: "delete category", method: http.MethodDelete, path: "/admin/categories/learning?version=7",
			status: 204, kind: catalog.KindCategory, wantLogID: "learning", wantLogAction: "deleted",
			wantCall: adminCall{op: "Delete", kind: catalog.KindCategory, id: "learning", version: 7}},
		{name: "delete sub-category", method: http.MethodDelete, path: "/admin/subcategories/courses?version=0",
			status: 204, kind: catalog.KindSubcategory, wantLogID: "courses", wantLogAction: "deleted",
			wantCall: adminCall{op: "Delete", kind: catalog.KindSubcategory, id: "courses", version: 0}},
		{name: "delete activity", method: http.MethodDelete, path: "/admin/activities/fire-warden?version=3",
			status: 204, kind: catalog.KindActivity, wantLogID: "fire-warden", wantLogAction: "deleted",
			wantCall: adminCall{op: "Delete", kind: catalog.KindActivity, id: "fire-warden", version: 3}},
	}
}

// storeWithItems is a store whose creates and edits answer the items the ops above name.
func storeWithItems() *fakeAdminCatalog {
	return &fakeAdminCatalog{
		cat: &repository.AdminCategory{ID: "learning", Name: "Learning", Caption: "Grow", Active: true, Version: 1},
		sub: &repository.AdminSubcategory{ID: "courses", CategoryID: "learning", Name: "Courses", Active: true, Version: 1},
		act: &repository.AdminActivity{ID: "fire-warden", SubcategoryID: "courses", Active: true, Version: 1,
			Fields: catalog.ActivityFields{Name: "Fire warden", Coins: 5, Approver: catalog.ApproverLead}},
	}
}

// Each write answers as the contract says: a create 201 and an edit 200 with the item (no children), a move,
// retirement, restoration and delete 204 with no body. The store is handed the caller as the actor, the ids and
// the version as the request gave them, and the fields as the body carried them (the store trims and checks them).
// One catalog_changed line is logged for each, with the kind, the id and the action, and no name or address.
func TestAdminCatalogWrites(t *testing.T) {
	for _, op := range adminOps() {
		logs := captureLogs(t)
		store := storeWithItems()
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, op.method, op.path, op.body)
		if rec.Code != op.status {
			t.Errorf("%s: status %d (%s), want %d", op.name, rec.Code, rec.Body, op.status)
			continue
		}
		if op.status == http.StatusNoContent && rec.Body.Len() != 0 {
			t.Errorf("%s: a 204 carries a body: %s", op.name, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "" {
			t.Errorf("%s: the handler set Cache-Control %q; NoStore does", op.name, cc)
		}
		want := op.wantCall
		want.actor = catalogManagerActor
		if !reflect.DeepEqual(store.calls, []adminCall{want}) {
			t.Errorf("%s: the store was asked %+v, want %+v", op.name, store.calls, []adminCall{want})
		}
		out := logs.String()
		if n := strings.Count(out, "catalog_changed"); n != 1 || !strings.Contains(out, "kind="+string(op.kind)) ||
			!strings.Contains(out, "id="+op.wantLogID) || !strings.Contains(out, "action="+op.wantLogAction) {
			t.Errorf("%s: log %q, want one catalog_changed line with kind=%s id=%s action=%s", op.name, out, op.kind, op.wantLogID, op.wantLogAction)
		}
		for _, secret := range []string{"cat@example.com", "Cathy", "Manager", "Fire warden", "Learning", "Courses", "Grow"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s: the log holds %q: %s", op.name, secret, out)
			}
		}
	}
}

// A move that finds the item at the edge, a retire of a retired item and a restore of an active one change nothing:
// the answer is the same 204, but no catalog_changed line is logged, as none is for a refusal.
func TestAdminCatalogNoOpLogsNothing(t *testing.T) {
	for _, op := range adminOps() {
		if op.method == http.MethodDelete || op.wantCall.op == "CreateCategory" || op.status != http.StatusNoContent {
			continue
		}
		logs := captureLogs(t)
		store := storeWithItems()
		store.unchanged = true
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, op.method, op.path, op.body)
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || len(store.calls) != 1 {
			t.Errorf("%s: %d %s, %d store calls; want 204, no body and the one call", op.name, rec.Code, rec.Body, len(store.calls))
		}
		if out := logs.String(); out != "" {
			t.Errorf("%s: a write that changed nothing logged %q", op.name, out)
		}
	}
}

// A PUT that changes nothing answers what a change does, 200 and the item, but logs no catalog_changed line: the
// store reports changed false and the item is at the version the caller named.
func TestAdminCatalogNoOpUpdateAnswersTheItemAndLogsNothing(t *testing.T) {
	for _, op := range adminOps() {
		if op.method != http.MethodPut {
			continue
		}
		logs := captureLogs(t)
		store := storeWithItems()
		store.unchanged = true
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, op.method, op.path, op.body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":1`) || len(store.calls) != 1 {
			t.Errorf("%s: %d %s, %d store calls; want 200, the item and the one call", op.name, rec.Code, rec.Body, len(store.calls))
		}
		if out := logs.String(); out != "" {
			t.Errorf("%s: a PUT that changed nothing logged %q", op.name, out)
		}
	}
}

// The items a create and an edit answer, in the shape of the contract: no children, nulls present.
func TestAdminCatalogWriteAnswers(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	store := storeWithItems()
	store.act.Fields = catalog.ActivityFields{Name: "Fire warden", Hint: "Ask", Coins: 5, MaxPerYear: intp(2), LimitText: "Twice", Approver: catalog.ApproverHouseOrPeopleOps, Hackathon: true}
	store.act.Claimed = true
	h := NewAdminCatalogHandler(store)

	cat := asMap(t, serveAdmin(h, catalogManager, http.MethodPost, "/admin/categories", `{"name": "Learning", "caption": "Grow"}`))
	wantCat := map[string]any{"id": "learning", "name": "Learning", "caption": "Grow", "icon": nil, "active": true, "version": float64(1), "subcategories": []any{}}
	if !reflect.DeepEqual(cat, wantCat) {
		t.Errorf("category = %v, want %v", cat, wantCat)
	}
	store.cat.Icon = "graduation-cap"
	cat = asMap(t, serveAdmin(h, catalogManager, http.MethodPut, "/admin/categories/learning", `{"version": 1, "name": "Learning", "caption": "Grow", "icon": "graduation-cap"}`))
	wantCat["icon"] = "graduation-cap"
	if !reflect.DeepEqual(cat, wantCat) {
		t.Errorf("category with an icon = %v, want %v", cat, wantCat)
	}
	sub := asMap(t, serveAdmin(h, catalogManager, http.MethodPut, "/admin/subcategories/courses", `{"version": 0, "name": "Courses"}`))
	wantSub := map[string]any{"id": "courses", "categoryId": "learning", "name": "Courses", "active": true, "version": float64(1), "activities": []any{}}
	if !reflect.DeepEqual(sub, wantSub) {
		t.Errorf("sub-category = %v, want %v", sub, wantSub)
	}
	act := asMap(t, serveAdmin(h, catalogManager, http.MethodPut, "/admin/activities/fire-warden", `{"version": 1, `+activityRequest[1:]))
	wantAct := map[string]any{
		"id": "fire-warden", "subcategoryId": "courses", "name": "Fire warden", "hint": "Ask", "coins": float64(5), "maxPerYear": float64(2),
		"limitText": "Twice", "approver": "HOUSE_OR_PEOPLE_OPS", "hackathon": true, "automatic": false, "active": true, "claimed": true, "version": float64(1),
	}
	if !reflect.DeepEqual(act, wantAct) {
		t.Errorf("activity = %v, want %v", act, wantAct)
	}
}

// An activity's optional fields reach the store as the body gave them: null is "" and nil, a value is kept as it is
// (not trimmed: the store trims and checks). A name, coins or approver left out is "", 0 and "", which the store's
// rules refuse with their own codes (name_required, coins_out_of_range, approver_not_allowed).
func TestAdminActivityFieldsReachTheStore(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	for name, tc := range map[string]struct {
		body string
		want catalog.ActivityFields
	}{
		"all given": {
			`{"name": " Fire warden ", "hint": " Ask ", "coins": 7, "maxPerYear": 3, "limitText": "Thrice", "approver": "ORGANIZER", "hackathon": true}`,
			catalog.ActivityFields{Name: " Fire warden ", Hint: " Ask ", Coins: 7, MaxPerYear: intp(3), LimitText: "Thrice", Approver: catalog.ApproverOrganizer, Hackathon: true},
		},
		"nulls": {
			`{"name": "A", "hint": null, "coins": 7, "maxPerYear": null, "limitText": null, "approver": "LEAD", "hackathon": false}`,
			catalog.ActivityFields{Name: "A", Coins: 7, Approver: catalog.ApproverLead},
		},
		"AUTOMATIC is the store's to refuse": {
			`{"name": "A", "hint": null, "coins": 1, "maxPerYear": null, "limitText": null, "approver": "AUTOMATIC", "hackathon": false}`,
			catalog.ActivityFields{Name: "A", Coins: 1, Approver: catalog.ApproverAutomatic},
		},
		"name, coins and approver left out reach the store as the rules' own refusals": {
			`{"hint": null, "maxPerYear": null, "limitText": null, "hackathon": false}`,
			catalog.ActivityFields{},
		},
	} {
		store := storeWithItems()
		serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodPut, "/admin/activities/fire-warden", `{"version": 1, `+tc.body[1:])
		if len(store.calls) != 1 || !reflect.DeepEqual(store.calls[0].act, tc.want) {
			t.Errorf("%s: the store was asked %+v, want %+v", name, store.calls, tc.want)
		}
	}
}

// A category's icon is optional. On a create, left out and null are both no icon. On an edit, left out keeps the
// stored icon (KeepIcon), null clears it and a name sets it. The icon reaches the store as the body gave it, "" and a
// name of the wrong form included: the store's rule refuses those (icon_invalid), as it does for every other field.
func TestAdminCategoryIconReachesTheStore(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		name, method, path, body string
		want                     catalog.CategoryFields
	}{
		{"create, left out", http.MethodPost, "/admin/categories", `{"name": "A", "caption": ""}`, catalog.CategoryFields{Name: "A"}},
		{"create, null", http.MethodPost, "/admin/categories", `{"name": "A", "caption": "", "icon": null}`, catalog.CategoryFields{Name: "A"}},
		{"create, a name", http.MethodPost, "/admin/categories", `{"name": "A", "caption": "", "icon": "graduation-cap"}`, catalog.CategoryFields{Name: "A", Icon: str("graduation-cap")}},
		{"create, empty", http.MethodPost, "/admin/categories", `{"name": "A", "caption": "", "icon": ""}`, catalog.CategoryFields{Name: "A", Icon: str("")}},
		{"create, bad form", http.MethodPost, "/admin/categories", `{"name": "A", "caption": "", "icon": " Heart "}`, catalog.CategoryFields{Name: "A", Icon: str(" Heart ")}},
		{"edit, left out", http.MethodPut, "/admin/categories/learning", `{"version": 2, "name": "A", "caption": ""}`, catalog.CategoryFields{Name: "A", KeepIcon: true}},
		{"edit, null", http.MethodPut, "/admin/categories/learning", `{"version": 2, "name": "A", "caption": "", "icon": null}`, catalog.CategoryFields{Name: "A"}},
		{"edit, a name", http.MethodPut, "/admin/categories/learning", `{"version": 2, "name": "A", "caption": "", "icon": "users"}`, catalog.CategoryFields{Name: "A", Icon: str("users")}},
		{"edit, empty", http.MethodPut, "/admin/categories/learning", `{"version": 2, "name": "A", "caption": "", "icon": ""}`, catalog.CategoryFields{Name: "A", Icon: str("")}},
	} {
		store := storeWithItems()
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Errorf("%s: status %d %s", tc.name, rec.Code, rec.Body)
			continue
		}
		if len(store.calls) != 1 || !reflect.DeepEqual(store.calls[0].cat, tc.want) {
			t.Errorf("%s: the store was asked %+v, want %+v", tc.name, store.calls, tc.want)
		}
	}

	// The store's refusal of an icon is 400 icon_invalid with its message, and nothing is logged.
	logs := captureLogs(t)
	store := storeWithItems()
	store.err = &catalog.FieldError{Code: catalog.CodeIconInvalid, Message: "Choose an icon from the list, or none."}
	rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodPost, "/admin/categories", `{"name": "A", "caption": "", "icon": "Bad Icon"}`)
	if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.ErrorCode != "icon_invalid" || got.Message != "Choose an icon from the list, or none." {
		t.Errorf("a refused icon: %d %s, want 400 icon_invalid", rec.Code, rec.Body)
	}
	if out := logs.String(); out != "" {
		t.Errorf("a refusal logged %q", out)
	}
}

// Each field rule the store refuses is 400 with the rule's own code and message, wrapped or not; every other
// refusal of the store is its status and code, with a fixed message that holds none of the request.
func TestAdminCatalogErrorMapping(t *testing.T) {
	rules := []*catalog.FieldError{
		{Code: catalog.CodeNameRequired, Message: "Add a name."},
		{Code: catalog.CodeNameTooLong, Message: "The name must be 120 characters or fewer."},
		{Code: catalog.CodeCaptionTooLong, Message: "The caption must be 200 characters or fewer."},
		{Code: catalog.CodeHintTooLong, Message: "The hint must be 300 characters or fewer."},
		{Code: catalog.CodeLimitTextTooLong, Message: "The limit wording must be 60 characters or fewer."},
		{Code: catalog.CodeCoinsOutOfRange, Message: "Coins must be between 1 and 10000."},
		{Code: catalog.CodeMaxPerYearOutOfRange, Message: "The yearly limit must be between 1 and 127, or none."},
		{Code: catalog.CodeApproverNotAllowed, Message: "Choose who approves claims for this activity."},
		{Code: catalog.CodeIconInvalid, Message: "Choose an icon from the list, or none."},
	}
	type want struct {
		status int
		code   string
		msg    string
	}
	// What a refusal says for each kind of item: the noun, and the noun of its parent.
	nouns := map[catalog.Kind]string{catalog.KindCategory: "category", catalog.KindSubcategory: "sub-category", catalog.KindActivity: "activity"}
	parents := map[catalog.Kind]string{catalog.KindSubcategory: "category", catalog.KindActivity: "sub-category"}
	children := map[catalog.Kind]string{catalog.KindCategory: "sub-categories", catalog.KindSubcategory: "activities", catalog.KindActivity: "children"}
	boom := fmt.Errorf("update: %w", &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'ada@example.com' for key 'rw_x'"})

	logs := captureLogs(t)
	for _, op := range adminOps() {
		k := op.kind
		cases := map[string]struct {
			err  error
			want want
		}{
			"not found":           {repository.ErrNotFound, want{404, "", ErrMsgNotFound}},
			"not found, wrapped":  {fmt.Errorf("lock: %w", repository.ErrNotFound), want{404, "", ErrMsgNotFound}},
			"stale version":       {repository.ErrVersionConflict, want{409, "version_conflict", "Someone changed this " + nouns[k] + ". Reload to see their change."}},
			"stale, wrapped":      {fmt.Errorf("write: %w", repository.ErrVersionConflict), want{409, "version_conflict", "Someone changed this " + nouns[k] + ". Reload to see their change."}},
			"automatic":           {repository.ErrAutomaticActivity, want{409, "automatic_activity", "Automatic activities are added by the system and can't be changed."}},
			"in use":              {repository.ErrInUse, want{409, "in_use", "A claim used this activity, so it can't be deleted. Retire it instead."}},
			"has children":        {repository.ErrHasChildren, want{409, "has_children", "This " + nouns[k] + " still has " + children[k] + ". Remove them first."}},
			"has active children": {repository.ErrHasActiveChildren, want{409, "has_active_children", "This " + nouns[k] + " still has active " + children[k] + ". Retire them first."}},
			"parent retired":      {repository.ErrParentRetired, want{409, "parent_retired", "This " + nouns[k] + "'s " + parents[k] + " is retired. Restore it first."}},
			"busy":                {repository.ErrCategorySetBusy, want{503, "catalog_busy", "The catalog is busy. Try again in a moment."}},
			"busy, wrapped":       {fmt.Errorf("create: %w", repository.ErrCategorySetBusy), want{503, "catalog_busy", "The catalog is busy. Try again in a moment."}},
			"database":            {boom, want{500, "", ErrMsgInternal}},
		}
		for _, r := range rules {
			cases["rule "+r.Code] = struct {
				err  error
				want want
			}{r, want{400, r.Code, r.Message}}
		}
		cases["rule, wrapped"] = struct {
			err  error
			want want
		}{fmt.Errorf("check: %w", rules[0]), want{400, rules[0].Code, rules[0].Message}}
		if k == catalog.KindCategory {
			// A category has no parent, so the store never says its parent is retired; it still maps.
			delete(cases, "parent retired")
		}
		for name, tc := range cases {
			store := storeWithItems()
			store.err = tc.err
			rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, op.method, op.path, op.body)
			got := decode[errorBody](t, rec)
			if rec.Code != tc.want.status || got.ErrorCode != tc.want.code || got.Message != tc.want.msg {
				t.Errorf("%s, %s: %d %s, want %d %q %q", op.name, name, rec.Code, rec.Body, tc.want.status, tc.want.code, tc.want.msg)
			}
			if rec.Code != http.StatusNoContent && strings.Contains(rec.Body.String(), "example.com") {
				t.Errorf("%s, %s: an address is in the answer: %s", op.name, name, rec.Body)
			}
		}
	}
	out := logs.String()
	if !strings.Contains(out, "mysql error 1062") || strings.Contains(out, "ada@example.com") || strings.Contains(out, "catalog_changed") {
		t.Errorf("the log should hold the error number only, no address and no catalog_changed line: %s", out)
	}
}

// A write the store refuses for a reason of the request (an unknown item, a stale version, a busy catalog, a field
// rule) logs nothing: it is no failure of the service, and no catalog_changed line, which only a change logs. Only
// a failure of the database is logged, once, by writeInternal (TestAdminCatalogErrorMapping).
func TestAdminCatalogRefusalsLogNothing(t *testing.T) {
	logs := captureLogs(t)
	for _, err := range []error{repository.ErrNotFound, repository.ErrVersionConflict, repository.ErrCategorySetBusy, &catalog.FieldError{Code: "name_required", Message: "Add a name."}} {
		store := storeWithItems()
		store.err = err
		serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodPost, "/admin/categories/learning/retirement", `{"version": 1}`)
	}
	if out := logs.String(); out != "" {
		t.Errorf("a refusal logged %q", out)
	}
}

// Everything the handler can refuse itself is 400 with no errorCode, before the store is asked: a body that is not
// JSON or has an unknown or mistyped field, a missing, negative or non-integer version, a bad direction.
func TestAdminCatalogBodyRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ method, path, body string }{
		"create category, no body":                 {"POST", "/admin/categories", ""},
		"create category, not json":                {"POST", "/admin/categories", "name=x"},
		"create category, unknown field":           {"POST", "/admin/categories", `{"name": "x", "caption": "", "version": 0}`},
		"create category, name not text":           {"POST", "/admin/categories", `{"name": 7, "caption": ""}`},
		"create category, trailing data":           {"POST", "/admin/categories", `{"name": "x", "caption": ""} {}`},
		"update category, no version":              {"PUT", "/admin/categories/learning", `{"name": "x", "caption": ""}`},
		"update category, null version":            {"PUT", "/admin/categories/learning", `{"version": null, "name": "x", "caption": ""}`},
		"update category, negative version":        {"PUT", "/admin/categories/learning", `{"version": -1, "name": "x", "caption": ""}`},
		"update category, text version":            {"PUT", "/admin/categories/learning", `{"version": "1", "name": "x", "caption": ""}`},
		"update category, fraction version":        {"PUT", "/admin/categories/learning", `{"version": 1.5, "name": "x", "caption": ""}`},
		"update category, unknown field":           {"PUT", "/admin/categories/learning", `{"version": 1, "name": "x", "caption": "", "active": false}`},
		"create category, icon a number":           {"POST", "/admin/categories", `{"name": "x", "caption": "", "icon": 7}`},
		"create category, icon a list":             {"POST", "/admin/categories", `{"name": "x", "caption": "", "icon": ["heart"]}`},
		"update category, icon a boolean":          {"PUT", "/admin/categories/learning", `{"version": 1, "name": "x", "caption": "", "icon": false}`},
		"update category, icon an object":          {"PUT", "/admin/categories/learning", `{"version": 1, "name": "x", "caption": "", "icon": {}}`},
		"create sub-category, an icon":             {"POST", "/admin/subcategories", `{"categoryId": "learning", "name": "x", "icon": "heart"}`},
		"update sub-category, an icon":             {"PUT", "/admin/subcategories/courses", `{"version": 1, "name": "x", "icon": "heart"}`},
		"update activity, an icon":                 {"PUT", "/admin/activities/fire-warden", `{"version": 1, "icon": "heart", ` + activityRequest[1:]},
		"create sub-category, no parent":           {"POST", "/admin/subcategories", `{"name": "x"}`},
		"create sub-category, bad parent":          {"POST", "/admin/subcategories", `{"categoryId": "Bad_Id", "name": "x"}`},
		"create sub-category, unknown field":       {"POST", "/admin/subcategories", `{"categoryId": "learning", "name": "x", "caption": "c"}`},
		"update sub-category, no version":          {"PUT", "/admin/subcategories/courses", `{"name": "x"}`},
		"update sub-category, unknown field":       {"PUT", "/admin/subcategories/courses", `{"version": 1, "name": "x", "categoryId": "other"}`},
		"create activity, no parent":               {"POST", "/admin/activities", activityRequest},
		"create activity, bad parent":              {"POST", "/admin/activities", `{"subcategoryId": "UPPER", ` + activityRequest[1:]},
		"create activity, version given":           {"POST", "/admin/activities", `{"subcategoryId": "courses", "version": 1, ` + activityRequest[1:]},
		"create activity, coins not a number":      {"POST", "/admin/activities", `{"subcategoryId": "courses", "name": "x", "coins": "5"}`},
		"create activity, hackathon not a boolean": {"POST", "/admin/activities", `{"subcategoryId": "courses", "name": "x", "hackathon": "yes"}`},
		"update activity, no version":              {"PUT", "/admin/activities/fire-warden", activityRequest},
		"update activity, unknown field":           {"PUT", "/admin/activities/fire-warden", `{"version": 1, "name": "x", "automatic": true}`},
		"move, no direction":                       {"POST", "/admin/activities/fire-warden/move", `{}`},
		"move, sideways":                           {"POST", "/admin/activities/fire-warden/move", `{"direction": "sideways"}`},
		"move, upper case":                         {"POST", "/admin/activities/fire-warden/move", `{"direction": "UP"}`},
		"move, a version":                          {"POST", "/admin/activities/fire-warden/move", `{"direction": "up", "version": 1}`},
		"move, no body":                            {"POST", "/admin/categories/learning/move", ""},
		"retire, no version":                       {"POST", "/admin/subcategories/courses/retirement", `{}`},
		"retire, negative version":                 {"POST", "/admin/subcategories/courses/retirement", `{"version": -2}`},
		"retire, no body":                          {"POST", "/admin/subcategories/courses/retirement", ""},
		"restore, no version":                      {"POST", "/admin/categories/learning/restoration", `{}`},
		"restore, text version":                    {"POST", "/admin/categories/learning/restoration", `{"version": "x"}`},
		"delete, no version":                       {"DELETE", "/admin/activities/fire-warden", ""},
		"delete, empty version":                    {"DELETE", "/admin/activities/fire-warden?version=", ""},
		"delete, version x":                        {"DELETE", "/admin/activities/fire-warden?version=x", ""},
		"delete, negative version":                 {"DELETE", "/admin/activities/fire-warden?version=-1", ""},
		"delete, fraction version":                 {"DELETE", "/admin/activities/fire-warden?version=1.5", ""},
		"delete, version too big":                  {"DELETE", "/admin/activities/fire-warden?version=99999999999999999999", ""},
	} {
		store := storeWithItems()
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, tc.method, tc.path, tc.body)
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message == "" || got.ErrorCode != "" || len(store.calls) != 0 {
			t.Errorf("%s: %d %s, %d store calls; want 400 with no errorCode and no store call", name, rec.Code, rec.Body, len(store.calls))
		}
	}
}

// A create and an edit carry every field the contract marks required. One left out is 400 with no errorCode, naming
// the field, before the store is asked: an edit replaces every field, so a hint left out would otherwise wipe the
// stored one. null is a value for the three nullable fields (hint, maxPerYear, limitText) and a refusal for
// caption and hackathon. A name, coins or approver left out is not checked here: the store's rules refuse it with
// their own codes (TestAdminActivityFieldsReachTheStore).
func TestAdminCatalogRequiredFields(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	type body = map[string]any
	activity := func(extra string, v any) body {
		return body{"name": "Fire warden", "hint": nil, "coins": 5, "maxPerYear": nil, "limitText": nil, "approver": "LEAD", "hackathon": false, extra: v}
	}
	nullableMsg := func(f string) string { return f + " is required. Send null for none." }
	plainMsg := func(f string) string { return f + " is required." }
	for _, tc := range []struct {
		name         string
		method, path string
		full         body
		okStatus     int
		nullable     []string // may be null, but not left out
		plain        []string // neither null nor left out
	}{
		{"create category", http.MethodPost, "/admin/categories", body{"name": "Learning", "caption": "Grow"}, 201, nil, []string{"caption"}},
		{"update category", http.MethodPut, "/admin/categories/learning", body{"version": 3, "name": "Learning", "caption": "Grow"}, 200, nil, []string{"caption"}},
		{"create activity", http.MethodPost, "/admin/activities", activity("subcategoryId", "courses"), 201, []string{"hint", "maxPerYear", "limitText"}, []string{"hackathon"}},
		{"update activity", http.MethodPut, "/admin/activities/fire-warden", activity("version", 2), 200, []string{"hint", "maxPerYear", "limitText"}, []string{"hackathon"}},
	} {
		send := func(b body) (*httptest.ResponseRecorder, *fakeAdminCatalog) {
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			store := storeWithItems()
			return serveAdmin(NewAdminCatalogHandler(store), catalogManager, tc.method, tc.path, string(raw)), store
		}
		without := func(f string, value ...any) body {
			b := body{}
			for k, v := range tc.full {
				b[k] = v
			}
			delete(b, f)
			if len(value) == 1 {
				b[f] = value[0]
			}
			return b
		}
		refused := func(what string, b body, wantMsg string) {
			t.Helper()
			rec, store := send(b)
			if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.ErrorCode != "" || got.Message != wantMsg || len(store.calls) != 0 {
				t.Errorf("%s, %s: %d %s, %d store calls; want 400 %q with no errorCode and no store call", tc.name, what, rec.Code, rec.Body, len(store.calls), wantMsg)
			}
		}
		if rec, _ := send(tc.full); rec.Code != tc.okStatus {
			t.Fatalf("%s: the complete body is %d %s, want %d", tc.name, rec.Code, rec.Body, tc.okStatus)
		}
		for _, f := range tc.nullable {
			refused(f+" left out", without(f), nullableMsg(f))
			if rec, _ := send(without(f, nil)); rec.Code != tc.okStatus {
				t.Errorf("%s, %s null: %d %s, want %d", tc.name, f, rec.Code, rec.Body, tc.okStatus)
			}
		}
		for _, f := range tc.plain {
			refused(f+" left out", without(f), plainMsg(f))
			refused(f+" null", without(f, nil), plainMsg(f))
		}
	}
	// An edit names its version before anything else.
	store := storeWithItems()
	rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodPut, "/admin/activities/fire-warden", `{"name": "x"}`)
	if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message != errMsgBadCatalogVersion || len(store.calls) != 0 {
		t.Errorf("an edit with nothing: %d %s, want the version refused first", rec.Code, rec.Body)
	}
	// An empty caption is a value, not an absence.
	if rec := serveAdmin(NewAdminCatalogHandler(storeWithItems()), catalogManager, http.MethodPost, "/admin/categories", `{"name": "x", "caption": ""}`); rec.Code != http.StatusCreated {
		t.Errorf("an empty caption: %d %s", rec.Code, rec.Body)
	}
	// A nullable field of the wrong type is refused like any other (the decoder does not name the field of a custom
	// unmarshaler, so the message is the generic one).
	for _, wrong := range []string{`"hint": 5, "maxPerYear": null, "limitText": null`, `"hint": null, "maxPerYear": "2", "limitText": null`, `"hint": null, "maxPerYear": null, "limitText": true`} {
		store := storeWithItems()
		rec = serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodPost, "/admin/activities",
			`{"subcategoryId": "courses", "name": "x", `+wrong+`, "coins": 1, "approver": "LEAD", "hackathon": false}`)
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message == "" || got.ErrorCode != "" || len(store.calls) != 0 {
			t.Errorf("%s: %d %s, %d store calls; want 400 with no errorCode and no store call", wrong, rec.Code, rec.Body, len(store.calls))
		}
	}
}

// A version of 0 is a seeded item that was never written: it is a valid version, on the body and in the query.
func TestAdminCatalogVersionZero(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	for _, op := range []string{"update category", "update sub-category", "retire sub-category", "delete sub-category"} {
		for _, o := range adminOps() {
			if o.name != op {
				continue
			}
			path, body := o.path, o.body
			if o.method == http.MethodDelete {
				path = strings.Split(path, "?")[0] + "?version=0"
			} else {
				body = strings.Replace(body, `"version": 3`, `"version": 0`, 1)
			}
			store := storeWithItems()
			rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, o.method, path, body)
			if rec.Code != o.status || len(store.calls) != 1 {
				t.Errorf("%s at version 0: %d %s, %d store calls; want %d and one", op, rec.Code, rec.Body, len(store.calls), o.status)
				continue
			}
			if store.calls[0].version != 0 {
				t.Errorf("%s at version 0: the store was asked for version %d", op, store.calls[0].version)
			}
		}
	}
}

// A path id is a catalog id (lower-case letters and digits in runs split by single hyphens, 64 characters at most)
// or the request is 400 with no errorCode and the store is not asked. Each route gets a body its handler accepts,
// so it is the id in the path that is refused, and nothing else.
func TestAdminSlugParam(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	long := strings.Repeat("a", 65)
	bad := []string{"Bad_Id", "UPPER", "has%20space", "-lead", "trail-", "double--hyphen", "dot.dot", "caf%C3%A9", long}
	edits := map[string]string{
		"categories":    `{"version": 1, "name": "x", "caption": ""}`,
		"subcategories": `{"version": 1, "name": "x"}`,
		"activities":    `{"version": 1, ` + activityRequest[1:],
	}
	type route struct{ method, path, body string }
	var routes []route
	for _, seg := range []string{"categories", "subcategories", "activities"} {
		routes = append(routes,
			route{"PUT", "/admin/" + seg + "/ID", edits[seg]},
			route{"POST", "/admin/" + seg + "/ID/move", `{"direction": "up"}`},
			route{"POST", "/admin/" + seg + "/ID/retirement", `{"version": 1}`},
			route{"POST", "/admin/" + seg + "/ID/restoration", `{"version": 1}`},
			route{"DELETE", "/admin/" + seg + "/ID?version=1", ""},
		)
	}
	// The same routes with a good id are accepted, so a bad id is the only thing the loop below changes.
	for _, rt := range routes {
		store := storeWithItems()
		if rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, rt.method, strings.Replace(rt.path, "ID", "fire-warden", 1), rt.body); rec.Code >= 400 || len(store.calls) != 1 {
			t.Fatalf("%s %s with a good id: %d %s, %d store calls; the test body is not one the handler accepts", rt.method, rt.path, rec.Code, rec.Body, len(store.calls))
		}
	}
	for _, id := range bad {
		for _, rt := range routes {
			store := storeWithItems()
			path := strings.Replace(rt.path, "ID", id, 1)
			rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, rt.method, path, rt.body)
			if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message != errMsgBadCatalogID || got.ErrorCode != "" || len(store.calls) != 0 {
				t.Errorf("%s %s: %d %s, %d store calls; want 400 %q with no errorCode and no store call", rt.method, path, rec.Code, rec.Body, len(store.calls), errMsgBadCatalogID)
			}
		}
	}
	// The longest id there is, and a hyphenated one, pass.
	for _, id := range []string{strings.Repeat("a", 64), "work-anniversary-2", "x"} {
		store := storeWithItems()
		if rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, "DELETE", "/admin/activities/"+id+"?version=1", ""); rec.Code != http.StatusNoContent || len(store.calls) != 1 {
			t.Errorf("id %q: %d %s, %d store calls; want 204 and one", id, rec.Code, rec.Body, len(store.calls))
		}
	}
}

// What the audit answers: a page of entries, newest first as the store gave them, and the size of the list.
func TestAdminCatalogAudit(t *testing.T) {
	at := time.Date(2027, 3, 4, 9, 30, 0, 0, time.UTC)
	store := &fakeAdminCatalog{total: 7, entries: []repository.AuditEntry{
		{ID: 12, Kind: catalog.KindActivity, EntityID: "fire-marshal", Action: "updated", ActorEmail: "amaya@example.com", ActorName: "Test Admin", At: at,
			Before: json.RawMessage(`{"coins": 5, "name": "Fire Marshal"}`), After: json.RawMessage(`{"coins": 7, "name": "Fire Marshal"}`)},
		{ID: 11, Kind: catalog.KindCategory, EntityID: "learning", Action: "created", ActorEmail: "cat@example.com", At: at.Add(-time.Hour),
			After: json.RawMessage(`{"name": "Learning"}`)},
		{ID: 10, Kind: catalog.KindSubcategory, EntityID: "old-shelf", Action: "deleted", ActorEmail: "cat@example.com", ActorName: "", At: at.Add(-2 * time.Hour),
			Before: json.RawMessage(`{"name": "Old shelf"}`)},
	}}
	rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodGet, "/admin/catalog/audit?entityType=ACTIVITY&entityId=fire-marshal&limit=20&offset=40", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("the handler set Cache-Control %q; NoStore does", cc)
	}
	got := decode[struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}](t, rec)
	if got.Total != 7 || len(got.Items) != 3 {
		t.Fatalf("answer = %+v", got)
	}
	wantFirst := map[string]any{
		"id": float64(12), "entityType": "ACTIVITY", "entityId": "fire-marshal", "action": "updated", "actorName": "Test Admin",
		"actorEmail": "amaya@example.com", "at": "2027-03-04T09:30:00Z",
		"before": map[string]any{"coins": float64(5), "name": "Fire Marshal"}, "after": map[string]any{"coins": float64(7), "name": "Fire Marshal"},
	}
	if !reflect.DeepEqual(got.Items[0], wantFirst) {
		t.Errorf("first entry = %v\n want %v", got.Items[0], wantFirst)
	}
	// A create has no before; an actor the token gave no name is null; a delete has no after.
	if v, present := got.Items[1]["before"]; !present || v != nil || got.Items[1]["actorName"] != nil || got.Items[1]["after"] == nil {
		t.Errorf("created entry = %v", got.Items[1])
	}
	if v, present := got.Items[2]["after"]; !present || v != nil || got.Items[2]["before"] == nil || got.Items[2]["entityType"] != "SUBCATEGORY" || got.Items[2]["actorName"] != nil {
		t.Errorf("deleted entry = %v", got.Items[2])
	}
	want := []adminCall{{op: "CatalogAudit", kind: catalog.KindActivity, id: "fire-marshal", limit: 20, offset: 40}}
	if !reflect.DeepEqual(store.calls, want) {
		t.Errorf("store calls = %+v, want %+v", store.calls, want)
	}
}

// With no filter the whole audit is asked for, 50 to a page from the start; an empty audit is {"items": [], "total": 0}.
func TestAdminCatalogAuditDefaults(t *testing.T) {
	for path, want := range map[string]adminCall{
		"/admin/catalog/audit":                                {op: "CatalogAudit", limit: 50},
		"/admin/catalog/audit?entityType=CATEGORY":            {op: "CatalogAudit", kind: catalog.KindCategory, limit: 50},
		"/admin/catalog/audit?entityId=safety":                {op: "CatalogAudit", id: "safety", limit: 50},
		"/admin/catalog/audit?entityType=&entityId=":          {op: "CatalogAudit", limit: 50},
		"/admin/catalog/audit?limit=100&offset=0":             {op: "CatalogAudit", limit: 100},
		"/admin/catalog/audit?entityType=SUBCATEGORY&limit=1": {op: "CatalogAudit", kind: catalog.KindSubcategory, limit: 1},
	} {
		store := &fakeAdminCatalog{}
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodGet, path, "")
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[],"total":0}` {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if !reflect.DeepEqual(store.calls, []adminCall{want}) {
			t.Errorf("%s: store calls %+v, want %+v", path, store.calls, want)
		}
	}
}

// People Operations reads the audit and nothing else of the catalog (security review TM-14): through the guard, as
// cmd/server mounts the two reads (NoStore, then the route's permission), a People Operations group reaches the
// audit and is refused the tree, a Catalog Manager group reaches both, and anyone else neither. The group is read
// from the token on every request: the same user who loses the group is refused at once. Every answer, the
// refusals included, is no-store.
func TestAdminCatalogAuditReaders(t *testing.T) {
	captureLogs(t) // the guard logs every refusal
	cfg := testAccess()
	cfg.AllowedDomains = []string{"example.com"} // RFC 2606 test addresses only
	g := NewAccessGuard(cfg)
	store := &fakeAdminCatalog{}
	h := NewAdminCatalogHandler(store)
	serve := func(u *reqctx.User, path string) *httptest.ResponseRecorder {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(reqctx.WithUser(c.Request.Context(), u))
		})
		r.GET("/admin/catalog", NoStore(), g.Require(PermManageCatalog), h.Tree)
		r.GET("/admin/catalog/audit", NoStore(), g.Require(PermReadCatalogAudit), h.Audit)
		return do(r, http.MethodGet, path, "")
	}
	user := func(groups ...string) *reqctx.User {
		return &reqctx.User{Email: "reader@example.com", UserID: "u-7", Groups: groups}
	}
	for _, tc := range []struct {
		name        string
		user        *reqctx.User
		audit, tree int
	}{
		{"people ops", user("po-a"), http.StatusOK, http.StatusForbidden},
		{"the other people ops group", user("po-b"), http.StatusOK, http.StatusForbidden},
		{"catalog manager", user("cat"), http.StatusOK, http.StatusOK},
		{"both", user("po-a", "cat"), http.StatusOK, http.StatusOK},
		{"the same user without the group", user(), http.StatusForbidden, http.StatusForbidden},
		{"house organizer", user("house-phoenix-organizers"), http.StatusForbidden, http.StatusForbidden},
		{"outside the domain", &reqctx.User{Email: "x@partner.example", UserID: "u-8", Groups: []string{"po-a", "cat"}}, http.StatusForbidden, http.StatusForbidden},
	} {
		for path, want := range map[string]int{"/admin/catalog/audit?entityType=ACTIVITY": tc.audit, "/admin/catalog": tc.tree} {
			store.calls = nil
			rec := serve(tc.user, path)
			if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s, %s: %d with Cache-Control %q, want %d with no-store", tc.name, path, rec.Code, rec.Header().Get("Cache-Control"), want)
			}
			if asked := len(store.calls) > 0; asked != (want == http.StatusOK) {
				t.Errorf("%s, %s: store asked %v, want %v", tc.name, path, asked, want == http.StatusOK)
			}
		}
	}
}

// entityType is one of the three kinds, exactly; entityId is a catalog id; the page is in range. Anything else is
// 400 with no errorCode before the store is asked.
func TestAdminCatalogAuditRefusals(t *testing.T) {
	for name, query := range map[string]string{
		"other type":        "entityType=OTHER",
		"lower-case type":   "entityType=activity",
		"mixed-case type":   "entityType=Activity",
		"plural type":       "entityType=ACTIVITIES",
		"type with a space": "entityType=ACTIVITY%20",
		"bad id":            "entityType=ACTIVITY&entityId=Bad_Slug",
		"bad id, no type":   "entityId=UPPER",
		"long id":           "entityId=" + strings.Repeat("a", 65),
		"limit 0":           "limit=0",
		"limit 101":         "limit=101",
		"limit text":        "limit=x",
		"offset -1":         "offset=-1",
		"offset text":       "offset=x",
	} {
		store := &fakeAdminCatalog{}
		rec := serveAdmin(NewAdminCatalogHandler(store), catalogManager, http.MethodGet, "/admin/catalog/audit?"+query, "")
		if got := decode[errorBody](t, rec); rec.Code != http.StatusBadRequest || got.Message == "" || got.ErrorCode != "" || len(store.calls) != 0 {
			t.Errorf("%s: %d %s, %d store calls; want 400 with no errorCode and no store call", name, rec.Code, rec.Body, len(store.calls))
		}
	}
	logs := captureLogs(t)
	boom := fmt.Errorf("read: %w", &mysql.MySQLError{Number: 1146, Message: "Table 'ada@example.com' doesn't exist"})
	rec := serveAdmin(NewAdminCatalogHandler(&fakeAdminCatalog{err: boom}), catalogManager, http.MethodGet, "/admin/catalog/audit", "")
	if got := decode[errorBody](t, rec); rec.Code != http.StatusInternalServerError || got.Message != ErrMsgInternal || got.ErrorCode != "" {
		t.Errorf("failing store: %d %s", rec.Code, rec.Body)
	}
	if out := logs.String(); !strings.Contains(out, "mysql error 1146") || strings.Contains(out, "ada@example.com") {
		t.Errorf("the log should hold the error number only: %s", out)
	}
}

// A nameless token is a nameless actor, and an actor is the token's address as it came.
func TestAdminCatalogActor(t *testing.T) {
	captureLogs(t) // a write logs its catalog_changed line
	store := storeWithItems()
	nameless := &reqctx.User{Email: "pat@example.com", UserID: "u-3"}
	serveAdmin(NewAdminCatalogHandler(store), nameless, http.MethodPost, "/admin/categories", `{"name": "Learning", "caption": ""}`)
	if len(store.calls) != 1 || store.calls[0].actor != (repository.Actor{Email: "pat@example.com"}) {
		t.Errorf("actor = %+v", store.calls)
	}
}

// The route table builds the handlers from a zero app: the methods that return a handler must not read the
// receiver before the request.
func TestAdminCatalogMethodsNeedNoReceiver(t *testing.T) {
	var h *AdminCatalogHandler
	for _, k := range []catalog.Kind{catalog.KindCategory, catalog.KindSubcategory, catalog.KindActivity} {
		if h.Move(k) == nil || h.Retire(k) == nil || h.Restore(k) == nil || h.Delete(k) == nil {
			t.Errorf("a nil handler returned no function for %s", k)
		}
	}
}
