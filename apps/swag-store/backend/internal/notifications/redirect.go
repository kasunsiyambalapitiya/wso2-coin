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
	"context"
	"html"
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// WithDebugRedirect returns s unchanged when debug holds no address. Otherwise
// it returns debug mail mode (EMAIL_DEBUG_RECIPIENTS): every email goes only
// to the debug addresses, Cc and Bcc are dropped, the Reply-To is replaced by
// the debug addresses (a reply to a test copy must not reach the real
// contact), the "Something wrong? Contact" line of the body names the debug
// addresses too, the subject gets "[Test copy] " in front, and the body gets a
// notice at the top naming whom it was meant for and the Reply-To and contact
// it had. Set it in every non-production environment so real data can be
// exercised without reaching real people. The server's config refuses an
// EMAIL_DEBUG_RECIPIENTS that is set but lists no address, or an entry that is
// not one, so from there debug holds no address only when the variable is
// unset: production, where the start warns that emails go to real people.
func WithDebugRedirect(s Sender, debug []string) Sender {
	d := cleanAddresses(debug)
	if len(d) == 0 {
		return s
	}
	return &redirected{inner: s, debug: d}
}

type redirected struct {
	inner Sender
	debug []string
}

func (r *redirected) SendEmail(ctx context.Context, to, cc, bcc, replyTo []string, subject, htmlBody string, attachments []EmailAttachment) error {
	// The log line is the audit trail of a redirect. The addresses stay in the
	// notice and out of the logs.
	slog.InfoContext(ctx, "email redirected",
		"originalRecipients", len(to)+len(cc)+len(bcc), "debugRecipients", len(r.debug))
	body, contact := pointContactAt(htmlBody, r.debug)
	return r.inner.SendEmail(ctx, slices.Clone(r.debug), nil, nil, slices.Clone(r.debug),
		"[Test copy] "+subject, withTestCopyNotice(body, to, cc, bcc, replyTo, contact), attachments)
}

// contactLineRE finds the "Something wrong? Contact" sentence of layout.html
// once its address is filled in, and captures the address as the layout's
// href holds it (HTML-escaped). The redirect's test renders every real email
// through it, so a change to the layout that it no longer matches fails there.
var contactLineRE = regexp.MustCompile(`Something wrong\? Contact <a href="mailto:([^"]*)" style="color:#ff7300;">[^<]*</a>\.`)

// pointContactAt replaces the contact sentence of an email body, when it has
// one, by one naming addrs, as a link and a list. It returns the body and the
// address the sentence named (as plain text), or "" when the body has no such
// sentence, which is then returned as it is.
func pointContactAt(htmlBody string, addrs []string) (body, original string) {
	m := contactLineRE.FindStringSubmatch(htmlBody)
	if m == nil {
		return htmlBody, ""
	}
	line := `Something wrong? Contact <a href="mailto:` + escapeHTML(strings.Join(addrs, ",")) +
		`" style="color:#ff7300;">` + escapeHTML(strings.Join(addrs, ", ")) + `</a>.`
	return contactLineRE.ReplaceAllLiteralString(htmlBody, line), html.UnescapeString(m[1])
}

// cleanAddresses trims the addresses and drops blanks, so a trailing comma in
// config never becomes an empty recipient.
func cleanAddresses(in []string) []string {
	var out []string
	for _, a := range in {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// withTestCopyNotice puts the notice just inside <body> when there is one, so
// a full document keeps its head, and at the very start otherwise. It names
// the original Reply-To, when there was one, and the original contact, when
// the body had one, since a reply and the contact line now go to the debug
// addresses. An address that is both is named once. Every address in it is
// written as text that mail clients do not link (unlinked).
func withTestCopyNotice(htmlBody string, to, cc, bcc, replyTo []string, contact string) string {
	var parts []string
	for _, l := range []struct {
		label string
		addrs []string
	}{{"To", to}, {"Cc", cc}, {"Bcc", bcc}} {
		if len(l.addrs) > 0 {
			parts = append(parts, l.label+": "+unlinked(l.addrs...))
		}
	}
	intended := "nobody"
	if len(parts) > 0 {
		intended = strings.Join(parts, "; ")
	}
	notice := `<p style="margin:0; padding:12px 16px; background-color:#fff4e5; color:#7a4100; ` +
		`font-family:Arial, Helvetica, sans-serif; font-size:13px; line-height:18px;">` +
		`<b>[Test copy]</b> Debug mail mode is on, so this email was not sent to its real recipients. ` +
		`It was meant for ` + intended + `.`
	switch {
	case contact != "" && len(replyTo) == 1 && strings.EqualFold(replyTo[0], contact):
		// One address in both places: name it once, as the Reply-To spelled it.
		notice += ` Original Reply-To and contact: ` + unlinked(replyTo[0]) +
			` (a reply goes to the debug addresses instead, and the contact line names them).`
	default:
		if len(replyTo) > 0 {
			notice += ` Original Reply-To: ` + unlinked(replyTo...) +
				` (a reply goes to the debug addresses instead).`
		}
		if contact != "" {
			notice += ` Original contact: ` + unlinked(contact) +
				` (the contact line names the debug addresses instead).`
		}
	}
	notice += "</p>\n"
	if i := strings.Index(strings.ToLower(htmlBody), "<body"); i >= 0 {
		if j := strings.Index(htmlBody[i:], ">"); j >= 0 {
			at := i + j + 1
			return htmlBody[:at] + "\n" + notice + htmlBody[at:]
		}
	}
	return notice + htmlBody
}

// unlinked writes addrs, comma-separated, as HTML text that mail clients do not
// turn into mailto links: each address is escaped (escapeHTML), and a
// zero-width space (&#8203;) follows its "@". Gmail, Outlook and Apple Mail link
// a bare address in an HTML body, which would put the real recipient or store
// contact one click away from a test copy. The zero-width space changes the text
// itself, so it no longer reads as an address to a linker that scans the
// rendered text (Apple's data detectors) as well as to one that scans the HTML;
// wrapping the "@" in a <span> only splits the markup, and the rendered text
// still holds the whole address. A reader sees the address unchanged.
func unlinked(addrs ...string) string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = strings.ReplaceAll(escapeHTML(a), "@", "@&#8203;")
	}
	return strings.Join(out, ", ")
}
