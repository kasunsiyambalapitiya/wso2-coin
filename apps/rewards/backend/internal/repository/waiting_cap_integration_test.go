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

package repository_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
)

// capped is newClaim under a waiting cap of limit, with an approver to email.
func capped(t *testing.T, s *repository.Store, email, activityID string, limit int) repository.NewClaim {
	t.Helper()
	n := newClaim(t, s, email, activityID, "2027-03-02")
	n.MaxWaiting = limit
	n.NotifyTo = "lead@example.com"
	return n
}

// The waiting cap (REWARDS_MAX_WAITING_CLAIMS) counts the claimant's WAITING claims only: a claimant one under it
// sends, one at it is refused, and a claim that is withdrawn, rejected or approved frees its place. A refusal stores
// nothing: no claim, no queued email, no yearly slot, no attached upload. Another person's claims are not counted.
func TestWaitingCapCountsOnlyWaitingClaims(t *testing.T) {
	db, s := openClaims(t)
	s.EnableEmail() // so a refused send could leave a claim_waiting row behind, and the test would see it
	ctx := context.Background()
	const limit, sam = 3, "sam@example.com"

	var waiting []*repository.Claim
	for i := range limit { // the last of them is sent with limit-1 waiting: one under the cap passes
		c, err := send(s, capped(t, s, sam, "external-certification", limit))
		if err != nil {
			t.Fatalf("claim %d of %d: %v", i+1, limit, err)
		}
		waiting = append(waiting, c)
	}

	// At the cap: refused, whatever the activity, and nothing is left behind.
	refusedAtCap := func(when string) {
		t.Helper()
		claimsBefore := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`)
		emailsBefore := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`)
		u := upload(900+claimsBefore, sam)
		if err := s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
		for _, activityID := range []string{"external-certification", "fire-marshal"} {
			_, err := send(s, capped(t, s, sam, activityID, limit), u.ID)
			var refused repository.ErrWaitingLimitReached
			if !errors.As(err, &refused) || refused.Max != limit {
				t.Fatalf("%s, %s: %v, want ErrWaitingLimitReached{%d}", when, activityID, err, limit)
			}
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims`); n != claimsBefore {
			t.Fatalf("%s: %d claims after the refusals, want %d", when, n, claimsBefore)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != emailsBefore {
			t.Fatalf("%s: %d emails queued after the refusals, want %d", when, n, emailsBefore)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_quota WHERE activity_id = 'fire-marshal' AND used > 0`); n != 0 {
			t.Fatalf("%s: a refused send kept a yearly slot", when)
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_evidence_files WHERE id = ? AND claim_id IS NULL`, u.ID); n != 1 {
			t.Fatalf("%s: a refused send took the upload", when)
		}
	}
	refusedAtCap("three waiting")
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`); n != limit {
		t.Fatalf("%d claim_waiting emails for %d claims", n, limit)
	}

	// Another person is not counted against sam's cap, nor sam against theirs.
	if _, err := send(s, capped(t, s, "other@example.com", "external-certification", limit)); err != nil {
		t.Fatalf("another claimant: %v", err)
	}

	// A claim that leaves WAITING, by each of the three ways, frees one place, and only one.
	lead := repository.Decider{Email: "lead@example.com", Name: "Nimal Perera"}
	for i, leave := range []struct {
		status string
		do     func(c *repository.Claim) error
	}{
		{"WITHDRAWN", func(c *repository.Claim) error { _, err := s.WithdrawClaim(ctx, sam, c.ClaimNo, "Sam"); return err }},
		{"REJECTED", func(c *repository.Claim) error {
			_, err := s.RejectClaim(ctx, c.ID, c.Version, lead, "Not job-related.")
			return err
		}},
		{"APPROVED", func(c *repository.Claim) error { _, err := approve(s, c, lead); return err }},
	} {
		if err := leave.do(waiting[i]); err != nil {
			t.Fatalf("%s: %v", leave.status, err)
		}
		if got := scalar[string](t, db, `SELECT status FROM rw_claims WHERE id = ?`, waiting[i].ID); got != leave.status {
			t.Fatalf("claim %s is %s, want %s", waiting[i].ClaimNo, got, leave.status)
		}
		if _, err := send(s, capped(t, s, sam, "external-certification", limit)); err != nil {
			t.Fatalf("after one claim was %s: %v, want the place it freed", leave.status, err)
		}
		refusedAtCap("after a claim was " + leave.status)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE user_email = ? AND status = 'WAITING'`, sam); n != limit {
		t.Fatalf("%d waiting claims at the end, want %d", n, limit)
	}

	// Through the service: a new request at the cap is the refusal, and a repeat of a request already stored is its
	// replay, as at any other time (the replay check comes before the transaction).
	svc := submit.New(submit.Deps{
		Activities: s, Employees: activeEmployees{}, Directory: noDirectory{}, Claims: s, OrphanTTL: orphanTTL,
		Wallets: ownWallets{coins.Wallet{Address: "0xAbC1", Default: true}}, MaxWaiting: limit,
	}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0, func() time.Time { return time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC) })
	user := &reqctx.User{Email: sam, UserID: "u-sam"}
	req := submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "external-certification", DateCompleted: "2027-03-02",
		Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
	if _, _, err := svc.Submit(ctx, user, req); !errors.As(err, new(repository.ErrWaitingLimitReached)) {
		t.Fatalf("service send at the cap: %v, want ErrWaitingLimitReached", err)
	}
	last, err := s.ClaimDetail(ctx, sam, scalar[string](t, db,
		`SELECT claim_no FROM rw_claims WHERE user_email = ? AND status = 'WAITING' ORDER BY seq DESC LIMIT 1`, sam))
	if err != nil {
		t.Fatal(err)
	}
	req.ClientRequestID = last.ClientRequestID
	got, replayed, err := svc.Submit(ctx, user, req)
	if err != nil || !replayed || got.ClaimNo != last.ClaimNo {
		t.Fatalf("repeat of a stored request at the cap = %+v, %v, %v; want its replay", got, replayed, err)
	}
}

// Parallel sends from a claimant one under the cap: exactly one is stored and every other one is refused. The
// claimant's lock makes them serial, so none of them meets a deadlock (no "transaction retried after deadlock" line)
// or a lock error. Both the cap with claims already waiting and a cap of 1 with none waiting (no row at all before the
// sends) are covered, for sends that share no quota row, and for sends of one limited activity, which do.
func TestWaitingCapRace(t *testing.T) {
	db, s := openClaims(t)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	for _, tc := range []struct {
		name     string
		limit    int
		activity string
	}{
		{"cap of 3 with 2 waiting", 3, "external-certification"},
		{"cap of 1 with none waiting", 1, "external-certification"},
		{"cap of 2 with 1 waiting, one limited activity", 2, "onboarding-buddy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const parties = 10
			for round := range 5 {
				email := fmt.Sprintf("race-%d-%d@example.com", tc.limit, round)
				for i := range tc.limit - 1 {
					if _, err := send(s, capped(t, s, email, "external-certification", tc.limit)); err != nil {
						t.Fatalf("round %d: claim %d before the race: %v", round, i+1, err)
					}
				}
				racers := make([]repository.NewClaim, parties)
				for i := range racers {
					racers[i] = capped(t, s, email, tc.activity, tc.limit)
				}
				_, errs := parallel(len(racers), func(i int) (*repository.Claim, error) { return send(s, racers[i]) })
				stored, refused := 0, 0
				for _, err := range errs {
					switch {
					case err == nil:
						stored++
					case errors.As(err, new(repository.ErrWaitingLimitReached)):
						refused++
					default:
						t.Errorf("round %d: unexpected error: %v", round, err)
					}
				}
				if stored != 1 || refused != parties-1 {
					t.Fatalf("round %d: %d stored, %d refused; want 1 and %d", round, stored, refused, parties-1)
				}
				if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE user_email = ? AND status = 'WAITING'`, email); n != tc.limit {
					t.Fatalf("round %d: %d waiting claims, want the cap, %d", round, n, tc.limit)
				}
				if used := scalar[int](t, db, `SELECT COALESCE(SUM(used), 0) FROM rw_claim_quota WHERE user_email = ?`, email); tc.activity == "onboarding-buddy" && used != 1 {
					t.Fatalf("round %d: %d yearly slots taken, want the stored claim's 1", round, used)
				}
			}
		})
	}
	if strings.Contains(logs.String(), "deadlock") {
		t.Errorf("parallel sends of one claimant met a deadlock:\n%s", logs.String())
	}
}

// Parallel copies of one request from a claimant one under the cap: the first stores the claim, and every copy after
// it, which then counts that claim and is refused at the cap, is answered by the service with a replay of it (the
// refusal a parallel copy of the same request causes is a replay, as for the yearly limit).
func TestWaitingCapRefusalOfARepeatIsAReplay(t *testing.T) {
	_, s := openClaims(t)
	const limit, email = 2, "repeat@example.com"
	if _, err := send(s, capped(t, s, email, "external-certification", limit)); err != nil {
		t.Fatal(err)
	}
	const copies = 6
	gate := newGate(s, copies) // every copy passes the replay check before any of them stores the claim
	svc := submit.New(submit.Deps{
		Activities: s, Employees: activeEmployees{}, Directory: noDirectory{}, Claims: gate, OrphanTTL: orphanTTL,
		Wallets: ownWallets{coins.Wallet{Address: "0xAbC1", Default: true}}, MaxWaiting: limit,
	}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0, func() time.Time { return time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC) })
	req := submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "external-certification", DateCompleted: "2027-03-02",
		Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
	user := &reqctx.User{Email: email, UserID: "u-repeat"}
	var replays sync.Map
	out, errs := parallel(copies, func(i int) (*repository.Claim, error) {
		c, replayed, err := svc.Submit(context.Background(), user, req)
		replays.Store(i, replayed)
		return c, err
	})
	fresh := 0
	for i, err := range errs {
		if err != nil || out[i].ClaimNo != out[0].ClaimNo {
			t.Fatalf("copy %d: %+v, %v; want copy 0's claim %s", i, out[i], err, out[0].ClaimNo)
		}
		if r, _ := replays.Load(i); r == false {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("%d copies made a claim, want 1", fresh)
	}
	if lost := countErrs(gate.outcomes(), repository.ErrWaitingLimitReached{Max: limit}); lost != copies-1 {
		t.Fatalf("%d copies refused at the cap in the transaction, want %d: %v", lost, copies-1, gate.outcomes())
	}
}

// A send waits for its claimant's lock, and one held for the whole wait is ErrClaimantBusy with nothing written. The
// lock is the claimant's own: another person's send does not wait for it.
func TestClaimantLockBusy(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	s.SetClaimantWait(1)
	const email = "busy@example.com"
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	var name string
	if err := holder.QueryRowContext(ctx, "SELECT CONCAT('rewards:', LEFT(SHA2(DATABASE(), 256), 16), ':', ?)",
		repository.ClaimantLockSuffix(email)).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if len(name) > 64 || strings.Contains(name, "example") {
		t.Fatalf("lock name %q: longer than MySQL's 64 characters, or it holds the address", name)
	}
	var got int
	if err := holder.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", name).Scan(&got); err != nil || got != 1 {
		t.Fatalf("GET_LOCK = %d, %v", got, err)
	}
	if _, err := send(s, capped(t, s, email, "external-certification", 5)); !errors.Is(err, repository.ErrClaimantBusy) {
		t.Fatalf("send while the claimant's lock is held: %v, want ErrClaimantBusy", err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE user_email = ?`, email); n != 0 {
		t.Fatalf("%d claims stored by a refused send", n)
	}
	if _, err := send(s, capped(t, s, "someone-else@example.com", "external-certification", 5)); err != nil {
		t.Fatalf("another claimant's send: %v", err)
	}
	if err := holder.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", name).Scan(&got); err != nil || got != 1 {
		t.Fatalf("RELEASE_LOCK = %d, %v", got, err)
	}
	if _, err := send(s, capped(t, s, email, "external-certification", 5)); err != nil {
		t.Fatalf("send once the lock is free: %v", err)
	}
}
