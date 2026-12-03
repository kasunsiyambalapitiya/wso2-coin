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

package main

import (
	"net/http"
	"testing"
)

type walletJSON struct {
	WalletAddress string `json:"walletAddress"`
	Balance       string `json:"balance"`
	DefaultWallet bool   `json:"defaultWallet"`
}

func wallets(t *testing.T, email string, headers ...string) []walletJSON {
	t.Helper()
	srv := newTestServer(t)
	status, body := call(t, srv, http.MethodGet, "/wallets/me", nil, email, headers...)
	if status != http.StatusOK {
		t.Fatalf("/wallets/me = %d %s", status, body)
	}
	if body[0] != '[' {
		t.Fatalf("body = %s, want a JSON array", body)
	}
	return decode[[]walletJSON](t, body)
}

func TestWalletsTwoDefaultFirst(t *testing.T) {
	ws := wallets(t, "jane.doe@wso2.com")
	if len(ws) != 2 || !ws[0].DefaultWallet || ws[1].DefaultWallet || ws[0].Balance != "202.50" || ws[1].Balance != "25" {
		t.Fatalf("wallets = %+v", ws)
	}
	if ws[0].WalletAddress == ws[1].WalletAddress || len(ws[0].WalletAddress) != 42 || ws[0].WalletAddress[:2] != "0x" {
		t.Fatalf("addresses = %q %q", ws[0].WalletAddress, ws[1].WalletAddress)
	}
}

func TestWalletAddressesAreStablePerUser(t *testing.T) {
	a := wallets(t, "jane.doe@wso2.com")
	if again := wallets(t, "JANE.Doe@wso2.com"); again[0].WalletAddress != a[0].WalletAddress {
		t.Errorf("address changed between calls or with case: %q vs %q", again[0].WalletAddress, a[0].WalletAddress)
	}
	if other := wallets(t, "nimal@wso2.com"); other[0].WalletAddress == a[0].WalletAddress {
		t.Error("two users share a wallet address")
	}
}

func TestWalletsNoneWithTheHeaderSwitch(t *testing.T) {
	if ws := wallets(t, "jane.doe@wso2.com", "X-Fake-No-Wallet", "1"); len(ws) != 0 {
		t.Fatalf("wallets = %+v, want none", ws)
	}
	if ws := wallets(t, "jane.doe@wso2.com", "X-Fake-No-Wallet", "0"); len(ws) != 2 {
		t.Fatalf("a switch that is not 1 hid the wallets: %+v", ws)
	}
}

// The backend cannot forward the header, so an email prefix gives the same answer end to end.
func TestWalletsNoneForANoWalletUser(t *testing.T) {
	if ws := wallets(t, "NoWallet.Pat@wso2.com"); len(ws) != 0 {
		t.Fatalf("wallets = %+v, want none", ws)
	}
}

func TestWalletsNeedAnAssertion(t *testing.T) {
	srv := newTestServer(t)
	if status, _ := call(t, srv, http.MethodGet, "/wallets/me", nil, "", "X-Fake-No-Wallet", "1"); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
}
