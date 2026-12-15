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

// Refresh asks HR even while the cache holds a valid answer, and keeps the new one (under the lower-cased email),
// so a Lookup after it sees what HR says now and asks HR nothing.
func TestCacheRefreshBypassesAValidEntry(t *testing.T) {
	f := &countingFetcher{emp: &Employee{EmployeeStatus: "Active"}}
	cache := NewCache(f, time.Hour)
	if e, err := cache.Lookup(context.Background(), "you@example.com"); err != nil || e.EmployeeStatus != "Active" {
		t.Fatalf("lookup = %+v, %v", e, err)
	}
	f.emp = &Employee{EmployeeStatus: "Left"}
	if e, _ := cache.Lookup(context.Background(), "you@example.com"); e.EmployeeStatus != "Active" || f.calls != 1 {
		t.Fatalf("the cached answer was not used: %+v, %d calls", e, f.calls)
	}

	e, err := cache.Refresh(context.Background(), " You@Example.com ")
	if err != nil || e == nil || e.EmployeeStatus != "Left" {
		t.Fatalf("refresh = %+v, %v; want HR's answer now", e, err)
	}
	if f.calls != 2 {
		t.Fatalf("refresh made %d calls in all, want 2", f.calls)
	}
	if e, err := cache.Lookup(context.Background(), "you@example.com"); err != nil || e.EmployeeStatus != "Left" || f.calls != 2 {
		t.Fatalf("the refreshed answer was not kept: %+v, %v, %d calls", e, err, f.calls)
	}
}

// A Refresh whose fetch fails returns the error and keeps nothing: with no entry there is still none, so the next
// Lookup asks HR, and a valid entry the cache held stays as it was.
func TestCacheRefreshDoesNotKeepErrors(t *testing.T) {
	down := errors.New("down")
	f := &countingFetcher{err: down}
	cache := NewCache(f, time.Hour)
	if e, err := cache.Refresh(context.Background(), "you@example.com"); !errors.Is(err, down) || e != nil {
		t.Fatalf("refresh = %+v, %v; want the fetch error", e, err)
	}
	cache.mu.Lock()
	n := len(cache.entries)
	cache.mu.Unlock()
	if n != 0 {
		t.Fatalf("a failed refresh left %d entries", n)
	}
	f.err, f.emp = nil, &Employee{EmployeeStatus: "Active"}
	if e, err := cache.Lookup(context.Background(), "you@example.com"); err != nil || e.EmployeeStatus != "Active" || f.calls != 2 {
		t.Fatalf("lookup after a failed refresh = %+v, %v, %d calls; want a new fetch", e, err, f.calls)
	}

	f.err = down
	if _, err := cache.Refresh(context.Background(), "you@example.com"); !errors.Is(err, down) {
		t.Fatalf("refresh = %v; want the fetch error", err)
	}
	if e, err := cache.Lookup(context.Background(), "you@example.com"); err != nil || e.EmployeeStatus != "Active" || f.calls != 3 {
		t.Fatalf("a failed refresh changed the valid entry: %+v, %v, %d calls", e, err, f.calls)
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

// fakeGraphQL serves the endpoint for the directory query: answer gets each request's variables.
func fakeGraphQL(t *testing.T, answer func(query string, vars map[string]any) string) (*Client, *atomic.Int32) {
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
		_, _ = io.WriteString(w, answer(req.Query, req.Variables))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s"}), &calls
}

// The client lists active employees page by page and stops at an empty page: it sends the Active filter, the
// page size and a growing offset, asks for names and the work email only, and skips a row with no email.
func TestEmployeesPagesUntilAnEmptyPage(t *testing.T) {
	var offsets []int
	var query string
	c, calls := fakeGraphQL(t, func(q string, vars map[string]any) string {
		query = q
		filter, _ := vars["filter"].(map[string]any)
		if status, _ := filter["employeeStatus"].([]any); len(status) != 1 || status[0] != "Active" || len(filter) != 1 {
			t.Errorf("filter = %v", vars["filter"])
		}
		if vars["limit"] != float64(500) {
			t.Errorf("limit = %v", vars["limit"])
		}
		offset, _ := vars["offset"].(float64)
		offsets = append(offsets, int(offset))
		switch int(offset) {
		case 0:
			return `{"data":{"employees":[
				{"workEmail":"a@wso2.com","firstName":"A","lastName":"One"},
				{"workEmail":"  ","firstName":"No","lastName":"Email"},
				{"workEmail":" B@wso2.com ","firstName":null,"lastName":"Two"}]}}`
		case 500:
			return `{"data":{"employees":[{"workEmail":"c@wso2.com","firstName":"C","lastName":null}]}}`
		default:
			return `{"data":{"employees":[]}}`
		}
	})
	got, err := c.Employees(ctx())
	if err != nil {
		t.Fatal(err)
	}
	want := []Person{{Email: "a@wso2.com", FirstName: "A", LastName: "One"}, {Email: "B@wso2.com", LastName: "Two"}, {Email: "c@wso2.com", FirstName: "C"}}
	if len(got) != len(want) {
		t.Fatalf("employees = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("employee %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if calls.Load() != 3 || len(offsets) != 3 || offsets[0] != 0 || offsets[1] != 500 || offsets[2] != 1000 {
		t.Errorf("queries = %d, offsets = %v", calls.Load(), offsets)
	}
	for _, f := range []string{"employees(filter: $filter, limit: $limit, offset: $offset)", "workEmail", "firstName", "lastName"} {
		if !strings.Contains(query, f) {
			t.Errorf("query lacks %q: %s", f, query)
		}
	}
	for _, f := range []string{"managerEmail", "employeeThumbnail", "houseId"} {
		if strings.Contains(query, f) {
			t.Errorf("the directory query asks for %s: %s", f, query)
		}
	}
}

// A full page of rows without an email is not the end: only an empty page from HR is.
func TestEmployeesKeepsPagingPastAPageOfBlanks(t *testing.T) {
	c, calls := fakeGraphQL(t, func(_ string, vars map[string]any) string {
		switch vars["offset"] {
		case float64(0):
			return `{"data":{"employees":[{"workEmail":"","firstName":"X","lastName":"Y"}]}}`
		case float64(500):
			return `{"data":{"employees":[{"workEmail":"z@wso2.com","firstName":"Z","lastName":"Z"}]}}`
		}
		return `{"data":{"employees":[]}}`
	})
	got, err := c.Employees(ctx())
	if err != nil || len(got) != 1 || got[0].Email != "z@wso2.com" || calls.Load() != 3 {
		t.Fatalf("employees = %+v, %v, %d queries", got, err, calls.Load())
	}
}

// Nobody active is a valid, empty list; a response without the field, or with errors[], is a failure.
func TestEmployeesFailures(t *testing.T) {
	c, _ := fakeGraphQL(t, func(string, map[string]any) string { return `{"data":{"employees":[]}}` })
	if got, err := c.Employees(ctx()); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("an empty directory = %+v, %v", got, err)
	}

	c, _ = fakeGraphQL(t, func(string, map[string]any) string { return `{"data":{}}` })
	if _, err := c.Employees(ctx()); err == nil {
		t.Error("a response without data.employees was taken for the end of the list")
	}
	c, _ = fakeGraphQL(t, func(string, map[string]any) string { return `{"data":{"employees":null}}` })
	if _, err := c.Employees(ctx()); err == nil {
		t.Error("a null data.employees was taken for the end of the list")
	}

	c, _ = fakeGraphQL(t, func(string, map[string]any) string {
		return `{"data":null,"errors":[{"message":"internal detail for bob@wso2.com"}]}`
	})
	_, err := c.Employees(ctx())
	if apierror.Status(err) != http.StatusBadGateway {
		t.Fatalf("errors[] = %v, want a 502 apierror", err)
	}
	if got := apierror.LogSafe(err); strings.Contains(got, "bob@wso2.com") {
		t.Errorf("LogSafe leaks the body: %q", got)
	}
}

// HR that keeps sending rows for every offset must not loop forever.
func TestEmployeesStopsAtMaxPages(t *testing.T) {
	c, calls := fakeGraphQL(t, func(string, map[string]any) string {
		return `{"data":{"employees":[{"workEmail":"a@wso2.com","firstName":"A","lastName":"B"}]}}`
	})
	if _, err := c.Employees(ctx()); err == nil {
		t.Fatal("paging that never ends succeeded")
	}
	if calls.Load() != maxPages {
		t.Errorf("queries = %d, want %d", calls.Load(), maxPages)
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

// hangingTokenEndpoint answers nothing until the caller gives up, and counts the calls it got.
func hangingTokenEndpoint(t *testing.T) (url string, calls *atomic.Int32) {
	t.Helper()
	calls = new(atomic.Int32)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL, calls
}

// The token is fetched on the call's context: a call that is cancelled stops waiting for a stalled token endpoint at
// once, where the token source's own context (Background) kept it waiting for the token call's whole timeout. HR is
// never called without a token.
func TestHRTokenFetchStopsWhenTheCallIsCancelled(t *testing.T) {
	tokenURL, calls := hangingTokenEndpoint(t)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("HR was called without a token")
	}))
	defer svc.Close()
	c := NewClient(Config{BaseURL: svc.URL + "/graphql", TokenURL: tokenURL, ClientID: "c", ClientSecret: "s", Timeout: time.Minute})

	cctx, cancel := context.WithCancel(ctx())
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	e, err := c.GetEmployee(cctx, "any@wso2.com")
	if !errors.Is(err, context.Canceled) || e != nil {
		t.Fatalf("GetEmployee = %+v, %v; want it to wrap context.Canceled", e, err)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v after its context was cancelled, want it to stop at once (the token call's timeout is %v)", took, tokenFetchTimeout)
	}
	if calls.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want the one that was cut off", calls.Load())
	}
}

// A stalled token fetch is bounded by the HR timeout too, where it is shorter than the token call's own: the client's
// Timeout covers the whole call, the token call included.
func TestHRTokenFetchIsBoundedByTheHRTimeout(t *testing.T) {
	tokenURL, _ := hangingTokenEndpoint(t)
	c := NewClient(Config{BaseURL: "http://127.0.0.1:1/graphql", TokenURL: tokenURL, ClientID: "c", ClientSecret: "s", Timeout: 200 * time.Millisecond})
	begun := time.Now()
	if err := c.Health(ctx()); err == nil {
		t.Fatal("a call with no token was accepted")
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v, want it cut off by the 200ms HR timeout, not the token call's %v", took, tokenFetchTimeout)
	}
}
