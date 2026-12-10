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

package httpsec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// NewBearerClient is the client of an upstream that is called with a client-credentials bearer token (transaction-
// service, HR, the email service). timeout bounds one call, its wait for the token included, and tokenTimeout bounds
// one token fetch. Neither the token call, which carries the client credentials, nor the service call, which carries
// the bearer, follows a redirect. It contacts nothing when built.
//
// The token is kept while it is valid. When it is not, one fetch runs for every call that needs it, in a goroutine
// of its own, bounded by tokenTimeout and not by the context of the call that started it, so a caller that gives up
// (a request that went away, a 5 s health probe) does not throw the fetch away for the calls behind it, and a token
// that comes after that caller has gone is still kept for the next call. Each call waits for the fetch only while its
// own context lasts, so a call that is cancelled (a job run cancelled at a shutdown, too) or that runs out of time
// stops waiting for a stalled token endpoint at once.
//
// An upstream that answers 401 has refused the token (the identity provider revoked it or rotated its signing keys,
// or the app secret was regenerated), so the kept token is dropped, if it is still the one that call carried, and the
// next call fetches a new one instead of failing until the token expires. A 401 to a call that carried an older token
// leaves a newer one alone. The refused call is not sent again, since its body may not be replayable: its 401 comes
// back to the caller as it is.
//
// AuthStyle is left as conf sets it. At its zero value (auto-detect), until a try succeeds, x/oauth2 sends the client
// credentials in the Authorization header and, when that fails, sends them again as form params. Both tries run on
// the one fetch context, so together they take at most tokenTimeout. x/oauth2's own token source is not used: it keeps
// the context it was built with (Background), so a call waiting behind its fetch could not stop when its own context
// ends, and each of its two tries would run to the token client's timeout.
func NewBearerClient(conf clientcredentials.Config, timeout, tokenTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &tokenTransport{
			base:         http.DefaultTransport,
			conf:         conf,
			client:       &http.Client{Timeout: tokenTimeout, CheckRedirect: RefuseRedirects},
			tokenTimeout: tokenTimeout,
		},
		CheckRedirect: RefuseRedirects,
		Timeout:       timeout,
	}
}

// tokenTransport puts the bearer token on every request (see NewBearerClient).
type tokenTransport struct {
	base         http.RoundTripper
	conf         clientcredentials.Config
	client       *http.Client  // makes the token calls: a timeout of its own, no redirects
	tokenTimeout time.Duration // bounds one fetch, both of x/oauth2's tries included

	mu    sync.Mutex // guards tok and fetch; never held while a fetch runs
	tok   *oauth2.Token
	fetch *tokenFetch // the fetch in flight, or nil
}

// tokenFetch is one token fetch, shared by every call that needs the token while it runs.
type tokenFetch struct {
	done chan struct{} // closed once tok and err are set
	tok  *oauth2.Token
	err  error
}

// RoundTrip implements http.RoundTripper.
func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.token(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper closes the body on every path
		}
		return nil, err
	}
	signed := req.Clone(req.Context()) // a RoundTripper does not change the request it is given
	tok.SetAuthHeader(signed)
	resp, err := t.base.RoundTrip(signed)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.drop(tok)
	}
	return resp, err
}

// drop forgets tok, which the upstream refused with a 401, so the next call fetches a new token. It clears the kept
// token only while it is still tok: a call refused with an older token, whose answer comes after a newer one was
// fetched, must not throw the newer one away.
func (t *tokenTransport) drop(tok *oauth2.Token) {
	t.mu.Lock()
	if t.tok == tok {
		t.tok = nil
	}
	t.mu.Unlock()
}

// token returns the kept token while it is valid (x/oauth2 treats one within ten seconds of its expiry as expired).
// Otherwise it starts a fetch, or joins the one in flight, and waits for it while ctx lasts; when ctx ends first it
// returns ctx's error and the fetch carries on for the other callers (see NewBearerClient).
func (t *tokenTransport) token(ctx context.Context) (*oauth2.Token, error) {
	t.mu.Lock()
	if t.tok.Valid() {
		tok := t.tok
		t.mu.Unlock()
		return tok, nil
	}
	f := t.fetch
	if f == nil {
		f = &tokenFetch{done: make(chan struct{})}
		t.fetch = f
		go t.run(ctx, f)
	}
	t.mu.Unlock()
	select {
	case <-f.done:
		return f.tok, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run fetches a token for f, keeps it when the fetch succeeds, and ends f. The fetch is shared by every caller, so
// one caller's cancel or short deadline (a health probe) must not decide it: it runs on ctx's values (the correlation
// id) but not its cancellation or deadline, and is bounded by tokenTimeout. A refused fetch is returned as
// tokenFailure makes it, which carries no response text; any other failure (a transport error, a timeout) is returned
// as it is and carries none. A failure is not kept: the next call starts a new fetch.
func (t *tokenTransport) run(ctx context.Context, f *tokenFetch) {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.tokenTimeout)
	defer cancel()
	tok, err := t.conf.Token(context.WithValue(fctx, oauth2.HTTPClient, t.client))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			err = tokenFailure(re)
		}
		tok = nil
	}
	t.mu.Lock()
	if err == nil {
		t.tok = tok
	}
	t.fetch = nil
	t.mu.Unlock()
	f.tok, f.err = tok, err
	close(f.done)
}

// maxCodeLen bounds the error code a failed token fetch reports.
const maxCodeLen = 64

// tokenFailure is a refused token fetch as the logs may see it: the status and the RFC 6749 error code, and never
// the response body or the error_description, which are the identity provider's text (oauth2.RetrieveError's own text
// holds both). The Swag Store logs an upstream error as it is, so the text of this one is all a log line shows. A
// code that is not a plain token (letters, digits, "_", "." and "-", up to maxCodeLen) is left out.
func tokenFailure(re *oauth2.RetrieveError) error {
	status := 0
	if re.Response != nil {
		status = re.Response.StatusCode
	}
	if plainCode(re.ErrorCode) {
		return fmt.Errorf("token endpoint returned %d (%s)", status, re.ErrorCode)
	}
	return fmt.Errorf("token endpoint returned %d", status)
}

func plainCode(s string) bool {
	if s == "" || len(s) > maxCodeLen {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}
