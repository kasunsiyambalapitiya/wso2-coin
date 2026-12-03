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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

// fakeLister is the HR directory: a fixed list, or an error, and a count of loads.
type fakeLister struct {
	mu     sync.Mutex
	people []Person
	err    error
	calls  int
}

func (f *fakeLister) Employees(context.Context) ([]Person, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.people, f.err
}

func (f *fakeLister) set(people []Person, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.people, f.err = people, err
}

func (f *fakeLister) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func staff() []Person {
	return []Person{
		{Email: "Zed.Anders@wso2.com", FirstName: "Zed", LastName: "Anders"},
		{Email: "anna.perera@wso2.com", FirstName: "Anna", LastName: "Perera"},
		{Email: "Annie.Silva@wso2.com", FirstName: "annie", LastName: "Silva"},
		{Email: "joanna.fernando@wso2.com", FirstName: "Joanna", LastName: "Fernando"},
		{Email: "sam.annandale@wso2.com", FirstName: "Sam", LastName: "Annandale"},
		{Email: "pereira.p@wso2.com", FirstName: "Pia", LastName: "Pereira"},
		{Email: "me@wso2.com", FirstName: "Me", LastName: "Myself"},
	}
}

func emails(ps []Person) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Email
	}
	return out
}

func sameList(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// A match is a prefix of the first name, the last name, the full name or the email, in any case; the
// answer is sorted by name, holds lower-case emails, and leaves out the caller.
func TestDirectorySearch(t *testing.T) {
	d := newDirectory(&fakeLister{people: staff()}, time.Hour, time.Second)
	cases := []struct {
		name, q, exclude string
		want             []string
	}{
		{"first name prefix", "ann", "", []string{"anna.perera@wso2.com", "annie.silva@wso2.com", "sam.annandale@wso2.com"}},
		{"upper case query", "ANNA", "", []string{"anna.perera@wso2.com", "sam.annandale@wso2.com"}},
		{"padded query", "  annie  ", "", []string{"annie.silva@wso2.com"}},
		{"last name prefix", "per", "", []string{"anna.perera@wso2.com", "pereira.p@wso2.com"}},
		{"full name prefix", "anna per", "", []string{"anna.perera@wso2.com"}},
		{"email prefix", "joanna.f", "", []string{"joanna.fernando@wso2.com"}},
		{"email prefix, other case", "ZED.AN", "", []string{"zed.anders@wso2.com"}},
		{"the middle of a name is not a prefix", "nna", "", nil},
		{"the caller is left out", "ann", "ANNA.perera@wso2.com", []string{"annie.silva@wso2.com", "sam.annandale@wso2.com"}},
		{"the caller is trimmed", "ann", " anna.perera@wso2.com ", []string{"annie.silva@wso2.com", "sam.annandale@wso2.com"}},
		{"no match", "xyz", "", nil},
	}
	for _, tc := range cases {
		got, err := d.Search(context.Background(), tc.q, tc.exclude, 10)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got == nil {
			t.Errorf("%s: nil, want an empty slice for the JSON array", tc.name)
		}
		if !sameList(emails(got), tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, emails(got), tc.want)
		}
	}
}

// Sorted by name, not by how the query matched: a last-name match sits among first-name matches by name.
func TestDirectorySearchSortsByName(t *testing.T) {
	d := newDirectory(&fakeLister{people: []Person{
		{Email: "z@wso2.com", FirstName: "Zoe", LastName: "Sam"},
		{Email: "b@wso2.com", FirstName: "sam", LastName: "Bee"},
		{Email: "a@wso2.com", FirstName: "Sam", LastName: "Ant"},
		{Email: "c@wso2.com", FirstName: "Sam", LastName: "ant"},
		{Email: "m@wso2.com", FirstName: "Mia", LastName: "Samuel"},
	}}, time.Hour, time.Second)
	got, err := d.Search(context.Background(), "sam", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	// By first name, then last name, ignoring case; the email breaks a tie.
	if want := []string{"m@wso2.com", "a@wso2.com", "c@wso2.com", "b@wso2.com", "z@wso2.com"}; !sameList(emails(got), want) {
		t.Fatalf("got %v, want %v", emails(got), want)
	}
	if got[1].FirstName != "Sam" || got[1].LastName != "Ant" || got[3].FirstName != "sam" {
		t.Fatalf("names changed: %+v", got)
	}
}

func TestDirectorySearchCapsResults(t *testing.T) {
	var many []Person
	for i := 29; i >= 0; i-- {
		many = append(many, Person{Email: fmt.Sprintf("Test%02d@wso2.com", i), FirstName: "Test", LastName: fmt.Sprintf("N%02d", i)})
	}
	d := newDirectory(&fakeLister{people: many}, time.Hour, time.Second)
	for limit, want := range map[int]int{10: 10, 3: 3, 0: 10, -1: 10, 50: 10} {
		got, err := d.Search(context.Background(), "test", "", limit)
		if err != nil || len(got) != want {
			t.Fatalf("limit %d: %d results, %v; want %d", limit, len(got), err, want)
		}
	}
	got, _ := d.Search(context.Background(), "test", "", 10)
	if got[0].Email != "test00@wso2.com" || got[9].Email != "test09@wso2.com" {
		t.Fatalf("the first ten by name are not returned: %v", emails(got))
	}
}

// A short query never reaches HR and never lists anyone.
func TestDirectorySearchNeedsMinimumLength(t *testing.T) {
	src := &fakeLister{people: staff()}
	d := newDirectory(src, time.Hour, time.Second)
	for _, q := range []string{"", "  ", "an", " an ", "éà"} {
		got, err := d.Search(context.Background(), q, "", 10)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("Search(%q) = %v, %v; want an empty slice", q, got, err)
		}
	}
	if src.count() != 0 {
		t.Fatalf("a short query loaded the directory %d times", src.count())
	}
	// Three characters, not three bytes.
	if _, err := d.Search(context.Background(), "éàü", "", 10); err != nil || src.count() != 1 {
		t.Fatalf("a 3-character query did not search: %v, %d", err, src.count())
	}
}

func TestDirectoryFind(t *testing.T) {
	src := &fakeLister{people: staff()}
	d := newDirectory(src, time.Hour, time.Second)
	p, err := d.Find(context.Background(), "  ANNA.Perera@WSO2.com ")
	if err != nil || p == nil || *p != (Person{Email: "anna.perera@wso2.com", FirstName: "Anna", LastName: "Perera"}) {
		t.Fatalf("Find = %+v, %v", p, err)
	}
	for _, email := range []string{"ghost@wso2.com", "anna.perera@wso2.com.evil.io", "anna.perera"} {
		if p, err := d.Find(context.Background(), email); err != nil || p != nil {
			t.Errorf("Find(%q) = %+v, %v; want nil, nil", email, p, err)
		}
	}
	calls := src.count()
	if p, err := d.Find(context.Background(), "  "); err != nil || p != nil || src.count() != calls {
		t.Errorf("a blank email = %+v, %v, %d loads", p, err, src.count()-calls)
	}
}

func TestDirectoryFindColdDown(t *testing.T) {
	d := newDirectory(&fakeLister{err: errors.New("down")}, time.Hour, time.Second)
	if p, err := d.Find(context.Background(), "a@wso2.com"); p != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Find with HR down = %+v, %v", p, err)
	}
}

func TestDirectoryCachesForTheTTL(t *testing.T) {
	src := &fakeLister{people: staff()}
	d := newDirectory(src, time.Hour, time.Second)
	now := time.Unix(1_800_000_000, 0)
	d.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := d.Search(context.Background(), "anna", "", 10); err != nil {
			t.Fatal(err)
		}
	}
	if src.count() != 1 {
		t.Fatalf("loaded %d times, want 1", src.count())
	}
	now = now.Add(time.Hour - time.Second)
	_, _ = d.Search(context.Background(), "anna", "", 10)
	if src.count() != 1 {
		t.Fatalf("reloaded %d times before the TTL ran out", src.count())
	}
	src.set(append(staff(), Person{Email: "anna.new@wso2.com", FirstName: "Anna", LastName: "New"}), nil)
	now = now.Add(2 * time.Second)
	got, err := d.Search(context.Background(), "anna", "", 10)
	if err != nil || src.count() != 2 || len(got) != 3 {
		t.Fatalf("after the TTL: %d loads, %v, %v", src.count(), emails(got), err)
	}
}

// HR returning nobody is a valid answer and is kept for the TTL like any other.
func TestDirectoryCachesAnEmptyList(t *testing.T) {
	src := &fakeLister{}
	d := newDirectory(src, time.Hour, time.Second)
	for i := 0; i < 3; i++ {
		got, err := d.Search(context.Background(), "anna", "", 10)
		if err != nil || len(got) != 0 {
			t.Fatalf("Search = %v, %v", got, err)
		}
	}
	if src.count() != 1 {
		t.Fatalf("an empty list was loaded %d times", src.count())
	}
}

// Concurrent searches on an empty cache share one load.
func TestDirectorySharesOneLoad(t *testing.T) {
	src := &blockingLister{started: make(chan struct{}, 20), release: make(chan struct{}), people: staff()}
	d := newDirectory(src, time.Hour, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := d.Search(context.Background(), "joanna", "", 10); err != nil || len(got) != 1 {
				t.Errorf("Search = %v, %v", got, err)
			}
		}()
	}
	<-src.started
	time.Sleep(30 * time.Millisecond) // let the other nine reach the load
	close(src.release)
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("ten searches loaded the directory %d times", n)
	}
}

// blockingLister holds Employees until release is closed, and records the context it ran under.
type blockingLister struct {
	started chan struct{}
	release chan struct{}
	people  []Person
	calls   atomic.Int32

	mu      sync.Mutex
	ctx     context.Context
	ctxErr  error // the context's error once the load was released
	hasDead bool
}

func (b *blockingLister) Employees(ctx context.Context) ([]Person, error) {
	b.calls.Add(1)
	b.started <- struct{}{}
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ctx, b.ctxErr = ctx, ctx.Err()
	_, b.hasDead = ctx.Deadline()
	return b.people, ctx.Err()
}

// One request that goes away mid-load must not fail the load for the others: the shared load runs under a
// context no caller can cancel, and every caller still leaves early when its own context ends.
func TestDirectoryFirstCallerCancelled(t *testing.T) {
	src := &blockingLister{started: make(chan struct{}, 4), release: make(chan struct{}), people: staff()}
	d := newDirectory(src, time.Hour, time.Minute)

	first, cancel := context.WithCancel(reqctx.WithCorrelationID(context.Background(), "cid-1"))
	firstDone := make(chan error, 1)
	go func() {
		_, err := d.Search(first, "joanna", "", 10)
		firstDone <- err
	}()
	<-src.started

	secondDone := make(chan []Person, 1)
	secondErr := make(chan error, 1)
	go func() {
		got, err := d.Search(context.Background(), "joanna", "", 10)
		secondDone <- got
		secondErr <- err
	}()
	time.Sleep(30 * time.Millisecond) // the second caller joins the load that is running

	cancel()
	select {
	case err := <-firstDone:
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that went away got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a caller whose context ended kept waiting for the load")
	}

	close(src.release)
	select {
	case got := <-secondDone:
		if err := <-secondErr; err != nil || len(got) != 1 {
			t.Fatalf("the second caller got %v, %v", got, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second caller never got an answer")
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("the load ran %d times, want 1", n)
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.ctxErr != nil {
		t.Fatalf("the shared load saw its context end: %v", src.ctxErr)
	}
	if !src.hasDead {
		t.Error("the shared load has no timeout")
	}
	if reqctx.CorrelationID(src.ctx) != "cid-1" {
		t.Error("the shared load lost the first caller's correlation id")
	}
	// The load finished, so the next search is served from the copy it stored.
	if _, err := d.Search(context.Background(), "joanna", "", 10); err != nil || src.calls.Load() != 1 {
		t.Fatalf("the copy was not kept: %v, %d loads", err, src.calls.Load())
	}
}

// With the copy past its TTL and HR failing, the old copy answers, and HR is left alone for a minute.
func TestDirectoryStaleOnError(t *testing.T) {
	src := &fakeLister{people: staff()}
	d := newDirectory(src, time.Hour, time.Second)
	now := time.Unix(1_800_000_000, 0)
	d.now = func() time.Time { return now }
	if _, err := d.Search(context.Background(), "anna.p", "", 10); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Hour + time.Second)
	src.set(nil, errors.New("hr down"))
	for i := 0; i < 3; i++ {
		got, err := d.Search(context.Background(), "anna.p", "", 10)
		if err != nil || !sameList(emails(got), []string{"anna.perera@wso2.com"}) {
			t.Fatalf("search %d during the outage = %v, %v; want the old copy", i, emails(got), err)
		}
	}
	if src.count() != 2 {
		t.Fatalf("HR was called %d times, want 2 (the first load and one failed refresh)", src.count())
	}
	if p, err := d.Find(context.Background(), "anna.perera@wso2.com"); err != nil || p == nil {
		t.Fatalf("Find during the outage = %+v, %v", p, err)
	}

	// After the pause HR is tried again, and a good answer replaces the old copy.
	now = now.Add(retryAfterFailure + time.Second)
	src.set([]Person{{Email: "new@wso2.com", FirstName: "Newer", LastName: "Person"}}, nil)
	got, err := d.Search(context.Background(), "newer", "", 10)
	if err != nil || !sameList(emails(got), []string{"new@wso2.com"}) || src.count() != 3 {
		t.Fatalf("after the outage = %v, %v, %d calls", emails(got), err, src.count())
	}
	// The recovery restarted the TTL.
	now = now.Add(time.Hour - time.Second)
	_, _ = d.Search(context.Background(), "newer", "", 10)
	if src.count() != 3 {
		t.Fatalf("reloaded inside the new TTL: %d calls", src.count())
	}
}

// Nothing to serve and HR down is ErrUnavailable; HR is left alone for a minute, then tried again.
func TestDirectoryColdDown(t *testing.T) {
	src := &fakeLister{err: errors.New("hr down")}
	d := newDirectory(src, time.Hour, time.Second)
	now := time.Unix(1_800_000_000, 0)
	d.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		got, err := d.Search(context.Background(), "anna", "", 10)
		if !errors.Is(err, ErrUnavailable) || got != nil {
			t.Fatalf("search %d with no copy = %v, %v; want ErrUnavailable", i, got, err)
		}
	}
	if src.count() != 1 {
		t.Fatalf("HR was called %d times in the pause, want 1", src.count())
	}

	now = now.Add(retryAfterFailure + time.Second)
	src.set(staff(), nil)
	got, err := d.Search(context.Background(), "anna.p", "", 10)
	if err != nil || len(got) != 1 || src.count() != 2 {
		t.Fatalf("after HR came back = %v, %v, %d calls", emails(got), err, src.count())
	}
}

// An error that echoes an address (a GraphQL message, an error page) never reaches the log, and the
// answer keeps the status for LogSafe.
func TestDirectoryFailureLogsNoUpstreamBody(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	leak := fmt.Errorf("hr: employees: %w", apierror.New(http.StatusBadGateway, []byte(`{"errors":[{"message":"bad row bob@wso2.com"}]}`)))
	d := newDirectory(&fakeLister{err: leak}, time.Hour, time.Second)
	_, err := d.Search(context.Background(), "anna", "", 10)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if got := apierror.LogSafe(err); got != "upstream returned 502" {
		t.Errorf("LogSafe = %q", got)
	}
	if out := buf.String(); strings.Contains(out, "bob@wso2.com") || !strings.Contains(out, "502") {
		t.Errorf("log = %s", out)
	}
}
