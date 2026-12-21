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
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/middleware"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

func baseEnv() map[string]string {
	return map[string]string{
		"AUTH_JWKS_ENDPOINT":           "https://idp.example/jwks",
		"AUTH_ISSUER":                  "https://idp.example",
		"AUTH_AUDIENCE":                "rewards, other",
		"DB_HOST":                      "db.example",
		"DB_USER":                      "rewards",
		"DB_PASSWORD":                  "pw",
		"DB_NAME":                      "hris_rewards",
		"OAUTH2_CLIENT_ID":             "cid",
		"OAUTH2_CLIENT_SECRET":         "secret",
		"OAUTH2_TOKEN_URL":             "https://idp.example/token",
		"TRANSACTION_SERVICE_BASE_URL": "https://ts.example",
		"HR_ENTITY_BASE_URL":           "https://hr.example/graphql",
		"REWARDS_LAUNCH_DATE":          "2027-01-01",
		"REWARDS_ENVIRONMENT":          "local", // exempt from the email rules, so a test sets only what it checks

		"REWARDS_TREASURY_WALLET_ADDRESS": "0x7265776172647374726561737572790000000001",
	}
}

func envFunc(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "8080" || cfg.ReadTimeout != 60*time.Second || cfg.UpstreamTimeout != 25*time.Second {
		t.Fatalf("server defaults: %+v", cfg)
	}
	if !cfg.Auth.ValidatorEnabled || cfg.Auth.ClockSkew != 30*time.Second {
		t.Fatalf("auth defaults: %+v", cfg.Auth)
	}
	if strings.Join(cfg.Auth.Audiences, "|") != "rewards|other" {
		t.Fatalf("audiences = %v", cfg.Auth.Audiences)
	}
	if strings.Join(cfg.Access.AllowedDomains, ",") != "wso2.com" {
		t.Fatalf("domains = %v", cfg.Access.AllowedDomains)
	}
	if !cfg.JobsEnabled || cfg.HRCacheTTL != time.Hour || cfg.HRDirectoryTTL != 24*time.Hour {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.HR.TokenURL != cfg.OAuth2TokenURL || cfg.HR.ClientID != "cid" {
		t.Fatalf("HR must default to the shared app: %+v", cfg.HR)
	}
	if cfg.TransactionService.BaseURL != "https://ts.example" || cfg.TransactionService.ClientSecret != "secret" {
		t.Fatalf("transaction service: %+v", cfg.TransactionService)
	}
	if mc, err := mysql.ParseDSN(cfg.DatabaseDSN); err != nil || mc.Loc != time.UTC {
		t.Fatalf("DSN location: %v %v", err, mc)
	}
	for _, want := range []string{"parseTime=true", "time_zone", "transaction_isolation", "sql_mode", "tls=true", "db.example:3306", "hris_rewards"} {
		if !strings.Contains(cfg.DatabaseDSN, want) {
			t.Errorf("DSN missing %q: %s", want, cfg.DatabaseDSN)
		}
	}
}

func TestLoadConfigNamesEveryMissingVar(t *testing.T) {
	_, err := loadConfig(envFunc(map[string]string{}))
	if err == nil {
		t.Fatal("empty env loaded")
	}
	for _, v := range []string{"AUTH_JWKS_ENDPOINT", "AUTH_ISSUER", "AUTH_AUDIENCE", "OAUTH2_CLIENT_ID",
		"OAUTH2_CLIENT_SECRET", "OAUTH2_TOKEN_URL", "TRANSACTION_SERVICE_BASE_URL", "HR_ENTITY_BASE_URL",
		"REWARDS_LAUNCH_DATE", "DB_HOST", "REWARDS_TREASURY_WALLET_ADDRESS", "REWARDS_ENVIRONMENT"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error does not name %s: %v", v, err)
		}
	}
}

func TestLoadConfigRejectsMalformed(t *testing.T) {
	cases := map[string]map[string]string{
		"bad port":          {"PORT": "80a"},
		"bad duration":      {"REST_READ_TIMEOUT": "fast"},
		"bad hr cache ttl":  {"HR_CACHE_TTL": "0s"},
		"bad hr dir ttl":    {"HR_DIRECTORY_TTL": "a day"},
		"http upstream":     {"TRANSACTION_SERVICE_BASE_URL": "http://ts.example"},
		"http token url":    {"OAUTH2_TOKEN_URL": "http://idp.example/token"},
		"http jwks":         {"AUTH_JWKS_ENDPOINT": "http://idp.example/jwks"},
		"validator off":     {"AUTH_TOKEN_VALIDATOR_ENABLED": "false"},
		"bad bool":          {"AUTH_TOKEN_VALIDATOR_ENABLED": "nope"},
		"bad database url":  {"DATABASE_URL": "::::"},
		"hr id without key": {"HR_ENTITY_CLIENT_ID": "hr-app"},
	}
	for name, override := range cases {
		env := baseEnv()
		for k, v := range override {
			env[k] = v
		}
		if _, err := loadConfig(envFunc(env)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// The treasury wallet is the one Rewards pays from, so the server refuses to start without it (it would otherwise
// pay from whatever wallet transaction-service reports). The low-balance warning is a whole number of coins, 1000
// unless set, 0 for none.
func TestConfigTreasury(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TreasuryWallet != "0x7265776172647374726561737572790000000001" || cfg.TreasuryLowBalance != 1000 {
		t.Errorf("defaults: wallet %q, low balance %d", cfg.TreasuryWallet, cfg.TreasuryLowBalance)
	}

	for name, unset := range map[string]string{"unset": "", "blank": "  \t"} {
		env := baseEnv()
		env["REWARDS_TREASURY_WALLET_ADDRESS"] = unset
		if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_TREASURY_WALLET_ADDRESS is required") {
			t.Errorf("%s address: err = %v, want REWARDS_TREASURY_WALLET_ADDRESS is required", name, err)
		}
	}

	for _, tc := range []struct {
		value string
		want  int
		bad   bool
	}{
		{"0", 0, false}, {"1", 1, false}, {" 2500 ", 2500, false},
		{"-1", 0, true}, {"1.5", 0, true}, {"1000 coins", 0, true}, {"many", 0, true},
	} {
		env := baseEnv()
		env["REWARDS_TREASURY_LOW_BALANCE"] = tc.value
		cfg, err := loadConfig(envFunc(env))
		switch {
		case tc.bad && (err == nil || !strings.Contains(err.Error(), "REWARDS_TREASURY_LOW_BALANCE must be a whole number of at least 0")):
			t.Errorf("low balance %q: err = %v, want REWARDS_TREASURY_LOW_BALANCE refused", tc.value, err)
		case !tc.bad && (err != nil || cfg.TreasuryLowBalance != tc.want):
			t.Errorf("low balance %q: %+v, %v; want %d", tc.value, cfg, err, tc.want)
		}
	}

	// Both at once: each variable is named, the address is not echoed.
	env := baseEnv()
	env["REWARDS_TREASURY_WALLET_ADDRESS"], env["REWARDS_TREASURY_LOW_BALANCE"] = "", "-1"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_TREASURY_WALLET_ADDRESS") || !strings.Contains(err.Error(), "REWARDS_TREASURY_LOW_BALANCE") {
		t.Errorf("both bad: err = %v, want both variables named", err)
	}
}

func TestConfigLaunchDateAndWindow(t *testing.T) {
	cases := []struct {
		name       string
		launch     *string // nil = unset
		window     string
		wantErr    string // "" = loads
		wantLaunch time.Time
		wantWindow int
	}{
		{name: "launch unset", wantErr: "REWARDS_LAUNCH_DATE"},
		{name: "launch empty", launch: ptr(""), wantErr: "REWARDS_LAUNCH_DATE"},
		{name: "launch not zero padded", launch: ptr("2027-1-1"), wantErr: "REWARDS_LAUNCH_DATE"},
		{name: "launch with time", launch: ptr("2027-01-01T00:00:00Z"), wantErr: "REWARDS_LAUNCH_DATE"},
		{name: "launch not a date", launch: ptr("2027-02-30"), wantErr: "REWARDS_LAUNCH_DATE"},
		{name: "launch ok", launch: ptr("2027-01-01"), wantLaunch: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{name: "launch trimmed", launch: ptr(" 2027-03-15 "), wantLaunch: time.Date(2027, 3, 15, 0, 0, 0, 0, time.UTC)},
		{name: "window unset", launch: ptr("2027-01-01"), wantLaunch: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), wantWindow: 0},
		{name: "window negative", launch: ptr("2027-01-01"), window: "-1", wantErr: "REWARDS_CLAIM_WINDOW_DAYS"},
		{name: "window not a number", launch: ptr("2027-01-01"), window: "ninety", wantErr: "REWARDS_CLAIM_WINDOW_DAYS"},
		{name: "window 90", launch: ptr("2027-01-01"), window: "90", wantLaunch: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), wantWindow: 90},
	}
	for _, tc := range cases {
		env := baseEnv()
		delete(env, "REWARDS_LAUNCH_DATE")
		if tc.launch != nil {
			env["REWARDS_LAUNCH_DATE"] = *tc.launch
		}
		if tc.window != "" {
			env["REWARDS_CLAIM_WINDOW_DAYS"] = tc.window
		}
		cfg, err := loadConfig(envFunc(env))
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want it to name %s", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !cfg.LaunchDate.Equal(tc.wantLaunch) || cfg.LaunchDate.Location() != time.UTC || cfg.ClaimWindowDays != tc.wantWindow {
			t.Errorf("%s: launch %v (%v) window %d, want %v window %d", tc.name, cfg.LaunchDate, cfg.LaunchDate.Location(), cfg.ClaimWindowDays, tc.wantLaunch, tc.wantWindow)
		}
	}
}

func ptr(s string) *string { return &s }

// The abuse limits of the security review: each is a whole number of at least 1 with a default, and anything else
// stops startup, naming the variable. There is no 0 for "off".
func TestConfigAbuseLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  int
		got  func(*Config) int
	}{
		{"REWARDS_MAX_WAITING_CLAIMS", 20, func(c *Config) int { return c.MaxWaitingClaims }},
		{"REWARDS_READS_PER_MINUTE", 120, func(c *Config) int { return c.ReadsPerMinute }},
	} {
		cfg, err := loadConfig(envFunc(baseEnv()))
		if err != nil || tc.got(cfg) != tc.def {
			t.Errorf("%s unset: %v, %v; want %d", tc.name, tc.got(cfg), err, tc.def)
		}
		for value, want := range map[string]int{"1": 1, " 5 ": 5, "500": 500} {
			env := baseEnv()
			env[tc.name] = value
			if cfg, err := loadConfig(envFunc(env)); err != nil || tc.got(cfg) != want {
				t.Errorf("%s=%q: %+v, %v; want %d", tc.name, value, cfg, err, want)
			}
		}
		for _, value := range []string{"0", "-1", "1.5", "ten", "20 claims"} {
			env := baseEnv()
			env[tc.name] = value
			if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), tc.name+" must be a whole number of at least 1") {
				t.Errorf("%s=%q: err = %v, want it refused", tc.name, value, err)
			}
		}
	}
}

// REWARDS_EVIDENCE_RETENTION_DAYS is how many days after a claim is approved, rejected or withdrawn its evidence files
// are deleted: 30 unless set, a whole number from 1 to 3650. There is no "off": anything else stops startup, named
// with the other problems.
func TestConfigEvidenceRetentionDays(t *testing.T) {
	cases := []struct {
		name, value string
		want        int
		wantErr     bool
	}{
		{name: "unset", want: 30},
		{name: "one day", value: "1", want: 1},
		{name: "a year", value: "365", want: 365},
		{name: "ten years", value: "3650", want: 3650},
		{name: "trimmed", value: " 45 ", want: 45},
		{name: "zero", value: "0", wantErr: true},
		{name: "negative", value: "-30", wantErr: true},
		{name: "over ten years", value: "3651", wantErr: true},
		{name: "not a number", value: "thirty", wantErr: true},
		{name: "a duration", value: "720h", wantErr: true},
		{name: "a fraction", value: "1.5", wantErr: true},
		{name: "off", value: "off", wantErr: true},
	}
	for _, tc := range cases {
		env := baseEnv()
		if tc.value != "" {
			env["REWARDS_EVIDENCE_RETENTION_DAYS"] = tc.value
		}
		cfg, err := loadConfig(envFunc(env))
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "REWARDS_EVIDENCE_RETENTION_DAYS must be a whole number from 1 to 3650") {
				t.Errorf("%s: err = %v, want it to name REWARDS_EVIDENCE_RETENTION_DAYS and its range", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if cfg.Evidence.RetentionDays != tc.want {
			t.Errorf("%s: retention %d days, want %d", tc.name, cfg.Evidence.RetentionDays, tc.want)
		}
	}

	// A bad value is named together with the other problems, not on its own.
	env := baseEnv()
	env["REWARDS_EVIDENCE_RETENTION_DAYS"] = "0"
	env["PORT"] = "80a"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_EVIDENCE_RETENTION_DAYS") || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("err = %v, want both REWARDS_EVIDENCE_RETENTION_DAYS and PORT named", err)
	}
}

// The three role variables: comma lists of token groups, and the House groups as houseId:group pairs.
func TestConfigApproverGroups(t *testing.T) {
	env := baseEnv()
	env["AUTH_PEOPLE_OPS_GROUPS"] = " po-a, po-b ,"
	env["AUTH_CATALOG_MANAGER_GROUPS"] = "cat"
	env["REWARDS_HOUSE_APPROVER_GROUPS"] = "3:house-phoenix-organizers, 4:house-griffin-organizers,3:phoenix-captains"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Access.PeopleOpsGroups, []string{"po-a", "po-b"}) {
		t.Errorf("people ops groups = %q", cfg.Access.PeopleOpsGroups)
	}
	if !reflect.DeepEqual(cfg.Access.CatalogManagerGroups, []string{"cat"}) {
		t.Errorf("catalog manager groups = %q", cfg.Access.CatalogManagerGroups)
	}
	wantHouses := map[int][]string{3: {"house-phoenix-organizers", "phoenix-captains"}, 4: {"house-griffin-organizers"}}
	if !reflect.DeepEqual(cfg.Access.HouseGroups, wantHouses) {
		t.Errorf("house groups = %v, want %v", cfg.Access.HouseGroups, wantHouses)
	}

	cfg, err = loadConfig(envFunc(baseEnv()))
	if err != nil {
		t.Fatalf("all three unset: %v", err)
	}
	if len(cfg.Access.PeopleOpsGroups) != 0 || len(cfg.Access.CatalogManagerGroups) != 0 || len(cfg.Access.HouseGroups) != 0 {
		t.Errorf("all three unset gave groups: %+v", cfg.Access)
	}
}

func TestConfigHouseApproverGroupsMalformed(t *testing.T) {
	for _, raw := range []string{"3", "x:g", "0:g", "3:", "-1:g", "+3:g", "3.5:g", ":g", " :g", "3: ", "3:a,x:b", "99999999999999999999:g"} {
		env := baseEnv()
		env["REWARDS_HOUSE_APPROVER_GROUPS"] = raw
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "REWARDS_HOUSE_APPROVER_GROUPS") {
			t.Errorf("%q: err = %v, want one naming REWARDS_HOUSE_APPROVER_GROUPS", raw, err)
		}
	}
	// One bad variable does not hide another: both are named.
	env := baseEnv()
	env["REWARDS_HOUSE_APPROVER_GROUPS"] = "x:g"
	env["REWARDS_LAUNCH_DATE"] = "soon"
	if _, err := loadConfig(envFunc(env)); err == nil ||
		!strings.Contains(err.Error(), "REWARDS_HOUSE_APPROVER_GROUPS") || !strings.Contains(err.Error(), "REWARDS_LAUNCH_DATE") {
		t.Errorf("err = %v, want both variables named", err)
	}
}

func TestParseHouseGroups(t *testing.T) {
	cases := map[string]map[int][]string{
		"":                        {},
		" , ":                     {},
		"3:a":                     {3: {"a"}},
		" 3 : a , 12:b ,":         {3: {"a"}, 12: {"b"}},
		"3:a,3:a,3:b":             {3: {"a", "b"}},
		"3:a,4:a":                 {3: {"a"}, 4: {"a"}},
		"03:a":                    {3: {"a"}},
		"3:ldap:house-organizers": {3: {"ldap:house-organizers"}},
	}
	for raw, want := range cases {
		got, err := parseHouseGroups(raw)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseHouseGroups(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
}

// emailEnv is baseEnv with email switched on.
func emailEnv() map[string]string {
	env := baseEnv()
	env["EMAIL_BASE_URL"] = "https://email.example"
	env["EMAIL_FROM_ADDRESS"] = "rewards@example.com"
	env["REWARDS_WEB_URL"] = "https://one.example"
	return env
}

// Email is optional and off by default: no base URL, nothing else needed.
func TestConfigEmailOffByDefault(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Email.BaseURL != "" || cfg.EmailFromAddress != "" || cfg.WebURL != "" || cfg.PeopleOpsEmail != "" ||
		len(cfg.EmailDebug) != 0 || len(cfg.HouseApproverEmails) != 0 {
		t.Fatalf("email defaults: %+v", cfg)
	}
}

// With EMAIL_BASE_URL set the sender address and the link base are required, and every problem is named at once.
func TestConfigEmail(t *testing.T) {
	cfg, err := loadConfig(envFunc(emailEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Email.BaseURL != "https://email.example" || cfg.EmailFromAddress != "rewards@example.com" || cfg.WebURL != "https://one.example" {
		t.Fatalf("email: %+v", cfg)
	}
	if cfg.Email.TokenURL != cfg.OAuth2TokenURL || cfg.Email.ClientID != "cid" || cfg.Email.ClientSecret != "secret" {
		t.Fatalf("email must use the shared OAuth2 app: %+v", cfg.Email)
	}

	env := baseEnv()
	env["EMAIL_BASE_URL"] = "https://email.example"
	_, err = loadConfig(envFunc(env))
	if err == nil || !strings.Contains(err.Error(), "EMAIL_FROM_ADDRESS") || !strings.Contains(err.Error(), "REWARDS_WEB_URL") {
		t.Fatalf("a base URL without a from address or a web URL: err = %v, want both named", err)
	}

	for name, tc := range map[string]struct{ key, value, want string }{
		"http web url":          {"REWARDS_WEB_URL", "http://one.example", "REWARDS_WEB_URL"},
		"web url without host":  {"REWARDS_WEB_URL", "one.example", "REWARDS_WEB_URL"},
		"web url with password": {"REWARDS_WEB_URL", "https://user:pw@one.example", "REWARDS_WEB_URL"},
		"http email service":    {"EMAIL_BASE_URL", "http://email.example", "EMAIL_BASE_URL"},
		"empty from address":    {"EMAIL_FROM_ADDRESS", " ", "EMAIL_FROM_ADDRESS"},
		"empty web url":         {"REWARDS_WEB_URL", "", "REWARDS_WEB_URL"},
	} {
		env := emailEnv()
		env[tc.key] = tc.value
		if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", name, err, tc.want)
		}
	}

	// A web URL is checked whenever it is set, and loopback http is fine for a local run.
	env = baseEnv()
	env["REWARDS_WEB_URL"] = "http://one.example"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_WEB_URL") {
		t.Errorf("http web url with email off: err = %v, want it named", err)
	}
	env = emailEnv()
	env["REWARDS_WEB_URL"] = "http://localhost:3000"
	env["EMAIL_BASE_URL"] = "http://127.0.0.1:8081"
	if cfg, err := loadConfig(envFunc(env)); err != nil || cfg.WebURL != "http://localhost:3000" {
		t.Errorf("loopback http: %v, %v", cfg, err)
	}
}

// EMAIL_FROM_ADDRESS goes through the one address rule (the outbox's and the other recipient settings'): one plain
// ASCII address. A setting the email service would refuse stops startup instead of failing every send. The error
// names the variable and never the value. A good address is kept as written, since the service matches its
// pre-approved sender and the case of it is not ours to change.
func TestConfigEmailFromAddressIsChecked(t *testing.T) {
	for name, bad := range map[string]string{
		"not an address":   "rewards-at-wso2",
		"two addresses":    "rewards@example.com, other@example.com",
		"a display name":   "Rewards <rewards@example.com>",
		"a quoted name":    `"Rewards" rewards@example.com`,
		"non-ASCII":        "rëwards@example.com",
		"no domain":        "rewards@",
		"a trailing token": "rewards@example.com;secret",
	} {
		env := emailEnv()
		env["EMAIL_FROM_ADDRESS"] = bad
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "EMAIL_FROM_ADDRESS") {
			t.Errorf("%s: err = %v, want EMAIL_FROM_ADDRESS named", name, err)
			continue
		}
		for _, leak := range []string{bad, "rewards@example.com", "secret", "Rewards"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: the error echoes %q: %v", name, leak, err)
			}
		}
	}

	env := emailEnv()
	env["EMAIL_FROM_ADDRESS"] = " Rewards@example.com "
	if cfg, err := loadConfig(envFunc(env)); err != nil || cfg.EmailFromAddress != "Rewards@example.com" {
		t.Errorf("a good address: %q, %v; want it kept as written, trimmed", cfg.EmailFromAddress, err)
	}

	// With email off the setting is not read at all, so a leftover bad value does not stop startup.
	env = baseEnv()
	env["EMAIL_FROM_ADDRESS"] = "not an address"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Errorf("email off with a leftover EMAIL_FROM_ADDRESS: %v", err)
	}
}

// REWARDS_WEB_URL is the base of the links: a path is added to it, so a query or a fragment would swallow the
// path. It is refused whenever it is set, as EVIDENCE_ACCOUNT_URL refuses a query.
func TestConfigWebURLTakesNoQueryOrFragment(t *testing.T) {
	for name, bad := range map[string]string{
		"a query":          "https://one.example/?lang=en",
		"a fragment":       "https://one.example/#top",
		"a path and query": "https://one.example/rewards?x=1",
		"an empty query":   "https://one.example/?",
		"an empty hash":    "https://one.example/#",
	} {
		for _, env := range []map[string]string{emailEnv(), baseEnv()} { // email on, and off
			env["REWARDS_WEB_URL"] = bad
			_, err := loadConfig(envFunc(env))
			if err == nil || !strings.Contains(err.Error(), "REWARDS_WEB_URL") || !strings.Contains(err.Error(), "query") {
				t.Errorf("%s: err = %v, want REWARDS_WEB_URL refused for its query or fragment", name, err)
			}
		}
	}
	for _, good := range []string{"https://one.example", "https://one.example/", "https://one.example/rewards"} {
		env := emailEnv()
		env["REWARDS_WEB_URL"] = good
		if _, err := loadConfig(envFunc(env)); err != nil {
			t.Errorf("REWARDS_WEB_URL=%q: %v", good, err)
		}
	}
}

// The email service joins the loopback rule of a run with the token validator off.
func TestConfigEmailAndTheLoopbackRule(t *testing.T) {
	env := emailEnv()
	env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
	env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
	env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
	env["OAUTH2_TOKEN_URL"] = "http://localhost:8081/token"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "EMAIL_BASE_URL") {
		t.Fatalf("a remote email service with the validator off: err = %v, want EMAIL_BASE_URL named", err)
	}
	env["EMAIL_BASE_URL"] = "http://127.0.0.1:8081"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Fatalf("a loopback email service with the validator off: %v", err)
	}
}

// The recipients: addresses are trimmed and lower-cased at load; the mailing list of People Operations and of the
// Houses is optional (startup warns); a malformed one stops startup without echoing the address.
func TestConfigEmailRecipients(t *testing.T) {
	env := emailEnv()
	env["REWARDS_PEOPLE_OPS_EMAIL"] = "  People-Ops@EXAMPLE.com "
	env["REWARDS_HOUSE_APPROVER_EMAILS"] = "3:Phoenix@example.com, 4:griffin@EXAMPLE.com"
	env["EMAIL_DEBUG_RECIPIENTS"] = "Dev@example.com, ,qa@example.com"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PeopleOpsEmail != "people-ops@example.com" {
		t.Errorf("people ops = %q", cfg.PeopleOpsEmail)
	}
	if want := map[int]string{3: "phoenix@example.com", 4: "griffin@example.com"}; !reflect.DeepEqual(cfg.HouseApproverEmails, want) {
		t.Errorf("house emails = %v, want %v", cfg.HouseApproverEmails, want)
	}
	if want := []string{"dev@example.com", "qa@example.com"}; !reflect.DeepEqual(cfg.EmailDebug, want) {
		t.Errorf("debug recipients = %q, want %q", cfg.EmailDebug, want)
	}

	// An address the outbox would skip on every event stops startup too: non-ASCII, parentheses, brackets, a
	// backslash and control characters (the outbox's rule is repository.UsableAddress, the same one).
	for _, bad := range []string{
		"people-ops", "@example.com", "people-ops@", "a@b@example.com", "people ops@example.com", "a@example.com,b@example.com",
		"péople-ops@example.com", "people(ops)@example.com", "people[ops]@example.com", `people\ops@example.com`,
		"people-ops\x01@example.com", "people-ops\x7f@example.com", "people-ops\x00@example.com",
	} {
		env := emailEnv()
		env["REWARDS_PEOPLE_OPS_EMAIL"] = bad
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "REWARDS_PEOPLE_OPS_EMAIL") || strings.Contains(err.Error(), bad) {
			t.Errorf("%q: err = %v, want REWARDS_PEOPLE_OPS_EMAIL named and the value not echoed", bad, err)
		}
	}
	for _, bad := range []string{"3:phoenix@example.com,3:x@example.com", "3:nope"} {
		env := emailEnv()
		env["REWARDS_HOUSE_APPROVER_EMAILS"] = bad
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "REWARDS_HOUSE_APPROVER_EMAILS") {
			t.Errorf("%q: err = %v, want REWARDS_HOUSE_APPROVER_EMAILS named", bad, err)
		}
	}
}

func TestParseHouseEmails(t *testing.T) {
	good := map[string]map[int]string{
		"":                                     {},
		" , ":                                  {},
		"3:Phoenix@example.com":                {3: "phoenix@example.com"},
		" 3 : phoenix@example.com , 12:b@c.d,": {3: "phoenix@example.com", 12: "b@c.d"},
		"03:a@b.c":                             {3: "a@b.c"},
	}
	for raw, want := range good {
		got, err := parseHouseEmails(raw)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseHouseEmails(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		// An address the outbox would skip on every event is refused at startup.
		"3:léad@example.com", "3:house(3)@example.com", "3:house[3]@example.com", `3:house\3@example.com`,
		"3:house\x01@example.com", "3:house\x7f@example.com",
		"3:phoenix@example.com,3:x@example.com", // one address per House
		"3:a@b.c,3:a@b.c",                       // a House named twice is an error even when the address is the same
		"3:nope", "3", "3:", ":a@b.c", "x:a@b.c", "0:a@b.c", "-1:a@b.c", "+3:a@b.c", "3.5:a@b.c", "99999999999999999999:a@b.c",
		"3:a@b.c,4",
		"3:" + strings.Repeat("a", 320) + "@example.com", // longer than the outbox column
	} {
		got, err := parseHouseEmails(raw)
		if err == nil || !strings.Contains(err.Error(), "REWARDS_HOUSE_APPROVER_EMAILS") {
			t.Errorf("parseHouseEmails(%.40q) = %v, %v; want an error naming the variable", raw, got, err)
		}
		if err != nil && strings.Contains(raw, "@") && strings.Contains(err.Error(), "@") {
			t.Errorf("parseHouseEmails(%.40q) echoed an address: %v", raw, err)
		}
	}
}

// EMAIL_DEBUG_RECIPIENTS goes through the same address rule as the other recipient settings: a debug address the
// outbox would skip is refused at startup, naming the variable and the item's position, never the address.
func TestConfigDebugRecipientsAreChecked(t *testing.T) {
	for _, bad := range []string{
		"dev@example.com,nobody", "léad@example.com", "dev@example.com, a b@example.com", "dev(x)@example.com", `dev\x@example.com`,
		"dev@example.com,<qa@example.com>", "dev\x01@example.com", "dev@example.com,@example.com",
	} {
		for _, emailOn := range []bool{true, false} {
			env := baseEnv()
			if emailOn {
				env = emailEnv()
			}
			env["EMAIL_DEBUG_RECIPIENTS"] = bad
			_, err := loadConfig(envFunc(env))
			if err == nil || !strings.Contains(err.Error(), "EMAIL_DEBUG_RECIPIENTS") {
				t.Errorf("%q (email on %v): err = %v, want EMAIL_DEBUG_RECIPIENTS named", bad, emailOn, err)
				continue
			}
			if strings.Contains(err.Error(), "@") || strings.Contains(err.Error(), "example.com") {
				t.Errorf("%q: the error echoes an address: %v", bad, err)
			}
		}
	}
	// TM-12: a value with no address in it would turn the redirect off silently, so it stops startup too.
	for _, empty := range []string{",", " , ,", ",,"} {
		env := emailEnv()
		env["EMAIL_DEBUG_RECIPIENTS"] = empty
		if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "EMAIL_DEBUG_RECIPIENTS is set but holds no address") {
			t.Errorf("%q: err = %v, want it refused as holding no address", empty, err)
		}
	}
	env := emailEnv()
	env["EMAIL_DEBUG_RECIPIENTS"] = "   " // blank is unset: no redirect
	if cfg, err := loadConfig(envFunc(env)); err != nil || cfg.EmailDebug != nil {
		t.Errorf("blank: %v, %v; want no redirect and no error", cfg.EmailDebug, err)
	}
	env["EMAIL_DEBUG_RECIPIENTS"] = " Dev@EXAMPLE.com , ,qa@example.com,"
	if cfg, err := loadConfig(envFunc(env)); err != nil || !reflect.DeepEqual(cfg.EmailDebug, []string{"dev@example.com", "qa@example.com"}) {
		t.Errorf("good addresses: %+v, %v", cfg, err)
	}
}

// Startup says what the recipient settings leave undelivered, but only when email is on (with it off nothing is
// queued, and the server says so once): People Operations with no address, and a House that has an approver group
// but no address, whose claims then go to the People Operations address, or to nobody when that is unset too.
func TestWarnMissingRecipients(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	warnings := func() []string {
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line != "" {
				out = append(out, line)
			}
		}
		buf.Reset()
		return out
	}

	cfg := &Config{Access: handler.AccessConfig{HouseGroups: map[int][]string{3: {"g3"}, 4: {"g4"}, 5: {"g5"}}},
		HouseApproverEmails: map[int]string{4: "griffin@example.com"}}

	// Email off: nothing to warn about, however much is missing.
	warnMissingRecipients(cfg)
	if got := warnings(); len(got) != 0 {
		t.Errorf("email is off, yet warned: %q", got)
	}

	// Email on, People Operations unset: one warning for it and one for each House without an address, and the
	// Houses' say that nobody is emailed (there is no People Operations address to fall back to).
	cfg.Email.BaseURL = "https://email.example"
	warnMissingRecipients(cfg)
	got := warnings()
	if len(got) != 3 || !strings.Contains(got[0], "REWARDS_PEOPLE_OPS_EMAIL") {
		t.Fatalf("warnings = %q, want one for People Operations and one each for Houses 3 and 5", got)
	}
	if !strings.Contains(got[0], "catalog-change notices are off") {
		t.Errorf("warning %q: want it to say the catalog-change notices are off", got[0])
	}
	for i, id := range []string{"houseId=3", "houseId=5"} {
		line := got[i+1]
		if !strings.Contains(line, "level=WARN") || !strings.Contains(line, id) || !strings.Contains(line, "nobody") ||
			strings.Contains(line, "go to the People Operations address") {
			t.Errorf("warning %q: want %s and that nobody is emailed, not that the claims go to People Operations", line, id)
		}
	}
	if strings.Contains(strings.Join(got, "\n"), "houseId=4") || strings.Contains(strings.Join(got, "\n"), "@") {
		t.Errorf("warnings = %q: House 4 has an address; no warning holds one", got)
	}

	// Email on, People Operations set: only the Houses, and their claims go to the People Operations address.
	cfg.PeopleOpsEmail = "people-ops@example.com"
	warnMissingRecipients(cfg)
	got = warnings()
	if len(got) != 2 {
		t.Fatalf("warnings = %q, want one each for Houses 3 and 5", got)
	}
	for _, line := range got {
		if !strings.Contains(line, "go to the People Operations address") || strings.Contains(line, "nobody") || strings.Contains(line, "@") {
			t.Errorf("warning %q: want that the claims go to the People Operations address, with no address shown", line)
		}
	}

	// Everything set: no warning.
	cfg.HouseApproverEmails = map[int]string{3: "a@example.com", 4: "b@example.com", 5: "c@example.com"}
	warnMissingRecipients(cfg)
	if got := warnings(); len(got) != 0 {
		t.Errorf("everything set, yet warned: %q", got)
	}

	// An address for a House with no approver group is never used (People Operations decides that House's claims,
	// and the House's own address is only for a House with a group): the warning names the House, in order, and
	// never the address.
	cfg.HouseApproverEmails = map[int]string{3: "a@example.com", 4: "b@example.com", 5: "c@example.com", 9: "nine@example.com", 7: "seven@example.com"}
	warnMissingRecipients(cfg)
	got = warnings()
	if len(got) != 2 {
		t.Fatalf("warnings = %q, want one each for Houses 7 and 9, which have an address and no group", got)
	}
	for i, id := range []string{"houseId=7", "houseId=9"} {
		line := got[i]
		if !strings.Contains(line, "level=WARN") || !strings.Contains(line, id) || !strings.Contains(line, "REWARDS_HOUSE_APPROVER_GROUPS") ||
			!strings.Contains(line, "never used") || strings.Contains(line, "@") {
			t.Errorf("warning %q: want %s, the group setting named, that the address is never used, and no address", line, id)
		}
	}

	// With email off nothing is queued, so that is not said either.
	cfg.Email.BaseURL = ""
	warnMissingRecipients(cfg)
	if got := warnings(); len(got) != 0 {
		t.Errorf("email is off, yet warned: %q", got)
	}
}

func TestValidatorOffAllowedOnlyWithLoopbackUpstreams(t *testing.T) {
	env := baseEnv()
	env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
	env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
	env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
	env["OAUTH2_TOKEN_URL"] = "http://localhost:8081/token"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.ValidatorEnabled {
		t.Fatal("validator still on")
	}
}

func TestValidatorOffRejectsRemoteHRTokenURL(t *testing.T) {
	env := baseEnv()
	env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
	env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
	env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
	env["OAUTH2_TOKEN_URL"] = "http://localhost:8081/token"
	env["HR_ENTITY_TOKEN_URL"] = "https://idp.example/token"
	_, err := loadConfig(envFunc(env))
	if err == nil || !strings.Contains(err.Error(), "HR_ENTITY_TOKEN_URL") {
		t.Fatalf("err = %v, want the remote HR token URL named", err)
	}
}

// decodeOnlyEnv is baseEnv with the validator off and every upstream on this machine.
func decodeOnlyEnv() map[string]string {
	env := baseEnv()
	env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
	env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
	env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
	env["OAUTH2_TOKEN_URL"] = "http://localhost:8081/token"
	return env
}

// TM-6: with tokens decoded unchecked the server listens on 127.0.0.1 only, and the evidence storage joins the
// upstreams that must be loopback. The database may be elsewhere (debugging against Stage data); the config says
// whether it is this machine, for the startup warning. With the validator on it listens everywhere.
func TestDecodeOnlyListensOnLoopback(t *testing.T) {
	cfg, err := loadConfig(envFunc(baseEnv()))
	if err != nil || cfg.ListenHost != "" {
		t.Fatalf("validator on: ListenHost %q, %v; want every interface", cfg.ListenHost, err)
	}
	env := decodeOnlyEnv() // DB_HOST is db.example: a remote database is allowed
	cfg, err = loadConfig(envFunc(env))
	if err != nil {
		t.Fatalf("decode-only with a remote database: %v", err)
	}
	if cfg.ListenHost != "127.0.0.1" || cfg.DB.Host != "db.example" || cfg.DB.Loopback {
		t.Fatalf("decode-only: ListenHost %q, DB %+v; want 127.0.0.1 and a remote db.example", cfg.ListenHost, cfg.DB)
	}
	env["EVIDENCE_ACCOUNT_URL"] = "https://evidence.example.com"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "EVIDENCE_ACCOUNT_URL") {
		t.Fatalf("decode-only with remote evidence storage: err = %v, want EVIDENCE_ACCOUNT_URL named", err)
	}
	env["EVIDENCE_ACCOUNT_URL"] = "http://127.0.0.1:10000/devstoreaccount1"
	env["EVIDENCE_ACCOUNT_KEY"] = "a2V5"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Fatalf("decode-only with the local emulator: %v", err)
	}
	// An IPv6 address works bracketed or not, and the DSN brackets it once.
	for host, want := range map[string]struct{ host, addr string }{
		"127.0.0.1": {"127.0.0.1", "127.0.0.1:3306"},
		"localhost": {"localhost", "localhost:3306"},
		"::1":       {"::1", "[::1]:3306"},
		"[::1]":     {"::1", "[::1]:3306"},
	} {
		env := decodeOnlyEnv()
		env["DB_HOST"] = host
		cfg, err := loadConfig(envFunc(env))
		if err != nil || !cfg.DB.Loopback || cfg.DB.Host != want.host {
			t.Errorf("DB_HOST %s: DB %+v, %v; want %s, on this machine", host, cfg.DB, err, want.host)
			continue
		}
		if mc, err := mysql.ParseDSN(cfg.DatabaseDSN); err != nil || mc.Addr != want.addr {
			t.Errorf("DB_HOST %s: DSN address %v, %v; want %s", host, mc, err, want.addr)
		}
	}
	// A port in DB_HOST stops startup: it goes in DB_PORT.
	for _, host := range []string{"db.example:3306", "127.0.0.1:3306", "[::1]:3306"} {
		env := baseEnv()
		env["DB_HOST"] = host
		if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "DB_HOST must be a host name or IP address, without a port") {
			t.Errorf("DB_HOST %s: err = %v, want it refused", host, err)
		}
	}
}

// warnDecodeOnly: nothing with the validator on; with it off, one warning that names the loopback listener, and
// one more naming the database host when the database is not on this machine.
func TestWarnDecodeOnly(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	lines := func() []string {
		out := strings.Split(strings.TrimSpace(buf.String()), "\n")
		buf.Reset()
		if len(out) == 1 && out[0] == "" {
			return nil
		}
		return out
	}

	warnDecodeOnly(&Config{Auth: middleware.AuthConfig{ValidatorEnabled: true}, DB: dbSettings{Host: "db.example"}})
	if got := lines(); got != nil {
		t.Fatalf("validator on: %q, want nothing", got)
	}
	warnDecodeOnly(&Config{DB: dbSettings{Host: "127.0.0.1", Loopback: true}})
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], "level=WARN") || !strings.Contains(got[0], "127.0.0.1 only") {
		t.Fatalf("decode-only, local database: %q, want one WARN naming the loopback listener", got)
	}
	warnDecodeOnly(&Config{DB: dbSettings{Host: "db.example"}})
	if got := lines(); len(got) != 2 || !strings.Contains(got[1], "dbHost=db.example") {
		t.Fatalf("decode-only, remote database: %q, want a second WARN naming the host", got)
	}
}

func TestDatabaseURLWins(t *testing.T) {
	env := baseEnv()
	delete(env, "DB_HOST")
	env["DATABASE_URL"] = "app:pw@tcp(127.0.0.1:3306)/rewards_dev"
	env["DB_TLS"] = "false"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.DatabaseDSN, "127.0.0.1:3306") || !strings.Contains(cfg.DatabaseDSN, "parseTime=true") ||
		strings.Contains(cfg.DatabaseDSN, "tls=") {
		t.Fatalf("DSN = %s", cfg.DatabaseDSN)
	}
}

// DB_TLS=false is for a database on this machine only (localhost, a loopback address or a Unix socket). For any other
// host it stops startup in every environment, local included, with one error that names DB_TLS, the variable the host
// came from and the host, and never the user, the password or the DSN. A missing or malformed DB_HOST is reported
// once, by its own error.
func TestConfigDBTLSOffNeedsALocalDatabase(t *testing.T) {
	type dbCase struct {
		name    string
		set     map[string]string // DATABASE_URL set means DB_HOST is removed
		setting string            // "" = loads
		host    string
	}
	cases := []dbCase{
		{"DB_HOST remote", map[string]string{"DB_HOST": "db.example"}, "DB_HOST", "db.example"},
		{"DB_HOST remote, DB_TLS=0", map[string]string{"DB_HOST": "db.example", "DB_TLS": "0"}, "DB_HOST", "db.example"},
		{"DB_HOST remote, DB_TLS=no", map[string]string{"DB_HOST": "db.example", "DB_TLS": "no"}, "DB_HOST", "db.example"},
		{"DB_HOST a remote address", map[string]string{"DB_HOST": "10.1.2.3"}, "DB_HOST", "10.1.2.3"},
		{"DB_HOST a remote IPv6 address", map[string]string{"DB_HOST": "[fd00::5]"}, "DB_HOST", "fd00::5"},
		{"DATABASE_URL remote", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(db.stage.example:3306)/hris_rewards"}, "DATABASE_URL", "db.stage.example"},
		{"DATABASE_URL remote, tls= asked for", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(db.stage.example:3306)/hris_rewards?tls=true"}, "DATABASE_URL", "db.stage.example"},
		{"DB_HOST 127.0.0.1", map[string]string{"DB_HOST": "127.0.0.1"}, "", ""},
		{"DB_HOST 127.0.0.2", map[string]string{"DB_HOST": "127.0.0.2"}, "", ""},
		{"DB_HOST localhost", map[string]string{"DB_HOST": "LocalHost"}, "", ""},
		{"DB_HOST ::1", map[string]string{"DB_HOST": "::1"}, "", ""},
		{"DB_HOST [::1]", map[string]string{"DB_HOST": "[::1]"}, "", ""},
		{"DATABASE_URL on this machine", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(127.0.0.1:3306)/hris_rewards?tls=true"}, "", ""},
		{"DATABASE_URL a Unix socket", map[string]string{"DATABASE_URL": "app:s3cret-pw@unix(/var/run/mysqld/mysqld.sock)/hris_rewards"}, "", ""},
		{"DB_HOST remote, TLS on", map[string]string{"DB_HOST": "db.example", "DB_TLS": "true"}, "", ""},
	}
	for _, environment := range environments {
		for _, tc := range cases {
			env := baseEnv()
			env["REWARDS_ENVIRONMENT"] = environment
			env["DB_TLS"] = "false"
			if _, ok := tc.set["DATABASE_URL"]; ok {
				delete(env, "DB_HOST")
			}
			for k, v := range tc.set {
				env[k] = v
			}
			cfg, err := loadConfig(envFunc(env))
			if tc.setting == "" {
				if err != nil {
					t.Errorf("%s, %s: %v, want it to load", environment, tc.name, err)
				} else if tc.set["DB_TLS"] != "true" && (cfg.DB.TLS != "off" || strings.Contains(cfg.DatabaseDSN, "tls=")) {
					t.Errorf("%s, %s: TLS %q, DSN %s; want TLS off", environment, tc.name, cfg.DB.TLS, cfg.DatabaseDSN)
				}
				continue
			}
			if err == nil {
				t.Errorf("%s, %s: loaded, want DB_TLS=false refused", environment, tc.name)
				continue
			}
			msg := err.Error()
			if !strings.Contains(msg, "DB_TLS=false") || !strings.Contains(msg, tc.setting) || !strings.Contains(msg, tc.host) ||
				strings.Count(msg, "\n") != 0 {
				t.Errorf("%s, %s: err = %v, want one error naming DB_TLS=false, %s and %s", environment, tc.name, err, tc.setting, tc.host)
			}
			for _, leak := range []string{"s3cret", "app:", "@tcp", "hris_rewards", "pw"} {
				if strings.Contains(msg, leak) {
					t.Errorf("%s, %s: the error prints %q: %v", environment, tc.name, leak, err)
				}
			}
		}
	}

	// A DB_HOST that is missing, or that carries a port, is named by its own error and not also by this one.
	for _, host := range []string{"", "db.example:3306", "127.0.0.1:3306"} {
		env := baseEnv()
		env["DB_HOST"], env["DB_TLS"] = host, "false"
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "DB_HOST") || strings.Contains(err.Error(), "DB_TLS") {
			t.Errorf("DB_HOST %q: err = %v, want only the DB_HOST error", host, err)
		}
	}
}

func TestSplitComma(t *testing.T) {
	if got := strings.Join(splitComma(" a, ,b ,, c"), "|"); got != "a|b|c" {
		t.Fatalf("splitComma = %q", got)
	}
	if splitComma("") != nil {
		t.Fatal("empty must be nil")
	}
}

func TestLoadDotEnvNeverOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "# comment\nREWARDS_TEST_A=from-file\nREWARDS_TEST_B = \"quoted\"\nexport REWARDS_TEST_C=c\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REWARDS_TEST_A", "from-env")
	os.Unsetenv("REWARDS_TEST_B")
	os.Unsetenv("REWARDS_TEST_C")
	defer os.Unsetenv("REWARDS_TEST_B")
	defer os.Unsetenv("REWARDS_TEST_C")

	if err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("REWARDS_TEST_A") != "from-env" || os.Getenv("REWARDS_TEST_B") != "quoted" || os.Getenv("REWARDS_TEST_C") != "c" {
		t.Fatalf("A=%q B=%q C=%q", os.Getenv("REWARDS_TEST_A"), os.Getenv("REWARDS_TEST_B"), os.Getenv("REWARDS_TEST_C"))
	}
	if err := loadDotEnv(filepath.Join(dir, "missing.env")); err != nil {
		t.Fatalf("missing file must be fine: %v", err)
	}
}

func TestLoadDotEnvStripsOneMatchingPairOfOuterQuotes(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"double quotes keep inner single quotes", `"ab'cd'"`, `ab'cd'`},
		{"single quotes keep inner double quote", `'x"'`, `x"`},
		{"mismatched quotes stay", `"abc'`, `"abc'`},
		{"empty double-quoted pair", `""`, ``},
		{"single quote char stays", `"`, `"`},
		{"unquoted stays", `plain`, `plain`},
		{"spaces around the pair are trimmed first", `  "padded"  `, `padded`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "REWARDS_TEST_QUOTE_" + string(rune('A'+i))
			os.Unsetenv(key)
			defer os.Unsetenv(key)
			path := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(path, []byte(key+"="+tc.raw+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := loadDotEnv(path); err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv(key); got != tc.want {
				t.Fatalf("%s=%s loaded as %q, want %q", key, tc.raw, got, tc.want)
			}
		})
	}
}

func TestEvidenceConfigChecks(t *testing.T) {
	const azure = "https://evidence.example.com"
	bad := map[string]map[string]string{
		"EVIDENCE_ACCOUNT_URL query":       {"EVIDENCE_ACCOUNT_URL": azure + "?x=1"},
		"EVIDENCE_ACCOUNT_URL path":        {"EVIDENCE_ACCOUNT_URL": azure + "/acc"},
		"EVIDENCE_ACCOUNT_URL http":        {"EVIDENCE_ACCOUNT_URL": "http://evidence.example.com"},
		"EVIDENCE_CONTAINER":               {"EVIDENCE_ACCOUNT_URL": azure, "EVIDENCE_CONTAINER": "Rewards--Evidence"},
		"EVIDENCE_CONTAINER short":         {"EVIDENCE_ACCOUNT_URL": azure, "EVIDENCE_CONTAINER": "ab"},
		"EVIDENCE_ACCOUNT_KEY":             {"EVIDENCE_ACCOUNT_URL": azure, "EVIDENCE_ACCOUNT_KEY": "a2V5"},
		"EVIDENCE_ACCOUNT_KEY loopback":    {"EVIDENCE_ACCOUNT_URL": "http://127.0.0.1:10000/devstoreaccount1"},
		"AZURE_CLIENT_SECRET":              {"EVIDENCE_ACCOUNT_URL": azure, "AZURE_CLIENT_SECRET": "s"},
		"AZURE_CLIENT_SECRET no client id": {"EVIDENCE_ACCOUNT_URL": azure, "AZURE_TENANT_ID": "t", "AZURE_CLIENT_SECRET": "s"},
		"EVIDENCE_MAX_UPLOAD_BYTES":        {"EVIDENCE_MAX_UPLOAD_BYTES": "0"},
		"EVIDENCE_ORPHAN_TTL":              {"EVIDENCE_ORPHAN_TTL": "-1h"},
		"EVIDENCE_CONTAINER trailing dash": {"EVIDENCE_ACCOUNT_URL": azure, "EVIDENCE_CONTAINER": "evidence-"},
	}
	for name, extra := range bad {
		env := baseEnv()
		for k, v := range extra {
			env[k] = v
		}
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), strings.Fields(name)[0]) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	cfg, err := loadConfig(envFunc(baseEnv()))
	if err != nil {
		t.Fatal(err)
	}
	ev := cfg.Evidence
	if ev.AccountURL != "" || ev.Container != "rewards-evidence" || ev.MaxUploadBytes != 5242880 || ev.OrphanTTL != 24*time.Hour {
		t.Fatalf("defaults = %+v", ev)
	}

	for name, extra := range map[string]map[string]string{
		"emulator":         {"EVIDENCE_ACCOUNT_URL": "http://127.0.0.1:10000/devstoreaccount1", "EVIDENCE_ACCOUNT_KEY": "a2V5"},
		"app registration": {"EVIDENCE_ACCOUNT_URL": azure, "AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_CLIENT_SECRET": "s"},
		"managed identity": {"EVIDENCE_ACCOUNT_URL": azure + "/"},
		"user-assigned":    {"EVIDENCE_ACCOUNT_URL": azure, "AZURE_CLIENT_ID": "c", "EVIDENCE_CONTAINER": "evidence-2"},
		"own limits":       {"EVIDENCE_ACCOUNT_URL": azure, "EVIDENCE_MAX_UPLOAD_BYTES": "1048576", "EVIDENCE_ORPHAN_TTL": "2h"},
	} {
		env := baseEnv()
		for k, v := range extra {
			env[k] = v
		}
		cfg, err := loadConfig(envFunc(env))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if cfg.Evidence.AccountURL == "" || strings.HasSuffix(cfg.Evidence.AccountURL, "/") {
			t.Errorf("%s: evidence = %+v", name, cfg.Evidence)
		}
	}

	env := baseEnv()
	env["EVIDENCE_ACCOUNT_URL"] = azure
	env["EVIDENCE_MAX_UPLOAD_BYTES"] = "1048576"
	env["EVIDENCE_ORPHAN_TTL"] = "2h"
	cfg, err = loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Evidence.MaxUploadBytes != 1048576 || cfg.Evidence.OrphanTTL != 2*time.Hour {
		t.Fatalf("limits = %+v", cfg.Evidence)
	}
}

// The address rule of the settings is the outbox's own (repository.UsableAddress): startup accepts an address
// exactly when the outbox would queue mail to it, so a configured mailbox is never skipped on every event.
func TestMailAddressIsTheOutboxsRule(t *testing.T) {
	for _, raw := range []string{
		"lead@example.com", "  People-Ops@EXAMPLE.com ", "o'brien+tag@example.com", "a@b",
		"", "   ", "nobody", "@example.com", "lead@", "a@b@c", "a@b.c,d@e.f", "le ad@example.com", "lead\t@example.com", "mailto:a@b.c",
		"<a@b.c>", `"a"@b.c`, "léad@example.com", "É@example.com", "a(b)@c.d", "a[b]@c.d", `a\b@c.d`, "a\x00b@c.d", "a\x01b@c.d", "a\x7f@c.d",
		strings.Repeat("a", 64) + "@" + strings.Repeat("b", 252) + ".co", // 320
		strings.Repeat("a", 64) + "@" + strings.Repeat("b", 253) + ".co", // 321
	} {
		got, ok := mailAddress(raw)
		if want := repository.UsableAddress(strings.ToLower(strings.TrimSpace(raw))); ok != want {
			t.Errorf("mailAddress(%.40q) ok = %v, but the outbox's rule says %v", raw, ok, want)
		}
		if got != strings.ToLower(strings.TrimSpace(raw)) {
			t.Errorf("mailAddress(%.40q) = %q, want it trimmed and lower-cased", raw, got)
		}
	}
}

// REWARDS_ENVIRONMENT is required and is one of four lower-case names: anything else stops startup with an error that
// names the values allowed, collected with the other config errors.
func TestConfigEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, value string // value "-" = unset
		want        string // "" = refused
	}{
		{"unset", "-", ""},
		{"empty", "", ""},
		{"blank", " \t", ""},
		{"capitalised", "Production", ""},
		{"upper case", "STAGE", ""},
		{"short name", "prod", ""},
		{"another name", "staging", ""},
		{"unknown", "qa", ""},
		{"two names", "dev,stage", ""},
		{"local", "local", "local"},
		{"dev", "dev", "dev"},
		{"stage", "stage", "stage"},
		{"production", "production", "production"},
		{"trimmed", " stage ", "stage"},
	} {
		env := baseEnv()
		delete(env, "REWARDS_ENVIRONMENT")
		if tc.value != "-" {
			env["REWARDS_ENVIRONMENT"] = tc.value
		}
		cfg, err := loadConfig(envFunc(env))
		if tc.want == "" {
			if err == nil || !strings.Contains(err.Error(), "REWARDS_ENVIRONMENT") || !strings.Contains(err.Error(), "local, dev, stage, production") {
				t.Errorf("%s: err = %v, want REWARDS_ENVIRONMENT refused, naming the values allowed", tc.name, err)
			}
			continue
		}
		if err != nil || cfg.Environment != tc.want {
			t.Errorf("%s: environment %v, err %v; want %q", tc.name, cfg, err, tc.want)
		}
	}

	// It is collected with the other errors: a bad environment does not hide another bad variable.
	env := baseEnv()
	env["REWARDS_ENVIRONMENT"], env["REWARDS_LAUNCH_DATE"] = "qa", "soon"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_ENVIRONMENT") || !strings.Contains(err.Error(), "REWARDS_LAUNCH_DATE") {
		t.Errorf("err = %v, want both variables named", err)
	}
}

// The email rules of each environment: dev and stage need the debug redirect whenever email is configured, production
// refuses it, and local (the fakes) is exempt from both. A blank EMAIL_DEBUG_RECIPIENTS is unset; one that is set but
// refused for its addresses is reported once, by its own error, not also as missing. No error echoes an address.
func TestConfigEnvironmentEmailRules(t *testing.T) {
	const missing, refused = "unset EMAIL_BASE_URL", "REWARDS_ENVIRONMENT=production refuses EMAIL_DEBUG_RECIPIENTS"
	for _, tc := range []struct {
		name, environment string
		email             bool
		debug             string
		want              string // "" = loads
		notWant           string
	}{
		{name: "dev, email, no debug list", environment: "dev", email: true, want: missing},
		{name: "stage, email, no debug list", environment: "stage", email: true, want: missing},
		{name: "stage, email, blank debug list", environment: "stage", email: true, debug: "  ", want: missing},
		{name: "stage, email, a debug list with no address", environment: "stage", email: true, debug: ",", want: "holds no address", notWant: missing},
		{name: "stage, email, a bad debug list", environment: "stage", email: true, debug: "nobody", want: "item 1 is not", notWant: missing},
		{name: "dev, email, debug list", environment: "dev", email: true, debug: "qa@example.com"},
		{name: "stage, email, debug list", environment: "stage", email: true, debug: "qa@example.com, dev@example.com"},
		{name: "dev, no email, no debug list", environment: "dev"},
		{name: "stage, no email, no debug list", environment: "stage"},
		{name: "stage, no email, debug list", environment: "stage", debug: "qa@example.com"},
		{name: "production, email, debug list", environment: "production", email: true, debug: "qa@example.com", want: refused},
		{name: "production, no email, debug list", environment: "production", debug: "qa@example.com", want: refused},
		{name: "production, a debug list with no address", environment: "production", email: true, debug: ",", want: refused},
		{name: "production, email, no debug list", environment: "production", email: true},
		{name: "production, email, blank debug list", environment: "production", email: true, debug: " "},
		{name: "local, email, no debug list", environment: "local", email: true},
		{name: "local, email, debug list", environment: "local", email: true, debug: "qa@example.com"},
		{name: "local, no email, debug list", environment: "local", debug: "qa@example.com"},
	} {
		env := baseEnv()
		if tc.email {
			env = emailEnv()
		}
		env["REWARDS_ENVIRONMENT"] = tc.environment
		if tc.environment == "production" {
			env["REWARDS_PEOPLE_OPS_EMAIL"] = "people-ops@example.com" // its own rule (TestConfigProductionNeedsPeopleOpsEmail)
		}
		if tc.debug != "" {
			env["EMAIL_DEBUG_RECIPIENTS"] = tc.debug
		}
		_, err := loadConfig(envFunc(env))
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v, want it to load", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "EMAIL_DEBUG_RECIPIENTS") {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			continue
		}
		if tc.notWant != "" && strings.Contains(err.Error(), tc.notWant) {
			t.Errorf("%s: err = %v, want no %q", tc.name, err, tc.notWant)
		}
		if strings.Contains(err.Error(), "@") {
			t.Errorf("%s: the error echoes an address: %v", tc.name, err)
		}
	}
	// The missing-list error says what to do: set the list, or turn email off.
	env := emailEnv()
	env["REWARDS_ENVIRONMENT"] = "stage"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "set EMAIL_DEBUG_RECIPIENTS") || !strings.Contains(err.Error(), "unset EMAIL_BASE_URL") {
		t.Errorf("err = %v, want it to say: set EMAIL_DEBUG_RECIPIENTS, or unset EMAIL_BASE_URL", err)
	}
}

// Tokens decoded without a signature check are for local runs only: dev, stage and production refuse
// AUTH_TOKEN_VALIDATOR_ENABLED=false with an error that names the environment and the fix, even with every upstream on
// loopback (the loopback rule alone would let it start, listening where nothing reaches it). Local loads, the
// validator on loads everywhere, and an unknown environment is reported once, by its own error.
func TestConfigEnvironmentRefusesDecodeOnly(t *testing.T) {
	const refused = "requires AUTH_TOKEN_VALIDATOR_ENABLED=true"
	for _, environment := range []string{"dev", "stage", "production"} {
		env := decodeOnlyEnv()
		env["REWARDS_ENVIRONMENT"] = environment
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), "REWARDS_ENVIRONMENT="+environment+" "+refused) {
			t.Errorf("%s, decode-only: err = %v, want %q", environment, err, "REWARDS_ENVIRONMENT="+environment+" "+refused)
		}

		env = baseEnv()
		env["REWARDS_ENVIRONMENT"] = environment
		if _, err := loadConfig(envFunc(env)); err != nil {
			t.Errorf("%s, validator on: %v, want it to load", environment, err)
		}
	}

	if _, err := loadConfig(envFunc(decodeOnlyEnv())); err != nil {
		t.Errorf("local, decode-only: %v, want it to load", err)
	}

	env := decodeOnlyEnv()
	env["REWARDS_ENVIRONMENT"] = "qa"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_ENVIRONMENT must be one of") || strings.Contains(err.Error(), refused) {
		t.Errorf("unknown environment, decode-only: err = %v, want only the environment error", err)
	}
}

// Production with email on needs REWARDS_PEOPLE_OPS_EMAIL: without it no email reaches People Operations and emails
// name no contact. Production without email, and every other environment, loads without it (startup warns). A set
// but malformed address is reported once, by its own error. No error echoes an address.
func TestConfigProductionNeedsPeopleOpsEmail(t *testing.T) {
	const refused = "REWARDS_ENVIRONMENT=production sends email (EMAIL_BASE_URL is set) but REWARDS_PEOPLE_OPS_EMAIL is not"
	env := emailEnv()
	env["REWARDS_ENVIRONMENT"] = "production"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), refused) || strings.Contains(err.Error(), "@") {
		t.Errorf("production, email, no People Operations address: err = %v, want %q", err, refused)
	}
	env["REWARDS_PEOPLE_OPS_EMAIL"] = "  "
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("production, email, blank People Operations address: err = %v, want %q", err, refused)
	}
	env["REWARDS_PEOPLE_OPS_EMAIL"] = "people ops"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_PEOPLE_OPS_EMAIL must be one plain ASCII email address") || strings.Contains(err.Error(), refused) {
		t.Errorf("production, email, malformed People Operations address: err = %v, want only the address error", err)
	}
	env["REWARDS_PEOPLE_OPS_EMAIL"] = "people-ops@example.com"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Errorf("production, email, People Operations address: %v, want it to load", err)
	}

	env = baseEnv()
	env["REWARDS_ENVIRONMENT"] = "production"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Errorf("production, no email, no People Operations address: %v, want it to load", err)
	}
	for _, environment := range []string{"local", "dev", "stage"} {
		env = emailEnv()
		env["REWARDS_ENVIRONMENT"] = environment
		env["EMAIL_DEBUG_RECIPIENTS"] = "qa@example.com"
		if _, err := loadConfig(envFunc(env)); err != nil {
			t.Errorf("%s, email, no People Operations address: %v, want it to load", environment, err)
		}
	}
}

// productionHostsEnv is baseEnv in the given environment with every upstream set, the email service and the evidence
// storage included, and REWARDS_PRODUCTION_HOSTS listing hosts none of them is on. Production gets the People
// Operations address its email needs, and the others the debug list.
func productionHostsEnv(environment string) map[string]string {
	env := emailEnv()
	env["REWARDS_ENVIRONMENT"] = environment
	if environment == "production" {
		env["REWARDS_PEOPLE_OPS_EMAIL"] = "people-ops@example.com"
	} else {
		env["EMAIL_DEBUG_RECIPIENTS"] = "qa@example.com"
	}
	env["HR_ENTITY_TOKEN_URL"] = "https://hr-idp.example/token"
	env["EVIDENCE_ACCOUNT_URL"] = "https://evidence.example.com"
	env["REWARDS_PRODUCTION_HOSTS"] = "ts.prod.example, hr.prod.example,idp.prod.example, hr-idp.prod.example, email.prod.example, evidence.prod.example, db.prod.example, fd00::5"
	return env
}

// Outside production an upstream on a host listed in REWARDS_PRODUCTION_HOSTS stops startup, for every kind of
// upstream URL: the error names the variable and the setting, and prints neither the URL nor the host. The match is
// on the host alone (no port), case-insensitive and exact: a subdomain or a longer name is not a hit.
func TestConfigProductionHostHit(t *testing.T) {
	hits := map[string]string{
		"TRANSACTION_SERVICE_BASE_URL": "https://ts.prod.example",
		"HR_ENTITY_BASE_URL":           "https://HR.Prod.Example/graphql",
		"OAUTH2_TOKEN_URL":             "https://idp.prod.example:8443/oauth2/token",
		"HR_ENTITY_TOKEN_URL":          "https://hr-idp.prod.example/token",
		"EMAIL_BASE_URL":               "https://email.prod.example/",
		"EVIDENCE_ACCOUNT_URL":         "https://evidence.prod.example",
	}
	for _, environment := range []string{"local", "dev", "stage"} {
		if _, err := loadConfig(envFunc(productionHostsEnv(environment))); err != nil {
			t.Fatalf("%s with no upstream on a production host: %v", environment, err)
		}
		for name, url := range hits {
			env := productionHostsEnv(environment)
			env[name] = url
			_, err := loadConfig(envFunc(env))
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "REWARDS_PRODUCTION_HOSTS") {
				t.Errorf("%s, %s on a production host: err = %v, want %s and REWARDS_PRODUCTION_HOSTS named", environment, name, err, name)
				continue
			}
			if strings.Contains(strings.ToLower(err.Error()), "prod.example") {
				t.Errorf("%s, %s: the error prints the URL or the host: %v", environment, name, err)
			}
			if strings.Count(err.Error(), "REWARDS_PRODUCTION_HOSTS") != 1 {
				t.Errorf("%s, %s: want one hit, got %v", environment, name, err)
			}
		}
	}

	// HR's token endpoint defaults to OAUTH2_TOKEN_URL: a hit on that one URL is named once, by the variable that was set.
	env := productionHostsEnv("stage")
	delete(env, "HR_ENTITY_TOKEN_URL")
	env["OAUTH2_TOKEN_URL"] = "https://idp.prod.example/token"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "OAUTH2_TOKEN_URL") || strings.Contains(err.Error(), "HR_ENTITY_TOKEN_URL") {
		t.Errorf("a shared token endpoint on a production host: err = %v, want OAUTH2_TOKEN_URL named, and not HR_ENTITY_TOKEN_URL", err)
	}

	// Every hit is named at once.
	env = productionHostsEnv("dev")
	env["TRANSACTION_SERVICE_BASE_URL"], env["EMAIL_BASE_URL"] = hits["TRANSACTION_SERVICE_BASE_URL"], hits["EMAIL_BASE_URL"]
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "TRANSACTION_SERVICE_BASE_URL") || !strings.Contains(err.Error(), "EMAIL_BASE_URL") {
		t.Errorf("two hits: err = %v, want both named", err)
	}

	// Exact host match only: a subdomain, a longer name or a name that merely contains the host is no hit.
	for _, near := range []string{"https://api.ts.prod.example", "https://ts.prod.example.other", "https://xts.prod.example", "https://prod.example"} {
		env := productionHostsEnv("stage")
		env["TRANSACTION_SERVICE_BASE_URL"] = near
		if _, err := loadConfig(envFunc(env)); err != nil {
			t.Errorf("%s: %v, want no hit", near, err)
		}
	}
}

// The database joins the production-host check outside production, by the host of DB_HOST or of DATABASE_URL's
// address: the same comparison (host only, case-insensitive, exact), an error naming the variable and never the DSN
// or its password. A Unix socket has no host and is no hit. Production ignores the list for the database too.
func TestConfigProductionHostDatabase(t *testing.T) {
	type dbCase struct {
		name    string
		set     map[string]string // DATABASE_URL set means DB_HOST is removed
		hitName string            // "" = loads
	}
	cases := []dbCase{
		{"DB_HOST on a production host", map[string]string{"DB_HOST": "db.prod.example"}, "DB_HOST"},
		{"DB_HOST in capitals", map[string]string{"DB_HOST": "DB.Prod.Example"}, "DB_HOST"},
		{"DB_HOST with its own port", map[string]string{"DB_HOST": "db.prod.example", "DB_PORT": "3307"}, "DB_HOST"},
		{"DB_HOST an IPv6 address", map[string]string{"DB_HOST": "[fd00::5]"}, "DB_HOST"},
		{"DATABASE_URL on a production host", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(db.prod.example:3306)/hris_rewards"}, "DATABASE_URL"},
		{"DATABASE_URL in capitals, no port", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(DB.PROD.EXAMPLE)/hris_rewards"}, "DATABASE_URL"},
		{"DB_HOST a subdomain", map[string]string{"DB_HOST": "replica.db.prod.example"}, ""},
		{"DB_HOST a longer name", map[string]string{"DB_HOST": "db.prod.example.other"}, ""},
		{"DATABASE_URL elsewhere", map[string]string{"DATABASE_URL": "app:s3cret-pw@tcp(db.stage.example:3306)/hris_rewards"}, ""},
		{"DATABASE_URL a Unix socket", map[string]string{"DATABASE_URL": "app:s3cret-pw@unix(/var/run/mysqld/mysqld.sock)/hris_rewards"}, ""},
	}
	apply := func(env map[string]string, tc dbCase) {
		if _, ok := tc.set["DATABASE_URL"]; ok {
			delete(env, "DB_HOST")
		}
		for k, v := range tc.set {
			env[k] = v
		}
	}
	for _, environment := range []string{"local", "dev", "stage"} {
		for _, tc := range cases {
			env := productionHostsEnv(environment)
			apply(env, tc)
			_, err := loadConfig(envFunc(env))
			if tc.hitName == "" {
				if err != nil {
					t.Errorf("%s, %s: %v, want no hit", environment, tc.name, err)
				}
				continue
			}
			if err == nil || !strings.Contains(err.Error(), tc.hitName+" points at a production host") || !strings.Contains(err.Error(), "REWARDS_PRODUCTION_HOSTS") {
				t.Errorf("%s, %s: err = %v, want %s named as a production host", environment, tc.name, err, tc.hitName)
				continue
			}
			for _, leak := range []string{"prod.example", "PROD.EXAMPLE", "fd00", "s3cret", "app:", "@tcp", "hris_rewards"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%s, %s: the error prints %q: %v", environment, tc.name, leak, err)
				}
			}
			if strings.Count(err.Error(), "REWARDS_PRODUCTION_HOSTS") != 1 {
				t.Errorf("%s, %s: want one hit, got %v", environment, tc.name, err)
			}
		}
	}

	// Production ignores the list for the database as for the upstreams: its own database loads, by either setting.
	for _, tc := range cases {
		env := productionHostsEnv("production")
		apply(env, tc)
		if cfg, err := loadConfig(envFunc(env)); err != nil || cfg.ProductionHosts != nil {
			t.Errorf("production, %s: %v, %v; want it to load, the list ignored", tc.name, cfg, err)
		}
	}

	// The database is not an upstream: the decode-only loopback rule still allows a remote one (a local run on Stage
	// data), and only the production-host check refuses a production one.
	env := decodeOnlyEnv()
	env["DB_HOST"] = "db.stage.example"
	env["REWARDS_PRODUCTION_HOSTS"] = "db.prod.example"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Errorf("decode-only with a remote database not on the list: %v, want it to load", err)
	}
	env["DB_HOST"] = "db.prod.example"
	if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "DB_HOST points at a production host") || strings.Contains(err.Error(), "AUTH_TOKEN_VALIDATOR_ENABLED") {
		t.Errorf("decode-only on the production database: err = %v, want only the production-host hit", err)
	}
}

// REWARDS_PRODUCTION_HOSTS outside production: comma-separated host names, lower-cased, repeats dropped. A scheme, a
// port, a path or a value with no host stops startup, naming the setting and the item's position. In production the
// setting is ignored: an upstream on a listed host loads, a malformed list loads, and nothing is kept.
func TestConfigProductionHostsSetting(t *testing.T) {
	env := productionHostsEnv("stage")
	env["REWARDS_PRODUCTION_HOSTS"] = " TS.Prod.Example , hr.prod.example,,ts.prod.example, 10.1.2.3, fd00::1"
	cfg, err := loadConfig(envFunc(env))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ts.prod.example", "hr.prod.example", "10.1.2.3", "fd00::1"}; !reflect.DeepEqual(cfg.ProductionHosts, want) {
		t.Errorf("hosts = %q, want %q", cfg.ProductionHosts, want)
	}
	env["REWARDS_PRODUCTION_HOSTS"] = ""
	if cfg, err := loadConfig(envFunc(env)); err != nil || cfg.ProductionHosts != nil {
		t.Errorf("unset: %v, %v; want no hosts and no error", cfg, err)
	}

	for _, bad := range []string{
		"https://ts.prod.example", "ts.prod.example:443", "ts.prod.example/path", "user@ts.prod.example", "ts prod.example",
		"[fd00::1]", ".prod.example", "ts..prod.example", "ts.prod.example.", "ts.prod.example,ts.prod.example:443", ",", " , ,",
	} {
		env := productionHostsEnv("dev")
		env["REWARDS_PRODUCTION_HOSTS"] = bad
		if _, err := loadConfig(envFunc(env)); err == nil || !strings.Contains(err.Error(), "REWARDS_PRODUCTION_HOSTS") {
			t.Errorf("%q: err = %v, want REWARDS_PRODUCTION_HOSTS refused", bad, err)
		}
	}

	env = productionHostsEnv("production")
	env["TRANSACTION_SERVICE_BASE_URL"] = "https://ts.prod.example"
	env["HR_ENTITY_BASE_URL"] = "https://hr.prod.example/graphql"
	env["EMAIL_BASE_URL"] = "https://email.prod.example"
	cfg, err = loadConfig(envFunc(env))
	if err != nil || cfg.ProductionHosts != nil {
		t.Errorf("production with its own hosts listed: %v, %v; want it to load, the list ignored", cfg, err)
	}
	env["REWARDS_PRODUCTION_HOSTS"] = "https://ts.prod.example:443"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Errorf("production with a malformed list: %v, want it ignored", err)
	}
}
