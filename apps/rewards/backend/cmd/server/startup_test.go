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
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// captureJSON sends the default logger's lines to a buffer as JSON for the test, and returns them parsed.
func captureJSON(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("log line %q: %v", line, err)
			}
			out = append(out, m)
		}
		buf.Reset()
		return out
	}
}

// TM-7, TM-12: one security_settings line says what an environment runs with, and nothing secret: no password,
// client secret or key, no person's address, no whole wallet address.
func TestLogSecuritySettings(t *testing.T) {
	env := emailEnv()
	env["AUTH_PEOPLE_OPS_GROUPS"] = "po-a, po-b"
	env["REWARDS_HOUSE_APPROVER_GROUPS"] = "3:phoenix-organizers"
	env["REWARDS_PEOPLE_OPS_EMAIL"] = "people-ops@example.com"
	env["EMAIL_DEBUG_RECIPIENTS"] = "dev@example.com, qa@example.com"
	env["EVIDENCE_ACCOUNT_URL"] = "https://evidence.example.com"
	env["AZURE_TENANT_ID"], env["AZURE_CLIENT_ID"], env["AZURE_CLIENT_SECRET"] = "t", "c", "azure-secret"
	env["REWARDS_EVIDENCE_RETENTION_DAYS"] = "45"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	logs := captureJSON(t)
	logSecuritySettings(cfg)
	got := logs()
	if len(got) != 1 || got[0]["msg"] != "security_settings" || got[0]["level"] != "INFO" {
		t.Fatalf("log = %v, want one security_settings INFO line", got)
	}
	l := got[0]
	for key, want := range map[string]any{
		"listenHost": "all", "tokenValidator": true, "issuer": "https://idp.example", "jwksHost": "idp.example",
		"dbHost": "db.example", "dbName": "hris_rewards", "dbTLS": "on", "oauth2ClientId": "cid",
		"oauth2TokenHost": "idp.example", "transactionServiceHost": "ts.example", "webHost": "one.example",
		"evidenceContainer": "rewards-evidence",
		"hrHost":            "hr.example", "treasuryWalletEnding": "0001", "jobs": true, "email": true,
		"emailRedirectRecipients": float64(2), "evidence": true, "evidenceHost": "evidence.example.com",
		"claimWindowDays": float64(0), "evidenceRetentionDays": float64(45),
	} {
		if l[key] != want {
			t.Errorf("%s = %v, want %v", key, l[key], want)
		}
	}
	for _, key := range []string{"hrClientId", "hrTokenHost"} {
		if _, ok := l[key]; ok {
			t.Errorf("%s logged although HR uses the shared client", key)
		}
	}
	raw, _ := json.Marshal(l)
	for _, secret := range []string{"secret", "pw", "@example.com", cfg.TreasuryWallet} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("security_settings holds %q: %s", secret, raw)
		}
	}
}

// DB_TLS=false that clears a tls= of DATABASE_URL is a warning; DB_TLS=false with no tls= asked for is not.
func TestLogSecuritySettingsWarnsOnTLSOverride(t *testing.T) {
	for dsn, wantWarn := range map[string]bool{
		"app:pw@tcp(db.example:3306)/rewards?tls=true":        true,
		"app:pw@tcp(db.example:3306)/rewards?tls=skip-verify": true,
		"app:pw@tcp(db.example:3306)/rewards":                 false,
		"app:pw@tcp(db.example:3306)/rewards?tls=false":       false,
	} {
		env := baseEnv()
		delete(env, "DB_HOST")
		env["DATABASE_URL"], env["DB_TLS"] = dsn, "false"
		cfg, err := loadConfig(envFunc(env))
		if err != nil {
			t.Fatal(err)
		}
		logs := captureJSON(t)
		logSecuritySettings(cfg)
		got := logs()
		warned := len(got) == 2 && got[1]["level"] == "WARN" && strings.Contains(got[1]["msg"].(string), "DB_TLS=false") && got[1]["dbHost"] == "db.example"
		if warned != wantWarn || cfg.DB.TLS != "off" {
			t.Errorf("%s: log %v, TLS %q; want a warning: %v, TLS off", dsn, got, cfg.DB.TLS, wantWarn)
		}
	}
}
