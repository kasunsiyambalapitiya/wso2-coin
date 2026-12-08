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

package repository

import (
	"context"
	"strings"
	"testing"
)

// A queued email with no dedupe key is refused with an error, whether or not email is on and whoever the recipient
// is: the key is what makes a replayed step a no-op, and with the unique index on it an empty key would queue the
// first such email and silently drop every later one. It is a bug in the caller, so it is loud in a test, where
// email is off, as well as in production. No database is needed: the check comes first.
func TestEnqueueRefusesAnEmptyDedupeKey(t *testing.T) {
	for _, on := range []bool{false, true} {
		s := New(nil)
		if on {
			s.EnableEmail()
		}
		for _, to := range []string{"lead@example.com", "", "not an address"} {
			_, err := s.QueueEmail(context.Background(), "claim_waiting", to, map[string]string{"claimNo": "RW-1"}, "")
			if err == nil || !strings.Contains(err.Error(), "dedupe key") {
				t.Errorf("email on = %v, to %q: err = %v, want a refusal naming the dedupe key", on, to, err)
			}
		}
	}
}
