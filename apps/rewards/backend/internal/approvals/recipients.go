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

import "github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"

// Recipients says whose mailbox the email about a new claim goes to (plan's call 9). The lead and the organizer
// are emailed by name. A House's claims go to the House's address when the House has an approver group; a House
// with a group but no address, and a House with no group at all (People Operations decides its claims), go to the
// People Operations address; an address set for a House with no group is not used. An address that is not set is
// "": nothing is sent. The zero value is safe: it has no addresses.
type Recipients struct {
	PeopleOps     string         // REWARDS_PEOPLE_OPS_EMAIL
	HouseEmails   map[int]string // REWARDS_HOUSE_APPROVER_EMAILS, by House id
	GroupedHouses map[int]bool   // the Houses that have an approver group (REWARDS_HOUSE_APPROVER_GROUPS)
}

// For is the address to email about a claim sent to the approver r, or "" for none. The caller trims and
// lower-cases it, and skips an address the outbox cannot hold.
func (rc Recipients) For(r catalog.Resolved) string {
	switch r.Kind {
	case catalog.ApproverLead, catalog.ApproverOrganizer:
		return r.Email
	case catalog.ApproverPeopleOps:
		return rc.PeopleOps
	case catalog.ApproverHouseOrPeopleOps:
		if r.House != nil && rc.GroupedHouses[r.House.ID] {
			if addr := rc.HouseEmails[r.House.ID]; addr != "" {
				return addr
			}
		}
		return rc.PeopleOps
	}
	// A kind a claim never records (AUTOMATIC is refused before a claim exists, ORGANIZER_OR_PEOPLE_OPS resolves
	// to ORGANIZER or PEOPLE_OPS) has no mailbox.
	return ""
}
