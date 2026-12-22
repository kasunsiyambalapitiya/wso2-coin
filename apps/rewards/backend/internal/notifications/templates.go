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
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Template names, as stored in the outbox's template column.
const (
	TemplateClaimWaiting    = "claim_waiting"
	TemplateClaimRejected   = "claim_rejected"
	TemplateClaimPaid       = "claim_paid"
	TemplatePaymentsFailed  = "payments_failed"
	TemplateCatalogChanged  = "catalog_changed"
	TemplateCatalogRemoved  = "catalog_removed"
	TemplateEvidenceDeleted = "evidence_deleted"
)

// Common is what every email needs besides its payload.
type Common struct {
	WebURL       string // REWARDS_WEB_URL, e.g. https://one.example; links are WebURL + a path
	ContactEmail string // REWARDS_PEOPLE_OPS_EMAIL, shown under "Something wrong?"; "" leaves that line out
}

// ClaimWaitingEmail is the payload of claim_waiting, sent to the approver. It names the claim and the
// employee and nothing of the evidence: no note, link or file. DateCompleted is shown as it is, so the sender
// formats it as "2 Jan 2006" (UTC). ApproverKind is the kind the claim recorded (LEAD, ORGANIZER, PEOPLE_OPS
// or HOUSE_OR_PEOPLE_OPS); HouseName is set for a House claim when HR gave the House a name.
type ClaimWaitingEmail struct {
	ClaimNo       string `json:"claimNo"`
	EmployeeName  string `json:"employeeName"`
	ActivityName  string `json:"activityName"`
	Coins         int    `json:"coins"`
	DateCompleted string `json:"dateCompleted"`
	ApproverKind  string `json:"approverKind"`
	HouseName     string `json:"houseName"`
}

// ClaimDecisionEmail is the payload of the emails to the employee about a decision. claim_rejected shows the
// reason and the decider. Wallet is for the payment email and is what that email shows of the wallet, ShortWallet of
// its address (an ellipsis and the last four characters), never the address: the outbox keeps a payload for 30 days, and
// a payload holds what the template needs and no wallet. "" leaves the wallet unnamed.
type ClaimDecisionEmail struct {
	ClaimNo      string `json:"claimNo"`
	FirstName    string `json:"firstName"`
	ActivityName string `json:"activityName"`
	Coins        int    `json:"coins"`
	Reason       string `json:"reason"`
	DeciderName  string `json:"deciderName"`
	Wallet       string `json:"wallet"`
}

// EvidenceDeletedEmail is the payload of evidence_deleted, sent to the employee, with People Operations in CC, when
// the retention job has deleted the evidence files of their approved, rejected or withdrawn claim. Status is the
// claim's state (APPROVED, REJECTED or WITHDRAWN), which picks the wording; Days is how long after the claim reached
// it the files were kept (REWARDS_EVIDENCE_RETENTION_DAYS when it was queued). It names no file: no name, type or size.
type EvidenceDeletedEmail struct {
	ClaimNo      string `json:"claimNo"`
	FirstName    string `json:"firstName"`
	ActivityName string `json:"activityName"`
	Status       string `json:"status"`
	Days         int    `json:"days"`
}

// FailedPayment is one line of the failed-payments digest: the claim, its coins, the failure code of its last
// attempt and when its current run of failures began. It holds no name, address or wallet.
type FailedPayment struct {
	ClaimNo     string    `json:"claimNo"`
	Coins       int       `json:"coins"`
	FailureCode string    `json:"failureCode"`
	FailedSince time.Time `json:"failedSince"`
}

// PaymentsFailedDigest is the payload of payments_failed, sent to People Operations once a day while payments have
// been failing for over a day.
type PaymentsFailedDigest struct {
	Items []FailedPayment `json:"items"`
}

// The actions a catalog_changed email reports (CatalogChangedEmail.Action).
const (
	CatalogCreated = "created"
	CatalogChanged = "changed"
)

// ActivityTerms are the fields of an activity that decide what a claim pays, how often it can be claimed and who
// approves it, the ones a catalog_changed email reports and a catalog_removed email shows for an activity. MaxPerYear
// is the yearly limit, nil for none. Hackathon is the hackathon switch: it puts the activity in the hackathon group,
// where a claim counts once per hackathon name, so switching it changes what can be claimed as a limit does. Approver
// is the activity's kind as the catalog stores it (catalog.Approver*), which the email puts in words.
type ActivityTerms struct {
	Coins      int    `json:"coins"`
	MaxPerYear *int   `json:"maxPerYear"`
	Hackathon  bool   `json:"hackathon"`
	Approver   string `json:"approver"`
}

// Equal reports whether t and u have the same coins, yearly limit, hackathon switch and approver. The repository
// queues a catalog_changed email for an edit only when they differ, and the email shows the ones that do.
func (t ActivityTerms) Equal(u ActivityTerms) bool {
	return t.Coins == u.Coins && sameLimit(t.MaxPerYear, u.MaxPerYear) && t.Hackathon == u.Hackathon && t.Approver == u.Approver
}

// sameLimit reports whether two yearly limits are the same: both none, or both the same number.
func sameLimit(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// CatalogChangedEmail is the payload of catalog_changed, sent to People Operations when a Catalog Manager creates an
// activity or changes its coins, yearly limit, hackathon switch or approver: a security review asked for a check by someone other than
// the Catalog Managers, the only ones who can read the catalog history, on a change that moves money or decides who
// approves. Action is CatalogCreated or CatalogChanged. Before is the terms before an edit, nil for a create; After
// is the terms the write left. The names are the activity's after the write, and its category's and sub-category's.
// ChangedBy is who made the write, their name or, when the token gave none, their email; ChangedAt is the time of the
// write's audit row. It carries nothing of a claim or of evidence.
type CatalogChangedEmail struct {
	Action          string         `json:"action"`
	ActivityName    string         `json:"activityName"`
	CategoryName    string         `json:"categoryName"`
	SubcategoryName string         `json:"subcategoryName"`
	Before          *ActivityTerms `json:"before,omitempty"`
	After           ActivityTerms  `json:"after"`
	ChangedBy       string         `json:"changedBy"`
	ChangedAt       time.Time      `json:"changedAt"`
}

// The actions a catalog_removed email reports (CatalogRemovedEmail.Action).
const (
	CatalogRetired = "retired"
	CatalogDeleted = "deleted"
)

// The kinds of item a catalog_removed email names (CatalogRemovedEmail.Kind).
const (
	CatalogKindCategory    = "category"
	CatalogKindSubcategory = "subcategory"
	CatalogKindActivity    = "activity"
)

// CatalogRemovedEmail is the payload of catalog_removed, sent to People Operations when a Catalog Manager retires or
// deletes a category, a sub-category or an activity: the same check as catalog_changed, by someone who is not a Catalog
// Manager, on a write that takes something off the claim form or out of the catalog. It is a template of its own, not
// an action of catalog_changed, so a binary that does not know it (one rolled back to an earlier release) fails the row
// as an unknown template instead of showing it as an activity created. Action is CatalogRetired or CatalogDeleted and
// Kind is CatalogKindCategory, CatalogKindSubcategory or CatalogKindActivity. Name is the item's; CategoryName is its
// category's, for a sub-category or an activity, and SubcategoryName its sub-category's, for an activity. Terms are an
// activity's coins, yearly limit, hackathon switch and approver as the row stood, nil for a category or a sub-category.
// ChangedBy and ChangedAt are as in CatalogChangedEmail. It carries nothing of a claim or of evidence.
type CatalogRemovedEmail struct {
	Action          string         `json:"action"`
	Kind            string         `json:"kind"`
	Name            string         `json:"name"`
	CategoryName    string         `json:"categoryName,omitempty"`
	SubcategoryName string         `json:"subcategoryName,omitempty"`
	Terms           *ActivityTerms `json:"terms,omitempty"`
	ChangedBy       string         `json:"changedBy"`
	ChangedAt       time.Time      `json:"changedAt"`
}

// PaymentsPath is where People Operations works the payments in One WSO2 (plan's call 15).
const PaymentsPath = "/people-ops/rewards/payments"

// maxDigestRows is how many payments the digest lists; the rest are counted. Payouts are low volume, so a digest
// this long means the treasury or transaction-service has been down for a day, and the page has the whole list.
const maxDigestRows = 50

// ApproverClaimPath is where an approver reviews a claim in One WSO2 (plan's call 15).
func ApproverClaimPath(claimNo string) string { return "/people-ops/rewards/approvals/" + claimNo }

// EmployeeClaimPath is where an employee reads their own claim in One WSO2.
func EmployeeClaimPath(claimNo string) string { return "/rewards/claims/" + claimNo }

// ShortWallet is how an email names a wallet: an ellipsis and the last four characters, upper-cased.
func ShortWallet(addr string) string {
	r := []rune(addr)
	return "…" + strings.ToUpper(string(r[max(0, len(r)-4):]))
}

// Rendered is a filled-in email.
type Rendered struct{ Subject, HTML string }

// Render decodes payload (JSON of the template's payload type) and fills the
// template. An unknown template or bad JSON is an error.
func Render(template string, payload []byte, common Common) (Rendered, error) {
	switch template {
	case TemplateClaimWaiting:
		var d ClaimWaitingEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderClaimWaitingEmail(d, common), nil
	case TemplateClaimRejected:
		var d ClaimDecisionEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderClaimRejectedEmail(d, common), nil
	case TemplateClaimPaid:
		var d ClaimDecisionEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderClaimPaidEmail(d, common), nil
	case TemplatePaymentsFailed:
		var d PaymentsFailedDigest
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderPaymentsFailedEmail(d, common), nil
	case TemplateCatalogChanged:
		var d CatalogChangedEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderCatalogChangedEmail(d, common), nil
	case TemplateCatalogRemoved:
		var d CatalogRemovedEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderCatalogRemovedEmail(d, common), nil
	case TemplateEvidenceDeleted:
		var d EvidenceDeletedEmail
		if err := decodePayload(template, payload, &d); err != nil {
			return Rendered{}, err
		}
		return RenderEvidenceDeletedEmail(d, common), nil
	default:
		return Rendered{}, fmt.Errorf("notifications: unknown template %q", template)
	}
}

func decodePayload(template string, payload []byte, v any) error {
	if err := json.Unmarshal(payload, v); err != nil {
		return fmt.Errorf("notifications: decode %s payload: %w", template, err)
	}
	return nil
}

// RenderClaimWaitingEmail tells the approver a claim waits for a decision and links to it.
func RenderClaimWaitingEmail(d ClaimWaitingEmail, c Common) Rendered {
	return fill(TemplateClaimWaiting, c, page{
		subject:   "Rewards claim " + d.ClaimNo + " is waiting for your decision",
		heading:   "Claim waiting",
		link:      c.link(ApproverClaimPath(url.PathEscape(d.ClaimNo))),
		linkLabel: "Review the claim",
		text: []string{
			"<!-- [EMPLOYEE_NAME] -->", cmp.Or(d.EmployeeName, "An employee"),
			"<!-- [CLAIM_NO] -->", d.ClaimNo,
		},
		html: []string{
			"<!-- [DETAILS] -->", detailsTable([][2]string{
				{"Activity", d.ActivityName},
				{"Coins", coinsText(d.Coins)},
				{"Completed", d.DateCompleted},
			}),
			"<!-- [WHY] -->", approverReason(d),
		},
	})
}

// RenderClaimRejectedEmail tells the employee the claim was rejected and why.
func RenderClaimRejectedEmail(d ClaimDecisionEmail, c Common) Rendered {
	decidedBy := ""
	if d.DeciderName != "" {
		decidedBy = " by " + d.DeciderName
	}
	return fill(TemplateClaimRejected, c, page{
		subject:   "Your Rewards claim " + d.ClaimNo + " was rejected",
		heading:   "Claim rejected",
		link:      c.link(EmployeeClaimPath(url.PathEscape(d.ClaimNo))),
		linkLabel: "View your claim",
		text: []string{
			"<!-- [CLAIM_NO] -->", d.ClaimNo,
			"<!-- [ACTIVITY] -->", d.ActivityName,
			"<!-- [COINS] -->", coinsText(d.Coins),
			"<!-- [DECIDED_BY] -->", decidedBy,
		},
		html: []string{
			"<!-- [GREETING] -->", greeting(d.FirstName),
			"<!-- [REASON] -->", reasonBox(d.Reason),
		},
	})
}

// RenderClaimPaidEmail tells the employee their coins were paid, naming the wallet by its last four characters (the
// payload's Wallet, already shortened).
func RenderClaimPaidEmail(d ClaimDecisionEmail, c Common) Rendered {
	wallet := "your wallet"
	if d.Wallet != "" {
		wallet += " " + d.Wallet
	}
	return fill(TemplateClaimPaid, c, page{
		subject:   "Your Rewards claim " + d.ClaimNo + " was paid",
		heading:   "Claim paid",
		link:      c.link(EmployeeClaimPath(url.PathEscape(d.ClaimNo))),
		linkLabel: "View your claim",
		text: []string{
			"<!-- [CLAIM_NO] -->", d.ClaimNo,
			"<!-- [ACTIVITY] -->", d.ActivityName,
			"<!-- [COINS] -->", coinsText(d.Coins),
			"<!-- [WALLET] -->", wallet,
		},
		html: []string{"<!-- [GREETING] -->", greeting(d.FirstName)},
	})
}

// RenderEvidenceDeletedEmail tells the employee that, for privacy, the evidence files of their claim were deleted after
// the retention period, which ends that many days after the claim was approved, rejected or withdrawn, and that the
// claim (and, for an approved one, its coins) is not affected; it links to the claim. It does not say the files went on
// the day the period ended: on the first run after the deploy, or after the setting is shortened, a claim's files go
// later than that. With no days, or a state it does not know, it says only that they went after the retention period.
func RenderEvidenceDeletedEmail(d EvidenceDeletedEmail, c Common) Rendered {
	activity := ""
	if d.ActivityName != "" {
		activity = " (" + d.ActivityName + ")"
	}
	when := " after the retention period"
	if after := retentionStart(d.Status); after != "" && d.Days > 0 {
		when += ", which ends " + daysText(d.Days) + " " + after
	}
	affected := "Your claim is not affected."
	if d.Status == "APPROVED" {
		affected = "Your claim and its coins are not affected."
	}
	return fill(TemplateEvidenceDeleted, c, page{
		subject:   "The evidence files of your Rewards claim " + d.ClaimNo + " were deleted",
		heading:   "Evidence files deleted",
		link:      c.link(EmployeeClaimPath(url.PathEscape(d.ClaimNo))),
		linkLabel: "View your claim",
		text: []string{
			"<!-- [CLAIM_NO] -->", d.ClaimNo,
			"<!-- [ACTIVITY] -->", activity,
			"<!-- [WHEN] -->", when,
			"<!-- [AFFECTED] -->", affected,
		},
		html: []string{"<!-- [GREETING] -->", greeting(d.FirstName)},
	})
}

// retentionStart is what the evidence_deleted email counts the retention from, by the claim's state: "after it was
// approved", "after it was rejected" or "after you withdrew it", and "" for a state it does not know.
func retentionStart(status string) string {
	switch status {
	case "APPROVED":
		return "after it was approved"
	case "REJECTED":
		return "after it was rejected"
	case "WITHDRAWN":
		return "after you withdrew it"
	}
	return ""
}

// RenderPaymentsFailedEmail tells People Operations which payments have been failing for over a day, as a table of
// the first maxDigestRows, and links to the payments page.
func RenderPaymentsFailedEmail(d PaymentsFailedDigest, c Common) Rendered {
	var count string
	switch n := len(d.Items); n {
	case 0:
		count = "No Rewards payments are failing."
	case 1:
		count = "1 Rewards payment has been failing for over a day."
	default:
		count = strconv.Itoa(n) + " Rewards payments have been failing for over a day."
	}
	return fill(TemplatePaymentsFailed, c, page{
		subject:   strings.TrimSuffix(count, "."),
		heading:   "Payments failing",
		link:      c.link(PaymentsPath),
		linkLabel: "Open the payments page",
		text:      []string{"<!-- [COUNT] -->", count},
		html:      []string{"<!-- [ITEMS] -->", failedTable(d.Items)},
	})
}

// RenderCatalogChangedEmail tells People Operations that an activity was created, with its coins, yearly limit,
// hackathon switch and approver, or that one or more of those changed, each as before and after (a field that did not change is left
// out). It has no button: the catalog's page and its history need the Catalog Manager permission, so a link would
// only lead People Operations to a refusal. The last line says where the change is recorded instead.
func RenderCatalogChangedEmail(d CatalogChangedEmail, c Common) Rendered {
	action, heading := "changed", "Activity changed"
	if d.created() {
		action, heading = "created", "Activity created"
	}
	at := ""
	if !d.ChangedAt.IsZero() {
		at = " on " + utcText(d.ChangedAt)
	}
	return fill(TemplateCatalogChanged, c, page{
		subject: "Rewards activity " + action + ": " + d.ActivityName,
		heading: heading,
		text: []string{
			"<!-- [CHANGED_BY] -->", cmp.Or(d.ChangedBy, "A Catalog Manager"),
			"<!-- [ACTION] -->", action,
			"<!-- [ACTIVITY] -->", d.ActivityName,
			"<!-- [CHANGED_AT] -->", at,
		},
		html: []string{"<!-- [DETAILS] -->", detailsTable(termRows(d))},
	})
}

// created reports whether the email is about a new activity. An edit's payload always has its terms before; one
// without them can only be shown as a create, with each value.
func (d CatalogChangedEmail) created() bool { return d.Action == CatalogCreated || d.Before == nil }

// termRows are the rows of a catalog_changed email: where the activity sits, then its terms. A create (no Before)
// shows each term's value; an edit shows "before → after" for each term that changed and leaves out the others.
func termRows(d CatalogChangedEmail) [][2]string {
	rows := [][2]string{{"Category", d.CategoryName}, {"Sub-category", d.SubcategoryName}}
	a := d.After
	if d.created() {
		return append(rows, termValues(a)...)
	}
	b := *d.Before
	if b.Coins != a.Coins {
		rows = append(rows, [2]string{"Coins", coinsText(b.Coins) + " → " + coinsText(a.Coins)})
	}
	if !sameLimit(b.MaxPerYear, a.MaxPerYear) {
		rows = append(rows, [2]string{"Yearly limit", yearlyLimitText(b.MaxPerYear) + " → " + yearlyLimitText(a.MaxPerYear)})
	}
	if b.Hackathon != a.Hackathon {
		rows = append(rows, [2]string{"Hackathon", yesNo(b.Hackathon) + " → " + yesNo(a.Hackathon)})
	}
	if b.Approver != a.Approver {
		rows = append(rows, [2]string{"Approver", approverText(b.Approver) + " → " + approverText(a.Approver)})
	}
	return rows
}

// termValues are an activity's four terms as rows, each with its value.
func termValues(t ActivityTerms) [][2]string {
	return [][2]string{
		{"Coins", coinsText(t.Coins)},
		{"Yearly limit", yearlyLimitText(t.MaxPerYear)},
		{"Hackathon", yesNo(t.Hackathon)},
		{"Approver", approverText(t.Approver)},
	}
}

// RenderCatalogRemovedEmail tells People Operations that a category, a sub-category or an activity was retired or
// deleted, what that means for the claim form and the claims (removalEffect), where the item sat and, for an activity,
// its terms as they stood. Like catalog_changed it has no button, as the catalog's pages need the Catalog Manager
// permission, and its last line says where the change is recorded instead.
func RenderCatalogRemovedEmail(d CatalogRemovedEmail, c Common) Rendered {
	kind, action := removedKind(d.Kind), removedAction(d.Action)
	at := ""
	if !d.ChangedAt.IsZero() {
		at = " on " + utcText(d.ChangedAt)
	}
	rows := [][2]string{{"Category", d.CategoryName}, {"Sub-category", d.SubcategoryName}}
	if d.Terms != nil {
		rows = append(rows, termValues(*d.Terms)...)
	}
	return fill(TemplateCatalogRemoved, c, page{
		subject: "Rewards " + kind + " " + action + ": " + d.Name,
		heading: strings.ToUpper(kind[:1]) + kind[1:] + " " + action,
		text: []string{
			"<!-- [CHANGED_BY] -->", cmp.Or(d.ChangedBy, "A Catalog Manager"),
			"<!-- [ACTION] -->", action,
			"<!-- [KIND] -->", kind,
			"<!-- [NAME] -->", d.Name,
			"<!-- [CHANGED_AT] -->", at,
		},
		html: []string{
			"<!-- [EFFECT] -->", paragraph(removalEffect(d)),
			"<!-- [DETAILS] -->", detailsTable(rows),
		},
	})
}

// removedKind is the item of a catalog_removed email in words: "category", "sub-category" or "activity", and "catalog
// item" for a kind it does not know. Each starts with an ASCII letter, which the heading capitalises.
func removedKind(kind string) string {
	switch kind {
	case CatalogKindCategory:
		return "category"
	case CatalogKindSubcategory:
		return "sub-category"
	case CatalogKindActivity:
		return "activity"
	}
	return "catalog item"
}

// removedAction is what was done in words: "retired" or "deleted", and for an action it does not know "removed", which
// every change this template reports is.
func removedAction(action string) string {
	switch action {
	case CatalogRetired, CatalogDeleted:
		return action
	}
	return "removed"
}

// removalEffect is the line of a catalog_removed email on what the change means, each true by the catalog's rules. A
// retire takes an activity off the claim form, and claims already sent for it keep it and stay decidable. A category or
// sub-category with an active child cannot be retired, and the claim form shows none with no active activity
// (ListCatalogRows), so one that is retired was already off the form; nothing under it can be restored or made until it
// is restored itself. A delete is refused for an activity a claim used and for a category or sub-category with anything
// under it, retired or not. "" for an action or a kind it does not know.
func removalEffect(d CatalogRemovedEmail) string {
	parent := d.Kind == CatalogKindCategory || d.Kind == CatalogKindSubcategory
	switch {
	case d.Action == CatalogRetired && d.Kind == CatalogKindActivity:
		return "It is no longer on the claim form. Claims already sent for it are not affected: waiting ones can still be approved or rejected."
	case d.Action == CatalogDeleted && d.Kind == CatalogKindActivity:
		return "No claim had used it, so no claim is affected."
	case d.Action == CatalogRetired && parent:
		return "Nothing under it was still active, so it was already off the claim form; it stays off until it is restored."
	case d.Action == CatalogDeleted && parent:
		return "It had nothing under it, so no activity or claim is affected."
	}
	return ""
}

// yearlyLimitText is a yearly limit in the catalog's words (the webapp's limitLabel without the limit wording): "No
// yearly limit", "Once a year", "Up to twice a year", "Up to 5 times a year".
func yearlyLimitText(n *int) string {
	switch {
	case n == nil:
		return "No yearly limit"
	case *n == 1:
		return "Once a year"
	case *n == 2:
		return "Up to twice a year"
	default:
		return "Up to " + strconv.Itoa(*n) + " times a year"
	}
}

// yesNo is the hackathon switch in words: "Yes" when the activity is in the hackathon group (a claim counts once per
// hackathon name), "No" when it is not.
func yesNo(on bool) string {
	if on {
		return "Yes"
	}
	return "No"
}

// approverText is an activity's approver kind in words, as the catalog manager's form names it. AUTOMATIC is never
// written through the catalog, so it should not reach here; it and a kind this list does not know are shown as
// stored, so a change to the approver is never left blank.
func approverText(kind string) string {
	switch kind {
	case "LEAD":
		return "Lead"
	case "PEOPLE_OPS":
		return "People Operations"
	case "HOUSE_OR_PEOPLE_OPS":
		return "House organizer or People Operations"
	case "ORGANIZER":
		return "Organizer"
	case "ORGANIZER_OR_PEOPLE_OPS":
		return "Organizer or People Operations"
	default:
		return kind
	}
}

// page is one email's values. text values are plain and escaped by fill; html
// values are markup already built from escaped values. An email with no link has
// no button.
type page struct {
	subject, heading, link, linkLabel string
	text, html                        []string
}

func fill(name string, c Common, p page) Rendered {
	subject := strings.Join(strings.Fields(p.subject), " ") // no line breaks in a header
	pairs := []string{
		"<!-- [SUBJECT] -->", escapeHTML(subject),
		"<!-- [HEADING] -->", escapeHTML(p.heading),
		"<!-- [BUTTON] -->", button(p.link, p.linkLabel),
		"<!-- [HOME_URL] -->", escapeHTML(c.link("/rewards")),
		"<!-- [CONTACT_LINE] -->", contactLine(c.ContactEmail),
		"<!-- [YEAR] -->", strconv.Itoa(time.Now().UTC().Year()),
	}
	for i := 0; i+1 < len(p.text); i += 2 {
		pairs = append(pairs, p.text[i], escapeHTML(p.text[i+1]))
	}
	pairs = append(pairs, p.html...)
	return Rendered{Subject: subject, HTML: strings.NewReplacer(pairs...).Replace(templates[name])}
}

func (c Common) link(path string) string { return strings.TrimRight(c.WebURL, "/") + path }

const (
	paraStyle  = `margin:0 0 16px;`
	mutedStyle = `color:#8a8f98; font-size:12px;`
	// boxStyle is the shaded box the details table and the reason share.
	boxStyle = `margin:0 0 20px; background-color:#fff7f0; border:1px solid #ffd9bf; font-size:14px; line-height:20px;`
)

// button is the orange button under an email's content that opens link, or nothing when there is no link.
func button(link, label string) string {
	if link == "" {
		return ""
	}
	return `<table border="0" cellpadding="0" cellspacing="0" style="margin:28px 0 0;"><tr>` +
		`<td align="center" bgcolor="#ff7300" style="background-color:#ff7300; border-radius:4px;">` +
		`<a href="` + escapeHTML(link) + `" style="display:inline-block; padding:12px 24px; color:#ffffff; font-family:Arial, Helvetica, sans-serif; font-size:15px; font-weight:bold; text-decoration:none;">` +
		escapeHTML(label) + `</a></td></tr></table>`
}

// contactLine is the "Something wrong?" line under the button, or nothing when no address is given. It mirrors the
// contact paragraph of the Swag Store's layout, so both apps' emails end alike. Production names one address
// (REWARDS_PEOPLE_OPS_EMAIL); the debug redirect names the debug addresses (pointContactAt), as one link and a list.
func contactLine(emails ...string) string {
	if len(emails) == 0 || (len(emails) == 1 && emails[0] == "") {
		return ""
	}
	return `<p style="margin:32px 0 0; padding-top:16px; border-top:1px solid #e8eaed; color:#8a8f98; font-size:13px; line-height:19px;">` +
		`Something wrong? Contact <a href="mailto:` + escapeHTML(strings.Join(emails, ",")) + `" style="color:#ff7300;">` +
		escapeHTML(strings.Join(emails, ", ")) + `</a>.</p>`
}

// contactLineRE finds the paragraph contactLine writes. The redirect's test renders real emails through it, so a
// change to the line that it no longer matches fails there.
var contactLineRE = regexp.MustCompile(`<p [^>]*>Something wrong\? Contact .*?</p>`)

// pointContactAt replaces the contact line of an email body, when it has one, by a line naming addrs. A body with no
// contact line is returned as it is.
func pointContactAt(htmlBody string, addrs []string) string {
	return contactLineRE.ReplaceAllStringFunc(htmlBody, func(string) string { return contactLine(addrs...) })
}

// greeting is "Hi Sam," or, with no first name, "Hi,".
func greeting(firstName string) string {
	name := strings.TrimSpace(firstName)
	if name != "" {
		name = " " + name
	}
	return `<p style="` + paraStyle + `">` + escapeHTML("Hi"+name+",") + `</p>`
}

// paragraph is s as a paragraph of an email's content, or nothing for "".
func paragraph(s string) string {
	if s == "" {
		return ""
	}
	return `<p style="` + paraStyle + `">` + escapeHTML(s) + `</p>`
}

// approverReason is the line that says why this approver got the claim, from the kind the claim recorded.
// A kind it does not know gets no line.
func approverReason(d ClaimWaitingEmail) string {
	var s string
	switch d.ApproverKind {
	case "LEAD":
		s = "You are getting this because you are the employee's lead."
	case "ORGANIZER":
		s = "You are getting this because the employee named you as the organizer."
	case "HOUSE_OR_PEOPLE_OPS":
		s = "It is a House claim."
		if d.HouseName != "" {
			s = "It is a House claim (" + d.HouseName + ")."
		}
	case "PEOPLE_OPS":
		s = "People Operations decides this claim."
	default:
		return ""
	}
	return paragraph(s)
}

// detailsTable is a box of label and value rows. A row with no value is left out, and with no row left there is no box.
func detailsTable(rows [][2]string) string {
	if !slices.ContainsFunc(rows, func(row [2]string) bool { return row[1] != "" }) {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<table border="0" cellpadding="0" cellspacing="0" width="100%" style="` + boxStyle + `">`)
	for _, row := range rows {
		if row[1] == "" {
			continue
		}
		fmt.Fprintf(&b, `<tr><td style="padding:8px 14px; width:110px; color:#8a8f98; vertical-align:top;">%s</td><td style="padding:8px 14px; font-weight:bold;">%s</td></tr>`,
			row[0], escapeHTML(row[1]))
	}
	b.WriteString(`</table>`)
	return b.String()
}

// failedTable is a table of failing payments, one row each, the first maxDigestRows of them and a line for the
// rest. A failure code is shown as words ("insufficient funds"); nothing in a row names a person or a wallet.
func failedTable(items []FailedPayment) string {
	if len(items) == 0 {
		return ""
	}
	const cell = `padding:8px 14px; vertical-align:top;`
	var b strings.Builder
	b.WriteString(`<table border="0" cellpadding="0" cellspacing="0" width="100%" style="` + boxStyle + `">`)
	b.WriteString(`<tr style="` + mutedStyle + `"><td style="` + cell + `">Claim</td><td style="` + cell + `">Coins</td>` +
		`<td style="` + cell + `">Reason</td><td style="` + cell + `">Failing since</td></tr>`)
	for _, it := range items[:min(len(items), maxDigestRows)] {
		since := utcText(it.FailedSince)
		fmt.Fprintf(&b, `<tr><td style="%[1]s font-weight:bold;">%[2]s</td><td style="%[1]s">%[3]s</td><td style="%[1]s">%[4]s</td><td style="%[1]s">%[5]s</td></tr>`,
			cell, escapeHTML(it.ClaimNo), escapeHTML(coinsText(it.Coins)),
			escapeHTML(strings.ReplaceAll(it.FailureCode, "_", " ")), escapeHTML(since))
	}
	b.WriteString(`</table>`)
	if more := len(items) - maxDigestRows; more > 0 {
		b.WriteString(`<p style="` + paraStyle + `">` + escapeHTML("and "+strconv.Itoa(more)+" more are on the payments page.") + `</p>`)
	}
	return b.String()
}

// reasonBox shows the decider's reason with its line breaks, or nothing when there is none.
func reasonBox(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return ""
	}
	text := strings.ReplaceAll(strings.ReplaceAll(reason, "\r\n", "\n"), "\r", "\n")
	return `<table border="0" cellpadding="0" cellspacing="0" width="100%" style="` + boxStyle + `">` +
		`<tr><td style="padding:12px 14px;"><span style="` + mutedStyle + `">Reason</span><br />` +
		strings.ReplaceAll(escapeHTML(text), "\n", "<br />") + `</td></tr></table>`
}

// utcText is a time as the emails write it, in UTC: "4 Mar 2027 21:30 UTC". The zero time is "".
func utcText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2 Jan 2006 15:04") + " UTC"
}

// daysText formats a number of days as "<n> days" ("1 day" for one).
func daysText(n int) string {
	if n == 1 {
		return "1 day"
	}
	return strconv.Itoa(n) + " days"
}

// coinsText formats an amount as "<n> coins" ("1 coin" for one).
func coinsText(n int) string {
	if n == 1 {
		return "1 coin"
	}
	return strconv.Itoa(n) + " coins"
}

// wso2LogoURL is WSO2's own public asset host. Mail clients strip data: URI
// images, so the logo must be a URL.
const wso2LogoURL = "https://wso2.cachefly.net/wso2/sites/all/image_resources/logos/WSO2-Logo-White.png"

//go:embed templates/*.html
var templateFS embed.FS

// templates holds each email as a full document: the layout with the logo
// baked in and the template's own content in place of <!-- [CONTENT] -->.
var templates = loadTemplates()

func loadTemplates() map[string]string {
	layout := strings.Replace(readTemplate("layout"), "<!-- [LOGO_SRC] -->", wso2LogoURL, 1)
	out := make(map[string]string)
	for _, name := range []string{TemplateClaimWaiting, TemplateClaimRejected, TemplateClaimPaid, TemplatePaymentsFailed, TemplateCatalogChanged,
		TemplateCatalogRemoved, TemplateEvidenceDeleted} {
		out[name] = strings.Replace(layout, "<!-- [CONTENT] -->", strings.TrimSpace(readTemplate(name)), 1)
	}
	return out
}

// readTemplate reads an embedded file without its licence header comment,
// which has no place in a sent email.
func readTemplate(name string) string {
	b, err := templateFS.ReadFile("templates/" + name + ".html")
	if err != nil {
		panic(fmt.Sprintf("notifications: missing template %s: %v", name, err))
	}
	s := string(b)
	if strings.HasPrefix(s, "<!--") {
		if end := strings.Index(s, "-->"); end >= 0 && strings.Contains(s[:end], "Copyright") {
			s = strings.TrimLeft(s[end+len("-->"):], "\r\n")
		}
	}
	return s
}

// escapeHTML HTML-escapes s and writes every non-ASCII rune as a numeric
// character reference. email-service does not reliably keep non-ASCII bytes
// (they arrive as "?"); an entity is pure ASCII and every mail client decodes it.
func escapeHTML(s string) string {
	var b strings.Builder
	for _, r := range html.EscapeString(s) {
		if r > 127 {
			b.WriteString("&#")
			b.WriteString(strconv.Itoa(int(r)))
			b.WriteByte(';')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
