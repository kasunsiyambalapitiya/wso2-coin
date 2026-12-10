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
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

type sent struct {
	to, cc, bcc, replyTo []string
	subject, html        string
	attachments          []EmailAttachment
}

type recordingSender struct{ got []sent }

func (r *recordingSender) SendEmail(_ context.Context, to, cc, bcc, replyTo []string, subject, htmlBody string, attachments []EmailAttachment) error {
	r.got = append(r.got, sent{to, cc, bcc, replyTo, subject, htmlBody, attachments})
	return nil
}

// captureLogs swaps the default slog logger for one writing to a buffer.
// Tests that use it must not run in parallel.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func assertOmits(t *testing.T, html string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(html, u) {
			t.Errorf("html contains %q", u)
		}
	}
}

func TestDebugRedirect(t *testing.T) {
	logs := captureLogs(t)
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, []string{" dev1@example.com", "", "dev2@example.com "})

	att := []EmailAttachment{{ContentName: "a.txt", ContentType: "text/plain", Attachment: []byte("x")}}
	err := s.SendEmail(context.Background(),
		[]string{"buyer@example.com"}, []string{"cc.person@example.com"}, []string{"<evil>@example.com"},
		[]string{"contact@example.com"}, "Your order", "<html><body style=\"x\"><p>Hello</p></body></html>", att)
	if err != nil {
		t.Fatalf("SendEmail: %v", err)
	}
	if len(inner.got) != 1 {
		t.Fatalf("sent = %d, want 1", len(inner.got))
	}
	got := inner.got[0]
	if strings.Join(got.to, ",") != "dev1@example.com,dev2@example.com" {
		t.Errorf("to = %v, want only the debug addresses", got.to)
	}
	if len(got.cc) != 0 || len(got.bcc) != 0 {
		t.Errorf("cc/bcc = %v / %v, want dropped", got.cc, got.bcc)
	}
	if strings.Join(got.replyTo, ",") != "dev1@example.com,dev2@example.com" {
		t.Errorf("replyTo = %v, want the debug addresses: a reply to a test copy must not reach the real contact", got.replyTo)
	}
	if got.subject != "[Test copy] Your order" {
		t.Errorf("subject = %q", got.subject)
	}
	if len(got.attachments) != 1 {
		t.Errorf("attachments = %d, want kept", len(got.attachments))
	}
	bodyAt := strings.Index(got.html, `<body style="x">`)
	noticeAt := strings.Index(got.html, "[Test copy]")
	helloAt := strings.Index(got.html, "<p>Hello</p>")
	if bodyAt < 0 || noticeAt < bodyAt || helloAt < noticeAt {
		t.Errorf("notice must sit just inside <body>, before the content:\n%s", got.html)
	}
	for _, want := range []string{"buyer@example.com", "cc.person@example.com", "&lt;evil&gt;@example.com", "Reply-To", "contact@example.com"} {
		if !strings.Contains(got.html, want) {
			t.Errorf("notice does not name %q:\n%s", want, got.html)
		}
	}
	if strings.Contains(got.html, "<evil>") {
		t.Error("intended recipients must be HTML-escaped in the notice")
	}

	line := logs.String()
	if !strings.Contains(line, "email redirected") || !strings.Contains(line, "originalRecipients=3") || !strings.Contains(line, "debugRecipients=2") {
		t.Errorf("log = %q, want counts", line)
	}
	if strings.Contains(line, "@") {
		t.Errorf("log names an address: %q", line)
	}
	if n := strings.Count(line, "\n"); n != 1 {
		t.Errorf("log lines = %d, want 1", n)
	}
}

// The Reply-To is replaced in debug mode, whatever it was: with the debug addresses, so a tester who replies to a
// "[Test copy]" email writes to the debug addresses and not to the real contact the email would have named. The
// notice names the original Reply-To, as it names the recipients, so the tester can see where a reply would have
// gone, and it is escaped like them. With no Reply-To the email still gets the debug addresses and the notice says
// nothing of one.
func TestDebugRedirectReplacesReplyTo(t *testing.T) {
	captureLogs(t)
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, []string{"dev@example.com"})

	if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil,
		[]string{"swag@example.com", "<evil>@example.com"}, "S", "<p>Hi</p>", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil, nil, "S", "<p>Hi</p>", nil); err != nil {
		t.Fatal(err)
	}
	with, without := inner.got[0], inner.got[1]
	if strings.Join(with.replyTo, ",") != "dev@example.com" {
		t.Errorf("replyTo = %v, want only the debug address", with.replyTo)
	}
	if !strings.Contains(with.html, "Original Reply-To: swag@example.com, &lt;evil&gt;@example.com") || strings.Contains(with.html, "<evil>") {
		t.Errorf("the notice does not name the original Reply-To, escaped:\n%s", with.html)
	}
	if !strings.Contains(with.html, "a reply goes to the debug addresses instead") {
		t.Errorf("the notice does not say where a reply goes:\n%s", with.html)
	}
	if strings.Join(without.replyTo, ",") != "dev@example.com" {
		t.Errorf("replyTo = %v, want the debug address although the email had none", without.replyTo)
	}
	if strings.Contains(without.html, "Reply-To") {
		t.Errorf("the email had no Reply-To, yet the notice names one:\n%s", without.html)
	}
}

// In debug mode the "Something wrong? Contact" line of a real email names the debug addresses, as a link, like the
// Reply-To: a tester who follows it writes to the debug addresses and not to the real contact. The notice still
// names the original address, once, as the original Reply-To and contact (they are the same address), as text, never
// as a link. The emails come from Render, so a change to the contact line that the redirect no longer recognises
// fails here.
func TestDebugRedirectPointsContactLineAtDebugAddresses(t *testing.T) {
	captureLogs(t)
	for _, tc := range allTemplates {
		t.Run(tc.name, func(t *testing.T) {
			inner := &recordingSender{}
			s := WithDebugRedirect(inner, []string{" dev1@example.com", "", "dev<2>@example.com "})
			r := mustRender(t, tc.name, tc.payload)
			if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil,
				[]string{"swag@example.com"}, r.Subject, r.HTML, nil); err != nil {
				t.Fatal(err)
			}
			h := inner.got[0].html
			assertContains(t, h, `Something wrong? Contact <a href="mailto:dev1@example.com,dev&lt;2&gt;@example.com"`,
				`>dev1@example.com, dev&lt;2&gt;@example.com</a>.`)
			if strings.Contains(h, "mailto:swag@example.com") {
				t.Errorf("a link still names the real contact address:\n%s", h)
			}
			if got := strings.Count(h, "swag@example.com"); got != 1 {
				t.Errorf("the real address appears %d times, want once (the notice's original Reply-To and contact):\n%s", got, h)
			}
			assertContains(t, h, "Original Reply-To and contact: swag@example.com")
			assertOmits(t, h, "Original Reply-To: ", "Original contact: ")
			if strings.Count(h, "Something wrong?") != 1 {
				t.Error("the contact line must stay exactly once")
			}
		})
	}
}

// The notice names the contact the line had, escaped, as text, whatever the Reply-To was (here, none). The contact
// comes out of the rendered line, so the notice never depends on how the caller built the Reply-To.
func TestDebugRedirectNoticeNamesTheOriginalContact(t *testing.T) {
	captureLogs(t)
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, []string{"dev@example.com"})
	c := testCommon
	c.ContactEmail = `a&b<c>@example.com`
	r, err := Render(TemplateOrderConfirmed, []byte(orderJSON), c)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil, nil, r.Subject, r.HTML, nil); err != nil {
		t.Fatal(err)
	}
	h := inner.got[0].html
	assertContains(t, h, "Original contact: a&amp;b&lt;c&gt;@example.com", "the contact line names the debug addresses instead")
	if strings.Contains(h, "a&b") || strings.Contains(h, "<c>") || strings.Contains(h, "mailto:a") {
		t.Errorf("the original contact is not escaped, or is still a link:\n%s", h)
	}
	assertContains(t, h, `mailto:dev@example.com"`)
}

// When the Reply-To and the contact are the same address the notice names it once, whatever the case of its letters
// (the Reply-To's spelling is shown); when they differ, or the Reply-To lists more than the contact, it names both.
func TestDebugRedirectNoticeNamesTheSameAddressOnce(t *testing.T) {
	captureLogs(t)
	r := mustRender(t, TemplateOrderConfirmed, orderJSON) // its contact line names swag@example.com
	cases := []struct {
		name    string
		replyTo []string
		want    []string
		omit    []string
	}{
		{"same", []string{"swag@example.com"},
			[]string{"Original Reply-To and contact: swag@example.com (a reply goes to the debug addresses instead, and the contact line names them)."},
			[]string{"Original Reply-To: ", "Original contact: "}},
		{"same in another case", []string{"SWAG@example.com"},
			[]string{"Original Reply-To and contact: SWAG@example.com ("},
			[]string{"Original Reply-To: ", "Original contact: ", "swag@example.com"}},
		{"different", []string{"ops@example.com"},
			[]string{"Original Reply-To: ops@example.com (a reply goes to the debug addresses instead).",
				"Original contact: swag@example.com (the contact line names the debug addresses instead)."},
			[]string{"Original Reply-To and contact"}},
		{"the Reply-To lists more", []string{"swag@example.com", "ops@example.com"},
			[]string{"Original Reply-To: swag@example.com, ops@example.com (", "Original contact: swag@example.com ("},
			[]string{"Original Reply-To and contact"}},
		{"no Reply-To", nil,
			[]string{"Original contact: swag@example.com ("},
			[]string{"Original Reply-To"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := &recordingSender{}
			s := WithDebugRedirect(inner, []string{"dev@example.com"})
			if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil, tc.replyTo, r.Subject, r.HTML, nil); err != nil {
				t.Fatal(err)
			}
			h := inner.got[0].html
			assertContains(t, h, tc.want...)
			assertOmits(t, h, tc.omit...)
		})
	}
}

// A body with no contact line gets none from the redirect, and its notice names no contact.
func TestDebugRedirectAddsNoContactLine(t *testing.T) {
	captureLogs(t)
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, []string{"dev@example.com"})
	if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil, nil, "S", "<html><body><p>Hi</p></body></html>", nil); err != nil {
		t.Fatal(err)
	}
	h := inner.got[0].html
	if strings.Contains(h, "Something wrong?") || strings.Contains(h, "mailto:") || strings.Contains(h, "contact") {
		t.Errorf("a body without a contact line got one, or the notice names a contact:\n%s", h)
	}
}

// Without debug mode the sender is the one given, so an email is sent exactly as it was built: the Reply-To and the
// contact line of a production email are the real ones.
func TestProductionEmailKeepsReplyToAndContactLine(t *testing.T) {
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, nil)
	r := mustRender(t, TemplateOrderConfirmed, orderJSON)
	if err := s.SendEmail(context.Background(), []string{"buyer@example.com"}, nil, nil, []string{"swag@example.com"}, r.Subject, r.HTML, nil); err != nil {
		t.Fatal(err)
	}
	got := inner.got[0]
	if strings.Join(got.to, ",") != "buyer@example.com" || strings.Join(got.replyTo, ",") != "swag@example.com" || got.html != r.HTML || got.subject != r.Subject {
		t.Errorf("a production email was changed: %+v", got)
	}
	assertContains(t, got.html, `Contact <a href="mailto:swag@example.com"`)
}

func TestDebugRedirectWithoutBodyTag(t *testing.T) {
	inner := &recordingSender{}
	s := WithDebugRedirect(inner, []string{"dev@example.com"})
	captureLogs(t)
	if err := s.SendEmail(context.Background(), []string{"a@example.com"}, nil, nil, nil, "S", "<p>Hi</p>", nil); err != nil {
		t.Fatal(err)
	}
	h := inner.got[0].html
	if !strings.HasPrefix(h, "<p") || !strings.Contains(h, "[Test copy]") || !strings.HasSuffix(h, "<p>Hi</p>") {
		t.Errorf("html = %q, want the notice first", h)
	}
}

func TestDebugRedirectOffReturnsSender(t *testing.T) {
	inner := &recordingSender{}
	for _, debug := range [][]string{nil, {}, {" ", ""}} {
		if got := WithDebugRedirect(inner, debug); got != Sender(inner) {
			t.Errorf("debug %q: got a wrapper, want the sender unchanged", debug)
		}
	}
}
