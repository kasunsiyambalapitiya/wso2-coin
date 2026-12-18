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
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// testAccess is a fully configured guard: two People Operations groups, one catalog group and two Houses,
// House 3 with two groups.
func testAccess() AccessConfig {
	return AccessConfig{
		AllowedDomains:       []string{"wso2.com"},
		PeopleOpsGroups:      []string{"po-a", "po-b"},
		CatalogManagerGroups: []string{"cat"},
		HouseGroups: map[int][]string{
			3: {"house-phoenix-organizers", "phoenix-captains"},
			4: {"house-griffin-organizers"},
		},
	}
}

func inGroups(groups ...string) *reqctx.User {
	return &reqctx.User{Email: "you@wso2.com", UserID: "u-1", Groups: groups}
}

func guardedRouter(g *AccessGuard, perm Permission, user *reqctx.User) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if user != nil {
			c.Request = c.Request.WithContext(reqctx.WithUser(c.Request.Context(), user))
		}
	})
	r.GET("/x", g.Require(perm), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	return r
}

func call(r *gin.Engine) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	return rec
}

func TestAccessGuard(t *testing.T) {
	captureLogs(t) // the guard logs every refusal the cases provoke
	g := NewAccessGuard(testAccess())
	outsider := &reqctx.User{Email: "x@partner.com", UserID: "u-2", Groups: []string{"anything"}}

	cases := []struct {
		name string
		perm Permission
		user *reqctx.User
		want int
	}{
		{"no user", PermAuthenticated, nil, 401},
		{"employee", PermAuthenticated, employee, 204},
		{"outside domain", PermAuthenticated, outsider, 403},
		{"unknown permission", Permission(0), employee, 403},
		{"unknown permission, higher", Permission(99), employee, 403},
		{"people ops, employee", PermPeopleOps, employee, 403},
		{"people ops, its group", PermPeopleOps, inGroups("po-b"), 204},
		{"people ops, catalog group", PermPeopleOps, inGroups("cat"), 403},
		{"people ops, house group", PermPeopleOps, inGroups("house-phoenix-organizers"), 403},
		{"people ops, outside domain", PermPeopleOps, &reqctx.User{Email: "x@partner.com", UserID: "u-2", Groups: []string{"po-a"}}, 403},
		{"catalog, employee", PermManageCatalog, employee, 403},
		{"catalog, its group", PermManageCatalog, inGroups("cat"), 204},
		{"catalog, people ops group", PermManageCatalog, inGroups("po-a"), 403},
		{"catalog, house group", PermManageCatalog, inGroups("house-griffin-organizers"), 403},
		{"catalog audit, employee", PermReadCatalogAudit, employee, 403},
		{"catalog audit, catalog group", PermReadCatalogAudit, inGroups("cat"), 204},
		{"catalog audit, people ops group", PermReadCatalogAudit, inGroups("po-a"), 204},
		{"catalog audit, the other people ops group", PermReadCatalogAudit, inGroups("po-b"), 204},
		{"catalog audit, both groups", PermReadCatalogAudit, inGroups("po-b", "cat"), 204},
		{"catalog audit, house group", PermReadCatalogAudit, inGroups("house-phoenix-organizers"), 403},
		{"catalog audit, a prefix of a group", PermReadCatalogAudit, inGroups("po", "ca"), 403},
		{"catalog audit, outside domain", PermReadCatalogAudit, &reqctx.User{Email: "x@partner.com", UserID: "u-2", Groups: []string{"po-a", "cat"}}, 403},
	}
	for _, tc := range cases {
		rec := call(guardedRouter(g, tc.perm, tc.user))
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}

	rec := call(guardedRouter(g, PermAuthenticated, outsider))
	if !strings.Contains(rec.Body.String(), `"errorCode":"not_wso2"`) {
		t.Fatalf("outside-domain body = %s", rec.Body)
	}
}

// The domain is the text after the last @, compared whole and without case.
func TestEmailDomainMatch(t *testing.T) {
	captureLogs(t) // the unset role groups warn at startup, and every refusal is logged
	g := NewAccessGuard(AccessConfig{AllowedDomains: []string{"WSO2.com"}})
	cases := map[string]int{
		"you@wso2.com":            204,
		"You@WSO2.COM":            204,
		"you@evilwso2.com":        403,
		"you@wso2.com.evil.com":   403,
		"you@sub.wso2.com":        403,
		"wso2.com":                403,
		"":                        403,
		"you@wso2.com@partner.io": 403,
	}
	for email, want := range cases {
		rec := call(guardedRouter(g, PermAuthenticated, &reqctx.User{Email: email, UserID: "u"}))
		if rec.Code != want {
			t.Errorf("%q: status = %d, want %d", email, rec.Code, want)
		}
	}
}

func TestNoAllowedDomainsRefusesEveryone(t *testing.T) {
	captureLogs(t)
	g := NewAccessGuard(AccessConfig{})
	rec := call(guardedRouter(g, PermAuthenticated, &reqctx.User{Email: "you@wso2.com", UserID: "u"}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestGuardRoles(t *testing.T) {
	g := NewAccessGuard(testAccess())
	cases := []struct {
		name   string
		user   *reqctx.User
		roles  []string
		houses []int
	}{
		{"people ops", inGroups("po-a"), []string{RolePeopleOps}, []int{}},
		{"catalog and a House", inGroups("cat", "house-phoenix-organizers"), []string{RoleCatalogManager, RoleHouseOrganizer}, []int{3}},
		{"all three, fixed order", inGroups("house-griffin-organizers", "cat", "po-b"),
			[]string{RolePeopleOps, RoleCatalogManager, RoleHouseOrganizer}, []int{4}},
		{"two Houses, ascending", inGroups("house-griffin-organizers", "phoenix-captains"), []string{RoleHouseOrganizer}, []int{3, 4}},
		{"the group match is exact", inGroups("PO-A"), []string{}, []int{}},
		{"no match for a prefix or a padded name", inGroups("po", "cat ", "house-phoenix"), []string{}, []int{}},
		{"an empty group matches nothing", inGroups(""), []string{}, []int{}},
		{"no groups", inGroups(), []string{}, []int{}},
		{"nil groups", employee, []string{}, []int{}},
		{"no user", nil, []string{}, []int{}},
	}
	for _, tc := range cases {
		if got := g.Roles(tc.user); !reflect.DeepEqual(got, tc.roles) {
			t.Errorf("%s: roles = %#v, want %#v", tc.name, got, tc.roles)
		}
		if got := g.OrganizedHouses(tc.user); !reflect.DeepEqual(got, tc.houses) {
			t.Errorf("%s: organized houses = %#v, want %#v", tc.name, got, tc.houses)
		}
	}
	if got := g.GroupedHouses(); !reflect.DeepEqual(got, []int{3, 4}) {
		t.Errorf("grouped houses = %#v, want [3 4]", got)
	}
}

// Nothing configured: nobody holds a role, no House has a group, and the lists are empty rather than nil.
func TestGuardWithNoGroups(t *testing.T) {
	captureLogs(t)
	g := NewAccessGuard(AccessConfig{AllowedDomains: []string{"wso2.com"}})
	u := inGroups("po-a", "cat", "house-phoenix-organizers", "")
	if roles := g.Roles(u); !reflect.DeepEqual(roles, []string{}) {
		t.Errorf("roles = %#v", roles)
	}
	if houses := g.OrganizedHouses(u); !reflect.DeepEqual(houses, []int{}) {
		t.Errorf("organized houses = %#v", houses)
	}
	if houses := g.GroupedHouses(); !reflect.DeepEqual(houses, []int{}) {
		t.Errorf("grouped houses = %#v", houses)
	}
	for _, p := range []Permission{PermPeopleOps, PermManageCatalog, PermReadCatalogAudit} {
		if g.Has(u, p) {
			t.Errorf("%v granted with no group configured", p)
		}
	}
}

// A blank group in the config grants nothing (an empty token group never matches), and a House left with no
// group is not a grouped House.
func TestGuardIgnoresBlankGroups(t *testing.T) {
	captureLogs(t)
	g := NewAccessGuard(AccessConfig{
		AllowedDomains:       []string{"wso2.com"},
		PeopleOpsGroups:      []string{""},
		CatalogManagerGroups: []string{"", "cat"},
		HouseGroups:          map[int][]string{3: {""}, 4: {"", "griffin"}, 5: nil},
	})
	if g.Has(inGroups(""), PermPeopleOps) || g.Has(inGroups(""), PermReadCatalogAudit) {
		t.Error("an empty token group matched an empty configured group")
	}
	if got := g.GroupedHouses(); !reflect.DeepEqual(got, []int{4}) {
		t.Errorf("grouped houses = %#v, want [4]", got)
	}
	if got := g.OrganizedHouses(inGroups("")); !reflect.DeepEqual(got, []int{}) {
		t.Errorf("organized houses = %#v", got)
	}
	if got := g.Roles(inGroups("cat", "griffin")); !reflect.DeepEqual(got, []string{RoleCatalogManager, RoleHouseOrganizer}) {
		t.Errorf("roles = %#v", got)
	}
}

// The guard keeps its own copy of the House groups: a later change to the caller's map does not reach it.
func TestGuardCopiesHouseGroups(t *testing.T) {
	cfg := testAccess()
	g := NewAccessGuard(cfg)
	cfg.HouseGroups[3][0] = "changed"
	cfg.HouseGroups[9] = []string{"new"}
	if got := g.OrganizedHouses(inGroups("house-phoenix-organizers")); !reflect.DeepEqual(got, []int{3}) {
		t.Errorf("organized houses = %#v, want [3]", got)
	}
	if got := g.GroupedHouses(); !reflect.DeepEqual(got, []int{3, 4}) {
		t.Errorf("grouped houses = %#v, want [3 4]", got)
	}
}

func warnLines(logs string) []string {
	var out []string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "level=WARN") {
			out = append(out, l)
		}
	}
	return out
}

// An unset group variable means nobody holds that role, so startup says so, once, naming each.
func TestGuardWarnsUnsetGroups(t *testing.T) {
	logs := captureLogs(t)
	NewAccessGuard(AccessConfig{AllowedDomains: []string{"wso2.com"}})
	warns := warnLines(logs.String())
	if len(warns) != 1 {
		t.Fatalf("%d warnings, want 1: %s", len(warns), logs)
	}
	for _, v := range []string{"AUTH_PEOPLE_OPS_GROUPS", "AUTH_CATALOG_MANAGER_GROUPS", "REWARDS_HOUSE_APPROVER_GROUPS"} {
		if !strings.Contains(warns[0], v) {
			t.Errorf("the warning does not name %s: %s", v, warns[0])
		}
	}

	logs.Reset()
	NewAccessGuard(testAccess())
	if out := logs.String(); out != "" {
		t.Errorf("a fully configured guard logged: %s", out)
	}

	logs.Reset()
	cfg := testAccess()
	cfg.CatalogManagerGroups = nil
	NewAccessGuard(cfg)
	warns = warnLines(logs.String())
	if len(warns) != 1 || !strings.Contains(warns[0], "AUTH_CATALOG_MANAGER_GROUPS") ||
		strings.Contains(warns[0], "AUTH_PEOPLE_OPS_GROUPS") || strings.Contains(warns[0], "REWARDS_HOUSE_APPROVER_GROUPS") {
		t.Errorf("want one warning naming only AUTH_CATALOG_MANAGER_GROUPS: %s", logs)
	}
}

func TestPermissionNames(t *testing.T) {
	for p, want := range map[Permission]string{
		PermAuthenticated: "authenticated", PermPeopleOps: "people_ops", PermManageCatalog: "manage_catalog",
		PermReadCatalogAudit: "read_catalog_audit", Permission(0): "unknown",
	} {
		if p.String() != want {
			t.Errorf("Permission(%d) = %q, want %q", int(p), p.String(), want)
		}
	}
	if RolePeopleOps != "people_ops" || RoleCatalogManager != "catalog_manager" || RoleHouseOrganizer != "house_organizer" {
		t.Error("a role name changed; the front end reads these")
	}
}
