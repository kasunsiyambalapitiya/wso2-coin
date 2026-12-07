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

// Package company holds the organization's email domains, which decide who counts
// as a member of the organization.
package company

import "strings"

// Domains is the set of email domains that belong to the organization.
type Domains []string

// Parse reads a comma-separated list of domains, such as "wso2.com,choreolabs.com".
// Blank entries are dropped, so an empty list matches nobody.
func Parse(list string) Domains {
	var domains Domains
	for _, part := range strings.Split(list, ",") {
		domain := strings.ToLower(strings.TrimSpace(part))
		domain = strings.TrimPrefix(domain, "@")
		if domain != "" && !domains.contains(domain) {
			domains = append(domains, domain)
		}
	}
	return domains
}

// Has reports whether email is in one of the domains. The domain must match in
// full: a subdomain of a listed domain does not count.
func (d Domains) Has(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return false
	}
	return d.contains(email[at+1:])
}

// String returns the domains as a comma-separated list.
func (d Domains) String() string {
	return strings.Join(d, ",")
}

func (d Domains) contains(domain string) bool {
	for _, known := range d {
		if known == domain {
			return true
		}
	}
	return false
}
