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
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/hr"
)

// fakePeople answers Search and records what it was asked.
type fakePeople struct {
	people []hr.Person
	err    error

	calls            int
	gotQ, gotExclude string
	gotLimit         int
}

func (f *fakePeople) Search(_ context.Context, q, excludeEmail string, limit int) ([]hr.Person, error) {
	f.calls++
	f.gotQ, f.gotExclude, f.gotLimit = q, excludeEmail, limit
	return f.people, f.err
}

// getEmployees calls GET /employees as the default user; rawQuery is the part from "?" on.
func getEmployees(h *EmployeesHandler, rawQuery string) *httptest.ResponseRecorder {
	return do(testRouter(employee, http.MethodGet, "/employees", h.Search), http.MethodGet, "/employees"+rawQuery, "")
}

func TestEmployeesHandler(t *testing.T) {
	dir := &fakePeople{people: []hr.Person{
		{Email: "anna.perera@wso2.com", FirstName: "Anna", LastName: "Perera"},
		{Email: "sam.annandale@wso2.com", FirstName: "Sam", LastName: "Annandale"},
	}}
	h := NewEmployeesHandler(dir)
	rec := getEmployees(h, "?q=%20ann%20")
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d %s", rec.Code, rec.Body)
	}
	body := decode[[]map[string]any](t, rec)
	if len(body) != 2 {
		t.Fatalf("body = %v", body)
	}
	for i, want := range []map[string]any{
		{"email": "anna.perera@wso2.com", "firstName": "Anna", "lastName": "Perera"},
		{"email": "sam.annandale@wso2.com", "firstName": "Sam", "lastName": "Annandale"},
	} {
		if len(body[i]) != 3 || body[i]["email"] != want["email"] || body[i]["firstName"] != want["firstName"] || body[i]["lastName"] != want["lastName"] {
			t.Errorf("item %d = %v, want %v", i, body[i], want)
		}
	}
	// The directory is asked for the trimmed text, the caller left out, and at most ten people.
	if dir.gotQ != "ann" || dir.gotExclude != employee.Email || dir.gotLimit != 10 {
		t.Errorf("Search(%q, %q, %d)", dir.gotQ, dir.gotExclude, dir.gotLimit)
	}
}

// No match is an empty array, never null.
func TestEmployeesHandlerNoMatch(t *testing.T) {
	h := NewEmployeesHandler(&fakePeople{})
	rec := getEmployees(h, "?q=zzz")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("no match = %d %q", rec.Code, rec.Body.String())
	}
}

// q needs three characters after trimming, counted as characters not bytes, and a refused query never
// reaches HR.
func TestEmployeesHandlerQueryTooShort(t *testing.T) {
	dir := &fakePeople{}
	h := NewEmployeesHandler(dir)
	for _, raw := range []string{"", "?q=", "?q=ab", "?q=%20%20ab%20%20", "?q=%20%20%20%20", "?q=" + url.QueryEscape("éà"), "?Q=anna", "?name=anna"} {
		rec := getEmployees(h, raw)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q = %d, want 400", raw, rec.Code)
			continue
		}
		if b := decode[errorBody](t, rec); b.Message == "" || b.ErrorCode != "" {
			t.Errorf("%q: body = %+v, want a message and no errorCode", raw, b)
		}
	}
	if dir.calls != 0 {
		t.Fatalf("a short query reached the directory %d times", dir.calls)
	}
	rec := getEmployees(h, "?q="+url.QueryEscape("éàü"))
	if rec.Code != http.StatusOK || dir.calls != 1 {
		t.Fatalf("3 characters = %d, %d calls", rec.Code, dir.calls)
	}
}

// HR failing with nothing cached is 503 hr_unavailable, whatever wraps the error, with a fixed message.
func TestEmployeesHandlerUnavailable(t *testing.T) {
	for name, err := range map[string]error{
		"plain":   hr.ErrUnavailable,
		"wrapped": fmt.Errorf("%w: %w", hr.ErrUnavailable, errors.New("dial tcp: boom")),
	} {
		h := NewEmployeesHandler(&fakePeople{err: err})
		rec := getEmployees(h, "?q=anna")
		b := decode[errorBody](t, rec)
		if rec.Code != http.StatusServiceUnavailable || b.ErrorCode != "hr_unavailable" || b.Message != ErrMsgDirectoryUnavailable {
			t.Errorf("%s: = %d %s", name, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("%s: the cause reached the caller: %s", name, rec.Body)
		}
	}
}

// Anything else is the fixed 500.
func TestEmployeesHandlerUnexpectedError(t *testing.T) {
	h := NewEmployeesHandler(&fakePeople{err: errors.New("boom")})
	rec := getEmployees(h, "?q=anna")
	b := decode[errorBody](t, rec)
	if rec.Code != http.StatusInternalServerError || b.Message != ErrMsgInternal || b.ErrorCode != "" {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
}

// The log keeps the status of a failed HR call, never its body, and no query text or address.
func TestEmployeesHandlerLogsNoPersonalData(t *testing.T) {
	logs := captureLogs(t)
	leak := fmt.Errorf("%w: %w", hr.ErrUnavailable, fmt.Errorf("hr: employees: %w",
		apierror.New(http.StatusBadGateway, []byte(`{"errors":[{"message":"bad row bob@wso2.com"}]}`))))
	h := NewEmployeesHandler(&fakePeople{err: leak})
	rec := getEmployees(h, "?q=secretquery")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("= %d", rec.Code)
	}
	out := logs.String()
	if !strings.Contains(out, "502") {
		t.Errorf("the status was not logged: %s", out)
	}
	for _, leaked := range []string{"bob@wso2.com", "secretquery", employee.Email, employee.FirstName} {
		if strings.Contains(out, leaked) {
			t.Errorf("the log holds %q: %s", leaked, out)
		}
	}

	logs.Reset()
	h = NewEmployeesHandler(&fakePeople{err: leak2()})
	rec = getEmployees(h, "?q=secretquery")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("= %d", rec.Code)
	}
	if out := logs.String(); strings.Contains(out, "bob@wso2.com") || strings.Contains(out, "secretquery") || !strings.Contains(out, "502") {
		t.Errorf("the 500 path logged %s", out)
	}
}

// leak2 is an upstream error that did not come through the directory's own wrapping.
func leak2() error {
	return fmt.Errorf("hr: employees: %w", apierror.New(http.StatusBadGateway, []byte(`{"errors":[{"message":"bad row bob@wso2.com"}]}`)))
}
