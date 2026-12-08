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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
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

const (
	// masterWallet is the treasury wallet transaction-service maps to Rewards' own client id, and
	// startingMasterBalance is what it holds when the fakes start, in coins.
	masterWallet          = "0x7265776172647374726561737572790000000001"
	startingMasterBalance = "5000"

	// unknownRecipientPrefix marks a recipient wallet that does not exist, to try the refusal.
	unknownRecipientPrefix = "0x0000"
)

var (
	// amountRE is a non-negative decimal with at most nine decimal places, as transaction-service takes.
	amountRE = regexp.MustCompile(`^[0-9]{1,30}(\.[0-9]{1,9})?$`)
	// referenceRE is transaction-service's pattern for a caller-supplied reference.
	referenceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,65}$`)
)

// treasury is the master-wallet side of transaction-service: transfers out of Rewards' wallet, idempotent on
// the caller's reference (wso2-coin #56), and lookups by reference. Recipients are not credited; the wallets
// /wallets/me lists keep their fixed balances.
type treasury struct {
	mu      sync.Mutex
	balance *big.Rat
	byRef   map[string]*entry
}

// entry is one recorded transfer.
type entry struct {
	reference, toAddress string
	amount               *big.Rat
	at                   time.Time
}

type transferResponse struct {
	Reference   string `json:"reference"`
	FromAddress string `json:"fromAddress"`
	ToAddress   string `json:"toAddress"`
	Amount      string `json:"amount"`
}

type transactionResponse struct {
	transferResponse
	Timestamp string `json:"timestamp"`
}

func newTreasury() *treasury {
	balance, _ := new(big.Rat).SetString(startingMasterBalance)
	return &treasury{balance: balance, byRef: map[string]*entry{}}
}

func (tr *treasury) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /wallets/master/balance", tr.handleBalance)
	mux.HandleFunc("POST /wallets/master/transfer", tr.handleTransfer)
	mux.HandleFunc("GET /transactions/{reference}", tr.handleTransaction)
	mux.HandleFunc("PUT /fake/treasury-balance", tr.handleSetBalance)
}

// handleBalance is GET /wallets/master/balance.
func (tr *treasury) handleBalance(w http.ResponseWriter, _ *http.Request) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.writeBalance(w)
}

// writeBalance answers with the master wallet; the caller holds tr.mu.
func (tr *treasury) writeBalance(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]string{"walletAddress": masterWallet, "balance": formatBalance(tr.balance)})
}

// handleSetBalance is PUT /fake/treasury-balance {"balance":"10"}: it sets the master wallet's balance so a
// local run can reach "Insufficient funds." Only the fake has it.
func (tr *treasury) handleSetBalance(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Balance string `json:"balance"`
	}
	if err := readJSON(r, 1<<10, &req); err != nil || !amountRE.MatchString(req.Balance) {
		writeMessage(w, http.StatusBadRequest, "Invalid request payload.")
		return
	}
	balance, _ := new(big.Rat).SetString(req.Balance)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.balance = balance
	tr.writeBalance(w)
}

// handleTransfer is POST /wallets/master/transfer. The checks and their order are transaction-service's
// (wso2-coin #56): the reference's pattern, the amount, then a reference already used (the same recipient and
// amount replay it, anything else is a conflict, even a recipient that would be refused as a new transfer),
// then, for a new reference only, the master wallet itself and the recipient, and last the balance. A replay
// is answered even if the balance has since dropped. Without a reference one is generated and the transfer is
// not idempotent.
func (tr *treasury) handleTransfer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ToAddress string `json:"toAddress"`
		Amount    string `json:"amount"`
		Reference string `json:"reference"`
	}
	if err := readJSON(r, 1<<20, &req); err != nil {
		writeMessage(w, http.StatusBadRequest, "Invalid request payload.")
		return
	}
	if req.Reference != "" && !referenceRE.MatchString(req.Reference) {
		writeMessage(w, http.StatusBadRequest, "Invalid reference.")
		return
	}
	amount, ok := new(big.Rat).SetString(req.Amount)
	if !ok || !amountRE.MatchString(req.Amount) || amount.Sign() <= 0 {
		writeMessage(w, http.StatusBadRequest, "Invalid transfer amount.")
		return
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if prev, used := tr.byRef[req.Reference]; used { // an omitted reference is never a key
		if !strings.EqualFold(prev.toAddress, req.ToAddress) || prev.amount.Cmp(amount) != 0 {
			writeMessage(w, http.StatusConflict, "The resource already exists.")
			return
		}
		writeJSON(w, http.StatusOK, prev.transfer())
		return
	}
	if strings.EqualFold(req.ToAddress, masterWallet) {
		writeMessage(w, http.StatusBadRequest, "Cannot transfer to the same wallet.")
		return
	}
	if req.ToAddress == "" || strings.HasPrefix(strings.ToLower(req.ToAddress), unknownRecipientPrefix) {
		writeMessage(w, http.StatusBadRequest, "Recipient wallet not found.")
		return
	}
	reference := req.Reference
	if reference == "" {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			writeMessage(w, http.StatusInternalServerError, "An internal server error occurred. Please try again later.")
			return
		}
		reference = "0x" + hex.EncodeToString(raw)
	}
	if tr.balance.Cmp(amount) < 0 {
		writeMessage(w, http.StatusBadRequest, "Insufficient funds.")
		return
	}
	tr.balance.Sub(tr.balance, amount)
	e := &entry{reference: reference, toAddress: req.ToAddress, amount: amount, at: time.Now().UTC()}
	tr.byRef[reference] = e
	w.Header().Set("Location", "/transactions/"+reference)
	writeJSON(w, http.StatusCreated, e.transfer())
}

// handleTransaction is GET /transactions/{reference}.
func (tr *treasury) handleTransaction(w http.ResponseWriter, r *http.Request) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	e, ok := tr.byRef[r.PathValue("reference")]
	if !ok {
		writeMessage(w, http.StatusNotFound, "The requested resource was not found.")
		return
	}
	writeJSON(w, http.StatusOK, transactionResponse{e.transfer(), e.at.Format(time.RFC3339)})
}

func (e *entry) transfer() transferResponse {
	return transferResponse{e.reference, masterWallet, e.toAddress, formatUnits(e.amount)}
}

// formatUnits is a transfer's amount as transaction-service sends it: always nine decimals ("10.000000000").
// A client that compares it as text, not as a number, fails against the fake as it would against the service.
func formatUnits(r *big.Rat) string { return r.FloatString(9) }

// formatBalance is a balance as a plain decimal without trailing zeros ("5000", "2.5").
func formatBalance(r *big.Rat) string {
	return strings.TrimSuffix(strings.TrimRight(r.FloatString(9), "0"), ".")
}
