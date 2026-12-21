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
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/middleware"
)

// rateLimit is a per-user token bucket shared by every route that names it.
type rateLimit struct {
	name      string
	perMinute int
}

// routeDef is one row of the route table. Perm is required; there is no default.
type routeDef struct {
	Method  string
	Path    string
	Perm    handler.Permission
	Limit   *rateLimit
	Handler gin.HandlerFunc
}

// app holds every handler. routeTable only takes method values, so a zero
// app is enough for the route tests.
type app struct {
	health    *handler.HealthHandler
	catalog   *handler.CatalogHandler
	users     *handler.UsersHandler
	wallets   *handler.WalletsHandler
	evidence  *handler.EvidenceHandler
	employees *handler.EmployeesHandler
	claims    *handler.ClaimsHandler
	approvals *handler.ApprovalsHandler
	admin     *handler.AdminCatalogHandler
	payments  *handler.PaymentsHandler
}

// Rate limits, one bucket per name and user (backend-spec §3). An upload costs storage and bandwidth, so uploads
// and their deletes share a small bucket; the organizer search is called as the user types; sending a claim
// calls HR and transaction-service; the decisions on claims and the admin writes share one bucket, as the Swag
// Store's admin writes do. Every other read shares the reads bucket, whose size is a setting (routeTable). Each
// bucket is kept in this replica's memory, so a user gets the limit once per replica.
var (
	limitClaims   = &rateLimit{"claims", 10}
	limitEvidence = &rateLimit{"evidence", 20}
	limitSearch   = &rateLimit{"search", 60}
	limitAdmin    = &rateLimit{"admin", 60}
)

// routeTable is the whole API except /health and /health/dependencies, which
// skip auth. /health/dependencies is not in openapi.yaml, so the gateway does not
// publish it (containerOnly in routes_test.go). Gin params use the same name as their neighbours in a segment.
// Each feature adds its rows here, with its permission and rate limit.
//
// readsPerMinute is REWARDS_READS_PER_MINUTE, the size of the reads bucket that every GET shares but the organizer
// search, which keeps its own (security review: GET /wallets calls transaction-service on every request, and the reads
// had no limit). It must be at least 1, as the config makes it: the limiter divides a minute by it.
func routeTable(a *app, readsPerMinute int) []routeDef {
	limitReads := &rateLimit{"reads", readsPerMinute}
	const (
		get           = http.MethodGet
		post          = http.MethodPost
		put           = http.MethodPut
		del           = http.MethodDelete
		permAuthn     = handler.PermAuthenticated
		permPeopleOps = handler.PermPeopleOps
		permCatalog   = handler.PermManageCatalog
		permAudit     = handler.PermReadCatalogAudit
		category      = catalog.KindCategory
		subcategory   = catalog.KindSubcategory
		activity      = catalog.KindActivity
	)
	return []routeDef{
		{get, "/users/me", permAuthn, limitReads, a.users.Me},
		{get, "/users/me/limits", permAuthn, limitReads, a.claims.Limits},
		{get, "/catalog", permAuthn, limitReads, a.catalog.Get},
		{get, "/wallets", permAuthn, limitReads, a.wallets.List},
		{get, "/employees", permAuthn, limitSearch, a.employees.Search},
		{post, "/evidence", permAuthn, limitEvidence, a.evidence.Upload},
		{del, "/evidence/:id", permAuthn, limitEvidence, a.evidence.Delete},
		{post, "/claims", permAuthn, limitClaims, a.claims.Create},
		{get, "/claims", permAuthn, limitReads, a.claims.List},
		{get, "/claims/:claimNo", permAuthn, limitReads, a.claims.Get},
		{post, "/claims/:claimNo/withdrawal", permAuthn, limitClaims, a.claims.Withdraw},
		{get, "/approvals/queue", permAuthn, limitReads, a.approvals.Queue},
		{get, "/approvals/waiting", permPeopleOps, limitReads, a.approvals.Waiting},
		{get, "/approvals/decided", permAuthn, limitReads, a.approvals.Decided},
		{get, "/approvals/claims/:claimNo", permAuthn, limitReads, a.approvals.Get},
		{post, "/approvals/claims/:claimNo/rejection", permAuthn, limitAdmin, a.approvals.Reject},
		{post, "/approvals/claims/:claimNo/approval", permAuthn, limitAdmin, a.approvals.Approve},

		// Catalog management: the tree and its history are reads (the reads bucket); every write shares the admin bucket.
		// People Operations may read the history too, and nothing else here (security review TM-14).
		{get, "/admin/catalog", permCatalog, limitReads, a.admin.Tree},
		{get, "/admin/catalog/audit", permAudit, limitReads, a.admin.Audit},
		{post, "/admin/categories", permCatalog, limitAdmin, a.admin.CreateCategory},
		{put, "/admin/categories/:id", permCatalog, limitAdmin, a.admin.UpdateCategory},
		{post, "/admin/categories/:id/move", permCatalog, limitAdmin, a.admin.Move(category)},
		{post, "/admin/categories/:id/retirement", permCatalog, limitAdmin, a.admin.Retire(category)},
		{post, "/admin/categories/:id/restoration", permCatalog, limitAdmin, a.admin.Restore(category)},
		{del, "/admin/categories/:id", permCatalog, limitAdmin, a.admin.Delete(category)},
		{post, "/admin/subcategories", permCatalog, limitAdmin, a.admin.CreateSubcategory},
		{put, "/admin/subcategories/:id", permCatalog, limitAdmin, a.admin.UpdateSubcategory},
		{post, "/admin/subcategories/:id/move", permCatalog, limitAdmin, a.admin.Move(subcategory)},
		{post, "/admin/subcategories/:id/retirement", permCatalog, limitAdmin, a.admin.Retire(subcategory)},
		{post, "/admin/subcategories/:id/restoration", permCatalog, limitAdmin, a.admin.Restore(subcategory)},
		{del, "/admin/subcategories/:id", permCatalog, limitAdmin, a.admin.Delete(subcategory)},
		{post, "/admin/activities", permCatalog, limitAdmin, a.admin.CreateActivity},
		{put, "/admin/activities/:id", permCatalog, limitAdmin, a.admin.UpdateActivity},
		{post, "/admin/activities/:id/move", permCatalog, limitAdmin, a.admin.Move(activity)},
		{post, "/admin/activities/:id/retirement", permCatalog, limitAdmin, a.admin.Retire(activity)},
		{post, "/admin/activities/:id/restoration", permCatalog, limitAdmin, a.admin.Restore(activity)},
		{del, "/admin/activities/:id", permCatalog, limitAdmin, a.admin.Delete(activity)},

		// Payments, for People Operations: the list, a retry by hand (an admin write, so the shared bucket) and the
		// treasury's balance (reads).
		{get, "/admin/payments", permPeopleOps, limitReads, a.payments.List},
		{post, "/admin/payments/:claimNo/retry", permPeopleOps, limitAdmin, a.payments.Retry},
		{get, "/admin/treasury", permPeopleOps, limitReads, a.payments.Treasury},
	}
}

type routerDeps struct {
	auth        gin.HandlerFunc
	guard       *handler.AccessGuard
	limiter     *middleware.Limiter
	corsOrigins []string
	app         *app
	// readsPerMinute is REWARDS_READS_PER_MINUTE, the reads bucket's size (routeTable), at least 1.
	readsPerMinute int
	// localOnly refuses a request whose Host is not this machine (middleware.LocalHostOnly): set when tokens are
	// decoded without a signature check.
	localOnly bool
}

// newRouter builds the Gin engine with the middleware chain, outermost first.
func newRouter(d routerDeps) *gin.Engine {
	r := gin.New()
	r.HandleMethodNotAllowed = true
	r.ContextWithFallback = true
	_ = r.SetTrustedProxies(nil)
	// Logger and Recovery wrap CORS and auth, so a refused request is still
	// logged and a panic there still answers the fixed 500.
	r.Use(
		middleware.SecurityHeaders(),
		middleware.CorrelationID(),
		middleware.Logger(),
		middleware.Recovery(),
	)
	if d.localOnly {
		r.Use(middleware.LocalHostOnly())
	}
	r.Use(
		middleware.CORS(d.corsOrigins),
		d.auth,
	)
	r.NoRoute(handler.NoRoute)
	r.NoMethod(handler.NoMethod)
	r.GET("/health", d.app.health.Live)
	r.GET("/health/dependencies", d.app.health.Dependencies)
	mount(r, d.guard, d.limiter, routeTable(d.app, d.readsPerMinute))
	return r
}

// isPrivatePath is a route that answers other people's claims or the portal's admin work: every answer of its
// chain, the guard's and the limiter's refusals included, is Cache-Control: no-store. The auth middleware's 401
// and Gin's 404 and 405 are answered before the chain and carry none.
func isPrivatePath(path string) bool {
	return strings.HasPrefix(path, "/approvals/") || strings.HasPrefix(path, "/admin/")
}

// mount registers each route behind its permission guard and rate limit. A private route gets handler.NoStore
// first, before the guard and the limiter, so the guard's 401 and 403 and the limiter's 429 carry the header as
// the handler's answer does; its handler sets none of its own.
func mount(r gin.IRoutes, guard *handler.AccessGuard, limiter *middleware.Limiter, table []routeDef) {
	for _, rt := range table {
		var chain []gin.HandlerFunc
		if isPrivatePath(rt.Path) {
			chain = append(chain, handler.NoStore())
		}
		chain = append(chain, guard.Require(rt.Perm))
		if rt.Limit != nil {
			chain = append(chain, limiter.Limit(rt.Limit.name, rt.Limit.perMinute))
		}
		chain = append(chain, rt.Handler)
		r.Handle(rt.Method, rt.Path, chain...)
	}
}
