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
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// folder is stateless and safe to share between goroutines.
var folder = cases.Fold()

// EventKey is the loose form of an event name that two claims are compared by (design §5.9): case, accents,
// punctuation and spacing do not matter, so "WSO2 Hackathon, 2027", "wso2  hackathon 2027" and
// "ＷＳＯ２-Hackathon 2027" share a key. The steps are NFKC (full-width and ligature forms), case folding, NFD
// with the non-spacing marks removed (accents), then every run of characters that are neither letters nor
// digits becomes one space, trimmed at both ends. The result is empty for a name with no letter or digit.
//
// Two kinds of character never separate words. Spacing marks (category Mc) belong to their letter, so they
// stay: that keeps many Sinhala and Tamil vowel signs inside the word. It does not keep all of them. Some vowel
// signs (Sinhala U+0DD2 to U+0DD4 and U+0DD6, Tamil U+0BC0) and the viramas (U+0DCA, U+0BCD) are non-spacing
// (Mn), so they are removed like accents, and two names that differ only in those signs share a key. That is
// accepted (backend-spec §7.2: equal keys are a hint, not proof). Invisible format characters (Cf: zero-width
// space, joiner, byte-order mark) are dropped, as non-spacing marks are, so inserting one cannot make a name
// look new.
//
// The key can be longer than the name (NFKC turns ﬃ into "ffi"); CheckEventName holds it to the column's
// 120 characters. Equal keys are a hint for the same event, not proof: People Operations catches the rest.
func EventKey(name string) string {
	// Invalid bytes become separators first: the normalizer leaves text after one unnormalized.
	name = strings.ToValidUTF8(name, " ")
	// x/text folds Cherokee to the opposite case, so the fold alone would not make it case-insensitive.
	s := norm.NFD.String(strings.ToLower(folder.String(norm.NFKC.String(name))))
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r):
			// Dropped: part of the word it follows, or invisible.
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		default:
			pendingSpace = true
		}
	}
	return b.String()
}
