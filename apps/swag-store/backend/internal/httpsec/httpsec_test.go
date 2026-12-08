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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2/clientcredentials"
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

func tokenEndpoint(t *testing.T, expiresIn int, fetches *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fetches.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":`+strconv.Itoa(expiresIn)+`}`)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer svc-token" {
			t.Errorf("Authorization = %q", got)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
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
			srv := tokenEndpoint(t, tc.expiresIn, &fetches)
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
	srv := tokenEndpoint(t, 3600, &fetches)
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
	srv := tokenEndpoint(t, 3600, &fetches)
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

// A call waiting behind another call's token fetch stops when its own context ends, and one that is cancelled while
// it fetches stops at once, however long the token endpoint takes.
func TestBearerClientTokenFetchFollowsTheCallsContext(t *testing.T) {
	release := make(chan struct{})
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewBearerClient(clientcredentials.Config{ClientID: "c", ClientSecret: "s", TokenURL: srv.URL}, time.Minute, 10*time.Second)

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
	for asked.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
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
	if asked.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want 1: the second call never asked", asked.Load())
	}
	stopFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Errorf("the first call = %v, want it to wrap context.Canceled", err)
	}
}

// A failed token fetch carries the status and the RFC 6749 error code and nothing else: the response body and the
// error_description are the identity provider's text, and the Swag Store logs the error as it is (it has no LogSafe),
// so they must not be in it. A code that is not a plain token is left out as well. A cancelled fetch stays a
// cancellation.
func TestBearerClientTokenFailureCarriesOnlyTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"status and code", `{"error":"invalid_client","error_description":"DESCRIPTION-MARKER buyer@wso2.com","detail":"BODY-MARKER"}`, "token endpoint returned 401 (invalid_client)"},
		{"no code", `BODY-MARKER buyer@wso2.com`, "token endpoint returned 401"},
		{"a code that is not a plain token", `{"error":"BODY-MARKER buyer@wso2.com","error_description":"DESCRIPTION-MARKER"}`, "token endpoint returned 401"},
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
			for _, leak := range []string{"BODY-MARKER", "DESCRIPTION-MARKER", "buyer@wso2.com"} {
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
