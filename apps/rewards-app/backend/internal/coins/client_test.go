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
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

type recorded struct {
	method, path, auth, user, correlation string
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
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"),
			r.Header.Get("X-User-Assertion"), r.Header.Get("X-Correlation-ID")})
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
