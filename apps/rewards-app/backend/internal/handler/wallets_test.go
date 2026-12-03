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

package handler

import (
	"context"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/coins"
)

type fakeWallets struct {
	wallets []coins.Wallet
	err     error
}

func (f *fakeWallets) Wallets(context.Context) ([]coins.Wallet, error) { return f.wallets, f.err }

func rat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}

func TestWalletsList(t *testing.T) {
	h := NewWalletsHandler(&fakeWallets{wallets: []coins.Wallet{
		{Address: "0xa", Balance: rat("202.5"), BalanceText: "202.50", Default: true},
		{Address: "0xb", Balance: rat("1"), BalanceText: "1", Default: false},
	}})
	rec := do(testRouter(employee, http.MethodGet, "/wallets", h.List), http.MethodGet, "/wallets", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("wallets = %d %v", rec.Code, rec.Header())
	}
	body := decode[[]map[string]any](t, rec)
	if len(body) != 2 || body[0]["walletAddress"] != "0xa" || body[0]["balance"] != "202.50" || body[0]["defaultWallet"] != true ||
		body[1]["walletAddress"] != "0xb" || body[1]["balance"] != "1" || body[1]["defaultWallet"] != false {
		t.Fatalf("body = %v", body)
	}
}

// No wallet is a valid answer: an empty array, never null.
func TestWalletsNone(t *testing.T) {
	h := NewWalletsHandler(&fakeWallets{})
	rec := do(testRouter(employee, http.MethodGet, "/wallets", h.List), http.MethodGet, "/wallets", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("wallets = %d %q", rec.Code, rec.Body.String())
	}
}

func TestWalletsDown(t *testing.T) {
	h := NewWalletsHandler(&fakeWallets{err: errDown})
	rec := do(testRouter(employee, http.MethodGet, "/wallets", h.List), http.MethodGet, "/wallets", "")
	if rec.Code != http.StatusServiceUnavailable || decode[errorBody](t, rec).ErrorCode != "coins_unavailable" {
		t.Fatalf("down = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("an error may be cached: %v", rec.Header())
	}
	if strings.Contains(rec.Body.String(), errDown.Error()) {
		t.Fatalf("the upstream error leaked: %s", rec.Body)
	}
}
