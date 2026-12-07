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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// fakeHR serves the GraphQL endpoint; answer gets the query text and the email variable.
func fakeHR(t *testing.T, answer func(query, email string) string) (*Client, *atomic.Int32) {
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
		email, _ := req.Variables["email"].(string)
		_, _ = io.WriteString(w, answer(req.Query, email))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s"}), &calls
}

func ctx() context.Context { return reqctx.WithCorrelationID(context.Background(), "cid") }

// TestEmployeeQueryFields: the query asks for the lead and the House, and a null House or lead decodes to
// the zero value, not an error (a gap in the HR record is not a failure).
func TestEmployeeQueryFields(t *testing.T) {
	var query string
	c, _ := fakeHR(t, func(q, email string) string {
		query = q
		switch email {
		case "full@wso2.com":
			return `{"data":{"employee":{"workEmail":"full@wso2.com","firstName":"Fu","lastName":"Ll","employeeStatus":"Active","managerEmail":"lead@wso2.com","houseId":3,"house":"Phoenix"}}}`
		default:
			return `{"data":{"employee":{"workEmail":"bare@wso2.com","firstName":"Ba","lastName":"Re","employeeStatus":"Active","managerEmail":null,"houseId":null,"house":null}}}`
		}
	})
	e, err := c.GetEmployee(ctx(), "full@wso2.com")
	if err != nil || e == nil {
		t.Fatalf("employee = %+v, %v", e, err)
	}
	for _, f := range []string{"workEmail", "firstName", "lastName", "employeeStatus", "managerEmail houseId house"} {
		if !strings.Contains(query, f) {
			t.Errorf("query lacks %q: %s", f, query)
		}
	}
	if strings.Contains(query, "location") {
		t.Errorf("query still asks for location: %s", query)
	}
	if e.ManagerEmail != "lead@wso2.com" || e.HouseID == nil || *e.HouseID != 3 || e.House != "Phoenix" {
		t.Fatalf("full = %+v", e)
	}

	e, err = c.GetEmployee(ctx(), "bare@wso2.com")
	if err != nil || e == nil {
		t.Fatalf("bare = %+v, %v", e, err)
	}
	if e.HouseID != nil || e.ManagerEmail != "" || e.House != "" || e.EmployeeStatus != "Active" {
		t.Fatalf("null fields = %+v", e)
	}
}

func TestGetEmployee(t *testing.T) {
	c, _ := fakeHR(t, func(_, email string) string {
		switch email {
		case "you@wso2.com":
			return `{"data":{"employee":{"workEmail":"you@wso2.com","firstName":"Your","lastName":"Name","employeeStatus":"Active"}}}`
		case "gone@wso2.com":
			return `{"data":{"employee":null}}`
		default:
			return `{"data":null,"errors":[{"message":"internal detail"}]}`
		}
	})
	e, err := c.GetEmployee(ctx(), "you@wso2.com")
	if err != nil || e == nil || e.EmployeeStatus != "Active" || e.FirstName != "Your" || e.HouseID != nil {
		t.Fatalf("employee = %+v, %v", e, err)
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

func TestHealthSendsATrivialQuery(t *testing.T) {
	var query string
	c, _ := fakeHR(t, func(q, _ string) string {
		query = q
		return `{"data":{"__typename":"Query"}}`
	})
	if err := c.Health(ctx()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, "__typename") {
		t.Fatalf("query = %s", query)
	}
}

func TestCanClaim(t *testing.T) {
	cases := map[string]bool{
		"Active": true, "Marked leaver": true, "active": true, " Marked Leaver ": true,
		"Resigned": false, "": false, "Left": false, "Inactive": false,
	}
	for status, want := range cases {
		if got := CanClaim(&Employee{EmployeeStatus: status}); got != want {
			t.Errorf("CanClaim(%q) = %v, want %v", status, got, want)
		}
	}
	if CanClaim(nil) {
		t.Error("a missing employee may claim")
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

// An employee HR does not know is a valid answer, so it is cached like any other.
func TestCacheKeepsNoSuchEmployee(t *testing.T) {
	f := &countingFetcher{}
	cache := NewCache(f, time.Hour)
	for i := 0; i < 2; i++ {
		if e, err := cache.Lookup(context.Background(), "ghost@wso2.com"); e != nil || err != nil {
			t.Fatalf("lookup = %+v, %v", e, err)
		}
	}
	if f.calls != 1 {
		t.Fatalf("an empty answer was fetched %d times", f.calls)
	}
}

// A redirect would carry the service bearer to another origin, so the client stops at the 3xx, which then
// takes the ordinary non-2xx path.
func TestServiceRedirectIsNotFollowed(t *testing.T) {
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
	if got := apierror.Status(err); got != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d (%v), want 307 through the non-2xx path", got, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect target was hit %d times", hits.Load())
	}
}

// A token endpoint that redirects would carry the client credentials on.
func TestTokenEndpointRedirectIsNotFollowed(t *testing.T) {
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

// gatedFetcher blocks every GetEmployee until release is closed and records the context it was given.
type gatedFetcher struct {
	release chan struct{}
	started chan struct{}
	calls   atomic.Int32
	emp     *Employee
	err     error

	mu      sync.Mutex
	ctxErrs []error // ctx.Err() seen by each call once released
}

func (f *gatedFetcher) GetEmployee(ctx context.Context, email string) (*Employee, error) {
	if f.calls.Add(1) == 1 {
		close(f.started)
	}
	<-f.release
	f.mu.Lock()
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	f.mu.Unlock()
	return f.emp, f.err
}

// One caller giving up must not fail the callers that joined its lookup: the shared fetch is not tied to the
// first caller's context, the caller that left gets its own ctx error, and the joined caller gets the answer,
// which is cached.
func TestCacheCancelledCallerDoesNotFailJoinedCallers(t *testing.T) {
	f := &gatedFetcher{release: make(chan struct{}), started: make(chan struct{}), emp: &Employee{EmployeeStatus: "Active"}}
	cache := NewCache(f, time.Hour)

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	type result struct {
		emp *Employee
		err error
	}
	resA, resB := make(chan result, 1), make(chan result, 1)
	go func() {
		e, err := cache.Lookup(ctxA, "you@wso2.com")
		resA <- result{e, err}
	}()
	<-f.started
	go func() {
		e, err := cache.Lookup(context.Background(), "you@wso2.com")
		resB <- result{e, err}
	}()
	// B must be waiting on A's flight before A leaves; the fetch is still blocked, so give it time to join.
	time.Sleep(50 * time.Millisecond)

	cancelA()
	select {
	case r := <-resA:
		if !errors.Is(r.err, context.Canceled) || r.emp != nil {
			t.Fatalf("A = %+v, %v; want context.Canceled", r.emp, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("A did not return when its context was cancelled")
	}

	close(f.release)
	select {
	case r := <-resB:
		if r.err != nil || r.emp == nil || r.emp.EmployeeStatus != "Active" {
			t.Fatalf("B = %+v, %v; want the employee", r.emp, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B never got the answer")
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("fetches = %d, want one shared fetch", n)
	}
	f.mu.Lock()
	for _, err := range f.ctxErrs {
		if err != nil {
			t.Errorf("the shared fetch saw its context cancelled: %v", err)
		}
	}
	f.mu.Unlock()
	if e, err := cache.Lookup(context.Background(), "you@wso2.com"); err != nil || e == nil || f.calls.Load() != 1 {
		t.Fatalf("answer not cached: %+v, %v, %d fetches", e, err, f.calls.Load())
	}
}

// A shared fetch that fails is not cached, and the caller that stayed gets the error.
func TestCacheSharedFetchErrorStaysUncached(t *testing.T) {
	f := &gatedFetcher{release: make(chan struct{}), started: make(chan struct{}), err: errors.New("down")}
	cache := NewCache(f, time.Hour)
	close(f.release)
	if _, err := cache.Lookup(context.Background(), "you@wso2.com"); err == nil {
		t.Fatal("error swallowed")
	}
	if _, err := cache.Lookup(context.Background(), "you@wso2.com"); err == nil {
		t.Fatal("error was cached")
	}
	if f.calls.Load() != 2 {
		t.Fatalf("fetches = %d, want 2", f.calls.Load())
	}
}

// The shared fetch keeps the request-scoped values (the correlation id used for logging).
func TestCacheSharedFetchKeepsContextValues(t *testing.T) {
	var got string
	cache := NewCache(fetcherFunc(func(ctx context.Context, email string) (*Employee, error) {
		got = reqctx.CorrelationID(ctx)
		return &Employee{}, nil
	}), time.Hour)
	if _, err := cache.Lookup(reqctx.WithCorrelationID(context.Background(), "cid-9"), "you@wso2.com"); err != nil {
		t.Fatal(err)
	}
	if got != "cid-9" {
		t.Fatalf("correlation id in the shared fetch = %q", got)
	}
}

type fetcherFunc func(ctx context.Context, email string) (*Employee, error)

func (f fetcherFunc) GetEmployee(ctx context.Context, email string) (*Employee, error) {
	return f(ctx, email)
}
