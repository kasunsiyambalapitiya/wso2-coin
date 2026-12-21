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

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"gopkg.in/yaml.v3"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/middleware"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
)

func init() { gin.SetMode(gin.TestMode) }

// expectedPerms is backend-spec §6.2 and §5.2, written out by hand: every
// route needs PermAuthenticated in milestone 1. A route added to the table
// without a row here, or with another permission, fails the test. Each
// feature adds its rows.
var expectedPerms = map[string]handler.Permission{
	"GET /catalog":                     handler.PermAuthenticated,
	"GET /users/me":                    handler.PermAuthenticated,
	"GET /wallets":                     handler.PermAuthenticated,
	"GET /employees":                   handler.PermAuthenticated,
	"POST /evidence":                   handler.PermAuthenticated,
	"DELETE /evidence/:id":             handler.PermAuthenticated,
	"POST /claims":                     handler.PermAuthenticated,
	"GET /claims":                      handler.PermAuthenticated,
	"GET /claims/:claimNo":             handler.PermAuthenticated,
	"POST /claims/:claimNo/withdrawal": handler.PermAuthenticated,
	"GET /users/me/limits":             handler.PermAuthenticated,

	// Milestone 2: the approver side. The queue, the decided list and one claim are open to any employee and
	// answer by the record rule (a lead's or an organizer's queue is not a group); the list of every waiting
	// claim is People Operations'.
	"GET /approvals/queue":           handler.PermAuthenticated,
	"GET /approvals/waiting":         handler.PermPeopleOps,
	"GET /approvals/decided":         handler.PermAuthenticated,
	"GET /approvals/claims/:claimNo": handler.PermAuthenticated,
	// A decision is the record rule too: the service refuses a claim the caller may not decide with a 404.
	"POST /approvals/claims/:claimNo/rejection": handler.PermAuthenticated,
	"POST /approvals/claims/:claimNo/approval":  handler.PermAuthenticated,

	// Catalog management: every route is the catalog manager's, but for the audit, which People Operations may read
	// too (security review TM-14). A person who is only People Operations is refused the tree and every write.
	"GET /admin/catalog":                        handler.PermManageCatalog,
	"GET /admin/catalog/audit":                  handler.PermReadCatalogAudit,
	"POST /admin/categories":                    handler.PermManageCatalog,
	"PUT /admin/categories/:id":                 handler.PermManageCatalog,
	"POST /admin/categories/:id/move":           handler.PermManageCatalog,
	"POST /admin/categories/:id/retirement":     handler.PermManageCatalog,
	"POST /admin/categories/:id/restoration":    handler.PermManageCatalog,
	"DELETE /admin/categories/:id":              handler.PermManageCatalog,
	"POST /admin/subcategories":                 handler.PermManageCatalog,
	"PUT /admin/subcategories/:id":              handler.PermManageCatalog,
	"POST /admin/subcategories/:id/move":        handler.PermManageCatalog,
	"POST /admin/subcategories/:id/retirement":  handler.PermManageCatalog,
	"POST /admin/subcategories/:id/restoration": handler.PermManageCatalog,
	"DELETE /admin/subcategories/:id":           handler.PermManageCatalog,
	"POST /admin/activities":                    handler.PermManageCatalog,
	"PUT /admin/activities/:id":                 handler.PermManageCatalog,
	"POST /admin/activities/:id/move":           handler.PermManageCatalog,
	"POST /admin/activities/:id/retirement":     handler.PermManageCatalog,
	"POST /admin/activities/:id/restoration":    handler.PermManageCatalog,
	"DELETE /admin/activities/:id":              handler.PermManageCatalog,

	// Payments: People Operations only. A catalog manager who is not People Operations is refused.
	"GET /admin/payments":                 handler.PermPeopleOps,
	"POST /admin/payments/:claimNo/retry": handler.PermPeopleOps,
	"GET /admin/treasury":                 handler.PermPeopleOps,
}

// testReadsPerMinute is the reads bucket's size the route tests build the table with: REWARDS_READS_PER_MINUTE's
// default.
const testReadsPerMinute = 120

// expectedLimits is every rate limit, written out by hand: the bucket a route shares and how many requests
// per minute one user gets. A route absent from the map has no limit. A route added to the table with a limit
// (or a limit changed) without a row here fails the test, so each feature adds its rows.
var expectedLimits = map[string]rateLimit{
	// Every read shares the reads bucket (REWARDS_READS_PER_MINUTE, 120 by default) but the organizer search, which is
	// called as the user types and keeps its own (security review: GET /wallets calls transaction-service each time).
	"GET /users/me":                    {"reads", 120},
	"GET /users/me/limits":             {"reads", 120},
	"GET /catalog":                     {"reads", 120},
	"GET /wallets":                     {"reads", 120},
	"GET /claims":                      {"reads", 120},
	"GET /claims/:claimNo":             {"reads", 120},
	"GET /approvals/queue":             {"reads", 120},
	"GET /approvals/waiting":           {"reads", 120},
	"GET /approvals/decided":           {"reads", 120},
	"GET /approvals/claims/:claimNo":   {"reads", 120},
	"GET /admin/catalog":               {"reads", 120},
	"GET /admin/catalog/audit":         {"reads", 120},
	"GET /admin/payments":              {"reads", 120},
	"GET /admin/treasury":              {"reads", 120},
	"GET /employees":                   {"search", 60},
	"POST /evidence":                   {"evidence", 20},
	"DELETE /evidence/:id":             {"evidence", 20},
	"POST /claims":                     {"claims", 10},
	"POST /claims/:claimNo/withdrawal": {"claims", 10},

	// Decisions share one bucket with the admin writes (backend-spec §3).
	"POST /approvals/claims/:claimNo/rejection": {"admin", 60},
	"POST /approvals/claims/:claimNo/approval":  {"admin", 60},

	// The catalog writes share that bucket; the tree and the history are reads (above).
	"POST /admin/categories":                    {"admin", 60},
	"PUT /admin/categories/:id":                 {"admin", 60},
	"POST /admin/categories/:id/move":           {"admin", 60},
	"POST /admin/categories/:id/retirement":     {"admin", 60},
	"POST /admin/categories/:id/restoration":    {"admin", 60},
	"DELETE /admin/categories/:id":              {"admin", 60},
	"POST /admin/subcategories":                 {"admin", 60},
	"PUT /admin/subcategories/:id":              {"admin", 60},
	"POST /admin/subcategories/:id/move":        {"admin", 60},
	"POST /admin/subcategories/:id/retirement":  {"admin", 60},
	"POST /admin/subcategories/:id/restoration": {"admin", 60},
	"DELETE /admin/subcategories/:id":           {"admin", 60},
	"POST /admin/activities":                    {"admin", 60},
	"PUT /admin/activities/:id":                 {"admin", 60},
	"POST /admin/activities/:id/move":           {"admin", 60},
	"POST /admin/activities/:id/retirement":     {"admin", 60},
	"POST /admin/activities/:id/restoration":    {"admin", 60},
	"DELETE /admin/activities/:id":              {"admin", 60},

	// A retry by hand is an admin write; the list and the treasury are reads (above).
	"POST /admin/payments/:claimNo/retry": {"admin", 60},
}

func gin2openapi(path string) string {
	return regexp.MustCompile(`:([A-Za-z]+)`).ReplaceAllString(path, `{$1}`)
}

func TestRoutePermissionsMatchSpec(t *testing.T) {
	got := map[string]handler.Permission{}
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		key := r.Method + " " + r.Path
		if _, dup := got[key]; dup {
			t.Errorf("route %s registered twice", key)
		}
		got[key] = r.Perm
		if want, ok := expectedPerms[key]; !ok {
			t.Errorf("route %s has no row in expectedPerms (backend-spec §6.2)", key)
		} else if want != r.Perm {
			t.Errorf("route %s requires %v, spec says %v", key, r.Perm, want)
		}
	}
	for key := range expectedPerms {
		if _, ok := got[key]; !ok {
			t.Errorf("spec route %s is not registered", key)
		}
	}
}

func TestRouteRateLimitsMatchSpec(t *testing.T) {
	limited := map[string]bool{}
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		key := r.Method + " " + r.Path
		want, ok := expectedLimits[key]
		switch {
		case r.Limit == nil && ok:
			t.Errorf("route %s has no limit, the spec says %s %d/min", key, want.name, want.perMinute)
		case r.Limit != nil && !ok:
			t.Errorf("route %s is limited (%s %d/min) but has no row in expectedLimits", key, r.Limit.name, r.Limit.perMinute)
		case r.Limit != nil && *r.Limit != want:
			t.Errorf("route %s is limited to %s %d/min, the spec says %s %d/min", key, r.Limit.name, r.Limit.perMinute, want.name, want.perMinute)
		}
		if r.Limit != nil {
			limited[key] = true
		}
	}
	for key := range expectedLimits {
		if !limited[key] {
			t.Errorf("limited route %s is not registered with a limit", key)
		}
	}
	// A bucket is one limit: two routes sharing a name must share its size too.
	size := map[string]int{}
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		if r.Limit == nil {
			continue
		}
		if n, ok := size[r.Limit.name]; ok && n != r.Limit.perMinute {
			t.Errorf("bucket %q is %d/min on one route and %d/min on another", r.Limit.name, n, r.Limit.perMinute)
		}
		size[r.Limit.name] = r.Limit.perMinute
	}
}

// Every GET of the table shares the reads bucket, sized by the number routeTable is given (REWARDS_READS_PER_MINUTE),
// but the organizer search, which keeps its search bucket; every write keeps a bucket of its own kind, never the reads.
// /health and /health/dependencies are not in the table, so no bucket touches them.
func TestReadsShareOneBucket(t *testing.T) {
	const size = 7 // not the default, so a hard-coded number in the table would show
	reads := 0
	for _, r := range routeTable(&app{}, size) {
		key := r.Method + " " + r.Path
		switch {
		case strings.HasPrefix(r.Path, "/health"):
			t.Errorf("%s is in the route table; the health checks skip auth and every limit", key)
		case r.Limit == nil:
			t.Errorf("%s has no rate limit", key)
		case key == "GET /employees":
			if r.Limit.name != "search" {
				t.Errorf("%s uses the %q bucket, want its own search bucket", key, r.Limit.name)
			}
		case r.Method == http.MethodGet:
			reads++
			if *r.Limit != (rateLimit{"reads", size}) {
				t.Errorf("%s is limited to %s %d/min, want reads %d/min", key, r.Limit.name, r.Limit.perMinute, size)
			}
		case r.Limit.name == "reads":
			t.Errorf("%s is a write in the reads bucket", key)
		}
	}
	if reads != 14 {
		t.Errorf("%d reads use the reads bucket, want the 14 GETs other than the organizer search", reads)
	}
}

// Every route with a rate limit documents the limiter's 429 in openapi.yaml, as the limited routes always have.
func TestOpenAPILimitedRoutesDocument429(t *testing.T) {
	doc := loadOpenAPI(t)
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		if r.Limit == nil {
			continue
		}
		op, ok := doc.Paths[gin2openapi(r.Path)][strings.ToLower(r.Method)]
		if !ok {
			continue // TestEveryRegisteredRouteIsInOpenAPI says so
		}
		if _, ok := op.Responses["429"]; !ok {
			t.Errorf("%s %s is rate limited (%s) but documents no 429", r.Method, gin2openapi(r.Path), r.Limit.name)
		}
	}
}

// quietGuard is a guard whose three role settings are all set, so NewAccessGuard logs no startup warning
// into a test's output. po and cat are the groups matrixToken tokens carry for People Operations and Catalog
// Manager; no route needs a House organizer yet.
func quietGuard() *handler.AccessGuard {
	return handler.NewAccessGuard(handler.AccessConfig{AllowedDomains: []string{"wso2.com"},
		PeopleOpsGroups: []string{"po"}, CatalogManagerGroups: []string{"cat"}, HouseGroups: map[int][]string{3: {"h3"}}})
}

func TestRoutesBuild(t *testing.T) {
	prev := slog.Default() // the request logger's lines stay out of the test output
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(prev)
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("route table panics in Gin: %v", v)
		}
	}()
	r := newRouter(routerDeps{auth: func(c *gin.Context) {}, guard: quietGuard(),
		limiter: middleware.NewLimiter(), app: &app{health: handler.NewHealthHandler(nil)}, readsPerMinute: testReadsPerMinute})
	for _, path := range []string{"/health", "/health/dependencies"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

// TM-6: with localOnly (decode-only mode) the router refuses a Host that is not this machine before auth runs;
// without it any Host is served, as the gateway in front of a deployment decides that.
func TestRouterLocalOnly(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(prev)
	for _, localOnly := range []bool{true, false} {
		authRan := false
		r := newRouter(routerDeps{auth: func(c *gin.Context) { authRan = true }, guard: quietGuard(),
			limiter: middleware.NewLimiter(), app: &app{health: handler.NewHealthHandler(nil)}, readsPerMinute: testReadsPerMinute, localOnly: localOnly})
		for host, local := range map[string]bool{"localhost:8080": true, "rebind.example:8080": false} {
			authRan = false
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			want := http.StatusOK
			if localOnly && !local {
				want = http.StatusForbidden
			}
			if rec.Code != want || authRan != (want == http.StatusOK) {
				t.Errorf("localOnly %v, Host %s: %d, auth ran %v; want %d", localOnly, host, rec.Code, authRan, want)
			}
		}
	}
}

// Every request is logged, one auth refused included, and a panic in auth
// answers the fixed 500 instead of dropping the connection.
func TestMiddlewareLogsRefusalsAndRecoversAuthPanics(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	for name, tc := range map[string]struct {
		auth   gin.HandlerFunc
		status int
	}{
		"refused": {func(c *gin.Context) { c.AbortWithStatus(http.StatusUnauthorized) }, http.StatusUnauthorized},
		"panics":  {func(*gin.Context) { panic("auth broke") }, http.StatusInternalServerError},
	} {
		buf.Reset()
		r := newRouter(routerDeps{auth: tc.auth, guard: quietGuard(),
			limiter: middleware.NewLimiter(), app: &app{health: handler.NewHealthHandler(nil)}, readsPerMinute: testReadsPerMinute})
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if v := recover(); v != nil {
					t.Errorf("%s: panic escaped the router: %v", name, v)
				}
			}()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/users/me", nil))
		}()
		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d", name, rec.Code, tc.status)
		}
		if out := buf.String(); !strings.Contains(out, "request completed") || !strings.Contains(out, "status="+strconv.Itoa(tc.status)) {
			t.Errorf("%s: not logged: %s", name, out)
		}
	}
}

type openapiSchema struct {
	Type       string                   `yaml:"type"`
	Nullable   bool                     `yaml:"nullable"`
	Enum       []any                    `yaml:"enum"`
	Pattern    string                   `yaml:"pattern"`
	MinLength  int                      `yaml:"minLength"`
	MaxLength  int                      `yaml:"maxLength"`
	Properties map[string]openapiSchema `yaml:"properties"`
	Required   []string                 `yaml:"required"`
	AllOf      []any                    `yaml:"allOf"`
}

type openapiDoc struct {
	Paths map[string]map[string]struct {
		Responses map[string]any `yaml:"responses"`
	} `yaml:"paths"`
	Components struct {
		Schemas map[string]openapiSchema `yaml:"schemas"`
	} `yaml:"components"`
}

func loadOpenAPI(t *testing.T) openapiDoc {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc openapiDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// containerOnly are the routes the server registers but openapi.yaml leaves out, so the Choreo gateway does not
// publish them: GET /health/dependencies answers without a token and tells every dependency's state (security
// review CL-1). Local runs and Choreo's probes reach the container directly.
var containerOnly = []string{"GET /health/dependencies"}

func TestEveryRegisteredRouteIsInOpenAPI(t *testing.T) {
	doc := loadOpenAPI(t)
	for _, key := range containerOnly {
		method, path, _ := strings.Cut(key, " ")
		if _, ok := doc.Paths[path][strings.ToLower(method)]; ok {
			t.Errorf("openapi.yaml documents %s, which must stay off the gateway", key)
		}
	}
	registered := map[string]bool{"GET /health": true}
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		registered[r.Method+" "+gin2openapi(r.Path)] = true
	}
	for key := range registered {
		method, path, _ := strings.Cut(key, " ")
		op, ok := doc.Paths[path][strings.ToLower(method)]
		if !ok {
			t.Errorf("%s has no openapi.yaml operation", key)
			continue
		}
		if !strings.HasPrefix(path, "/health") {
			if _, ok := op.Responses["403"]; !ok {
				t.Errorf("%s does not declare 403", key)
			}
		}
	}
	for path, ops := range doc.Paths {
		for method := range ops {
			if method == "parameters" {
				continue
			}
			if key := strings.ToUpper(method) + " " + path; !registered[key] {
				t.Errorf("openapi.yaml documents %s, which is not registered", key)
			}
		}
	}
}

// OpenAPI 3.0.x applies nullable only beside an explicit type, and an allOf member still rejects null, so a
// nullable property must carry its own type. /users/me answers house: null when HR has no House.
func TestOpenAPINullablePropertiesCarryAType(t *testing.T) {
	doc := loadOpenAPI(t)
	for name, schema := range doc.Components.Schemas {
		for prop, ps := range schema.Properties {
			if ps.Nullable && ps.Type == "" {
				t.Errorf("%s.%s is nullable without a type", name, prop)
			}
		}
	}
	house, ok := doc.Components.Schemas["Me"].Properties["house"]
	if !ok {
		t.Fatal("Me has no house property")
	}
	if house.Type != "object" || !house.Nullable || len(house.AllOf) != 0 {
		t.Fatalf("Me.house = %+v, want an inline nullable object", house)
	}
	if house.Properties["id"].Type != "integer" || house.Properties["name"].Type != "string" || strings.Join(house.Required, ",") != "id,name" {
		t.Fatalf("Me.house carries %+v, want House's id and name, both required", house)
	}
}

// A category's icon is in every category object the API answers, always there and null for none (CatalogCategory,
// AdminCategory, and the CATEGORY keys of an audit entry's before and after), and optional in the two bodies that
// write it (CreateCategory, EditCategory). Where it is written, its form is the rule the store checks: the pattern is
// catalog.IconPattern, the source the validator compiles, and the length catalog.MaxIconLength.
func TestOpenAPICategoryIcon(t *testing.T) {
	schemas := loadOpenAPI(t).Components.Schemas
	for _, tc := range []struct {
		where    string
		schema   openapiSchema
		required bool
		written  bool
	}{
		{"CatalogCategory", schemas["CatalogCategory"], true, false},
		{"AdminCategory", schemas["AdminCategory"], true, false},
		{"CreateCategory", schemas["CreateCategory"], false, true},
		{"EditCategory", schemas["EditCategory"], false, true},
		{"AuditEntry.before", schemas["AuditEntry"].Properties["before"], false, false},
		{"AuditEntry.after", schemas["AuditEntry"].Properties["after"], false, false},
	} {
		icon, ok := tc.schema.Properties["icon"]
		if !ok || icon.Type != "string" || !icon.Nullable {
			t.Errorf("%s.icon = %+v (present %v), want a nullable string", tc.where, icon, ok)
			continue
		}
		if got := slices.Contains(tc.schema.Required, "icon"); got != tc.required {
			t.Errorf("%s.icon required = %v, want %v", tc.where, got, tc.required)
		}
		if tc.written && (icon.Pattern != catalog.IconPattern || icon.MinLength != 1 || icon.MaxLength != catalog.MaxIconLength) {
			t.Errorf("%s.icon = pattern %q, length %d to %d; want the store's rule", tc.where, icon.Pattern, icon.MinLength, icon.MaxLength)
		}
	}
}

// /users/me carries the caller's roles and the two approver facts, all required; the two lists are never null.
func TestOpenAPIMeCarriesRoles(t *testing.T) {
	me := loadOpenAPI(t).Components.Schemas["Me"]
	for prop, typ := range map[string]string{"roles": "array", "organizedHouseIds": "array", "namedApprover": "boolean"} {
		ps, ok := me.Properties[prop]
		if !ok || ps.Type != typ || ps.Nullable {
			t.Errorf("Me.%s = %+v, want a non-nullable %s", prop, ps, typ)
		}
		if !slices.Contains(me.Required, prop) {
			t.Errorf("Me.%s is not required", prop)
		}
	}
}

// catalogCodes is every response a catalog route documents, by the rules of its handler: the success it answers, the
// guard's 401 and 403, the fixed 500, the limiter's 429 (the reads bucket for the tree and the history, the admin
// bucket for a write), a 400 for all but the tree, and for a write the 413 (it has a body, but a DELETE), a 404 for an item or a parent, a 409 for a refusal of the store and the 503 of the
// category lock for the writes that take it (every create and delete, and the move, retirement and restoration of a
// category).
func catalogCodes(method, path string) []string {
	codes := []string{"401", "403", "500"}
	add := func(c ...string) { codes = append(codes, c...) }
	switch {
	case path == "/admin/catalog":
		return append(codes, "200", "429")
	case path == "/admin/catalog/audit":
		return append(codes, "200", "400", "429")
	}
	add("400", "429")
	byID := strings.Contains(path, "{id}")
	switch {
	case method == http.MethodPost && !byID:
		add("201", "413")
	case method == http.MethodPut:
		add("200", "413")
	case method == http.MethodDelete:
		add("204")
	default:
		add("204", "413") // move, retirement, restoration
	}
	if byID || path != "/admin/categories" {
		add("404")
	}
	// A 409 is a stale version or a rule of the store; only a create of a category, and the move of a category or a
	// sub-category (no version, no rule), have none.
	if path != "/admin/categories" && !(strings.HasSuffix(path, "/move") && !strings.HasPrefix(path, "/admin/activities")) {
		add("409")
	}
	// The category lock: every create and every delete, of any kind (a create never takes the slug of an item whose
	// delete is under way), and the move, retirement and restoration of a category; no edit, and no move, retirement
	// or restoration of a sub-category or an activity.
	creates := method == http.MethodPost && !byID
	if creates || method == http.MethodDelete || (strings.HasPrefix(path, "/admin/categories") && method != http.MethodPut) {
		add("503")
	}
	return codes
}

// isPaymentsPath is a payments route: the payments' list and retry, and the treasury.
func isPaymentsPath(path string) bool {
	return strings.HasPrefix(path, "/admin/payments") || path == "/admin/treasury"
}

// Every catalog route documents the answers its handler gives (the codes' text is in the descriptions), and each 503
// is the one shared catalog_busy response.
func TestOpenAPICatalogRoutesDocumentTheirAnswers(t *testing.T) {
	doc := loadOpenAPI(t)
	checked := 0
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		if !strings.HasPrefix(r.Path, "/admin/") || isPaymentsPath(r.Path) {
			continue
		}
		path := gin2openapi(r.Path)
		op, ok := doc.Paths[path][strings.ToLower(r.Method)]
		if !ok {
			continue // TestEveryRegisteredRouteIsInOpenAPI says so
		}
		want := catalogCodes(r.Method, path)
		for _, code := range want {
			if _, ok := op.Responses[code]; !ok {
				t.Errorf("%s %s documents no %s", r.Method, path, code)
			}
		}
		for code := range op.Responses {
			if !slices.Contains(want, code) {
				t.Errorf("%s %s documents %s, which its handler never answers", r.Method, path, code)
			}
		}
		if busy, ok := op.Responses["503"].(map[string]any); ok && busy["$ref"] != "#/components/responses/CatalogBusy" {
			t.Errorf("%s %s documents its 503 as %v, want the shared CatalogBusy response", r.Method, path, busy)
		}
		checked++
	}
	if checked != 20 {
		t.Errorf("checked %d catalog routes, want 20", checked)
	}
	if !strings.Contains(readDoc(t, "../../openapi.yaml"), "catalog_busy") {
		t.Error("openapi.yaml does not document catalog_busy")
	}
}

// paymentsCodes is every response a payments route documents, by the rules of its handler: the success it answers, the
// guard's 401 and 403, the fixed 500, the limiter's 429 (the reads bucket for the list and the treasury, the admin
// bucket for the retry), and what each route adds: the list a 400 for a bad status or page; the retry a 400 for a bad
// claim number, a 404 and a 409 (already_paid, payment_in_progress), and no 413, as it reads no body; the treasury a
// 503 coins_unavailable.
var paymentsCodes = map[string][]string{
	"GET /admin/payments":                  {"200", "400", "401", "403", "429", "500"},
	"POST /admin/payments/{claimNo}/retry": {"200", "400", "401", "403", "404", "409", "429", "500"},
	"GET /admin/treasury":                  {"200", "401", "403", "429", "500", "503"},
}

// Every payments route documents the answers its handler gives, and the 409 of the retry names both of its codes.
func TestOpenAPIPaymentRoutesDocumentTheirAnswers(t *testing.T) {
	doc := loadOpenAPI(t)
	checked := 0
	for _, r := range routeTable(&app{}, testReadsPerMinute) {
		if !isPaymentsPath(r.Path) {
			continue
		}
		key := r.Method + " " + gin2openapi(r.Path)
		op, ok := doc.Paths[gin2openapi(r.Path)][strings.ToLower(r.Method)]
		if !ok {
			continue // TestEveryRegisteredRouteIsInOpenAPI says so
		}
		want, ok := paymentsCodes[key]
		if !ok {
			t.Errorf("%s has no row in paymentsCodes", key)
			continue
		}
		for _, code := range want {
			if _, ok := op.Responses[code]; !ok {
				t.Errorf("%s documents no %s", key, code)
			}
		}
		for code := range op.Responses {
			if !slices.Contains(want, code) {
				t.Errorf("%s documents %s, which its handler never answers", key, code)
			}
		}
		checked++
	}
	if checked != len(paymentsCodes) {
		t.Errorf("checked %d payments routes, want %d", checked, len(paymentsCodes))
	}
	spec := readDoc(t, "../../openapi.yaml")
	for _, text := range []string{"already_paid", "payment_in_progress", "This payment is being sent. Try again in a minute.", "coins_unavailable"} {
		if !strings.Contains(spec, text) {
			t.Errorf("openapi.yaml does not document %q", text)
		}
	}
	// The payment's failure codes are the payout's, no more and no fewer, and null: a PENDING or PAID payment carries a
	// null failureCode, and a strict OpenAPI 3.0.3 validator refuses a null that a nullable enum does not list.
	codes := []string{payout.CodeInsufficientFunds, payout.CodeWalletNotFound, payout.CodeTreasuryMismatch, payout.CodeTreasuryUnavailable,
		payout.CodeNotRegistered, payout.CodeReferenceConflict, payout.CodeServiceUnavailable, payout.CodeRejected}
	failureCode := loadOpenAPI(t).Components.Schemas["AdminPayment"].Properties["failureCode"]
	listed := map[string]bool{}
	for _, v := range failureCode.Enum {
		if v == nil {
			listed["null"] = true
			continue
		}
		listed["code:"+fmt.Sprint(v)] = true
	}
	for _, code := range codes {
		if !listed["code:"+code] {
			t.Errorf("openapi.yaml's AdminPayment.failureCode does not list %q", code)
		}
	}
	if !listed["null"] || !failureCode.Nullable {
		t.Errorf("openapi.yaml's AdminPayment.failureCode is nullable: %v, lists null: %v; want both", failureCode.Nullable, listed["null"])
	}
	if len(listed) != len(codes)+1 {
		t.Errorf("openapi.yaml's AdminPayment.failureCode lists %d values, want the %d codes and null", len(listed), len(codes))
	}
}

// --- permission matrix through the real auth middleware and guard ---

var matrixKey, _ = rsa.GenerateKey(rand.Reader, 2048)

func matrixToken(t *testing.T, email string, groups ...string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://issuer.example", "aud": "rewards", "exp": time.Now().Add(time.Hour).Unix(),
		"email": email, "userid": "u-" + email,
	}
	if len(groups) > 0 {
		claims["groups"] = groups
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(matrixKey)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// matrixAuth is the real auth middleware, checking against matrixKey.
func matrixAuth() gin.HandlerFunc {
	return middleware.Auth(middleware.AuthConfig{Issuer: "https://issuer.example", Audiences: []string{"rewards"},
		ClockSkew: 30 * time.Second, ValidatorEnabled: true},
		func(*jwt.Token) (any, error) { return &matrixKey.PublicKey, nil })
}

func TestRoutePermissionMatrix(t *testing.T) {
	auth := matrixAuth()
	guard := quietGuard()

	// Every handler is replaced with a stub: this test is about the guard. The probe rows keep the matrix
	// meaningful for the permissions no route uses yet.
	table := append(routeTable(&app{}, testReadsPerMinute),
		routeDef{http.MethodGet, "/probe", handler.PermAuthenticated, nil, nil},
		routeDef{http.MethodGet, "/probe-people-ops", handler.PermPeopleOps, nil, nil},
		routeDef{http.MethodGet, "/probe-manage-catalog", handler.PermManageCatalog, nil, nil},
		routeDef{http.MethodGet, "/probe-read-catalog-audit", handler.PermReadCatalogAudit, nil, nil})
	for i := range table {
		table[i].Handler = func(c *gin.Context) { c.Status(http.StatusTeapot) }
	}
	r := gin.New()
	r.Use(auth)
	mount(r, guard, middleware.NewLimiter(), table)

	tokens := map[string]string{
		"none":      "",
		"outsider":  matrixToken(t, "x@partner.com", "po", "cat"),
		"employee":  matrixToken(t, "you@wso2.com"),
		"peopleOps": matrixToken(t, "po@wso2.com", "po"),
		"catalog":   matrixToken(t, "cat@wso2.com", "cat"),
	}
	// What each WSO2 token holds. The expected status of every row follows from its Perm: 418 (the stub) when
	// the token holds it, else 403 with no errorCode. A route added to the table later is covered the same way.
	holds := map[string][]handler.Permission{
		"employee":  {handler.PermAuthenticated},
		"peopleOps": {handler.PermAuthenticated, handler.PermPeopleOps, handler.PermReadCatalogAudit},
		"catalog":   {handler.PermAuthenticated, handler.PermManageCatalog, handler.PermReadCatalogAudit},
	}
	for _, rt := range table {
		path := regexp.MustCompile(`:[A-Za-z]+`).ReplaceAllString(rt.Path, "0192f3a4-5b6c-7d8e-9f01-23456789abcd")
		for who, tok := range tokens {
			req := httptest.NewRequest(rt.Method, path, strings.NewReader("{}"))
			if tok != "" {
				req.Header.Set("x-jwt-assertion", tok)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			want := http.StatusForbidden
			switch {
			case who == "none":
				want = http.StatusUnauthorized
			case slices.Contains(holds[who], rt.Perm):
				want = http.StatusTeapot
			}
			if rec.Code != want {
				t.Errorf("%s %s (%v) as %s: %d, want %d", rt.Method, rt.Path, rt.Perm, who, rec.Code, want)
			}
			switch {
			case who == "outsider" && !strings.Contains(rec.Body.String(), `"errorCode":"not_wso2"`):
				t.Errorf("%s %s as outsider: body %s, want not_wso2", rt.Method, rt.Path, rec.Body)
			case who != "outsider" && want == http.StatusForbidden && strings.Contains(rec.Body.String(), "errorCode"):
				t.Errorf("%s %s as %s: body %s, want no errorCode", rt.Method, rt.Path, who, rec.Body)
			}
		}
	}
}

// Every /approvals/ and /admin/ answer carries Cache-Control: no-store: the guard's refusals (401, 403 for a
// foreign domain or a missing permission), the limiter's 429 and the handler's own answer, which sets no header
// of its own. A route outside the two prefixes is left alone, so /catalog keeps its own header.
func TestPrivateRoutesAreNotCached(t *testing.T) {
	var logs bytes.Buffer // the guard logs every refusal this test provokes
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	guard := quietGuard()
	probe := &rateLimit{"probe", 2}
	table := append(routeTable(&app{}, testReadsPerMinute), routeDef{http.MethodGet, "/admin/probe-limited", handler.PermAuthenticated, probe, nil})
	for i := range table {
		table[i].Handler = func(c *gin.Context) { c.Status(http.StatusNoContent) }
	}
	withAuth, noAuth := gin.New(), gin.New()
	withAuth.Use(matrixAuth())
	mount(withAuth, guard, middleware.NewLimiter(), table)
	mount(noAuth, guard, middleware.NewLimiter(), table) // no user in the context: the guard's 401

	serve := func(r *gin.Engine, rt routeDef, token string) *httptest.ResponseRecorder {
		path := regexp.MustCompile(`:[A-Za-z]+`).ReplaceAllString(rt.Path, "RW-0012")
		req := httptest.NewRequest(rt.Method, path, nil)
		if token != "" {
			req.Header.Set("x-jwt-assertion", token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	holder := matrixToken(t, "all@wso2.com", "po", "cat")    // holds every permission
	employee := matrixToken(t, "you@wso2.com")               // holds none but PermAuthenticated
	outsider := matrixToken(t, "x@partner.com", "po", "cat") // refused by the domain, whatever it holds
	private := 0
	for i, rt := range table {
		if !strings.HasPrefix(rt.Path, "/approvals/") && !strings.HasPrefix(rt.Path, "/admin/") {
			if rec := serve(withAuth, rt, holder); rec.Header().Get("Cache-Control") != "" {
				t.Errorf("%s %s sets Cache-Control %q; only /approvals/ and /admin/ routes are no-store", rt.Method, rt.Path, rec.Header().Get("Cache-Control"))
			}
			continue
		}
		private++
		check := func(who string, rec *httptest.ResponseRecorder, status int) {
			t.Helper()
			if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s as %s: %d with Cache-Control %q, want %d with no-store", rt.Method, rt.Path, who, rec.Code,
					rec.Header().Get("Cache-Control"), status)
			}
		}
		check("the handler's answer", serve(withAuth, rt, holder), http.StatusNoContent)
		check("a foreign domain", serve(withAuth, rt, outsider), http.StatusForbidden)
		check("no user", serve(noAuth, rt, ""), http.StatusUnauthorized)
		if rt.Perm != handler.PermAuthenticated {
			check("a token without the permission", serve(withAuth, rt, employee), http.StatusForbidden)
		}
		if rt.Limit != nil { // a user of its own, so the bucket is fresh: the burst is the limit, the next is refused
			user := matrixToken(t, "limited"+strconv.Itoa(i)+"@wso2.com", "po", "cat")
			for n := 0; n < rt.Limit.perMinute; n++ {
				check("within the limit", serve(withAuth, rt, user), http.StatusNoContent)
			}
			check("over the limit", serve(withAuth, rt, user), http.StatusTooManyRequests)
		}
	}
	if private < 6 {
		t.Errorf("only %d private routes were checked; the probe and the five approver routes are the least", private)
	}
}
