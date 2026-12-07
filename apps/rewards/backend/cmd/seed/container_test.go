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
	"strings"
	"sync"
	"testing"
)

const emulatorKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// emulator stands in for Azurite: it answers every request with status and records "METHOD path?query".
func emulator(t *testing.T, status int, code string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if code != "" {
			w.Header().Set("x-ms-error-code", code)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The seed creates the evidence container in the local emulator, as the Swag Store's seed does for photos. It
// does so only with EVIDENCE_ACCOUNT_KEY (which the server accepts only on loopback).
func TestEvidenceContainerCreatedInTheEmulator(t *testing.T) {
	srv, seen := emulator(t, http.StatusCreated, "")
	account := srv.URL + "/devstoreaccount1"

	if err := evidenceContainer(context.Background(), env(map[string]string{"EVIDENCE_ACCOUNT_URL": account, "EVIDENCE_ACCOUNT_KEY": emulatorKey})); err != nil {
		t.Fatal(err)
	}
	got := seen()
	if len(got) != 1 || !strings.HasPrefix(got[0], "PUT /devstoreaccount1/rewards-evidence?") || !strings.Contains(got[0], "restype=container") {
		t.Fatalf("requests = %v, want one create of the default container rewards-evidence", got)
	}

	if err := evidenceContainer(context.Background(), env(map[string]string{
		"EVIDENCE_ACCOUNT_URL": account, "EVIDENCE_ACCOUNT_KEY": emulatorKey, "EVIDENCE_CONTAINER": "my-evidence",
	})); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) != 2 || !strings.HasPrefix(got[1], "PUT /devstoreaccount1/my-evidence?") {
		t.Fatalf("requests = %v, want the container named by EVIDENCE_CONTAINER", got)
	}
}

func TestEvidenceContainerSkippedWithoutAKey(t *testing.T) {
	srv, seen := emulator(t, http.StatusCreated, "")
	account := srv.URL + "/devstoreaccount1"
	for name, e := range map[string]map[string]string{
		"nothing set":       {},
		"no account URL":    {"EVIDENCE_ACCOUNT_KEY": emulatorKey},
		"no key (in Azure)": {"EVIDENCE_ACCOUNT_URL": account},
	} {
		if err := evidenceContainer(context.Background(), env(e)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := seen(); len(got) != 0 {
		t.Fatalf("requests = %v, want none", got)
	}
}

// A key with a real account URL is refused before anything is sent.
func TestEvidenceContainerRefusesAKeyOffLoopback(t *testing.T) {
	err := evidenceContainer(context.Background(), env(map[string]string{
		"EVIDENCE_ACCOUNT_URL": "https://acc.blob.core.windows.net", "EVIDENCE_ACCOUNT_KEY": emulatorKey,
	}))
	if err == nil || !strings.Contains(err.Error(), "EVIDENCE_ACCOUNT_KEY") {
		t.Fatalf("err = %v, want a refusal naming EVIDENCE_ACCOUNT_KEY", err)
	}
}

func TestEvidenceContainerExistingAndFailing(t *testing.T) {
	ok := map[string]string{"EVIDENCE_ACCOUNT_KEY": emulatorKey}

	exists, _ := emulator(t, http.StatusConflict, "ContainerAlreadyExists")
	ok["EVIDENCE_ACCOUNT_URL"] = exists.URL + "/devstoreaccount1"
	if err := evidenceContainer(context.Background(), env(ok)); err != nil {
		t.Fatalf("an existing container is fine, got %v", err)
	}

	down, _ := emulator(t, http.StatusInternalServerError, "InternalError")
	ok["EVIDENCE_ACCOUNT_URL"] = down.URL + "/devstoreaccount1"
	if err := evidenceContainer(context.Background(), env(ok)); err == nil {
		t.Fatal("a failing emulator was not reported")
	}
}
