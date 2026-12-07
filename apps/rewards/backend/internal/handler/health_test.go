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

package handler

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthLive(t *testing.T) {
	h := NewHealthHandler(nil)
	rec := do(testRouter(nil, http.MethodGet, "/health", h.Live), http.MethodGet, "/health", "")
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("live = %d %q", rec.Code, rec.Body.String())
	}
}

func TestHealthDependenciesCachedFor10s(t *testing.T) {
	var calls atomic.Int32
	h := NewHealthHandler([]Probe{
		{Name: "database", Check: func(context.Context) string { calls.Add(1); return StatusOK }},
		{Name: "evidence", Check: func(context.Context) string { return StatusNotConfigured }},
	})
	now := time.Unix(0, 0)
	h.now = func() time.Time { return now }
	r := testRouter(nil, http.MethodGet, "/health/dependencies", h.Dependencies)

	rec := do(r, http.MethodGet, "/health/dependencies", "")
	body := decode[map[string]string](t, rec)
	if rec.Code != 200 || body["database"] != "ok" || body["evidence"] != "not_configured" {
		t.Fatalf("deps = %d %v", rec.Code, body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	do(r, http.MethodGet, "/health/dependencies", "")
	if calls.Load() != 1 {
		t.Fatalf("not cached: %d probe calls", calls.Load())
	}
	now = now.Add(11 * time.Second)
	do(r, http.MethodGet, "/health/dependencies", "")
	if calls.Load() != 2 {
		t.Fatalf("cache never expires: %d", calls.Load())
	}
}

func TestHealthDependenciesFailureIs503AndProbesTimeOut(t *testing.T) {
	h := NewHealthHandler([]Probe{
		{Name: "evidence", Check: func(context.Context) string { return "refused" }},
		{Name: "hrEntity", Check: func(ctx context.Context) string { <-ctx.Done(); return StatusError }},
	})
	h.timeout = 50 * time.Millisecond
	start := time.Now()
	rec := do(testRouter(nil, http.MethodGet, "/x", h.Dependencies), http.MethodGet, "/x", "")
	if rec.Code != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Fatalf("deps = %d after %v", rec.Code, time.Since(start))
	}
	body := decode[map[string]string](t, rec)
	if body["evidence"] != "refused" || body["hrEntity"] != "error" {
		t.Fatalf("body = %v", body)
	}
}

func TestErrProbe(t *testing.T) {
	ok := ErrProbe("database", func(context.Context) error { return nil })
	bad := ErrProbe("database", func(context.Context) error { return context.DeadlineExceeded })
	if ok.Name != "database" || ok.Check(context.Background()) != StatusOK || bad.Check(context.Background()) != StatusError {
		t.Fatal("ErrProbe must map nil to ok and an error to error")
	}
}

// A probe that ignores its context (a cold oauth2 token fetch runs on its own background context) must not
// hold the health answer past the probe deadline: the deadline records an error and the answer goes out.
func TestHealthProbeThatIgnoresItsContextCannotOverrunTheDeadline(t *testing.T) {
	h := NewHealthHandler([]Probe{
		{Name: "stuck", Check: func(context.Context) string { time.Sleep(time.Second); return StatusOK }},
		{Name: "fast", Check: func(context.Context) string { return StatusOK }},
	})
	h.timeout = 50 * time.Millisecond
	start := time.Now()
	got := h.result(context.Background())
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("result took %v with a 50ms probe timeout", took)
	}
	if got["stuck"] != StatusError || got["fast"] != StatusOK {
		t.Fatalf("result = %v, want stuck=error fast=ok", got)
	}
}
