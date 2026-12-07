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
	"errors"
	"net/http"
	"slices"
	"strings"
)

// The default employee has this lead, in House 3 (Phoenix). The lead is an employee too, so a second
// lookup resolves; the lead has no lead of their own. An email whose local part starts with
// noLeadPrefix has no managerEmail, and one starting with noHousePrefix has no House: the gaps the
// backend must survive. A Lead activity for a user with no lead is refused (409 no_lead); a missing House
// goes to People Operations.
const (
	fakeLeadEmail = "lead.manager@wso2.com"
	noLeadPrefix  = "nolead"
	noHousePrefix = "nohouse"
	fakeHouseID   = 3
	fakeHouse     = "Phoenix"
)

// fakeRoster is who the directory query lists, in order: a handful of people with every status, so the
// Active filter has something to leave out. Emails follow the rules of fakeEmployee, so a lookup of any
// of them agrees with the list.
var fakeRoster = []string{
	"jane.doe@wso2.com", "john.smith@wso2.com", "alex.kim@wso2.com", "priya.shah@wso2.com",
	"sam.taylor@wso2.com", fakeLeadEmail, "nolead.pat@wso2.com", "nohouse.sam@wso2.com",
	"leaver.bob@wso2.com", "left.alice@wso2.com",
}

type employee struct {
	WorkEmail      string  `json:"workEmail"`
	FirstName      string  `json:"firstName"`
	LastName       string  `json:"lastName"`
	EmployeeStatus string  `json:"employeeStatus"`
	ManagerEmail   *string `json:"managerEmail"`
	HouseID        *int    `json:"houseId"`
	House          *string `json:"house"`
}

// handleGraphQL is the HR Entity GraphQL fake. It does not parse GraphQL: a
// query naming __typename is the health check, one calling employees( is the
// paged directory list, anything else is the employee lookup by
// variables.email. The variables are strict, so a client that sends one the
// fake does not know fails locally.
func handleGraphQL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			Email  string `json:"email"`
			Filter *struct {
				EmployeeStatus []string `json:"employeeStatus"`
			} `json:"filter"`
			Limit  *int `json:"limit"`
			Offset *int `json:"offset"`
		} `json:"variables"`
	}
	if err := readJSON(r, 1<<20, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]string{{"message": "invalid request body"}}})
		return
	}
	switch {
	case strings.Contains(req.Query, "__typename"):
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"__typename": "Query"}})
	case strings.Contains(req.Query, "employees("):
		var statuses []string
		if req.Variables.Filter != nil {
			statuses = req.Variables.Filter.EmployeeStatus
		}
		page, err := fakeDirectory(statuses, req.Variables.Limit, req.Variables.Offset)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]string{{"message": err.Error()}}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string][]*employee{"employees": page}})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]*employee{"employee": fakeEmployee(req.Variables.Email)}})
	}
}

// fakeDirectory is one page of the roster. statuses, when set, keeps only people with one of these
// employee statuses; offset and limit (absent means from the start, to the end) cut the filtered list. A
// page past the end is empty, never null: the end the client looks for.
func fakeDirectory(statuses []string, limit, offset *int) ([]*employee, error) {
	from, count := 0, len(fakeRoster)
	if offset != nil {
		from = *offset
	}
	if limit != nil {
		count = *limit
	}
	if from < 0 || count < 0 {
		return nil, errors.New("limit and offset must not be negative")
	}
	page := []*employee{}
	skipped := 0
	for _, email := range fakeRoster {
		e := fakeEmployee(email)
		if len(statuses) > 0 && !slices.ContainsFunc(statuses, func(s string) bool { return strings.EqualFold(s, e.EmployeeStatus) }) {
			continue
		}
		if skipped < from {
			skipped++
			continue
		}
		if len(page) == count {
			break
		}
		page = append(page, e)
	}
	return page, nil
}

// fakeEmployee returns an employee for any @wso2.com email, nil otherwise.
// The status comes from the local part: "leaver…" is Marked leaver, "left…"
// is Left, anything else Active.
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
	e := &employee{WorkEmail: email, EmployeeStatus: status}
	if len(names) > 0 {
		e.FirstName = names[0]
		e.LastName = strings.Join(names[1:], " ")
	}
	if email != fakeLeadEmail && !strings.HasPrefix(local, noLeadPrefix) {
		lead := fakeLeadEmail
		e.ManagerEmail = &lead
	}
	if !strings.HasPrefix(local, noHousePrefix) {
		id, name := fakeHouseID, fakeHouse
		e.HouseID, e.House = &id, &name
	}
	return e
}
