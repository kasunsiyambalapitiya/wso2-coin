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
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// withdraw withdraws email's claim claimNo as "Sam Fernando".
func withdraw(s *repository.Store, email, claimNo string) (*repository.Claim, error) {
	return s.WithdrawClaim(context.Background(), email, claimNo, "Sam Fernando")
}

func used(t *testing.T, db *sql.DB, email, activityID string, year int) int {
	t.Helper()
	return scalar[int](t, db, `SELECT used FROM rw_claim_quota WHERE user_email = ? AND activity_id = ? AND year = ?`, email, activityID, year)
}

// Withdrawing a waiting claim gives its yearly slot back, so the same activity and year can be claimed again;
// the claim keeps its files and links, gains a WITHDRAWN event by the caller and moves to version 2.
func TestWithdrawFreesSlot(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	f := upload(1, "you@wso2.com")
	if err := s.CreateUpload(ctx, f); err != nil {
		t.Fatal(err)
	}
	first, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-03-02"), f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-06-01")); !errors.Is(err, repository.ErrLimitReached) {
		t.Fatalf("second Fire Marshal for 2027 = %v, want ErrLimitReached", err)
	}

	got, err := withdraw(s, "you@wso2.com", first.ClaimNo)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != first.ID || got.ClaimNo != first.ClaimNo || got.Status != claims.StatusWithdrawn || got.Version != first.Version+1 {
		t.Fatalf("withdrawn claim = %+v", got)
	}
	if got.Coins != first.Coins || !got.CountsTowardLimit || got.DecidedAt != nil || got.DecisionReason != "" {
		t.Errorf("a withdrawal changed more than its state: %+v", got)
	}
	if !reflect.DeepEqual(got.Links, links) || len(got.Evidence) != 1 || got.Evidence[0].ID != f.ID || got.Evidence[0].ClaimID == nil {
		t.Errorf("links %v, evidence %+v: they must stay with the claim", got.Links, got.Evidence)
	}
	if len(got.History) != 2 || got.History[0].Type != repository.EventSubmitted {
		t.Fatalf("history = %+v", got.History)
	}
	if e := got.History[1]; e.Type != repository.EventWithdrawn || e.ActorEmail != "you@wso2.com" || e.ActorName != "Sam Fernando" ||
		e.At.Before(got.History[0].At) || !got.UpdatedAt.Equal(e.At) {
		t.Errorf("withdrawn event = %+v, claim updated at %v", e, got.UpdatedAt)
	}
	if read, err := s.ClaimDetail(ctx, "you@wso2.com", first.ClaimNo); err != nil || !reflect.DeepEqual(read, got) {
		t.Errorf("a read after the withdrawal differs: %+v, %v", read, err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 0 {
		t.Fatalf("used = %d after the withdrawal, want 0", n)
	}

	again, err := send(s, newClaim(t, s, "you@wso2.com", "fire-marshal", "2027-06-01"))
	if err != nil {
		t.Fatalf("Fire Marshal after the withdrawal: %v", err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 1 {
		t.Fatalf("used = %d after the new claim, want 1", n)
	}
	// The first claim is done: a second withdrawal is refused and does not give the new claim's slot back.
	if c, err := withdraw(s, "you@wso2.com", first.ClaimNo); !errors.Is(err, repository.ErrStateConflict) || c != nil {
		t.Fatalf("second withdrawal = %+v, %v; want ErrStateConflict", c, err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 1 {
		t.Fatalf("used = %d after a refused withdrawal, want 1", n)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ?`, first.ID); n != 2 {
		t.Errorf("%d events on the withdrawn claim, want 2", n)
	}
	if _, err := withdraw(s, "you@wso2.com", again.ClaimNo); err != nil {
		t.Fatalf("withdraw the new claim: %v", err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 0 {
		t.Fatalf("used = %d with both claims withdrawn", n)
	}
}

// The slot is given back by the year of the date completed, and only when the claim took one: what the catalog
// says now is not asked (backend-spec §8.2).
func TestWithdrawFollowsTheClaimNotTheCatalog(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	limited := sendAs(t, s, "you@wso2.com", "fire-marshal", "2026-12-31")
	sendAs(t, s, "you@wso2.com", "fire-marshal", "2027-01-01")
	unlimited := sendAs(t, s, "you@wso2.com", "external-certification", "2027-03-02")

	// Fire Marshal loses its limit and the certification gains one, after both claims were sent.
	seed := claimSeed()
	for i := range seed.Activities {
		switch seed.Activities[i].ID {
		case "fire-marshal":
			seed.Activities[i].MaxPerYear = nil
		case "external-certification":
			seed.Activities[i].MaxPerYear = perYear(1)
		}
	}
	if err := s.SyncCatalog(ctx, seed); err != nil {
		t.Fatal(err)
	}
	held := sendAs(t, s, "you@wso2.com", "external-certification", "2027-04-01") // takes the certification's new slot
	if !held.CountsTowardLimit || unlimited.CountsTowardLimit || !limited.CountsTowardLimit {
		t.Fatalf("counts_toward_limit = limited %v, unlimited %v, held %v", limited.CountsTowardLimit, unlimited.CountsTowardLimit, held.CountsTowardLimit)
	}

	if _, err := withdraw(s, "you@wso2.com", limited.ClaimNo); err != nil {
		t.Fatal(err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2026); n != 0 {
		t.Errorf("2026 used = %d, want 0: the claim took a slot, whatever the catalog says now", n)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 1 {
		t.Errorf("2027 used = %d, want 1: a 2026 claim gives back a 2026 slot", n)
	}
	if _, err := withdraw(s, "you@wso2.com", unlimited.ClaimNo); err != nil {
		t.Fatal(err)
	}
	if n := used(t, db, "you@wso2.com", "external-certification", 2027); n != 1 {
		t.Errorf("certification used = %d, want 1: a claim that took no slot gives none back", n)
	}
}

// A claim that took a slot whose count is already 0 (drift) is still withdrawn: the count stays at 0 and the
// skip is logged by activity, not by person.
func TestWithdrawWithNoSlotToGiveBack(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, "you@wso2.com", "fire-marshal", "2027-03-02")
	if _, err := db.Exec(`UPDATE rw_claim_quota SET used = 0`); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	got, err := withdraw(s, "you@wso2.com", c.ClaimNo)
	if err != nil || got.Status != claims.StatusWithdrawn {
		t.Fatalf("withdraw = %+v, %v", got, err)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 0 {
		t.Errorf("used = %d, want 0 and never below", n)
	}
	if !strings.Contains(buf.String(), "quota_release_skipped") || !strings.Contains(buf.String(), "fire-marshal") || strings.Contains(buf.String(), "wso2.com") {
		t.Errorf("log = %s", buf.String())
	}
}

// A withdrawn hackathon claim lets the same name (spelled any way that gives the same key) be claimed again, by
// either hackathon activity; the name key is held by the new claim.
func TestWithdrawFreesHackathonName(t *testing.T) {
	db, s := openClaims(t)
	first := sendAs(t, s, "you@wso2.com", "hackathon-take-part", "2027-03-02")
	win := newClaim(t, s, "you@wso2.com", "hackathon-win", "2027-05-10")
	win.EventName, win.EventKey = "wso2  HACKATHON 2027!", claims.EventKey("wso2  HACKATHON 2027!")
	var held repository.ErrEventClaimed
	if _, err := send(s, win); !errors.As(err, &held) || held.ClaimNo != first.ClaimNo {
		t.Fatalf("Win before the withdrawal = %v, want ErrEventClaimed{%s}", err, first.ClaimNo)
	}

	if _, err := withdraw(s, "you@wso2.com", first.ClaimNo); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE claim_id = ?`, first.ID); n != 0 {
		t.Fatalf("%d name keys left on the withdrawn claim", n)
	}
	// The withdrawn claim still shows its name; only the key that guards it is gone.
	if got, err := s.ClaimDetail(context.Background(), "you@wso2.com", first.ClaimNo); err != nil || got.EventName != "WSO2 Hackathon, 2027" {
		t.Fatalf("withdrawn claim = %+v, %v", got, err)
	}
	won, err := send(s, win)
	if err != nil {
		t.Fatalf("Win after the withdrawal: %v", err)
	}
	if holder := scalar[string](t, db, `SELECT claim_id FROM rw_claim_event_keys WHERE user_email = 'you@wso2.com' AND year = 2027`); holder != won.ID {
		t.Errorf("the name is held by %s, want the new claim %s", holder, won.ID)
	}
	// A claim with no name has no key to delete, and another person's key is not touched.
	other := sendAs(t, s, "other@wso2.com", "hackathon-take-part", "2027-03-02")
	cert := sendAs(t, s, "you@wso2.com", "external-certification", "2027-03-02")
	if _, err := withdraw(s, "you@wso2.com", cert.ClaimNo); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE claim_id IN (?, ?)`, other.ID, won.ID); n != 2 {
		t.Errorf("%d name keys of other claims left, want 2", n)
	}
}

// Only a waiting claim can be withdrawn; someone else's and an unknown number are ErrNotFound. A refusal
// changes nothing: not the state, the count, the name key or the history.
func TestWithdrawRefusals(t *testing.T) {
	db, s := openClaims(t)
	ctx := context.Background()
	// One user's claims, left waiting, approved, rejected and approved with a hackathon name.
	waiting := sendAs(t, s, "you@wso2.com", "fire-marshal", "2027-03-02")
	approved := sendAs(t, s, "you@wso2.com", "onboarding-buddy", "2027-03-02")
	rejected := sendAs(t, s, "you@wso2.com", "onboarding-buddy", "2027-04-02")
	done := sendAs(t, s, "you@wso2.com", "hackathon-take-part", "2027-03-02")
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6), version = version + 1 WHERE id IN (?, ?)`, approved.ID, done.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE rw_claims SET status = 'REJECTED', decided_at = UTC_TIMESTAMP(6), version = version + 1 WHERE id = ?`, rejected.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := withdraw(s, "you@wso2.com", done.ClaimNo); !errors.Is(err, repository.ErrStateConflict) {
		t.Fatalf("withdraw an approved claim = %v", err)
	}
	snapshot := func() string {
		t.Helper()
		return fmt.Sprint(
			scalar[string](t, db, `SELECT GROUP_CONCAT(CONCAT(claim_no, ':', status, ':', version) ORDER BY id) FROM rw_claims`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events`),
			scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys`),
			scalar[int](t, db, `SELECT SUM(used) FROM rw_claim_quota`),
		)
	}
	before := snapshot()

	for name, tc := range map[string]struct {
		email, claimNo string
		want           error
	}{
		"approved":                {"you@wso2.com", approved.ClaimNo, repository.ErrStateConflict},
		"rejected":                {"you@wso2.com", rejected.ClaimNo, repository.ErrStateConflict},
		"approved with a name":    {"you@wso2.com", done.ClaimNo, repository.ErrStateConflict},
		"another user's, waiting": {"other@wso2.com", waiting.ClaimNo, repository.ErrNotFound},
		"another user's, decided": {"other@wso2.com", approved.ClaimNo, repository.ErrNotFound},
		"unknown":                 {"you@wso2.com", "RW-0999", repository.ErrNotFound},
		"empty":                   {"you@wso2.com", "", repository.ErrNotFound},
		"nobody":                  {"nobody@wso2.com", waiting.ClaimNo, repository.ErrNotFound},
	} {
		if c, err := withdraw(s, tc.email, tc.claimNo); !errors.Is(err, tc.want) || c != nil {
			t.Errorf("%s: %+v, %v; want %v", name, c, err, tc.want)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("refusals changed the data:\nbefore %s\nafter  %s", before, after)
	}
	// The one waiting claim is still withdrawable, and withdrawing it leaves the decided ones as they were.
	if _, err := withdraw(s, "you@wso2.com", waiting.ClaimNo); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*repository.Claim{approved, rejected, done} {
		if got, err := s.ClaimDetail(ctx, "you@wso2.com", c.ClaimNo); err != nil || got.Status == claims.StatusWithdrawn || len(got.History) != 1 {
			t.Errorf("%s = %+v, %v", c.ClaimNo, got, err)
		}
	}
}

// Parallel withdrawals of one claim: one succeeds, the rest see ErrStateConflict, and the claim gets one
// WITHDRAWN event, one version bump and its slot back once.
func TestWithdrawConflict(t *testing.T) {
	db, s := openClaims(t)
	c := sendAs(t, s, "you@wso2.com", "fire-marshal", "2027-03-02")
	sendAs(t, s, "you@wso2.com", "onboarding-buddy", "2027-03-02") // a slot of another activity: it must not be given back
	if _, err := db.Exec(`UPDATE rw_claim_quota SET used = used + 1 WHERE activity_id = 'fire-marshal'`); err != nil {
		t.Fatal(err)
	}
	// used is now 2 for a claim count of 1: a double decrement would show as 0, one as 1.

	out, errs := parallel(8, func(int) (*repository.Claim, error) { return withdraw(s, "you@wso2.com", c.ClaimNo) })
	ok, conflict := 0, 0
	for i, err := range errs {
		switch {
		case err == nil && out[i].Status == claims.StatusWithdrawn:
			ok++
		case errors.Is(err, repository.ErrStateConflict) && out[i] == nil:
			conflict++
		default:
			t.Errorf("withdrawal %d: %+v, %v", i, out[i], err)
		}
	}
	if ok != 1 || conflict != 7 {
		t.Fatalf("%d withdrawn, %d state_conflict; want 1 and 7", ok, conflict)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_events WHERE claim_id = ? AND type = 'WITHDRAWN'`, c.ID); n != 1 {
		t.Errorf("%d WITHDRAWN events, want 1", n)
	}
	if v := scalar[int](t, db, `SELECT version FROM rw_claims WHERE id = ?`, c.ID); v != c.Version+1 {
		t.Errorf("version = %d, want %d", v, c.Version+1)
	}
	if n := used(t, db, "you@wso2.com", "fire-marshal", 2027); n != 1 {
		t.Errorf("used = %d, want 1: the slot goes back once", n)
	}
	if n := used(t, db, "you@wso2.com", "onboarding-buddy", 2027); n != 1 {
		t.Errorf("onboarding buddy used = %d, want 1", n)
	}
}

// A withdrawal and a new send of the same hackathon name at the same moment never leave two keys or none for a
// live claim: either the send is refused (it ran first) or it takes the freed name.
func TestWithdrawRacesANewSend(t *testing.T) {
	db, s := openClaims(t)
	for round := range 5 {
		email := fmt.Sprintf("racer%d@wso2.com", round)
		first := sendAs(t, s, email, "hackathon-take-part", "2027-03-02")
		win := newClaim(t, s, email, "hackathon-win", "2027-05-10")
		_, errs := parallel(2, func(i int) (*repository.Claim, error) {
			if i == 0 {
				return withdraw(s, email, first.ClaimNo)
			}
			return send(s, win)
		})
		var held repository.ErrEventClaimed
		if errs[0] != nil {
			t.Fatalf("round %d: withdraw: %v", round, errs[0])
		}
		if errs[1] != nil && !errors.As(errs[1], &held) {
			t.Fatalf("round %d: send: %v", round, errs[1])
		}
		want := 0
		if errs[1] == nil {
			want = 1
		}
		if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys WHERE user_email = ?`, email); n != want {
			t.Fatalf("round %d: %d name keys, want %d (send error %v)", round, n, want, errs[1])
		}
	}
}

// quotaDrift compares the quota with what rw_claims says: for every (user, activity, year of the date completed)
// the rows of rw_claim_quota hold the number of waiting and approved claims that took a slot, and
// rw_claim_event_keys holds one row for each waiting or approved claim with a name, pointing at that claim.
func quotaDrift(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var drift []string
	rows, err := db.Query(`
		SELECT k.user_email, k.activity_id, k.year, k.used, COALESCE(c.n, 0)
		FROM (SELECT user_email, activity_id, year FROM rw_claim_quota
		      UNION
		      SELECT user_email, activity_id, YEAR(date_completed) FROM rw_claims
		      WHERE counts_toward_limit AND status IN ('WAITING', 'APPROVED')) g
		LEFT JOIN rw_claim_quota k ON (k.user_email, k.activity_id, k.year) = (g.user_email, g.activity_id, g.year)
		LEFT JOIN (SELECT user_email, activity_id, YEAR(date_completed) y, COUNT(*) n FROM rw_claims
		           WHERE counts_toward_limit AND status IN ('WAITING', 'APPROVED') GROUP BY 1, 2, 3) c
		       ON (c.user_email, c.activity_id, c.y) = (g.user_email, g.activity_id, g.year)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var email, activity string
		var year int
		var usedN sql.NullInt64
		var counted int
		if err := rows.Scan(&email, &activity, &year, &usedN, &counted); err != nil {
			t.Fatal(err)
		}
		if !usedN.Valid || int(usedN.Int64) != counted {
			drift = append(drift, fmt.Sprintf("%s %s %d: quota %v, claims %d", email, activity, year, usedN, counted))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// Independent of the claims' own flag: no user holds more waiting and approved claims of a limited activity
	// in a year than its limit, and no quota row is over it.
	over, err := db.Query(`
		SELECT c.user_email, c.activity_id, YEAR(c.date_completed), COUNT(*), a.max_per_year
		FROM rw_claims c JOIN rw_activities a ON a.id = c.activity_id
		WHERE a.max_per_year IS NOT NULL AND c.status IN ('WAITING', 'APPROVED')
		GROUP BY c.user_email, c.activity_id, YEAR(c.date_completed), a.max_per_year
		HAVING COUNT(*) > a.max_per_year
		UNION ALL
		SELECT q.user_email, q.activity_id, q.year, q.used, a.max_per_year
		FROM rw_claim_quota q JOIN rw_activities a ON a.id = q.activity_id
		WHERE a.max_per_year IS NOT NULL AND q.used > a.max_per_year`)
	if err != nil {
		t.Fatal(err)
	}
	defer over.Close()
	for over.Next() {
		var email, activity string
		var year, n, limit int
		if err := over.Scan(&email, &activity, &year, &n, &limit); err != nil {
			t.Fatal(err)
		}
		drift = append(drift, fmt.Sprintf("%s %s %d: %d held, over the limit of %d", email, activity, year, n, limit))
	}
	if err := over.Err(); err != nil {
		t.Fatal(err)
	}
	live := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE event_key IS NOT NULL AND status IN ('WAITING', 'APPROVED')`)
	keys := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys`)
	matched := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claim_event_keys k JOIN rw_claims c ON c.id = k.claim_id
		WHERE c.status IN ('WAITING', 'APPROVED') AND c.user_email = k.user_email AND c.event_key = k.event_key AND YEAR(c.date_completed) = k.year`)
	if keys != live || matched != live {
		drift = append(drift, fmt.Sprintf("name keys: %d rows, %d of them on live claims, %d live claims with a name", keys, matched, live))
	}
	return drift
}

// The quota and the name keys always equal a recount of the claims (backend-spec §8.3): after a seeded run of
// sends, approvals, withdrawals (of waiting and of decided claims) and refused sends, and after parallel bursts.
func TestQuotaMatchesClaims(t *testing.T) {
	db, s := openClaims(t)
	rng := rand.New(rand.NewSource(20271203))
	users := []string{"a@wso2.com", "b@wso2.com", "c@wso2.com"}
	activities := []string{"fire-marshal", "onboarding-buddy", "house-role", "external-certification", "hackathon-take-part", "hackathon-win"}
	dates := []string{"2026-12-30", "2027-01-05", "2027-06-15", "2028-01-02"}
	names := []string{"Code Fest", "Winter Jam", "WSO2 Hackathon, 2027"}
	mine := map[string][]*repository.Claim{}
	outcomes := map[string]int{}

	for step := range 240 {
		email := users[rng.Intn(len(users))]
		switch op := rng.Intn(10); {
		case op < 5: // send
			n := newClaim(t, s, email, activities[rng.Intn(len(activities))], dates[rng.Intn(len(dates))])
			if n.EventGroup != "" {
				n.EventName = names[rng.Intn(len(names))]
				n.EventKey = claims.EventKey(n.EventName)
			}
			c, err := send(s, n)
			var held repository.ErrEventClaimed
			switch {
			case err == nil:
				mine[email] = append(mine[email], c)
				outcomes["sent"]++
			case errors.Is(err, repository.ErrLimitReached):
				outcomes["limit_reached"]++
			case errors.As(err, &held):
				outcomes["event_already_claimed"]++
			default:
				t.Fatalf("step %d: send: %v", step, err)
			}
		case op < 7 && len(mine[email]) > 0: // approve a claim: it keeps its slot and its name
			c := mine[email][rng.Intn(len(mine[email]))]
			if _, err := db.Exec(`UPDATE rw_claims SET status = 'APPROVED', decided_at = UTC_TIMESTAMP(6), version = version + 1 WHERE id = ? AND status = 'WAITING'`, c.ID); err != nil {
				t.Fatal(err)
			}
		case len(mine[email]) > 0: // withdraw one, whatever its state
			c := mine[email][rng.Intn(len(mine[email]))]
			switch _, err := withdraw(s, email, c.ClaimNo); {
			case err == nil:
				outcomes["withdrawn"]++
			case errors.Is(err, repository.ErrStateConflict):
				outcomes["state_conflict"]++
			default:
				t.Fatalf("step %d: withdraw: %v", step, err)
			}
		}
		if step%40 == 39 {
			if d := quotaDrift(t, db); len(d) != 0 {
				t.Fatalf("after step %d (%v): %v", step, outcomes, d)
			}
		}
	}
	for _, want := range []string{"sent", "limit_reached", "event_already_claimed", "withdrawn", "state_conflict"} {
		if outcomes[want] == 0 {
			t.Errorf("the run never produced %q (%v): it does not cover the case", want, outcomes)
		}
	}

	// Parallel bursts: for each of several waiting claims, four withdrawals and four sends for the slot or the
	// name it frees, all at once. A withdrawal is ok exactly once per claim and a state_conflict otherwise; a send
	// is ok or refused for the limit or the name. Any other error (a deadlock that outlasted its retries, a
	// lock-wait timeout) fails the test.
	var targets []*repository.Claim
	for i, user := range users {
		targets = append(targets, sendAs(t, s, user, "fire-marshal", fmt.Sprintf("%d-03-02", 2030+i)))
		n := newClaim(t, s, user, "hackathon-take-part", fmt.Sprintf("%d-03-02", 2030+i))
		n.EventName, n.EventKey = "Burst", claims.EventKey("Burst")
		c, err := send(s, n)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, c)
	}
	isWithdrawal := func(i int) bool { return i/len(targets)%2 == 0 }
	_, errs := parallel(len(targets)*8, func(i int) (*repository.Claim, error) {
		c := targets[i%len(targets)]
		if isWithdrawal(i) {
			return withdraw(s, c.UserEmail, c.ClaimNo)
		}
		n := newClaim(t, s, c.UserEmail, c.ActivityID, c.DateCompleted.Format("2006-01-02"))
		if c.EventName != "" {
			n.EventName, n.EventKey = c.EventName, claims.EventKey(c.EventName)
		}
		return send(s, n)
	})
	withdrawn := make([]int, len(targets))
	for i, err := range errs {
		var held repository.ErrEventClaimed
		target := i % len(targets)
		switch {
		case isWithdrawal(i) && err == nil:
			withdrawn[target]++
		case isWithdrawal(i) && errors.Is(err, repository.ErrStateConflict):
		case !isWithdrawal(i) && (err == nil || errors.Is(err, repository.ErrLimitReached) || errors.As(err, &held)):
		default:
			t.Errorf("burst call %d (%s of %s): %v", i, map[bool]string{true: "withdraw", false: "send"}[isWithdrawal(i)], targets[target].ClaimNo, err)
		}
	}
	for i, n := range withdrawn {
		if n != 1 {
			t.Errorf("%s was withdrawn %d times, want once", targets[i].ClaimNo, n)
		}
	}
	if d := quotaDrift(t, db); len(d) != 0 {
		t.Fatalf("after the parallel bursts: %v", d)
	}
}

// A withdrawal and sends for the slot it frees, at the same moment, round after round. The withdrawal always
// succeeds. Either the sends ran first and all meet the full limit, or exactly one takes the freed slot; no
// deadlock or lock-wait error reaches the caller. Afterwards the count is the number of waiting and approved
// claims, one at most (the limit), whichever way the race went.
func TestWithdrawRacesSlotTakers(t *testing.T) {
	db, s := openClaims(t)
	const rounds, takers = 12, 3
	took := 0
	for round := range rounds {
		email := fmt.Sprintf("slot%d@wso2.com", round)
		held := sendAs(t, s, email, "fire-marshal", "2027-03-02")
		sends := make([]repository.NewClaim, takers)
		for i := range sends {
			sends[i] = newClaim(t, s, email, "fire-marshal", "2027-06-01")
		}
		out, errs := parallel(1+takers, func(i int) (*repository.Claim, error) {
			if i == 0 {
				return withdraw(s, email, held.ClaimNo)
			}
			// The later the round, the later the sends start, so both orders (sends first, withdrawal first) happen.
			time.Sleep(time.Duration(round) * 60 * time.Microsecond)
			return send(s, sends[i-1])
		})
		if errs[0] != nil || out[0].Status != claims.StatusWithdrawn {
			t.Fatalf("round %d: the withdrawal = %+v, %v", round, out[0], errs[0])
		}
		won := 0
		for i := 1; i <= takers; i++ {
			switch {
			case errs[i] == nil:
				won++
			case errors.Is(errs[i], repository.ErrLimitReached):
			default:
				t.Fatalf("round %d: send %d: %v", round, i, errs[i])
			}
		}
		live := scalar[int](t, db, `SELECT COUNT(*) FROM rw_claims WHERE user_email = ? AND activity_id = 'fire-marshal' AND status IN ('WAITING', 'APPROVED')`, email)
		if won > 1 || live != won || used(t, db, email, "fire-marshal", 2027) != won {
			t.Fatalf("round %d: %d sends took the slot, %d live claims, used %d; want one at most, and the same three numbers",
				round, won, live, used(t, db, email, "fire-marshal", 2027))
		}
		took += won
	}
	t.Logf("the freed slot went to a parallel send in %d of %d rounds", took, rounds)
}
