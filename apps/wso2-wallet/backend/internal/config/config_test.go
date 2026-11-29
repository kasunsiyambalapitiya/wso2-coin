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

package config

import "testing"

func TestValidateInitialCoinsAmount(t *testing.T) {
	cases := []struct {
		amount string
		ok     bool
	}{
		{"10", true},
		{"0.5", true},
		{"9999999999.999999999", true},
		{"10000000000", false},
		{"0", false},
		{"abc", false},
	}
	for _, c := range cases {
		err := validateInitialCoinsAmount(c.amount)
		if (err == nil) != c.ok {
			t.Errorf("validateInitialCoinsAmount(%q) error = %v, want ok = %v", c.amount, err, c.ok)
		}
	}
}
