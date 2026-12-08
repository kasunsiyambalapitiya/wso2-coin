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
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// A person is a named approver when any claim names them as its lead or its organizer. A claim routed to People
// Operations or a House names nobody, and an address that no claim names is not one.
func TestIsNamedApprover(t *testing.T) {
	ctx := context.Background()
	_, s := openClaims(t)

	check := func(email string, want bool) {
		t.Helper()
		got, err := s.IsNamedApprover(ctx, email)
		if err != nil || got != want {
			t.Errorf("IsNamedApprover(%q) = %v, %v; want %v", email, got, err, want)
		}
	}
	check("lead@wso2.com", false) // nothing sent yet

	// A People Operations claim and a House claim name no approver.
	for _, activity := range []string{"fire-marshal", "house-role"} {
		if _, err := send(s, newClaim(t, s, "sam@wso2.com", activity, "2027-02-01")); err != nil {
			t.Fatal(err)
		}
	}
	check("lead@wso2.com", false)
	check("sam@wso2.com", false)

	// A Lead claim names the lead.
	lead := newClaim(t, s, "sam@wso2.com", "external-certification", "2027-02-02")
	if _, err := send(s, lead); err != nil {
		t.Fatal(err)
	}
	check("lead@wso2.com", true)
	check("other@wso2.com", false)

	// An Organizer claim names the organizer the employee picked.
	organizer := newClaim(t, s, "sam@wso2.com", "onboarding-buddy", "2027-02-03")
	organizer.Approver = catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "organizer@wso2.com", Name: "Org Anizer"}
	organizer.OrganizerEmail = "organizer@wso2.com"
	if _, err := send(s, organizer); err != nil {
		t.Fatal(err)
	}
	check("organizer@wso2.com", true)
	check("other@wso2.com", false)

	// The columns compare exactly (utf8mb4_0900_bin): the stored address is lower case and trimmed, so callers
	// pass the token's lower-cased email.
	check("Lead@wso2.com", false)
	check("lead@wso2.com ", false)
	check("", false)
}

const claimant = "sam@wso2.com"

// approvalFixture is one test's claims. Sam sent a claim down each route; People Operations (po@) and the House 3
// organizer (h3@) each sent one of their own; one claim is withdrawn and one rejected. House 3 is the House with a
// group in these tests; House 9 has none.
type approvalFixture struct {
	db     *sql.DB
	s      *repository.Store
	claims map[string]*repository.Claim // by name
	names  []string                     // in the order they were sent, the oldest first
}

// fixtureNames is every claim of the fixture in the order it is sent.
var fixtureNames = []string{
	"lead", "organizer", "house3", "house9", "peopleOps1", "peopleOps2", "poOwn", "house3Own", "withdrawn", "rejected",
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	t.Helper()
	db, s := openClaims(t)
	f := &approvalFixture{db: db, s: s, claims: map[string]*repository.Claim{}}
	add := func(name string, n repository.NewClaim) *repository.Claim {
		t.Helper()
		c, err := send(s, n)
		if err != nil {
			t.Fatalf("send %s: %v", name, err)
		}
		f.claims[name] = c
		f.names = append(f.names, name)
		return c
	}
	house9 := newClaim(t, s, "tom@wso2.com", "house-role", "2027-02-04")
	house9.Approver = catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: &catalog.House{ID: 9, Name: "Griffin"}}
	organizer := newClaim(t, s, claimant, "onboarding-buddy", "2027-02-02")
	organizer.Approver = catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "org@wso2.com", Name: "Org Anizer"}
	organizer.OrganizerEmail = "org@wso2.com"

	add("lead", newClaim(t, s, claimant, "external-certification", "2027-02-01")) // LEAD, lead@
	add("organizer", organizer)                                                   // ORGANIZER, org@
	add("house3", newClaim(t, s, claimant, "house-role", "2027-02-03"))           // HOUSE_OR_PEOPLE_OPS, House 3
	add("house9", house9)                                                         // HOUSE_OR_PEOPLE_OPS, House 9
	add("peopleOps1", newClaim(t, s, claimant, "fire-marshal", "2027-02-05"))     // PEOPLE_OPS
	add("peopleOps2", newClaim(t, s, claimant, "hackathon-take-part", "2027-02-06"))
	add("poOwn", newClaim(t, s, "po@wso2.com", "fire-marshal", "2027-02-07"))   // PEOPLE_OPS, sent by po@
	add("house3Own", newClaim(t, s, "h3@wso2.com", "house-role", "2027-02-08")) // House 3, sent by its organizer
	withdrawn := add("withdrawn", newClaim(t, s, claimant, "external-certification", "2027-02-09"))
	if _, err := s.WithdrawClaim(context.Background(), claimant, withdrawn.ClaimNo, "Sam Fernando"); err != nil {
		t.Fatal(err)
	}
	add("rejected", newClaim(t, s, claimant, "external-certification", "2027-02-10"))
	f.decide(t, "rejected", claims.StatusRejected, "lead@wso2.com", "Nimal Perera", "Not job-related.", "2027-03-02 10:00:00.000000")
	return f
}

// decide fakes a decision at a time of the test's choosing (RejectClaim stamps the store's clock): the status,
// the decider and the time in one statement, as ck_claims_decided wants, and the history line.
func (f *approvalFixture) decide(t *testing.T, name, status, byEmail, byName, reason, at string) {
	t.Helper()
	var why any
	if reason != "" {
		why = reason
	}
	id := f.claims[name].ID
	if _, err := f.db.Exec(`UPDATE rw_claims SET status = ?, version = version + 1, decision_reason = ?, decided_by_email = ?,
		decided_by_name = ?, decided_at = ? WHERE id = ?`, status, why, byEmail, byName, at, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO rw_claim_events (claim_id, type, actor_email, actor_name, at) VALUES (?, ?, ?, ?, ?)`,
		id, status, byEmail, byName, at); err != nil {
		t.Fatal(err)
	}
}

// nos is the numbers of the named claims, in the order given.
func (f *approvalFixture) nos(names ...string) []string {
	out := []string{}
	for _, n := range names {
		out = append(out, f.claims[n].ClaimNo)
	}
	return out
}

// viewersFor is the people the queues are asked for, with grouped as the Houses that have a group. A House
// organizer is only one for a House that has a group.
func viewersFor(grouped []int) map[string]approvals.Viewer {
	organizes := func(houses ...int) []int {
		var out []int
		for _, h := range houses {
			if slices.Contains(grouped, h) {
				out = append(out, h)
			}
		}
		return out
	}
	return map[string]approvals.Viewer{
		"lead":                 {Email: "lead@wso2.com", GroupedHouses: grouped},
		"organizer":            {Email: "org@wso2.com", GroupedHouses: grouped},
		"house 3 organizer":    {Email: "h3@wso2.com", Houses: organizes(3), GroupedHouses: grouped},
		"house 9 organizer":    {Email: "h9@wso2.com", Houses: organizes(9), GroupedHouses: grouped},
		"people ops":           {Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped},
		"people ops, house 3":  {Email: "po3@wso2.com", PeopleOps: true, Houses: organizes(3), GroupedHouses: grouped},
		"stranger":             {Email: "nobody@wso2.com", GroupedHouses: grouped},
		"claimant, every role": {Email: claimant, PeopleOps: true, Houses: organizes(3, 9), GroupedHouses: grouped},
		"no address":           {GroupedHouses: grouped},
	}
}

// filterFor is the queue filter for v: what the handler builds from the token.
func filterFor(v approvals.Viewer) repository.QueueFilter {
	return repository.QueueFilter{Email: v.Email, PeopleOps: v.PeopleOps, Houses: v.Houses, GroupedHouses: v.GroupedHouses, Limit: 100}
}

func (f *approvalFixture) routed(t *testing.T, flt repository.QueueFilter) ([]repository.Claim, int) {
	t.Helper()
	items, total, err := f.s.RoutedQueue(context.Background(), flt)
	if err != nil {
		t.Fatal(err)
	}
	return items, total
}

func (f *approvalFixture) waiting(t *testing.T, flt repository.QueueFilter) ([]repository.Claim, int) {
	t.Helper()
	items, total, err := f.s.WaitingQueue(context.Background(), flt)
	if err != nil {
		t.Fatal(err)
	}
	return items, total
}

// wantQueue fails the test unless items are exactly the named claims, oldest first, and total is their number.
func (f *approvalFixture) wantQueue(t *testing.T, who string, items []repository.Claim, total int, names ...string) {
	t.Helper()
	f.wantPage(t, who, items, total, len(names), names...)
}

// wantPage is wantQueue for one page: items are the named claims and total is wantTotal, the size of the whole
// list.
func (f *approvalFixture) wantPage(t *testing.T, who string, items []repository.Claim, total, wantTotal int, names ...string) {
	t.Helper()
	if want := f.nos(names...); !reflect.DeepEqual(claimNos(items), want) || total != wantTotal {
		t.Errorf("%s: %v total %d; want %v total %d", who, claimNos(items), total, want, wantTotal)
	}
}

// Each person's queue is the waiting claims routed to them, the oldest first, once each: a lead's and an
// organizer's by name, a House organizer's by House, and People Operations' own kind and the Houses with no
// group. Nobody's own claim is in it. The claimant is People Operations and a House organizer and still has none
// of their own.
func TestRoutedQueue(t *testing.T) {
	f := newApprovalFixture(t)
	want := map[string][]string{
		"lead":                 {"lead"},
		"organizer":            {"organizer"},
		"house 3 organizer":    {"house3"}, // not house3Own: it is theirs
		"house 9 organizer":    {},         // House 9 has no group, so nobody organizes it
		"people ops":           {"house9", "peopleOps1", "peopleOps2"},
		"people ops, house 3":  {"house3", "house9", "peopleOps1", "peopleOps2", "poOwn", "house3Own"},
		"stranger":             {},
		"claimant, every role": {"house9", "poOwn", "house3Own"},
		"no address":           {},
	}
	for who, v := range viewersFor([]int{3}) {
		items, total := f.routed(t, filterFor(v))
		f.wantQueue(t, who, items, total, want[who]...)
		for _, c := range items {
			if c.Status != claims.StatusWaiting || c.UserName != "Sam Fernando" || c.CreatedAt.IsZero() || c.Version != 1 {
				t.Errorf("%s: queue item %+v is not a waiting claim with its claimant's name", who, c)
			}
			if c.Links != nil || c.Evidence != nil || c.History != nil {
				t.Errorf("%s: a queue item read its parts: %+v", who, c)
			}
		}
	}
}

// A House with no group is People Operations' to decide, so with no Houses grouped at all People Operations gets
// both House claims. The grouped list may be nil or empty.
func TestPeopleOpsQueueWithNoHouseGroups(t *testing.T) {
	f := newApprovalFixture(t)
	for _, grouped := range [][]int{nil, {}} {
		v := viewersFor(grouped)["people ops"]
		items, total := f.routed(t, filterFor(v))
		f.wantQueue(t, "people ops, no groups", items, total, "house3", "house9", "peopleOps1", "peopleOps2", "house3Own")
	}
}

// Nobody sees their own claim in a queue, People Operations included, and the House organizer's own House claim
// is not in their queue although it is routed to their House. Nor is it in the list of every waiting claim.
func TestOwnClaimNeverQueued(t *testing.T) {
	f := newApprovalFixture(t)
	for who, v := range map[string]approvals.Viewer{
		"people ops":           viewersFor([]int{3})["people ops"],
		"house 3 organizer":    viewersFor([]int{3})["house 3 organizer"],
		"claimant, every role": viewersFor([]int{3})["claimant, every role"],
	} {
		routed, _ := f.routed(t, filterFor(v))
		waiting, _ := f.waiting(t, filterFor(v))
		for name, list := range map[string][]repository.Claim{"queue": routed, "waiting": waiting} {
			if len(list) == 0 {
				t.Errorf("%s: the %s is empty", who, name)
			}
			for _, c := range list {
				if c.UserEmail == v.Email {
					t.Errorf("%s: %s %s is their own claim", who, name, c.ClaimNo)
				}
			}
		}
	}
	// The claims are real ones: the own claims are waiting and routed to those very roles.
	if po := f.claims["poOwn"]; po.Status != claims.StatusWaiting || po.ApproverKind != catalog.ApproverPeopleOps || po.UserEmail != "po@wso2.com" {
		t.Fatalf("poOwn = %+v", po)
	}
}

// The filters narrow the queue and its total; the total is the size before paging; a page is limit rows from
// offset. A retired activity or sub-category stays in the queue: its claims still wait.
func TestQueueFiltersAndOrder(t *testing.T) {
	f := newApprovalFixture(t)
	v := viewersFor([]int{3})["people ops, house 3"] // sees house3, house9, peopleOps1, peopleOps2, poOwn, house3Own
	for name, tc := range map[string]struct {
		activity, category string
		limit, offset      int
		want               []string
		total              int
	}{
		"no filter":                 {"", "", 100, 0, []string{"house3", "house9", "peopleOps1", "peopleOps2", "poOwn", "house3Own"}, 6},
		"activity":                  {"house-role", "", 100, 0, []string{"house3", "house9", "house3Own"}, 3},
		"category":                  {"", "culture", 100, 0, []string{"peopleOps1", "poOwn"}, 2},
		"category, learning":        {"", "learning", 100, 0, []string{"peopleOps2"}, 1},
		"both":                      {"fire-marshal", "culture", 100, 0, []string{"peopleOps1", "poOwn"}, 2},
		"both, apart":               {"fire-marshal", "learning", 100, 0, []string{}, 0},
		"unknown activity":          {"no-such-activity", "", 100, 0, []string{}, 0},
		"limit 1, offset 1":         {"house-role", "", 1, 1, []string{"house9"}, 3},
		"limit 2, offset 2":         {"", "", 2, 2, []string{"peopleOps1", "peopleOps2"}, 6},
		"limit 2, offset 5":         {"", "", 2, 5, []string{"house3Own"}, 6},
		"past the end":              {"", "", 2, 6, []string{}, 6},
		"past an INT must not wrap": {"", "", 2, 1<<32 + 1, []string{}, 6},
	} {
		flt := filterFor(v)
		flt.ActivityID, flt.CategoryID, flt.Limit, flt.Offset = tc.activity, tc.category, tc.limit, tc.offset
		items, total := f.routed(t, flt)
		f.wantPage(t, name, items, total, tc.total, tc.want...)
	}

	// Retired rows keep their claims in the queue and in the filters.
	if _, err := f.db.Exec(`UPDATE rw_activities SET active = FALSE WHERE id = 'fire-marshal'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE rw_subcategories SET active = FALSE WHERE id = 'safety'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE rw_categories SET active = FALSE WHERE id = 'culture'`); err != nil {
		t.Fatal(err)
	}
	flt := filterFor(v)
	flt.CategoryID = "culture"
	items, total := f.routed(t, flt)
	f.wantQueue(t, "retired category", items, total, "peopleOps1", "poOwn")
	flt.ActivityID = "fire-marshal"
	items, total = f.routed(t, flt)
	f.wantQueue(t, "retired activity", items, total, "peopleOps1", "poOwn")

	// The waiting list takes the same filters.
	wf := filterFor(viewersFor([]int{3})["people ops"])
	wf.CategoryID, wf.Limit, wf.Offset = "culture", 1, 1
	items, total = f.waiting(t, wf) // the culture claims waiting: organizer and peopleOps1; poOwn is the caller's
	f.wantPage(t, "waiting, culture, page 2", items, total, 2, "peopleOps1")
}

// The SQL filter and the rule in Go are two spellings of one rule (approvals.RoutedTo). For every claim, viewer
// and grouping: it is in the queue exactly when it is waiting and routed to the viewer.
func TestQueueMatchesRoutingRule(t *testing.T) {
	f := newApprovalFixture(t)
	read := map[string]*repository.Claim{}
	for _, name := range f.names {
		c, err := f.s.ClaimForApproval(context.Background(), f.claims[name].ClaimNo)
		if err != nil {
			t.Fatal(err)
		}
		read[name] = c
	}
	if read["withdrawn"].Status != claims.StatusWithdrawn || read["rejected"].Status != claims.StatusRejected {
		t.Fatalf("withdrawn is %s, rejected is %s", read["withdrawn"].Status, read["rejected"].Status)
	}
	for _, grouped := range [][]int{nil, {3}, {3, 9}} {
		for who, v := range viewersFor(grouped) {
			items, total := f.routed(t, filterFor(v))
			inQueue := map[string]bool{}
			for _, c := range items {
				inQueue[c.ClaimNo] = true
			}
			routed := 0
			for _, name := range f.names {
				c := read[name]
				want := c.Status == claims.StatusWaiting && approvals.RoutedTo(v, approvals.RouteOf(c))
				if inQueue[c.ClaimNo] != want {
					t.Errorf("grouped %v, %s, claim %s: in the queue %v, the rule says %v", grouped, who, name, inQueue[c.ClaimNo], want)
				}
				if want {
					routed++
				}
			}
			if len(items) != routed || total != routed {
				t.Errorf("grouped %v, %s: %d items, total %d; the rule routes %d", grouped, who, len(items), total, routed)
			}
		}
	}
}

// People Operations' list of everything: every waiting claim but the caller's, the oldest first, whoever it is
// routed to. A withdrawn or decided claim is not waiting.
func TestWaitingQueue(t *testing.T) {
	f := newApprovalFixture(t)
	all := []string{"lead", "organizer", "house3", "house9", "peopleOps1", "peopleOps2", "poOwn", "house3Own"}
	without := func(name string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == name })
	}
	for who, tc := range map[string]struct {
		email string
		want  []string
	}{
		"people ops":  {"po@wso2.com", without("poOwn")},
		"house 3":     {"h3@wso2.com", without("house3Own")},
		"claimant":    {claimant, []string{"house9", "poOwn", "house3Own"}},
		"nobody":      {"nobody@wso2.com", all},
		"empty email": {"", all},
	} {
		items, total := f.waiting(t, repository.QueueFilter{Email: tc.email, Limit: 100})
		f.wantQueue(t, who, items, total, tc.want...)
		for _, c := range items {
			if c.Status != claims.StatusWaiting || c.UserName != "Sam Fernando" {
				t.Errorf("%s: %+v is not a waiting claim with its claimant's name", who, c)
			}
		}
	}
	// A page, with the filters.
	items, total := f.waiting(t, repository.QueueFilter{Email: "po@wso2.com", Limit: 3, Offset: 2})
	f.wantPage(t, "page", items, total, 7, "house3", "house9", "peopleOps1")
	items, total = f.waiting(t, repository.QueueFilter{Email: "po@wso2.com", ActivityID: "house-role", CategoryID: "house", Limit: 100})
	f.wantQueue(t, "house-role", items, total, "house3", "house9", "house3Own")
}

// The queue, list and detail reads join each claim to its SUBMITTED event for the claimant's name, so a claim with
// two would be listed twice. A send writes exactly one, and neither a withdrawal nor a rejection adds another.
func TestEveryClaimHasOneSubmittedEvent(t *testing.T) {
	f := newApprovalFixture(t)
	lead := f.claims["lead"]
	if _, err := f.s.RejectClaim(context.Background(), lead.ID, lead.Version, repository.Decider{Email: "lead@wso2.com", Name: "Nimal Perera"}, "Not job-related."); err != nil {
		t.Fatal(err)
	}
	rows, err := f.db.Query(`SELECT c.id, COUNT(e.id) FROM rw_claims c
		LEFT JOIN rw_claim_events e ON e.claim_id = c.id AND e.type = 'SUBMITTED' GROUP BY c.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var id string
		var submitted int
		if err := rows.Scan(&id, &submitted); err != nil {
			t.Fatal(err)
		}
		if seen++; submitted != 1 {
			t.Errorf("claim %s has %d SUBMITTED events, want 1", id, submitted)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(fixtureNames) {
		t.Errorf("checked %d claims, want the fixture's %d", seen, len(fixtureNames))
	}
}

// A person's decisions, the newest decision first, of any outcome, with the total before paging. Nobody else's
// decisions, and no waiting or withdrawn claim, are in it.
func TestDecidedBy(t *testing.T) {
	f := newApprovalFixture(t)
	ctx := context.Background()
	// rejected is decided by lead@ at 2027-03-02 10:00. Add a later approval by lead@, an earlier one, and one by po@.
	f.decide(t, "lead", claims.StatusApproved, "lead@wso2.com", "Nimal Perera", "", "2027-03-03 09:00:00.000000")
	f.decide(t, "house3", claims.StatusApproved, "lead@wso2.com", "Nimal Perera", "", "2027-03-01 09:00:00.000000")
	f.decide(t, "peopleOps1", claims.StatusRejected, "po@wso2.com", "Kamal Dias", "Needs a receipt.", "2027-03-02 12:00:00.000000")

	for name, tc := range map[string]struct {
		email         string
		limit, offset int
		want          []string
		total         int
	}{
		"lead, newest first": {"lead@wso2.com", 50, 0, []string{"lead", "rejected", "house3"}, 3},
		"page 1":             {"lead@wso2.com", 2, 0, []string{"lead", "rejected"}, 3},
		"page 2":             {"lead@wso2.com", 2, 2, []string{"house3"}, 3},
		"past the end":       {"lead@wso2.com", 2, 3, []string{}, 3},
		"past an INT":        {"lead@wso2.com", 2, 1<<32 + 1, []string{}, 3},
		"people ops":         {"po@wso2.com", 50, 0, []string{"peopleOps1"}, 1},
		"nobody":             {"nobody@wso2.com", 50, 0, []string{}, 0},
		"claimant":           {claimant, 50, 0, []string{}, 0},
		"no address":         {"", 50, 0, []string{}, 0},
		"case counts":        {"Lead@wso2.com", 50, 0, []string{}, 0},
	} {
		items, total, err := f.s.DecidedBy(ctx, tc.email, tc.limit, tc.offset)
		if err != nil || total != tc.total || !reflect.DeepEqual(claimNos(items), f.nos(tc.want...)) {
			t.Errorf("%s: %v total %d, %v; want %v total %d", name, claimNos(items), total, err, f.nos(tc.want...), tc.total)
		}
	}
	items, _, err := f.s.DecidedBy(ctx, "lead@wso2.com", 50, 0)
	if err != nil || len(items) != 3 {
		t.Fatalf("DecidedBy(lead) = %d items, %v; want 3, nil", len(items), err)
	}
	rejected := items[1]
	if rejected.Status != claims.StatusRejected || rejected.DecisionReason != "Not job-related." || rejected.DecidedByName != "Nimal Perera" ||
		rejected.DecidedByEmail != "lead@wso2.com" || rejected.DecidedAt == nil || rejected.UserName != "Sam Fernando" || rejected.Version != 2 {
		t.Errorf("a decided item = %+v", rejected)
	}
}

// One claim for its approver, whoever sent it: its claimant's name from the SUBMITTED event, the decider, links,
// files and history. An unknown number is ErrNotFound. Every other read of a claim fills the name too.
func TestClaimForApproval(t *testing.T) {
	f := newApprovalFixture(t)
	ctx := context.Background()
	f1, f2 := upload(1, claimant), upload(2, claimant)
	for _, u := range []repository.Upload{f1, f2} {
		if err := f.s.CreateUpload(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	n := newClaim(t, f.s, claimant, "fire-marshal", "2026-05-01")
	sent, err := send(f.s, n, f1.ID, f2.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.claims["evidence"] = sent
	f.decide(t, "evidence", claims.StatusRejected, "po@wso2.com", "Kamal Dias", "Needs a receipt.", "2027-03-02 12:00:00.000000")

	got, err := f.s.ClaimForApproval(ctx, sent.ClaimNo)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != sent.ID || got.ClaimNo != sent.ClaimNo || got.UserEmail != claimant || got.UserName != "Sam Fernando" ||
		got.Status != claims.StatusRejected || got.Version != 2 || got.DecisionReason != "Needs a receipt." ||
		got.DecidedByEmail != "po@wso2.com" || got.DecidedByName != "Kamal Dias" || got.DecidedAt == nil ||
		got.ApproverKind != catalog.ApproverPeopleOps || got.ActivityID != "fire-marshal" {
		t.Fatalf("claim = %+v", got)
	}
	if !reflect.DeepEqual(got.Links, links) || len(got.Evidence) != 2 || got.Evidence[0].BlobPath != f1.BlobPath || got.Evidence[1].BlobPath != f2.BlobPath {
		t.Fatalf("parts = links %v, evidence %+v", got.Links, got.Evidence)
	}
	if len(got.History) != 2 || got.History[0].Type != repository.EventSubmitted || got.History[0].ActorEmail != claimant ||
		got.History[0].ActorName != "Sam Fernando" || got.History[1].Type != repository.EventRejected ||
		got.History[1].ActorEmail != "po@wso2.com" || got.History[1].ActorName != "Kamal Dias" {
		t.Fatalf("history = %+v", got.History)
	}
	// It is nobody's own: the claimant reads it the same way, and an unknown number is not found.
	for _, no := range []string{"RW-0999", "RW-12345", "", "rw-0001"} {
		if c, err := f.s.ClaimForApproval(ctx, no); !errors.Is(err, repository.ErrNotFound) || c != nil {
			t.Errorf("%q: %+v, %v; want ErrNotFound", no, c, err)
		}
	}

	// A claim sent with no name has none ("" for NULL), whatever reads it.
	nameless := newClaim(t, f.s, "kim@wso2.com", "external-certification", "2027-04-01")
	nameless.UserName = ""
	nc, err := send(f.s, nameless)
	if err != nil || nc.UserName != "" {
		t.Fatalf("nameless send = %+v, %v", nc, err)
	}
	if c, err := f.s.ClaimForApproval(ctx, nc.ClaimNo); err != nil || c.UserName != "" {
		t.Errorf("nameless claim for approval = %+v, %v", c, err)
	}

	// Every read of a claim fills UserName from the SUBMITTED event: the send, the claimant's own detail, the
	// replay and the claimant's list.
	if sent.UserName != "Sam Fernando" {
		t.Errorf("InsertClaim UserName = %q", sent.UserName)
	}
	if c, err := f.s.ClaimDetail(ctx, claimant, sent.ClaimNo); err != nil || c.UserName != "Sam Fernando" {
		t.Errorf("ClaimDetail = %+v, %v", c, err)
	}
	if c, err := f.s.ClaimByRequest(ctx, claimant, n.ClientRequestID); err != nil || c.UserName != "Sam Fernando" {
		t.Errorf("ClaimByRequest = %+v, %v", c, err)
	}
	list, _, _, err := f.s.ListClaims(ctx, claimant, "", 50, 0)
	if err != nil || len(list) == 0 {
		t.Fatalf("ListClaims = %v, %v", claimNos(list), err)
	}
	for _, c := range list {
		if c.UserName != "Sam Fernando" {
			t.Errorf("ListClaims item %s UserName = %q", c.ClaimNo, c.UserName)
		}
	}
}
