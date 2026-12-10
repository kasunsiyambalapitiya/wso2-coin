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
	"net/http"
	"strings"
)

type employee struct {
	WorkEmail      string `json:"workEmail"`
	FirstName      string `json:"firstName"`
	LastName       string `json:"lastName"`
	EmployeeStatus string `json:"employeeStatus"`
	Location       string `json:"location"`
	OfficeID       int    `json:"officeId"`
}

type office struct {
	ID               int      `json:"id"`
	Office           string   `json:"office"`
	Location         string   `json:"location"`
	WorkingLocations []string `json:"workingLocations"`
}

// colomboOfficeID is the office every fake employee works at. The seed's "Colombo office" has no HR id: picking
// this office (Admin › Pick an HR office) links it, and the fake's employees then default to it.
const colomboOfficeID = 7

// fakeCompanies is HR's company list as the companies query returns it: the location is a country, and the
// addresses are in workingLocations.
var fakeCompanies = []map[string]any{
	{"offices": []office{
		{ID: 1, Office: "Santa Clara Office", Location: "United States", WorkingLocations: []string{"Santa Clara, California, United States"}},
		{ID: 2, Office: "Austin Office", Location: "United States", WorkingLocations: []string{"Austin, Texas, United States"}},
	}},
	{"offices": []office{{ID: 3, Office: "London Office", Location: "United Kingdom", WorkingLocations: []string{"London, United Kingdom"}}}},
	{"offices": []office{{ID: colomboOfficeID, Office: "Colombo Office", Location: "Sri Lanka", WorkingLocations: []string{"Colombo, Sri Lanka"}}}},
}

// handleGraphQL is the HR Entity GraphQL fake. It does not parse GraphQL:
// a query naming __typename is the health check, one naming companies is
// the office list, anything else is the employee lookup by variables.email,
// answered with every field the store's cached query asks for (officeId
// included).
func handleGraphQL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			Email string `json:"email"`
		} `json:"variables"`
	}
	if err := readJSON(r, 1<<20, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]string{{"message": "invalid request body"}}})
		return
	}
	if strings.Contains(req.Query, "__typename") {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"__typename": "Query"}})
		return
	}
	if strings.Contains(req.Query, "companies") {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"companies": fakeCompanies}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]*employee{"employee": fakeEmployee(req.Variables.Email)}})
}

// fakeEmployee returns an employee for any @wso2.com email, nil otherwise.
// The status comes from the local part: "leaver…" is Marked leaver, "left…"
// is Left, anything else Active. Everyone works at the Colombo office, in HR's
// country-level location "Sri Lanka".
func fakeEmployee(email string) *employee {
	email = strings.ToLower(strings.TrimSpace(email))
	local, ok := strings.CutSuffix(email, "@wso2.com")
	if !ok || local == "" || strings.Contains(local, "@") {
		return nil
	}
	status := "Active"
	switch {
	case strings.HasPrefix(local, "leaver"):
		status = "Marked leaver"
	case strings.HasPrefix(local, "left"):
		status = "Left"
	}
	names := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' || r == '+' })
	for i, n := range names {
		names[i] = strings.ToUpper(n[:1]) + n[1:]
	}
	e := &employee{WorkEmail: email, EmployeeStatus: status, Location: "Sri Lanka", OfficeID: colomboOfficeID}
	if len(names) > 0 {
		e.FirstName = names[0]
		e.LastName = strings.Join(names[1:], " ")
	}
	return e
}
