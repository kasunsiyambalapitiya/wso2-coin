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

// Package catalog holds the rules of the activity catalog that need no database: the approver kinds and how
// a claim's approver is resolved from them. The limit wording arrives with the feature that uses it.
package catalog

import "regexp"

// Approver says who reviews a claim for an activity (design §5.5). The activity carries one of these six
// kinds; the kind a sent claim records is the resolved one (backend-spec §8.1).
type Approver string

// The six approver kinds, as they appear in the database, the catalog payload and the claim snapshot.
const (
	ApproverLead                 Approver = "LEAD"
	ApproverPeopleOps            Approver = "PEOPLE_OPS"
	ApproverHouseOrPeopleOps     Approver = "HOUSE_OR_PEOPLE_OPS"
	ApproverOrganizer            Approver = "ORGANIZER"
	ApproverOrganizerOrPeopleOps Approver = "ORGANIZER_OR_PEOPLE_OPS"
	ApproverAutomatic            Approver = "AUTOMATIC"
)

// Valid reports whether a is one of the six kinds the catalog may carry.
func (a Approver) Valid() bool {
	switch a {
	case ApproverLead, ApproverPeopleOps, ApproverHouseOrPeopleOps,
		ApproverOrganizer, ApproverOrganizerOrPeopleOps, ApproverAutomatic:
		return true
	}
	return false
}

// TakesOrganizer is true for the two approver kinds that let the employee name an organizer. The two resolve
// the same way on purpose (design §5.5): the organizer is optional for both, and a claim with none goes to
// People Operations. They stay two kinds because the concept document names them apart, and the catalog
// returns each activity's kind as the seed gives it.
func TakesOrganizer(a Approver) bool {
	return a == ApproverOrganizer || a == ApproverOrganizerOrPeopleOps
}

// Person is an employee who may approve a claim: the employee's lead from HR or a named organizer.
type Person struct{ Email, Name string }

// House is the employee's House from the HR record. The name is display-only (HR can return a houseId
// without a house name), so the ID alone makes a House.
type House struct {
	ID   int
	Name string
}

// Resolved is the approver a sent claim records. Kind is one of the four kinds the claims table accepts:
// LEAD, ORGANIZER, PEOPLE_OPS or HOUSE_OR_PEOPLE_OPS. Email and Name are set for LEAD and ORGANIZER; House
// is set exactly for HOUSE_OR_PEOPLE_OPS (the claims table checks this).
type Resolved struct {
	Kind        Approver
	Email, Name string
	House       *House
}

// ResolveApprover turns the activity's approver kind and what HR and the directory returned into the approver
// the claim records (backend-spec §8.1 step 7). lead, house and organizer are nil when absent; only the one
// the kind needs is read. A missing House or organizer falls back to People Operations. A missing lead no
// longer reaches here: submit refuses a Lead-approved claim with no lead (no_lead). The fallback stays as a
// safe answer, so a LEAD claim is never recorded without an approver. A person without an email cannot be
// routed to, so counts as absent.
func ResolveApprover(a Approver, lead *Person, house *House, organizer *Person) Resolved {
	switch a {
	case ApproverLead:
		if routable(lead) {
			return Resolved{Kind: ApproverLead, Email: lead.Email, Name: lead.Name}
		}
	case ApproverOrganizer, ApproverOrganizerOrPeopleOps:
		if routable(organizer) {
			return Resolved{Kind: ApproverOrganizer, Email: organizer.Email, Name: organizer.Name}
		}
	case ApproverHouseOrPeopleOps:
		if house != nil {
			return Resolved{Kind: ApproverHouseOrPeopleOps, House: house}
		}
	}
	// PEOPLE_OPS, and the kinds that never reach here: AUTOMATIC is refused before approver resolution
	// (backend-spec §8.1 step 3) and an unknown kind is not in the catalog.
	return Resolved{Kind: ApproverPeopleOps}
}

func routable(p *Person) bool { return p != nil && p.Email != "" }

// maxSlugLength is the longest slug: the width of the id columns.
const maxSlugLength = 64

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidSlug reports whether s is a catalog id: lower-case ASCII letters and digits in runs split by single
// hyphens, 1 to 64 characters. It is the check for an id that comes from a request, before any database call;
// it does not say whether the id exists.
func ValidSlug(s string) bool {
	return len(s) <= maxSlugLength && slugPattern.MatchString(s)
}
