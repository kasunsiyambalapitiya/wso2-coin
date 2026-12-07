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
	"reflect"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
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

// fakeNamed answers IsNamedApprover from a set of lower-case emails; err fails every call. It records the
// addresses asked.
type fakeNamed struct {
	named map[string]bool
	err   error
	asked []string
}

func (f *fakeNamed) IsNamedApprover(_ context.Context, email string) (bool, error) {
	f.asked = append(f.asked, email)
	return f.named[email], f.err
}

func getMe(t *testing.T, user *reqctx.User, dir *fakeDirectory) (int, map[string]any, string) {
	t.Helper()
	return getMeNamed(t, user, dir, &fakeNamed{})
}

func getMeNamed(t *testing.T, user *reqctx.User, dir *fakeDirectory, named *fakeNamed) (int, map[string]any, string) {
	t.Helper()
	h := NewUsersHandler(NewAccessGuard(testAccess()), dir, named)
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

// jsonList is body[key] as a JSON array, failing the test when it is missing or null.
func jsonList(t *testing.T, body map[string]any, key string) []any {
	t.Helper()
	list, ok := body[key].([]any)
	if !ok {
		t.Fatalf("%s = %#v, want an array", key, body[key])
	}
	return list
}

// roles, organizedHouseIds and namedApprover come from the token's groups and the claims table.
func TestMeRoles(t *testing.T) {
	user := &reqctx.User{Email: "you@wso2.com", UserID: "u-1", FirstName: "Your", LastName: "Name",
		Groups: []string{"cat", "house-phoenix-organizers"}}
	named := &fakeNamed{named: map[string]bool{"you@wso2.com": true}}
	code, body, _ := getMeNamed(t, user, &fakeDirectory{}, named)
	if code != 200 || !reflect.DeepEqual(jsonList(t, body, "roles"), []any{"catalog_manager", "house_organizer"}) ||
		!reflect.DeepEqual(jsonList(t, body, "organizedHouseIds"), []any{float64(3)}) || body["namedApprover"] != true {
		t.Fatalf("me = %d %v", code, body)
	}
	if len(named.asked) != 1 || named.asked[0] != "you@wso2.com" {
		t.Fatalf("named approver lookups = %v", named.asked)
	}

	po := &reqctx.User{Email: "po@wso2.com", UserID: "u-3", Groups: []string{"po-a"}}
	_, body, _ = getMeNamed(t, po, &fakeDirectory{}, &fakeNamed{})
	if !reflect.DeepEqual(jsonList(t, body, "roles"), []any{"people_ops"}) || len(jsonList(t, body, "organizedHouseIds")) != 0 ||
		body["namedApprover"] != false {
		t.Fatalf("people ops me = %v", body)
	}
}

// A plain employee gets empty arrays, never null, so the front end can read .length and .includes.
func TestMePlainEmployeeHasEmptyLists(t *testing.T) {
	code, body, raw := getMe(t, employee, &fakeDirectory{})
	if code != 200 || len(jsonList(t, body, "roles")) != 0 || len(jsonList(t, body, "organizedHouseIds")) != 0 ||
		body["namedApprover"] != false {
		t.Fatalf("me = %d %v", code, body)
	}
	if !strings.Contains(raw, `"roles":[]`) || !strings.Contains(raw, `"organizedHouseIds":[]`) {
		t.Fatalf("the lists are not empty arrays on the wire: %s", raw)
	}
}

// HR down only blanks the HR fields: the caller's roles, Houses and named-approver flag come from the token and
// the claims table, so a People Operations reviewer still sees their menu.
func TestMeRolesWhenHRDown(t *testing.T) {
	user := &reqctx.User{Email: "you@wso2.com", UserID: "u-1", Groups: []string{"po-a", "house-griffin-organizers"}}
	dir := &fakeDirectory{errs: map[string]error{"you@wso2.com": errDown}}
	code, body, _ := getMeNamed(t, user, dir, &fakeNamed{named: map[string]bool{"you@wso2.com": true}})
	if code != 200 || body["hrAvailable"] != false {
		t.Fatalf("me = %d %v", code, body)
	}
	if !reflect.DeepEqual(jsonList(t, body, "roles"), []any{"people_ops", "house_organizer"}) ||
		!reflect.DeepEqual(jsonList(t, body, "organizedHouseIds"), []any{float64(4)}) || body["namedApprover"] != true {
		t.Fatalf("roles are missing with HR down: %v", body)
	}
}

// A database error leaves namedApprover false; the rest of the answer, HR's part included, stands. The log
// holds the MySQL error number only: its message quotes the key, which can be an address.
func TestMeNamedApproverStoreDown(t *testing.T) {
	logs := captureLogs(t)
	dir := &fakeDirectory{people: map[string]*hr.Employee{"you@wso2.com": {EmployeeStatus: "Active"}}}
	named := &fakeNamed{err: fmt.Errorf("repository: %w", &mysql.MySQLError{Number: 1205, Message: "lock wait for you@wso2.com"})}
	user := &reqctx.User{Email: "you@wso2.com", UserID: "u-1", Groups: []string{"cat"}}
	code, body, _ := getMeNamed(t, user, dir, named)
	if code != 200 || body["namedApprover"] != false || body["hrAvailable"] != true || body["canClaim"] != true ||
		!reflect.DeepEqual(jsonList(t, body, "roles"), []any{"catalog_manager"}) {
		t.Fatalf("me = %d %v", code, body)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "mysql error 1205") {
		t.Errorf("the failure was not logged as a warning with its error number: %q", out)
	}
	if strings.Contains(out, "wso2.com") || strings.Contains(out, "lock wait") {
		t.Errorf("the log carries the address or the database message: %s", out)
	}
}
