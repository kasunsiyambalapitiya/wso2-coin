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

package httpsec

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2/clientcredentials"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/httpsec/httpsectest"
)

func TestRequireSecureURL(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://api.example.com/base", true},
		{"https://api.example.com", true},
		{"http://localhost:9090", true},
		{"http://127.0.0.1:9090/x", true},
		{"http://[::1]:9090", true},
		{"http://api.example.com", false},
		{"http://localhost.example.com", false},
		{"ftp://api.example.com", false},
		{"https://", false},
		{"", false},
		{"not a url", false},
		{"https://user:pass@api.example.com", false},
	}
	for _, tc := range cases {
		err := RequireSecureURL(tc.url)
		if (err == nil) != tc.ok {
			t.Errorf("RequireSecureURL(%q) err = %v, want ok=%v", tc.url, err, tc.ok)
		}
	}
}

func TestIsLoopbackURL(t *testing.T) {
	cases := map[string]bool{
		"http://localhost:8081":   true,
		"http://127.0.0.1:8081":   true,
		"https://[::1]/x":         true,
		"https://api.example.com": false,
		"":                        false,
	}
	for url, want := range cases {
		if got := IsLoopbackURL(url); got != want {
			t.Errorf("IsLoopbackURL(%q) = %v, want %v", url, got, want)
		}
	}
}

func TestRefuseRedirectsStopsAtTheFirstResponse(t *testing.T) {
	if err := RefuseRedirects(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("RefuseRedirects = %v, want http.ErrUseLastResponse", err)
	}
}

func bearerClient(srv *httptest.Server, timeout time.Duration) *http.Client {
	return NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: srv.URL + "/token"}, timeout, 10*time.Second)
}

// The token is kept while it is valid and fetched again once it is not (x/oauth2 treats one within ten seconds of its
// expiry as expired). Calls at the same moment share one fetch.
func TestBearerClientReusesTheTokenUntilItExpires(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresIn int
		fetches   int32
	}{{"valid for an hour", 3600, 1}, {"about to expire", 5, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			var fetches atomic.Int32
			srv := httpsectest.TokenEndpoint(t, tc.expiresIn, &fetches)
			c := bearerClient(srv, 5*time.Second)
			for range 3 {
				resp, err := c.Get(srv.URL + "/service")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
			}
			if got := fetches.Load(); got != tc.fetches {
				t.Errorf("token fetches = %d, want %d", got, tc.fetches)
			}
		})
	}
	var fetches atomic.Int32
	srv := httpsectest.TokenEndpoint(t, 3600, &fetches)
	c := bearerClient(srv, 5*time.Second)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Get(srv.URL + "/service")
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
		}()
	}
	wg.Wait()
	if got := fetches.Load(); got != 1 {
		t.Errorf("token fetches for 8 calls at once = %d, want 1", got)
	}
}

// Neither the token call, which carries the client credentials, nor the service call, which carries the bearer,
// follows a redirect.
func TestBearerClientFollowsNoRedirect(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
	}))
	defer other.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusTemporaryRedirect)
	}))
	defer redirecting.Close()
	// A token endpoint that redirects: no token, and the target is not asked.
	c := NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: redirecting.URL + "/token"}, 5*time.Second, 5*time.Second)
	if resp, err := c.Get(other.URL); err == nil {
		resp.Body.Close()
		t.Fatal("a redirecting token endpoint was accepted")
	}
	// A service that redirects: the 3xx comes back as it is.
	var fetches atomic.Int32
	srv := httpsectest.TokenEndpoint(t, 3600, &fetches)
	mux := http.NewServeMux()
	mux.Handle("/token", srv.Config.Handler)
	mux.HandleFunc("/service", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	})
	svc := httptest.NewServer(mux)
	defer svc.Close()
	c = NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: svc.URL + "/token"}, 5*time.Second, 5*time.Second)
	resp, err := c.Get(svc.URL + "/service")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("status = %d, want the 307 handed back", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Errorf("the redirect target was hit %d times", hits.Load())
	}
}

// A call waiting for a token fetch stops when its own context ends, however long the token endpoint takes: one that
// joined another call's fetch, and the call that started it.
func TestBearerClientTokenWaitFollowsTheCallsContext(t *testing.T) {
	tokens := httpsectest.HangingTokenEndpoint(t)
	c := NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: tokens.URL}, time.Minute, 10*time.Second)

	first, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(first, http.MethodGet, "http://127.0.0.1:1/x", nil)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		firstDone <- err
	}()
	select {
	case <-tokens.Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first call never reached the token endpoint")
	}
	second, stopSecond := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopSecond()
	req, _ := http.NewRequestWithContext(second, http.MethodGet, "http://127.0.0.1:1/x", nil)
	begun := time.Now()
	if resp, err := c.Do(req); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			resp.Body.Close()
		}
		t.Fatalf("the waiting call = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the waiting call took %v, want it to give up with its own context", took)
	}
	if got := tokens.Calls.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want 1: the second call joined the first call's fetch", got)
	}
	stopFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Errorf("the first call = %v, want it to wrap context.Canceled", err)
	}
}

// A token endpoint slower than the budget of the call that started the fetch (a 5 s health probe against a 6 s
// identity provider, a request that went away) still ends with a kept token: the fetch is shared by every caller, so
// that caller giving up does not throw it away, and the calls that come while it runs join it instead of asking again.
func TestBearerClientKeepsATokenThatComesAfterItsCallerGaveUp(t *testing.T) {
	var fetches atomic.Int32
	tokens := httpsectest.TokenEndpoint(t, 3600, &fetches)
	var asked atomic.Int32
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		select { // the token endpoint answers only once the test lets it
		case <-release:
		case <-r.Context().Done():
			return
		}
		tokens.Config.Handler.ServeHTTP(w, r)
	})
	mux.Handle("/", tokens.Config.Handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	letItAnswer := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letItAnswer) // runs before srv.Close, which waits for the held call
	c := bearerClient(srv, time.Minute)

	call := func(budget time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/service", nil)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	for i := range 3 {
		if err := call(50 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call %d, before the token came = %v, want it to wrap context.DeadlineExceeded", i+1, err)
		}
	}
	letItAnswer()
	if err := call(5 * time.Second); err != nil {
		t.Fatalf("the call after the token came = %v, want it to use the token the first call's fetch got", err)
	}
	if got := asked.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want 1: one fetch for every caller", got)
	}
	if got := fetches.Load(); got != 1 {
		t.Errorf("tokens handed out = %d, want 1", got)
	}
}

// statusOf makes one call with c and returns the status it got back.
func statusOf(c *http.Client, method, url string) (int, error) {
	req, err := http.NewRequest(method, url, strings.NewReader(`{"to":["buyer@example.com"]}`))
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// An upstream that answers 401 has refused the token (revoked, its signing keys rotated, the app secret regenerated):
// the kept token is dropped, so the next call fetches a new one instead of failing until the token expires. The
// refused call is not sent again, since its body may not be replayable: its 401 comes back as it is. Any other answer,
// a 403 or a 500 included, keeps the token.
func TestBearerClientDropsATokenTheUpstreamRefuses(t *testing.T) {
	var fetches, refused atomic.Int32
	tokens := httpsectest.TokenEndpoint(t, 3600, &fetches)
	mux := http.NewServeMux()
	mux.Handle("/token", tokens.Config.Handler)
	mux.HandleFunc("/refuse", func(w http.ResponseWriter, r *http.Request) {
		refused.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/forbid", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	mux.Handle("/", tokens.Config.Handler) // the service: checks the bearer and answers 200
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := bearerClient(srv, 5*time.Second)

	for _, call := range []struct {
		path    string
		status  int
		fetches int32
	}{
		{"/service", http.StatusOK, 1},
		{"/forbid", http.StatusForbidden, 1}, // allowed in, refused the action: the token stands
		{"/fail", http.StatusInternalServerError, 1},
		{"/refuse", http.StatusUnauthorized, 1}, // the token is dropped, but no fetch runs for the refused call
		{"/service", http.StatusOK, 2},          // the next call fetches a new one
		{"/service", http.StatusOK, 2},          // and keeps it
	} {
		status, err := statusOf(c, http.MethodPost, srv.URL+call.path)
		if err != nil {
			t.Fatalf("POST %s: %v", call.path, err)
		}
		if status != call.status {
			t.Fatalf("POST %s = %d, want %d", call.path, status, call.status)
		}
		if got := fetches.Load(); got != call.fetches {
			t.Fatalf("after POST %s: token fetches = %d, want %d", call.path, got, call.fetches)
		}
	}
	if got := refused.Load(); got != 1 {
		t.Errorf("the refused call reached the service %d times, want 1: it is not sent again", got)
	}
}

// A 401 drops the token the refused call carried, and only that one. A call that carried an older token and whose
// 401 comes after a newer token was fetched leaves the newer one alone: the next call uses it, with no new fetch.
func TestBearerClientA401OnAnOlderTokenKeepsTheNewerOne(t *testing.T) {
	var fetches atomic.Int32
	tokens := httpsectest.TokenEndpoint(t, 3600, &fetches)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle("/token", tokens.Config.Handler)
	mux.HandleFunc("/slow-refuse", func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select { // the 401 comes only once the test lets it
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/refuse", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	mux.Handle("/", tokens.Config.Handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	letItAnswer := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letItAnswer) // runs before srv.Close, which waits for the held call
	c := bearerClient(srv, 10*time.Second)

	type result struct {
		status int
		err    error
	}
	slow := make(chan result, 1)
	go func() { // carries the first token, and its answer is held
		status, err := statusOf(c, http.MethodPost, srv.URL+"/slow-refuse")
		slow <- result{status, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow call never reached the service")
	}
	// Another call is refused with the first token, which is dropped, and the next one fetches the second token.
	if status, err := statusOf(c, http.MethodPost, srv.URL+"/refuse"); err != nil || status != http.StatusUnauthorized {
		t.Fatalf("the refused call = %d, %v; want 401", status, err)
	}
	if status, err := statusOf(c, http.MethodPost, srv.URL+"/service"); err != nil || status != http.StatusOK {
		t.Fatalf("the call after the 401 = %d, %v; want 200", status, err)
	}
	if got := fetches.Load(); got != 2 {
		t.Fatalf("token fetches = %d, want 2: the 401 dropped the first token", got)
	}

	letItAnswer() // the slow call's 401 comes now, for the first token
	if r := <-slow; r.err != nil || r.status != http.StatusUnauthorized {
		t.Fatalf("the slow call = %d, %v; want 401", r.status, r.err)
	}
	if status, err := statusOf(c, http.MethodPost, srv.URL+"/service"); err != nil || status != http.StatusOK {
		t.Fatalf("the call after the slow 401 = %d, %v; want 200", status, err)
	}
	if got := fetches.Load(); got != 2 {
		t.Errorf("token fetches = %d, want still 2: a 401 for the first token must not drop the second", got)
	}
}

// A failed token fetch carries the status and the RFC 6749 error code and nothing else: the response body and the
// error_description are the identity provider's text, and the Swag Store logs the error as it is (it has no LogSafe),
// so they must not be in it. A code that is not a plain token is left out as well. A call cancelled while it waits
// for the token stays a cancellation.
func TestBearerClientTokenFailureCarriesOnlyTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"status and code", `{"error":"invalid_client","error_description":"DESCRIPTION-MARKER buyer@example.com","detail":"BODY-MARKER"}`, "token endpoint returned 401 (invalid_client)"},
		{"no code", `BODY-MARKER buyer@example.com`, "token endpoint returned 401"},
		{"a code that is not a plain token", `{"error":"BODY-MARKER buyer@example.com","error_description":"DESCRIPTION-MARKER"}`, "token endpoint returned 401"},
		{"a code that is too long", `{"error":"` + strings.Repeat("a", 65) + `"}`, "token endpoint returned 401"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: srv.URL}, 5*time.Second, 5*time.Second)
			resp, err := c.Get("http://127.0.0.1:1/x")
			if err == nil {
				resp.Body.Close()
				t.Fatal("a refused token was accepted")
			}
			text := err.Error()
			for _, leak := range []string{"BODY-MARKER", "DESCRIPTION-MARKER", "buyer@example.com"} {
				if strings.Contains(text, leak) {
					t.Fatalf("the error carries the token endpoint's text %q: %s", leak, text)
				}
			}
			if !strings.HasSuffix(text, ": "+tc.want) {
				t.Errorf("error = %q, want it to end with %q", text, tc.want)
			}
		})
	}
}
