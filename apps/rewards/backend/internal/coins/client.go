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

// Package coins is the client of wso2-coin transaction-service. User calls
// (wallets) forward the caller's verified assertion as X-User-Assertion;
// every call authenticates with Rewards' own client-credentials app.
package coins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// tokenFetchTimeout bounds a token-endpoint call.
var tokenFetchTimeout = 10 * time.Second

// TransferTimeout bounds POST /wallets/master/transfer on top of the client timeout, whichever is shorter
// winning. A transfer that times out may still have been recorded; the caller asks again under the same
// reference, which transaction-service answers as a replay (200) and never pays twice.
var TransferTimeout = 10 * time.Second

// ErrNoUserAssertion means a user call was made outside a signed-in request.
var ErrNoUserAssertion = errors.New("coins: no user assertion in context")

// Config holds the base URL and Rewards' OAuth2 app.
type Config struct {
	BaseURL      string
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	Timeout      time.Duration // UPSTREAM_TIMEOUT
}

// Client calls transaction-service. It never contacts anything when built.
type Client struct {
	http    *http.Client
	baseURL string
}

// NewClient builds the client. Tokens are fetched lazily by x/oauth2.
func NewClient(cfg Config) *Client {
	cc := clientcredentials.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		TokenURL:     cfg.TokenURL,
		Scopes:       cfg.Scopes,
	}
	// Neither client follows a redirect: the token call would carry the client credentials to
	// another origin and the service call the user assertion and the bearer. oauth2 builds its
	// own client from the token one, so CheckRedirect is set on the returned client explicitly.
	tokenCtx := context.WithValue(context.Background(), oauth2.HTTPClient,
		&http.Client{Timeout: tokenFetchTimeout, CheckRedirect: httpsec.RefuseRedirects})
	hc := cc.Client(tokenCtx)
	hc.CheckRedirect = httpsec.RefuseRedirects
	hc.Timeout = cfg.Timeout
	if hc.Timeout <= 0 {
		hc.Timeout = 25 * time.Second
	}
	return &Client{http: hc, baseURL: strings.TrimRight(cfg.BaseURL, "/")}
}

// Wallet is one of the caller's own wallets.
type Wallet struct {
	Address     string
	Balance     *big.Rat
	BalanceText string // as transaction-service sent it
	Default     bool
}

// TransferRequest is the body of POST /wallets/master/transfer. Amount is a decimal string. Reference is the
// caller's idempotency key.
type TransferRequest struct {
	ToAddress string `json:"toAddress"`
	Amount    string `json:"amount"`
	Reference string `json:"reference"`
}

// Transfer is transaction-service's record of a transfer.
type Transfer struct {
	Reference   string `json:"reference"`
	FromAddress string `json:"fromAddress"`
	ToAddress   string `json:"toAddress"`
	Amount      string `json:"amount"`
	Replayed    bool   `json:"-"` // 200: the reference was already recorded with these details
}

// Transaction is one ledger entry. Amount is a decimal string whose scale is the service's own (nine
// decimals), so compare it with AmountEquals, never as text.
type Transaction struct {
	Reference   string `json:"reference"`
	FromAddress string `json:"fromAddress"`
	ToAddress   string `json:"toAddress"`
	Amount      string `json:"amount"`
	Timestamp   string `json:"timestamp"`
}

// MasterBalance is the balance of Rewards' treasury (master) wallet.
type MasterBalance struct {
	WalletAddress string `json:"walletAddress"`
	Balance       string `json:"balance"`
}

// Wallets lists the caller's own wallets, not shared ones, default first
// (GET /wallets/me). A caller with none gets an empty slice.
func (c *Client) Wallets(ctx context.Context) ([]Wallet, error) {
	body, _, err := c.do(ctx, http.MethodGet, "/wallets/me", nil, true)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		WalletAddress string `json:"walletAddress"`
		Balance       string `json:"balance"`
		DefaultWallet bool   `json:"defaultWallet"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("coins: decode wallets: %w", err)
	}
	out := make([]Wallet, 0, len(raw))
	for _, w := range raw {
		bal, ok := new(big.Rat).SetString(w.Balance)
		if !ok {
			return nil, errors.New("coins: a wallet balance is not a decimal") // the value is a balance: kept out of the error
		}
		out = append(out, Wallet{Address: w.WalletAddress, Balance: bal, BalanceText: w.Balance, Default: w.DefaultWallet})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Default && !out[j].Default })
	return out, nil
}

// Transfer pays from Rewards' own master wallet (POST /wallets/master/transfer). It is a service call: the
// caller's assertion is never forwarded. A 201 is a new transfer; a 200 is the same reference replayed with
// the same recipient and amount, with Replayed set and no second payment. Any other answer keeps its upstream
// status in an *apierror.Error: 409 is the reference used with other details, 400 a refusal (an invalid
// reference, amount or recipient, or insufficient funds).
func (c *Client) Transfer(ctx context.Context, req TransferRequest) (*Transfer, error) {
	ctx, cancel := context.WithTimeout(ctx, TransferTimeout)
	defer cancel()
	body, status, err := c.do(ctx, http.MethodPost, "/wallets/master/transfer", req, false)
	if err != nil {
		return nil, err
	}
	var t Transfer
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("coins: decode transfer: %w", err)
	}
	t.Replayed = status == http.StatusOK
	return &t, nil
}

// Transaction reads one ledger entry by reference (GET /transactions/{reference}). It returns (nil, nil)
// when there is none, which is how a caller finds out that a transfer that timed out was never recorded.
func (c *Client) Transaction(ctx context.Context, reference string) (*Transaction, error) {
	body, _, err := c.do(ctx, http.MethodGet, "/transactions/"+url.PathEscape(reference), nil, false)
	if apierror.Status(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t Transaction
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("coins: decode transaction: %w", err)
	}
	return &t, nil
}

// MasterBalance reads the treasury wallet Rewards pays from (GET /wallets/master/balance).
func (c *Client) MasterBalance(ctx context.Context) (*MasterBalance, error) {
	body, _, err := c.do(ctx, http.MethodGet, "/wallets/master/balance", nil, false)
	if err != nil {
		return nil, err
	}
	var b MasterBalance
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("coins: decode master balance: %w", err)
	}
	if b.WalletAddress == "" {
		return nil, errors.New("coins: master balance has no walletAddress")
	}
	return &b, nil
}

// Treasury is the address of the master wallet. The balance is ignored.
func (c *Client) Treasury(ctx context.Context) (string, error) {
	b, err := c.MasterBalance(ctx)
	if err != nil {
		return "", err
	}
	return b.WalletAddress, nil
}

// AmountEquals reports whether a decimal amount string, as transaction-service sends it, is exactly coins:
// "10", "10.00" and "10.000000000" all equal 10. Anything that is not plain digits with an optional
// fraction (a sign, an exponent, a ratio, padding) is not equal to anything.
func AmountEquals(amount string, coins int) bool {
	if !IsDecimal(amount) {
		return false
	}
	got, ok := new(big.Rat).SetString(amount)
	return ok && got.Cmp(new(big.Rat).SetInt64(int64(coins))) == 0
}

// IsDecimal reports whether s is a plain decimal, the shape of an amount or a balance as transaction-service sends it:
// ASCII digits with an optional fraction after one point. A sign, an exponent, a ratio, a hexadecimal number, padding
// and the words big.Rat would take are not. Check it before parsing, since big.Rat.SetString accepts all of those.
func IsDecimal(s string) bool {
	whole, frac, _ := strings.Cut(s, ".")
	return isDigits(whole) && isDigits(frac) && whole+frac != ""
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Health calls GET /health. It is used by /health/dependencies only.
func (c *Client) Health(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodGet, "/health", nil, false)
	return err
}

func (c *Client) do(ctx context.Context, method, path string, payload any, asUser bool) ([]byte, int, error) {
	var reader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, fmt.Errorf("coins: encode %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("coins: build request %s %s: %w", method, path, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if id := reqctx.CorrelationID(ctx); id != "" {
		req.Header.Set("X-Correlation-ID", id)
	}
	if asUser {
		token := reqctx.UserAssertion(ctx)
		if token == "" {
			return nil, 0, ErrNoUserAssertion
		}
		req.Header.Set("X-User-Assertion", token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("coins: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("coins: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, apierror.New(resp.StatusCode, body)
	}
	return body, resp.StatusCode, nil
}
