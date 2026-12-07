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

package apierror

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/oauth2"
)

func TestLogSafeNeverShowsAnUpstreamBody(t *testing.T) {
	body := `{"message":"no employee with email you@wso2.com","detail":"lead lead@wso2.com"}`
	cases := map[string]error{
		"direct":        New(http.StatusBadGateway, []byte(body)),
		"wrapped":       fmt.Errorf("hr: employee: %w", New(http.StatusBadGateway, []byte(body))),
		"wrapped twice": fmt.Errorf("users: %w", fmt.Errorf("hr: %w", &Error{StatusCode: http.StatusBadGateway, Body: body})),
	}
	for name, err := range cases {
		got := LogSafe(err)
		if strings.Contains(got, "wso2.com") || strings.Contains(got, "no employee") {
			t.Errorf("%s: LogSafe leaked the body: %q", name, got)
		}
		if !strings.Contains(got, "502") {
			t.Errorf("%s: LogSafe = %q, want the status 502", name, got)
		}
	}
}

// The body stays in the error value for code that branches on it; only logging drops it.
func TestLogSafeLeavesTheErrorValueIntact(t *testing.T) {
	err := New(http.StatusBadRequest, []byte(`{"message":"Insufficient funds."}`))
	_ = LogSafe(err)
	if err.Body != `{"message":"Insufficient funds."}` || !strings.Contains(err.Error(), "Insufficient funds.") {
		t.Fatalf("error value changed: %+v", err)
	}
}

// A transport error has no upstream body, so its text is what a reader needs.
func TestLogSafeKeepsTransportErrorText(t *testing.T) {
	err := fmt.Errorf("coins: GET /wallets/me: %w", errors.New("dial tcp 127.0.0.1:8081: connect: connection refused"))
	if got := LogSafe(err); got != err.Error() {
		t.Fatalf("LogSafe = %q, want %q", got, err.Error())
	}
}

func TestLogSafeNil(t *testing.T) {
	if got := LogSafe(nil); got != "" {
		t.Fatalf("LogSafe(nil) = %q", got)
	}
}

// A MySQL error's message echoes the values it is about: a duplicate entry quotes the key, which can hold an
// email. Only its number is logged.
func TestLogSafeHidesTheMySQLMessage(t *testing.T) {
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'you@wso2.com-0192f3a4' for key 'rw_claims.uq_claims_request'"}
	for name, err := range map[string]error{
		"direct":        dup,
		"wrapped":       fmt.Errorf("insert claim: %w", dup),
		"wrapped twice": fmt.Errorf("submit: %w", fmt.Errorf("repository: %w", dup)),
	} {
		got := LogSafe(err)
		if strings.Contains(got, "wso2.com") || strings.Contains(got, "Duplicate entry") || strings.Contains(got, "uq_claims") {
			t.Errorf("%s: LogSafe leaked the MySQL message: %q", name, got)
		}
		if !strings.Contains(got, "1062") {
			t.Errorf("%s: LogSafe = %q, want the error number 1062", name, got)
		}
	}
}

// A failed token fetch is a *oauth2.RetrieveError inside a *url.Error. Its text holds the
// token endpoint's response body and error_description, so LogSafe keeps only the status and
// the RFC 6749 error code.
func TestLogSafeNeverShowsATokenEndpointResponse(t *testing.T) {
	retrieve := func(code string, resp *http.Response) error {
		return &oauth2.RetrieveError{
			Response:         resp,
			Body:             []byte(`{"error":"invalid_client","detail":"BODY-MARKER"}`),
			ErrorCode:        code,
			ErrorDescription: "DESCRIPTION-MARKER",
		}
	}
	wrap := func(err error) error {
		return fmt.Errorf("hr: token: %w", &url.Error{Op: "Post", URL: "https://idp.example/token", Err: err})
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"status and code", wrap(retrieve("invalid_client", &http.Response{StatusCode: http.StatusUnauthorized})), "token endpoint returned 401 (invalid_client)"},
		{"status only without a code", wrap(retrieve("", &http.Response{StatusCode: http.StatusBadGateway})), "token endpoint returned 502"},
		{"nil response", wrap(retrieve("invalid_grant", nil)), "token endpoint returned 0 (invalid_grant)"},
		{"unwrapped", retrieve("invalid_client", &http.Response{StatusCode: http.StatusUnauthorized}), "token endpoint returned 401 (invalid_client)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LogSafe(tc.err)
			if strings.Contains(got, "BODY-MARKER") || strings.Contains(got, "DESCRIPTION-MARKER") {
				t.Fatalf("LogSafe leaked the token endpoint response: %q", got)
			}
			if got != tc.want {
				t.Fatalf("LogSafe = %q, want %q", got, tc.want)
			}
		})
	}
}
