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
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wso2/wso2-coin/apps/rewards-app/backend/internal/catalog"
)

// codeOf returns the claims.Error code of err, "" for nil. A non-nil error of another type fails the test.
func codeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("error %v (%T) is not a *claims.Error", err, err)
	}
	if ce.Message == "" {
		t.Errorf("error %s has an empty message", ce.Code)
	}
	return ce.Code
}

func date(s string) time.Time {
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return d
}

func at(s string) time.Time {
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return ts
}

func TestErrorImplementsError(t *testing.T) {
	var err error = &Error{Code: CodeInvalidLink, Message: "Use a full link."}
	if err.Error() != "Use a full link." {
		t.Errorf("Error() = %q, want the message", err.Error())
	}
	wrapped := errors.Join(errors.New("context"), err)
	var ce *Error
	if !errors.As(wrapped, &ce) || ce.Code != CodeInvalidLink {
		t.Errorf("errors.As through a wrap = %v, %v", ce, errors.As(wrapped, &ce))
	}
}

func TestStatusConstants(t *testing.T) {
	got := []string{StatusWaiting, StatusApproved, StatusRejected, StatusWithdrawn}
	want := []string{"WAITING", "APPROVED", "REJECTED", "WITHDRAWN"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("status %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestDateRules(t *testing.T) {
	launch := date("2027-01-01")
	now := at("2027-03-15T10:00:00Z")
	tests := []struct {
		name   string
		d      string
		window int
		now    time.Time
		want   string
	}{
		{"before launch", "2026-12-31", 0, now, CodeDateBeforeLaunch},
		{"launch day", "2027-01-01", 0, now, ""},
		{"old date with no window", "2027-01-02", 0, now, ""},
		{"already the 16th in UTC+14", "2027-03-16", 0, now, ""},
		{"the 17th is in the future", "2027-03-17", 0, now, CodeDateInFuture},
		{"far future", "2030-01-01", 0, now, CodeDateInFuture},
		{"window floor", "2027-02-12", 30, now, ""},
		{"one day past the floor", "2027-02-11", 30, now, CodeDateOutsideWindow},
		{"UTC-12 today", "2027-03-14", 30, now, ""},
		{"before launch beats the window", "2026-12-31", 30, now, CodeDateBeforeLaunch},
		{"future beats nothing else", "2027-03-17", 30, now, CodeDateInFuture},
		{"negative window means none", "2027-01-02", -5, now, ""},
		{"huge window never overflows", "2027-01-01", 2_000_000_000, now, ""},
		// UTC+14 reaches the 16th at 10:00:00Z exactly.
		{"1s before UTC+14 midnight", "2027-03-16", 0, at("2027-03-15T09:59:59Z"), CodeDateInFuture},
		{"UTC+14 midnight", "2027-03-16", 0, at("2027-03-15T10:00:00Z"), ""},
		// UTC-12 reaches the 15th at 12:00:00Z exactly; the floor moves up a day with it.
		{"floor before UTC-12 midnight", "2027-02-12", 30, at("2027-03-15T11:59:59Z"), ""},
		{"floor after UTC-12 midnight", "2027-02-12", 30, at("2027-03-15T12:00:00Z"), CodeDateOutsideWindow},
		{"floor after UTC-12 midnight, next day ok", "2027-02-13", 30, at("2027-03-15T12:00:00Z"), ""},
		// The instant decides, not the zone the caller holds it in.
		{"now held in UTC+5:30", "2027-03-17", 0, now.In(time.FixedZone("x", 5*3600+1800)), CodeDateInFuture},
		{"window of 1 day, the floor", "2027-03-13", 1, now, ""},
		{"window of 1 day, one past the floor", "2027-03-12", 1, now, CodeDateOutsideWindow},
		{"window of 1 day, floor moves at UTC-12 midnight", "2027-03-13", 1, at("2027-03-15T12:00:00Z"), CodeDateOutsideWindow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := codeOf(t, CheckDate(date(tt.d), launch, tt.window, tt.now))
			if got != tt.want {
				t.Errorf("CheckDate(%s, window %d, now %s) = %q, want %q", tt.d, tt.window, tt.now, got, tt.want)
			}
		})
	}
}

func TestDateMessagesNameTheRule(t *testing.T) {
	launch := date("2027-01-01")
	now := at("2027-03-15T10:00:00Z")
	err := CheckDate(date("2026-12-31"), launch, 0, now)
	if !strings.Contains(err.Error(), "2027-01-01") {
		t.Errorf("before-launch message %q does not name the launch date", err)
	}
	err = CheckDate(date("2027-02-01"), launch, 30, now)
	if !strings.Contains(err.Error(), "30 days") {
		t.Errorf("window message %q does not name the window", err)
	}
}

func TestNoteCountsRunes(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantNote string
		want     string
	}{
		{"500 Sinhala letters", strings.Repeat("ශ", 500), strings.Repeat("ශ", 500), ""},
		{"501 Sinhala letters", strings.Repeat("ශ", 501), "", CodeNoteTooLong},
		{"500 emoji", strings.Repeat("😀", 500), strings.Repeat("😀", 500), ""},
		{"501 emoji", strings.Repeat("😀", 501), "", CodeNoteTooLong},
		{"500 Tamil letters", strings.Repeat("த", 500), strings.Repeat("த", 500), ""},
		{"500 ASCII", strings.Repeat("a", 500), strings.Repeat("a", 500), ""},
		{"501 ASCII", strings.Repeat("a", 501), "", CodeNoteTooLong},
		{"trailing space is not counted", strings.Repeat("a", 500) + "   ", strings.Repeat("a", 500), ""},
		{"blank", "   ", "", CodeNoteRequired},
		{"empty", "", "", CodeNoteRequired},
		{"only whitespace kinds", " \t\n 　 ", "", CodeNoteRequired},
		{"trimmed", "  Gave a talk \n", "Gave a talk", ""},
		{"inner newline kept", "line one\nline two", "line one\nline two", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			note, err := CheckNote(tt.in)
			if got := codeOf(t, err); got != tt.want {
				t.Fatalf("CheckNote code = %q, want %q", got, tt.want)
			}
			if note != tt.wantNote {
				t.Errorf("note = %q, want %q", note, tt.wantNote)
			}
		})
	}
}

func TestEvidenceRules(t *testing.T) {
	tests := []struct {
		name         string
		files, links int
		want         string
	}{
		{"none", 0, 0, CodeEvidenceRequired},
		{"one file", 1, 0, ""},
		{"one link", 0, 1, ""},
		{"three of each", 3, 3, ""},
		{"four files", 4, 0, CodeTooManyFiles},
		{"four links", 0, 4, CodeTooManyLinks},
		{"four files and a link", 4, 1, CodeTooManyFiles},
		{"a file and four links", 1, 4, CodeTooManyLinks},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeOf(t, CheckEvidence(tt.files, tt.links)); got != tt.want {
				t.Errorf("CheckEvidence(%d, %d) = %q, want %q", tt.files, tt.links, got, tt.want)
			}
		})
	}
}

func TestLinkRules(t *testing.T) {
	const base = "https://example.com/"
	long := func(n int) string { return base + strings.Repeat("a", n-len(base)) }
	longSinhala := func(n int) string { return base + strings.Repeat("ශ", n-len(base)) }
	tests := []struct {
		name  string
		links []string
		want  string
	}{
		{"none", nil, ""},
		{"credly", []string{"https://www.credly.com/b/1"}, ""},
		{"three", []string{"https://a.com", "https://b.com/x?y=1#z", "https://c.com:8443/p"}, ""},
		{"four", []string{"https://a.com", "https://b.com", "https://c.com", "https://d.com"}, CodeTooManyLinks},
		{"four invalid still too many", []string{"x", "x", "x", "x"}, CodeTooManyLinks},
		{"http", []string{"http://x.com"}, CodeInvalidLink},
		{"user info", []string{"https://user:pw@x.com"}, CodeInvalidLink},
		{"user only", []string{"https://user@x.com"}, CodeInvalidLink},
		{"empty user info", []string{"https://@x.com"}, CodeInvalidLink},
		{"no host", []string{"https://"}, CodeInvalidLink},
		{"no host with path", []string{"https:///path"}, CodeInvalidLink},
		{"port only", []string{"https://:443"}, CodeInvalidLink},
		{"opaque", []string{"https:x.com"}, CodeInvalidLink},
		{"ftp", []string{"ftp://x.com"}, CodeInvalidLink},
		{"javascript", []string{"javascript:alert(1)"}, CodeInvalidLink},
		{"scheme relative", []string{"//x.com"}, CodeInvalidLink},
		{"bare host", []string{"www.credly.com/b/1"}, CodeInvalidLink},
		{"empty", []string{""}, CodeInvalidLink},
		{"spaces only", []string{"   "}, CodeInvalidLink},
		{"leading space", []string{" https://x.com"}, CodeInvalidLink},
		{"control character", []string{"https://x.com/a\nb"}, CodeInvalidLink},
		{"parse error", []string{"https://x.com/%zz"}, CodeInvalidLink},
		{"bad port", []string{"https://x.com:port/"}, CodeInvalidLink},
		{"one bad among good", []string{"https://a.com", "http://b.com"}, CodeInvalidLink},
		{"upper-case scheme", []string{"HTTPS://X.COM/B"}, ""},
		{"2048 characters", []string{long(2048)}, ""},
		{"2049 characters", []string{long(2049)}, CodeInvalidLink},
		{"2048 Sinhala characters", []string{longSinhala(2048)}, ""},
		{"2049 Sinhala characters", []string{longSinhala(2049)}, CodeInvalidLink},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeOf(t, CheckLinks(tt.links)); got != tt.want {
				t.Errorf("CheckLinks = %q, want %q", got, tt.want)
			}
		})
	}
	if n := utf8.RuneCountInString(long(2048)); n != 2048 {
		t.Fatalf("test helper builds %d characters, want 2048", n)
	}
}

func TestCheckOrganizer(t *testing.T) {
	amaya := "amaya@wso2.com"
	self := "me@wso2.com"
	selfUpper := " ME@WSO2.COM "
	blank := "   "
	tests := []struct {
		name      string
		approver  catalog.Approver
		organizer *string
		want      string
	}{
		{"organizer, none named", catalog.ApproverOrganizer, nil, ""},
		{"organizer, someone else", catalog.ApproverOrganizer, &amaya, ""},
		{"organizer or people ops, someone else", catalog.ApproverOrganizerOrPeopleOps, &amaya, ""},
		{"organizer, blank string", catalog.ApproverOrganizer, &blank, ""},
		{"organizer, self", catalog.ApproverOrganizer, &self, CodeOrganizerIsSelf},
		{"organizer or people ops, self", catalog.ApproverOrganizerOrPeopleOps, &self, CodeOrganizerIsSelf},
		{"organizer, self in other case", catalog.ApproverOrganizer, &selfUpper, CodeOrganizerIsSelf},
		{"lead, none named", catalog.ApproverLead, nil, ""},
		{"lead, organizer named", catalog.ApproverLead, &amaya, CodeOrganizerNotAllowed},
		{"people ops, organizer named", catalog.ApproverPeopleOps, &amaya, CodeOrganizerNotAllowed},
		{"house or people ops, organizer named", catalog.ApproverHouseOrPeopleOps, &amaya, CodeOrganizerNotAllowed},
		{"automatic, organizer named", catalog.ApproverAutomatic, &amaya, CodeOrganizerNotAllowed},
		{"lead, self named: not allowed first", catalog.ApproverLead, &self, CodeOrganizerNotAllowed},
		{"lead, blank string", catalog.ApproverLead, &blank, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeOf(t, CheckOrganizer(tt.approver, tt.organizer, "me@wso2.com")); got != tt.want {
				t.Errorf("CheckOrganizer = %q, want %q", got, tt.want)
			}
		})
	}
}
