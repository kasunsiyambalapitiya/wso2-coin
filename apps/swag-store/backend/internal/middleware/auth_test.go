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

package middleware

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

var (
	testKey, _  = rsa.GenerateKey(rand.Reader, 2048)
	otherKey, _ = rsa.GenerateKey(rand.Reader, 2048)
)

func testAuthConfig() AuthConfig {
	return AuthConfig{
		Issuer:           "https://issuer.example",
		Audiences:        []string{"swag-store"},
		ClockSkew:        30 * time.Second,
		ValidatorEnabled: true,
	}
}

func staticKeyfunc(*jwt.Token) (any, error) { return &testKey.PublicKey, nil }

func sign(t *testing.T, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func goodClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss":         "https://issuer.example",
		"aud":         []string{"swag-store"},
		"exp":         time.Now().Add(time.Hour).Unix(),
		"email":       "You@WSO2.com",
		"userid":      "u-1",
		"given_name":  "Your",
		"family_name": "Name",
		"groups":      []string{"swag-catalog"},
	}
}

func authRouter(cfg AuthConfig) (*gin.Engine, *reqctx.User, *string) {
	r := gin.New()
	r.Use(Auth(cfg, staticKeyfunc))
	var user reqctx.User
	var assertion string
	h := func(c *gin.Context) {
		if u := reqctx.UserFrom(c.Request.Context()); u != nil {
			user = *u
		}
		assertion = reqctx.UserAssertion(c.Request.Context())
		c.Status(http.StatusOK)
	}
	r.GET("/users/me", h)
	r.GET("/health", h)
	r.GET("/health/dependencies", h)
	return r, &user, &assertion
}

func TestAuthAcceptsValidToken(t *testing.T) {
	r, user, assertion := authRouter(testAuthConfig())
	token := sign(t, testKey, goodClaims())
	req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", token)
	rec := serve(r, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body)
	}
	if user.Email != "you@wso2.com" || user.UserID != "u-1" || user.FirstName != "Your" || user.LastName != "Name" {
		t.Fatalf("user = %+v", *user)
	}
	if len(user.Groups) != 1 || user.Groups[0] != "swag-catalog" {
		t.Fatalf("groups = %v", user.Groups)
	}
	if *assertion != token {
		t.Fatalf("user assertion not stored for the coins client")
	}
}

// Asgardeo's sub is the same user id as userid. A token without userid (the
// One WSO2 access token, for one) is identified by its sub.
func TestAuthUserIDFallsBackToSub(t *testing.T) {
	r, user, _ := authRouter(testAuthConfig())
	c := goodClaims()
	delete(c, "userid")
	c["sub"] = "0f6c2d4e-1b2a-4c3d-9e8f-7a6b5c4d3e2f"
	req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", sign(t, testKey, c))
	if rec := serve(r, req); rec.Code != http.StatusOK {
		t.Fatalf("sub only: status = %d", rec.Code)
	}
	if user.UserID != "0f6c2d4e-1b2a-4c3d-9e8f-7a6b5c4d3e2f" {
		t.Fatalf("user id = %q, want the sub", user.UserID)
	}

	both := goodClaims()
	both["sub"] = "some-other-subject"
	req = httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", sign(t, testKey, both))
	if rec := serve(r, req); rec.Code != http.StatusOK || user.UserID != "u-1" {
		t.Fatalf("userid and sub: status = %d, user id = %q, want userid to win", rec.Code, user.UserID)
	}

	blank := goodClaims()
	blank["userid"] = "  "
	blank["sub"] = "0f6c2d4e-1b2a-4c3d-9e8f-7a6b5c4d3e2f"
	req = httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", sign(t, testKey, blank))
	if rec := serve(r, req); rec.Code != http.StatusOK || user.UserID != "0f6c2d4e-1b2a-4c3d-9e8f-7a6b5c4d3e2f" {
		t.Fatalf("blank userid: status = %d, user id = %q", rec.Code, user.UserID)
	}
}

func TestAuthGroupsClaimAsString(t *testing.T) {
	r, user, _ := authRouter(testAuthConfig())
	c := goodClaims()
	c["groups"] = "swag-ops"
	req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", sign(t, testKey, c))
	if rec := serve(r, req); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(user.Groups) != 1 || user.Groups[0] != "swag-ops" {
		t.Fatalf("groups = %v", user.Groups)
	}
}

func TestAuthRejects(t *testing.T) {
	without := func(key string) jwt.MapClaims { c := goodClaims(); delete(c, key); return c }
	with := func(key string, v any) jwt.MapClaims { c := goodClaims(); c[key] = v; return c }

	cases := map[string]string{
		"missing token":    "",
		"bad signature":    sign(t, otherKey, goodClaims()),
		"wrong issuer":     sign(t, testKey, with("iss", "https://other.example")),
		"wrong audience":   sign(t, testKey, with("aud", []string{"other"})),
		"expired":          sign(t, testKey, with("exp", time.Now().Add(-time.Hour).Unix())),
		"no expiry":        sign(t, testKey, without("exp")),
		"missing email":    sign(t, testKey, without("email")),
		"email unverified": sign(t, testKey, with("email_verified", false)),
		"no userid or sub": sign(t, testKey, without("userid")),
		"bad groups type":  sign(t, testKey, with("groups", 7)),
		"garbage":          "not.a.token",
		"alg none":         noneToken(t),
	}
	r, _, _ := authRouter(testAuthConfig())
	var bodies []string
	for name, token := range cases {
		req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
		if token != "" {
			req.Header.Set("x-jwt-assertion", token)
		}
		rec := serve(r, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		bodies = append(bodies, rec.Body.String())
	}
	for _, b := range bodies[1:] {
		if b != bodies[0] {
			t.Fatalf("401 bodies differ, the reason leaks: %q vs %q", b, bodies[0])
		}
	}
}

// Accounts come only from the company directory, so only an explicit false is
// refused. A claim that is missing, null or the wrong type is accepted, and
// must not make the whole token fail to parse.
func TestAuthEmailVerified(t *testing.T) {
	cases := []struct {
		name    string
		claim   any
		present bool
		want    int
	}{
		{"bool false", false, true, http.StatusUnauthorized},
		{`string "false"`, "false", true, http.StatusUnauthorized},
		{`string "FALSE"`, "FALSE", true, http.StatusUnauthorized},
		{`string " False "`, " False ", true, http.StatusUnauthorized},
		{"bool true", true, true, http.StatusOK},
		{`string "true"`, "true", true, http.StatusOK},
		{"absent", nil, false, http.StatusOK},
		{"null", nil, true, http.StatusOK},
		{"number 1", 1, true, http.StatusOK},
		{"number 0", 0, true, http.StatusOK},
		{"object", map[string]any{}, true, http.StatusOK},
		{"array", []string{"false"}, true, http.StatusOK},
		{"other string", "maybe", true, http.StatusOK},
		{"empty string", "", true, http.StatusOK},
	}
	for _, validator := range []bool{true, false} {
		for _, tc := range cases {
			name := tc.name + " (validator on)"
			if !validator {
				name = tc.name + " (decode only)"
			}
			t.Run(name, func(t *testing.T) {
				var buf bytes.Buffer
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
				defer slog.SetDefault(prev)

				cfg := testAuthConfig()
				cfg.ValidatorEnabled = validator
				r, user, _ := authRouter(cfg)
				c := goodClaims()
				if tc.present {
					c["email_verified"] = tc.claim
				}
				req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
				req.Header.Set("x-jwt-assertion", sign(t, testKey, c))
				rec := serve(r, req)
				if rec.Code != tc.want {
					t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
				}
				if tc.want == http.StatusOK {
					if user.Email != "you@wso2.com" {
						t.Fatalf("user = %+v", *user)
					}
					return
				}
				if !strings.Contains(rec.Body.String(), errMsgUnauthorized) {
					t.Errorf("401 body = %s, want the standard message", rec.Body)
				}
				out := buf.String()
				if !strings.Contains(out, "email not verified") {
					t.Errorf("refusal not logged: %s", out)
				}
				if strings.Contains(strings.ToLower(out), "you@wso2.com") {
					t.Errorf("log leaked the email: %s", out)
				}
			})
		}
	}
}

// noEmailVerifiedWarning is the once-per-process WARN for a token without the
// email_verified claim.
const noEmailVerifiedWarning = "auth: token has no email_verified claim; accepting it (accounts come from the company directory)"

// freshNoEmailVerifiedWarning re-arms the once-per-process WARN for one test
// and captures the log. The once is re-armed again on cleanup, so no test
// sees another's state.
func freshNoEmailVerifiedWarning(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	warnNoEmailVerifiedOnce = sync.Once{}
	t.Cleanup(func() {
		slog.SetDefault(prev)
		warnNoEmailVerifiedOnce = sync.Once{}
	})
	return &buf
}

// A token without the claim is accepted, and the first one per process is
// logged as a WARN. The WARN carries no email, user id or token.
func TestAuthWarnsOnceWhenEmailVerifiedAbsent(t *testing.T) {
	for _, validator := range []bool{true, false} {
		name := "validator on"
		if !validator {
			name = "decode only"
		}
		t.Run(name, func(t *testing.T) {
			buf := freshNoEmailVerifiedWarning(t)
			cfg := testAuthConfig()
			cfg.ValidatorEnabled = validator
			r, user, _ := authRouter(cfg)
			token := sign(t, testKey, goodClaims())
			for i := 1; i <= 2; i++ {
				req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
				req.Header.Set("x-jwt-assertion", token)
				if rec := serve(r, req); rec.Code != http.StatusOK {
					t.Fatalf("request %d: status = %d, want 200 (body %s)", i, rec.Code, rec.Body)
				}
				if user.Email != "you@wso2.com" {
					t.Fatalf("request %d: user = %+v", i, *user)
				}
			}
			out := buf.String()
			var warns []string
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "no email_verified claim") {
					warns = append(warns, line)
				}
			}
			if len(warns) != 1 {
				t.Fatalf("got %d no-claim lines across two requests, want 1:\n%s", len(warns), out)
			}
			w := warns[0]
			if !strings.Contains(w, "level=WARN") {
				t.Errorf("not a WARN: %s", w)
			}
			if !strings.Contains(w, noEmailVerifiedWarning) {
				t.Errorf("message = %s, want %q", w, noEmailVerifiedWarning)
			}
			if strings.Contains(w, "@") {
				t.Errorf("WARN carries an address: %s", w)
			}
			if strings.Contains(w, "u-1") {
				t.Errorf("WARN carries the user id: %s", w)
			}
			if strings.Contains(w, token) {
				t.Errorf("WARN carries the token: %s", w)
			}
		})
	}
}

// A claim that was sent, whatever its value, is not an absent claim. JSON null
// counts as sent.
func TestAuthNoWarnWhenEmailVerifiedPresent(t *testing.T) {
	cases := []struct {
		name  string
		claim any
		want  int
	}{
		{"bool true", true, http.StatusOK},
		{`string "true"`, "true", http.StatusOK},
		{"bool false", false, http.StatusUnauthorized},
		{"null", nil, http.StatusOK},
	}
	for _, validator := range []bool{true, false} {
		for _, tc := range cases {
			name := tc.name + " (validator on)"
			if !validator {
				name = tc.name + " (decode only)"
			}
			t.Run(name, func(t *testing.T) {
				buf := freshNoEmailVerifiedWarning(t)
				cfg := testAuthConfig()
				cfg.ValidatorEnabled = validator
				r, _, _ := authRouter(cfg)
				c := goodClaims()
				c["email_verified"] = tc.claim
				req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
				req.Header.Set("x-jwt-assertion", sign(t, testKey, c))
				if rec := serve(r, req); rec.Code != tc.want {
					t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
				}
				if out := buf.String(); strings.Contains(out, "no email_verified claim") {
					t.Errorf("a claim that was sent logged the no-claim WARN: %s", out)
				}
			})
		}
	}
}

func noneToken(t *testing.T) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodNone, goodClaims()).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuthSkipsHealth(t *testing.T) {
	r, _, _ := authRouter(testAuthConfig())
	for _, p := range []string{"/health", "/health/dependencies"} {
		if rec := serve(r, httptest.NewRequest(http.MethodGet, p, nil)); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200 without a token", p, rec.Code)
		}
	}
}

func TestAuthDecodeOnlyWhenValidatorOff(t *testing.T) {
	cfg := testAuthConfig()
	cfg.ValidatorEnabled = false
	r, user, _ := authRouter(cfg)
	req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("x-jwt-assertion", sign(t, otherKey, goodClaims()))
	if rec := serve(r, req); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if user.UserID != "u-1" {
		t.Fatalf("user = %+v", *user)
	}
}

func TestX5CStrippingTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"keys":[{"kty":"RSA","kid":"k1","n":"AQAB","e":"AQAB","x5c":["MIIBad"]}]}`)
	}))
	defer srv.Close()

	client := &http.Client{Transport: &x5cStrippingTransport{base: http.DefaultTransport}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "x5c") {
		t.Fatalf("x5c not stripped: %s", body)
	}
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Keys) != 1 || doc.Keys[0]["kid"] != "k1" {
		t.Fatalf("JWKS damaged: %s (%v)", body, err)
	}
}

func TestJWKSClientRefusesInsecureRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/keys" {
			_, _ = io.WriteString(w, `{"keys":[]}`)
			return
		}
		target := "http://jwks.example/keys"
		if r.URL.Path == "/local" {
			target = "/keys"
		}
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer srv.Close()

	if _, err := jwksHTTPClient().Get(srv.URL + "/remote"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("redirect to plain http: err = %v, want a refusal", err)
	}
	resp, err := jwksHTTPClient().Get(srv.URL + "/local")
	if err != nil {
		t.Fatalf("redirect within loopback: %v", err)
	}
	_ = resp.Body.Close()
}
