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

// Package submit sends a claim (backend-spec §8.1): it checks the request against the claim rules, asks HR and
// transaction-service what it needs, resolves the approver and hands the repository one claim to store in one
// transaction. Cheap checks run first, upstream calls next, the transaction last, so a refused date never
// reaches HR. It depends on small interfaces, never on the concrete clients.
package submit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

// The errorCode values of backend-spec §6.1 this package adds to those of the claims package. All are
// *claims.Error refusals (400).
const (
	CodeActivityNotClaimable  = "activity_not_claimable"
	CodeOrganizerNotFound     = "organizer_not_found"
	CodeOrganizerReportsToYou = "organizer_reports_to_you"
)

// The refusals that are not a rule of the claim itself. Upstream failures wrap their cause, which is logged
// through apierror.LogSafe and never returned.
var (
	// ErrUnknownActivity: no activity has this id (400, no errorCode).
	ErrUnknownActivity = errors.New("submit: unknown activity")
	// ErrNotActive: HR has no record of the caller or a status that does not allow claiming (403
	// not_active_employee).
	ErrNotActive = errors.New("submit: the HR status does not allow claiming")
	// ErrNoWallet: the caller has no wallet (409 no_wallet).
	ErrNoWallet = errors.New("submit: the caller has no wallet")
	// ErrNoLead: the activity is approved by the employee's lead and HR has none who can approve it: no
	// managerEmail, the claimant's own email, a managerEmail HR has no record of, or a lead whose status does
	// not allow claiming, such as one who has left (409 no_lead).
	ErrNoLead = errors.New("submit: HR has no lead for the caller")
	// ErrWalletNotOwned: walletAddress is not one of the caller's own wallets (403 wallet_not_owned).
	ErrWalletNotOwned = errors.New("submit: the wallet is not the caller's")
	// ErrHRUnavailable: HR or its directory failed, so the claim is not sent (503 hr_unavailable; fails closed).
	ErrHRUnavailable = errors.New("submit: HR unavailable")
	// ErrCoinsUnavailable: transaction-service failed (503 coins_unavailable).
	ErrCoinsUnavailable = errors.New("submit: transaction-service unavailable")
)

// InvalidError is a missing or malformed field: 400 with no errorCode. Message names the field and is shown to
// the caller.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

// Request is the body of POST /claims (backend-spec §6.3), as decoded. Nil and blank OrganizerEmail and
// EventName both mean none.
type Request struct {
	ClientRequestID string
	ActivityID      string
	DateCompleted   string // YYYY-MM-DD
	Note            string
	WalletAddress   string
	EvidenceIDs     []string
	Links           []string
	OrganizerEmail  *string
	EventName       *string
}

// Activities reads one activity, retired ones too (repository.Store).
type Activities interface {
	Activity(ctx context.Context, id string) (*repository.Activity, error)
}

// Employees reads an HR record (hr.Cache); (nil, nil) when HR has none.
type Employees interface {
	Lookup(ctx context.Context, email string) (*hr.Employee, error)
}

// Directory finds an active employee by email (hr.Directory); (nil, nil) when there is none, hr.ErrUnavailable
// when HR is down and no copy is loaded.
type Directory interface {
	Find(ctx context.Context, email string) (*hr.Person, error)
}

// Wallets lists the caller's own wallets (coins.Client).
type Wallets interface {
	Wallets(ctx context.Context) ([]coins.Wallet, error)
}

// Claims reads a claim by its request id and stores a new one (repository.Store).
type Claims interface {
	ClaimByRequest(ctx context.Context, email, requestID string) (*repository.Claim, error)
	InsertClaim(ctx context.Context, c repository.NewClaim, evidenceIDs, links []string, orphanTTL time.Duration) (*repository.Claim, error)
}

// Recipients says which address the email about a new claim goes to, from the approver the claim recorded
// ("" for none). approvals.Recipients is the real one.
type Recipients interface {
	For(catalog.Resolved) string
}

// Deps is what the service reads and writes through. OrphanTTL is EVIDENCE_ORPHAN_TTL: an upload older than this
// can no longer be sent. MaxWaiting is REWARDS_MAX_WAITING_CLAIMS, how many claims one person may have WAITING: it goes
// on every claim (repository.NewClaim.MaxWaiting), and the send transaction refuses a claimant who already has that
// many (repository.ErrWaitingLimitReached). It has no "off" value: a Deps that leaves it at 0 has every claim refused
// by the repository. A nil Recipients means nobody is notified: the claim carries no NotifyTo and is sent as usual,
// which keeps every Deps that leaves it out working.
type Deps struct {
	Activities Activities
	Employees  Employees
	Directory  Directory
	Wallets    Wallets
	Claims     Claims
	Recipients Recipients
	OrphanTTL  time.Duration
	MaxWaiting int
}

// Service sends claims.
type Service struct {
	deps       Deps
	launch     time.Time
	windowDays int
	now        func() time.Time
}

// New builds the service. launch is REWARDS_LAUNCH_DATE (UTC midnight), windowDays REWARDS_CLAIM_WINDOW_DAYS
// (0 = no window), now the clock the date rules use.
func New(deps Deps, launch time.Time, windowDays int, now func() time.Time) *Service {
	return &Service{deps: deps, launch: launch, windowDays: windowDays, now: now}
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// checked is a request that passed the checks that need no upstream call.
type checked struct {
	requestID      string
	date           time.Time
	note           string
	evidenceIDs    []string
	wallet         string
	organizerEmail *string
	eventName      string
	eventKey       string
}

// Submit sends user's claim and returns it. replayed is true when a claim with this clientRequestId already
// existed, or a parallel send of the same request stored it first: that claim is returned and nothing else is
// done. Refusals are *claims.Error, *InvalidError, the errors of this package and the repository's
// ErrActivityInactive, ErrEvidenceNotUsable, ErrLimitReached, ErrWaitingLimitReached and ErrEventClaimed, and the
// *claims.Error of an event-name rule that the activity, changed since it was read, makes apply.
func (s *Service) Submit(ctx context.Context, user *reqctx.User, req Request) (claim *repository.Claim, replayed bool, err error) {
	email := normEmail(user.Email)
	requestID := strings.ToLower(strings.TrimSpace(req.ClientRequestID))
	if !uuidPattern.MatchString(requestID) {
		return nil, false, &InvalidError{Message: "clientRequestId must be a UUID."}
	}
	// 2. A repeated request returns the first claim; nothing else runs.
	if prev, err := s.byRequest(ctx, email, requestID); err != nil || prev != nil {
		return s.replay(ctx, prev, err)
	}
	// 3. The activity.
	a, err := s.deps.Activities.Activity(ctx, strings.TrimSpace(req.ActivityID))
	if errors.Is(err, repository.ErrNotFound) {
		return nil, false, ErrUnknownActivity
	}
	if err != nil {
		return nil, false, err
	}
	if a.Automatic || a.Approver == catalog.ApproverAutomatic {
		return nil, false, &claims.Error{Code: CodeActivityNotClaimable,
			Message: "This activity is added automatically and can't be claimed."}
	}
	if !a.Active {
		return nil, false, repository.ErrActivityInactive
	}
	// 4. The rules that need no upstream call.
	c, err := s.check(a, email, req)
	if err != nil {
		return nil, false, err
	}
	c.requestID = requestID
	// 5–7. HR, the directory, the wallets, then the approver.
	approver, err := s.approver(ctx, a, email, c.organizerEmail)
	if err != nil {
		return nil, false, err
	}
	if err := s.checkWallet(ctx, c.wallet); err != nil {
		return nil, false, err
	}
	// 8. One transaction.
	n := repository.NewClaim{
		UserEmail: email, UserID: user.UserID, UserName: fullName(user.FirstName, user.LastName), ClientRequestID: requestID,
		ActivityID: a.ID, ActivityName: a.Name, CategoryName: a.CategoryName, SubcategoryName: a.SubcategoryName,
		Coins: a.Coins, MaxPerYear: a.MaxPerYear, Approver: approver,
		EventGroup: a.EventGroup, EventName: c.eventName, EventKey: c.eventKey, EventNameAsSent: req.EventName,
		DateCompleted: c.date, Note: c.note, WalletAddress: c.wallet, MaxWaiting: s.deps.MaxWaiting,
	}
	if c.organizerEmail != nil {
		n.OrganizerEmail = *c.organizerEmail
	}
	if s.deps.Recipients != nil {
		n.NotifyTo = s.deps.Recipients.For(approver)
	}
	stored, err := s.deps.Claims.InsertClaim(ctx, n, c.evidenceIDs, req.Links, s.deps.OrphanTTL)
	if err != nil {
		return s.afterRefusal(ctx, n, err)
	}
	slog.InfoContext(ctx, "claim_submitted", "claimNo", stored.ClaimNo, "activityId", stored.ActivityID, "coins", stored.Coins)
	return stored, false, nil
}

// check applies the rules of the claims package, in the order of backend-spec §8.1 step 4, and returns the
// cleaned values.
func (s *Service) check(a *repository.Activity, email string, req Request) (*checked, error) {
	date, err := time.Parse(time.DateOnly, strings.TrimSpace(req.DateCompleted))
	if err != nil {
		return nil, &InvalidError{Message: "dateCompleted must be a date, YYYY-MM-DD."}
	}
	wallet := strings.TrimSpace(req.WalletAddress)
	if wallet == "" {
		return nil, &InvalidError{Message: "walletAddress is required."}
	}
	ids, err := uploadIDs(req.EvidenceIDs)
	if err != nil {
		return nil, err
	}
	if err := claims.CheckDate(date, s.launch, s.windowDays, s.now()); err != nil {
		return nil, err
	}
	note, err := claims.CheckNote(req.Note)
	if err != nil {
		return nil, err
	}
	if err := claims.CheckEvidence(len(ids), len(req.Links)); err != nil {
		return nil, err
	}
	if err := claims.CheckLinks(req.Links); err != nil {
		return nil, err
	}
	organizer := optionalEmail(req.OrganizerEmail)
	if err := claims.CheckOrganizer(a.Approver, organizer, email); err != nil {
		return nil, err
	}
	eventName, eventKey, err := claims.CheckEventName(a.EventGroup, req.EventName)
	if err != nil {
		return nil, err
	}
	return &checked{date: date, note: note, evidenceIDs: ids, wallet: wallet, organizerEmail: organizer,
		eventName: eventName, eventKey: eventKey}, nil
}

// uploadIDs lower-cases the upload ids and refuses one that is not a UUID or is named twice.
func uploadIDs(raw []string) ([]string, error) {
	ids := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, r := range raw {
		id := strings.ToLower(strings.TrimSpace(r))
		if !uuidPattern.MatchString(id) {
			return nil, &InvalidError{Message: "evidenceIds must hold upload ids."}
		}
		if seen[id] {
			return nil, &InvalidError{Message: "evidenceIds names the same upload twice."}
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// approver reads HR (status, lead, House) and the directory (organizer, then HR to confirm them) and resolves
// who reviews the claim (backend-spec §8.1 steps 5 and 7). HR is asked only for what the activity's approver
// kind needs. A Lead activity for an employee with no lead is refused (ErrNoLead) after the status check; a
// named organizer who is not a current employee is refused (organizer_not_found), and so is one HR lists as
// reporting to the claimant (organizer_reports_to_you: their managerEmail is the claimant's, so a lead cannot have
// their own report approve their claim; risk RW-R8); a House or organizer that is missing still goes to People
// Operations.
func (s *Service) approver(ctx context.Context, a *repository.Activity, email string, organizerEmail *string) (catalog.Resolved, error) {
	emp, err := s.deps.Employees.Lookup(ctx, email)
	if err != nil {
		return catalog.Resolved{}, fmt.Errorf("%w: employee: %w", ErrHRUnavailable, err)
	}
	if !hr.CanClaim(emp) {
		return catalog.Resolved{}, ErrNotActive
	}
	var lead *catalog.Person
	if a.Approver == catalog.ApproverLead {
		if lead, err = s.lead(ctx, email, emp.ManagerEmail); err != nil {
			return catalog.Resolved{}, err
		}
	}
	var house *catalog.House
	if a.Approver == catalog.ApproverHouseOrPeopleOps && emp.HouseID != nil {
		// The name is display-only: an id without a name is still the employee's House.
		house = &catalog.House{ID: *emp.HouseID, Name: strings.TrimSpace(emp.House)}
	}
	var organizer *catalog.Person
	if organizerEmail != nil {
		p, err := s.deps.Directory.Find(ctx, *organizerEmail)
		if errors.Is(err, hr.ErrUnavailable) {
			return catalog.Resolved{}, fmt.Errorf("%w: directory: %w", ErrHRUnavailable, err)
		}
		if err != nil {
			return catalog.Resolved{}, err
		}
		if p == nil {
			return catalog.Resolved{}, organizerNotFound()
		}
		// The directory is a copy up to HR_DIRECTORY_TTL old: HR confirms that the organizer is still employed.
		rec, err := s.deps.Employees.Lookup(ctx, normEmail(p.Email))
		if err != nil {
			return catalog.Resolved{}, fmt.Errorf("%w: organizer: %w", ErrHRUnavailable, err)
		}
		if !hr.CanClaim(rec) { // left since the directory was loaded
			return catalog.Resolved{}, organizerNotFound()
		}
		if normEmail(rec.ManagerEmail) == normEmail(email) {
			return catalog.Resolved{}, organizerReportsToYou()
		}
		organizer = &catalog.Person{Email: normEmail(p.Email), Name: fullName(p.FirstName, p.LastName)}
	}
	return catalog.ResolveApprover(a.Approver, lead, house, organizer), nil
}

// organizerNotFound refuses an organizer who is not, or no longer, a current employee (400 organizer_not_found).
func organizerNotFound() *claims.Error {
	return &claims.Error{Code: CodeOrganizerNotFound,
		Message: "We couldn't find that person among current employees. Leave it blank and People Operations will review it."}
}

// organizerReportsToYou refuses an organizer whom HR lists as reporting to the claimant (400
// organizer_reports_to_you): a direct report deciding their lead's claim is the collusion RW-R8 names. Only the
// direct line is checked, as HR gives each person one managerEmail; blank leaves the claim to People Operations.
// The emails are compared as text, as the lead checks compare them: someone known by two addresses (a wso2.com
// and a choreolabs.com one) is two people to this check, so an HR managerEmail on one domain does not match a
// caller signed in on the other.
func organizerReportsToYou() *claims.Error {
	return &claims.Error{Code: CodeOrganizerReportsToYou,
		Message: "Someone who reports to you can't approve your claim. Pick another organizer, or leave it blank and People Operations will review it."}
}

// lead is the employee's lead from HR: the managerEmail, named from the lead's own record. Every employee has
// a lead, so no managerEmail, the claimant's own email, a lead HR has no record of, or a lead whose status does
// not allow claiming (they have left) refuses the claim (ErrNoLead). A lead who is a marked leaver still
// approves. A failed lookup is ErrHRUnavailable, never "no lead": an error is not an answer.
func (s *Service) lead(ctx context.Context, claimant, managerEmail string) (*catalog.Person, error) {
	m := normEmail(managerEmail)
	if m == "" || m == claimant {
		return nil, ErrNoLead
	}
	rec, err := s.deps.Employees.Lookup(ctx, m)
	if err != nil {
		return nil, fmt.Errorf("%w: lead: %w", ErrHRUnavailable, err)
	}
	if !hr.CanClaim(rec) { // no record, or a status other than Active or Marked leaver
		return nil, ErrNoLead
	}
	return &catalog.Person{Email: m, Name: fullName(rec.FirstName, rec.LastName)}, nil
}

// checkWallet requires wallet to be one of the caller's own wallets, compared exactly (backend-spec §8.1 step 6).
func (s *Service) checkWallet(ctx context.Context, wallet string) error {
	ws, err := s.deps.Wallets.Wallets(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCoinsUnavailable, err)
	}
	if len(ws) == 0 {
		return ErrNoWallet
	}
	for _, w := range ws {
		if w.Address == wallet {
			return nil
		}
	}
	return ErrWalletNotOwned
}

// afterRefusal handles a send the transaction refused. A clash on the request key means a parallel send of the
// same request won; so may a refusal over a slot, the waiting cap, a hackathon name or an upload that send took first.
// Either way the winner's claim exists now and is replayed. Otherwise the refusal stands.
func (s *Service) afterRefusal(ctx context.Context, n repository.NewClaim, err error) (*repository.Claim, bool, error) {
	var (
		held    repository.ErrEventClaimed
		waiting repository.ErrWaitingLimitReached
	)
	dupRequest := errors.Is(err, repository.ErrDuplicateRequest)
	// A refusal that a parallel send of the same request could have caused (it took the slot, the last place under the
	// waiting cap, the hackathon name or the uploads, or its claim was stored before the activity was retired or changed,
	// which makes the event-name rule of the activity as it is now refuse the repeat) is first checked against the claim
	// that request may have stored.
	var rule *claims.Error
	if dupRequest || errors.Is(err, repository.ErrLimitReached) || errors.As(err, &waiting) || errors.Is(err, repository.ErrEvidenceNotUsable) ||
		errors.As(err, &held) || errors.Is(err, repository.ErrActivityInactive) || errors.As(err, &rule) {
		prev, lookupErr := s.byRequest(ctx, n.UserEmail, n.ClientRequestID)
		if lookupErr != nil || prev != nil {
			return s.replay(ctx, prev, lookupErr)
		}
		if dupRequest {
			return nil, false, fmt.Errorf("submit: the claim that holds this request id cannot be read: %w", err)
		}
	}
	if errors.Is(err, repository.ErrLimitReached) {
		slog.InfoContext(ctx, "limit_reached", "activityId", n.ActivityID)
	}
	if errors.As(err, &waiting) {
		slog.InfoContext(ctx, "waiting_limit_reached", "activityId", n.ActivityID)
	}
	return nil, false, err
}

// byRequest is the caller's claim for this request id, or nil when there is none.
func (s *Service) byRequest(ctx context.Context, email, requestID string) (*repository.Claim, error) {
	c, err := s.deps.Claims.ClaimByRequest(ctx, email, requestID)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, nil
	}
	return c, err
}

func (s *Service) replay(ctx context.Context, c *repository.Claim, err error) (*repository.Claim, bool, error) {
	if err != nil {
		return nil, false, err
	}
	slog.InfoContext(ctx, "claim_replayed", "claimNo", c.ClaimNo, "activityId", c.ActivityID, "coins", c.Coins)
	return c, true, nil
}

// optionalEmail trims and lower-cases an optional email; nil and blank are none.
func optionalEmail(p *string) *string {
	if p == nil {
		return nil
	}
	e := normEmail(*p)
	if e == "" {
		return nil
	}
	return &e
}

func normEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// fullName is "first last", trimmed; "" when HR has neither.
func fullName(first, last string) string {
	return strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
}
