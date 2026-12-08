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
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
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

const (
	testRecipient = "0xabcdefabcdefabcdefabcdefabcdefabcdefabcd"
	testRefA      = "rewards:claim:00000000-0000-4000-8000-00000000000a"
	testRefB      = "rewards:claim:00000000-0000-4000-8000-00000000000b"
)

type transferJSON struct {
	Reference   string `json:"reference"`
	FromAddress string `json:"fromAddress"`
	ToAddress   string `json:"toAddress"`
	Amount      string `json:"amount"`
}

type messageJSON struct {
	Message string `json:"message"`
}

func transfer(t *testing.T, srv *httptest.Server, to, amount, reference string) (int, []byte) {
	t.Helper()
	body := map[string]string{"toAddress": to, "amount": amount}
	if reference != "" {
		body["reference"] = reference
	}
	return call(t, srv, http.MethodPost, "/wallets/master/transfer", body, "")
}

func masterBalance(t *testing.T, srv *httptest.Server) (address, balance string) {
	t.Helper()
	status, body := call(t, srv, http.MethodGet, "/wallets/master/balance", nil, "")
	if status != http.StatusOK {
		t.Fatalf("/wallets/master/balance = %d %s", status, body)
	}
	b := decode[struct {
		WalletAddress string `json:"walletAddress"`
		Balance       string `json:"balance"`
	}](t, body)
	return b.WalletAddress, b.Balance
}

func wantRefused(t *testing.T, status int, body []byte, wantStatus int, wantMessage string) {
	t.Helper()
	if status != wantStatus || decode[messageJSON](t, body).Message != wantMessage {
		t.Fatalf("answer = %d %s, want %d %q", status, body, wantStatus, wantMessage)
	}
}

func TestFakeMasterWallet(t *testing.T) {
	addr, balance := masterBalance(t, newTestServer(t))
	if addr != "0x7265776172647374726561737572790000000001" || balance != "5000" {
		t.Fatalf("master wallet = %q %q", addr, balance)
	}
}

func TestFakeTransferIdempotent(t *testing.T) {
	srv := newTestServer(t)
	master, _ := masterBalance(t, srv)

	status, created := transfer(t, srv, testRecipient, "10", testRefA)
	if status != http.StatusCreated {
		t.Fatalf("first transfer = %d %s, want 201", status, created)
	}
	got := decode[transferJSON](t, created)
	want := transferJSON{Reference: testRefA, FromAddress: master, ToAddress: testRecipient, Amount: "10.000000000"}
	if got != want {
		t.Fatalf("created = %+v, want %+v", got, want)
	}
	if _, balance := masterBalance(t, srv); balance != "4990" {
		t.Fatalf("balance after one transfer = %q, want 4990", balance)
	}

	// The same details replay: 200, the same body, no second debit. An address differing only in case is the
	// same address, as in transaction-service.
	for _, to := range []string{testRecipient, "0x" + strings.ToUpper(testRecipient[2:])} {
		status, replay := transfer(t, srv, to, "10.00", testRefA)
		if status != http.StatusOK || string(replay) != string(created) {
			t.Fatalf("replay to %s = %d %s, want 200 %s", to, status, replay, created)
		}
	}
	if _, balance := masterBalance(t, srv); balance != "4990" {
		t.Fatalf("balance after replays = %q, want 4990 (debited once)", balance)
	}

	// Any other recipient or amount under the same reference is a conflict, and moves nothing.
	for _, other := range []struct{ to, amount string }{
		{"0x2222222222222222222222222222222222222222", "10"},
		{testRecipient, "11"},
		{testRecipient, "9.999999999"},
	} {
		status, body := transfer(t, srv, other.to, other.amount, testRefA)
		wantRefused(t, status, body, http.StatusConflict, "The resource already exists.")
	}
	if _, balance := masterBalance(t, srv); balance != "4990" {
		t.Fatalf("balance after conflicts = %q, want 4990", balance)
	}
}

// transaction-service looks up a used reference after the reference and amount checks and before the
// self-transfer and recipient ones, so a used reference sent to the master wallet or to an unknown wallet is a
// conflict (409), not the 400 a new reference gets. The amount is still checked first.
func TestFakeUsedReferenceIsResolvedBeforeTheRecipientChecks(t *testing.T) {
	srv := newTestServer(t)
	master, _ := masterBalance(t, srv)
	status, created := transfer(t, srv, testRecipient, "10", testRefA)
	if status != http.StatusCreated {
		t.Fatalf("transfer = %d %s", status, created)
	}
	for _, to := range []string{master, strings.ToUpper(master), "0x0000000000000000000000000000000000000000", "0x0000abcdef", ""} {
		status, body := transfer(t, srv, to, "10", testRefA)
		wantRefused(t, status, body, http.StatusConflict, "The resource already exists.")
	}
	status, body := transfer(t, srv, master, "0", testRefA)
	wantRefused(t, status, body, http.StatusBadRequest, "Invalid transfer amount.")

	// The same checks on a reference nobody used are still the 400s.
	status, body = transfer(t, srv, master, "10", testRefB)
	wantRefused(t, status, body, http.StatusBadRequest, "Cannot transfer to the same wallet.")
	status, body = transfer(t, srv, "0x0000abcdef", "10", testRefB)
	wantRefused(t, status, body, http.StatusBadRequest, "Recipient wallet not found.")

	if _, balance := masterBalance(t, srv); balance != "4990" {
		t.Fatalf("balance = %q, want 4990 (nothing moved)", balance)
	}
	if status, body := call(t, srv, http.MethodGet, "/transactions/"+testRefA, nil, ""); status != http.StatusOK ||
		decode[transferJSON](t, body).ToAddress != testRecipient {
		t.Fatalf("the recorded transfer changed: %d %s", status, body)
	}
	if status, _ := call(t, srv, http.MethodGet, "/transactions/"+testRefB, nil, ""); status != http.StatusNotFound {
		t.Fatalf("a refused transfer was recorded: lookup = %d", status)
	}
}

func TestFakeTransferReplayOutlivesTheBalance(t *testing.T) {
	srv := newTestServer(t)
	if status, body := transfer(t, srv, testRecipient, "5000", testRefA); status != http.StatusCreated {
		t.Fatalf("transfer = %d %s", status, body)
	}
	if _, balance := masterBalance(t, srv); balance != "0" {
		t.Fatalf("balance = %q, want 0", balance)
	}
	// A retry after the original drained the wallet is a replay, not "Insufficient funds." (as in
	// transaction-service), while a new reference is refused.
	if status, body := transfer(t, srv, testRecipient, "5000", testRefA); status != http.StatusOK {
		t.Fatalf("replay of a drained transfer = %d %s, want 200", status, body)
	}
	status, body := transfer(t, srv, testRecipient, "1", testRefB)
	wantRefused(t, status, body, http.StatusBadRequest, "Insufficient funds.")
}

func TestFakeTransferRefusals(t *testing.T) {
	longRef := "rewards:claim:" + strings.Repeat("a", 53) // 67 characters, one over the limit
	cases := []struct {
		name, to, amount, reference, message string
	}{
		{"reference starts with a symbol", testRecipient, "1", ":rewards", "Invalid reference."},
		{"reference with a space", testRecipient, "1", "rewards claim", "Invalid reference."},
		{"reference with a slash", testRecipient, "1", "rewards/claim", "Invalid reference."},
		{"reference too long", testRecipient, "1", longRef, "Invalid reference."},
		{"over the balance", testRecipient, "5000.000000001", testRefA, "Insufficient funds."},
		{"recipient not found", "0x0000000000000000000000000000000000000000", "1", testRefA, "Recipient wallet not found."},
		{"recipient not found by prefix", "0x0000abcdef", "1", testRefA, "Recipient wallet not found."},
		{"no recipient", "", "1", testRefA, "Recipient wallet not found."},
		{"zero amount", testRecipient, "0", testRefA, "Invalid transfer amount."},
		{"negative amount", testRecipient, "-1", testRefA, "Invalid transfer amount."},
		{"amount not a number", testRecipient, "ten", testRefA, "Invalid transfer amount."},
		{"too many decimals", testRecipient, "1.0000000001", testRefA, "Invalid transfer amount."},
		{"no amount", testRecipient, "", testRefA, "Invalid transfer amount."},
		{"to the master wallet", "0x7265776172647374726561737572790000000001", "1", testRefA, "Cannot transfer to the same wallet."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			status, body := transfer(t, srv, tc.to, tc.amount, tc.reference)
			wantRefused(t, status, body, http.StatusBadRequest, tc.message)
			if _, balance := masterBalance(t, srv); balance != "5000" {
				t.Errorf("a refused transfer moved coins: balance = %q", balance)
			}
			// Nothing was recorded under the reference either.
			if tc.reference == testRefA {
				if status, _ := call(t, srv, http.MethodGet, "/transactions/"+testRefA, nil, ""); status != http.StatusNotFound {
					t.Errorf("a refused transfer was recorded: lookup = %d", status)
				}
			}
		})
	}
}

func TestFakeTransferRefusesABadBody(t *testing.T) {
	srv := newTestServer(t)
	for _, body := range []any{
		map[string]string{"toAddress": testRecipient, "amount": "1", "reference": testRefA, "note": "x"},
		[]string{"not", "an", "object"},
		map[string]int{"toAddress": 1, "amount": 1},
	} {
		status, got := call(t, srv, http.MethodPost, "/wallets/master/transfer", body, "")
		wantRefused(t, status, got, http.StatusBadRequest, "Invalid request payload.")
	}
}

// Without a reference transaction-service makes one up (0x and 64 hex digits) and the transfer is not
// idempotent. Rewards always sends one; this keeps the fake the same as the service if a call forgets.
func TestFakeTransferWithoutAReferenceIsNotIdempotent(t *testing.T) {
	srv := newTestServer(t)
	refs := map[string]bool{}
	for range 2 {
		status, body := transfer(t, srv, testRecipient, "10", "")
		if status != http.StatusCreated {
			t.Fatalf("transfer = %d %s, want 201", status, body)
		}
		ref := decode[transferJSON](t, body).Reference
		if !regexp.MustCompile(`^0x[0-9a-f]{64}$`).MatchString(ref) {
			t.Fatalf("generated reference = %q", ref)
		}
		refs[ref] = true
	}
	if len(refs) != 2 {
		t.Fatalf("two transfers shared a reference: %v", refs)
	}
	if _, balance := masterBalance(t, srv); balance != "4980" {
		t.Fatalf("balance = %q, want 4980", balance)
	}
}

func TestFakeTransferIsAtomicUnderRetries(t *testing.T) {
	srv := newTestServer(t)
	const tries = 20
	var mu sync.Mutex
	statuses := map[int]int{}
	var wg sync.WaitGroup
	for range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _ := transfer(t, srv, testRecipient, "10", testRefA)
			mu.Lock()
			statuses[status]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if statuses[http.StatusCreated] != 1 || statuses[http.StatusOK] != tries-1 {
		t.Fatalf("statuses = %v, want one 201 and %d 200", statuses, tries-1)
	}
	if _, balance := masterBalance(t, srv); balance != "4990" {
		t.Fatalf("balance = %q, want 4990", balance)
	}
}

func TestFakeTransactionLookup(t *testing.T) {
	srv := newTestServer(t)
	master, _ := masterBalance(t, srv)
	if status, body := transfer(t, srv, testRecipient, "12.5", testRefA); status != http.StatusCreated {
		t.Fatalf("transfer = %d %s", status, body)
	}
	status, body := call(t, srv, http.MethodGet, "/transactions/"+testRefA, nil, "")
	if status != http.StatusOK {
		t.Fatalf("lookup = %d %s", status, body)
	}
	tx := decode[struct {
		transferJSON
		Timestamp string `json:"timestamp"`
	}](t, body)
	want := transferJSON{Reference: testRefA, FromAddress: master, ToAddress: testRecipient, Amount: "12.500000000"}
	if tx.transferJSON != want {
		t.Fatalf("transaction = %+v, want %+v", tx.transferJSON, want)
	}
	if at, err := time.Parse(time.RFC3339, tx.Timestamp); err != nil || time.Since(at) > time.Minute || time.Until(at) > time.Minute {
		t.Fatalf("timestamp = %q (%v)", tx.Timestamp, err)
	}

	status, body = call(t, srv, http.MethodGet, "/transactions/"+testRefB, nil, "")
	wantRefused(t, status, body, http.StatusNotFound, "The requested resource was not found.")
	if status, _ := call(t, srv, http.MethodGet, "/transactions/rewards:claim:a%2Fb", nil, ""); status != http.StatusNotFound {
		t.Errorf("an escaped slash = %d, want 404", status)
	}
}

func TestFakeTreasuryBalanceSwitch(t *testing.T) {
	srv := newTestServer(t)
	status, body := call(t, srv, http.MethodPut, "/fake/treasury-balance", map[string]string{"balance": "10"}, "")
	if status != http.StatusOK {
		t.Fatalf("set balance = %d %s", status, body)
	}
	if addr, balance := masterBalance(t, srv); balance != "10" || addr != "0x7265776172647374726561737572790000000001" {
		t.Fatalf("master wallet = %q %q, want balance 10", addr, balance)
	}
	status, body = transfer(t, srv, testRecipient, "10.000000001", testRefA)
	wantRefused(t, status, body, http.StatusBadRequest, "Insufficient funds.")
	if status, body := transfer(t, srv, testRecipient, "10", testRefA); status != http.StatusCreated {
		t.Fatalf("transfer of the whole balance = %d %s", status, body)
	}
	if _, balance := masterBalance(t, srv); balance != "0" {
		t.Fatalf("balance = %q, want 0", balance)
	}
	if status, _ := call(t, srv, http.MethodPut, "/fake/treasury-balance", map[string]string{"balance": "2.5"}, ""); status != http.StatusOK {
		t.Fatalf("set a fractional balance = %d", status)
	}
	if _, balance := masterBalance(t, srv); balance != "2.5" {
		t.Fatalf("balance = %q, want 2.5", balance)
	}
}

func TestFakeTreasuryBalanceSwitchRefusesBadInput(t *testing.T) {
	srv := newTestServer(t)
	for _, body := range []any{
		map[string]string{"balance": "-1"},
		map[string]string{"balance": "lots"},
		map[string]string{"balance": ""},
		map[string]string{},
		map[string]string{"balance": "1", "extra": "x"},
	} {
		if status, got := call(t, srv, http.MethodPut, "/fake/treasury-balance", body, ""); status != http.StatusBadRequest {
			t.Errorf("PUT %v = %d %s, want 400", body, status, got)
		}
	}
	if _, balance := masterBalance(t, srv); balance != "5000" {
		t.Fatalf("a refused switch changed the balance to %q", balance)
	}
}

// Each handler has its own ledger, so one test's transfers never reach another's.
func TestFakeLedgerIsPerHandler(t *testing.T) {
	a, b := newTestServer(t), newTestServer(t)
	if status, body := transfer(t, a, testRecipient, "10", testRefA); status != http.StatusCreated {
		t.Fatalf("transfer = %d %s", status, body)
	}
	if _, balance := masterBalance(t, b); balance != "5000" {
		t.Fatalf("another server's balance = %q, want 5000", balance)
	}
	if status, _ := call(t, b, http.MethodGet, "/transactions/"+testRefA, nil, ""); status != http.StatusNotFound {
		t.Fatalf("another server knows the reference: %d", status)
	}
}
