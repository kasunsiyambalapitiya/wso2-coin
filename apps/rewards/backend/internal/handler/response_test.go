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
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
)

// mapUpstreamErrorGeneric serves the claim handlers that arrive later. Like every upstream log line it
// keeps the status and drops the body, which can echo an address; the caller gets the fixed message.
func TestMapUpstreamErrorLogsNoBody(t *testing.T) {
	logs := captureLogs(t)
	err := fmt.Errorf("coins: %w", apierror.New(http.StatusServiceUnavailable, []byte(`{"message":"no such wallet for you@wso2.com"}`)))
	h := func(c *gin.Context) { mapUpstreamErrorGeneric(c, err, "fallback message") }
	rec := do(testRouter(employee, http.MethodGet, "/x", h), http.MethodGet, "/x", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "fallback message") || strings.Contains(rec.Body.String(), "wso2.com") {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	out := logs.String()
	if strings.Contains(out, "wso2.com") || strings.Contains(out, "no such wallet") || !strings.Contains(out, "503") {
		t.Errorf("log = %s", out)
	}
}

// A database failure is logged by its MySQL error number only: a duplicate entry's message quotes the key,
// which can hold the caller's email. The caller gets the fixed 500.
func TestWriteInternalLogsNoDatabaseText(t *testing.T) {
	logs := captureLogs(t)
	dup := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'you@wso2.com-0192f3a4' for key 'rw_claims.uq_claims_request'"}
	h := func(c *gin.Context) { writeInternal(c, "claims: send failed", fmt.Errorf("insert claim: %w", dup)) }
	rec := do(testRouter(employee, http.MethodPost, "/x", h), http.MethodPost, "/x", "")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), ErrMsgInternal) || strings.Contains(rec.Body.String(), "wso2.com") {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	out := logs.String()
	if strings.Contains(out, "wso2.com") || strings.Contains(out, "Duplicate entry") || !strings.Contains(out, "1062") ||
		!strings.Contains(out, "claims: send failed") {
		t.Errorf("log = %s", out)
	}
}
