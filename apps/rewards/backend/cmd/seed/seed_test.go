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

package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/testdb"
)

func activity(t *testing.T, id string) repository.SeedActivity {
	t.Helper()
	for _, a := range activities {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("activity %q is not in the seed", id)
	return repository.SeedActivity{}
}

// TestSeedMatchesDesignCatalog pins design §4: 16 activities, their coins, limits and approvers, with the
// slugs of backend-spec §7.1.
func TestSeedMatchesDesignCatalog(t *testing.T) {
	if len(activities) != 16 {
		t.Fatalf("seed has %d activities, design §4 has 16", len(activities))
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

// TestSeedIsConsistent: every activity sits in a known sub-category, every sub-category in a known category,
// ids are unique, and the six category captions match the design.
func TestSeedIsConsistent(t *testing.T) {
	cats := map[string]string{}
	for _, c := range categories {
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
		t.Errorf("seed has %d categories, want %d", len(cats), len(wantCaptions))
	}
	for id, caption := range wantCaptions {
		if cats[id] != caption {
			t.Errorf("category %s caption = %q, want %q", id, cats[id], caption)
		}
	}
	subs := map[string]bool{}
	for _, s := range subcategories {
		if subs[s.ID] {
			t.Errorf("sub-category %s listed twice", s.ID)
		}
		subs[s.ID] = true
		if _, ok := cats[s.CategoryID]; !ok {
			t.Errorf("sub-category %s is in unknown category %q", s.ID, s.CategoryID)
		}
	}
	seen := map[string]bool{}
	for _, a := range activities {
		if seen[a.ID] {
			t.Errorf("activity %s listed twice", a.ID)
		}
		seen[a.ID] = true
		if !subs[a.SubcategoryID] {
			t.Errorf("activity %s is in unknown sub-category %q", a.ID, a.SubcategoryID)
		}
	}
}

// TestSeedCatalogFirstRunOnly loads the real seed into an empty database, then runs it again after a manager
// has edited an activity: the second run is skipped, so the edit stays and nothing is retired.
func TestSeedCatalogFirstRunOnly(t *testing.T) {
	ctx := context.Background()
	s := repository.New(testdb.Open(t))

	var out bytes.Buffer
	seeded, err := seed(ctx, s, &out)
	if err != nil || !seeded {
		t.Fatalf("first run = %v, %v, want seeded", seeded, err)
	}
	if want := "catalog: seeded 6 categories, 15 sub-categories, 16 activities\n"; out.String() != want {
		t.Errorf("first run printed %q, want %q", out.String(), want)
	}
	count := func() (categories, activities int) {
		t.Helper()
		tree, err := s.Catalog(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range tree {
			for _, sc := range c.Subcategories {
				activities += len(sc.Activities)
			}
		}
		return len(tree), activities
	}
	if c, a := count(); c != 6 || a != 16 {
		t.Fatalf("catalog has %d categories and %d activities, want 6 and 16", c, a)
	}

	fm := activity(t, "fire-marshal")
	if _, _, err := s.UpdateActivity(ctx, repository.Actor{Email: "manager@example.com", Name: "Manager"}, "fire-marshal", 0, catalog.ActivityFields{
		Name: fm.Name, Hint: fm.Hint, LimitText: fm.LimitText, Coins: 7, MaxPerYear: fm.MaxPerYear, Approver: fm.Approver,
	}); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	seeded, err = seed(ctx, s, &out)
	if err != nil || seeded {
		t.Fatalf("second run = %v, %v, want skipped", seeded, err)
	}
	if want := "catalog: has or had items, seed skipped\n"; out.String() != want {
		t.Errorf("second run printed %q, want %q", out.String(), want)
	}
	got, err := s.Activity(ctx, "fire-marshal")
	if err != nil || got.Coins != 7 {
		t.Errorf("fire-marshal after the second run = %+v, %v, want coins 7 kept", got, err)
	}
	if c, a := count(); c != 6 || a != 16 {
		t.Errorf("after the second run the catalog has %d categories and %d activities, want 6 and 16 (nothing retired)", c, a)
	}
}

// The seed writes created_at and updated_at through column defaults, so its session must be UTC like the
// server's, whatever the MySQL server's own zone is.
func TestSeedSessionIsUTC(t *testing.T) {
	t.Setenv("DATABASE_URL", "u:p@tcp(127.0.0.1:3306)/db")
	d, err := dsn()
	if err != nil {
		t.Fatal(err)
	}
	mc, err := mysql.ParseDSN(d)
	if err != nil {
		t.Fatal(err)
	}
	if mc.Loc != time.UTC || !mc.ParseTime {
		t.Errorf("loc = %v, parseTime = %v, want UTC and true", mc.Loc, mc.ParseTime)
	}
	if got := mc.Params["time_zone"]; got != "'+00:00'" {
		t.Errorf("time_zone = %q, want '+00:00'", got)
	}
}
