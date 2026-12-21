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

package repository_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/claims"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
)

// The emails of a new claim and of a rejection are queued in the transaction of the change itself, so each
// exists exactly when its change was committed; none is queued while email is off, and a missing or unusable
// address skips the email and never fails the change.

// outboxRow is a row of rw_email_outbox as the tests read it.
type outboxRow struct {
	Template, To, Dedupe, Status, Payload string
}

func outboxRows(t *testing.T, db *sql.DB, where string) []outboxRow {
	t.Helper()
	rows, err := db.Query(`SELECT template, to_email, dedupe_key, status, CAST(payload_json AS CHAR) FROM rw_email_outbox ` + where + ` ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.Template, &r.To, &r.Dedupe, &r.Status, &r.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func outboxCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	return scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox`)
}

// emailLogs captures the log for the test and returns what was written.
func emailLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// openEmailClaims is the claims fixture with email on.
func openEmailClaims(t *testing.T) (*sql.DB, *repository.Store) {
	t.Helper()
	db, s := openClaims(t)
	s.EnableEmail()
	return db, s
}

// notified is newClaim with the address its approver is emailed at.
func notified(t *testing.T, s *repository.Store, email, activityID, date, notifyTo string) repository.NewClaim {
	t.Helper()
	n := newClaim(t, s, email, activityID, date)
	n.NotifyTo = notifyTo
	return n
}

// employeesUnderNimal answers every email as an active employee of House 3 (Phoenix) whose lead is lead@example.com.
type employeesUnderNimal struct{}

func (employeesUnderNimal) Lookup(_ context.Context, email string) (*hr.Employee, error) {
	house := 3
	return &hr.Employee{WorkEmail: email, EmployeeStatus: "Active", ManagerEmail: "lead@example.com", HouseID: &house, House: "Phoenix"}, nil
}

// emailService is the send-claim service over the real store, with the mailboxes of the tests.
func emailService(s *repository.Store, recipients submit.Recipients) *submit.Service {
	return submit.New(submit.Deps{
		Activities: s, Employees: employeesUnderNimal{}, Directory: noDirectory{}, Claims: s, OrphanTTL: orphanTTL,
		Wallets: ownWallets{{Address: "0xAbC1", Default: true}}, Recipients: recipients, MaxWaiting: testMaxWaiting,
	}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 0, func() time.Time { return time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC) })
}

var testMailboxes = approvals.Recipients{
	PeopleOps:     "people-ops@example.com",
	HouseEmails:   map[int]string{3: "house-3@example.com"},
	GroupedHouses: map[int]bool{3: true},
}

// Sending a claim queues one claim_waiting email to its approver, in the same transaction: it carries the new
// number and what the approver needs, never the note, a link or the wallet. A refused send, a hackathon name
// taken (refused after the claim was inserted and its email queued), a replayed request and a parallel copy
// queue nothing more.
func TestSendQueuesApproverEmail(t *testing.T) {
	db, s := openEmailClaims(t)
	logs := emailLogs(t) // the service logs each send
	ctx := context.Background()
	svc := emailService(s, testMailboxes)
	sam := &reqctx.User{Email: "sam@example.com", UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
	req := submit.Request{
		ClientRequestID: uuid.NewString(), ActivityID: "external-certification", DateCompleted: "2027-03-02",
		Note: "Passed the exam, private-note-text.", WalletAddress: "0xAbC1", Links: links,
	}

	claim, replayed, err := svc.Submit(ctx, sam, req)
	if err != nil || replayed {
		t.Fatalf("Submit = %v, %v", replayed, err)
	}
	rows := outboxRows(t, db, "")
	if len(rows) != 1 {
		t.Fatalf("%d rows after a send, want 1: %+v", len(rows), rows)
	}
	got := rows[0]
	if got.Template != "claim_waiting" || got.To != "lead@example.com" || got.Status != "PENDING" || got.Dedupe != "claim_waiting:"+claim.ID {
		t.Fatalf("row = %+v, want claim_waiting to lead@example.com, PENDING, dedupe claim_waiting:%s", got, claim.ID)
	}
	var payload notifications.ClaimWaitingEmail
	if err := json.Unmarshal([]byte(got.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	want := notifications.ClaimWaitingEmail{
		ClaimNo: claim.ClaimNo, EmployeeName: "Sam Fernando", ActivityName: claim.ActivityName, Coins: 10,
		DateCompleted: "2 Mar 2027", ApproverKind: string(catalog.ApproverLead),
	}
	if claim.ClaimNo == "" || payload != want {
		t.Fatalf("payload = %+v, want %+v", payload, want)
	}
	for _, private := range []string{"private-note-text", "credly", "0xAbC1"} {
		if strings.Contains(got.Payload, private) {
			t.Errorf("the payload carries %q: %s", private, got.Payload)
		}
	}

	// A replayed request is answered with the first claim and queues nothing more; the store refuses a second
	// insert of it outright.
	if c, replayed, err := svc.Submit(ctx, sam, req); err != nil || !replayed || c.ID != claim.ID {
		t.Fatalf("replay = %+v, %v, %v", c, replayed, err)
	}
	dup := notified(t, s, "dup@example.com", "external-certification", "2027-03-02", "lead@example.com")
	if _, err := send(s, dup); err != nil {
		t.Fatal(err)
	}
	if _, err := send(s, dup); !errors.Is(err, repository.ErrDuplicateRequest) {
		t.Fatalf("second insert: %v, want ErrDuplicateRequest", err)
	}
	if n := outboxCount(t, db); n != 2 {
		t.Fatalf("%d rows after a replay and a duplicate, want 2 (Sam's claim and dup's)", n)
	}
	_, errs := parallel(8, func(int) (*repository.Claim, error) {
		return send(s, notified(t, s, "race@example.com", "external-certification", "2027-03-02", "lead@example.com"))
	})
	if ok := countErrs(errs, nil); ok != 8 {
		t.Fatalf("%d of 8 sends of distinct requests stored: %v", ok, errs)
	}
	if n := outboxCount(t, db); n != 10 {
		t.Fatalf("%d rows after eight more claims, want 10: one each", n)
	}

	// A send the yearly limit refuses queues nothing, and neither does one refused after its claim row went in
	// (the hackathon name, the last step of the transaction): its email is rolled back with it.
	limited := func() submit.Request {
		return submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal", DateCompleted: "2027-03-02",
			Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
	}
	if _, _, err := svc.Submit(ctx, sam, limited()); err != nil {
		t.Fatal(err)
	}
	before := outboxCount(t, db)
	if _, _, err := svc.Submit(ctx, sam, limited()); !errors.Is(err, repository.ErrLimitReached) {
		t.Fatalf("second fire marshal claim: %v, want ErrLimitReached", err)
	}
	if n := outboxCount(t, db); n != before {
		t.Fatalf("a refused send queued %d emails", n-before)
	}
	hackathon := func() submit.Request {
		name := "WSO2 Hackathon, 2027"
		return submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "hackathon-take-part", DateCompleted: "2027-03-02",
			Note: "Did it.", WalletAddress: "0xAbC1", Links: links, EventName: &name}
	}
	if _, _, err := svc.Submit(ctx, sam, hackathon()); err != nil {
		t.Fatal(err)
	}
	before = outboxCount(t, db)
	var held repository.ErrEventClaimed
	if _, _, err := svc.Submit(ctx, sam, hackathon()); !errors.As(err, &held) {
		t.Fatalf("second claim of the same hackathon: %v, want ErrEventClaimed", err)
	}
	if n := outboxCount(t, db); n != before {
		t.Fatalf("a send refused after its claim was inserted left %d emails", n-before)
	}
	if n := scalar[int](t, db, `SELECT COUNT(*) FROM rw_email_outbox WHERE dedupe_key = ?`, "claim_waiting:"+claim.ID); n != 1 {
		t.Fatalf("%d rows for Sam's first claim, want 1", n)
	}
	// Every address was usable, so nothing was skipped, and the log never carries one.
	if strings.Contains(logs.String(), "email_skipped") || strings.Contains(logs.String(), "@") || strings.Contains(logs.String(), "example.com") {
		t.Errorf("log = %s", logs.String())
	}
}

// Each approver kind a claim can record goes to the mailbox the Recipients rules give it, with the kind written
// from the catalog's own constant (the templates' why-you-got-this lines are tested against the same constants,
// TestRenderClaimWaitingSaysWhyForEveryRecordedKind) and the House's name for a House claim.
func TestSendQueuesEmailForEveryApproverKind(t *testing.T) {
	db, s := openEmailClaims(t)
	phoenix := &catalog.House{ID: 3, Name: "Phoenix"}
	for _, tc := range []struct {
		name     string
		activity string
		approver catalog.Resolved
		to       string
		house    string
	}{
		{"lead", "external-certification", catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@example.com", Name: "Nimal Perera"}, "lead@example.com", ""},
		{"organizer", "onboarding-buddy", catalog.Resolved{Kind: catalog.ApproverOrganizer, Email: "org@example.com", Name: "Org Anizer"}, "org@example.com", ""},
		{"House with a group", "house-role", catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: phoenix}, "house-3@example.com", "Phoenix"},
		{"House with no group", "house-role", catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: &catalog.House{ID: 9, Name: "Griffin"}}, "people-ops@example.com", "Griffin"},
		{"people ops", "fire-marshal", catalog.Resolved{Kind: catalog.ApproverPeopleOps}, "people-ops@example.com", ""},
	} {
		n := newClaim(t, s, "kind-"+strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")+"@example.com", tc.activity, "2027-03-02")
		n.Approver = tc.approver
		if tc.approver.Kind == catalog.ApproverOrganizer {
			n.OrganizerEmail = tc.approver.Email // ck_claims_organizer_named
		}
		n.NotifyTo = testMailboxes.For(tc.approver)
		c, err := send(s, n)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		rows := outboxRows(t, db, "WHERE dedupe_key = 'claim_waiting:"+c.ID+"'")
		if len(rows) != 1 || rows[0].To != tc.to {
			t.Errorf("%s: rows %+v, want one to %s", tc.name, rows, tc.to)
			continue
		}
		var payload notifications.ClaimWaitingEmail
		if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ApproverKind != string(tc.approver.Kind) || payload.HouseName != tc.house {
			t.Errorf("%s: payload kind %q house %q, want %q and %q", tc.name, payload.ApproverKind, payload.HouseName, tc.approver.Kind, tc.house)
		}
	}
}

// A rejection queues one claim_rejected email to the claimant, in the rejection's transaction: the reason and
// the decider, the claimant's first name, no wallet or evidence. A refused rejection and every losing parallel
// copy queue nothing.
func TestRejectQueuesEmployeeEmail(t *testing.T) {
	db, s := openEmailClaims(t)
	first, err := send(s, notified(t, s, claimant, "external-certification", "2027-03-02", "lead@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	rejectedRows := func() []outboxRow { return outboxRows(t, db, "WHERE template = 'claim_rejected'") }

	// Refusals first: nothing is queued for a stale version, nor for an unknown claim.
	if _, err := s.RejectClaim(context.Background(), first.ID, first.Version+1, nimal, rejectReason); !errors.Is(err, repository.ErrStateConflict) {
		t.Fatalf("stale reject: %v", err)
	}
	if _, err := s.RejectClaim(context.Background(), "0192f3c4-0000-7000-8000-00000000dead", 1, nimal, rejectReason); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("unknown reject: %v", err)
	}
	if rows := rejectedRows(); len(rows) != 0 {
		t.Fatalf("a refused rejection queued %+v", rows)
	}

	if _, err := reject(s, first, nimal); err != nil {
		t.Fatal(err)
	}
	rows := rejectedRows()
	if len(rows) != 1 {
		t.Fatalf("%d claim_rejected rows, want 1: %+v", len(rows), rows)
	}
	got := rows[0]
	if got.To != claimant || got.Status != "PENDING" || got.Dedupe != "claim_rejected:"+first.ID {
		t.Fatalf("row = %+v, want to %s, PENDING, dedupe claim_rejected:%s", got, claimant, first.ID)
	}
	var payload notifications.ClaimDecisionEmail
	if err := json.Unmarshal([]byte(got.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	want := notifications.ClaimDecisionEmail{
		ClaimNo: first.ClaimNo, FirstName: "Sam", ActivityName: first.ActivityName, Coins: first.Coins,
		Reason: rejectReason, DeciderName: "Nimal Perera",
	}
	if payload != want {
		t.Fatalf("payload = %+v, want %+v", payload, want)
	}
	for _, private := range []string{"Did it", "credly", "0xAbC1"} {
		if strings.Contains(got.Payload, private) {
			t.Errorf("the payload carries %q: %s", private, got.Payload)
		}
	}
	// The email is rejected-once: a second rejection of the same claim is refused and queues nothing.
	if _, err := reject(s, first, kamal); err == nil {
		t.Fatal("a second rejection was accepted")
	}
	if n := len(rejectedRows()); n != 1 {
		t.Fatalf("%d claim_rejected rows after a second rejection, want 1", n)
	}

	// Eight parallel rejections of one claim: one wins, so one email.
	second, err := send(s, notified(t, s, claimant, "fire-marshal", "2027-03-02", "people-ops@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	deciders := []repository.Decider{nimal, kamal}
	_, errs := parallel(8, func(i int) (*repository.Claim, error) { return reject(s, second, deciders[i%2]) })
	if ok := countErrs(errs, nil); ok != 1 {
		t.Fatalf("%d parallel rejections succeeded, want 1: %v", ok, errs)
	}
	if n := len(outboxRows(t, db, "WHERE dedupe_key = 'claim_rejected:"+second.ID+"'")); n != 1 {
		t.Fatalf("%d claim_rejected rows for the claim after 8 parallel rejections, want 1", n)
	}
}

// The email greets the claimant by the first word of the name the SUBMITTED event holds, and by nothing when
// there is none.
func TestRejectEmailFirstName(t *testing.T) {
	db, s := openEmailClaims(t)
	for i, tc := range []struct{ name, want string }{
		{"Sam Fernando", "Sam"}, {"Madonna", "Madonna"}, {"  Ann   Marie Silva ", "Ann"}, {"", ""},
	} {
		n := notified(t, s, fmt.Sprintf("first%d@example.com", i), "external-certification", "2027-03-02", "lead@example.com")
		n.UserName = tc.name
		c, err := send(s, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reject(s, c, nimal); err != nil {
			t.Fatal(err)
		}
		rows := outboxRows(t, db, "WHERE dedupe_key = 'claim_rejected:"+c.ID+"'")
		var payload notifications.ClaimDecisionEmail
		if len(rows) != 1 || json.Unmarshal([]byte(rows[0].Payload), &payload) != nil || payload.FirstName != tc.want {
			t.Errorf("name %q: rows %+v, want one with firstName %q", tc.name, rows, tc.want)
		}
	}
}

// A claim with no usable address for its approver, or a claimant with none for the rejection, still goes through:
// the claim is stored, the rejection is made, no email is queued, and the log says so without the address, a name
// or a reason. A missing address is "", a blank, or one the outbox cannot hold or the mail service cannot send to.
func TestNoMailingListNoEmail(t *testing.T) {
	long := strings.Repeat("a", 64) + "@" + strings.Repeat("b", 252) + ".co" // 64 + 1 + 255 = 320, the width of the column
	tooLong := long + "m"                                                    // 321
	bad := []struct{ name, addr string }{
		{"empty", ""},
		{"blank", "   "},
		{"no @", "nobody"},
		{"nothing before @", "@example.com"},
		{"nothing after @", "lead@"},
		{"two @", "a@b@example.com"},
		{"a list", "lead@example.com,po@example.com"},
		{"a space", "le ad@example.com"},
		{"angle brackets", "<lead@example.com>"},
		{"a display name", `"Nimal" <lead@example.com>`},
		{"non-ASCII", "léad@example.com"},
		{"a control char", "lead\x00@example.com"},
		{"too long", tooLong},
	}
	for _, tc := range bad {
		t.Run("send, "+tc.name, func(t *testing.T) {
			db, s := openEmailClaims(t)
			logs := emailLogs(t)
			c, err := send(s, notified(t, s, claimant, "external-certification", "2027-03-02", tc.addr))
			if err != nil || c.Status != claims.StatusWaiting {
				t.Fatalf("send = %+v, %v; want the claim stored", c, err)
			}
			if n := outboxCount(t, db); n != 0 {
				t.Fatalf("%d emails queued for %q", n, tc.name)
			}
			assertSkipLog(t, logs.String(), "claim_waiting", tc.addr)
		})
	}

	t.Run("a long address that fits is queued", func(t *testing.T) {
		db, s := openEmailClaims(t)
		logs := emailLogs(t)
		if _, err := send(s, notified(t, s, claimant, "external-certification", "2027-03-02", long)); err != nil {
			t.Fatal(err)
		}
		if rows := outboxRows(t, db, ""); len(rows) != 1 || rows[0].To != long {
			t.Fatalf("rows = %d, want the one to the long address", len(rows))
		}
		if strings.Contains(logs.String(), "email_skipped") {
			t.Errorf("a usable address was skipped: %s", logs.String())
		}
	})

	t.Run("send through the service with no Recipients", func(t *testing.T) {
		db, s := openEmailClaims(t)
		logs := emailLogs(t)
		svc := emailService(s, nil)
		req := submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "external-certification", DateCompleted: "2027-03-02",
			Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
		sam := &reqctx.User{Email: "sam@example.com", UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
		if c, replayed, err := svc.Submit(context.Background(), sam, req); err != nil || replayed || c.Status != claims.StatusWaiting {
			t.Fatalf("Submit = %+v, %v, %v", c, replayed, err)
		}
		if n := outboxCount(t, db); n != 0 {
			t.Fatalf("%d emails queued with no Recipients", n)
		}
		assertSkipLog(t, logs.String(), "claim_waiting", "lead@example.com")
	})

	t.Run("a People Operations claim with no People Operations address", func(t *testing.T) {
		db, s := openEmailClaims(t)
		logs := emailLogs(t)
		svc := emailService(s, approvals.Recipients{}) // no address for anyone but the lead and the organizer
		req := submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "fire-marshal", DateCompleted: "2027-03-02",
			Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
		sam := &reqctx.User{Email: "sam@example.com", UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
		if c, _, err := svc.Submit(context.Background(), sam, req); err != nil || c.Status != claims.StatusWaiting {
			t.Fatalf("Submit = %+v, %v", c, err)
		}
		if n := outboxCount(t, db); n != 0 {
			t.Fatalf("%d emails queued with no People Operations address", n)
		}
		assertSkipLog(t, logs.String(), "claim_waiting", "example.com")
	})

	t.Run("reject, a claimant with no usable address", func(t *testing.T) {
		db, s := openEmailClaims(t)
		logs := emailLogs(t)
		// The claim was sent for a user whose address is not one (nobody has one today; the store must not care).
		c, err := send(s, newClaim(t, s, "nobody", "external-certification", "2027-03-02"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := reject(s, c, nimal)
		if err != nil || got.Status != claims.StatusRejected || got.DecisionReason != rejectReason {
			t.Fatalf("reject = %+v, %v; want the claim rejected", got, err)
		}
		if n := outboxCount(t, db); n != 0 {
			t.Fatalf("%d emails queued for a claimant with no address", n)
		}
		assertSkipLog(t, logs.String(), "claim_rejected", "nobody")
		for _, private := range []string{rejectReason, "Nimal", "Perera", "Sam", "Fernando"} {
			if strings.Contains(logs.String(), private) {
				t.Errorf("the log carries %q: %s", private, logs.String())
			}
		}
	})
}

// The skip warning is logged after the transaction commits, not while it is open: a send refused later in the same
// transaction (here the hackathon name, its last step) or retried after a deadlock would otherwise log a skip for
// an email that was never going to exist. A send that goes through logs it exactly once.
func TestSkippedEmailIsLoggedOnlyWhenTheChangeCommits(t *testing.T) {
	_, s := openEmailClaims(t)
	logs := emailLogs(t)
	svc := emailService(s, nil) // nobody has an address, so every claim_waiting email is skipped
	sam := &reqctx.User{Email: "sam@example.com", UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
	hackathon := func() submit.Request {
		name := "WSO2 Hackathon, 2027"
		return submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "hackathon-take-part", DateCompleted: "2027-03-02",
			Note: "Did it.", WalletAddress: "0xAbC1", Links: links, EventName: &name}
	}
	if _, _, err := svc.Submit(context.Background(), sam, hackathon()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "msg=email_skipped"); n != 1 {
		t.Fatalf("%d skip warnings for a send that went through, want 1: %s", n, logs)
	}

	logs.Reset()
	var held repository.ErrEventClaimed
	if _, _, err := svc.Submit(context.Background(), sam, hackathon()); !errors.As(err, &held) {
		t.Fatalf("second claim of the same hackathon: %v, want ErrEventClaimed", err)
	}
	if strings.Contains(logs.String(), "email_skipped") {
		t.Errorf("a send that was refused and rolled back logged a skip: %s", logs)
	}

	// A rejection logs its skip once, when it commits; one refused (a stale version) logs none.
	logs.Reset()
	c, err := send(s, newClaim(t, s, "nobody", "external-certification", "2027-03-02"))
	if err != nil {
		t.Fatal(err)
	}
	logs.Reset() // the send's own skip
	if _, err := s.RejectClaim(context.Background(), c.ID, c.Version+1, nimal, rejectReason); !errors.Is(err, repository.ErrStateConflict) {
		t.Fatalf("stale reject: %v", err)
	}
	if strings.Contains(logs.String(), "email_skipped") {
		t.Errorf("a refused rejection logged a skip: %s", logs)
	}
	if _, err := reject(s, c, nimal); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "msg=email_skipped template=claim_rejected"); n != 1 {
		t.Errorf("%d skip warnings for a rejection that went through, want 1: %s", n, logs)
	}
}

// assertSkipLog checks the log names the skipped email by template and carries nothing of the address. An address
// that is empty has nothing to leak; any other must not appear, nor any "@".
func assertSkipLog(t *testing.T, log, template, address string) {
	t.Helper()
	if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "msg=email_skipped") || !strings.Contains(log, "template="+template) {
		t.Errorf("log = %q, want a WARN email_skipped for %s", log, template)
	}
	if strings.Contains(log, "@") || strings.Contains(log, "example.com") || (strings.TrimSpace(address) != "" && strings.Contains(log, strings.TrimSpace(address))) {
		t.Errorf("the log carries an address: %s", log)
	}
}

// While email is off (EMAIL_BASE_URL unset) a send and a rejection write no row, whoever the recipients are, and
// say nothing about it per event (the server said once at startup that no email is queued).
func TestEmailOffQueuesNothing(t *testing.T) {
	db, s := openClaims(t) // email stays off
	logs := emailLogs(t)
	svc := emailService(s, testMailboxes)
	sam := &reqctx.User{Email: claimant, UserID: "u-1", FirstName: "Sam", LastName: "Fernando"}
	req := submit.Request{ClientRequestID: uuid.NewString(), ActivityID: "external-certification", DateCompleted: "2027-03-02",
		Note: "Did it.", WalletAddress: "0xAbC1", Links: links}
	c, _, err := svc.Submit(context.Background(), sam, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reject(s, c, nimal); err != nil {
		t.Fatal(err)
	}
	direct, err := send(s, notified(t, s, "other@example.com", "external-certification", "2027-03-03", "lead@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reject(s, direct, nimal); err != nil {
		t.Fatal(err)
	}
	if n := outboxCount(t, db); n != 0 {
		t.Fatalf("%d emails queued while email is off", n)
	}
	if strings.Contains(logs.String(), "email_skipped") {
		t.Errorf("a store with email off logged a skip: %s", logs.String())
	}
}

// SkipStaleEmail settles the claim_waiting email of a claim that is no longer WAITING, in one statement: the
// withdrawn claim's, the rejected one's and an approved one's, and nothing else. The row is FAILED
// with its reason; a waiting claim's row, a row whose claim cannot be found, a row of another template and a row
// that is not PENDING any more are left alone; and asking twice settles once.
func TestSkipStaleEmailSettlesOnlyTheEmailOfADecidedClaim(t *testing.T) {
	db, s := openEmailClaims(t)
	ctx := context.Background()
	waiting, err := send(s, notified(t, s, claimant, "external-certification", "2027-03-02", "lead@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	withdrawn, err := send(s, notified(t, s, claimant, "fire-marshal", "2027-03-02", "people-ops@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := send(s, notified(t, s, "kim@example.com", "external-certification", "2027-03-02", "lead@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	approved, err := send(s, notified(t, s, "lee@example.com", "external-certification", "2027-03-02", "lead@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withdraw(s, claimant, withdrawn.ClaimNo); err != nil {
		t.Fatal(err)
	}
	if _, err := reject(s, rejected, nimal); err != nil {
		t.Fatal(err)
	}
	// The approval is the real one (ApproveClaim, which also queues the payment); TestSkipStaleEmailOfAnApprovedClaim
	// follows it through the outbox job.
	if _, err := s.ApproveClaim(ctx, approved.ID, approved.Version, repository.Decider{Email: "kamal@example.com", Name: "Kamal Dias"}, "rewards:claim:"+approved.ID); err != nil {
		t.Fatal(err)
	}
	rowID := func(key string) int64 {
		return scalar[int64](t, db, `SELECT id FROM rw_email_outbox WHERE dedupe_key = ?`, key)
	}
	status := func(id int64) string {
		return scalar[string](t, db, `SELECT status FROM rw_email_outbox WHERE id = ?`, id)
	}

	for name, c := range map[string]*repository.Claim{"withdrawn": withdrawn, "rejected": rejected, "approved": approved} {
		id := rowID("claim_waiting:" + c.ID)
		if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || !skipped {
			t.Fatalf("%s claim: SkipStaleEmail = %v, %v; want it settled", name, skipped, err)
		}
		if st, reason := status(id), scalar[string](t, db, `SELECT last_error FROM rw_email_outbox WHERE id = ?`, id); st != "FAILED" || reason != repository.StaleWaitingReason {
			t.Errorf("%s claim: row is %s with %q, want FAILED with %q", name, st, reason, repository.StaleWaitingReason)
		}
		if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || skipped {
			t.Errorf("%s claim: asked again, SkipStaleEmail = %v, %v; want false, the row is settled", name, skipped, err)
		}
	}

	// A claim that still waits keeps its email.
	id := rowID("claim_waiting:" + waiting.ID)
	if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || skipped || status(id) != "PENDING" {
		t.Fatalf("waiting claim: SkipStaleEmail = %v, %v, row %s; want false and PENDING", skipped, err, status(id))
	}
	// The email about a rejection is not the waiting email: it is not touched, whatever the claim's state.
	id = rowID("claim_rejected:" + rejected.ID)
	if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || skipped || status(id) != "PENDING" {
		t.Fatalf("claim_rejected row: SkipStaleEmail = %v, %v, row %s; want false and PENDING", skipped, err, status(id))
	}
	// A waiting email whose claim cannot be found is sent as it is, and an unknown row is nothing.
	if _, err := s.QueueEmail(ctx, notifications.TemplateClaimWaiting, "lead@example.com", notifications.ClaimWaitingEmail{ClaimNo: "RW-9999"}, "claim_waiting:no-such-claim"); err != nil {
		t.Fatal(err)
	}
	id = rowID("claim_waiting:no-such-claim")
	if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || skipped || status(id) != "PENDING" {
		t.Fatalf("no such claim: SkipStaleEmail = %v, %v, row %s; want false and PENDING", skipped, err, status(id))
	}
	if skipped, err := s.SkipStaleEmail(ctx, 987654); err != nil || skipped {
		t.Fatalf("no such row: SkipStaleEmail = %v, %v; want false", skipped, err)
	}
	// A SENT row of a withdrawn claim is not moved either.
	if _, err := db.Exec(`UPDATE rw_email_outbox SET status = 'SENT', sent_at = NOW(6) WHERE dedupe_key = ?`, "claim_waiting:"+withdrawn.ID); err != nil {
		t.Fatal(err)
	}
	id = rowID("claim_waiting:" + withdrawn.ID)
	if skipped, err := s.SkipStaleEmail(ctx, id); err != nil || skipped || status(id) != "SENT" {
		t.Fatalf("SENT row: SkipStaleEmail = %v, %v, row %s; want false and SENT", skipped, err, status(id))
	}
}
