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

package company

import "testing"

func TestParse(t *testing.T) {
	got := Parse(" WSO2.com, @choreolabs.com ,,wso2.com ")
	if got.String() != "wso2.com,choreolabs.com" {
		t.Errorf("Parse = %q, want wso2.com,choreolabs.com", got.String())
	}
	if len(Parse(" , ")) != 0 {
		t.Error("a blank list should hold no domains")
	}
}

func TestHas(t *testing.T) {
	domains := Parse("wso2.com,choreolabs.com")
	cases := []struct {
		email string
		want  bool
	}{
		{"alice@wso2.com", true},
		{" Bob@ChoreoLabs.com ", true},
		{"carol@gmail.com", false},
		{"dave@lk.wso2.com", false},
		{"erin@notwso2.com", false},
		{"wso2.com", false},
		{"", false},
	}
	for _, c := range cases {
		if got := domains.Has(c.email); got != c.want {
			t.Errorf("Has(%q) = %v, want %v", c.email, got, c.want)
		}
	}
	if (Domains{}).Has("alice@wso2.com") || (Domains{}).Has("alice@") {
		t.Error("an empty list should match nobody")
	}
}
