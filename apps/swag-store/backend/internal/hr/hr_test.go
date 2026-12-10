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

package hr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/httpsec/httpsectest"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

func fakeHR(t *testing.T, answer func(email string) string) (*Client, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"hr-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer hr-token" || r.Header.Get("X-Correlation-ID") != "cid" {
			t.Errorf("headers = %v", r.Header)
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, f := range []string{"employeeStatus", "workEmail", "officeId"} {
			if !strings.Contains(req.Query, f) {
				t.Errorf("query lacks %s: %s", f, req.Query)
			}
		}
		_, _ = io.WriteString(w, answer(req.Variables["email"].(string)))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s"}), &calls
}

func ctx() context.Context { return reqctx.WithCorrelationID(context.Background(), "cid") }

func TestGetEmployee(t *testing.T) {
	c, _ := fakeHR(t, func(email string) string {
		switch email {
		case "you@wso2.com":
			return `{"data":{"employee":{"workEmail":"you@wso2.com","firstName":"Your","lastName":"Name","employeeStatus":"Active","officeId":7}}}`
		case "remote@wso2.com":
			return `{"data":{"employee":{"workEmail":"remote@wso2.com","employeeStatus":"Active","officeId":null}}}`
		case "gone@wso2.com":
			return `{"data":{"employee":null}}`
		default:
			return `{"data":null,"errors":[{"message":"internal detail"}]}`
		}
	})
	e, err := c.GetEmployee(ctx(), "you@wso2.com")
	if err != nil || e == nil || e.EmployeeStatus != "Active" || e.FirstName != "Your" || e.OfficeID == nil || *e.OfficeID != 7 {
		t.Fatalf("employee = %+v, %v", e, err)
	}
	e, err = c.GetEmployee(ctx(), "remote@wso2.com")
	if err != nil || e == nil || e.OfficeID != nil {
		t.Fatalf("no office = %+v, %v; want a nil office id", e, err)
	}
	e, err = c.GetEmployee(ctx(), "gone@wso2.com")
	if err != nil || e != nil {
		t.Fatalf("no match = %+v, %v", e, err)
	}
	_, err = c.GetEmployee(ctx(), "boom@wso2.com")
	if apierror.Status(err) != http.StatusBadGateway {
		t.Fatalf("errors[] = %v, want a 502 apierror", err)
	}
}

// fakeGraphQL answers every query with answer(query, variables), behind the same token endpoint as fakeHR.
func fakeGraphQL(t *testing.T, answer func(query string, vars map[string]any) string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"hr-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer hr-token" {
			t.Errorf("headers = %v", r.Header)
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_, _ = io.WriteString(w, answer(req.Query, req.Variables))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s"})
}

func TestGetOfficesFlattensSortsAndDedupes(t *testing.T) {
	c := fakeGraphQL(t, func(query string, _ map[string]any) string {
		for _, f := range []string{"companies", "offices", "id", "office", "location", "workingLocations"} {
			if !strings.Contains(query, f) {
				t.Errorf("query lacks %s: %s", f, query)
			}
		}
		return `{"data":{"companies":[
			{"offices":[{"id":7,"office":"Colombo Office","location":"Sri Lanka","workingLocations":["1 Example Road, Colombo"]}]},
			{"offices":[{"id":1,"office":"Austin Office","location":"United States","workingLocations":null},
			            {"id":7,"office":"Colombo Office","location":"Sri Lanka","workingLocations":["1 Example Road, Colombo"]}]},
			{"offices":[]}]}}`
	})
	got, err := c.GetOffices(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 7 {
		t.Fatalf("offices = %+v, want Austin (1) then Colombo (7), once each", got)
	}
	if got[0].Addresses == nil || len(got[0].Addresses) != 0 {
		t.Errorf("null workingLocations = %#v, want an empty list", got[0].Addresses)
	}
	if got[1].Name != "Colombo Office" || got[1].Country != "Sri Lanka" || got[1].Addresses[0] != "1 Example Road, Colombo" {
		t.Errorf("Colombo = %+v", got[1])
	}
}

func TestGetOfficesPassesHRErrorsOn(t *testing.T) {
	c := fakeGraphQL(t, func(string, map[string]any) string {
		return `{"data":null,"errors":[{"message":"Cannot query field workingLocations"}]}`
	})
	if _, err := c.GetOffices(ctx()); apierror.Status(err) != http.StatusBadGateway {
		t.Fatalf("errors[] = %v, want a 502 apierror", err)
	}
}

type countingFetcher struct {
	mu    sync.Mutex
	calls int
	delay time.Duration
	err   error
	emp   *Employee
}

func (f *countingFetcher) GetEmployee(_ context.Context, email string) (*Employee, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	time.Sleep(f.delay)
	return f.emp, f.err
}

func TestCacheTTLAndSingleflight(t *testing.T) {
	f := &countingFetcher{delay: 20 * time.Millisecond, emp: &Employee{EmployeeStatus: "Active"}}
	now := time.Unix(0, 0)
	cache := NewCache(f, time.Hour)
	cache.now = func() time.Time { return now }

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e, err := cache.Lookup(context.Background(), "You@wso2.com"); err != nil || e.EmployeeStatus != "Active" {
				t.Errorf("lookup = %+v, %v", e, err)
			}
		}()
	}
	wg.Wait()
	if f.calls != 1 {
		t.Fatalf("concurrent lookups made %d calls", f.calls)
	}
	_, _ = cache.Lookup(context.Background(), "you@wso2.com")
	if f.calls != 1 {
		t.Fatal("cached value not used")
	}
	now = now.Add(time.Hour + time.Second)
	_, _ = cache.Lookup(context.Background(), "you@wso2.com")
	if f.calls != 2 {
		t.Fatalf("expired value reused: %d calls", f.calls)
	}
}

func TestCacheDoesNotKeepErrors(t *testing.T) {
	f := &countingFetcher{err: errors.New("down")}
	cache := NewCache(f, time.Hour)
	for i := 0; i < 2; i++ {
		if _, err := cache.Lookup(context.Background(), "you@wso2.com"); err == nil {
			t.Fatal("error swallowed")
		}
	}
	if f.calls != 2 {
		t.Fatalf("error was cached: %d calls", f.calls)
	}
}

func TestCanBuy(t *testing.T) {
	cases := map[string]bool{"Active": true, "Marked leaver": true, "active": true, "Left": false, "": false, "Inactive": false}
	for status, want := range cases {
		if got := CanBuy(&Employee{EmployeeStatus: status}); got != want {
			t.Errorf("CanBuy(%q) = %v", status, got)
		}
	}
	if CanBuy(nil) {
		t.Error("nil employee may buy")
	}
}

// A redirect would carry the HR bearer and the query to another origin, so the client stops at the 3xx (307
// would resend the POST). It then takes the ordinary non-2xx path.
func TestGraphQLRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("redirect followed to %s with auth=%q", r.URL.Path, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"hr-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s"})
	_, err := c.GetEmployee(ctx(), "you@wso2.com")
	if err == nil {
		t.Fatal("a redirect answer was accepted")
	}
	if got := apierror.Status(err); got != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d (%v), want 307 through the non-2xx path", got, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect target was hit %d times", hits.Load())
	}
}

// A token endpoint that redirects would carry the client credentials on (307 resends the POST body).
func TestHRTokenEndpointRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"hr-token","token_type":"Bearer","expires_in":3600}`)
	}))
	defer other.Close()
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer tokens.Close()
	hrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("HR was called without a token")
	}))
	defer hrSrv.Close()

	c := NewClient(Config{BaseURL: hrSrv.URL + "/graphql", TokenURL: tokens.URL + "/token", ClientID: "c", ClientSecret: "s"})
	if _, err := c.GetEmployee(ctx(), "you@wso2.com"); err == nil {
		t.Fatal("a redirecting token endpoint was accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("the token redirect target was hit %d times", hits.Load())
	}
}

// ctxFetcher holds GetEmployee until release is closed and records the context it ran under.
type ctxFetcher struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32

	mu       sync.Mutex
	ctx      context.Context
	ctxErr   error
	deadline bool
}

func (f *ctxFetcher) GetEmployee(ctx context.Context, _ string) (*Employee, error) {
	f.calls.Add(1)
	f.started <- struct{}{}
	<-f.release
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctx, f.ctxErr = ctx, ctx.Err()
	_, f.deadline = ctx.Deadline()
	return &Employee{EmployeeStatus: "Active"}, ctx.Err()
}

// One request that goes away mid-fetch must not fail the fetch for the others: the shared fetch runs under a
// context no caller can cancel, with its own timeout, and each caller still leaves early when its own
// context ends.
func TestCacheFirstCallerCancelled(t *testing.T) {
	f := &ctxFetcher{started: make(chan struct{}, 4), release: make(chan struct{})}
	cache := NewCache(f, time.Hour)

	first, cancel := context.WithCancel(reqctx.WithCorrelationID(context.Background(), "cid-1"))
	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.Lookup(first, "You@wso2.com")
		firstDone <- err
	}()
	<-f.started

	type result struct {
		emp *Employee
		err error
	}
	secondDone := make(chan result, 1)
	go func() {
		e, err := cache.Lookup(context.Background(), "you@wso2.com")
		secondDone <- result{e, err}
	}()
	time.Sleep(30 * time.Millisecond) // the second caller joins the fetch that is running

	cancel()
	select {
	case err := <-firstDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that went away got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a caller whose context ended kept waiting for the fetch")
	}

	close(f.release)
	select {
	case r := <-secondDone:
		if r.err != nil || r.emp == nil || r.emp.EmployeeStatus != "Active" {
			t.Fatalf("the second caller got %+v, %v", r.emp, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second caller never got an answer")
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("the fetch ran %d times, want 1", n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctxErr != nil {
		t.Fatalf("the shared fetch saw its context end: %v", f.ctxErr)
	}
	if !f.deadline {
		t.Error("the shared fetch has no timeout")
	}
	if reqctx.CorrelationID(f.ctx) != "cid-1" {
		t.Error("the shared fetch lost the first caller's correlation id")
	}
	// The fetch finished, so the next lookup is served from the cache.
	if e, err := cache.Lookup(context.Background(), "you@wso2.com"); err != nil || e == nil || f.calls.Load() != 1 {
		t.Fatalf("the answer was not kept: %+v, %v, %d calls", e, err, f.calls.Load())
	}
}

// The fetch timeout is the client's own, or 25 s for a fetcher that has none.
func TestFetchTimeout(t *testing.T) {
	if got := NewClient(Config{}).Timeout(); got != 25*time.Second {
		t.Errorf("default client timeout = %v", got)
	}
	if got := NewClient(Config{Timeout: 7 * time.Second}).Timeout(); got != 7*time.Second {
		t.Errorf("configured client timeout = %v", got)
	}
	if got := fetchTimeout(&countingFetcher{}); got != 25*time.Second {
		t.Errorf("a fetcher without a timeout = %v", got)
	}
	if got := fetchTimeout(NewClient(Config{Timeout: 7 * time.Second})); got != 7*time.Second {
		t.Errorf("the client's timeout = %v", got)
	}
}

// A call waits for the token only while its own context lasts: a call that is cancelled stops waiting for a stalled
// token endpoint at once, where the token source's own context (Background) kept it waiting for the token call's whole
// timeout. HR is never called without a token.
func TestHRTokenWaitStopsWhenTheCallIsCancelled(t *testing.T) {
	tokens := httpsectest.HangingTokenEndpoint(t)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("HR was called without a token")
	}))
	defer svc.Close()
	c := NewClient(Config{BaseURL: svc.URL + "/graphql", TokenURL: tokens.URL, ClientID: "c", ClientSecret: "s", Timeout: time.Minute})

	cctx, cancel := context.WithCancel(ctx())
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	e, err := c.GetEmployee(cctx, "any@example.com")
	if !errors.Is(err, context.Canceled) || e != nil {
		t.Fatalf("GetEmployee = %+v, %v; want it to wrap context.Canceled", e, err)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v after its context was cancelled, want it to stop at once (the token call's timeout is %v)", took, tokenFetchTimeout)
	}
	if got := tokens.Calls.Load(); got != 1 {
		t.Errorf("token endpoint calls = %d, want the one the call started", got)
	}
}

// A call's wait for a stalled token fetch is bounded by the HR timeout too, where it is shorter than the token call's
// own: the client's Timeout covers the whole call, its wait for the token included.
func TestHRTokenWaitIsBoundedByTheHRTimeout(t *testing.T) {
	tokens := httpsectest.HangingTokenEndpoint(t)
	c := NewClient(Config{BaseURL: "http://127.0.0.1:1/graphql", TokenURL: tokens.URL, ClientID: "c", ClientSecret: "s", Timeout: 200 * time.Millisecond})
	begun := time.Now()
	if err := c.Health(ctx()); err == nil {
		t.Fatal("a call with no token was accepted")
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v, want it cut off by the 200ms HR timeout, not the token call's %v", took, tokenFetchTimeout)
	}
}
