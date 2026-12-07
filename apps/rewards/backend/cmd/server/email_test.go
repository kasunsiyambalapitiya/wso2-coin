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

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/catalog"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
)

// switchStub records whether email queueing was turned on.
type switchStub struct{ on bool }

func (s *switchStub) EnableEmail() { s.on = true }

// Without EMAIL_BASE_URL nothing is queued (the repository's switch stays off), there is no sender for the
// outbox job, the health probe says not_configured, and startup says so once.
func TestNewEmailOff(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	queue := &switchStub{}
	sender, probe := newEmail(&Config{}, queue)
	if sender != nil || queue.on {
		t.Fatalf("sender = %v, queueing on = %v; want neither", sender, queue.on)
	}
	if probe.Name != "email" || probe.Check(context.Background()) != handler.StatusNotConfigured {
		t.Fatalf("probe = %q %q, want email not_configured", probe.Name, probe.Check(context.Background()))
	}
	if got := logs.String(); strings.Count(got, "email is not configured: no email is queued") != 1 || strings.Count(got, "\n") != 1 {
		t.Fatalf("log = %q, want the one line saying no email is queued", got)
	}
}

// With EMAIL_BASE_URL set the repository queues mail, the sender goes to the email service, and the probe asks
// its /health. EMAIL_DEBUG_RECIPIENTS wraps the sender in the debug redirect, so only those addresses get mail.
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
		EmailFromAddress: "rewards@wso2.com",
		EmailDebug:       []string{"dev@wso2.com"},
	}
	queue := &switchStub{}
	sender, probe := newEmail(cfg, queue)
	if sender == nil || !queue.on {
		t.Fatalf("sender = %v, queueing on = %v; want both", sender, queue.on)
	}
	if probe.Name != "email" || probe.Check(context.Background()) != handler.StatusOK {
		t.Fatalf("probe = %q, want email ok", probe.Name)
	}
	if err := sender.SendEmail(context.Background(), []string{"lead@wso2.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil); err != nil {
		t.Fatal(err)
	}
	if len(sentTo) != 1 || sentTo[0] != "dev@wso2.com" {
		t.Fatalf("the email service was asked to send to %v, want only the debug recipient", sentTo)
	}
	if strings.Contains(logs.String(), "not configured") {
		t.Errorf("email is set up, yet startup said it is not: %s", logs.String())
	}
}

// The mailboxes a new claim's email goes to come from the settings: People Operations' address, each House's
// address, and the Houses that have an approver group (the guard's, so the queue and the email agree on who
// decides a House's claims). An address given for a House with no group is not used, and a House whose group
// list is empty has no group.
func TestNewRecipients(t *testing.T) {
	cfg := &Config{
		PeopleOpsEmail:      "people-ops@wso2.com",
		HouseApproverEmails: map[int]string{3: "house-3@wso2.com", 4: "house-4@wso2.com", 9: "house-9@wso2.com"},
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
		"lead":                         {catalog.Resolved{Kind: catalog.ApproverLead, Email: "lead@wso2.com"}, "lead@wso2.com"},
		"people ops":                   {catalog.Resolved{Kind: catalog.ApproverPeopleOps}, "people-ops@wso2.com"},
		"House with a group":           {house(3), "house-3@wso2.com"},
		"House with an empty group":    {house(4), "people-ops@wso2.com"},
		"House with a group, no email": {house(5), "people-ops@wso2.com"},
		"House with an email only":     {house(9), "people-ops@wso2.com"},
	} {
		if got := r.For(tc.in); got != tc.want {
			t.Errorf("%s: For = %q, want %q", name, got, tc.want)
		}
	}
}
