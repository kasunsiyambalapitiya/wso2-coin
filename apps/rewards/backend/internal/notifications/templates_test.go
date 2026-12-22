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

package notifications

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
)

var testCommon = Common{WebURL: "https://one.example/", ContactEmail: "peopleops@example.com"}

// The extra keys are evidence content the outbox never carries; they are here to show that a payload which
// did hold them would still not reach the email.
const waitingJSON = `{
  "claimNo": "RW-0012", "employeeName": "Sam Perera", "activityName": "External certification",
  "coins": 150, "dateCompleted": "2 Nov 2026", "approverKind": "LEAD", "houseName": "",
  "note": "private-note-text", "links": ["https://evidence.example/secret"], "files": ["private-file.pdf"]
}`

const rejectedJSON = `{
  "claimNo": "RW-0012", "firstName": "Sam", "activityName": "External certification", "coins": 150,
  "reason": "The certificate is not in your name.", "deciderName": "Kim Lee", "walletAddress": "0xab5f3a8f3a",
  "note": "private-note-text"
}`

const paidJSON = `{
  "claimNo": "RW-0012", "firstName": "Sam", "activityName": "External certification", "coins": 10,
  "wallet": "…8F3A", "walletAddress": "0xab5f3a8f3a", "reason": "private-reason-text", "note": "private-note-text"
}`

const paymentsFailedJSON = `{
  "items": [
    {"claimNo": "RW-0012", "coins": 150, "failureCode": "insufficient_funds", "failedSince": "2027-03-04T21:30:00Z"},
    {"claimNo": "RW-0007", "coins": 1, "failureCode": "wallet_not_found", "failedSince": "2027-03-01T03:05:00Z"}
  ]
}`

// The extra keys are claim and evidence data the catalog notice never carries; they are here to show that a payload
// which did hold them would still not reach the email.
const catalogChangedJSON = `{
  "action": "changed", "activityName": "Fire drill lead", "categoryName": "Culture", "subcategoryName": "Safety",
  "before": {"coins": 5, "maxPerYear": 1, "approver": "PEOPLE_OPS"},
  "after": {"coins": 50, "maxPerYear": 1, "approver": "PEOPLE_OPS"},
  "changedBy": "Ada Admin", "changedAt": "2027-05-01T10:00:00.123456Z",
  "claimNo": "RW-0012", "note": "private-note-text"
}`

// The extra keys are claim and evidence data the removal notice never carries; they are here to show that a payload
// which did hold them would still not reach the email.
const catalogRemovedJSON = `{
  "action": "retired", "kind": "activity", "name": "Blood donation", "categoryName": "Sustainability",
  "subcategoryName": "Volunteering", "terms": {"coins": 5, "maxPerYear": 2, "approver": "ORGANIZER"},
  "changedBy": "Ada Admin", "changedAt": "2027-05-01T10:00:00.123456Z",
  "claimNo": "RW-0012", "note": "private-note-text"
}`

// The file keys are evidence content the payload never carries; they are here to show that a payload which did hold
// them would still not reach the email.
const evidenceDeletedJSON = `{
  "claimNo": "RW-0012", "firstName": "Sam", "activityName": "External certification", "status": "APPROVED", "days": 30,
  "files": ["private-file.pdf"], "fileName": "private-file.pdf", "note": "private-note-text"
}`

var allTemplates = []struct{ name, payload string }{
	{TemplateClaimWaiting, waitingJSON},
	{TemplateClaimRejected, rejectedJSON},
	{TemplateClaimPaid, paidJSON},
	{TemplatePaymentsFailed, paymentsFailedJSON},
	{TemplateCatalogChanged, catalogChangedJSON},
	{TemplateCatalogRemoved, catalogRemovedJSON},
	{TemplateEvidenceDeleted, evidenceDeletedJSON},
}

func mustRender(t *testing.T, name, payload string) Rendered {
	t.Helper()
	r, err := Render(name, []byte(payload), testCommon)
	if err != nil {
		t.Fatalf("Render(%s): %v", name, err)
	}
	return r
}

func assertContains(t *testing.T, html string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(html, w) {
			t.Errorf("html does not contain %q", w)
		}
	}
}

func assertOmits(t *testing.T, html string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(html, b) {
			t.Errorf("html contains %q", b)
		}
	}
}

// urlPattern finds every absolute URL in a rendered email, in an attribute or in text.
var urlPattern = regexp.MustCompile(`https?://[^"'\s<>]+`)

// layoutURLs are the absolute URLs the layout itself carries: its doctype and namespace, the logo and the
// link to the Rewards home. The claim link is the only other one an email may hold.
func layoutURLs() []string {
	return []string{
		"http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd",
		"http://www.w3.org/1999/xhtml",
		wso2LogoURL,
		"https://one.example/rewards",
	}
}

func assertOnlyURLs(t *testing.T, html, claimLink string) {
	t.Helper()
	allowed := append(layoutURLs(), claimLink)
	for _, u := range urlPattern.FindAllString(html, -1) {
		found := false
		for _, a := range allowed {
			if u == a {
				found = true
			}
		}
		if !found {
			t.Errorf("html holds the link %q, want only the claim link and the layout's", u)
		}
	}
}

const (
	approverLink = "https://one.example/people-ops/rewards/approvals/RW-0012"
	employeeLink = "https://one.example/rewards/claims/RW-0012"
	paymentsLink = "https://one.example/people-ops/rewards/payments"
)

func TestRenderClaimWaiting(t *testing.T) {
	r := mustRender(t, TemplateClaimWaiting, waitingJSON)
	if r.Subject != "Rewards claim RW-0012 is waiting for your decision" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, `href="`+approverLink+`"`, ">Review the claim</a>", "Sam Perera", "RW-0012", "External certification",
		"150 coins", "2 Nov 2026", "you are the employee&#39;s lead")
	assertOmits(t, r.HTML, "private-note-text", "evidence.example", "private-file.pdf")
	if strings.Contains(strings.ToLower(r.HTML), "note") {
		t.Error("the email mentions a note")
	}
	assertOnlyURLs(t, r.HTML, approverLink)
}

func TestRenderClaimWaitingEscapesTheName(t *testing.T) {
	payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", EmployeeName: "<b>Sam</b>", ActivityName: "Talk"})
	r := mustRender(t, TemplateClaimWaiting, string(payload))
	assertContains(t, r.HTML, "&lt;b&gt;Sam&lt;/b&gt;")
	assertOmits(t, r.HTML, "<b>Sam</b>")
}

// The line that says why this approver got the claim follows the kind the claim recorded.
func TestRenderClaimWaitingSaysWhyTheApproverGotIt(t *testing.T) {
	for _, tc := range []struct {
		kind, house, want string
	}{
		{"LEAD", "", "you are the employee&#39;s lead"},
		{"ORGANIZER", "", "named you as the organizer"},
		{"HOUSE_OR_PEOPLE_OPS", "Phoenix", "It is a House claim (Phoenix)."},
		{"HOUSE_OR_PEOPLE_OPS", "", "It is a House claim."},
		{"PEOPLE_OPS", "", "People Operations decides this claim."},
	} {
		payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", EmployeeName: "Sam", ActivityName: "Talk",
			ApproverKind: tc.kind, HouseName: tc.house})
		r := mustRender(t, TemplateClaimWaiting, string(payload))
		if !strings.Contains(r.HTML, tc.want) {
			t.Errorf("%s/%s: html does not contain %q", tc.kind, tc.house, tc.want)
		}
	}

	payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", EmployeeName: "Sam", ActivityName: "Talk",
		ApproverKind: "SOMETHING_NEW", HouseName: "Phoenix"})
	r := mustRender(t, TemplateClaimWaiting, string(payload))
	assertOmits(t, r.HTML, "You are getting this", "House claim", "Phoenix", "decides this claim")
}

// The claim records its approver kind with the catalog's constants, and the sender writes that value into the
// payload. Each kind a claim can record must give its "why you got this" line: a kind renamed in the catalog
// would otherwise drop the line without a failing test. Every activity kind resolves to one of these four.
func TestRenderClaimWaitingSaysWhyForEveryRecordedKind(t *testing.T) {
	why := map[catalog.Approver]string{
		catalog.ApproverLead:             "you are the employee&#39;s lead",
		catalog.ApproverOrganizer:        "named you as the organizer",
		catalog.ApproverHouseOrPeopleOps: "It is a House claim (Phoenix).",
		catalog.ApproverPeopleOps:        "People Operations decides this claim.",
	}
	render := func(kind catalog.Approver) string {
		payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", EmployeeName: "Sam", ActivityName: "Talk",
			ApproverKind: string(kind), HouseName: "Phoenix"})
		return mustRender(t, TemplateClaimWaiting, string(payload)).HTML
	}
	for kind, want := range why {
		if html := render(kind); !strings.Contains(html, want) {
			t.Errorf("%s: html does not contain %q", kind, want)
		}
	}

	lead := &catalog.Person{Email: "lead@example.com", Name: "Nimal Perera"}
	organizer := &catalog.Person{Email: "org@example.com", Name: "Org Anizer"}
	house := &catalog.House{ID: 3, Name: "Phoenix"}
	for _, activityKind := range []catalog.Approver{
		catalog.ApproverLead, catalog.ApproverPeopleOps, catalog.ApproverHouseOrPeopleOps,
		catalog.ApproverOrganizer, catalog.ApproverOrganizerOrPeopleOps, catalog.ApproverAutomatic,
	} {
		recorded := catalog.ResolveApprover(activityKind, lead, house, organizer).Kind
		if _, ok := why[recorded]; !ok {
			t.Errorf("an activity of kind %s records %s, which has no why line here", activityKind, recorded)
		}
	}
}

func TestRenderClaimWaitingFillsMissingParts(t *testing.T) {
	payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", ActivityName: "Talk", Coins: 1})
	r := mustRender(t, TemplateClaimWaiting, string(payload))
	assertContains(t, r.HTML, "An employee sent the Rewards claim", "1 coin<")
	assertOmits(t, r.HTML, "Completed")
}

func TestRenderClaimRejected(t *testing.T) {
	r := mustRender(t, TemplateClaimRejected, rejectedJSON)
	if r.Subject != "Your Rewards claim RW-0012 was rejected" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, `href="`+employeeLink+`"`, ">View your claim</a>", "Hi Sam,", "RW-0012", "External certification", "150 coins",
		"was rejected by Kim Lee.", "No coins were paid", "The certificate is not in your name.")
	assertOmits(t, r.HTML, "private-note-text", "0xab", "8F3A")
	assertOnlyURLs(t, r.HTML, employeeLink)
}

func TestRenderClaimRejectedEscapesTheReason(t *testing.T) {
	payload, _ := json.Marshal(ClaimDecisionEmail{ClaimNo: "RW-0012", FirstName: "Sam", ActivityName: "Talk", Coins: 5,
		Reason: "<script>alert(1)</script>\r\nSecond line & \"quotes\"", DeciderName: "<i>Kim</i>"})
	r := mustRender(t, TemplateClaimRejected, string(payload))
	assertContains(t, r.HTML, "&lt;script&gt;alert(1)&lt;/script&gt;<br />Second line &amp; &#34;quotes&#34;", "&lt;i&gt;Kim&lt;/i&gt;")
	assertOmits(t, r.HTML, "<script>", "<i>Kim")
}

func TestRenderClaimRejectedFillsMissingParts(t *testing.T) {
	payload, _ := json.Marshal(ClaimDecisionEmail{ClaimNo: "RW-0012", ActivityName: "Talk", Coins: 1, Reason: "No proof."})
	r := mustRender(t, TemplateClaimRejected, string(payload))
	assertContains(t, r.HTML, ">Hi,<", "(1 coin) was rejected. No coins were paid.", "No proof.")

	payload, _ = json.Marshal(ClaimDecisionEmail{ClaimNo: "RW-0012", FirstName: "Sam", ActivityName: "Talk", Coins: 1})
	r = mustRender(t, TemplateClaimRejected, string(payload))
	assertOmits(t, r.HTML, "Reason")
}

// The payment email names the claim, the coins and the last four characters of the wallet, and nothing else of it.
func TestRenderClaimPaid(t *testing.T) {
	r := mustRender(t, TemplateClaimPaid, paidJSON)
	if r.Subject != "Your Rewards claim RW-0012 was paid" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, `href="`+employeeLink+`"`, ">View your claim</a>", "Hi Sam,", "RW-0012", "External certification",
		"10 coins", "to your wallet &#8230;8F3A")
	assertOmits(t, r.HTML, "0xab", "5f3a8f3a", "private-note-text", "private-reason-text", "rejected")
	assertOnlyURLs(t, r.HTML, employeeLink)
}

func TestRenderClaimPaidFillsMissingParts(t *testing.T) {
	payload, _ := json.Marshal(ClaimDecisionEmail{ClaimNo: "RW-0012", ActivityName: "Talk", Coins: 1})
	r := mustRender(t, TemplateClaimPaid, string(payload))
	assertContains(t, r.HTML, ">Hi,<", "We paid 1 coin for", "to your wallet.")
	assertOmits(t, r.HTML, "&#8230;")
}

// The retention email tells the employee, for privacy, that their claim's evidence files were deleted after the
// retention period, when that period ends (so long after the claim was approved, rejected or withdrawn), and that the
// claim stands (an approved one with its coins). It names no file.
func TestRenderEvidenceDeleted(t *testing.T) {
	r := mustRender(t, TemplateEvidenceDeleted, evidenceDeletedJSON)
	if r.Subject != "The evidence files of your Rewards claim RW-0012 were deleted" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, `href="`+employeeLink+`"`, "View your claim", "Evidence files deleted", "Hi Sam,",
		"For privacy, the evidence files of your Rewards claim <strong>RW-0012</strong> (External certification) were "+
			"deleted after the retention period, which ends 30 days after it was approved. Your claim and its coins are not affected.")
	assertOmits(t, r.HTML, "private-file", "private-note-text", ".pdf")
	assertOnlyURLs(t, r.HTML, employeeLink)
}

// The sentence fits the state the claim ended in: approved, rejected or withdrawn by the employee. Only an approved
// claim has coins to speak of. The subject, heading and link are the same for all three.
func TestRenderEvidenceDeletedByState(t *testing.T) {
	for status, want := range map[string]string{
		"APPROVED":  "were deleted after the retention period, which ends 30 days after it was approved. Your claim and its coins are not affected.",
		"REJECTED":  "were deleted after the retention period, which ends 30 days after it was rejected. Your claim is not affected.",
		"WITHDRAWN": "were deleted after the retention period, which ends 30 days after you withdrew it. Your claim is not affected.",
	} {
		payload, _ := json.Marshal(EvidenceDeletedEmail{ClaimNo: "RW-0012", FirstName: "Sam", ActivityName: "Talk", Status: status, Days: 30})
		r := mustRender(t, TemplateEvidenceDeleted, string(payload))
		if r.Subject != "The evidence files of your Rewards claim RW-0012 were deleted" {
			t.Errorf("%s: subject = %q", status, r.Subject)
		}
		assertContains(t, r.HTML, "Hi Sam,", "Evidence files deleted", "View your claim", `href="`+employeeLink+`"`,
			"For privacy, the evidence files of your Rewards claim <strong>RW-0012</strong> (Talk) "+want)
		if status != "APPROVED" {
			assertOmits(t, r.HTML, "coins", "approved")
		}
	}
}

// One day is "1 day"; with no activity name the brackets go too; with no number of days, or with a state the email does
// not know (missing, another state, another spelling), the email still says the files went after the retention
// period, without saying when it ends, and does not speak of coins. A state is never printed as it came.
func TestRenderEvidenceDeletedFillsMissingParts(t *testing.T) {
	payload, _ := json.Marshal(EvidenceDeletedEmail{ClaimNo: "RW-0012", ActivityName: "Talk", Status: "REJECTED", Days: 1})
	r := mustRender(t, TemplateEvidenceDeleted, string(payload))
	assertContains(t, r.HTML, ">Hi,<", "(Talk) were deleted after the retention period, which ends 1 day after it was rejected.")

	payload, _ = json.Marshal(EvidenceDeletedEmail{ClaimNo: "RW-0012", FirstName: "Sam", Status: "WITHDRAWN"})
	r = mustRender(t, TemplateEvidenceDeleted, string(payload))
	assertContains(t, r.HTML, "<strong>RW-0012</strong> were deleted after the retention period. Your claim is not affected.")
	assertOmits(t, r.HTML, "()", "0 days", "which ends", "after it", "after you")

	payload, _ = json.Marshal(EvidenceDeletedEmail{ClaimNo: "RW-0012", FirstName: "Sam", Status: "APPROVED"})
	r = mustRender(t, TemplateEvidenceDeleted, string(payload))
	assertContains(t, r.HTML, "<strong>RW-0012</strong> were deleted after the retention period. Your claim and its coins are not affected.")

	for _, status := range []string{"", "WAITING", "approved", " APPROVED", "<b>REJECTED</b>"} {
		payload, _ = json.Marshal(EvidenceDeletedEmail{ClaimNo: "RW-0012", FirstName: "Sam", Status: status, Days: 30})
		r = mustRender(t, TemplateEvidenceDeleted, string(payload))
		assertContains(t, r.HTML, "<strong>RW-0012</strong> were deleted after the retention period. Your claim is not affected.")
		assertOmits(t, r.HTML, "30 days", "which ends", "after it", "after you", "coins", "REJECTED", "WAITING")
	}
}

// The digest lists each failing payment by claim, coins, reason and the time its run of failures began, longest
// first as the job gives them, and links to the payments page.
func TestRenderPaymentsFailed(t *testing.T) {
	r := mustRender(t, TemplatePaymentsFailed, paymentsFailedJSON)
	if r.Subject != "2 Rewards payments have been failing for over a day" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, `href="`+paymentsLink+`"`, ">Open the payments page</a>", "2 Rewards payments have been failing for over a day.",
		"RW-0012", "150 coins", "insufficient funds", "4 Mar 2027 21:30 UTC",
		"RW-0007", "1 coin<", "wallet not found", "1 Mar 2027 03:05 UTC")
	if strings.Index(r.HTML, "RW-0012") > strings.Index(r.HTML, "RW-0007") {
		t.Error("the payments are not in the order the digest gave them")
	}
	assertOmits(t, r.HTML, "insufficient_funds", "0x")
	assertOnlyURLs(t, r.HTML, paymentsLink)

	one, _ := json.Marshal(PaymentsFailedDigest{Items: []FailedPayment{{ClaimNo: "RW-0012", Coins: 5, FailureCode: "rejected"}}})
	r = mustRender(t, TemplatePaymentsFailed, string(one))
	if r.Subject != "1 Rewards payment has been failing for over a day" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, "1 Rewards payment has been failing for over a day.", "5 coins")
}

// A long digest lists the first rows and says how many more there are, so the email stays a short one.
func TestRenderPaymentsFailedCapsTheList(t *testing.T) {
	var d PaymentsFailedDigest
	for i := range maxDigestRows + 3 {
		d.Items = append(d.Items, FailedPayment{ClaimNo: fmt.Sprintf("RW-%04d", i+1), Coins: 5, FailureCode: "rejected"})
	}
	payload, _ := json.Marshal(d)
	r := mustRender(t, TemplatePaymentsFailed, string(payload))
	assertContains(t, r.HTML, fmt.Sprintf("RW-%04d", maxDigestRows), "and 3 more are on the payments page.")
	assertOmits(t, r.HTML, fmt.Sprintf("RW-%04d", maxDigestRows+1))
}

// catalogEmail renders a catalog_changed email for d.
func catalogEmail(t *testing.T, d CatalogChangedEmail) Rendered {
	t.Helper()
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return mustRender(t, TemplateCatalogChanged, string(payload))
}

func limitOf(n int) *int { return &n }

// The label cells of the catalog notice's rows, as detailsTable writes them.
const (
	coinsRow     = ">Coins</td>"
	limitRow     = ">Yearly limit</td>"
	hackathonRow = ">Hackathon</td>"
	approverRow  = ">Approver</td>"
)

// arrow is " → " as the email writes it: every non-ASCII rune is a character reference.
const arrow = " &#8594; "

// A new activity is reported with where it sits, its four terms, who made it and when, and no button: People
// Operations cannot open the catalog's page or its history, so the email says where the change is recorded instead.
// It holds no claim or evidence data, even when the payload does.
func TestRenderCatalogCreated(t *testing.T) {
	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogCreated, ActivityName: "Fire drill lead", CategoryName: "Culture",
		SubcategoryName: "Safety", After: ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "PEOPLE_OPS"},
		ChangedBy: "Ada Admin", ChangedAt: time.Date(2027, 5, 1, 10, 0, 0, 123456000, time.UTC)})
	if r.Subject != "Rewards activity created: Fire drill lead" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, "Activity created", "Ada Admin created the Rewards activity <strong>Fire drill lead</strong> on 1 May 2027 10:00 UTC.",
		">Category</td>", "Culture", ">Sub-category</td>", "Safety", coinsRow, ">5 coins<", limitRow, ">Once a year<",
		hackathonRow, ">No<", approverRow, ">People Operations<", "The change is recorded in the catalog history.")
	assertOmits(t, r.HTML, arrow, "changed the Rewards activity", "PEOPLE_OPS", "display:inline-block", "/admin")
	assertOnlyURLs(t, r.HTML, "")

	r = mustRender(t, TemplateCatalogChanged, catalogChangedJSON)
	assertOmits(t, r.HTML, "RW-0012", "private-note-text")
	assertOnlyURLs(t, r.HTML, "")
}

// An edit shows "before → after" for each of the four terms that changed, one, two or all of them, and leaves out the
// ones that did not. The hackathon switch reads Yes or No.
func TestRenderCatalogChangedShowsWhatChanged(t *testing.T) {
	before := ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "PEOPLE_OPS"}
	for name, tc := range map[string]struct {
		after      ActivityTerms
		want, omit []string
	}{
		"coins": {ActivityTerms{Coins: 50, MaxPerYear: limitOf(1), Approver: "PEOPLE_OPS"},
			[]string{coinsRow, ">5 coins" + arrow + "50 coins<"}, []string{limitRow, hackathonRow, approverRow}},
		"coins and limit": {ActivityTerms{Coins: 1, MaxPerYear: limitOf(4), Approver: "PEOPLE_OPS"},
			[]string{coinsRow, ">5 coins" + arrow + "1 coin<", limitRow, ">Once a year" + arrow + "Up to 4 times a year<"},
			[]string{hackathonRow, approverRow}},
		"coins, limit and approver": {ActivityTerms{Coins: 6, MaxPerYear: limitOf(2), Approver: "LEAD"},
			[]string{coinsRow, ">5 coins" + arrow + "6 coins<", limitRow, ">Once a year" + arrow + "Up to twice a year<",
				approverRow, ">People Operations" + arrow + "Lead<"}, []string{hackathonRow}},
		"all four": {ActivityTerms{Coins: 6, MaxPerYear: limitOf(2), Hackathon: true, Approver: "LEAD"},
			[]string{coinsRow, ">5 coins" + arrow + "6 coins<", limitRow, ">Once a year" + arrow + "Up to twice a year<",
				hackathonRow, ">No" + arrow + "Yes<", approverRow, ">People Operations" + arrow + "Lead<"}, nil},
		"approver": {ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "ORGANIZER"},
			[]string{approverRow, ">People Operations" + arrow + "Organizer<"}, []string{coinsRow, limitRow, hackathonRow}},
		"hackathon": {ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Hackathon: true, Approver: "PEOPLE_OPS"},
			[]string{hackathonRow, ">No" + arrow + "Yes<"}, []string{coinsRow, limitRow, approverRow}},
	} {
		t.Run(name, func(t *testing.T) {
			b := before
			r := catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Fire drill lead", CategoryName: "Culture",
				SubcategoryName: "Safety", Before: &b, After: tc.after, ChangedBy: "ada@example.com",
				ChangedAt: time.Date(2027, 5, 1, 10, 0, 0, 0, time.UTC)})
			if r.Subject != "Rewards activity changed: Fire drill lead" {
				t.Errorf("subject = %q", r.Subject)
			}
			assertContains(t, r.HTML, "Activity changed", "ada@example.com changed the Rewards activity <strong>Fire drill lead</strong> on 1 May 2027 10:00 UTC.",
				"Culture", "Safety")
			assertContains(t, r.HTML, tc.want...)
			assertOmits(t, r.HTML, tc.omit...)
			assertOmits(t, r.HTML, "display:inline-block")
		})
	}
}

// The hackathon switch reads Yes or No: Yes on a create of a hackathon activity, and "Yes → No" when an edit
// switches it off, with no other row.
func TestRenderCatalogChangedHackathon(t *testing.T) {
	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogCreated, ActivityName: "Hackathon winner",
		After: ActivityTerms{Coins: 100, Hackathon: true, Approver: "ORGANIZER"}})
	assertContains(t, r.HTML, hackathonRow, ">Yes<", coinsRow, limitRow, approverRow)

	r = catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Hackathon winner",
		Before: &ActivityTerms{Coins: 100, Hackathon: true, Approver: "ORGANIZER"},
		After:  ActivityTerms{Coins: 100, Approver: "ORGANIZER"}})
	assertContains(t, r.HTML, hackathonRow, ">Yes"+arrow+"No<")
	assertOmits(t, r.HTML, coinsRow, limitRow, approverRow)
}

// No yearly limit reads as the catalog words it, "No yearly limit", in a create and on either side of an edit.
func TestRenderCatalogChangedNoYearlyLimit(t *testing.T) {
	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogCreated, ActivityName: "Talk", After: ActivityTerms{Coins: 5, Approver: "LEAD"}})
	assertContains(t, r.HTML, limitRow, ">No yearly limit<")

	r = catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Talk",
		Before: &ActivityTerms{Coins: 5, Approver: "LEAD"}, After: ActivityTerms{Coins: 5, MaxPerYear: limitOf(3), Approver: "LEAD"}})
	assertContains(t, r.HTML, ">No yearly limit"+arrow+"Up to 3 times a year<")
	assertOmits(t, r.HTML, coinsRow, approverRow)

	r = catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Talk",
		Before: &ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "LEAD"}, After: ActivityTerms{Coins: 5, Approver: "LEAD"}})
	assertContains(t, r.HTML, ">Once a year"+arrow+"No yearly limit<")
}

// Every approver kind an activity can be given reads in words, as the catalog manager's form names it, never as the
// stored value. The kinds are the catalog's own constants, so a kind renamed or added there fails here. AUTOMATIC
// (never written through the catalog) and a kind this list does not know are shown as stored, so an approver change
// is never a blank row.
func TestRenderCatalogChangedApproverInWords(t *testing.T) {
	words := map[catalog.Approver]string{
		catalog.ApproverLead:                 "Lead",
		catalog.ApproverPeopleOps:            "People Operations",
		catalog.ApproverHouseOrPeopleOps:     "House organizer or People Operations",
		catalog.ApproverOrganizer:            "Organizer",
		catalog.ApproverOrganizerOrPeopleOps: "Organizer or People Operations",
	}
	for _, kind := range []catalog.Approver{catalog.ApproverLead, catalog.ApproverPeopleOps, catalog.ApproverHouseOrPeopleOps,
		catalog.ApproverOrganizer, catalog.ApproverOrganizerOrPeopleOps, catalog.ApproverAutomatic} {
		if !kind.Valid() {
			t.Fatalf("%s is not a catalog kind", kind)
		}
		want, ok := words[kind]
		if !ok {
			if kind != catalog.ApproverAutomatic {
				t.Errorf("%s has no words here", kind)
			}
			continue
		}
		r := catalogEmail(t, CatalogChangedEmail{Action: CatalogCreated, ActivityName: "Talk", After: ActivityTerms{Coins: 5, Approver: string(kind)}})
		assertContains(t, r.HTML, approverRow, ">"+want+"<")
		assertOmits(t, r.HTML, string(kind)+"<")
	}

	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Talk",
		Before: &ActivityTerms{Coins: 5, Approver: "SOMETHING_NEW"}, After: ActivityTerms{Coins: 5, Approver: "HOUSE_OR_PEOPLE_OPS"}})
	assertContains(t, r.HTML, ">SOMETHING_NEW"+arrow+"House organizer or People Operations<")
}

// The activity's name and every other value are escaped, in the body and in the title; the subject is plain text.
func TestRenderCatalogChangedEscapes(t *testing.T) {
	name := `Fire & "Safety" <b>lead</b> 'now'`
	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogCreated, ActivityName: name, CategoryName: "<i>Culture</i>",
		SubcategoryName: "A & B", ChangedBy: `<script>alert("x")</script>`, After: ActivityTerms{Coins: 5, Approver: "LEAD"}})
	if r.Subject != "Rewards activity created: "+name {
		t.Errorf("subject = %q", r.Subject)
	}
	escaped := "Fire &amp; &#34;Safety&#34; &lt;b&gt;lead&lt;/b&gt; &#39;now&#39;"
	assertContains(t, r.HTML, "<strong>"+escaped+"</strong>", "<title>Rewards activity created: "+escaped+"</title>",
		"&lt;i&gt;Culture&lt;/i&gt;", "A &amp; B", "&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; created")
	assertOmits(t, r.HTML, "<b>lead</b>", `"Safety"`, "<i>Culture", "<script>")
}

// An edit with nobody named and no time still reads as a sentence; a payload with no terms before reads as a create,
// the only way it can be shown.
func TestRenderCatalogChangedFillsMissingParts(t *testing.T) {
	r := catalogEmail(t, CatalogChangedEmail{Action: CatalogChanged, ActivityName: "Talk", After: ActivityTerms{Coins: 5, Approver: "LEAD"}})
	assertContains(t, r.HTML, "A Catalog Manager created the Rewards activity <strong>Talk</strong>.", coinsRow, limitRow,
		hackathonRow, approverRow)
	assertOmits(t, r.HTML, ">Category</td>", ">Sub-category</td>", " on ")
}

// Two sets of terms are equal when the coins, the yearly limit (none, or the same number), the hackathon switch and the
// approver are.
func TestActivityTermsEqual(t *testing.T) {
	base := ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "LEAD"}
	for name, tc := range map[string]struct {
		other ActivityTerms
		equal bool
	}{
		"the same":         {ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "LEAD"}, true},
		"other coins":      {ActivityTerms{Coins: 6, MaxPerYear: limitOf(1), Approver: "LEAD"}, false},
		"another limit":    {ActivityTerms{Coins: 5, MaxPerYear: limitOf(2), Approver: "LEAD"}, false},
		"no limit":         {ActivityTerms{Coins: 5, Approver: "LEAD"}, false},
		"another approver": {ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Approver: "PEOPLE_OPS"}, false},
		"hackathon on":     {ActivityTerms{Coins: 5, MaxPerYear: limitOf(1), Hackathon: true, Approver: "LEAD"}, false},
	} {
		if got := base.Equal(tc.other); got != tc.equal {
			t.Errorf("%s: Equal = %v, want %v", name, got, tc.equal)
		}
		if got := tc.other.Equal(base); got != tc.equal {
			t.Errorf("%s, the other way round: Equal = %v, want %v", name, got, tc.equal)
		}
	}
	if none := (ActivityTerms{Coins: 5, Approver: "LEAD"}); !none.Equal(none) {
		t.Error("two sets of terms with no limit are not equal")
	}
}

// removalEmail renders a catalog_removed email for d.
func removalEmail(t *testing.T, d CatalogRemovedEmail) Rendered {
	t.Helper()
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return mustRender(t, TemplateCatalogRemoved, string(payload))
}

// The label cells of where a removed item sat.
const (
	categoryRow    = ">Category</td>"
	subcategoryRow = ">Sub-category</td>"
)

// detailsBox is the shaded box of a details table (boxStyle); an email with no row has none.
const detailsBox = "background-color:#fff7f0"

// The lines of a catalog_removed email that say what the change means, one for each action and kind. Each is true by
// the catalog's rules: a retire is refused for a category or sub-category with an active child, a delete for an
// activity a claim used and for a category or sub-category with anything under it.
const (
	activityRetiredLine = "It is no longer on the claim form. Claims already sent for it are not affected: waiting ones can still be approved or rejected."
	activityDeletedLine = "No claim had used it, so no claim is affected."
	parentRetiredLine   = "Nothing under it was still active, so it was already off the claim form; it stays off until it is restored."
	parentDeletedLine   = "It had nothing under it, so no activity or claim is affected."
)

// Each of the six removals (a category, a sub-category or an activity, retired or deleted) is reported with its own
// subject and heading, who did it and when, the line on what it means and where the item sat; an activity also with its
// coins, yearly limit, hackathon switch and approver as they stood. There is no button: People Operations cannot open
// the catalog's page or its history, so the email says where the change is recorded instead.
func TestRenderCatalogRemoved(t *testing.T) {
	at := time.Date(2027, 5, 1, 10, 0, 0, 123456000, time.UTC)
	terms := &ActivityTerms{Coins: 5, MaxPerYear: limitOf(2), Hackathon: true, Approver: "ORGANIZER"}
	activityRows := []string{categoryRow, ">Sustainability<", subcategoryRow, ">Volunteering<", coinsRow, ">5 coins<",
		limitRow, ">Up to twice a year<", hackathonRow, ">Yes<", approverRow, ">Organizer<"}
	for _, tc := range []struct {
		name, subject, heading, first, line string
		d                                   CatalogRemovedEmail
		rows, omit                          []string
	}{
		{
			name: "activity retired", subject: "Rewards activity retired: Blood donation", heading: "Activity retired",
			first: "Ada Admin retired the Rewards activity <strong>Blood donation</strong> on 1 May 2027 10:00 UTC.", line: activityRetiredLine,
			d: CatalogRemovedEmail{Action: CatalogRetired, Kind: CatalogKindActivity, Name: "Blood donation", CategoryName: "Sustainability",
				SubcategoryName: "Volunteering", Terms: terms},
			rows: activityRows, omit: []string{activityDeletedLine, parentRetiredLine, parentDeletedLine},
		},
		{
			name: "activity deleted", subject: "Rewards activity deleted: Blood donation", heading: "Activity deleted",
			first: "Ada Admin deleted the Rewards activity <strong>Blood donation</strong> on 1 May 2027 10:00 UTC.", line: activityDeletedLine,
			d: CatalogRemovedEmail{Action: CatalogDeleted, Kind: CatalogKindActivity, Name: "Blood donation", CategoryName: "Sustainability",
				SubcategoryName: "Volunteering", Terms: terms},
			rows: activityRows, omit: []string{activityRetiredLine, parentRetiredLine, parentDeletedLine},
		},
		{
			name: "sub-category retired", subject: "Rewards sub-category retired: Volunteering", heading: "Sub-category retired",
			first: "Ada Admin retired the Rewards sub-category <strong>Volunteering</strong> on 1 May 2027 10:00 UTC.", line: parentRetiredLine,
			d:    CatalogRemovedEmail{Action: CatalogRetired, Kind: CatalogKindSubcategory, Name: "Volunteering", CategoryName: "Sustainability"},
			rows: []string{categoryRow, ">Sustainability<"},
			omit: []string{subcategoryRow, coinsRow, limitRow, hackathonRow, approverRow, activityRetiredLine, activityDeletedLine, parentDeletedLine},
		},
		{
			name: "sub-category deleted", subject: "Rewards sub-category deleted: Sports", heading: "Sub-category deleted",
			first: "Ada Admin deleted the Rewards sub-category <strong>Sports</strong> on 1 May 2027 10:00 UTC.", line: parentDeletedLine,
			d:    CatalogRemovedEmail{Action: CatalogDeleted, Kind: CatalogKindSubcategory, Name: "Sports", CategoryName: "Culture"},
			rows: []string{categoryRow, ">Culture<"},
			omit: []string{subcategoryRow, coinsRow, limitRow, hackathonRow, approverRow, activityRetiredLine, activityDeletedLine, parentRetiredLine},
		},
		{
			name: "category retired", subject: "Rewards category retired: Sustainability", heading: "Category retired",
			first: "Ada Admin retired the Rewards category <strong>Sustainability</strong> on 1 May 2027 10:00 UTC.", line: parentRetiredLine,
			d: CatalogRemovedEmail{Action: CatalogRetired, Kind: CatalogKindCategory, Name: "Sustainability"},
			omit: []string{categoryRow, subcategoryRow, coinsRow, limitRow, hackathonRow, approverRow, detailsBox,
				activityRetiredLine, activityDeletedLine, parentDeletedLine},
		},
		{
			name: "category deleted", subject: "Rewards category deleted: Learning", heading: "Category deleted",
			first: "Ada Admin deleted the Rewards category <strong>Learning</strong> on 1 May 2027 10:00 UTC.", line: parentDeletedLine,
			d: CatalogRemovedEmail{Action: CatalogDeleted, Kind: CatalogKindCategory, Name: "Learning"},
			omit: []string{categoryRow, subcategoryRow, coinsRow, limitRow, hackathonRow, approverRow, detailsBox,
				activityRetiredLine, activityDeletedLine, parentRetiredLine},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.d.ChangedBy, tc.d.ChangedAt = "Ada Admin", at
			r := removalEmail(t, tc.d)
			if r.Subject != tc.subject {
				t.Errorf("subject = %q, want %q", r.Subject, tc.subject)
			}
			assertContains(t, r.HTML, "<title>"+tc.subject+"</title>", "Rewards &middot; "+tc.heading+"\n", tc.first, tc.line,
				"The change is recorded in the catalog history.")
			assertContains(t, r.HTML, tc.rows...)
			assertOmits(t, r.HTML, tc.omit...)
			assertOmits(t, r.HTML, "display:inline-block", "/admin", "ORGANIZER", "catalog item", "removed")
			assertOnlyURLs(t, r.HTML, "")
		})
	}

	r := mustRender(t, TemplateCatalogRemoved, catalogRemovedJSON)
	assertOmits(t, r.HTML, "RW-0012", "private-note-text")
	assertOnlyURLs(t, r.HTML, "")
}

// The names and every other value are escaped, in the body and in the title; the subject is plain text.
func TestRenderCatalogRemovedEscapes(t *testing.T) {
	name := `Blood & "donation" <b>drive</b> 'now'`
	r := removalEmail(t, CatalogRemovedEmail{Action: CatalogDeleted, Kind: CatalogKindActivity, Name: name,
		CategoryName: "<i>Sustainability</i>", SubcategoryName: "A & B", ChangedBy: `<script>alert("x")</script>`,
		Terms: &ActivityTerms{Coins: 5, Approver: `<b>LEAD</b>`}})
	if r.Subject != "Rewards activity deleted: "+name {
		t.Errorf("subject = %q", r.Subject)
	}
	escaped := "Blood &amp; &#34;donation&#34; &lt;b&gt;drive&lt;/b&gt; &#39;now&#39;"
	assertContains(t, r.HTML, "<strong>"+escaped+"</strong>", "<title>Rewards activity deleted: "+escaped+"</title>",
		"&lt;i&gt;Sustainability&lt;/i&gt;", "A &amp; B", "&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; deleted", "&lt;b&gt;LEAD&lt;/b&gt;")
	assertOmits(t, r.HTML, "<b>drive</b>", `"donation"`, "<i>Sustainability", "<script>", "<b>LEAD")
}

// With nobody named and no time the first line still reads as a sentence. An action this binary does not know reads
// "removed", which every action of catalog_removed is, and a kind it does not know "catalog item"; neither gets a line
// on what the change means, which this binary cannot know. A payload that holds terms for a kind other than an
// activity shows them all the same: the rows follow what the payload holds.
func TestRenderCatalogRemovedFillsMissingParts(t *testing.T) {
	r := removalEmail(t, CatalogRemovedEmail{Action: CatalogRetired, Kind: CatalogKindActivity, Name: "Talk"})
	assertContains(t, r.HTML, "A Catalog Manager retired the Rewards activity <strong>Talk</strong>.", activityRetiredLine)
	assertOmits(t, r.HTML, categoryRow, subcategoryRow, coinsRow, "UTC")

	r = removalEmail(t, CatalogRemovedEmail{Action: "archived", Kind: CatalogKindSubcategory, Name: "Sports", CategoryName: "Culture"})
	if r.Subject != "Rewards sub-category removed: Sports" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, "Rewards &middot; Sub-category removed\n", "A Catalog Manager removed the Rewards sub-category <strong>Sports</strong>.", categoryRow)
	assertOmits(t, r.HTML, "archived", parentRetiredLine, parentDeletedLine)

	r = removalEmail(t, CatalogRemovedEmail{Action: CatalogDeleted, Kind: "SHELF", Name: "Old", Terms: &ActivityTerms{Coins: 1, Approver: "LEAD"}})
	if r.Subject != "Rewards catalog item deleted: Old" {
		t.Errorf("subject = %q", r.Subject)
	}
	assertContains(t, r.HTML, "Rewards &middot; Catalog item deleted\n", "deleted the Rewards catalog item <strong>Old</strong>.", coinsRow, ">1 coin<")
	assertOmits(t, r.HTML, "SHELF", activityDeletedLine, parentDeletedLine)
}

// Every template file is loaded, under the name the outbox stores, and is in allTemplates, so the shared checks
// (TestEveryEmail, the escaping, the redirect) run on it.
func TestEveryTemplateFileIsLoaded(t *testing.T) {
	files, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	tested := map[string]bool{}
	for _, tc := range allTemplates {
		tested[tc.name] = true
	}
	for _, f := range files {
		name := strings.TrimSuffix(f.Name(), ".html")
		if name == "layout" {
			continue
		}
		if templates[name] == "" {
			t.Errorf("templates/%s is not loaded (loadTemplates)", f.Name())
		}
		if !tested[name] {
			t.Errorf("%s is not in allTemplates", name)
		}
	}
	if len(templates) != len(files)-1 {
		t.Errorf("%d templates loaded for %d files besides the layout", len(templates), len(files)-1)
	}
}

// TestEveryEmail checks what every template shares: the layout, the Rewards link, the contact line, no wallet
// balance, no unfilled placeholder.
func TestEveryEmail(t *testing.T) {
	for _, tc := range allTemplates {
		t.Run(tc.name, func(t *testing.T) {
			r := mustRender(t, tc.name, tc.payload)
			h := r.HTML
			if !strings.HasPrefix(h, "<!DOCTYPE") {
				t.Errorf("html starts with %.40q, want the doctype", h)
			}
			assertContains(t, h, wso2LogoURL, `href="https://one.example/rewards"`,
				"Something wrong? Contact", `href="mailto:peopleops@example.com"`)
			if strings.Contains(h, "<!-- [") {
				t.Error("an unfilled placeholder is left")
			}
			if strings.Contains(h, "Apache License") {
				t.Error("the source licence header leaked into the email")
			}
			if strings.Contains(strings.ToLower(h+r.Subject), "balance") || strings.Contains(h+r.Subject, "0x") {
				t.Error("an email must not mention a wallet balance or address")
			}
			if strings.Contains(h, "Swag") || strings.Contains(h, "<style") {
				t.Error("the email names the Swag Store or uses a style block (inline CSS only)")
			}
			if r.Subject == "" {
				t.Error("empty subject")
			}
		})
	}
}

// With no REWARDS_PEOPLE_OPS_EMAIL there is nobody to name, so the line is left out whole.
func TestRenderWithoutContactEmail(t *testing.T) {
	for _, tc := range allTemplates {
		r, err := Render(tc.name, []byte(tc.payload), Common{WebURL: "https://one.example"})
		if err != nil {
			t.Fatal(err)
		}
		assertOmits(t, r.HTML, "Something wrong?", "mailto:")
	}
}

func TestEmailTemplatesEscape(t *testing.T) {
	waiting, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: `RW-1"><script>`, EmployeeName: `Zoë <script>alert("x")</script>`,
		ActivityName: `Café "large" <img src=x onerror=alert(1)>`, Coins: 5, DateCompleted: "<i>2 Nov</i>",
		ApproverKind: "HOUSE_OR_PEOPLE_OPS", HouseName: "Maison <b>Zoë</b>"})
	rejected, _ := json.Marshal(ClaimDecisionEmail{ClaimNo: `RW-1"><script>`, FirstName: "Zoë <i>",
		ActivityName: `Café "large" <img src=x onerror=alert(1)>`, Coins: 5, Reason: `Café <script>alert("x")</script>`,
		DeciderName: "Zoë <b>"})
	paid, _ := json.Marshal(ClaimDecisionEmail{ClaimNo: `RW-1"><script>`, FirstName: "Zoë <i>",
		ActivityName: `Café "large" <img src=x onerror=alert(1)>`, Coins: 5, Wallet: ShortWallet("0xZoë<b>é")})
	failed, _ := json.Marshal(PaymentsFailedDigest{Items: []FailedPayment{{ClaimNo: `RW-1"><script>`, Coins: 5,
		FailureCode: `Café Zoë <script>alert("x")</script>`, FailedSince: time.Date(2027, 3, 4, 21, 30, 0, 0, time.UTC)}}})
	limit := 3
	changed, _ := json.Marshal(CatalogChangedEmail{Action: CatalogChanged, ActivityName: `Café "large" <img src=x onerror=alert(1)>`,
		CategoryName: `Zoë <script>alert("x")</script>`, SubcategoryName: "Maison <b>Zoë</b>", ChangedBy: "Zoë <i>",
		Before: &ActivityTerms{Coins: 5, Approver: `RW-1"><script>`}, After: ActivityTerms{Coins: 6, MaxPerYear: &limit, Approver: "LEAD"},
		ChangedAt: time.Date(2027, 3, 4, 21, 30, 0, 0, time.UTC)})
	removed, _ := json.Marshal(CatalogRemovedEmail{Action: CatalogDeleted, Kind: CatalogKindActivity,
		Name: `Café "large" <img src=x onerror=alert(1)>`, CategoryName: `Zoë <script>alert("x")</script>`,
		SubcategoryName: "Maison <b>Zoë</b>", ChangedBy: "Zoë <i>", Terms: &ActivityTerms{Coins: 5, Approver: `RW-1"><script>`},
		ChangedAt: time.Date(2027, 3, 4, 21, 30, 0, 0, time.UTC)})
	deleted, _ := json.Marshal(EvidenceDeletedEmail{ClaimNo: `RW-1"><script>`, FirstName: "Zoë <i>",
		ActivityName: `Café "large" <img src=x onerror=alert(1)>`, Status: "WITHDRAWN", Days: 30})
	for name, p := range map[string][]byte{TemplateClaimWaiting: waiting, TemplateClaimRejected: rejected,
		TemplateClaimPaid: paid, TemplatePaymentsFailed: failed, TemplateCatalogChanged: changed, TemplateCatalogRemoved: removed,
		TemplateEvidenceDeleted: deleted} {
		t.Run(name, func(t *testing.T) {
			r, err := Render(name, p, testCommon)
			if err != nil {
				t.Fatal(err)
			}
			h := r.HTML
			assertOmits(t, h, "<script>", "<img src=x", `"large"`, `RW-1"`, "Café", "Zoë", "<i>", "<b>Zoë")
			assertContains(t, h, "&lt;script&gt;", "Caf&#233;", "Zo&#235;")
			for i := 0; i < len(h); i++ {
				if h[i] > 127 {
					t.Fatalf("html has a non-ASCII byte at %d: %q", i, h[max(0, i-20):min(len(h), i+20)])
				}
			}
		})
	}

	// A link built from a claim number stays one attribute.
	r, _ := Render(TemplateClaimWaiting, waiting, testCommon)
	assertContains(t, r.HTML, `href="https://one.example/people-ops/rewards/approvals/RW-1%22%3E%3Cscript%3E"`)
	r, _ = Render(TemplateClaimRejected, rejected, testCommon)
	assertContains(t, r.HTML, `href="https://one.example/rewards/claims/RW-1%22%3E%3Cscript%3E"`)
	r, _ = Render(TemplateClaimPaid, paid, testCommon)
	assertContains(t, r.HTML, `href="https://one.example/rewards/claims/RW-1%22%3E%3Cscript%3E"`)
	r, _ = Render(TemplateEvidenceDeleted, deleted, testCommon)
	assertContains(t, r.HTML, `href="https://one.example/rewards/claims/RW-1%22%3E%3Cscript%3E"`)
}

// A value that holds a placeholder is shown as it is, not filled in a second time.
func TestRenderDoesNotExpandPlaceholdersInValues(t *testing.T) {
	payload, _ := json.Marshal(ClaimWaitingEmail{ClaimNo: "RW-0012", EmployeeName: "<!-- [CLAIM_NO] -->", ActivityName: "Talk"})
	r := mustRender(t, TemplateClaimWaiting, string(payload))
	assertContains(t, r.HTML, "&lt;!-- [CLAIM_NO] --&gt;")
}

func TestRenderSubjectHasNoLineBreaks(t *testing.T) {
	for _, name := range []string{TemplateClaimWaiting, TemplateClaimRejected, TemplateClaimPaid, TemplateCatalogChanged,
		TemplateCatalogRemoved, TemplateEvidenceDeleted} {
		payload, _ := json.Marshal(map[string]string{"claimNo": "RW-0012\r\nBcc: someone@example.com",
			"activityName": "Talk\r\nBcc: someone@example.com", "name": "Talk\r\nBcc: someone@example.com"})
		r, err := Render(name, payload, testCommon)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsAny(r.Subject, "\r\n") {
			t.Errorf("%s: subject = %q, want no line breaks", name, r.Subject)
		}
	}
}

func TestRenderUnknownTemplate(t *testing.T) {
	for _, name := range []string{"nope", "", "claim_approved"} {
		if _, err := Render(name, []byte(`{}`), testCommon); err == nil {
			t.Errorf("template %q: want error", name)
		}
	}
}

func TestRenderBadPayload(t *testing.T) {
	for _, tc := range allTemplates {
		if _, err := Render(tc.name, []byte(`{not json`), testCommon); err == nil {
			t.Errorf("%s: bad JSON: want error", tc.name)
		}
		wrongType := `{"claimNo": 12}`
		switch tc.name {
		case TemplatePaymentsFailed:
			wrongType = `{"items": [{"claimNo": 12}]}`
		case TemplateCatalogChanged:
			wrongType = `{"activityName": 12}`
		case TemplateCatalogRemoved:
			wrongType = `{"name": 12}`
		}
		if _, err := Render(tc.name, []byte(wrongType), testCommon); err == nil {
			t.Errorf("%s: a number for a text field: want error", tc.name)
		}
	}
}

func TestClaimPaths(t *testing.T) {
	if got := ApproverClaimPath("RW-0012"); got != "/people-ops/rewards/approvals/RW-0012" {
		t.Errorf("ApproverClaimPath = %q", got)
	}
	if got := EmployeeClaimPath("RW-0012"); got != "/rewards/claims/RW-0012" {
		t.Errorf("EmployeeClaimPath = %q", got)
	}
	if PaymentsPath != "/people-ops/rewards/payments" {
		t.Errorf("PaymentsPath = %q", PaymentsPath)
	}
}

func TestShortWallet(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0xab…8f3a", "…8F3A"},
		{"0xAb5C0000000000000000000000000000000000d9", "…00D9"},
		{"abcd", "…ABCD"},
		{"abc", "…ABC"},
		{"", "…"},
		{"0xéééé1", "…ÉÉÉ1"}, // the last four characters, not bytes
	} {
		if got := ShortWallet(tc.in); got != tc.want {
			t.Errorf("ShortWallet(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
