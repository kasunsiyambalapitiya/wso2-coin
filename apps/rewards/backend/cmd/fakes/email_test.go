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

package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type sentJSON struct {
	Subject string   `json:"subject"`
	To      []string `json:"to"`
	CC      []string `json:"cc"`
	HTML    string   `json:"html"`
}

// The mailbox keeps what it is sent, newest last, and shows it on GET /sent; only the number of recipients is logged,
// never an address or a subject.
func TestFakeEmail(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	srv := newTestServer(t)
	// encoding/json sends the []byte template as base64, as the real client does.
	status, body := call(t, srv, http.MethodPost, "/send-email", map[string]any{
		"to": []string{"a@example.com", "b@example.com"}, "cc": []string{"c@example.com"}, "replyTo": []string{"ops@example.com"},
		"from": "rewards@example.com", "subject": "Rewards claim RW-0012", "template": []byte("<p>Hello</p>"),
	}, "")
	if status != http.StatusOK {
		t.Fatalf("send = %d %s", status, body)
	}
	if line := logs.String(); !strings.Contains(line, "recipients=3") || strings.Contains(line, "@") || strings.Contains(line, "RW-0012") {
		t.Errorf("log = %q, want the recipient count only", line)
	}

	_, body = call(t, srv, http.MethodGet, "/sent", nil, "")
	got := decode[[]sentJSON](t, body)
	if len(got) != 1 || got[0].Subject != "Rewards claim RW-0012" || got[0].HTML != "<p>Hello</p>" || strings.Join(got[0].To, ",") != "a@example.com,b@example.com" ||
		strings.Join(got[0].CC, ",") != "c@example.com" {
		t.Fatalf("sent = %s", body)
	}

	for i := range 60 {
		call(t, srv, http.MethodPost, "/send-email", map[string]any{
			"to": []string{"a@example.com"}, "from": "r@example.com", "subject": fmt.Sprint("n", i), "template": []byte("x"),
		}, "")
	}
	_, body = call(t, srv, http.MethodGet, "/sent", nil, "")
	got = decode[[]sentJSON](t, body)
	if len(got) != 50 || got[0].Subject != "n10" || got[49].Subject != "n59" {
		t.Errorf("kept %d, first %q, last %q; want the last 50", len(got), got[0].Subject, got[len(got)-1].Subject)
	}
	// An email without copies shows none, not an empty list.
	if strings.Contains(string(body), `"cc"`) {
		t.Errorf("sent = %s, want no cc key on an email without copies", body)
	}
}

func TestFakeEmailRejectsBadBody(t *testing.T) {
	srv := newTestServer(t)
	if status, _ := call(t, srv, http.MethodPost, "/send-email", map[string]any{"to": []string{}, "subject": "S"}, ""); status != http.StatusBadRequest {
		t.Errorf("no recipients = %d, want 400", status)
	}
	if status, _ := call(t, srv, http.MethodPost, "/send-email", map[string]any{"to": []string{"a@example.com"}}, ""); status != http.StatusBadRequest {
		t.Errorf("no subject = %d, want 400", status)
	}
	if status, _ := call(t, srv, http.MethodPost, "/send-email", map[string]any{"to": []string{"a@example.com"}, "subject": "S", "typo": 1}, ""); status != http.StatusBadRequest {
		t.Errorf("an unknown field = %d, want 400", status)
	}
}

func TestFakeEmailSentStartsEmpty(t *testing.T) {
	srv := newTestServer(t)
	if _, body := call(t, srv, http.MethodGet, "/sent", nil, ""); strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("= %s, want []", body)
	}
}
