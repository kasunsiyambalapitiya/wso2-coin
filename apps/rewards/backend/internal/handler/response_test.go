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

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/apierror"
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
