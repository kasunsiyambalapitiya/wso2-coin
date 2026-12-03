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
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/hr"
)

type employeeJSON struct {
	WorkEmail      string  `json:"workEmail"`
	FirstName      string  `json:"firstName"`
	LastName       string  `json:"lastName"`
	EmployeeStatus string  `json:"employeeStatus"`
	ManagerEmail   *string `json:"managerEmail"`
	HouseID        *int    `json:"houseId"`
	House          *string `json:"house"`
}

// employeeQuery is the query the backend's hr client sends.
const employeeQuery = `query employee($email: String!) {
  employee(email: $email) { workEmail firstName lastName employeeStatus managerEmail houseId house } }`

func lookup(t *testing.T, email string) *employeeJSON {
	t.Helper()
	srv := newTestServer(t)
	status, body := call(t, srv, http.MethodPost, "/graphql",
		map[string]any{"query": employeeQuery, "variables": map[string]any{"email": email}}, "")
	if status != http.StatusOK {
		t.Fatalf("graphql = %d %s", status, body)
	}
	return decode[struct {
		Data struct {
			Employee *employeeJSON `json:"employee"`
		} `json:"data"`
	}](t, body).Data.Employee
}

func TestHRStatusRules(t *testing.T) {
	for email, want := range map[string]string{
		"jane.doe@wso2.com":     "Active",
		"leaver.bob@wso2.com":   "Marked leaver",
		"leaver@wso2.com":       "Marked leaver",
		"left.alice@wso2.com":   "Left",
		"lefty.k@wso2.com":      "Left",
		"Leaver.Upper@WSO2.com": "Marked leaver",
	} {
		if e := lookup(t, email); e == nil || e.EmployeeStatus != want {
			t.Errorf("%s = %+v, want status %q", email, e, want)
		}
	}
	for _, email := range []string{"someone@example.com", "jane@wso2.com.evil.io", "@wso2.com", ""} {
		if e := lookup(t, email); e != nil {
			t.Errorf("%q = %+v, want null", email, e)
		}
	}
}

func TestHRNames(t *testing.T) {
	e := lookup(t, "jane.doe-smith@wso2.com")
	if e.WorkEmail != "jane.doe-smith@wso2.com" || e.FirstName != "Jane" || e.LastName != "Doe Smith" {
		t.Errorf("= %+v", e)
	}
	if e := lookup(t, "nimal@wso2.com"); e.FirstName != "Nimal" {
		t.Errorf("single-part = %+v", e)
	}
}

// A default employee has a lead who resolves too, and House 3 (Phoenix).
func TestHRDefaultLeadAndHouse(t *testing.T) {
	e := lookup(t, "jane.doe@wso2.com")
	if e.ManagerEmail == nil || e.HouseID == nil || *e.HouseID != 3 || e.House == nil || *e.House != "Phoenix" {
		t.Fatalf("employee = %+v", e)
	}
	lead := lookup(t, *e.ManagerEmail)
	if lead == nil || lead.EmployeeStatus != "Active" || lead.FirstName != "Lead" || lead.LastName != "Manager" {
		t.Fatalf("lead = %+v", lead)
	}
	if lead.ManagerEmail != nil {
		t.Errorf("the lead reports to %q; a self-reference or a loop would never end", *lead.ManagerEmail)
	}
}

// The gaps in an HR record come back as JSON null, not as an empty string.
func TestHRGaps(t *testing.T) {
	if e := lookup(t, "nolead.pat@wso2.com"); e.ManagerEmail != nil || e.HouseID == nil {
		t.Errorf("nolead = %+v", e)
	}
	if e := lookup(t, "nohouse.sam@wso2.com"); e.HouseID != nil || e.House != nil || e.ManagerEmail == nil {
		t.Errorf("nohouse = %+v", e)
	}
}

func TestHRHealthQuery(t *testing.T) {
	srv := newTestServer(t)
	status, body := call(t, srv, http.MethodPost, "/graphql", map[string]any{"query": "query { __typename }"}, "")
	if status != http.StatusOK || string(body) != `{"data":{"__typename":"Query"}}`+"\n" {
		t.Errorf("= %d %q", status, body)
	}
}

// directoryQuery is the paged query the backend's hr client sends for the organizer search.
const directoryQuery = `query employees($filter: EmployeeFilter, $limit: Int, $offset: Int) {
  employees(filter: $filter, limit: $limit, offset: $offset) { workEmail firstName lastName } }`

// listEmployees sends the directory query with these variables and returns the page.
func listEmployees(t *testing.T, vars map[string]any) []employeeJSON {
	t.Helper()
	srv := newTestServer(t)
	status, body := call(t, srv, http.MethodPost, "/graphql", map[string]any{"query": directoryQuery, "variables": vars}, "")
	if status != http.StatusOK {
		t.Fatalf("graphql = %d %s", status, body)
	}
	out := decode[struct {
		Data struct {
			Employees []employeeJSON `json:"employees"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}](t, body)
	if len(out.Errors) > 0 || out.Data.Employees == nil {
		t.Fatalf("answer = %s", body)
	}
	return out.Data.Employees
}

var activeOnly = map[string]any{"employeeStatus": []string{"Active"}}

// The directory query answers a handful of people. With the Active filter every one is Active, the fake lead
// is among them, and the Left and Marked leaver people are not.
func TestHRDirectoryActiveOnly(t *testing.T) {
	all := listEmployees(t, map[string]any{"limit": 500, "offset": 0})
	active := listEmployees(t, map[string]any{"filter": activeOnly, "limit": 500, "offset": 0})
	if len(active) < 5 || len(active) >= len(all) {
		t.Fatalf("%d active of %d", len(active), len(all))
	}
	var lead bool
	for _, e := range active {
		if e.EmployeeStatus != "Active" || e.WorkEmail == "" || e.FirstName == "" {
			t.Errorf("listed %+v with the Active filter", e)
		}
		lead = lead || e.WorkEmail == fakeLeadEmail
	}
	if !lead {
		t.Errorf("the fake lead %s is not listed", fakeLeadEmail)
	}
	statuses := map[string]bool{}
	for _, e := range all {
		statuses[e.EmployeeStatus] = true
	}
	if !statuses["Marked leaver"] || !statuses["Left"] {
		t.Errorf("an unfiltered list has %v, want people of every status", statuses)
	}
}

// Each person in the list is the same person a lookup returns.
func TestHRDirectoryAgreesWithLookup(t *testing.T) {
	for _, e := range listEmployees(t, map[string]any{"limit": 500, "offset": 0}) {
		got := lookup(t, e.WorkEmail)
		if got == nil || got.FirstName != e.FirstName || got.LastName != e.LastName || got.EmployeeStatus != e.EmployeeStatus {
			t.Errorf("%s: list %+v, lookup %+v", e.WorkEmail, e, got)
		}
	}
}

// limit and offset page the filtered list, and a page past the end is empty: the end the client looks for.
func TestHRDirectoryPaging(t *testing.T) {
	all := listEmployees(t, map[string]any{"filter": activeOnly, "limit": 500, "offset": 0})
	var paged []employeeJSON
	for offset := 0; ; offset += 2 {
		page := listEmployees(t, map[string]any{"filter": activeOnly, "limit": 2, "offset": offset})
		if len(page) > 2 {
			t.Fatalf("a page of %d for limit 2", len(page))
		}
		if len(page) == 0 {
			break
		}
		paged = append(paged, page...)
	}
	if len(paged) != len(all) {
		t.Fatalf("paged %d people, all %d", len(paged), len(all))
	}
	for i := range all {
		if paged[i].WorkEmail != all[i].WorkEmail {
			t.Errorf("person %d = %s, want %s", i, paged[i].WorkEmail, all[i].WorkEmail)
		}
	}
	if past := listEmployees(t, map[string]any{"filter": activeOnly, "limit": 500, "offset": 10000}); len(past) != 0 {
		t.Errorf("a page past the end holds %+v", past)
	}
}

// The fake refuses a filter it does not understand, so a client that drifts fails locally.
func TestHRDirectoryRefusesUnknownFilter(t *testing.T) {
	srv := newTestServer(t)
	status, _ := call(t, srv, http.MethodPost, "/graphql", map[string]any{"query": directoryQuery,
		"variables": map[string]any{"filter": map[string]any{"house": "Phoenix"}, "limit": 5, "offset": 0}}, "")
	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", status)
	}
}

// The backend's own client and directory work against the fake: what the local run searches.
func TestHRDirectoryServesTheBackendClient(t *testing.T) {
	srv := newTestServer(t)
	c := hr.NewClient(hr.Config{BaseURL: srv.URL + "/graphql", TokenURL: srv.URL + "/token", ClientID: "id", ClientSecret: "secret"})
	d := hr.NewDirectory(c, time.Hour)

	got, err := d.Search(context.Background(), "jane", "", 10)
	if err != nil || len(got) != 1 || got[0].Email != "jane.doe@wso2.com" || got[0].FirstName != "Jane" || got[0].LastName != "Doe" {
		t.Fatalf("jane = %+v, %v", got, err)
	}
	if got, err := d.Search(context.Background(), "lead", "", 10); err != nil || len(got) != 1 || got[0].Email != fakeLeadEmail {
		t.Fatalf("the lead = %+v, %v", got, err)
	}
	for _, q := range []string{"leaver", "left.alice"} {
		if got, err := d.Search(context.Background(), q, "", 10); err != nil || len(got) != 0 {
			t.Errorf("%q found %+v, %v: a person who is not Active is in the directory", q, got, err)
		}
	}
	if p, err := d.Find(context.Background(), "JANE.DOE@wso2.com"); err != nil || p == nil {
		t.Errorf("Find = %+v, %v", p, err)
	}
	if p, err := d.Find(context.Background(), "someone.else@wso2.com"); err != nil || p != nil {
		t.Errorf("Find of a stranger = %+v, %v", p, err)
	}
}
