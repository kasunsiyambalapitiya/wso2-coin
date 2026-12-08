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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/apierror"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/reqctx"
)

type emailCall struct {
	method, path, auth, contentType, correlation string
	body                                         []byte
}

type fakeEmailService struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []emailCall
	status int
	reply  string
}

func newFakeEmailService(t *testing.T) *fakeEmailService {
	t.Helper()
	f := &fakeEmailService{status: http.StatusOK, reply: `{"status":"sent"}`}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, emailCall{r.Method, r.URL.Path, r.Header.Get("Authorization"),
			r.Header.Get("Content-Type"), r.Header.Get("X-Correlation-ID"), b})
		status, reply := f.status, f.reply
		f.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEmailService) client() *EmailClient {
	return NewEmailClient(EmailConfig{
		BaseURL: f.srv.URL + "/", TokenURL: f.srv.URL + "/token", ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: 5 * time.Second,
	})
}

func (f *fakeEmailService) answer(status int, reply string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.reply = status, reply
}

func (f *fakeEmailService) only(t *testing.T) emailCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(f.calls))
	}
	return f.calls[0]
}

func TestSendEmailWireBody(t *testing.T) {
	f := newFakeEmailService(t)
	ctx := reqctx.WithCorrelationID(context.Background(), "corr-1")
	att := []EmailAttachment{{ContentName: "a.txt", ContentType: "text/plain", Attachment: []byte("hi")}}
	err := f.client().SendEmail(ctx, []string{"to@example.com"}, []string{"cc@example.com"}, []string{"bcc@example.com"},
		[]string{"contact@example.com"}, "Subject", "<p>Hello</p>", att)
	if err != nil {
		t.Fatalf("SendEmail: %v", err)
	}
	c := f.only(t)
	if c.method != http.MethodPost || c.path != "/send-email" {
		t.Errorf("request = %s %s, want POST /send-email", c.method, c.path)
	}
	if c.auth != "Bearer svc-token" {
		t.Errorf("Authorization = %q", c.auth)
	}
	if c.contentType != "application/json" {
		t.Errorf("Content-Type = %q", c.contentType)
	}
	if c.correlation != "corr-1" {
		t.Errorf("X-Correlation-ID = %q, want corr-1", c.correlation)
	}
	var got struct {
		To          []string          `json:"to"`
		CC          []string          `json:"cc"`
		BCC         []string          `json:"bcc"`
		ReplyTo     []string          `json:"replyTo"`
		From        string            `json:"from"`
		Subject     string            `json:"subject"`
		Template    []byte            `json:"template"`
		Attachments []EmailAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(c.body, &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(got.To) != 1 || got.To[0] != "to@example.com" || len(got.CC) != 1 || len(got.BCC) != 1 || len(got.ReplyTo) != 1 {
		t.Errorf("recipients = %+v", got)
	}
	if got.From != "rewards@example.com" || got.Subject != "Subject" {
		t.Errorf("from/subject = %q / %q", got.From, got.Subject)
	}
	if string(got.Template) != "<p>Hello</p>" {
		t.Errorf("template = %q (must be the HTML as base64 bytes)", got.Template)
	}
	if len(got.Attachments) != 1 || string(got.Attachments[0].Attachment) != "hi" || got.Attachments[0].ContentName != "a.txt" {
		t.Errorf("attachments = %+v", got.Attachments)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(c.body, &raw)
	if string(raw["template"]) != `"PHA+SGVsbG88L3A+"` {
		t.Errorf("template on the wire = %s, want base64", raw["template"])
	}
}

func TestSendEmailOmitsEmptyOptionalFields(t *testing.T) {
	f := newFakeEmailService(t)
	if err := f.client().SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "S", "<p>x</p>", nil); err != nil {
		t.Fatalf("SendEmail: %v", err)
	}
	c := f.only(t)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"cc", "bcc", "replyTo", "attachments"} {
		if _, ok := raw[k]; ok {
			t.Errorf("%s present, want omitted", k)
		}
	}
	for _, k := range []string{"to", "from", "subject", "template"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("%s missing", k)
		}
	}
	if c.correlation != "" {
		t.Errorf("X-Correlation-ID = %q, want none", c.correlation)
	}
}

func TestSendEmailNon2xxIsAPIError(t *testing.T) {
	f := newFakeEmailService(t)
	f.answer(http.StatusBadGateway, `{"message":"smtp down"}`)
	err := f.client().SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "S", "<p>x</p>", nil)
	var ae *apierror.Error
	if !errors.As(err, &ae) {
		t.Fatalf("err = %v, want *apierror.Error", err)
	}
	if ae.StatusCode != http.StatusBadGateway || ae.Body != `{"message":"smtp down"}` {
		t.Errorf("apierror = %+v", ae)
	}
}

func TestSendEmailValidates(t *testing.T) {
	f := newFakeEmailService(t)
	c := f.client()
	if err := c.SendEmail(context.Background(), nil, nil, nil, nil, "S", "<p>x</p>", nil); err == nil {
		t.Error("no recipients: want error")
	}
	if err := c.SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "", "<p>x</p>", nil); err == nil {
		t.Error("no subject: want error")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 {
		t.Errorf("calls = %d, want 0", len(f.calls))
	}
}

func TestEmailHealth(t *testing.T) {
	f := newFakeEmailService(t)
	if err := f.client().Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}
	c := f.only(t)
	if c.method != http.MethodGet || c.path != "/health" {
		t.Errorf("request = %s %s, want GET /health", c.method, c.path)
	}

	f.answer(http.StatusServiceUnavailable, "down")
	if got := apierror.Status(f.client().Health(context.Background())); got != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", got)
	}
}

// A zero or negative Timeout falls back to the 25 s default (a negative one would otherwise mean no timeout).
func TestNewEmailClientDefaultTimeout(t *testing.T) {
	for _, in := range []time.Duration{0, -time.Second} {
		if got := NewEmailClient(EmailConfig{Timeout: in}).http.Timeout; got != 25*time.Second {
			t.Errorf("Timeout %v: client timeout = %v, want 25s", in, got)
		}
	}
	if got := NewEmailClient(EmailConfig{Timeout: 3 * time.Second}).http.Timeout; got != 3*time.Second {
		t.Errorf("Timeout 3s: client timeout = %v, want 3s", got)
	}
}

// A redirect would carry the service bearer and the email body to another origin, so the client stops at
// the 3xx (307 would resend the POST). It then takes the ordinary non-2xx path.
func TestEmailServiceRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("redirect followed to %s with auth=%q", r.URL.Path, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirecting.Close()
	c := NewEmailClient(EmailConfig{BaseURL: redirecting.URL, TokenURL: redirecting.URL + "/token", ClientID: "c",
		ClientSecret: "s", FromAddress: "rewards@example.com", Timeout: 5 * time.Second})
	err := c.SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	if err == nil {
		t.Fatal("a redirect answer was accepted")
	}
	if got := apierror.Status(err); got != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d (%v), want 307 through the non-2xx path", got, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect target was hit %d times", hits.Load())
	}
}

// A token endpoint that redirects would carry the client credentials on (307 resends the POST body).
func TestEmailTokenEndpointRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":3600}`)
	}))
	defer other.Close()
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer tokens.Close()
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the email service was called without a token")
	}))
	defer svc.Close()

	c := NewEmailClient(EmailConfig{BaseURL: svc.URL, TokenURL: tokens.URL + "/token", ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: 5 * time.Second})
	if err := c.SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil); err == nil {
		t.Fatal("a redirecting token endpoint was accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("the token redirect target was hit %d times", hits.Load())
	}
}

// What the outbox job logs for a failed send is apierror.LogSafe(err). Neither an email-service body nor a
// token endpoint's text, which can echo an address, may be in it.
func TestSendEmailFailuresLogNoBody(t *testing.T) {
	const echoed = "jane.doe@example.com"

	f := newFakeEmailService(t)
	f.answer(http.StatusBadRequest, `{"message":"bad recipient `+echoed+`"}`)
	err := f.client().SendEmail(context.Background(), []string{echoed}, nil, nil, nil, "S", "<p>x</p>", nil)
	if got := apierror.LogSafe(err); got != "upstream returned 400" {
		t.Errorf("LogSafe(service failure) = %q, want the status only", got)
	}

	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"unknown client for `+echoed+`"}`)
	}))
	defer tokens.Close()
	c := NewEmailClient(EmailConfig{BaseURL: f.srv.URL, TokenURL: tokens.URL, ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: 5 * time.Second})
	err = c.SendEmail(context.Background(), []string{echoed}, nil, nil, nil, "S", "<p>x</p>", nil)
	if err == nil {
		t.Fatal("a refused token was accepted")
	}
	got := apierror.LogSafe(err)
	if strings.Contains(got, echoed) || strings.Contains(got, "unknown client") || !strings.Contains(got, "401") {
		t.Errorf("LogSafe(token failure) = %q, want the status and error code only", got)
	}
}

// hangingTokenEndpoint answers nothing until the caller gives up, and counts the calls it got.
func hangingTokenEndpoint(t *testing.T) (url string, calls *atomic.Int32) {
	t.Helper()
	calls = new(atomic.Int32)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL, calls
}

// The token is fetched on the send's context: a send that is cancelled (the outbox run, at a shutdown) stops waiting
// for a stalled token endpoint at once, where the token source's own context (Background) kept it waiting for the
// token call's whole timeout. The service is never called without a token.
func TestSendEmailStopsWaitingForTheTokenWhenCancelled(t *testing.T) {
	tokenURL, calls := hangingTokenEndpoint(t)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the email service was called without a token")
	}))
	defer svc.Close()
	c := NewEmailClient(EmailConfig{BaseURL: svc.URL, TokenURL: tokenURL, ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: time.Minute})

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	begun := time.Now()
	err := c.SendEmail(ctx, []string{"to@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	took := time.Since(begun)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	if took > 2*time.Second {
		t.Fatalf("the send took %v after its context was cancelled, want it to stop at once (the token call's timeout is %v)", took, tokenFetchTimeout)
	}
	if calls.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want the one that was cut off", calls.Load())
	}
}

// A stalled token fetch is bounded by the email timeout too, where it is shorter than the token call's own: the
// client's Timeout covers the whole send, the token call included.
func TestSendEmailTokenFetchIsBoundedByTheEmailTimeout(t *testing.T) {
	tokenURL, _ := hangingTokenEndpoint(t)
	c := NewEmailClient(EmailConfig{BaseURL: "http://127.0.0.1:1", TokenURL: tokenURL, ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: 200 * time.Millisecond})
	begun := time.Now()
	err := c.SendEmail(context.Background(), []string{"to@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	took := time.Since(begun)
	if err == nil {
		t.Fatal("a send with no token was accepted")
	}
	if took > 2*time.Second {
		t.Fatalf("the send took %v, want it cut off by the 200ms email timeout, not the token call's %v", took, tokenFetchTimeout)
	}
}

// A send that waits behind another one's token fetch stops waiting when its own context ends.
func TestSendEmailWaitingForAnotherTokenFetchIsCancellable(t *testing.T) {
	tokenURL, calls := hangingTokenEndpoint(t)
	c := NewEmailClient(EmailConfig{BaseURL: "http://127.0.0.1:1", TokenURL: tokenURL, ClientID: "c", ClientSecret: "s",
		FromAddress: "rewards@example.com", Timeout: time.Minute})

	first, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- c.SendEmail(first, []string{"to@example.com"}, nil, nil, nil, "Subject", "<p>Hi</p>", nil)
	}()
	for calls.Load() == 0 { // the first send is in its token fetch
		time.Sleep(5 * time.Millisecond)
	}

	second, stopSecond := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopSecond()
	begun := time.Now()
	err := c.Health(second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if took := time.Since(begun); took > 2*time.Second {
		t.Fatalf("the second call took %v, want it to give up with its own context", took)
	}
	if calls.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want 1: the second call never asked", calls.Load())
	}
	stopFirst()
	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Errorf("first send err = %v, want it to wrap context.Canceled", err)
	}
}

// The token is kept while it is valid and fetched again once it is not (x/oauth2 treats one within ten seconds of
// its expiry as expired).
func TestEmailTokenIsReusedUntilItExpires(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresIn int
		fetches   int32
	}{{"valid for an hour", 3600, 1}, {"about to expire", 5, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			var fetches atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					fetches.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"access_token":"svc-token","token_type":"Bearer","expires_in":`+strconv.Itoa(tc.expiresIn)+`}`)
					return
				}
				if got := r.Header.Get("Authorization"); got != "Bearer svc-token" {
					t.Errorf("Authorization = %q", got)
				}
			}))
			defer srv.Close()
			c := NewEmailClient(EmailConfig{BaseURL: srv.URL, TokenURL: srv.URL + "/token", ClientID: "c", ClientSecret: "s",
				FromAddress: "rewards@example.com", Timeout: 5 * time.Second})
			for range 3 {
				if err := c.Health(context.Background()); err != nil {
					t.Fatalf("Health: %v", err)
				}
			}
			if got := fetches.Load(); got != tc.fetches {
				t.Errorf("token fetches = %d, want %d", got, tc.fetches)
			}
		})
	}
}
