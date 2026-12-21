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
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
)

// switchStub records whether email queueing was turned on, and the People Operations address it was given.
type switchStub struct {
	on        bool
	peopleOps string
}

func (s *switchStub) EnableEmail()                  { s.on = true }
func (s *switchStub) SetPeopleOpsEmail(addr string) { s.peopleOps = addr }

// Without EMAIL_BASE_URL nothing is queued (the repository's switch stays off), there is no sender for the
// outbox job, the health probe says not_configured, and startup says so once.
func TestNewEmailOff(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	queue := &switchStub{}
	sender, probe := newEmail(&Config{PeopleOpsEmail: "people-ops@example.com"}, queue)
	if sender != nil || queue.on || queue.peopleOps != "" {
		t.Fatalf("sender = %v, queueing on = %v, People Operations = %q; want none of them", sender, queue.on, queue.peopleOps)
	}
	if probe.Name != "email" || probe.Check(context.Background()) != handler.StatusNotConfigured {
		t.Fatalf("probe = %q %q, want email not_configured", probe.Name, probe.Check(context.Background()))
	}
	if got := logs.String(); strings.Count(got, "email is not configured: no email is queued") != 1 || strings.Count(got, "\n") != 1 {
		t.Fatalf("log = %q, want the one line saying no email is queued", got)
	}
}

// With EMAIL_BASE_URL set the repository queues mail, and knows People Operations' address for the catalog notices
// it queues itself; the sender goes to the email service, and the probe asks its /health. EMAIL_DEBUG_RECIPIENTS wraps
// the sender in the debug redirect, so only those addresses get mail.
func TestNewEmailOn(t *testing.T) {
	var sentTo []string
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /send-email", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			To []string `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("send-email body: %v", err)
		}
		sentTo = body.To
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &Config{
		Email:            upstreamConfig{BaseURL: srv.URL, TokenURL: srv.URL + "/token", ClientID: "cid", ClientSecret: "secret"},
		EmailFromAddress: "rewards@example.com",
		EmailDebug:       []string{"dev@example.com"},
		PeopleOpsEmail:   "people-ops@example.com",
	}
	queue := &switchStub{}
	sender, probe := newEmail(cfg, queue)
	if sender == nil || !queue.on || queue.peopleOps != "people-ops@example.com" {
		t.Fatalf("sender = %v, queueing on = %v, People Operations = %q; want a sender, queueing on and people-ops@example.com",
			sender, queue.on, queue.peopleOps)
	}
	if probe.Name != "email" || probe.Check(context.Background()) != handler.StatusOK {
		t.Fatalf("probe = %q, want email ok", probe.Name)
	}
	if err := sender.SendEmail(context.Background(), []string{"lead@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil); err != nil {
		t.Fatal(err)
	}
	if len(sentTo) != 1 || sentTo[0] != "dev@example.com" {
		t.Fatalf("the email service was asked to send to %v, want only the debug recipient", sentTo)
	}
	if strings.Contains(logs.String(), "not configured") {
		t.Errorf("email is set up, yet startup said it is not: %s", logs.String())
	}
}

// The email client's timeout is UPSTREAM_TIMEOUT, but never more than 30 s: the outbox stops starting sends a
// minute before its lease ends, which only holds while a send ends inside that minute, and UPSTREAM_TIMEOUT has no
// upper bound.
func TestEmailTimeoutIsCappedBelowTheOutboxLeaseMargin(t *testing.T) {
	for name, tc := range map[string]struct{ upstream, want time.Duration }{
		"the default":        {25 * time.Second, 25 * time.Second},
		"under the cap":      {5 * time.Second, 5 * time.Second},
		"at the cap":         {30 * time.Second, 30 * time.Second},
		"over the cap":       {90 * time.Second, 30 * time.Second},
		"far over the cap":   {time.Hour, 30 * time.Second},
		"zero is the client": {0, 0}, // the client's own default (25 s) applies to zero and below
	} {
		if got := emailTimeout(tc.upstream); got != tc.want {
			t.Errorf("%s: emailTimeout(%v) = %v, want %v", name, tc.upstream, got, tc.want)
		}
	}
	if emailTimeoutCap >= time.Minute {
		t.Errorf("the cap %v is not under the outbox's 1 minute lease margin", emailTimeoutCap)
	}
}

// newEmail gives the client the capped timeout, not UPSTREAM_TIMEOUT as it is: with a large UPSTREAM_TIMEOUT a send
// to a service that does not answer is cut off at the cap (lowered here so the test does not wait 30 s).
func TestNewEmailClientTimeoutIsTheCap(t *testing.T) {
	prev := emailTimeoutCap
	emailTimeoutCap = 100 * time.Millisecond
	t.Cleanup(func() { emailTimeoutCap = prev })
	logs := new(bytes.Buffer)
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("POST /send-email", func(http.ResponseWriter, *http.Request) { <-release }) // never answers
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { close(release); srv.Close() })

	cfg := &Config{
		Email:            upstreamConfig{BaseURL: srv.URL, TokenURL: srv.URL + "/token", ClientID: "cid", ClientSecret: "secret"},
		EmailFromAddress: "rewards@example.com",
		UpstreamTimeout:  10 * time.Minute,
	}
	sender, _ := newEmail(cfg, &switchStub{})
	// The context ends the call after 10 s, so that a client that kept UPSTREAM_TIMEOUT fails this test instead of
	// hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	begun := time.Now()
	err := sender.SendEmail(ctx, []string{"lead@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	if err == nil {
		t.Fatal("SendEmail = nil, want the timeout")
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Fatalf("SendEmail took %v with UPSTREAM_TIMEOUT=10m, want it cut off at the cap", took)
	}
}

// The mailboxes a new claim's email goes to come from the settings: People Operations' address, each House's
// address, and the Houses that have an approver group (the guard's, so the queue and the email agree on who
// decides a House's claims). An address given for a House with no group is not used, and a House whose group
// list is empty has no group.
func TestNewRecipients(t *testing.T) {
	cfg := &Config{
		PeopleOpsEmail:      "people-ops@example.com",
		HouseApproverEmails: map[int]string{3: "house-3@example.com", 4: "house-4@example.com", 9: "house-9@example.com"},
		Access: handler.AccessConfig{
			PeopleOpsGroups: []string{"po"}, CatalogManagerGroups: []string{"cat"},
			HouseGroups: map[int][]string{3: {"h3"}, 4: {}, 5: {"h5"}}, // 4 has an address but an empty group list; 5 has no address
		},
	}
	r := newRecipients(cfg, handler.NewAccessGuard(cfg.Access))
	house := func(id int) catalog.Resolved {
		return catalog.Resolved{Kind: catalog.ApproverHouseOrPeopleOps, House: &catalog.House{ID: id}}
	}
	for name, tc := range map[string]struct {
		in   catalog.Resolved
		want string
	}{
		"lead":                         {catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@example.com"}, "lead@example.com"},
		"people ops":                   {catalog.Resolved{Kind: catalog.ApproverPeopleOps}, "people-ops@example.com"},
		"House with a group":           {house(3), "house-3@example.com"},
		"House with an empty group":    {house(4), "people-ops@example.com"},
		"House with a group, no email": {house(5), "people-ops@example.com"},
		"House with an email only":     {house(9), "people-ops@example.com"},
	} {
		if got := r.For(tc.in); got != tc.want {
			t.Errorf("%s: For = %q, want %q", name, got, tc.want)
		}
	}
}
