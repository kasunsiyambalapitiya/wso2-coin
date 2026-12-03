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
	"fmt"
	"regexp"
)

// claimNoPattern is a claim number as FormatClaimNo writes it: RW- and at least four ASCII digits. Go's \d is
// ASCII only and $ matches only at the end of the text, so "RW-0012\n" and full-width digits are refused.
var claimNoPattern = regexp.MustCompile(`^RW-\d{4,}$`)

// FormatClaimNo builds the claim number for a claim's sequence number: RW- and the number, zero-padded to
// four digits ("RW-0012", "RW-10000").
func FormatClaimNo(seq uint64) string {
	return fmt.Sprintf("RW-%04d", seq)
}

// ParseClaimNo reports whether s has the shape of a claim number. It is the check for a path parameter before
// any database call; it does not say whether the claim exists.
func ParseClaimNo(s string) bool {
	return claimNoPattern.MatchString(s)
}
