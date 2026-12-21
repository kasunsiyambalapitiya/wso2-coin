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
		"claimWindowDays": float64(0), "evidenceRetentionDays": float64(45), "maxWaitingClaims": float64(20), "readsPerMinute": float64(120),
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

// DB_TLS=false that clears a tls= of DATABASE_URL is a warning; DB_TLS=false with no tls= asked for is not. Both are
// for a database on this machine: elsewhere loadConfig refuses DB_TLS=false (TestConfigDBTLSOffNeedsALocalDatabase).
func TestLogSecuritySettingsWarnsOnTLSOverride(t *testing.T) {
	for _, tc := range []struct {
		dsn      string
		wantWarn bool
		host     string
	}{
		{"app:pw@tcp(127.0.0.1:3306)/rewards?tls=true", true, "127.0.0.1"},
		{"app:pw@tcp(localhost:3306)/rewards?tls=skip-verify", true, "localhost"},
		{"app:pw@unix(/var/run/mysqld/mysqld.sock)/rewards?tls=true", true, ""},
		{"app:pw@tcp(127.0.0.1:3306)/rewards", false, "127.0.0.1"},
		{"app:pw@tcp(127.0.0.1:3306)/rewards?tls=false", false, "127.0.0.1"},
	} {
		env := baseEnv()
		delete(env, "DB_HOST")
		env["DATABASE_URL"], env["DB_TLS"] = tc.dsn, "false"
		cfg, err := loadConfig(envFunc(env))
		if err != nil {
			t.Fatalf("%s: %v", tc.dsn, err)
		}
		logs := captureJSON(t)
		logSecuritySettings(cfg)
		got := logs()
		warned := len(got) == 2 && got[1]["level"] == "WARN" && strings.Contains(got[1]["msg"].(string), "DB_TLS=false") && got[1]["dbHost"] == tc.host
		if warned != tc.wantWarn || cfg.DB.TLS != "off" {
			t.Errorf("%s: log %v, TLS %q; want a warning: %v, TLS off", tc.dsn, got, cfg.DB.TLS, tc.wantWarn)
		}
	}
}

// Outside production an unset REWARDS_PRODUCTION_HOSTS is one WARN at startup, naming the setting and the environment:
// the upstreams cannot be checked against production's. A list, or production (which ignores the setting), is silent.
func TestWarnNoProductionHosts(t *testing.T) {
	for _, tc := range []struct {
		environment string
		hosts       []string
		wantWarn    bool
	}{
		{"local", nil, true},
		{"dev", nil, true},
		{"stage", nil, true},
		{"stage", []string{"ts.prod.example"}, false},
		{"dev", []string{"ts.prod.example", "hr.prod.example"}, false},
		{"production", nil, false},
	} {
		logs := captureJSON(t)
		warnNoProductionHosts(&Config{Environment: tc.environment, ProductionHosts: tc.hosts})
		got := logs()
		warned := len(got) == 1 && got[0]["level"] == "WARN" && strings.Contains(got[0]["msg"].(string), "REWARDS_PRODUCTION_HOSTS") &&
			got[0]["environment"] == tc.environment
		if warned != tc.wantWarn || (!tc.wantWarn && len(got) != 0) {
			t.Errorf("%s with %d hosts: log %v, want one WARN: %v", tc.environment, len(tc.hosts), got, tc.wantWarn)
		}
	}
}

// security_settings says the environment and whether the production-host check is on, with the number of hosts and
// never the hosts. In production the check is off, whatever the list says.
func TestLogSecuritySettingsEnvironment(t *testing.T) {
	for _, tc := range []struct {
		environment string
		hosts       string
		wantCheck   bool
		wantCount   float64
	}{
		{"stage", "ts.prod.example, hr.prod.example", true, 2},
		{"dev", "", false, 0},
		{"local", "ts.prod.example", true, 1},
		{"production", "ts.prod.example, hr.prod.example", false, 0},
	} {
		env := baseEnv()
		env["REWARDS_ENVIRONMENT"] = tc.environment
		env["REWARDS_PRODUCTION_HOSTS"] = tc.hosts
		cfg, err := loadConfig(envFunc(env))
		if err != nil {
			t.Fatalf("%s: %v", tc.environment, err)
		}
		logs := captureJSON(t)
		logSecuritySettings(cfg)
		got := logs()
		if len(got) != 1 || got[0]["msg"] != "security_settings" {
			t.Fatalf("%s: log = %v, want one security_settings line", tc.environment, got)
		}
		l := got[0]
		if l["environment"] != tc.environment || l["productionHostCheck"] != tc.wantCheck || l["productionHostCount"] != tc.wantCount {
			t.Errorf("%s: environment %v, productionHostCheck %v, productionHostCount %v; want %s, %v, %v",
				tc.environment, l["environment"], l["productionHostCheck"], l["productionHostCount"], tc.environment, tc.wantCheck, tc.wantCount)
		}
		if raw, _ := json.Marshal(l); strings.Contains(string(raw), "prod.example") {
			t.Errorf("%s: security_settings names a production host: %s", tc.environment, raw)
		}
	}
}
