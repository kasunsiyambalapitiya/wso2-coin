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
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

func testAccess() AccessConfig {
	return AccessConfig{AllowedDomains: []string{"wso2.com"}}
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
	g := NewAccessGuard(AccessConfig{})
	rec := call(guardedRouter(g, PermAuthenticated, &reqctx.User{Email: "you@wso2.com", UserID: "u"}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}
