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
	"strings"
	"testing"
	"time"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
)

const emulatorKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// EVIDENCE_ACCOUNT_URL unset means no storage at all; set, the client is built from the settings and calls
// nothing yet.
func TestEvidenceClientFromConfig(t *testing.T) {
	off, err := newEvidenceClient(EvidenceConfig{Container: "rewards-evidence"}, time.Second)
	if err != nil || off.Health() != evidence.HealthNotConfigured {
		t.Fatalf("unset = %v, %v", off.Health(), err)
	}
	if off.ReadURL(context.Background(), "claims/6ccd780c-baba-1026-9564-5b8c656024db/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d.pdf", "a.pdf", evidence.ReadTTL) != nil {
		t.Fatal("storage that is off signed a URL")
	}

	// The emulator: the account URL, the container and the key all arrive, so a URL names them.
	emu, err := newEvidenceClient(EvidenceConfig{
		AccountURL: "http://127.0.0.1:10000/devstoreaccount1", Container: "my-evidence", AccountKey: emulatorKey,
	}, time.Second)
	if err != nil || emu.Health() != evidence.HealthOK {
		t.Fatalf("emulator = %v, %v", emu.Health(), err)
	}
	u := emu.ReadURL(context.Background(), "claims/6ccd780c-baba-1026-9564-5b8c656024db/2027/03/0192f3c4-7d1e-7a40-9b2c-5e8f1a2b3c4d.pdf", "a.pdf", evidence.ReadTTL)
	if u == nil || !strings.HasPrefix(*u, "http://127.0.0.1:10000/devstoreaccount1/my-evidence/claims/6ccd780c-baba-1026-9564-5b8c656024db/2027/03/") {
		t.Fatalf("emulator URL = %v", u)
	}

	// Entra identities need a key from Azure first (Start fetches it), so nothing is signed yet.
	for name, ev := range map[string]EvidenceConfig{
		"managed identity": {AccountURL: "https://acc.blob.core.windows.net", Container: "rewards-evidence"},
		"app registration": {AccountURL: "https://acc.blob.core.windows.net", Container: "rewards-evidence", TenantID: "t", ClientID: "c", ClientSecret: "s"},
	} {
		c, err := newEvidenceClient(ev, time.Second)
		if err != nil || c.Health() != evidence.HealthKeyMissing {
			t.Errorf("%s = %v, %v", name, c.Health(), err)
		}
	}

	if _, err := newEvidenceClient(EvidenceConfig{AccountURL: "http://127.0.0.1:10000/devstoreaccount1", Container: "my-evidence", AccountKey: "***"}, time.Second); err == nil {
		t.Error("a malformed account key was accepted")
	}
}
