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
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	long := strings.Repeat("word ", 20)                              // 100 characters of four-letter words
	cut := strings.Repeat("word-", 10) + "word"                      // 54 characters: eleven words fit, the 12th does not
	oneWord := strings.Repeat("a", 100)                              // no hyphen to cut at
	word55 := strings.Repeat("a", 55)                                // a word that ends exactly at the limit
	word54 := strings.Repeat("b", 54)                                // a word that ends one short of the limit
	whole := strings.Repeat("a", 27) + "-" + strings.Repeat("a", 27) // 55 characters

	for _, tc := range []struct {
		name, in, want string
	}{
		{"seed activity", "Organize or lead a CSR activity", "organize-or-lead-a-csr-activity"},
		{"accent dropped", "Café  Run!", "cafe-run"},
		{"several accents", "Crème brûlée à la façon", "creme-brulee-a-la-facon"},
		{"Sinhala only", "ශ්‍රී ලංකා", ""},
		{"Sinhala between Latin words", "Run ශ්‍රී ලංකා Run", "run-run"},
		{"empty", "", ""},
		{"only punctuation", " -- !! __ ", ""},
		{"full-width letters", "ＦｕｌｌＷｉｄｔｈ １２", "fullwidth-12"},
		{"ligature", "ﬁre ﬂow", "fire-flow"},
		{"underscores and dots", "a_b.c", "a-b-c"},
		{"digits", "Version 2.0", "version-2-0"},
		{"leading and trailing separators", "  --Leading--  ", "leading"},
		{"runs of separators", "a  --  b", "a-b"},
		{"already a slug", "fire-marshal", "fire-marshal"},
		{"100 characters in words", long, cut},
		{"100 characters in one word", oneWord, strings.Repeat("a", 55)},
		{"word ending at the limit", word55 + " tail", word55},
		{"word ending one short", word54 + " tail", word54},
		{"one over the limit, cut at the hyphen", word54 + "-c", word54},
		{"55 characters fit whole", whole, whole},
	} {
		got := Slug(tc.in)
		if got != tc.want {
			t.Errorf("%s: Slug(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
		if got == "" {
			continue
		}
		if len(got) > 55 {
			t.Errorf("%s: Slug is %d characters, want at most 55", tc.name, len(got))
		}
		if strings.HasSuffix(got, "-") {
			t.Errorf("%s: Slug(%q) = %q ends with a hyphen", tc.name, tc.in, got)
		}
		if !ValidSlug(got) {
			t.Errorf("%s: ValidSlug(Slug(%q) = %q) = false", tc.name, tc.in, got)
		}
	}
}

func TestSlugCandidate(t *testing.T) {
	const hex = "0123abcd"
	base55 := strings.Repeat("a", 55)
	// A base longer than Slug ever returns (70 characters): cut at the hyphen, so the fallback still fits the id.
	base70 := strings.Repeat("x", 30) + "-" + strings.Repeat("y", 39)

	for _, tc := range []struct {
		name string
		base string
		kind Kind
		n    int
		want string
	}{
		{"first try is the base", "fire-marshal", KindActivity, 1, "fire-marshal"},
		{"second try", "fire-marshal", KindActivity, 2, "fire-marshal-2"},
		{"last numbered try", "fire-marshal", KindActivity, 20, "fire-marshal-20"},
		{"first hex try", "fire-marshal", KindActivity, 21, "fire-marshal-" + hex},
		{"hex stays for later tries", "fire-marshal", KindActivity, 500, "fire-marshal-" + hex},
		{"55-character base, first try", base55, KindActivity, 1, base55},
		{"55-character base, second try", base55, KindActivity, 2, base55 + "-2"},
		{"55-character base, last numbered try", base55, KindActivity, 20, base55 + "-20"},
		{"55-character base, hex fallback", base55, KindActivity, 21, base55 + "-" + hex},
		{"empty base, category", "", KindCategory, 1, "category-" + hex},
		{"empty base, sub-category", "", KindSubcategory, 1, "subcategory-" + hex},
		{"empty base, activity", "", KindActivity, 1, "activity-" + hex},
		{"empty base, later try", "", KindActivity, 7, "activity-" + hex},
		{"too-long base, hex fallback", base70, KindCategory, 21, strings.Repeat("x", 30) + "-" + hex},
		{"too-long base, first try", base70, KindCategory, 1, strings.Repeat("x", 30)},
		{"try below one is the base", "fire-marshal", KindActivity, 0, "fire-marshal"},
	} {
		got, err := SlugCandidate(tc.base, tc.kind, tc.n, hex)
		if err != nil {
			t.Errorf("%s: SlugCandidate: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: SlugCandidate = %q, want %q", tc.name, got, tc.want)
		}
		if len(got) > 64 {
			t.Errorf("%s: SlugCandidate is %d characters, want at most 64", tc.name, len(got))
		}
		if !ValidSlug(got) {
			t.Errorf("%s: ValidSlug(%q) = false", tc.name, got)
		}
	}

	// The longest base Slug returns, taken to the end of the fallback, fills the id exactly.
	if got, err := SlugCandidate(base55, KindActivity, 21, hex); err != nil || len(got) != 64 {
		t.Errorf("55-character base with the hex suffix is %d characters (%v), want 64", len(got), err)
	}
}

// A name of any length goes through Slug and the whole run of candidates and always fits the id column.
func TestSlugCandidatesOfALongName(t *testing.T) {
	base := Slug(strings.Repeat("Represent WSO2 in a competition ", 10))
	for n := 1; n <= 25; n++ {
		got, err := SlugCandidate(base, KindActivity, n, "deadbeef")
		if err != nil || len(got) > 64 || !ValidSlug(got) {
			t.Errorf("candidate %d = %q (%d characters, %v)", n, got, len(got), err)
		}
	}
}

// The hex suffix is 8 lower-case hex characters, which the caller draws afresh for each try. A suffix that is not
// would make an id that is too long or fails ValidSlug, so SlugCandidate refuses it with ErrBadSlugSuffix and an
// empty id (an error, not a panic: a bug in the caller's draw must not take the process down mid-request) wherever
// the suffix is used, and ignores it where it is not.
func TestSlugCandidateRefusesABadHex(t *testing.T) {
	for _, hex := range []string{"", "abc", "0123abc", "0123abcde", "0123ABCD", "0123abcg", "0123abc-", " 0123abc", "0123abc\n"} {
		if got, err := SlugCandidate("fire-marshal", KindActivity, 21, hex); !errors.Is(err, ErrBadSlugSuffix) || got != "" {
			t.Errorf("hex %q after the numbered tries = %q, %v, want ErrBadSlugSuffix and no id", hex, got, err)
		}
		if got, err := SlugCandidate("", KindCategory, 1, hex); !errors.Is(err, ErrBadSlugSuffix) || got != "" {
			t.Errorf("hex %q for an empty base = %q, %v, want ErrBadSlugSuffix and no id", hex, got, err)
		}
		// Where the suffix is not used, it is not looked at.
		for _, n := range []int{1, 20} {
			if got, err := SlugCandidate("fire-marshal", KindActivity, n, hex); err != nil || got == "" {
				t.Errorf("hex %q on numbered try %d = %q, %v, want the id, where the suffix is not used", hex, n, got, err)
			}
		}
	}
	for _, hex := range []string{"00000000", "0123abcd", "ffffffff", "deadbeef"} {
		if _, err := SlugCandidate("fire-marshal", KindActivity, 21, hex); err != nil {
			t.Errorf("hex %q was refused: %v", hex, err)
		}
	}
}
