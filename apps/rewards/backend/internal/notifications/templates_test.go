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
	assertContains(t, r.HTML, `href="`+approverLink+`"`, "Sam Perera", "RW-0012", "External certification",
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
	assertContains(t, r.HTML, `href="`+employeeLink+`"`, "Hi Sam,", "RW-0012", "External certification", "150 coins",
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
	assertContains(t, r.HTML, `href="`+employeeLink+`"`, "Hi Sam,", "RW-0012", "External certification",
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
	assertContains(t, r.HTML, `href="`+paymentsLink+`"`, "2 Rewards payments have been failing for over a day.",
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
	deleted, _ := json.Marshal(EvidenceDeletedEmail{ClaimNo: `RW-1"><script>`, FirstName: "Zoë <i>",
		ActivityName: `Café "large" <img src=x onerror=alert(1)>`, Status: "WITHDRAWN", Days: 30})
	for name, p := range map[string][]byte{TemplateClaimWaiting: waiting, TemplateClaimRejected: rejected,
		TemplateClaimPaid: paid, TemplatePaymentsFailed: failed, TemplateEvidenceDeleted: deleted} {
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
	for _, name := range []string{TemplateClaimWaiting, TemplateClaimRejected, TemplateClaimPaid, TemplateEvidenceDeleted} {
		payload, _ := json.Marshal(map[string]string{"claimNo": "RW-0012\r\nBcc: someone@example.com"})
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
		if tc.name == TemplatePaymentsFailed {
			wrongType = `{"items": [{"claimNo": 12}]}`
		}
		if _, err := Render(tc.name, []byte(wrongType), testCommon); err == nil {
			t.Errorf("%s: a number for claimNo: want error", tc.name)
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
