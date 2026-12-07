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

// Package apierror defines the typed error that upstream clients return for a
// non-2xx response, so handlers can map the upstream status to their own, and
// LogSafe, the one way to log an error that may carry user data.
package apierror

import (
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
	"golang.org/x/oauth2"
)

// MaxBody is the longest upstream body excerpt kept in an Error.
const MaxBody = 256

// Error is returned when an upstream service answers with a non-2xx status.
// Body is an excerpt kept for code that branches on it. It is never returned
// to a caller and never logged: it can echo an email, a name or a balance, so
// Error() (which includes it) stays out of log lines too. Log LogSafe(err).
type Error struct {
	StatusCode int
	Body       string
}

func (e *Error) Error() string {
	return fmt.Sprintf("upstream returned %d: %s", e.StatusCode, e.Body)
}

// New builds an Error from a status and a raw body, cut to MaxBody bytes.
func New(status int, body []byte) *Error {
	if len(body) > MaxBody {
		body = body[:MaxBody]
	}
	return &Error{StatusCode: status, Body: string(body)}
}

// Status returns the upstream status carried by err, or 0 when err is not an
// *Error (a network error or a timeout).
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.StatusCode
	}
	return 0
}

// LogSafe is what to log for an error from an upstream call or the database:
// the status for an *Error, with no body; the error number for a MySQL error,
// with no message (a duplicate entry quotes the key, which can hold an email);
// the status and the RFC 6749 error code for a failed oauth2 token fetch, with
// no response body or error_description (both are the identity provider's
// text); the error's own text otherwise. All are found through any wrapping.
// That text carries no upstream body for a transport error or a timeout. Every
// log line that records an upstream or database failure uses it.
func LogSafe(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return fmt.Sprintf("upstream returned %d", e.StatusCode)
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return fmt.Sprintf("mysql error %d", me.Number)
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		status := 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		if re.ErrorCode != "" {
			return fmt.Sprintf("token endpoint returned %d (%s)", status, re.ErrorCode)
		}
		return fmt.Sprintf("token endpoint returned %d", status)
	}
	return err.Error()
}
