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
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// NewBearerClient is the client of an upstream that is called with a client-credentials bearer token (the email
// service, HR, transaction-service). timeout bounds one call, the token call included, and tokenTimeout bounds one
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
// and otherwise fetches a new one. A failed fetch is returned as it is, so apierror.LogSafe finds the oauth2 error
// code in it and never the response text.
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
		return nil, err
	}
	t.tok = tok
	return tok, nil
}
