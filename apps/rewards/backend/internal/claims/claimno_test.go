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

package claims

import (
	"math"
	"testing"
)

func TestClaimNo(t *testing.T) {
	format := []struct {
		seq  uint64
		want string
	}{
		{0, "RW-0000"},
		{1, "RW-0001"},
		{12, "RW-0012"},
		{9999, "RW-9999"},
		{10000, "RW-10000"},
		{123456, "RW-123456"},
		{math.MaxUint64, "RW-18446744073709551615"},
	}
	for _, tt := range format {
		got := FormatClaimNo(tt.seq)
		if got != tt.want {
			t.Errorf("FormatClaimNo(%d) = %q, want %q", tt.seq, got, tt.want)
		}
		if !ParseClaimNo(got) {
			t.Errorf("ParseClaimNo(%q) = false, want true", got)
		}
	}

	parse := []struct {
		in   string
		want bool
	}{
		{"RW-0012", true},
		{"RW-10000", true},
		{"RW-0000", true},
		{"rw-0012", false},
		{"Rw-0012", false},
		{"RW-12", false},
		{"RW-012", false},
		{"RW-0012x", false},
		{"RW-0012\n", false},
		{"\nRW-0012", false},
		{" RW-0012", false},
		{"RW-0012 ", false},
		{"RW-00 12", false},
		{"RW-", false},
		{"RW0012", false},
		{"RW--0012", false},
		{"RW-+0012", false},
		{"RW-００１２", false},
		{"RW-٠٠١٢", false},
		{"XRW-0012", false},
		{"", false},
	}
	for _, tt := range parse {
		if got := ParseClaimNo(tt.in); got != tt.want {
			t.Errorf("ParseClaimNo(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}
