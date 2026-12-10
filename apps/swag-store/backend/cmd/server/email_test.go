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
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/jobs"
)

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
	if emailTimeoutCap >= jobs.OutboxLeaseMargin {
		t.Errorf("the cap %v is not under the outbox's lease margin, jobs.OutboxLeaseMargin (%v)", emailTimeoutCap, jobs.OutboxLeaseMargin)
	}
}

// newEmailClient gives the client the capped timeout, not UPSTREAM_TIMEOUT as it is: with a large UPSTREAM_TIMEOUT a
// send to a service that does not answer is cut off at the cap (lowered here so the test does not wait 30 s).
func TestNewEmailClientTimeoutIsTheCap(t *testing.T) {
	prev := emailTimeoutCap
	emailTimeoutCap = 100 * time.Millisecond
	t.Cleanup(func() { emailTimeoutCap = prev })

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
		EmailFromAddress: "swag@example.com",
		UpstreamTimeout:  10 * time.Minute,
	}
	client := newEmailClient(cfg)
	// The context ends the call after 10 s, so that a client that kept UPSTREAM_TIMEOUT fails this test instead of
	// hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	begun := time.Now()
	err := client.SendEmail(ctx, []string{"you@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	if err == nil {
		t.Fatal("SendEmail = nil, want the timeout")
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Fatalf("SendEmail took %v with UPSTREAM_TIMEOUT=10m, want it cut off at the cap", took)
	}
}
