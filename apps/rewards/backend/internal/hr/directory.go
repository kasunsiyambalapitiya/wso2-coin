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
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
)

// ErrUnavailable means the employee directory could not be read and there is no earlier copy to serve.
var ErrUnavailable = errors.New("hr: employee directory unavailable")

const (
	// MinQueryLength is the shortest search text that returns anyone, so the directory cannot be listed a
	// letter at a time.
	MinQueryLength = 3
	// MaxResults caps how many people one search returns.
	MaxResults = 10

	// pageSize is how many employees one query asks for.
	pageSize = 500
	// maxPages bounds the paging loop if HR keeps returning rows.
	maxPages = 200
	// retryAfterFailure is how long HR is left alone after a failed load, so an outage does not turn every
	// keystroke into an upstream call.
	retryAfterFailure = time.Minute
)

// Person is one active employee as the organizer search shows them.
type Person struct {
	Email     string
	FirstName string
	LastName  string
}

const employeesQuery = `query employees($filter: EmployeeFilter, $limit: Int, $offset: Int) {
  employees(filter: $filter, limit: $limit, offset: $offset) { workEmail firstName lastName } }`

// Employees returns every active employee, reading the list page by page. The end is an empty page from HR,
// not a page without usable people: a page of rows with no work email does not stop the paging. A row with no
// work email is left out. The answer is never nil.
func (c *Client) Employees(ctx context.Context) ([]Person, error) {
	all := []Person{}
	for page := 0; page < maxPages; page++ {
		people, rows, err := c.employeesPage(ctx, page*pageSize)
		if err != nil {
			return nil, err
		}
		if rows == 0 {
			return all, nil
		}
		all = append(all, people...)
	}
	return nil, fmt.Errorf("hr: employees: the list did not end after %d pages", maxPages)
}

// employeesPage reads one page of active employees. It returns the usable people and how many rows HR sent.
func (c *Client) employeesPage(ctx context.Context, offset int) ([]Person, int, error) {
	vars := map[string]any{
		"filter": map[string]any{"employeeStatus": []string{"Active"}},
		"limit":  pageSize,
		"offset": offset,
	}
	data, err := doGraphQL[struct {
		Employees *[]struct {
			WorkEmail string `json:"workEmail"`
			FirstName string `json:"firstName"`
			LastName  string `json:"lastName"`
		} `json:"employees"`
	}](ctx, c.http, c.baseURL, employeesQuery, vars, "hr: employees")
	if err != nil {
		return nil, 0, err
	}
	if data.Employees == nil {
		// A page without the field is a broken answer, not the end of the list.
		return nil, 0, errors.New("hr: employees: response had no data.employees")
	}
	rows := *data.Employees
	people := make([]Person, 0, len(rows))
	for _, r := range rows {
		email := strings.TrimSpace(r.WorkEmail)
		if email == "" {
			continue
		}
		people = append(people, Person{Email: email, FirstName: r.FirstName, LastName: r.LastName})
	}
	return people, len(rows), nil
}

// lister is what Directory loads from (the Client, or a fake in tests).
type lister interface {
	Employees(ctx context.Context) ([]Person, error)
}

// entry is a person with the lower-case keys a search matches on.
type entry struct {
	person Person // the email lower-cased
	first  string
	last   string
	full   string // "first last"
}

// Directory answers the organizer search from a copy of the active-employee list, loaded once per ttl.
// Concurrent loads share one call to HR. When HR fails, the old copy keeps being served and HR is left alone
// for a minute; with no copy at all, a search gets ErrUnavailable.
type Directory struct {
	src     lister
	ttl     time.Duration
	timeout time.Duration
	now     func() time.Time
	sf      singleflight.Group

	mu        sync.Mutex
	loaded    bool
	entries   []entry // sorted by name; never changed once stored
	fetchedAt time.Time
	failedAt  time.Time
}

// NewDirectory builds a Directory over c. Nothing is loaded until the first search.
func NewDirectory(c *Client, ttl time.Duration) *Directory {
	return newDirectory(c, ttl, c.Timeout())
}

// newDirectory is NewDirectory for any source. timeout bounds one shared load.
func newDirectory(src lister, ttl, timeout time.Duration) *Directory {
	return &Directory{src: src, ttl: ttl, timeout: timeout, now: time.Now}
}

// Search returns up to limit people (at most MaxResults) whose first name, last name, full name ("first
// last") or email starts with q, in any case, sorted by name, without excludeEmail (the caller). A q shorter
// than MinQueryLength returns nobody and does not load the directory. Emails come back lower-cased.
func (d *Directory) Search(ctx context.Context, q, excludeEmail string, limit int) ([]Person, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if utf8.RuneCountInString(q) < MinQueryLength {
		return []Person{}, nil
	}
	if limit < 1 || limit > MaxResults {
		limit = MaxResults
	}
	entries, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	exclude := strings.ToLower(strings.TrimSpace(excludeEmail))
	out := make([]Person, 0, limit)
	for _, e := range entries {
		if e.person.Email == exclude {
			continue
		}
		if strings.HasPrefix(e.first, q) || strings.HasPrefix(e.last, q) ||
			strings.HasPrefix(e.full, q) || strings.HasPrefix(e.person.Email, q) {
			out = append(out, e.person)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// Find returns the active employee with this work email (any case), or (nil, nil) when there is none. It reads
// the same copy as Search, which can be up to the ttl old (HR_DIRECTORY_TTL), and older while HR is down: someone
// who left since the last load is still found, and someone who joined since is not found yet.
func (d *Directory) Find(ctx context.Context, email string) (*Person, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, nil
	}
	entries, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.person.Email == email {
			p := e.person
			return &p, nil
		}
	}
	return nil, nil
}

// list returns the copy to search. A missing or old copy is reloaded by one load shared by every caller. That
// load runs under its own context with a timeout, so a caller who disconnects cannot fail it for the others;
// each caller still returns as soon as its own context ends.
func (d *Directory) list(ctx context.Context) ([]entry, error) {
	if entries, ok, err := d.cached(); ok {
		return entries, err
	}
	ch := d.sf.DoChan("directory", func() (any, error) { return d.load(ctx) })
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		entries, _ := r.Val.([]entry)
		return entries, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

// cached says whether HR need not be called now (ok), with what to answer: the copy while it is fresh, the
// old copy for a minute after a failed load, or ErrUnavailable for that minute when there is no copy.
func (d *Directory) cached() (entries []entry, ok bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	switch {
	case d.loaded && now.Sub(d.fetchedAt) < d.ttl:
		return d.entries, true, nil
	case !d.failedAt.IsZero() && now.Sub(d.failedAt) < retryAfterFailure:
		if d.loaded {
			return d.entries, true, nil
		}
		return nil, true, ErrUnavailable
	}
	return nil, false, nil
}

// load reads the directory from HR and keeps it. It runs once for all the callers waiting in list.
func (d *Directory) load(ctx context.Context) ([]entry, error) {
	// A load that ended just before this one started has already refreshed the copy.
	if entries, ok, err := d.cached(); ok {
		return entries, err
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.timeout)
	defer cancel()
	people, err := d.src.Employees(fetchCtx)

	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if err != nil {
		d.failedAt = now
		slog.WarnContext(fetchCtx, "employee directory load failed", "err", apierror.LogSafe(err), "oldCopy", d.loaded)
		if d.loaded {
			return d.entries, nil
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	d.entries, d.loaded, d.fetchedAt, d.failedAt = index(people), true, now, time.Time{}
	return d.entries, nil
}

// index builds the search entries, sorted by name (first name, then last name, ignoring case; the email
// breaks a tie). A person with no email is left out.
func index(people []Person) []entry {
	entries := make([]entry, 0, len(people))
	for _, p := range people {
		email := strings.ToLower(strings.TrimSpace(p.Email))
		if email == "" {
			continue
		}
		p = Person{Email: email, FirstName: strings.TrimSpace(p.FirstName), LastName: strings.TrimSpace(p.LastName)}
		first, last := strings.ToLower(p.FirstName), strings.ToLower(p.LastName)
		entries = append(entries, entry{person: p, first: first, last: last, full: strings.TrimSpace(first + " " + last)})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.first != b.first {
			return a.first < b.first
		}
		if a.last != b.last {
			return a.last < b.last
		}
		return a.person.Email < b.person.Email
	})
	return entries
}
