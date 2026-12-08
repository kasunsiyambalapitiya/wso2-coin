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

// Command seed loads the activity catalog of design §4 (make seed) into a database that has none: it fills a
// catalog that never had an item and nothing else. A catalog that has any category, a retired one included, or any
// catalog audit row (a manager deleted every item, but the audit stays) is left exactly as it is and the run says
// so, because from the day a catalog manager can edit the catalog a second run would undo their edits (a name or a
// coin value), retire what they added and give a new item the slug, history and version of a deleted one. Nothing
// is upserted, retired or deleted after the first run; the catalog changes through the admin API. Run it after make migrate, with the same database
// settings. With a local Azurite (EVIDENCE_ACCOUNT_URL and EVIDENCE_ACCOUNT_KEY) it also creates the evidence
// container, which it does on every run.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	_ "github.com/go-sql-driver/mysql" // registers the "mysql" driver

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/dbconn"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// The catalog, in shelf order: a row's place in its list is its sort order. The slugs are the ids of the API
// and of /rewards/claims/new?activity= (backend-spec §7.1). The names are design §4 verbatim.

var categories = []repository.SeedCategory{
	{ID: "house", Name: "House", Caption: "Roles and wins"},
	{ID: "learning", Name: "Learning", Caption: "Certifications, hackathons"},
	{ID: "sustainability", Name: "Sustainability", Caption: "Volunteering, mentoring, CSR"},
	{ID: "culture", Name: "Culture", Caption: "Onboarding, safety"},
	{ID: "tenure", Name: "Tenure", Caption: "Added automatically"},
	{ID: "achievements", Name: "Achievements", Caption: "National, titles, competitions"},
}

var subcategories = []repository.SeedSubcategory{
	{ID: "house-roles", CategoryID: "house", Name: "Roles"},
	{ID: "house-wins", CategoryID: "house", Name: "Wins"},
	{ID: "certifications", CategoryID: "learning", Name: "Certifications"},
	{ID: "hackathons", CategoryID: "learning", Name: "Hackathons"},
	{ID: "volunteering", CategoryID: "sustainability", Name: "Volunteering"},
	{ID: "mentoring", CategoryID: "sustainability", Name: "Mentoring"},
	{ID: "green-office", CategoryID: "sustainability", Name: "Green office"},
	{ID: "csr-leadership", CategoryID: "sustainability", Name: "CSR leadership"},
	{ID: "onboarding", CategoryID: "culture", Name: "Onboarding"},
	{ID: "safety", CategoryID: "culture", Name: "Safety"},
	{ID: "tenure-fixed-term", CategoryID: "tenure", Name: "Interns and 1-year fixed-term"},
	{ID: "tenure-permanent", CategoryID: "tenure", Name: "Permanent employees"},
	{ID: "national-level", CategoryID: "achievements", Name: "National level"},
	{ID: "titles-awards", CategoryID: "achievements", Name: "Titles and awards"},
	{ID: "competitions", CategoryID: "achievements", Name: "Competitions"},
}

// perYear is a yearly limit; nil (no limit) is the common case.
func perYear(n int) *int { return &n }

var activities = []repository.SeedActivity{
	{ID: "house-role", SubcategoryID: "house-roles", Name: "House Captain or Committee role (for the year)",
		Coins: 5, MaxPerYear: perYear(1), Approver: catalog.ApproverHouseOrPeopleOps},
	{ID: "house-win", SubcategoryID: "house-wins", Name: "Member of the winning House in a global House activity",
		Coins: 3, Approver: catalog.ApproverHouseOrPeopleOps},
	{ID: "external-certification", SubcategoryID: "certifications", Name: "External certification passed (job-related)",
		Coins: 10, Approver: catalog.ApproverLead},
	{ID: "hackathon-take-part", SubcategoryID: "hackathons", Name: "Take part in a hackathon",
		Hint:  `Won it? Claim "Win a hackathon" instead. One claim per hackathon.`,
		Coins: 8, Approver: catalog.ApproverPeopleOps, EventGroup: catalog.HackathonGroup},
	{ID: "hackathon-win", SubcategoryID: "hackathons", Name: "Win a hackathon",
		Coins: 10, Approver: catalog.ApproverPeopleOps, EventGroup: catalog.HackathonGroup},
	{ID: "volunteer", SubcategoryID: "volunteering", Name: "Take part in a CSR, community, environmental or blood donation activity",
		Coins: 5, Approver: catalog.ApproverOrganizer},
	{ID: "mentor", SubcategoryID: "mentoring", Name: "Mentor students or a community group",
		Coins: 8, Approver: catalog.ApproverHouseOrPeopleOps},
	{ID: "green-office-lead", SubcategoryID: "green-office", Name: "Lead a green office or sustainability initiative",
		Coins: 10, Approver: catalog.ApproverPeopleOps},
	{ID: "csr-lead", SubcategoryID: "csr-leadership", Name: "Organize or lead a CSR activity",
		Coins: 15, Approver: catalog.ApproverOrganizerOrPeopleOps},
	{ID: "onboarding-buddy", SubcategoryID: "onboarding", Name: "Onboarding buddy for a new joiner (up to twice a year)",
		Coins: 5, MaxPerYear: perYear(2), Approver: catalog.ApproverPeopleOps},
	{ID: "fire-marshal", SubcategoryID: "safety", Name: "Fire Marshal (for the year)",
		Coins: 5, MaxPerYear: perYear(1), Approver: catalog.ApproverPeopleOps},
	// Tenure is added automatically and never claimed: its limits are wording only.
	{ID: "tenure-3-months", SubcategoryID: "tenure-fixed-term", Name: "3 months of service (once)",
		LimitText: "Once", Coins: 3, Approver: catalog.ApproverAutomatic},
	{ID: "tenure-anniversary", SubcategoryID: "tenure-permanent", Name: "Every work anniversary from 12 months",
		LimitText: "Every anniversary", Coins: 5, Approver: catalog.ApproverAutomatic},
	{ID: "national-representation", SubcategoryID: "national-level", Name: "Represent your country at national level",
		Coins: 25, Approver: catalog.ApproverPeopleOps},
	{ID: "title-or-award", SubcategoryID: "titles-awards", Name: "Win a national or international title or award outside work",
		Coins: 25, Approver: catalog.ApproverPeopleOps},
	{ID: "inter-company-competition", SubcategoryID: "competitions", Name: "Represent WSO2 in a mercantile or inter-company competition",
		Coins: 10, Approver: catalog.ApproverPeopleOps},
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func dsn() (string, error) {
	mc, err := dbconn.ToolConfig(os.Getenv)
	if err != nil {
		return "", err
	}
	mc.ParseTime, mc.Loc = true, time.UTC
	// created_at and updated_at come from column defaults, so the session zone is UTC like the server's.
	if mc.Params == nil {
		mc.Params = map[string]string{}
	}
	mc.Params["time_zone"] = "'+00:00'"
	return mc.FormatDSN(), nil
}

func run() error {
	d, err := dsn()
	if err != nil {
		return err
	}
	db, err := sql.Open("mysql", d)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := seed(ctx, repository.New(db), os.Stdout); err != nil {
		return err
	}
	return evidenceContainer(ctx, os.Getenv)
}

// seed fills a catalog that never had an item and says what it did on w: what it loaded, or that the catalog has or
// had items. It reports whether it loaded anything.
func seed(ctx context.Context, s *repository.Store, w io.Writer) (seeded bool, err error) {
	seeded, err = s.SeedCatalog(ctx, repository.CatalogSeed{Categories: categories, Subcategories: subcategories, Activities: activities})
	switch {
	case err != nil:
		return false, err
	case !seeded:
		_, err = fmt.Fprintln(w, "catalog: has or had items, seed skipped")
	default:
		_, err = fmt.Fprintf(w, "catalog: seeded %d categories, %d sub-categories, %d activities\n", len(categories), len(subcategories), len(activities))
	}
	return seeded, err
}

// evidenceContainer creates the evidence container in the local emulator. It runs only with
// EVIDENCE_ACCOUNT_KEY, which the server accepts only on loopback; in Azure, ops create the container.
func evidenceContainer(ctx context.Context, getenv func(string) string) error {
	accountURL, key := getenv("EVIDENCE_ACCOUNT_URL"), getenv("EVIDENCE_ACCOUNT_KEY")
	if accountURL == "" || key == "" {
		return nil
	}
	if !httpsec.IsLoopbackURL(accountURL) {
		return errors.New("EVIDENCE_ACCOUNT_KEY is only for the local emulator on a loopback EVIDENCE_ACCOUNT_URL")
	}
	name := getenv("EVIDENCE_CONTAINER")
	if name == "" {
		name = "rewards-evidence"
	}
	c, err := evidence.New(evidence.Config{AccountURL: accountURL, Container: name, AccountKey: key})
	if err != nil {
		return err
	}
	if err := c.EnsureContainer(ctx); err != nil {
		return err
	}
	fmt.Println("evidence container", name)
	return nil
}
