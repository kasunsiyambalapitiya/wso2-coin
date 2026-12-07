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
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
)

// A new claim's email goes to the lead or organizer by name, to a House's mailing list when the House has an
// approver group, and to People Operations otherwise (plan's call 9). A House with a group but no address, and a
// House with no group at all, both fall back to People Operations; an address set for a House with no group is
// never used, because People Operations decides that House's claims.
func TestRecipients(t *testing.T) {
	house := func(id int) catalog.Resolved {
		return catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: &catalog.House{ID: id, Name: "Phoenix"}}
	}
	lead := catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@wso2.com", Name: "Nimal Perera"}
	organizer := catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "org@wso2.com", Name: "Org Anizer"}
	peopleOps := catalog.Resolved{Kind: catalog.ApproverPeopleOps}

	r := Recipients{
		PeopleOps:     "people-ops@wso2.com",
		HouseEmails:   map[int]string{3: "house-3@wso2.com", 9: "house-9@wso2.com"}, // 9 has an address but no group
		GroupedHouses: map[int]bool{3: true, 4: true},                               // 4 has a group but no address
	}
	noPeopleOps := Recipients{HouseEmails: r.HouseEmails, GroupedHouses: r.GroupedHouses}

	for _, tc := range []struct {
		name string
		r    Recipients
		in   catalog.Resolved
		want string
	}{
		{"lead", r, lead, "lead@wso2.com"},
		{"organizer", r, organizer, "org@wso2.com"},
		{"people ops", r, peopleOps, "people-ops@wso2.com"},
		{"House with a group and an address", r, house(3), "house-3@wso2.com"},
		{"House with a group and no address", r, house(4), "people-ops@wso2.com"},
		{"House with no group, though it has an address", r, house(9), "people-ops@wso2.com"},
		{"House with neither", r, house(5), "people-ops@wso2.com"},
		{"House claim with no House", r, catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps}, "people-ops@wso2.com"},
		// An unset People Operations address is "": nothing is sent for what is theirs.
		{"people ops, no address", noPeopleOps, peopleOps, ""},
		{"House with a group and no address, no People Operations address", noPeopleOps, house(4), ""},
		{"House with no group, no People Operations address", noPeopleOps, house(9), ""},
		{"House with a group and an address, no People Operations address", noPeopleOps, house(3), "house-3@wso2.com"},
		{"lead, no People Operations address", noPeopleOps, lead, "lead@wso2.com"},
		// The kinds a claim never records have no mailbox.
		{"automatic", r, catalog.Resolved{Kind: catalog.ApproverAutomatic}, ""},
		{"organizer or people ops", r, catalog.Resolved{Kind: catalog.ApproverOrganizerOrPeopleOps, Email: "org@wso2.com"}, ""},
		{"unknown kind", r, catalog.Resolved{Kind: catalog.Approver("NEW_KIND"), Email: "x@wso2.com"}, ""},
		// The zero value is safe to ask: no maps, no addresses.
		{"zero value, lead", Recipients{}, lead, "lead@wso2.com"},
		{"zero value, House", Recipients{}, house(3), ""},
	} {
		if got := tc.r.For(tc.in); got != tc.want {
			t.Errorf("%s: For = %q, want %q", tc.name, got, tc.want)
		}
	}
}
