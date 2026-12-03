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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/reqctx"
)

var errDown = errors.New("upstream down")

// fakeDirectory answers Lookup from a map keyed by lower-case email; errs fails one address. It counts
// the addresses asked, in order.
type fakeDirectory struct {
	people map[string]*hr.Employee
	errs   map[string]error
	asked  []string
}

func (f *fakeDirectory) Lookup(_ context.Context, email string) (*hr.Employee, error) {
	f.asked = append(f.asked, email)
	if err := f.errs[email]; err != nil {
		return nil, err
	}
	return f.people[email], nil
}

func intp(n int) *int { return &n }

func getMe(t *testing.T, user *reqctx.User, dir *fakeDirectory) (int, map[string]any, string) {
	t.Helper()
	h := NewUsersHandler(dir)
	rec := do(testRouter(user, http.MethodGet, "/users/me", h.Me), http.MethodGet, "/users/me", "")
	return rec.Code, decode[map[string]any](t, rec), rec.Body.String()
}

func TestMeHRUp(t *testing.T) {
	dir := &fakeDirectory{people: map[string]*hr.Employee{
		"you@wso2.com":  {EmployeeStatus: "Active", ManagerEmail: "lead@wso2.com", HouseID: intp(3), House: "Phoenix"},
		"lead@wso2.com": {FirstName: "Lee", LastName: "Lead", EmployeeStatus: "Active"},
	}}
	code, body, raw := getMe(t, employee, dir)
	if code != 200 || body["email"] != "you@wso2.com" || body["firstName"] != "Your" || body["lastName"] != "Name" ||
		body["hrAvailable"] != true || body["employeeStatus"] != "Active" || body["canClaim"] != true ||
		body["leadName"] != "Lee Lead" {
		t.Fatalf("me = %d %v", code, body)
	}
	house, _ := body["house"].(map[string]any)
	if len(house) != 2 || house["id"] != float64(3) || house["name"] != "Phoenix" {
		t.Fatalf("house = %v", body["house"])
	}
	if strings.Contains(raw, "lead@wso2.com") || strings.Contains(raw, "managerEmail") {
		t.Fatalf("the lead's email is in the response: %s", raw)
	}
	if len(dir.asked) != 2 || dir.asked[0] != "you@wso2.com" || dir.asked[1] != "lead@wso2.com" {
		t.Fatalf("lookups = %v", dir.asked)
	}
}

func TestMeHRDown(t *testing.T) {
	dir := &fakeDirectory{errs: map[string]error{"you@wso2.com": errDown}}
	code, body, _ := getMe(t, employee, dir)
	if code != 200 || body["email"] != "you@wso2.com" || body["firstName"] != "Your" || body["hrAvailable"] != false {
		t.Fatalf("me = %d %v", code, body)
	}
	for _, k := range []string{"employeeStatus", "canClaim", "leadName", "house"} {
		if v, ok := body[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	if len(dir.asked) != 1 {
		t.Fatalf("a lead lookup ran with HR down: %v", dir.asked)
	}
}

func TestMeNoLeadNoHouse(t *testing.T) {
	dir := &fakeDirectory{people: map[string]*hr.Employee{
		"you@wso2.com": {EmployeeStatus: "Marked leaver"},
	}}
	code, body, _ := getMe(t, employee, dir)
	if code != 200 || body["hrAvailable"] != true || body["employeeStatus"] != "Marked leaver" || body["canClaim"] != true {
		t.Fatalf("me = %d %v", code, body)
	}
	for _, k := range []string{"leadName", "house"} {
		if v, ok := body[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	if len(dir.asked) != 1 {
		t.Fatalf("a lead lookup ran with no managerEmail: %v", dir.asked)
	}
}

// HR is up but has no record: hrAvailable stays true, and the caller cannot claim.
func TestMeNotInHR(t *testing.T) {
	dir := &fakeDirectory{}
	code, body, _ := getMe(t, employee, dir)
	if code != 200 || body["hrAvailable"] != true || body["canClaim"] != false {
		t.Fatalf("me = %d %v", code, body)
	}
	for _, k := range []string{"employeeStatus", "leadName", "house"} {
		if v, ok := body[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
}

func TestMeStatusDecidesCanClaim(t *testing.T) {
	for status, want := range map[string]bool{"Active": true, "Marked leaver": true, "Resigned": false, "": false} {
		dir := &fakeDirectory{people: map[string]*hr.Employee{"you@wso2.com": {EmployeeStatus: status}}}
		_, body, _ := getMe(t, employee, dir)
		if body["canClaim"] != want || body["employeeStatus"] != status {
			t.Errorf("status %q: canClaim = %v, employeeStatus = %v", status, body["canClaim"], body["employeeStatus"])
		}
	}
}

// The lead is a second lookup: when it fails, or finds no one, the rest of the answer stands.
func TestMeLeadLookupFailsOrFindsNoOne(t *testing.T) {
	you := &hr.Employee{EmployeeStatus: "Active", ManagerEmail: "lead@wso2.com", HouseID: intp(7), House: "Gryffin"}
	cases := map[string]*fakeDirectory{
		"lookup fails":        {people: map[string]*hr.Employee{"you@wso2.com": you}, errs: map[string]error{"lead@wso2.com": errDown}},
		"lead not in HR":      {people: map[string]*hr.Employee{"you@wso2.com": you}},
		"lead has no name":    {people: map[string]*hr.Employee{"you@wso2.com": you, "lead@wso2.com": {EmployeeStatus: "Active"}}},
		"lead has blank name": {people: map[string]*hr.Employee{"you@wso2.com": you, "lead@wso2.com": {FirstName: " ", LastName: " "}}},
	}
	for name, dir := range cases {
		code, body, _ := getMe(t, employee, dir)
		if code != 200 || body["hrAvailable"] != true || body["canClaim"] != true || body["leadName"] != nil {
			t.Errorf("%s: me = %d %v", name, code, body)
		}
		if house, _ := body["house"].(map[string]any); house["id"] != float64(7) || house["name"] != "Gryffin" {
			t.Errorf("%s: house = %v", name, body["house"])
		}
	}
}

func TestMeLeadNameIsTrimmed(t *testing.T) {
	dir := &fakeDirectory{people: map[string]*hr.Employee{
		"you@wso2.com":  {EmployeeStatus: "Active", ManagerEmail: "lead@wso2.com"},
		"lead@wso2.com": {FirstName: "Lee", LastName: ""},
	}}
	_, body, _ := getMe(t, employee, dir)
	if body["leadName"] != "Lee" {
		t.Fatalf("leadName = %q", body["leadName"])
	}
}

// A token without name claims takes the HR names; a token with them keeps them.
func TestMeNames(t *testing.T) {
	dir := &fakeDirectory{people: map[string]*hr.Employee{
		"you@wso2.com": {EmployeeStatus: "Active", FirstName: "Hr", LastName: "Person"},
	}}
	nameless := &reqctx.User{Email: "you@wso2.com", UserID: "u-1"}
	_, body, _ := getMe(t, nameless, dir)
	if body["firstName"] != "Hr" || body["lastName"] != "Person" {
		t.Fatalf("nameless token: %v", body)
	}
	_, body, _ = getMe(t, employee, dir)
	if body["firstName"] != "Your" || body["lastName"] != "Name" {
		t.Fatalf("named token: %v", body)
	}
}

// HR answers with a body that echoes an address (a GraphQL message, an error page): the answer to the
// caller is unchanged and the log keeps the status, not the body. This covers the caller's own lookup
// (also through a wrapping error) and the lead's lookup, whose address is the approver's.
func TestMeLogsNoUpstreamBody(t *testing.T) {
	leak := func(email string) error {
		return fmt.Errorf("hr: employee: %w", apierror.New(http.StatusBadGateway,
			[]byte(`{"errors":[{"message":"employee not found: `+email+`"}]}`)))
	}
	you := &hr.Employee{EmployeeStatus: "Active", ManagerEmail: "lead@wso2.com"}
	cases := map[string]*fakeDirectory{
		"caller lookup": {errs: map[string]error{"you@wso2.com": leak("you@wso2.com")}},
		"lead lookup": {people: map[string]*hr.Employee{"you@wso2.com": you},
			errs: map[string]error{"lead@wso2.com": leak("lead@wso2.com")}},
	}
	for name, dir := range cases {
		logs := captureLogs(t)
		code, _, _ := getMe(t, employee, dir)
		if code != 200 {
			t.Fatalf("%s: status = %d", name, code)
		}
		out := logs.String()
		if !strings.Contains(out, "HR lookup failed") && !strings.Contains(out, "lead lookup failed") {
			t.Fatalf("%s: nothing was logged: %q", name, out)
		}
		if strings.Contains(out, "wso2.com") || strings.Contains(out, "employee not found") {
			t.Errorf("%s: the log carries the upstream body: %s", name, out)
		}
		if !strings.Contains(out, "502") {
			t.Errorf("%s: the log lacks the upstream status: %s", name, out)
		}
	}
}
