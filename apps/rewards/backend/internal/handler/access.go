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

// Package handler holds the HTTP handlers, one file per resource, plus the
// access guard and the shared request and response helpers. Handlers depend on
// small local interfaces, never on concrete clients.
package handler

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// Permission is what a route requires. Every route names one; there is no default.
type Permission int

const (
	// PermAuthenticated is any valid token from an allowed email domain.
	PermAuthenticated Permission = iota + 1
	// PermPeopleOps is People Operations: a token group of AUTH_PEOPLE_OPS_GROUPS.
	PermPeopleOps
	// PermManageCatalog is Catalog Manager: a token group of AUTH_CATALOG_MANAGER_GROUPS.
	PermManageCatalog
	// PermReadCatalogAudit is Catalog Manager or People Operations: a token group of AUTH_CATALOG_MANAGER_GROUPS or
	// of AUTH_PEOPLE_OPS_GROUPS. Only the catalog audit's read (GET /admin/catalog/audit) names it, so People
	// Operations can see who changed the catalog without reaching the tree or any write (security review TM-14).
	PermReadCatalogAudit
)

func (p Permission) String() string {
	switch p {
	case PermAuthenticated:
		return "authenticated"
	case PermPeopleOps:
		return "people_ops"
	case PermManageCatalog:
		return "manage_catalog"
	case PermReadCatalogAudit:
		return "read_catalog_audit"
	}
	return "unknown"
}

// Portal role names, as GET /users/me reports them.
const (
	RolePeopleOps      = "people_ops"
	RoleCatalogManager = "catalog_manager"
	RoleHouseOrganizer = "house_organizer"
)

// AccessConfig maps token groups to roles. An empty group list means nobody holds that role, and a House with
// no group has no House organizer.
type AccessConfig struct {
	AllowedDomains       []string         // AUTH_ALLOWED_EMAIL_DOMAINS
	PeopleOpsGroups      []string         // AUTH_PEOPLE_OPS_GROUPS
	CatalogManagerGroups []string         // AUTH_CATALOG_MANAGER_GROUPS
	HouseGroups          map[int][]string // REWARDS_HOUSE_APPROVER_GROUPS: House id to the groups of its organizers
}

// AccessGuard decides what a user may do. It is the single source for both route checks and the roles
// GET /users/me reports. Group membership comes only from the token, matched exactly; nothing is cached.
type AccessGuard struct {
	domains         []string
	peopleOpsGroups []string
	catalogGroups   []string
	houseGroups     map[int][]string // every entry has at least one group
	houses          []int            // the keys of houseGroups, ascending
}

// NewAccessGuard builds the guard and warns, once, about each unset role variable. Domains are compared in
// lower case.
func NewAccessGuard(cfg AccessConfig) *AccessGuard {
	g := &AccessGuard{
		peopleOpsGroups: nonEmpty(cfg.PeopleOpsGroups),
		catalogGroups:   nonEmpty(cfg.CatalogManagerGroups),
		houseGroups:     map[int][]string{},
		houses:          []int{},
	}
	for id, groups := range cfg.HouseGroups {
		if groups = nonEmpty(groups); len(groups) > 0 {
			g.houseGroups[id] = groups
			g.houses = append(g.houses, id)
		}
	}
	slices.Sort(g.houses)

	var unset []string
	if len(g.peopleOpsGroups) == 0 {
		unset = append(unset, "AUTH_PEOPLE_OPS_GROUPS")
	}
	if len(g.catalogGroups) == 0 {
		unset = append(unset, "AUTH_CATALOG_MANAGER_GROUPS")
	}
	if len(g.houses) == 0 {
		unset = append(unset, "REWARDS_HOUSE_APPROVER_GROUPS")
	}
	if len(unset) > 0 {
		slog.Warn("access: role group variables unset; nobody holds these roles", "vars", strings.Join(unset, ","))
	}

	g.domains = make([]string, 0, len(cfg.AllowedDomains))
	for _, d := range cfg.AllowedDomains {
		g.domains = append(g.domains, strings.ToLower(d))
	}
	return g
}

// nonEmpty is a copy of in without its empty strings.
func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func hasGroup(user, granted []string) bool {
	for _, g := range user {
		if g != "" && slices.Contains(granted, g) {
			return true
		}
	}
	return false
}

// Roles returns the user's roles in a fixed order: people_ops, catalog_manager, house_organizer. It is never nil.
func (g *AccessGuard) Roles(u *reqctx.User) []string {
	roles := []string{}
	if u == nil {
		return roles
	}
	if hasGroup(u.Groups, g.peopleOpsGroups) {
		roles = append(roles, RolePeopleOps)
	}
	if hasGroup(u.Groups, g.catalogGroups) {
		roles = append(roles, RoleCatalogManager)
	}
	if len(g.OrganizedHouses(u)) > 0 {
		roles = append(roles, RoleHouseOrganizer)
	}
	return roles
}

// OrganizedHouses is the ids of the Houses whose group the user is in, ascending. It is never nil.
func (g *AccessGuard) OrganizedHouses(u *reqctx.User) []int {
	out := []int{}
	if u == nil {
		return out
	}
	for _, id := range g.houses {
		if hasGroup(u.Groups, g.houseGroups[id]) {
			out = append(out, id)
		}
	}
	return out
}

// GroupedHouses is the id of every House that has a group, ascending. A House with none is People Operations'
// to decide. It is never nil.
func (g *AccessGuard) GroupedHouses() []int { return slices.Clone(g.houses) }

// Viewer is the person asking as the approvals rules take them: the token's email (the auth middleware has
// already trimmed and lower-cased it, so it is not normalised again), whether they hold People Operations, the
// Houses whose group they are in and every House that has a group. Built from the token on every request; no
// user is nobody, with no address and no roles.
func (g *AccessGuard) Viewer(u *reqctx.User) approvals.Viewer {
	v := approvals.Viewer{
		PeopleOps:     g.Has(u, PermPeopleOps),
		Houses:        g.OrganizedHouses(u),
		GroupedHouses: g.GroupedHouses(),
	}
	if u != nil {
		v.Email = u.Email
	}
	return v
}

// Has reports whether u holds perm. It does not check the email domain. A permission it does not know is
// refused.
func (g *AccessGuard) Has(u *reqctx.User, perm Permission) bool {
	if u == nil {
		return false
	}
	switch perm {
	case PermAuthenticated:
		return true
	case PermPeopleOps:
		return hasGroup(u.Groups, g.peopleOpsGroups)
	case PermManageCatalog:
		return hasGroup(u.Groups, g.catalogGroups)
	case PermReadCatalogAudit:
		return hasGroup(u.Groups, g.catalogGroups) || hasGroup(u.Groups, g.peopleOpsGroups)
	}
	return false
}

func (g *AccessGuard) allowedDomain(email string) bool {
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return false
	}
	return slices.Contains(g.domains, strings.ToLower(email[at+1:]))
}

// Require returns the route's guard: 401 with no user, 403 not_wso2 outside the
// allowed domains, 403 when no token group grants perm.
func (g *AccessGuard) Require(perm Permission) gin.HandlerFunc {
	return func(c *gin.Context) {
		u := reqctx.UserFrom(c.Request.Context())
		if u == nil {
			abortError(c, http.StatusUnauthorized, ErrMsgUnauthorized, "")
			return
		}
		if !g.allowedDomain(u.Email) {
			slog.WarnContext(c.Request.Context(), "access denied: email domain not allowed",
				"method", c.Request.Method, "path", c.Request.URL.Path)
			abortError(c, http.StatusForbidden, ErrMsgNotWSO2, CodeNotWSO2)
			return
		}
		if !g.Has(u, perm) {
			slog.WarnContext(c.Request.Context(), "access denied: token carries no group granting this permission",
				"permission", perm.String(), "method", c.Request.Method, "path", c.Request.URL.Path)
			abortError(c, http.StatusForbidden, ErrMsgForbidden, "")
			return
		}
		c.Next()
	}
}
