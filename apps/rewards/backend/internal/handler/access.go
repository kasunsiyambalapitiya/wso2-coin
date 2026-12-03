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

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

// Permission is what a route requires. Every route names one; there is no default.
type Permission int

const (
	// PermAuthenticated is any valid token from an allowed email domain. It is
	// the only permission in milestone 1.
	PermAuthenticated Permission = iota + 1
)

func (p Permission) String() string {
	if p == PermAuthenticated {
		return "authenticated"
	}
	return "unknown"
}

// AccessConfig is what the guard needs from the environment.
type AccessConfig struct {
	AllowedDomains []string // AUTH_ALLOWED_EMAIL_DOMAINS
}

// AccessGuard decides what a user may do. It is the single source for route checks.
type AccessGuard struct {
	domains []string
}

// NewAccessGuard builds the guard. Domains are compared in lower case.
func NewAccessGuard(cfg AccessConfig) *AccessGuard {
	domains := make([]string, 0, len(cfg.AllowedDomains))
	for _, d := range cfg.AllowedDomains {
		domains = append(domains, strings.ToLower(d))
	}
	return &AccessGuard{domains: domains}
}

// Has reports whether u holds perm. It does not check the email domain. A
// permission it does not know is refused.
func (g *AccessGuard) Has(u *reqctx.User, perm Permission) bool {
	if u == nil {
		return false
	}
	return perm == PermAuthenticated
}

func (g *AccessGuard) allowedDomain(email string) bool {
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return false
	}
	return slices.Contains(g.domains, strings.ToLower(email[at+1:]))
}

// Require returns the route's guard: 401 with no user, 403 not_wso2 outside the
// allowed domains, 403 when the user does not hold perm.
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
			slog.WarnContext(c.Request.Context(), "access denied: the user does not hold this permission",
				"permission", perm.String(), "method", c.Request.Method, "path", c.Request.URL.Path)
			abortError(c, http.StatusForbidden, ErrMsgForbidden, "")
			return
		}
		c.Next()
	}
}
