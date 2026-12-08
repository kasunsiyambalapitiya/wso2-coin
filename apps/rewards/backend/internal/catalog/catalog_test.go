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

package catalog

import (
	"strings"
	"testing"
)

func TestResolveApprover(t *testing.T) {
	lead := &Person{Email: "lead@wso2.com", Name: "Nimal Perera"}
	org := &Person{Email: "org@wso2.com", Name: "Amaya Silva"}
	house := &House{ID: 7, Name: "Phoenix"}
	unnamedHouse := &House{ID: 7}

	tests := []struct {
		name      string
		approver  Approver
		lead      *Person
		house     *House
		organizer *Person
		want      Resolved
	}{
		{"lead with a lead", ApproverLead, lead, nil, nil, Resolved{Kind: ApproverLead, Email: lead.Email, Name: lead.Name}},
		// submit refuses a Lead claim with no lead before this runs (no_lead); the fallback is only the safe
		// answer, so a LEAD claim is never recorded with no approver.
		{"lead without a lead (submit refuses first)", ApproverLead, nil, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"lead with an empty-email lead", ApproverLead, &Person{Name: "No Email"}, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"lead ignores house and organizer", ApproverLead, lead, house, org, Resolved{Kind: ApproverLead, Email: lead.Email, Name: lead.Name}},
		{"house with a house", ApproverHouseOrPeopleOps, nil, house, nil, Resolved{Kind: ApproverHouseOrPeopleOps, House: house}},
		{"house with an unnamed house", ApproverHouseOrPeopleOps, nil, unnamedHouse, nil, Resolved{Kind: ApproverHouseOrPeopleOps, House: unnamedHouse}},
		{"house without a house", ApproverHouseOrPeopleOps, nil, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"house ignores lead and organizer", ApproverHouseOrPeopleOps, lead, house, org, Resolved{Kind: ApproverHouseOrPeopleOps, House: house}},
		{"organizer with an organizer", ApproverOrganizer, nil, nil, org, Resolved{Kind: ApproverOrganizer, Email: org.Email, Name: org.Name}},
		{"organizer without an organizer", ApproverOrganizer, nil, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"organizer with an empty-email organizer", ApproverOrganizer, nil, nil, &Person{Name: "No Email"}, Resolved{Kind: ApproverPeopleOps}},
		{"organizer ignores lead and house", ApproverOrganizer, lead, house, org, Resolved{Kind: ApproverOrganizer, Email: org.Email, Name: org.Name}},
		{"organizer-or-people-ops with an organizer", ApproverOrganizerOrPeopleOps, nil, nil, org, Resolved{Kind: ApproverOrganizer, Email: org.Email, Name: org.Name}},
		{"organizer-or-people-ops without an organizer", ApproverOrganizerOrPeopleOps, nil, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"people ops", ApproverPeopleOps, nil, nil, nil, Resolved{Kind: ApproverPeopleOps}},
		{"people ops ignores everyone else", ApproverPeopleOps, lead, house, org, Resolved{Kind: ApproverPeopleOps}},
		// An automatic activity is refused before it gets here (backend-spec §8.1 step 3); if one ever does,
		// the safe answer is People Operations.
		{"automatic", ApproverAutomatic, lead, house, org, Resolved{Kind: ApproverPeopleOps}},
		{"unknown kind", Approver("BOGUS"), lead, house, org, Resolved{Kind: ApproverPeopleOps}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveApprover(tc.approver, tc.lead, tc.house, tc.organizer)
			if got.Kind != tc.want.Kind || got.Email != tc.want.Email || got.Name != tc.want.Name {
				t.Errorf("got {%s %q %q}, want {%s %q %q}",
					got.Kind, got.Email, got.Name, tc.want.Kind, tc.want.Email, tc.want.Name)
			}
			if (got.House == nil) != (tc.want.House == nil) || (got.House != nil && *got.House != *tc.want.House) {
				t.Errorf("house: got %v, want %v", got.House, tc.want.House)
			}
			// The claims table pins this: CHECK ((approver_kind = 'HOUSE_OR_PEOPLE_OPS') = (house_id IS NOT NULL)).
			if (got.House != nil) != (got.Kind == ApproverHouseOrPeopleOps) {
				t.Errorf("kind %s with house %v breaks the house/kind invariant", got.Kind, got.House)
			}
			// The resolved kind is one the claims table accepts, never the activity's AUTOMATIC or
			// ORGANIZER_OR_PEOPLE_OPS.
			switch got.Kind {
			case ApproverLead, ApproverOrganizer, ApproverPeopleOps, ApproverHouseOrPeopleOps:
			default:
				t.Errorf("resolved kind %s is not a claim approver kind", got.Kind)
			}
		})
	}
}

func TestTakesOrganizer(t *testing.T) {
	want := map[Approver]bool{
		ApproverOrganizer: true, ApproverOrganizerOrPeopleOps: true,
		ApproverLead: false, ApproverPeopleOps: false, ApproverHouseOrPeopleOps: false, ApproverAutomatic: false,
		Approver("BOGUS"): false,
	}
	for a, w := range want {
		if got := TakesOrganizer(a); got != w {
			t.Errorf("TakesOrganizer(%s) = %v, want %v", a, got, w)
		}
	}
}

func TestApproverValid(t *testing.T) {
	for _, a := range []Approver{
		ApproverLead, ApproverPeopleOps, ApproverHouseOrPeopleOps,
		ApproverOrganizer, ApproverOrganizerOrPeopleOps, ApproverAutomatic,
	} {
		if !a.Valid() {
			t.Errorf("%s should be valid", a)
		}
	}
	for _, a := range []Approver{"", "lead", "BOGUS", "LEAD "} {
		if a.Valid() {
			t.Errorf("%q should not be valid", a)
		}
	}
}

// A slug is lower-case letters and digits in runs split by single hyphens, at most 64 characters (the width of
// an id column).
func TestValidSlug(t *testing.T) {
	for _, ok := range []string{"fire-marshal", "a", "a1", "7", "house-roles", "a-b-c", "external-certification-2", strings.Repeat("a", 64)} {
		if !ValidSlug(ok) {
			t.Errorf("ValidSlug(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{
		"", "Fire", "fire-Marshal", "a--b", "-a", "a-", "-", "a_b", "x_y", "Bad Slug", "a b", " a", "a ", "a\n", "a/b", "a.b",
		"é", "ａ", strings.Repeat("a", 65), strings.Repeat("a", 63) + "-b",
	} {
		if ValidSlug(bad) {
			t.Errorf("ValidSlug(%q) = true, want false", bad)
		}
	}
}
