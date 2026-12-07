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
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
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
