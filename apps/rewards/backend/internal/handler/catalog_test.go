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

package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

type fakeCatalog struct {
	tree []repository.CategoryTree
	err  error
}

func (f fakeCatalog) Catalog(context.Context) ([]repository.CategoryTree, error) {
	return f.tree, f.err
}

func act(id string, coins int, approver catalog.Approver) repository.Activity {
	return repository.Activity{ID: id, Name: "Name of " + id, Coins: coins, Approver: approver, Automatic: approver == catalog.ApproverAutomatic, Active: true}
}

// sampleTree has every approver kind once, a limited activity, a hackathon with a hint and a tenure row with
// a limit text, so one response exercises every nullable field.
func sampleTree() []repository.CategoryTree {
	one := 1
	limited := act("fire-marshal", 5, catalog.ApproverPeopleOps)
	limited.MaxPerYear = &one
	hack := act("hackathon-take-part", 8, catalog.ApproverPeopleOps)
	hack.EventGroup = "hackathon"
	hack.Hint = `Won it? Claim "Win a hackathon" instead. One claim per hackathon.`
	tenure := act("tenure-3-months", 3, catalog.ApproverAutomatic)
	tenure.LimitText = "Once"
	return []repository.CategoryTree{
		{ID: "learning", Name: "Learning", Caption: "Certifications, hackathons", Icon: "graduation-cap", Subcategories: []repository.SubcategoryTree{
			{ID: "certifications", Name: "Certifications", Activities: []repository.Activity{act("external-certification", 10, catalog.ApproverLead)}},
			{ID: "hackathons", Name: "Hackathons", Activities: []repository.Activity{hack}},
		}},
		{ID: "sustainability", Name: "Sustainability", Caption: "Volunteering, mentoring, CSR", Subcategories: []repository.SubcategoryTree{
			{ID: "volunteering", Name: "Volunteering", Activities: []repository.Activity{act("volunteer", 5, catalog.ApproverOrganizer)}},
			{ID: "csr-leadership", Name: "CSR leadership", Activities: []repository.Activity{act("csr-lead", 15, catalog.ApproverOrganizerOrPeopleOps)}},
			{ID: "mentoring", Name: "Mentoring", Activities: []repository.Activity{act("mentor", 8, catalog.ApproverHouseOrPeopleOps)}},
		}},
		{ID: "culture", Name: "Culture", Caption: "Onboarding, safety", Subcategories: []repository.SubcategoryTree{
			{ID: "safety", Name: "Safety", Activities: []repository.Activity{limited}},
		}},
		{ID: "tenure", Name: "Tenure", Caption: "Added automatically", Subcategories: []repository.SubcategoryTree{
			{ID: "tenure-fixed-term", Name: "Interns and 1-year fixed-term", Activities: []repository.Activity{tenure}},
		}},
	}
}

type catalogBody struct {
	LaunchDate      string `json:"launchDate"`
	ClaimWindowDays int    `json:"claimWindowDays"`
	Categories      []struct {
		ID            string  `json:"id"`
		Name          string  `json:"name"`
		Caption       string  `json:"caption"`
		Icon          *string `json:"icon"`
		Subcategories []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Activities []struct {
				ID             string  `json:"id"`
				Name           string  `json:"name"`
				Coins          int     `json:"coins"`
				MaxPerYear     *int    `json:"maxPerYear"`
				Approver       string  `json:"approver"`
				TakesOrganizer bool    `json:"takesOrganizer"`
				EventGroup     *string `json:"eventGroup"`
				Automatic      bool    `json:"automatic"`
				LimitText      *string `json:"limitText"`
				Hint           *string `json:"hint"`
			} `json:"activities"`
		} `json:"subcategories"`
	} `json:"categories"`
}

func TestCatalogResponse(t *testing.T) {
	launch := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	h := NewCatalogHandler(fakeCatalog{tree: sampleTree()}, launch, 90)
	rec := do(testRouter(employee, http.MethodGet, "/catalog", h.Get), http.MethodGet, "/catalog", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=300" {
		t.Errorf("Cache-Control = %q, want private, max-age=300", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := decode[catalogBody](t, rec)
	if body.LaunchDate != "2027-01-01" || body.ClaimWindowDays != 90 {
		t.Errorf("launchDate %q claimWindowDays %d, want 2027-01-01 and 90", body.LaunchDate, body.ClaimWindowDays)
	}
	if len(body.Categories) != 4 || body.Categories[0].ID != "learning" || body.Categories[0].Caption != "Certifications, hackathons" {
		t.Fatalf("categories = %+v", body.Categories)
	}
	if icon := body.Categories[0].Icon; icon == nil || *icon != "graduation-cap" {
		t.Errorf("learning icon = %v, want graduation-cap", icon)
	}
	if n := len(body.Categories[0].Subcategories); n != 2 || body.Categories[0].Subcategories[1].Name != "Hackathons" {
		t.Fatalf("learning sub-categories = %+v", body.Categories[0].Subcategories)
	}

	type flat struct {
		coins          int
		approver       string
		takesOrganizer bool
		eventGroup     string // "" is null
		automatic      bool
		limitText      string
		hint           string
		maxPerYear     int // 0 is null
	}
	got := map[string]flat{}
	for _, c := range body.Categories {
		for _, s := range c.Subcategories {
			for _, a := range s.Activities {
				f := flat{coins: a.Coins, approver: a.Approver, takesOrganizer: a.TakesOrganizer, automatic: a.Automatic}
				if a.EventGroup != nil {
					f.eventGroup = *a.EventGroup
				}
				if a.LimitText != nil {
					f.limitText = *a.LimitText
				}
				if a.Hint != nil {
					f.hint = *a.Hint
				}
				if a.MaxPerYear != nil {
					f.maxPerYear = *a.MaxPerYear
				}
				got[a.ID] = f
			}
		}
	}
	want := map[string]flat{
		"external-certification": {coins: 10, approver: "LEAD"},
		"hackathon-take-part": {coins: 8, approver: "PEOPLE_OPS", eventGroup: "hackathon",
			hint: `Won it? Claim "Win a hackathon" instead. One claim per hackathon.`},
		"volunteer":       {coins: 5, approver: "ORGANIZER", takesOrganizer: true},
		"csr-lead":        {coins: 15, approver: "ORGANIZER_OR_PEOPLE_OPS", takesOrganizer: true},
		"mentor":          {coins: 8, approver: "HOUSE_OR_PEOPLE_OPS"},
		"fire-marshal":    {coins: 5, approver: "PEOPLE_OPS", maxPerYear: 1},
		"tenure-3-months": {coins: 3, approver: "AUTOMATIC", automatic: true, limitText: "Once"},
	}
	if len(got) != len(want) {
		t.Errorf("response has %d activities, want %d", len(got), len(want))
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s = %+v, want %+v", id, got[id], w)
		}
	}
}

// Null fields are JSON null, not omitted and not empty strings (backend-spec §6.3).
func TestCatalogNullFields(t *testing.T) {
	h := NewCatalogHandler(fakeCatalog{tree: sampleTree()}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0)
	rec := do(testRouter(employee, http.MethodGet, "/catalog", h.Get), http.MethodGet, "/catalog", "")
	raw := decode[map[string]any](t, rec)
	if raw["claimWindowDays"] != float64(0) {
		t.Errorf("claimWindowDays = %v, want 0", raw["claimWindowDays"])
	}
	// A category with no icon: null. One with an icon: its name.
	for i, want := range []any{"graduation-cap", nil, nil, nil} {
		cat := raw["categories"].([]any)[i].(map[string]any)
		if v, present := cat["icon"]; !present || v != want {
			t.Errorf("category %v icon = %v (present %v), want %v", cat["id"], v, present, want)
		}
	}
	first := raw["categories"].([]any)[0].(map[string]any)["subcategories"].([]any)[0].(map[string]any)["activities"].([]any)[0].(map[string]any)
	for _, k := range []string{"maxPerYear", "eventGroup", "limitText", "hint"} {
		v, present := first[k]
		if !present || v != nil {
			t.Errorf("external-certification %s = %v (present %v), want null", k, v, present)
		}
	}
}

func TestCatalogEmptyIsAnEmptyList(t *testing.T) {
	h := NewCatalogHandler(fakeCatalog{}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0)
	rec := do(testRouter(employee, http.MethodGet, "/catalog", h.Get), http.MethodGet, "/catalog", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"categories":[]`) {
		t.Errorf("status %d body %s, want 200 with an empty categories list", rec.Code, rec.Body)
	}
}

func TestCatalogStoreFailureIs500(t *testing.T) {
	h := NewCatalogHandler(fakeCatalog{err: errors.New("db is down: secret detail")}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0)
	rec := do(testRouter(employee, http.MethodGet, "/catalog", h.Get), http.MethodGet, "/catalog", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret detail") || !strings.Contains(rec.Body.String(), ErrMsgInternal) {
		t.Errorf("body = %s, want the fixed message only", rec.Body)
	}
	if rec.Header().Get("Cache-Control") == "private, max-age=300" {
		t.Error("an error must not be cacheable")
	}
}
