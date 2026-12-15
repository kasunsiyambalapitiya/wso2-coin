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

package approvals

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

func intp(n int) *int { return &n }

const claimant = "sam@example.com"

// The routes a claim can carry, by name. House 3 has a group; House 9 has none, so People Operations decides it.
// The last two cannot be read (a House claim with no House id, a kind this code does not know): they fail
// closed, so no viewer's queue holds them.
var routeNames = []string{"LEAD", "ORGANIZER", "HOUSE 3", "HOUSE 9", "PEOPLE_OPS", "HOUSE NO ID", "UNKNOWN KIND"}

var routes = map[string]Route{
	"LEAD":       {ClaimantEmail: claimant, Kind: catalog.ApproverLead, ApproverEmail: "lead@example.com"},
	"ORGANIZER":  {ClaimantEmail: claimant, Kind: catalog.ApproverOrganizer, ApproverEmail: "org@example.com"},
	"HOUSE 3":    {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(3)},
	"HOUSE 9":    {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(9)},
	"PEOPLE_OPS": {ClaimantEmail: claimant, Kind: catalog.ApproverPeopleOps},

	"HOUSE NO ID":  {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps},
	"UNKNOWN KIND": {ClaimantEmail: claimant, Kind: catalog.Approver("NEW_KIND"), ApproverEmail: "lead@example.com", HouseID: intp(3)},
}

// The queue each viewer works from: the routes RoutedTo is true for. The claimant holds every role and still
// sees none of their own claims.
func TestRoutedTo(t *testing.T) {
	grouped := []int{3}
	viewers := map[string]struct {
		v    Viewer
		want []string
	}{
		"lead":                  {Viewer{Email: "lead@example.com", GroupedHouses: grouped}, []string{"LEAD"}},
		"organizer":             {Viewer{Email: "org@example.com", GroupedHouses: grouped}, []string{"ORGANIZER"}},
		"house 3 organizer":     {Viewer{Email: "h3@example.com", Houses: []int{3}, GroupedHouses: grouped}, []string{"HOUSE 3"}},
		"people ops":            {Viewer{Email: "po@example.com", PeopleOps: true, GroupedHouses: grouped}, []string{"HOUSE 9", "PEOPLE_OPS"}},
		"people ops, house 3":   {Viewer{Email: "po3@example.com", PeopleOps: true, Houses: []int{3}, GroupedHouses: grouped}, []string{"HOUSE 3", "HOUSE 9", "PEOPLE_OPS"}},
		"stranger":              {Viewer{Email: "nobody@example.com", GroupedHouses: grouped}, nil},
		"claimant, every role":  {Viewer{Email: claimant, PeopleOps: true, Houses: []int{3}, GroupedHouses: grouped}, nil},
		"nobody has an address": {Viewer{GroupedHouses: grouped}, nil},
	}
	for name, vc := range viewers {
		for _, rn := range routeNames {
			got := RoutedTo(vc.v, routes[rn])
			if want := slices.Contains(vc.want, rn); got != want {
				t.Errorf("%s, route %s: RoutedTo = %v, want %v", name, rn, got, want)
			}
		}
	}
}

// A claim whose named approver is its own claimant is routed to nobody by name, and IsOwn tells why.
func TestRoutedToNeverOwn(t *testing.T) {
	own := Route{ClaimantEmail: claimant, Kind: catalog.ApproverLead, ApproverEmail: claimant}
	v := Viewer{Email: claimant}
	if !IsOwn(v, own) || RoutedTo(v, own) || MayDecide(v, own) || MayView(v, own) {
		t.Errorf("own claim: IsOwn %v, RoutedTo %v, MayDecide %v, MayView %v; want true, false, false, false",
			IsOwn(v, own), RoutedTo(v, own), MayDecide(v, own), MayView(v, own))
	}
	if IsOwn(Viewer{Email: "lead@example.com"}, own) {
		t.Error("another person's claim is not own")
	}
}

func TestMayDecideAndView(t *testing.T) {
	grouped := []int{3}
	po := Viewer{Email: "po@example.com", PeopleOps: true, GroupedHouses: grouped}
	house3 := Viewer{Email: "h3@example.com", Houses: []int{3}, GroupedHouses: grouped}
	decidedBy := func(r Route, email string) Route { r.DecidedByEmail = email; return r }

	for _, tc := range []struct {
		name         string
		v            Viewer
		r            Route
		decide, view bool
	}{
		{"people ops, lead's claim", po, routes["LEAD"], true, true},
		{"people ops, organizer's claim", po, routes["ORGANIZER"], true, true},
		{"people ops, grouped house", po, routes["HOUSE 3"], true, true},
		{"people ops, ungrouped house", po, routes["HOUSE 9"], true, true},
		{"people ops, people ops claim", po, routes["PEOPLE_OPS"], true, true},
		{"people ops, own claim", Viewer{Email: claimant, PeopleOps: true, GroupedHouses: grouped}, routes["PEOPLE_OPS"], false, false},
		{"lead, own claim", Viewer{Email: "lead@example.com"}, Route{ClaimantEmail: "lead@example.com", Kind: catalog.ApproverLead, ApproverEmail: "lead@example.com"}, false, false},
		{"lead, claim routed to them", Viewer{Email: "lead@example.com"}, routes["LEAD"], true, true},
		{"house organizer, their house", house3, routes["HOUSE 3"], true, true},
		{"house organizer, ungrouped house", house3, routes["HOUSE 9"], false, false},
		{"stranger", Viewer{Email: "nobody@example.com", GroupedHouses: grouped}, routes["LEAD"], false, false},
		// Who decided keeps seeing the claim after losing the right to decide it (the group changed, or the
		// lead moved), but may not decide anything more.
		{"decider who left the house's group", Viewer{Email: "h3@example.com", GroupedHouses: grouped}, decidedBy(routes["HOUSE 3"], "h3@example.com"), false, true},
		{"decider who was the named lead", Viewer{Email: "old-lead@example.com"}, decidedBy(routes["LEAD"], "old-lead@example.com"), false, true},
		{"someone else decided", Viewer{Email: "nobody@example.com"}, decidedBy(routes["LEAD"], "lead@example.com"), false, false},
		{"nobody decided, viewer has no address", Viewer{}, routes["LEAD"], false, false},
		{"own claim, even when it names the viewer as decider", Viewer{Email: claimant}, decidedBy(routes["LEAD"], claimant), false, false},
	} {
		if got := MayDecide(tc.v, tc.r); got != tc.decide {
			t.Errorf("%s: MayDecide = %v, want %v", tc.name, got, tc.decide)
		}
		if got := MayView(tc.v, tc.r); got != tc.view {
			t.Errorf("%s: MayView = %v, want %v", tc.name, got, tc.view)
		}
	}
}

// TM-20: the files of a claim are signed on the approver routes only for someone who may decide it, only while it
// waits or for less than 30 days after its decision, and never once it is withdrawn.
func TestMayOpenEvidence(t *testing.T) {
	now := time.Date(2027, 4, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	claim := func(status string, decidedAt *time.Time, decidedBy string) *repository.Claim {
		return &repository.Claim{UserEmail: claimant, Status: status, ApproverKind: catalog.ApproverLead,
			ApproverEmail: "lead@example.com", DecidedAt: decidedAt, DecidedByEmail: decidedBy}
	}
	lead := Viewer{Email: "lead@example.com"}
	po := Viewer{Email: "po@example.com", PeopleOps: true}
	formerPO := Viewer{Email: "po@example.com"} // decided as People Operations, and no longer in the group
	for name, tc := range map[string]struct {
		v    Viewer
		c    *repository.Claim
		want bool
	}{
		"waiting, routed":                  {lead, claim(claims.StatusWaiting, nil, ""), true},
		"waiting, people ops":              {po, claim(claims.StatusWaiting, nil, ""), true},
		"approved yesterday":               {lead, claim(claims.StatusApproved, ago(24*time.Hour), "lead@example.com"), true},
		"rejected 29 days ago":             {po, claim(claims.StatusRejected, ago(29*24*time.Hour), "po@example.com"), true},
		"just inside the window":           {lead, claim(claims.StatusApproved, ago(EvidenceWindow-time.Second), "lead@example.com"), true},
		"exactly 30 days after":            {lead, claim(claims.StatusApproved, ago(EvidenceWindow), "lead@example.com"), false},
		"rejected 31 days ago":             {po, claim(claims.StatusRejected, ago(31*24*time.Hour), "po@example.com"), false},
		"decided with no decided_at":       {lead, claim(claims.StatusApproved, nil, "lead@example.com"), false},
		"withdrawn":                        {po, claim(claims.StatusWithdrawn, nil, ""), false},
		"withdrawn, routed":                {lead, claim(claims.StatusWithdrawn, nil, ""), false},
		"decider who lost the role":        {formerPO, claim(claims.StatusRejected, ago(time.Hour), "po@example.com"), false},
		"not routed, not people ops":       {Viewer{Email: "other@example.com"}, claim(claims.StatusWaiting, nil, ""), false},
		"own claim, though people ops":     {Viewer{Email: claimant, PeopleOps: true}, claim(claims.StatusWaiting, nil, ""), false},
		"a status this code does not know": {po, claim("ARCHIVED", ago(time.Hour), "po@example.com"), false},
	} {
		if got := MayOpenEvidence(tc.v, tc.c, now); got != tc.want {
			t.Errorf("%s: MayOpenEvidence = %v, want %v", name, got, tc.want)
		}
	}
	// The decider who lost the role still views the claim: only its files are kept from them.
	if !MayView(formerPO, RouteOf(claim(claims.StatusRejected, ago(time.Hour), "po@example.com"))) {
		t.Error("the former decider can no longer view the claim")
	}
}

func TestRouteOf(t *testing.T) {
	t.Run("a claim with its decider", func(t *testing.T) {
		c := &repository.Claim{
			UserEmail: claimant, ApproverKind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(3),
			DecidedByEmail: "h3@example.com",
		}
		r := RouteOf(c)
		if r.ClaimantEmail != claimant || r.Kind != catalog.ApproverHouseOrPeopleOps || r.HouseID == nil || *r.HouseID != 3 ||
			r.DecidedByEmail != "h3@example.com" || r.ApproverEmail != "" {
			t.Errorf("RouteOf = %+v", r)
		}
	})
	t.Run("a waiting claim with a named approver", func(t *testing.T) {
		c := &repository.Claim{UserEmail: claimant, ApproverKind: catalog.ApproverLead, ApproverEmail: "lead@example.com"}
		r := RouteOf(c)
		if r.ClaimantEmail != claimant || r.Kind != catalog.ApproverLead || r.ApproverEmail != "lead@example.com" ||
			r.HouseID != nil || r.DecidedByEmail != "" {
			t.Errorf("RouteOf = %+v", r)
		}
	})
}

func TestCheckReason(t *testing.T) {
	sinhala := strings.Repeat("ශ", 500) // 1,500 bytes: the limit counts characters

	for _, tc := range []struct {
		name, raw, want, code string
	}{
		{"trimmed", "  Not job-related \n", "Not job-related", ""},
		{"500 characters", sinhala, sinhala, ""},
		{"500 characters between spaces", "\t " + sinhala + " \n", sinhala, ""},
		{"501 characters", sinhala + "ශ", "", CodeReasonTooLong},
		{"501 ASCII characters", strings.Repeat("a", 501), "", CodeReasonTooLong},
		{"empty", "", "", CodeReasonRequired},
		{"only spaces", "   ", "", CodeReasonRequired},
		{"only whitespace of every kind", " \t\r\n 　", "", CodeReasonRequired},
	} {
		got, err := CheckReason(tc.raw)
		if tc.code == "" {
			if err != nil || got != tc.want {
				t.Errorf("%s: CheckReason = %q, %v; want %q, nil", tc.name, got, err, tc.want)
			}
			continue
		}
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != tc.code || ae.Message == "" || got != "" {
			t.Errorf("%s: CheckReason = %q, %v; want an *Error with code %s and no reason", tc.name, got, err, tc.code)
		}
	}
}
