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

// Package claims holds the rules a claim must pass before it is stored (design §5.2 to §5.5, §5.9; backend-spec
// §6.1): dates, note, links, evidence counts, the hackathon name and its key, the organizer, and the claim number.
// It has no database, clock or HTTP of its own, so every rule is a plain function the send-claim service calls
// and a table test can cover. Each refusal is an *Error whose Code is the errorCode of backend-spec §6.1 and
// whose Message is a short sentence safe to show the employee: it carries no email, no balance and no claim
// content.
package claims

import (
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
)

// Claim states (design §6). The database column is an ENUM of the same four values.
const (
	StatusWaiting   = "WAITING"
	StatusApproved  = "APPROVED"
	StatusRejected  = "REJECTED"
	StatusWithdrawn = "WITHDRAWN"
)

// The limits of design §5.4 and §5.9, and of the columns that hold the values.
const (
	// MaxFiles and MaxLinks cap the evidence of one claim, each.
	MaxFiles = 3
	MaxLinks = 3
	// MaxLinkLength is the longest link, in characters (rw_claim_links.url is VARCHAR(2048)).
	MaxLinkLength = 2048
	// MaxNoteLength is the longest note, in characters (rw_claims.note is VARCHAR(500)).
	MaxNoteLength = 500
	// MinEventNameLength and MaxEventNameLength bound a hackathon name after trimming. The key computed from
	// the name must fit the same maximum (rw_claims.event_key is VARCHAR(120)).
	MinEventNameLength = 3
	MaxEventNameLength = 120
)

// The errorCode values of backend-spec §6.1 that this package returns.
const (
	CodeDateBeforeLaunch    = "date_before_launch"
	CodeDateInFuture        = "date_in_future"
	CodeDateOutsideWindow   = "date_outside_window"
	CodeEventNameRequired   = "event_name_required"
	CodeEventNameNotAllowed = "event_name_not_allowed"
	CodeEventNameTooLong    = "event_name_too_long"
	CodeEvidenceRequired    = "evidence_required"
	CodeTooManyFiles        = "too_many_files"
	CodeTooManyLinks        = "too_many_links"
	CodeInvalidLink         = "invalid_link"
	CodeNoteRequired        = "note_required"
	CodeNoteTooLong         = "note_too_long"
	CodeOrganizerNotAllowed = "organizer_not_allowed"
	CodeOrganizerIsSelf     = "organizer_is_self"
)

// Error is a claim refused by a rule. The handler answers 400 with {message, errorCode} built from it, so
// Message is written for the employee (frontend-spec §5.5): short, and with no email, balance or claim content.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func newError(code, message string) *Error { return &Error{Code: code, Message: message} }

// Local zones that bound "today" anywhere on Earth (design §5.2): the first date of the world is the
// latest, UTC+14, and the last date is the earliest, UTC−12.
var (
	zoneEarliestToday = time.FixedZone("UTC+14", 14*60*60)
	zoneLatestToday   = time.FixedZone("UTC-12", -12*60*60)
)

// civil returns the calendar date of t, in t's own zone, as midnight UTC.
func civil(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// CheckDate applies the date rules of design §5.2. d and launch are civil dates held as midnight UTC. A date
// is in the future when it is after today in UTC+14, so nobody is refused their own today. With windowDays
// above zero it must also be no more than windowDays before today in UTC−12, so the window is never shorter
// than the employee's own. Zero (or less) means no window.
func CheckDate(d, launch time.Time, windowDays int, now time.Time) error {
	d, launch = civil(d), civil(launch)
	if d.Before(launch) {
		return newError(CodeDateBeforeLaunch, fmt.Sprintf(
			"Pick a date on or after %s. That is when Rewards launched, and earlier activities do not earn coins.",
			launch.Format(time.DateOnly)))
	}
	if d.After(civil(now.In(zoneEarliestToday))) {
		return newError(CodeDateInFuture, "The date cannot be in the future.")
	}
	if windowDays > 0 {
		// Whole days between the two dates; seconds in int64 cannot overflow for any real date, which a
		// floor built with AddDate(0, 0, -windowDays) could for an absurd window.
		ageDays := (civil(now.In(zoneLatestToday)).Unix() - d.Unix()) / (24 * 60 * 60)
		if ageDays > int64(windowDays) {
			return newError(CodeDateOutsideWindow, fmt.Sprintf(
				"This is older than %d days. Claims must be sent within %d days of the activity.", windowDays, windowDays))
		}
	}
	return nil
}

// CheckNote trims the note and checks it is 1 to 500 characters. It counts characters (runes), not bytes: 500
// Sinhala letters or emoji fit.
func CheckNote(raw string) (string, error) {
	note := strings.TrimSpace(raw)
	if note == "" {
		return "", newError(CodeNoteRequired, "Add a note about what you did.")
	}
	if utf8.RuneCountInString(note) > MaxNoteLength {
		return "", newError(CodeNoteTooLong, fmt.Sprintf("Keep the note to %d characters or fewer.", MaxNoteLength))
	}
	return note, nil
}

// CheckLinks checks the count and the shape of the evidence links: at most 3, each an https URL of at most
// 2,048 characters, with a host and no user info. It does not require any link; CheckEvidence counts files
// and links together.
func CheckLinks(links []string) error {
	if len(links) > MaxLinks {
		return tooManyLinks()
	}
	for _, l := range links {
		if !validLink(l) {
			return newError(CodeInvalidLink, "Use a full link that starts with https://.")
		}
	}
	return nil
}

func validLink(s string) bool {
	if utf8.RuneCountInString(s) > MaxLinkLength {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return false
	}
	return true
}

// CheckEvidence needs at least one file or link and at most 3 of each. The files and links themselves are
// judged elsewhere (sniffing, CheckLinks).
func CheckEvidence(fileCount, linkCount int) error {
	switch {
	case fileCount > MaxFiles:
		return newError(CodeTooManyFiles, fmt.Sprintf("Add at most %d files.", MaxFiles))
	case linkCount > MaxLinks:
		return tooManyLinks()
	case fileCount <= 0 && linkCount <= 0:
		return newError(CodeEvidenceRequired, "Add at least one file or link.")
	}
	return nil
}

func tooManyLinks() *Error {
	return newError(CodeTooManyLinks, fmt.Sprintf("Add at most %d links.", MaxLinks))
}

// CheckEventName applies design §5.9. With an event group (hackathons) the name is required: 3 to 120
// characters after trimming, with something left of it once EventKey has run. Without a group no name is
// taken (blank counts as none). It returns the trimmed name to show and the key to compare.
//
// The key must fit its column too. NFKC and case folding can lengthen text (the ligature ﬃ becomes "ffi", and
// U+FDFA becomes 18 characters), so a name within 120 characters can still have a longer key.
func CheckEventName(eventGroup string, name *string) (display, key string, err error) {
	display = ""
	if name != nil {
		display = strings.TrimSpace(*name)
	}
	if eventGroup == "" {
		if display != "" {
			return "", "", newError(CodeEventNameNotAllowed, "This activity does not take an event name.")
		}
		return "", "", nil
	}
	n := utf8.RuneCountInString(display)
	if n < MinEventNameLength {
		return "", "", eventNameRequired()
	}
	if n > MaxEventNameLength {
		return "", "", eventNameTooLong()
	}
	key = EventKey(display)
	if key == "" {
		return "", "", eventNameRequired()
	}
	if utf8.RuneCountInString(key) > MaxEventNameLength {
		return "", "", eventNameTooLong()
	}
	return display, key, nil
}

func eventNameRequired() *Error {
	return newError(CodeEventNameRequired, fmt.Sprintf(
		"Enter the hackathon's name, at least %d characters.", MinEventNameLength))
}

func eventNameTooLong() *Error {
	return newError(CodeEventNameTooLong, fmt.Sprintf("Keep the name to %d characters or fewer.", MaxEventNameLength))
}

// CheckOrganizer refuses an organizer on an activity whose approver is not an organizer kind, and an
// organizer who is the caller. A nil or blank organizerEmail means none was named, which every activity
// accepts, ORGANIZER ones too: with none, People Operations reviews the claim (design §5.5, see
// catalog.TakesOrganizer). Emails compare case-insensitively, as the token middleware lower-cases the caller's.
func CheckOrganizer(a catalog.Approver, organizerEmail *string, callerEmail string) error {
	if organizerEmail == nil {
		return nil
	}
	organizer := strings.ToLower(strings.TrimSpace(*organizerEmail))
	if organizer == "" {
		return nil
	}
	if a != catalog.ApproverOrganizer && a != catalog.ApproverOrganizerOrPeopleOps {
		return newError(CodeOrganizerNotAllowed, "This activity does not take an organizer.")
	}
	if organizer == strings.ToLower(strings.TrimSpace(callerEmail)) {
		return newError(CodeOrganizerIsSelf,
			"You can't be the organizer of your own claim. Leave it blank if you organized it.")
	}
	return nil
}
