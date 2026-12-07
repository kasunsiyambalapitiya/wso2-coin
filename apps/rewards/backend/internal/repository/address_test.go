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

package repository_test

import (
	"strings"
	"testing"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// UsableAddress is the one rule for an address the outbox takes: the outbox skips what it refuses, and startup
// refuses a setting it refuses, so no configured address is skipped on every event. One address, written as the
// outbox stores it (lower case, no space around it).
func TestUsableAddress(t *testing.T) {
	local64 := strings.Repeat("a", 64)
	at320 := local64 + "@" + strings.Repeat("b", 252) + ".co" // 64 + 1 + 255 = 320, the width of the column
	for _, good := range []string{
		"lead@wso2.com", "people-ops@wso2.com", "o'brien+tag@wso2.com", "first.last@sub.wso2.com", "a@b", "x_y@z.io", at320,
	} {
		if !repository.UsableAddress(good) {
			t.Errorf("UsableAddress(%q) = false, want true", good)
		}
	}
	for name, bad := range map[string]string{
		"empty":            "",
		"blank":            " ",
		"no @":             "nobody",
		"nothing before @": "@wso2.com",
		"nothing after @":  "lead@",
		"two @":            "a@b@wso2.com",
		"a list":           "a@wso2.com,b@wso2.com",
		"a semicolon list": "a@wso2.com;b@wso2.com",
		"a space":          "le ad@wso2.com",
		"a tab":            "lead\t@wso2.com",
		"a line break":     "lead\n@wso2.com",
		"a colon":          "mailto:lead@wso2.com",
		"angle brackets":   "<lead@wso2.com>",
		"a quote":          `"lead"@wso2.com`,
		"parentheses":      "lead(x)@wso2.com",
		"square brackets":  "lead[x]@wso2.com",
		"a backslash":      `lead\x@wso2.com`,
		"non-ASCII":        "léad@wso2.com",
		"a NUL":            "lead\x00@wso2.com",
		"a control char":   "lead\x01@wso2.com",
		"DEL":              "lead\x7f@wso2.com",
		"321 characters":   at320 + "m",
	} {
		if repository.UsableAddress(bad) {
			t.Errorf("UsableAddress(%s) = true, want false", name)
		}
	}
}
