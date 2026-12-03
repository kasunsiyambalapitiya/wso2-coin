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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// startingBalances are the balances of every user's wallets, default first. They are decimal strings, as
// transaction-service sends them.
var startingBalances = []string{"202.50", "25"}

// noWalletHeader makes /wallets/me answer [] for that request. The backend does not forward it, so it is
// for calling the fake directly; for a signed-in run through the backend, use an email that starts with
// noWalletPrefix instead.
const (
	noWalletHeader = "X-Fake-No-Wallet"
	noWalletPrefix = "nowallet"
)

type wallet struct {
	WalletAddress string `json:"walletAddress"`
	Balance       string `json:"balance"`
	DefaultWallet bool   `json:"defaultWallet"`
}

// handleWalletsMe is GET /wallets/me: two wallets for any caller, default first, or an empty array for a
// caller with none. Wallet addresses are stable per email.
func handleWalletsMe(w http.ResponseWriter, r *http.Request) {
	email, ok := assertionEmail(r)
	if !ok {
		writeMessage(w, http.StatusUnauthorized, "Unauthorized.")
		return
	}
	out := []wallet{}
	if r.Header.Get(noWalletHeader) != "1" && !strings.HasPrefix(email, noWalletPrefix) {
		for i, bal := range startingBalances {
			out = append(out, wallet{walletAddress(email, i), bal, i == 0})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// walletAddress derives a stable 0x + 40 hex address from the email.
func walletAddress(email string, i int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "rewards-fake:%s:%d", email, i))
	return "0x" + hex.EncodeToString(sum[:20])
}

// assertionEmail reads the email claim of X-User-Assertion WITHOUT verifying
// the token. Fine for a local fake; never do this anywhere else.
func assertionEmail(r *http.Request) (string, bool) {
	parts := strings.Split(r.Header.Get("X-User-Assertion"), ".")
	if len(parts) != 3 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", false
	}
	var claims struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Email == "" {
		return "", false
	}
	return strings.ToLower(claims.Email), true
}
