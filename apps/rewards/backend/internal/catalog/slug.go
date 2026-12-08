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

package catalog

import (
	"errors"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Kind is the kind of catalog item a slug names. It only decides the prefix of a slug made from a name with no
// Latin letters.
type Kind string

// The three kinds of catalog item.
const (
	KindCategory    Kind = "CATEGORY"
	KindSubcategory Kind = "SUBCATEGORY"
	KindActivity    Kind = "ACTIVITY"
)

const (
	// maxSlugBase is the longest base of a slug: with the hyphen and 8 hex characters of the fallback it fills
	// maxSlugLength exactly (55 + 1 + 8 = 64).
	maxSlugBase = 55
	// maxCountedTry is the last try that is numbered (base-2 … base-20); after it the suffix is hex.
	maxCountedTry = 20
)

// Slug turns a name into the base of an id: lower-case ASCII letters and digits in runs split by single
// hyphens (plan call 17). Accents are dropped (NFKD, so é gives e and a full-width letter its Latin
// one); every other character, and every run of them, becomes one hyphen. The result is at most 55
// characters, cut at a hyphen when the name is longer, and is "" when no Latin letter or digit remains (a name
// in Sinhala or Tamil only). A non-empty result always passes ValidSlug.
func Slug(name string) string {
	var b strings.Builder
	gap := false // a separator was seen since the last character written
	for _, r := range norm.NFKD.String(name) {
		switch {
		case r >= 'A' && r <= 'Z':
			r += 'a' - 'A'
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case unicode.Is(unicode.Mn, r):
			continue // an accent: dropped, and it does not split the word
		default:
			gap = b.Len() > 0 // no hyphen at the start
			continue
		}
		if gap {
			b.WriteByte('-')
			gap = false
		}
		b.WriteRune(r)
	}
	return cutSlug(b.String(), maxSlugBase)
}

// cutSlug shortens a slug to at most max characters: at the last hyphen that fits, so a word is not split,
// and in the middle of the word only when it is the only one. Its input has no leading, trailing or doubled
// hyphen, and neither has its result.
func cutSlug(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if s[max] == '-' { // the word ends exactly at the limit
		return s[:max]
	}
	if i := strings.LastIndexByte(s[:max], '-'); i > 0 {
		return s[:i]
	}
	return s[:max]
}

// ErrBadSlugSuffix: the random suffix handed to SlugCandidate is not 8 lower-case hex characters.
var ErrBadSlugSuffix = errors.New("catalog: a slug's random suffix must be 8 lower-case hex characters")

// SlugCandidate is the n-th id to try for a new item whose name made base (n starts at 1). Try 1 is the base,
// tries 2 to 20 are base-2 … base-20, and every later try is base-<hex>, where hex is exactly 8 lower-case hex
// characters the caller draws afresh for each try (anything else is ErrBadSlugSuffix where the suffix is used, with
// no id: another one would make an id that is too long or not a slug; where it is not used it is not looked at). A
// base of "" (Slug found no Latin letter) gives <kind>-<hex> on every try, e.g. activity-1f3a9c2e. A base longer than
// Slug returns is cut to 55 characters first, so every result is at most 64 characters, the width of the id
// columns, and passes ValidSlug.
func SlugCandidate(base string, k Kind, n int, hex string) (string, error) {
	base = cutSlug(base, maxSlugBase)
	switch {
	case base == "":
		return withSuffix(strings.ToLower(string(k)), hex)
	case n <= 1:
		return base, nil
	case n <= maxCountedTry:
		return base + "-" + strconv.Itoa(n), nil
	}
	return withSuffix(base, hex)
}

// hexLength is the length of the random suffix of a slug.
const hexLength = 8

// withSuffix is prefix-hex, or ErrBadSlugSuffix when hex is not hexLength lower-case hex characters.
func withSuffix(prefix, hex string) (string, error) {
	if len(hex) != hexLength {
		return "", ErrBadSlugSuffix
	}
	for i := 0; i < len(hex); i++ {
		if c := hex[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", ErrBadSlugSuffix
		}
	}
	return prefix + "-" + hex, nil
}
