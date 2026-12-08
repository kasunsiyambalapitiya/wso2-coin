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

package catalogseed

import (
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

func activity(t *testing.T, id string) repository.SeedActivity {
	t.Helper()
	for _, a := range Catalog().Activities {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("activity %q is not in the catalog", id)
	return repository.SeedActivity{}
}

// TestCatalogMatchesDesign pins design §4: 16 activities, their coins, limits and approvers, with the
// slugs of backend-spec §7.1.
func TestCatalogMatchesDesign(t *testing.T) {
	if len(Catalog().Activities) != 16 {
		t.Fatalf("catalog has %d activities, design §4 has 16", len(Catalog().Activities))
	}
	one, two := 1, 2
	want := []struct {
		id         string
		coins      int
		maxPerYear *int
		approver   catalog.Approver
		eventGroup string
		limitText  string
	}{
		{"house-role", 5, &one, catalog.ApproverHouseOrPeopleOps, "", ""},
		{"house-win", 3, nil, catalog.ApproverHouseOrPeopleOps, "", ""},
		{"external-certification", 10, nil, catalog.ApproverLead, "", ""},
		{"hackathon-take-part", 8, nil, catalog.ApproverPeopleOps, "hackathon", ""},
		{"hackathon-win", 10, nil, catalog.ApproverPeopleOps, "hackathon", ""},
		{"volunteer", 5, nil, catalog.ApproverOrganizer, "", ""},
		{"mentor", 8, nil, catalog.ApproverHouseOrPeopleOps, "", ""},
		{"green-office-lead", 10, nil, catalog.ApproverPeopleOps, "", ""},
		{"csr-lead", 15, nil, catalog.ApproverOrganizerOrPeopleOps, "", ""},
		{"onboarding-buddy", 5, &two, catalog.ApproverPeopleOps, "", ""},
		{"fire-marshal", 5, &one, catalog.ApproverPeopleOps, "", ""},
		{"tenure-3-months", 3, nil, catalog.ApproverAutomatic, "", "Once"},
		{"tenure-anniversary", 5, nil, catalog.ApproverAutomatic, "", "Every anniversary"},
		{"national-representation", 25, nil, catalog.ApproverPeopleOps, "", ""},
		{"title-or-award", 25, nil, catalog.ApproverPeopleOps, "", ""},
		{"inter-company-competition", 10, nil, catalog.ApproverPeopleOps, "", ""},
	}
	for _, w := range want {
		got := activity(t, w.id)
		if got.Coins != w.coins || got.Approver != w.approver || got.EventGroup != w.eventGroup || got.LimitText != w.limitText {
			t.Errorf("%s = %+v, want coins %d approver %s event group %q limit text %q", w.id, got, w.coins, w.approver, w.eventGroup, w.limitText)
		}
		switch {
		case (got.MaxPerYear == nil) != (w.maxPerYear == nil):
			t.Errorf("%s max per year = %v, want %v", w.id, got.MaxPerYear, w.maxPerYear)
		case got.MaxPerYear != nil && *got.MaxPerYear != *w.maxPerYear:
			t.Errorf("%s max per year = %d, want %d", w.id, *got.MaxPerYear, *w.maxPerYear)
		}
	}
	if h := activity(t, "hackathon-take-part").Hint; h != `Won it? Claim "Win a hackathon" instead. One claim per hackathon.` {
		t.Errorf("hackathon-take-part hint = %q", h)
	}
}

// TestCatalogIsConsistent: every activity sits in a known sub-category, every sub-category in a known category,
// ids are unique, and the six category captions match the design.
func TestCatalogIsConsistent(t *testing.T) {
	cats := map[string]string{}
	for _, c := range Catalog().Categories {
		if _, dup := cats[c.ID]; dup {
			t.Errorf("category %s listed twice", c.ID)
		}
		cats[c.ID] = c.Caption
	}
	wantCaptions := map[string]string{
		"house": "Roles and wins", "learning": "Certifications, hackathons",
		"sustainability": "Volunteering, mentoring, CSR", "culture": "Onboarding, safety",
		"tenure": "Added automatically", "achievements": "National, titles, competitions",
	}
	if len(cats) != len(wantCaptions) {
		t.Errorf("catalog has %d categories, want %d", len(cats), len(wantCaptions))
	}
	for id, caption := range wantCaptions {
		if cats[id] != caption {
			t.Errorf("category %s caption = %q, want %q", id, cats[id], caption)
		}
	}
	subs := map[string]bool{}
	for _, s := range Catalog().Subcategories {
		if subs[s.ID] {
			t.Errorf("sub-category %s listed twice", s.ID)
		}
		subs[s.ID] = true
		if _, ok := cats[s.CategoryID]; !ok {
			t.Errorf("sub-category %s is in unknown category %q", s.ID, s.CategoryID)
		}
	}
	seen := map[string]bool{}
	for _, a := range Catalog().Activities {
		if seen[a.ID] {
			t.Errorf("activity %s listed twice", a.ID)
		}
		seen[a.ID] = true
		if !subs[a.SubcategoryID] {
			t.Errorf("activity %s is in unknown sub-category %q", a.ID, a.SubcategoryID)
		}
	}
}

// The repository refuses a seed the schema would refuse; the catalog must pass it, or make seed and the SQL
// scripts would both fail on it.
func TestCatalogIsValid(t *testing.T) {
	if err := Catalog().Validate(); err != nil {
		t.Fatal(err)
	}
}

// Catalog hands out a fresh copy each time, so a caller that edits what it got (a test, say) cannot change what
// make seed and make sql read next.
func TestCatalogIsACopy(t *testing.T) {
	a := Catalog()
	a.Categories[0].Name = "changed"
	a.Activities[0].Coins = 999
	*a.Activities[0].MaxPerYear = 99
	b := Catalog()
	if b.Categories[0].Name == "changed" || b.Activities[0].Coins == 999 || *b.Activities[0].MaxPerYear == 99 {
		t.Error("a change to one Catalog() result showed up in the next")
	}
}
