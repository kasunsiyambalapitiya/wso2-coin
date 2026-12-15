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

// Package approvals holds the rules of the approver side that need no database or HTTP: whose queue a claim
// is in, who may decide it, who may still see it, and what a rejection reason must look like. A handler asks
// these rules about a viewer built from the token (its email, whether it holds People Operations, the Houses it
// organizes) on every request; nothing here remembers anyone.
package approvals

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// MaxReasonLength is the longest rejection reason, in characters (M9).
const MaxReasonLength = 500

// The errorCode values CheckReason returns.
const (
	CodeReasonRequired = "reason_required"
	CodeReasonTooLong  = "reason_too_long"
)

// ErrOwnClaim refuses a decision on, or a view of, the caller's own claim. Nobody decides their own claim,
// People Operations included (M8); the handler answers 403 own_claim.
var ErrOwnClaim = errors.New("a claim is not decided by its own claimant")

// Error is a reason refused by a rule. The handler answers 400 with {message, errorCode} built from it, so
// Message is written for the approver: short, and with no email or claim content.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Viewer is the person asking, as the token says it right now. Houses are the Houses whose group they are in;
// GroupedHouses is every House that has a group at all (a House with none is People Operations' to decide).
type Viewer struct {
	Email         string
	PeopleOps     bool
	Houses        []int
	GroupedHouses []int
}

// Route is what decides who may act on a claim: whose claim it is, who it was routed to when it was sent and
// who decided it. ApproverEmail is set for LEAD and ORGANIZER, HouseID for HOUSE_OR_PEOPLE_OPS, and
// DecidedByEmail once somebody decided. Kind is the kind the claim recorded, not the activity's.
type Route struct {
	ClaimantEmail  string
	Kind           catalog.Approver
	ApproverEmail  string
	HouseID        *int
	DecidedByEmail string
}

// RouteOf is the route of a stored claim.
func RouteOf(c *repository.Claim) Route {
	return Route{
		ClaimantEmail:  c.UserEmail,
		Kind:           c.ApproverKind,
		ApproverEmail:  c.ApproverEmail,
		HouseID:        c.HouseID,
		DecidedByEmail: c.DecidedByEmail,
	}
}

// IsOwn reports whether the claim is the viewer's own.
func IsOwn(v Viewer, r Route) bool { return v.Email == r.ClaimantEmail }

// RoutedTo reports whether the claim is in the viewer's queue: sent to them by name (lead, organizer), to a
// House they organize, or, for People Operations, to People Operations or to a House with no group. It is never
// true for the viewer's own claim, whatever their roles. Emails compare exactly: both sides are stored and
// taken from the token trimmed and in lower case, and an empty address names nobody.
func RoutedTo(v Viewer, r Route) bool {
	if IsOwn(v, r) {
		return false
	}
	switch r.Kind {
	case catalog.ApproverLead, catalog.ApproverOrganizer:
		return sameEmail(v.Email, r.ApproverEmail)
	case catalog.ApproverHouseOrPeopleOps:
		if r.HouseID == nil {
			return false
		}
		return slices.Contains(v.Houses, *r.HouseID) || (v.PeopleOps && !slices.Contains(v.GroupedHouses, *r.HouseID))
	case catalog.ApproverPeopleOps:
		return v.PeopleOps
	}
	return false
}

// MayDecide reports whether the viewer may approve or reject the claim: it is in their queue, or they are
// People Operations (who may decide any claim but their own).
func MayDecide(v Viewer, r Route) bool {
	return !IsOwn(v, r) && (RoutedTo(v, r) || v.PeopleOps)
}

// MayView reports whether the viewer may open the claim's approver detail: whoever may decide it, and whoever
// did decide it, who keeps seeing it after losing the right to decide (the group changed, the lead moved).
func MayView(v Viewer, r Route) bool {
	return !IsOwn(v, r) && (MayDecide(v, r) || sameEmail(v.Email, r.DecidedByEmail))
}

// EvidenceWindow is how long after its decision an approved or rejected claim's files can still be opened on the
// approver routes (security review TM-20): long enough to answer a question about a decision, and no longer. The
// claimant's own routes are not limited by it.
const EvidenceWindow = 30 * 24 * time.Hour

// MayOpenEvidence reports whether the viewer is given read URLs for the claim's files on the approver routes, at
// now: only someone who may decide the claim (it is routed to them, or they are People Operations), so a decider
// who has since lost the right to decide it still sees the claim, but not its files; only while it waits, or for
// less than EvidenceWindow after its decision; and never for a withdrawn claim. When it is false the claim is
// answered as usual, its files listed by name with a null URL.
func MayOpenEvidence(v Viewer, c *repository.Claim, now time.Time) bool {
	if !MayDecide(v, RouteOf(c)) {
		return false
	}
	switch c.Status {
	case claims.StatusWaiting:
		return true
	case claims.StatusApproved, claims.StatusRejected:
		return c.DecidedAt != nil && now.Sub(*c.DecidedAt) < EvidenceWindow
	}
	return false
}

// sameEmail is an exact match of two non-empty addresses.
func sameEmail(a, b string) bool { return a != "" && a == b }

// CheckReason trims a rejection reason and checks it is 1 to 500 characters (M9). It counts characters
// (runes), not bytes: 500 Sinhala letters fit.
func CheckReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" {
		return "", &Error{Code: CodeReasonRequired, Message: "Add a reason for rejecting this claim."}
	}
	if utf8.RuneCountInString(reason) > MaxReasonLength {
		return "", &Error{Code: CodeReasonTooLong, Message: fmt.Sprintf("Keep the reason to %d characters or fewer.", MaxReasonLength)}
	}
	return reason, nil
}
