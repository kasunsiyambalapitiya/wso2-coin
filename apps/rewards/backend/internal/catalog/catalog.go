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

// Package catalog holds the rules of the activity catalog that need no database. This file has only the
// types; the approver resolution and limit wording arrive with the features that use them.
package catalog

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
