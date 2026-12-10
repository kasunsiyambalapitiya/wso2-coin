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

// Package httpsectest holds the token endpoint fakes that tests of the clients
// httpsec.NewBearerClient builds share.
package httpsectest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

// Token is the access token TokenEndpoint hands out.
const Token = "svc-token"

// TokenEndpoint serves a client-credentials token, valid for expiresIn seconds, at /token, and counts the fetches in
// fetches. Any other path is the service: it checks that the call carries the token as its bearer.
func TokenEndpoint(t testing.TB, expiresIn int, fetches *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fetches.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"`+Token+`","token_type":"Bearer","expires_in":`+strconv.Itoa(expiresIn)+`}`)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+Token {
			t.Errorf("Authorization = %q", got)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Hanging is a token endpoint that answers nothing until the caller gives up (or the test ends).
type Hanging struct {
	URL   string        // the token URL
	Calls *atomic.Int32 // the calls it got
	// Entered receives once a call has arrived. It is buffered and the endpoint never blocks on it, so a test that
	// does not wait for it loses nothing.
	Entered <-chan struct{}
}

// HangingTokenEndpoint starts a Hanging token endpoint, closed when the test ends.
func HangingTokenEndpoint(t testing.TB) *Hanging {
	t.Helper()
	calls := new(atomic.Int32)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return &Hanging{URL: srv.URL, Calls: calls, Entered: entered}
}
