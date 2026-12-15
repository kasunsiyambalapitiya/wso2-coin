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

package payout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
)

type fakeTreasury struct {
	addr  string
	err   error
	calls int
}

func (f *fakeTreasury) Treasury(context.Context) (string, error) {
	f.calls++
	return f.addr, f.err
}

type lookupFunc func(context.Context) (string, error)

func (f lookupFunc) Treasury(c context.Context) (string, error) { return f(c) }

// captureLogs sends slog's default logger to a buffer until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestTreasuryGuard(t *testing.T) {
	t.Run("checks before the first payment, then every ten minutes", func(t *testing.T) {
		f := &fakeTreasury{addr: "0xTreasury"}
		now := time.Unix(1000, 0)
		g := NewTreasuryGuard("0xtreasury", f)
		g.now = func() time.Time { return now }

		if g.State() != TreasuryUnknown {
			t.Fatalf("state before any check = %s", g.State())
		}
		if !g.Allow(context.Background()) || f.calls != 1 {
			t.Fatalf("first payment: calls=%d", f.calls)
		}
		now = now.Add(9 * time.Minute)
		g.Allow(context.Background())
		if f.calls != 1 {
			t.Fatalf("re-checked inside 10 min: %d calls", f.calls)
		}
		now = now.Add(2 * time.Minute)
		g.Allow(context.Background())
		if f.calls != 2 {
			t.Fatalf("not re-checked after 10 min: %d calls", f.calls)
		}
		if g.State() != TreasuryOK {
			t.Fatalf("state = %s", g.State())
		}
	})

	t.Run("a mismatch pauses until the next check", func(t *testing.T) {
		captureLogs(t)
		f := &fakeTreasury{addr: "0xsomeone-else"}
		now := time.Unix(1000, 0)
		g := NewTreasuryGuard("0xtreasury", f)
		g.now = func() time.Time { return now }

		if g.Allow(context.Background()) {
			t.Fatal("mismatched treasury allowed a payment")
		}
		if g.State() != TreasuryMismatch {
			t.Fatalf("state = %s", g.State())
		}
		// It stays paused without calling transaction-service again before the next check.
		g.Allow(context.Background())
		if f.calls != 1 {
			t.Fatalf("mismatch re-checked at once: %d calls", f.calls)
		}
		f.addr = "0xtreasury"
		now = now.Add(11 * time.Minute)
		if !g.Allow(context.Background()) {
			t.Fatal("fixed mapping not picked up at the next check")
		}
	})

	t.Run("a failed check pauses and retries after 30 seconds", func(t *testing.T) {
		captureLogs(t)
		f := &fakeTreasury{err: errors.New("down")}
		now := time.Unix(1000, 0)
		g := NewTreasuryGuard("0xtreasury", f)
		g.now = func() time.Time { return now }

		if g.Allow(context.Background()) {
			t.Fatal("allowed before any successful check")
		}
		if g.State() != TreasuryError {
			t.Fatalf("state = %s", g.State())
		}
		g.Allow(context.Background())
		if f.calls != 1 {
			t.Fatalf("retried at once: %d", f.calls)
		}
		f.err, f.addr = nil, "0xtreasury"
		now = now.Add(31 * time.Second)
		if !g.Allow(context.Background()) || f.calls != 2 {
			t.Fatalf("no retry after 30 s: calls=%d", f.calls)
		}
	})

	t.Run("a failed refresh after ok pauses", func(t *testing.T) {
		captureLogs(t)
		f := &fakeTreasury{addr: "0xtreasury"}
		now := time.Unix(1000, 0)
		g := NewTreasuryGuard("0xtreasury", f)
		g.now = func() time.Time { return now }
		g.Allow(context.Background())
		f.err = errors.New("down")
		now = now.Add(11 * time.Minute)
		if g.Allow(context.Background()) {
			t.Fatal("a stale check that then failed still allowed payments")
		}
	})

	t.Run("refresh checks at once", func(t *testing.T) {
		f := &fakeTreasury{addr: "0xtreasury"}
		g := NewTreasuryGuard("0xtreasury", f)
		if st := g.Refresh(context.Background()); st != TreasuryOK || f.calls != 1 {
			t.Fatalf("Refresh = %s after %d calls", st, f.calls)
		}
		if st := g.Refresh(context.Background()); st != TreasuryOK || f.calls != 2 {
			t.Fatalf("second Refresh = %s after %d calls", st, f.calls)
		}
	})

	t.Run("the pin is trimmed and matched without case", func(t *testing.T) {
		g := NewTreasuryGuard("  0xAbC1\n", &fakeTreasury{})
		if g.Pin() != "0xAbC1" {
			t.Fatalf("Pin = %q", g.Pin())
		}
		if !g.IsPin("0xabc1") || !g.IsPin(" 0xABC1 ") || g.IsPin("0xabc2") || g.IsPin("") {
			t.Fatal("IsPin does not compare the trimmed address without case")
		}
	})

	t.Run("a cancelled caller does not decide the shared check", func(t *testing.T) {
		seen := make(chan error, 1)
		g := NewTreasuryGuard("0xtreasury", lookupFunc(func(c context.Context) (string, error) {
			seen <- c.Err()
			return "0xtreasury", nil
		}))
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !g.Allow(cctx) || <-seen != nil {
			t.Fatal("a cancelled caller context reached the treasury lookup")
		}
	})
}

// The wallet addresses and the upstream body stay out of the log: the body can echo an address.
func TestTreasuryGuardLogs(t *testing.T) {
	const pin, other = "0xPINNED000000000000000000000000000000AA", "0xOTHER111111111111111111111111111111BB"
	const body = `{"message":"no wallet 0xBODYADDR2222222222222222222222222222CC for client"}`
	buf := captureLogs(t)

	mismatch := NewTreasuryGuard(pin, &fakeTreasury{addr: other})
	if mismatch.Allow(context.Background()) {
		t.Fatal("a mismatch allowed a payment")
	}
	if !strings.Contains(buf.String(), "treasury_mismatch") {
		t.Fatalf("no treasury_mismatch line: %s", buf.String())
	}

	failed := NewTreasuryGuard(pin, &fakeTreasury{err: fmt.Errorf("coins: GET /wallets/master/balance: %w",
		apierror.New(http.StatusBadGateway, []byte(body)))})
	if failed.Allow(context.Background()) {
		t.Fatal("a failed check allowed a payment")
	}
	if !strings.Contains(buf.String(), "upstream returned 502") {
		t.Fatalf("the failed check is not logged by status: %s", buf.String())
	}

	for _, secret := range []string{pin, other, "0xBODYADDR", "no wallet", strings.ToLower(pin), strings.ToLower(other)} {
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("the log holds %q:\n%s", secret, buf.String())
		}
	}
}

// TM-8: a transfer seen to come from another wallet pauses payments at once, not at the next check up to ten minutes
// later. The pause lasts until a check finds the pin again: the regular one ten minutes on, or a re-check by hand.
// The log names no address.
func TestTreasuryGuardSourceMismatch(t *testing.T) {
	logs := captureLogs(t)
	f := &fakeTreasury{addr: "0xTreasury"}
	now := time.Unix(1000, 0)
	g := NewTreasuryGuard("0xtreasury", f)
	g.now = func() time.Time { return now }
	if !g.Allow(context.Background()) || f.calls != 1 {
		t.Fatalf("first check: calls=%d", f.calls)
	}

	now = now.Add(time.Minute)
	g.SourceMismatch(context.Background())
	if g.State() != TreasuryMismatch || g.Allow(context.Background()) || f.calls != 1 {
		t.Fatalf("after a wrong source: state %s, calls %d; want paused at once, with no check", g.State(), f.calls)
	}
	now = now.Add(9 * time.Minute)
	if g.Allow(context.Background()) || f.calls != 1 {
		t.Fatalf("9 minutes on: allowed, or checked (%d calls); want still paused", f.calls)
	}
	now = now.Add(time.Minute)
	if !g.Allow(context.Background()) || f.calls != 2 {
		t.Fatalf("10 minutes on: calls %d, state %s; want a check that finds the pin and lifts the pause", f.calls, g.State())
	}
	g.SourceMismatch(context.Background())
	if g.Refresh(context.Background()) != TreasuryOK || !g.Allow(context.Background()) {
		t.Fatal("a re-check by hand that finds the pin does not lift the pause")
	}
	out := logs.String()
	if strings.Count(out, "msg=treasury_mismatch") != 2 || !strings.Contains(out, "level=ERROR") || strings.Contains(strings.ToLower(out), "0xtreasury") {
		t.Fatalf("logs = %s, want two treasury_mismatch errors without the address", out)
	}
}
