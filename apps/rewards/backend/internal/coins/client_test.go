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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

type recorded struct {
	method, path, auth, user, correlation, body string
}

type fakeTS struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []recorded
	// handle answers non-token requests.
	handle func(w http.ResponseWriter, r *http.Request)
}

func newFakeTS(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *fakeTS {
	t.Helper()
	f := &fakeTS{handle: handle}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"),
			r.Header.Get("X-User-Assertion"), r.Header.Get("X-Correlation-ID"), string(body)})
		f.mu.Unlock()
		f.handle(w, r)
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
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"walletAddress":"0xb","balance":"12.5","defaultWallet":false},{"walletAddress":"0xa","balance":"202.50","defaultWallet":true}]`)
	})
	ws, err := f.client().Wallets(userCtx())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[0].Address != "0xa" || !ws[0].Default || ws[0].BalanceText != "202.50" || ws[1].Address != "0xb" {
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

func TestWalletsNoneIsAnEmptyList(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `[]`) })
	ws, err := f.client().Wallets(userCtx())
	if err != nil || ws == nil || len(ws) != 0 {
		t.Fatalf("wallets = %#v, %v", ws, err)
	}
}

func TestWalletsRefusesABalanceThatIsNotADecimal(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"walletAddress":"0xa","balance":"lots","defaultWallet":true}]`)
	})
	if _, err := f.client().Wallets(userCtx()); err == nil {
		t.Fatal("a non-decimal balance was accepted")
	}
}

func TestWalletsErrorsKeepStatus(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"message":"down"}`)
	})
	_, err := f.client().Wallets(userCtx())
	if apierror.Status(err) != http.StatusServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestUserCallsNeedAnAssertion(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) { t.Error("upstream called") })
	if _, err := f.client().Wallets(context.Background()); err == nil {
		t.Fatal("no error without an assertion")
	}
}

func TestHealthIsAServiceCall(t *testing.T) {
	status := http.StatusOK
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
	if err := f.client().Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.last(); got.path != "/health" || got.auth != "Bearer svc-token" || got.user != "" {
		t.Fatalf("request = %+v", got)
	}
	status = http.StatusBadGateway
	if err := f.client().Health(context.Background()); apierror.Status(err) != http.StatusBadGateway {
		t.Fatalf("err = %v", err)
	}
}

// A redirect would carry X-User-Assertion and the service bearer to another origin, so the client stops at
// the 3xx. It then takes the ordinary non-2xx path: the wallets handler answers 503 coins_unavailable.
func TestServiceRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("redirect followed to %s with user=%q auth=%q", r.URL.Path, r.Header.Get("X-User-Assertion"), r.Header.Get("Authorization"))
	}))
	defer other.Close()
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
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

func TestTransfer(t *testing.T) {
	status := http.StatusCreated
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"reference":"rewards:claim:c1","fromAddress":"0xm","toAddress":"0xr","amount":"10.000000000"}`)
	})
	req := TransferRequest{ToAddress: "0xr", Amount: "10", Reference: "rewards:claim:c1"}

	// userCtx carries a user assertion: a treasury call must not forward it.
	tr, err := f.client().Transfer(userCtx(), req)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Replayed || tr.Reference != "rewards:claim:c1" || tr.FromAddress != "0xm" || tr.ToAddress != "0xr" || tr.Amount != "10.000000000" {
		t.Fatalf("transfer = %+v", tr)
	}
	got := f.last()
	if got.method != http.MethodPost || got.path != "/wallets/master/transfer" || got.auth != "Bearer svc-token" ||
		got.user != "" || got.correlation != "cid-1" {
		t.Fatalf("request = %+v", got)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(got.body), &sent); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"toAddress": "0xr", "amount": "10", "reference": "rewards:claim:c1"}
	if len(sent) != len(want) {
		t.Fatalf("body = %s, want exactly %v", got.body, want)
	}
	for k, v := range want {
		if sent[k] != v {
			t.Fatalf("body %s = %q, want %q (%s)", k, sent[k], v, got.body)
		}
	}

	status = http.StatusOK
	tr, err = f.client().Transfer(context.Background(), req)
	if err != nil || !tr.Replayed || tr.Reference != "rewards:claim:c1" {
		t.Fatalf("replay = %+v, %v", tr, err)
	}
}

func TestTransferErrorsKeepStatus(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusServiceUnavailable} {
		f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"The resource already exists."}`)
		})
		tr, err := f.client().Transfer(context.Background(), TransferRequest{ToAddress: "0xr", Amount: "10", Reference: "rewards:claim:c1"})
		var ae *apierror.Error
		if tr != nil || !errors.As(err, &ae) || ae.StatusCode != status {
			t.Errorf("status %d: transfer = %+v, err = %v", status, tr, err)
		}
	}
}

func TestTransferRefusesAnUnreadableAnswer(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `<html>`)
	})
	if tr, err := f.client().Transfer(context.Background(), TransferRequest{}); err == nil || tr != nil {
		t.Fatalf("transfer = %+v, %v; want an error", tr, err)
	}
}

// A transfer that times out is retried with the same reference, so it is bounded on its own, on top of the
// client timeout.
func TestTransferHasItsOwnDeadline(t *testing.T) {
	old := TransferTimeout
	TransferTimeout = 50 * time.Millisecond
	defer func() { TransferTimeout = old }()
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	start := time.Now()
	_, err := f.client().Transfer(context.Background(), TransferRequest{})
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("transfer did not time out quickly: %v after %v", err, time.Since(start))
	}
	if apierror.Status(err) != 0 {
		t.Fatalf("a timeout must not look like an upstream status: %v", err)
	}
}

func TestTransferTimeoutDefault(t *testing.T) {
	if TransferTimeout != 10*time.Second {
		t.Fatalf("TransferTimeout = %v, want 10s", TransferTimeout)
	}
}

func TestTransactionNotFound(t *testing.T) {
	status := http.StatusNotFound
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"The requested resource was not found."}`)
	})
	tx, err := f.client().Transaction(userCtx(), "rewards:claim:none")
	if err != nil || tx != nil {
		t.Fatalf("404 = %+v, %v; want nil, nil", tx, err)
	}
	if got := f.last(); got.method != http.MethodGet || got.path != "/transactions/rewards:claim:none" || got.user != "" ||
		got.auth != "Bearer svc-token" {
		t.Fatalf("request = %+v", got)
	}
	status = http.StatusInternalServerError
	tx, err = f.client().Transaction(context.Background(), "rewards:claim:none")
	if tx != nil || apierror.Status(err) != http.StatusInternalServerError {
		t.Fatalf("500 = %+v, %v; want the error kept", tx, err)
	}
}

func TestTransactionFoundAndPathEscaped(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"reference":"a/b","fromAddress":"0xm","toAddress":"0xr","amount":"10.000000000","timestamp":"2026-12-08T05:00:00Z"}`)
	})
	tx, err := f.client().Transaction(context.Background(), "a/b?x")
	if err != nil || tx == nil {
		t.Fatalf("tx = %+v, %v", tx, err)
	}
	want := Transaction{Reference: "a/b", FromAddress: "0xm", ToAddress: "0xr", Amount: "10.000000000", Timestamp: "2026-12-08T05:00:00Z"}
	if *tx != want {
		t.Fatalf("tx = %+v, want %+v", *tx, want)
	}
	if got := f.last().path; got != "/transactions/a%2Fb%3Fx" {
		t.Fatalf("path = %s", got)
	}
}

func TestMasterBalance(t *testing.T) {
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"walletAddress":"0xm","balance":"5000.000000000"}`)
	})
	c := f.client()
	b, err := c.MasterBalance(userCtx())
	if err != nil || b == nil || *b != (MasterBalance{WalletAddress: "0xm", Balance: "5000.000000000"}) {
		t.Fatalf("balance = %+v, %v", b, err)
	}
	if got := f.last(); got.method != http.MethodGet || got.path != "/wallets/master/balance" || got.auth != "Bearer svc-token" || got.user != "" {
		t.Fatalf("request = %+v", got)
	}
	addr, err := c.Treasury(context.Background())
	if err != nil || addr != "0xm" {
		t.Fatalf("treasury = %q, %v", addr, err)
	}
}

func TestMasterBalanceErrors(t *testing.T) {
	body := `{"balance":"5"}`
	status := http.StatusOK
	f := newFakeTS(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	c := f.client()
	if b, err := c.MasterBalance(context.Background()); err == nil || b != nil {
		t.Fatalf("a balance with no wallet address = %+v, %v; want an error", b, err)
	}
	if addr, err := c.Treasury(context.Background()); err == nil || addr != "" {
		t.Fatalf("treasury with no wallet address = %q, %v; want an error", addr, err)
	}
	status, body = http.StatusForbidden, `{"message":"Access to the requested resource is forbidden."}`
	if _, err := c.MasterBalance(context.Background()); apierror.Status(err) != http.StatusForbidden {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.Treasury(context.Background()); apierror.Status(err) != http.StatusForbidden {
		t.Fatalf("err = %v", err)
	}
}

// IsDecimal is the shape of an amount as transaction-service sends it: digits with an optional fraction, nothing else.
func TestIsDecimal(t *testing.T) {
	for s, want := range map[string]bool{
		"10": true, "10.00": true, "0": true, "0010": true, "5000.000000000": true, "0.000000001": true,
		"": false, ".": false, "-5": false, "+5": false, "1e3": false, "1E3": false, "1/3": false, "0x10": false,
		" 10": false, "10 ": false, "1.2.3": false, "1,000": false, "ten": false, "١٢٣": false, // Arabic-Indic digits
		"NaN": false, "Inf": false, "1_000": false,
	} {
		if got := IsDecimal(s); got != want {
			t.Errorf("IsDecimal(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestAmountEquals(t *testing.T) {
	cases := []struct {
		amount string
		coins  int
		want   bool
	}{
		{"10", 10, true},
		{"10.00", 10, true},
		{"10.000000000", 10, true},
		{"0010", 10, true},
		{"0", 0, true},
		{"9.99", 10, false},
		{"10.000000001", 10, false},
		{"100", 10, false},
		{"-10", 10, false},
		{"", 10, false},
		{"ten", 10, false},
		{"1e1", 10, false},  // the exponent form is not what transaction-service sends
		{"20/2", 10, false}, // nor is a fraction
		{" 10", 10, false},  // nor padding
		{"+10", 10, false},  // nor a sign
		{".", 0, false},
	}
	for _, tc := range cases {
		if got := AmountEquals(tc.amount, tc.coins); got != tc.want {
			t.Errorf("AmountEquals(%q, %d) = %v, want %v", tc.amount, tc.coins, got, tc.want)
		}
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

// The token is fetched on the call's context: a call that is cancelled (the payout run at a shutdown) stops waiting for
// a stalled token endpoint at once, where the token source's own context (Background) kept it waiting for the token
// call's whole timeout. transaction-service is never called without a token.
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
