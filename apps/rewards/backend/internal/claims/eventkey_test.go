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
	"testing"
	"unicode/utf8"
)

func TestEventKey(t *testing.T) {
	same := [][]string{
		{"WSO2 Hackathon, 2027", "wso2  hackathon 2027", "WSO2-Hackathon 2027", "ＷＳＯ２ Hackathon 2027"},
		{"Café Hack", "cafe hack", "CAFÉ  HACK", "Cafe\u0301 Hack"},
		{"Straße Cup", "STRASSE CUP", "strasse-cup"},
		{"  --Hack--  ", "hack", "Hack."},
		{"AI/ML Hack_2027", "ai ml hack 2027"},
		{"ﬃ Hack", "ffi hack"},
		{"Ⅷ Hack", "viii hack"},
	}
	for _, group := range same {
		want := EventKey(group[0])
		if want == "" {
			t.Errorf("EventKey(%q) is empty", group[0])
		}
		for _, s := range group[1:] {
			if got := EventKey(s); got != want {
				t.Errorf("EventKey(%q) = %q, want %q (the key of %q)", s, got, want, group[0])
			}
		}
	}

	if got := EventKey("WSO2 Hackathon, 2027"); got != "wso2 hackathon 2027" {
		t.Errorf("EventKey = %q, want %q", got, "wso2 hackathon 2027")
	}

	different := [][2]string{
		{"Hack A", "Hack B"},
		{"Hack 2026", "Hack 2027"},
		{"Hackathon", "Hack a thon"},
		{"ශ්‍රී ලංකා හැක", "ශ්‍රී ලංකා හෑක"},
	}
	for _, p := range different {
		if EventKey(p[0]) == EventKey(p[1]) {
			t.Errorf("EventKey(%q) == EventKey(%q) = %q, want different keys", p[0], p[1], EventKey(p[0]))
		}
	}

	for _, s := range []string{"", "   ", "!!!", "—·—", "()"} {
		if got := EventKey(s); got != "" {
			t.Errorf("EventKey(%q) = %q, want empty", s, got)
		}
	}
}

// Letters of Sinhala and Tamil carry spacing vowel signs (category Mc) that must stay inside the word.
func TestEventKeyKeepsSpacingMarks(t *testing.T) {
	if got := EventKey("කොළඹ"); strings.ContainsRune(got, ' ') || got == "" {
		t.Errorf("EventKey(Sinhala word) = %q, want one unbroken word", got)
	}
	if got := EventKey("කොළඹ Hackathon"); strings.Count(got, " ") != 1 {
		t.Errorf("EventKey(Sinhala word and Latin word) = %q, want exactly one space", got)
	}
	if got := EventKey("கொழும்பு ஹேக்"); strings.Count(got, " ") != 1 {
		t.Errorf("EventKey(Tamil words) = %q, want exactly one space", got)
	}
}

func TestEventKeyIsStable(t *testing.T) {
	inputs := []string{
		"WSO2 Hackathon, 2027", "ΑΣ ΣΑ", "İstanbul Hack", "ǅ", "ẞ", "ﷺ", "ﬃ", "Ⅷ", "ｈａｃｋ", "ǆ Hack",
		"கொழும்பு ஹேக்", "කොළඹ", "😀 Hack 😀", "ᾳ", "ﬁnal ﬂight", "K Hack", "Å ångström",
	}
	for _, in := range inputs {
		k := EventKey(in)
		if again := EventKey(k); again != k {
			t.Errorf("EventKey is not idempotent for %q: %q then %q", in, k, again)
		}
		if k != strings.TrimSpace(k) || strings.Contains(k, "  ") {
			t.Errorf("EventKey(%q) = %q has stray spaces", in, k)
		}
	}
}

func TestEventNameRules(t *testing.T) {
	str := func(s string) *string { return &s }
	tests := []struct {
		name        string
		group       string
		in          *string
		wantDisplay string
		wantKey     string
		want        string
	}{
		{"hackathon, no name", "hackathon", nil, "", "", CodeEventNameRequired},
		{"hackathon, empty", "hackathon", str(""), "", "", CodeEventNameRequired},
		{"hackathon, blank", "hackathon", str("    "), "", "", CodeEventNameRequired},
		{"hackathon, two letters", "hackathon", str("ab"), "", "", CodeEventNameRequired},
		{"hackathon, two letters padded", "hackathon", str("  ab  "), "", "", CodeEventNameRequired},
		{"hackathon, punctuation only", "hackathon", str("!!!"), "", "", CodeEventNameRequired},
		{"hackathon, three letters", "hackathon", str("abc"), "abc", "abc", ""},
		{"hackathon, trimmed", "hackathon", str("  WSO2 Hackathon, 2027 "), "WSO2 Hackathon, 2027", "wso2 hackathon 2027", ""},
		{"hackathon, 120 letters", "hackathon", str(strings.Repeat("a", 120)), strings.Repeat("a", 120), strings.Repeat("a", 120), ""},
		{"hackathon, 121 letters", "hackathon", str(strings.Repeat("a", 121)), "", "", CodeEventNameTooLong},
		{"hackathon, 120 Sinhala letters", "hackathon", str(strings.Repeat("ශ", 120)), strings.Repeat("ශ", 120), strings.Repeat("ශ", 120), ""},
		{"hackathon, 121 Sinhala letters", "hackathon", str(strings.Repeat("ශ", 121)), "", "", CodeEventNameTooLong},
		{"hackathon, 121 runes with padding", "hackathon", str(" " + strings.Repeat("a", 120) + " "), strings.Repeat("a", 120), strings.Repeat("a", 120), ""},
		// NFKC and case folding lengthen text: the key, not just the name, must fit VARCHAR(120).
		{"hackathon, 40 ligatures make a 120-letter key", "hackathon", str(strings.Repeat("ﬃ", 40)), strings.Repeat("ﬃ", 40), strings.Repeat("ffi", 40), ""},
		{"hackathon, 41 ligatures overflow the key", "hackathon", str(strings.Repeat("ﬃ", 41)), "", "", CodeEventNameTooLong},
		{"hackathon, 120 ligatures overflow the key", "hackathon", str(strings.Repeat("ﬃ", 120)), "", "", CodeEventNameTooLong},
		{"hackathon, 7 long ligatures overflow the key", "hackathon", str(strings.Repeat("ﷺ", 7)), "", "", CodeEventNameTooLong},
		{"hackathon, 121 punctuation marks", "hackathon", str(strings.Repeat("!", 121)), "", "", CodeEventNameTooLong},
		{"no group, no name", "", nil, "", "", ""},
		{"no group, blank name", "", str("   "), "", "", ""},
		{"no group, a name", "", str("x"), "", "", CodeEventNameNotAllowed},
		{"no group, a long name", "", str(strings.Repeat("a", 500)), "", "", CodeEventNameNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			display, key, err := CheckEventName(tt.group, tt.in)
			if got := codeOf(t, err); got != tt.want {
				t.Fatalf("CheckEventName code = %q, want %q", got, tt.want)
			}
			if display != tt.wantDisplay || key != tt.wantKey {
				t.Errorf("CheckEventName = (%q, %q), want (%q, %q)", display, key, tt.wantDisplay, tt.wantKey)
			}
			if n := utf8.RuneCountInString(key); n > MaxEventNameLength {
				t.Errorf("returned key has %d characters, over the column's %d", n, MaxEventNameLength)
			}
		})
	}
}

func TestEventKeyIgnoresInvisibleCharacters(t *testing.T) {
	want := EventKey("Hackathon 2027")
	for _, s := range []string{"Hack\u200bathon 2027", "Hack\u200dathon\u2060 2027", "\ufeffHackathon 2027", "Hackathon\u00ad 2027"} {
		if got := EventKey(s); got != want {
			t.Errorf("EventKey(%q) = %q, want %q", s, got, want)
		}
	}
}

func FuzzEventKey(f *testing.F) {
	for _, s := range []string{"WSO2 Hackathon, 2027", "ﬃ", "\ufdfa", "İ", "ΑΣ", "ශ්\u200dරී ලංකා", "கொழும்பு", "e\u0301", "\xff\xfe"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		k := EventKey(s)
		if !utf8.ValidString(k) {
			t.Fatalf("EventKey(%q) = %q is not valid UTF-8", s, k)
		}
		if k != strings.TrimSpace(k) || strings.Contains(k, "  ") {
			t.Fatalf("EventKey(%q) = %q has stray spaces", s, k)
		}
		if again := EventKey(k); again != k {
			t.Fatalf("EventKey(%q) = %q, but its own key maps to %q", s, k, again)
		}
	})
}
