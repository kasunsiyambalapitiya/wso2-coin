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
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// NewBearerClient is the client of an upstream that is called with a client-credentials bearer token (transaction-
// service, HR, the email service). timeout bounds one call, the token call included, and tokenTimeout bounds one
// call to the token endpoint. Neither the token call, which carries the client credentials, nor the service call,
// which carries the bearer, follows a redirect. It contacts nothing when built.
//
// The token is kept while it is valid and fetched again on the context of the call that needs it, so a call that is
// cancelled (a request that went away, a job run cancelled at a shutdown) or that runs out of time stops waiting for
// a stalled token endpoint at once. x/oauth2's own token source keeps the context it was built with, which cannot be
// a call's (it would be Background, and the token call would run to its own timeout, twice, since oauth2 retries a
// failed call with the other auth style); so it is not used.
func NewBearerClient(conf clientcredentials.Config, timeout, tokenTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &tokenTransport{
			base:   http.DefaultTransport,
			conf:   conf,
			client: &http.Client{Timeout: tokenTimeout, CheckRedirect: RefuseRedirects},
			gate:   make(chan struct{}, 1),
		},
		CheckRedirect: RefuseRedirects,
		Timeout:       timeout,
	}
}

// tokenTransport puts the bearer token on every request (see NewBearerClient).
type tokenTransport struct {
	base   http.RoundTripper
	conf   clientcredentials.Config
	client *http.Client // makes the token calls: a timeout of its own, no redirects

	// gate guards tok. It is a channel, not a mutex, so that a call waiting behind another one's token fetch can stop
	// waiting when its own context ends.
	gate chan struct{}
	tok  *oauth2.Token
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
	return t.base.RoundTrip(signed)
}

// token returns the kept token while it is valid (x/oauth2 treats one within ten seconds of its expiry as expired),
// and otherwise fetches a new one. A failed fetch is returned as tokenFailure makes it, which carries no response
// text; any other failure (a transport error, a cancellation, a timeout) is returned as it is and carries none.
func (t *tokenTransport) token(ctx context.Context) (*oauth2.Token, error) {
	select {
	case t.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-t.gate }()
	if t.tok.Valid() {
		return t.tok, nil
	}
	tok, err := t.conf.Token(context.WithValue(ctx, oauth2.HTTPClient, t.client))
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return nil, tokenFailure(re)
		}
		return nil, err
	}
	t.tok = tok
	return tok, nil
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
