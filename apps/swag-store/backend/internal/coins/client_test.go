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

package coins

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
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/reqctx"
)

type recorded struct {
	method, path, auth, user, correlation string
	body                                  string
}

type fakeTS struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []recorded
	// handle answers non-token requests.
	handle func(w http.ResponseWriter, r *http.Request, body string)
}

func newFakeTS(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body string)) *fakeTS {
	t.Helper()
	f := &fakeTS{handle: handle}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"),
			r.Header.Get("X-User-Assertion"), r.Header.Get("X-Correlation-ID"), string(b)})
		f.mu.Unlock()
		f.handle(w, r, string(b))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTS) client() *Client {
	return NewClient(Config{BaseURL: f.srv.URL + "/", TokenURL: f.srv.URL + "/token", ClientID: "c", ClientSecret: "s", Timeout: 5 * time.Second})
}

func (f *fakeTS) last() recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func userCtx() context.Context {
	ctx := reqctx.WithUserAssertion(context.Background(), "user-jwt")
	return reqctx.WithCorrelationID(ctx, "cid-1")
}

func TestWalletsForwardsAssertionAndSortsDefaultFirst(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		_, _ = io.WriteString(w, `[{"walletAddress":"0xb","balance":"12.5","defaultWallet":false},{"walletAddress":"0xa","balance":"202.50","defaultWallet":true}]`)
	})
	ws, err := f.client().Wallets(userCtx())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[0].Address != "0xa" || !ws[0].Default || ws[0].BalanceText != "202.50" {
		t.Fatalf("wallets = %+v", ws)
	}
	if ws[0].Balance.Cmp(mustRat("202.5")) != 0 {
		t.Fatalf("balance = %v", ws[0].Balance)
	}
	got := f.last()
	if got.method != http.MethodGet || got.path != "/wallets/me" || got.auth != "Bearer svc-token" ||
		got.user != "user-jwt" || got.correlation != "cid-1" {
		t.Fatalf("request = %+v", got)
	}
}

func TestUserCallsNeedAnAssertion(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) { t.Error("upstream called") })
	if _, err := f.client().Wallets(context.Background()); err == nil {
		t.Fatal("no error without an assertion")
	}
	if _, err := f.client().Pay(context.Background(), PayRequest{}); err == nil {
		t.Fatal("no error without an assertion")
	}
}

func TestPayCreatedAndReplay(t *testing.T) {
	status := http.StatusCreated
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"reference":"swag:ord:1","fromAddress":"0xu","toAddress":"0xt","amount":"180"}`)
	})
	req := PayRequest{FromAddress: "0xu", ToAddress: "0xt", Amount: "180", Reference: "swag:ord:1", Source: "SWAG_STORE"}
	p, err := f.client().Pay(userCtx(), req)
	if err != nil {
		t.Fatal(err)
	}
	if p.Replayed || p.ToAddress != "0xt" || p.Amount != "180" || p.Reference != "swag:ord:1" {
		t.Fatalf("payment = %+v", p)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(f.last().body), &sent); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"fromAddress": "0xu", "toAddress": "0xt", "amount": "180", "reference": "swag:ord:1", "source": "SWAG_STORE"}
	for k, v := range want {
		if sent[k] != v {
			t.Fatalf("body %s = %q, want %q (%s)", k, sent[k], v, f.last().body)
		}
	}
	if len(sent) != len(want) || f.last().user != "user-jwt" || f.last().path != "/payments" {
		t.Fatalf("request = %+v", f.last())
	}

	status = http.StatusOK
	p, err = f.client().Pay(userCtx(), req)
	if err != nil || !p.Replayed {
		t.Fatalf("replay = %+v, %v", p, err)
	}
}

func TestPayErrorsKeepStatus(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"Forbidden."}`)
	})
	_, err := f.client().Pay(userCtx(), PayRequest{})
	if apierror.Status(err) != http.StatusForbidden {
		t.Fatalf("err = %v", err)
	}
}

func TestInsufficientFundsMatcher(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&apierror.Error{StatusCode: 400, Body: `{"message":"Insufficient funds."}`}, true},
		{&apierror.Error{StatusCode: 400, Body: `{"message":"insufficient FUNDS"}`}, true},
		{&apierror.Error{StatusCode: 400, Body: `{"message":"Invalid amount."}`}, false},
		{&apierror.Error{StatusCode: 409, Body: `{"message":"Insufficient funds."}`}, false},
		{&apierror.Error{StatusCode: 400, Body: `not json insufficient funds`}, false},
		{errors.New("insufficient funds"), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := IsInsufficientFunds(tc.err); got != tc.want {
			t.Errorf("IsInsufficientFunds(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestTransactionEscapesAndHandles404(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.Contains(r.URL.EscapedPath(), "missing") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not found."}`)
			return
		}
		_, _ = io.WriteString(w, `{"reference":"swag:ord:a/b","fromAddress":"0xu","toAddress":"0xt","amount":"90","timestamp":"2026-11-11T05:00:00Z"}`)
	})
	tx, err := f.client().Transaction(context.Background(), "swag:ord:a/b")
	if err != nil || tx == nil || tx.Amount != "90" {
		t.Fatalf("tx = %+v, %v", tx, err)
	}
	if got := f.last().path; got != "/transactions/swag:ord:a%2Fb" {
		t.Fatalf("path = %s", got)
	}
	if f.last().user != "" {
		t.Fatal("service call forwarded a user assertion")
	}
	tx, err = f.client().Transaction(context.Background(), "missing")
	if err != nil || tx != nil {
		t.Fatalf("404 = %+v, %v", tx, err)
	}
}

func TestSearchAndTreasury(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, body string) {
		switch r.URL.Path {
		case "/transactions/search":
			_, _ = io.WriteString(w, `{"transactions":[{"reference":"swag:ord:1","toAddress":"0xt","amount":"40"}],"total":1,"limit":100,"offset":0}`)
		case "/wallets/master/balance":
			_, _ = io.WriteString(w, `{"walletAddress":"0xt","balance":"1000"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	c := f.client()
	page, err := c.Search(context.Background(), SearchFilter{ToAddresses: []string{"0xt"}, DateFrom: "2026-11-10T00:00:00Z", Limit: 100})
	if err != nil || page.Total != 1 || page.Transactions[0].Reference != "swag:ord:1" {
		t.Fatalf("page = %+v, %v", page, err)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(f.last().body), &sent)
	if sent["toAddresses"].([]any)[0] != "0xt" || sent["dateFrom"] != "2026-11-10T00:00:00Z" {
		t.Fatalf("search body = %s", f.last().body)
	}
	addr, err := c.Treasury(context.Background())
	if err != nil || addr != "0xt" {
		t.Fatalf("treasury = %q, %v", addr, err)
	}
}

func TestPayHasItsOwnDeadline(t *testing.T) {
	old := PayTimeout
	PayTimeout = 50 * time.Millisecond
	defer func() { PayTimeout = old }()
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	start := time.Now()
	_, err := f.client().Pay(userCtx(), PayRequest{})
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("pay did not time out quickly: %v after %v", err, time.Since(start))
	}
	if apierror.Status(err) != 0 {
		t.Fatalf("a timeout must not look like an upstream status: %v", err)
	}
}

// A redirect would carry X-User-Assertion and the service bearer to another origin, so the client stops at
// the 3xx. It then takes the ordinary non-2xx path, like any other refusal.
func TestServiceRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("redirect followed to %s with user=%q auth=%q", r.URL.Path, r.Header.Get("X-User-Assertion"), r.Header.Get("Authorization"))
	}))
	defer other.Close()
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	})
	_, err := f.client().Wallets(userCtx())
	if err == nil {
		t.Fatal("a redirect answer was accepted")
	}
	if got := apierror.Status(err); got != http.StatusFound {
		t.Fatalf("status = %d (%v), want 302 through the non-2xx path", got, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect target was hit %d times", hits.Load())
	}
}

// A token endpoint that redirects would carry the client credentials on (307 resends the POST body).
func TestTokenEndpointRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
	}))
	defer other.Close()
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer tokens.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the service was called without a token")
	}))
	defer ts.Close()

	c := NewClient(Config{BaseURL: ts.URL, TokenURL: tokens.URL + "/token", ClientID: "c", ClientSecret: "s", Timeout: 5 * time.Second})
	if _, err := c.Wallets(userCtx()); err == nil {
		t.Fatal("a redirecting token endpoint was accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("the token redirect target was hit %d times", hits.Load())
	}
}

// A zero or negative Timeout falls back to the 25 s default (a negative one would otherwise mean no timeout).
func TestNewClientDefaultTimeout(t *testing.T) {
	for _, in := range []time.Duration{0, -time.Second} {
		if got := NewClient(Config{Timeout: in}).http.Timeout; got != 25*time.Second {
			t.Errorf("Timeout %v: client timeout = %v, want 25s", in, got)
		}
	}
	if got := NewClient(Config{Timeout: 7 * time.Second}).http.Timeout; got != 7*time.Second {
		t.Errorf("configured client timeout = %v, want 7s", got)
	}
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

// The token is fetched on the call's context: a call that is cancelled (a request that went away, a job run at a
// shutdown) stops waiting for a stalled token endpoint at once, where the token source's own context (Background)
// kept it waiting for the token call's whole timeout. transaction-service is never called without a token.
func TestCoinsTokenFetchStopsWhenTheCallIsCancelled(t *testing.T) {
	tokenURL, calls := hangingTokenEndpoint(t)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("transaction-service was called without a token")
	}))
	defer svc.Close()
	c := NewClient(Config{BaseURL: svc.URL, TokenURL: tokenURL, ClientID: "c", ClientSecret: "s", Timeout: time.Minute})

	ctx, cancel := context.WithCancel(userCtx())
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	ws, err := c.Wallets(ctx)
	if !errors.Is(err, context.Canceled) || ws != nil {
		t.Fatalf("Wallets = %+v, %v; want it to wrap context.Canceled", ws, err)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v after its context was cancelled, want it to stop at once (the token call's timeout is %v)", took, tokenFetchTimeout)
	}
	if calls.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want the one that was cut off", calls.Load())
	}
}

// A stalled token fetch is bounded by the client's timeout too, where it is shorter than the token call's own: the
// timeout covers the whole call, the token call included.
func TestCoinsTokenFetchIsBoundedByTheClientTimeout(t *testing.T) {
	tokenURL, _ := hangingTokenEndpoint(t)
	c := NewClient(Config{BaseURL: "http://127.0.0.1:1", TokenURL: tokenURL, ClientID: "c", ClientSecret: "s", Timeout: 200 * time.Millisecond})
	begun := time.Now()
	if _, err := c.Wallets(userCtx()); err == nil {
		t.Fatal("a call with no token was accepted")
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the call took %v, want it cut off by the 200ms client timeout, not the token call's %v", took, tokenFetchTimeout)
	}
}

// A valid token is kept: three calls fetch it once.
func TestCoinsTokenIsReusedWhileValid(t *testing.T) {
	var tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokens.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer svc-token" {
			t.Errorf("Authorization = %q", got)
		}
		_, _ = io.WriteString(w, `[]`)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s", Timeout: 5 * time.Second})
	for range 3 {
		if _, err := c.Wallets(userCtx()); err != nil {
			t.Fatal(err)
		}
	}
	if got := tokens.Load(); got != 1 {
		t.Errorf("token fetches = %d, want 1", got)
	}
}
