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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

func intp(n int) *int { return &n }

const claimant = "sam@wso2.com"

// The routes a claim can carry, by name. House 3 has a group; House 9 has none, so People Operations decides it.
// The last two cannot be read (a House claim with no House id, a kind this code does not know): they fail
// closed, so no viewer's queue holds them.
var routeNames = []string{"LEAD", "ORGANIZER", "HOUSE 3", "HOUSE 9", "PEOPLE_OPS", "HOUSE NO ID", "UNKNOWN KIND"}

var routes = map[string]Route{
	"LEAD":       {ClaimantEmail: claimant, Kind: catalog.ApproverLead, ApproverEmail: "lead@wso2.com"},
	"ORGANIZER":  {ClaimantEmail: claimant, Kind: catalog.ApproverOrganizer, ApproverEmail: "org@wso2.com"},
	"HOUSE 3":    {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(3)},
	"HOUSE 9":    {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(9)},
	"PEOPLE_OPS": {ClaimantEmail: claimant, Kind: catalog.ApproverPeopleOps},

	"HOUSE NO ID":  {ClaimantEmail: claimant, Kind: catalog.ApproverHouseOrPeopleOps},
	"UNKNOWN KIND": {ClaimantEmail: claimant, Kind: catalog.Approver("NEW_KIND"), ApproverEmail: "lead@wso2.com", HouseID: intp(3)},
}

// The queue each viewer works from: the routes RoutedTo is true for. The claimant holds every role and still
// sees none of their own claims.
func TestRoutedTo(t *testing.T) {
	grouped := []int{3}
	viewers := map[string]struct {
		v    Viewer
		want []string
	}{
		"lead":                  {Viewer{Email: "lead@wso2.com", GroupedHouses: grouped}, []string{"LEAD"}},
		"organizer":             {Viewer{Email: "org@wso2.com", GroupedHouses: grouped}, []string{"ORGANIZER"}},
		"house 3 organizer":     {Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}, []string{"HOUSE 3"}},
		"people ops":            {Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}, []string{"HOUSE 9", "PEOPLE_OPS"}},
		"people ops, house 3":   {Viewer{Email: "po3@wso2.com", PeopleOps: true, Houses: []int{3}, GroupedHouses: grouped}, []string{"HOUSE 3", "HOUSE 9", "PEOPLE_OPS"}},
		"stranger":              {Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, nil},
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
	if IsOwn(Viewer{Email: "lead@wso2.com"}, own) {
		t.Error("another person's claim is not own")
	}
}

func TestMayDecideAndView(t *testing.T) {
	grouped := []int{3}
	po := Viewer{Email: "po@wso2.com", PeopleOps: true, GroupedHouses: grouped}
	house3 := Viewer{Email: "h3@wso2.com", Houses: []int{3}, GroupedHouses: grouped}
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
		{"lead, own claim", Viewer{Email: "lead@wso2.com"}, Route{ClaimantEmail: "lead@wso2.com", Kind: catalog.ApproverLead, ApproverEmail: "lead@wso2.com"}, false, false},
		{"lead, claim routed to them", Viewer{Email: "lead@wso2.com"}, routes["LEAD"], true, true},
		{"house organizer, their house", house3, routes["HOUSE 3"], true, true},
		{"house organizer, ungrouped house", house3, routes["HOUSE 9"], false, false},
		{"stranger", Viewer{Email: "nobody@wso2.com", GroupedHouses: grouped}, routes["LEAD"], false, false},
		// Who decided keeps seeing the claim after losing the right to decide it (the group changed, or the
		// lead moved), but may not decide anything more.
		{"decider who left the house's group", Viewer{Email: "h3@wso2.com", GroupedHouses: grouped}, decidedBy(routes["HOUSE 3"], "h3@wso2.com"), false, true},
		{"decider who was the named lead", Viewer{Email: "old-lead@wso2.com"}, decidedBy(routes["LEAD"], "old-lead@wso2.com"), false, true},
		{"someone else decided", Viewer{Email: "nobody@wso2.com"}, decidedBy(routes["LEAD"], "lead@wso2.com"), false, false},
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

func TestRouteOf(t *testing.T) {
	t.Run("a claim with its decider", func(t *testing.T) {
		c := &repository.Claim{
			UserEmail: claimant, ApproverKind: catalog.ApproverHouseOrPeopleOps, HouseID: intp(3),
			DecidedByEmail: "h3@wso2.com",
		}
		r := RouteOf(c)
		if r.ClaimantEmail != claimant || r.Kind != catalog.ApproverHouseOrPeopleOps || r.HouseID == nil || *r.HouseID != 3 ||
			r.DecidedByEmail != "h3@wso2.com" || r.ApproverEmail != "" {
			t.Errorf("RouteOf = %+v", r)
		}
	})
	t.Run("a waiting claim with a named approver", func(t *testing.T) {
		c := &repository.Claim{UserEmail: claimant, ApproverKind: catalog.ApproverLead, ApproverEmail: "lead@wso2.com"}
		r := RouteOf(c)
		if r.ClaimantEmail != claimant || r.Kind != catalog.ApproverLead || r.ApproverEmail != "lead@wso2.com" ||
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
