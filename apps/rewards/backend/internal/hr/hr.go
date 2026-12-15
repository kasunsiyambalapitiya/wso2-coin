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

// Package hr reads the HR Entity GraphQL service. Rewards asks for the
// employee status (who may claim), the lead's email (who approves a Lead
// claim) and the House. Results are cached per email. The list of active
// employees behind the organizer search is kept by Directory.
package hr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/sync/singleflight"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

var tokenFetchTimeout = 10 * time.Second

// defaultTimeout bounds one HR call, and a shared fetch behind a cache, when nothing else says.
const defaultTimeout = 25 * time.Second

// Config holds the GraphQL endpoint and its OAuth2 app.
type Config struct {
	BaseURL      string // the GraphQL endpoint itself
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	Timeout      time.Duration
}

// Employee is the part of the HR record Rewards uses. A null ManagerEmail,
// HouseID or House in HR decodes to its zero value (HouseID to nil): a gap in
// the record is not an error.
type Employee struct {
	WorkEmail      string `json:"workEmail"`
	FirstName      string `json:"firstName"`
	LastName       string `json:"lastName"`
	EmployeeStatus string `json:"employeeStatus"`
	ManagerEmail   string `json:"managerEmail"`
	HouseID        *int   `json:"houseId"`
	House          string `json:"house"`
}

// CanClaim reports whether the HR status allows sending a claim.
func CanClaim(e *Employee) bool {
	if e == nil {
		return false
	}
	s := strings.TrimSpace(e.EmployeeStatus)
	return strings.EqualFold(s, "Active") || strings.EqualFold(s, "Marked leaver")
}

// Client calls the HR Entity GraphQL service.
type Client struct {
	http    *http.Client
	baseURL string
	timeout time.Duration
}

// NewClient builds the client. It never contacts anything when built.
func NewClient(cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// The token is fetched on the call's own context and inside the call's timeout (httpsec.NewBearerClient), and
	// neither call follows a redirect: the token call would carry the client credentials to another origin and the
	// service call the bearer.
	hc := httpsec.NewBearerClient(clientcredentials.Config{
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, TokenURL: cfg.TokenURL, Scopes: cfg.Scopes,
	}, timeout, tokenFetchTimeout)
	return &Client{http: hc, baseURL: cfg.BaseURL, timeout: timeout}
}

// Timeout is how long one call to HR may take.
func (c *Client) Timeout() time.Duration { return c.timeout }

const employeeQuery = `query employee($email: String!) {
  employee(email: $email) { workEmail firstName lastName employeeStatus managerEmail houseId house } }`

// GetEmployee returns the employee with this work email, or (nil, nil) when
// none matches.
func (c *Client) GetEmployee(ctx context.Context, email string) (*Employee, error) {
	data, err := doGraphQL[struct {
		Employee *Employee `json:"employee"`
	}](ctx, c.http, c.baseURL, employeeQuery, map[string]any{"email": email}, "hr: employee")
	if err != nil {
		return nil, err
	}
	return data.Employee, nil
}

// Health sends a trivial query. It is used by /health/dependencies only.
func (c *Client) Health(ctx context.Context) error {
	_, err := doGraphQL[map[string]any](ctx, c.http, c.baseURL, `query { __typename }`, nil, "hr: health")
	return err
}

type graphqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphqlEnvelope[T any] struct {
	Data   T `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// doGraphQL posts one query. A non-2xx, or a 200 that carries errors[],
// becomes an *apierror.Error (502 for errors[]).
func doGraphQL[T any](ctx context.Context, hc *http.Client, endpoint, query string, vars map[string]any, label string) (T, error) {
	var zero T
	body, err := json.Marshal(graphqlRequest{Query: query, Variables: vars})
	if err != nil {
		return zero, fmt.Errorf("%s: encode request: %w", label, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return zero, fmt.Errorf("%s: build request: %w", label, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if id := reqctx.CorrelationID(ctx); id != "" {
		req.Header.Set("X-Correlation-ID", id)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return zero, fmt.Errorf("%s: %w", label, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return zero, fmt.Errorf("%s: read response: %w", label, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, apierror.New(resp.StatusCode, raw)
	}
	var env graphqlEnvelope[T]
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, fmt.Errorf("%s: decode response: %w", label, err)
	}
	if len(env.Errors) > 0 {
		return zero, &apierror.Error{StatusCode: http.StatusBadGateway, Body: env.Errors[0].Message}
	}
	return env.Data, nil
}

// Fetcher is what Cache wraps (the Client, or a fake in tests).
type Fetcher interface {
	GetEmployee(ctx context.Context, email string) (*Employee, error)
}

// timeouter is the optional second method of a Fetcher: how long one call may take. The Client has it. A
// wrapper around the Client (a metrics or retry decorator, say) must forward it, or the Cache falls back to
// defaultTimeout.
type timeouter interface{ Timeout() time.Duration }

var _ timeouter = (*Client)(nil)

// fetchTimeout is how long a shared fetch may run: the fetcher's own timeout when it has one (the Client),
// else defaultTimeout.
func fetchTimeout(f Fetcher) time.Duration {
	if t, ok := f.(timeouter); ok && t.Timeout() > 0 {
		return t.Timeout()
	}
	return defaultTimeout
}

// Cache keeps HR answers for ttl, keyed by lower-cased email. Concurrent
// misses for one email share one upstream call, which runs under its own
// context with a timeout so that no caller's cancellation fails it for the
// others. Errors are not cached.
type Cache struct {
	fetch   Fetcher
	ttl     time.Duration
	timeout time.Duration
	now     func() time.Time
	sf      singleflight.Group

	mu      sync.Mutex
	entries map[string]cacheEntry
}

type cacheEntry struct {
	emp     *Employee
	expires time.Time
}

// NewCache wraps f with a ttl cache.
func NewCache(f Fetcher, ttl time.Duration) *Cache {
	return &Cache{fetch: f, ttl: ttl, timeout: fetchTimeout(f), now: time.Now, entries: map[string]cacheEntry{}}
}

// Lookup returns the employee for email, or (nil, nil) when HR has none. A caller whose ctx ends returns
// at once with ctx's error; the shared fetch carries on for the callers still waiting.
func (c *Cache) Lookup(ctx context.Context, email string) (*Employee, error) {
	key := strings.ToLower(strings.TrimSpace(email))
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && c.now().Before(e.expires) {
		c.mu.Unlock()
		return e.emp, nil
	}
	c.mu.Unlock()
	return c.shared(ctx, key)
}

// Refresh asks HR for email now, whatever the cache holds, and keeps the answer, so later Lookups see it; (nil, nil)
// when HR has none. It is for a decision that must not rest on an answer up to the ttl old (an approval, which pays
// the claimant). It takes the path of a Lookup that misses: it joins a fetch for email already running (which asked HR
// at most the fetch timeout ago) rather than start a second one. An error is returned and not kept: what the cache
// held for email stays as it was. A caller whose ctx ends returns at once with ctx's error, as from Lookup.
func (c *Cache) Refresh(ctx context.Context, email string) (*Employee, error) {
	return c.shared(ctx, strings.ToLower(strings.TrimSpace(email)))
}

// shared waits for the one fetch of key (fetchAndStore) that every caller who needs HR's answer joins, or for ctx
// to end.
func (c *Cache) shared(ctx context.Context, key string) (*Employee, error) {
	ch := c.sf.DoChan(key, func() (any, error) { return c.fetchAndStore(ctx, key) })
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		emp, _ := r.Val.(*Employee)
		return emp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchAndStore asks HR for key and keeps a good answer. It keeps the values of ctx (the correlation id)
// but not its cancellation: the first caller to miss does not decide whether the others get an answer.
func (c *Cache) fetchAndStore(ctx context.Context, key string) (*Employee, error) {
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	defer cancel()
	emp, err := c.fetch.GetEmployee(fetchCtx, key)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = cacheEntry{emp: emp, expires: c.now().Add(c.ttl)}
	if len(c.entries) > 10000 {
		for k, e := range c.entries {
			if !c.now().Before(e.expires) {
				delete(c.entries, k)
			}
		}
	}
	return emp, nil
}
