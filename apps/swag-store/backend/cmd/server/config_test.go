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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func baseEnv() map[string]string {
	return map[string]string{
		"AUTH_JWKS_ENDPOINT":            "https://idp.example/jwks",
		"AUTH_ISSUER":                   "https://idp.example",
		"AUTH_AUDIENCE":                 "swag-store, other",
		"DB_HOST":                       "db.example",
		"DB_USER":                       "swag",
		"DB_PASSWORD":                   "pw",
		"DB_NAME":                       "hris_swag_store",
		"OAUTH2_CLIENT_ID":              "cid",
		"OAUTH2_CLIENT_SECRET":          "secret",
		"OAUTH2_TOKEN_URL":              "https://idp.example/token",
		"TRANSACTION_SERVICE_BASE_URL":  "https://ts.example",
		"HR_ENTITY_BASE_URL":            "https://hr.example/graphql",
		"STORE_TREASURY_WALLET_ADDRESS": "0xtreasury",
		"STORE_CONTACT_EMAIL":           "swag@example.com",
		"STORE_WEB_URL":                 "https://one.example",
	}
}

// envFunc looks a variable up in m, as os.LookupEnv does in the environment: a key in m is set, even to "".
func envFunc(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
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
	if strings.Join(cfg.Auth.Audiences, "|") != "swag-store|other" {
		t.Fatalf("audiences = %v", cfg.Auth.Audiences)
	}
	if strings.Join(cfg.Access.AllowedEmailDomains, ",") != "wso2.com" {
		t.Fatalf("domains = %v", cfg.Access.AllowedEmailDomains)
	}
	if len(cfg.Access.CatalogManagerGroups) != 0 || len(cfg.Access.FulfilmentOpsGroups) != 0 {
		t.Fatalf("role groups must default to none: %+v", cfg.Access)
	}
	if !cfg.JobsEnabled || cfg.HRCacheTTL != time.Hour || cfg.LowStockThreshold != 5 ||
		cfg.PickupReminderDays != 7 || cfg.UncollectedFlagDays != 30 || cfg.Timezone.String() != "Asia/Colombo" {
		t.Fatalf("store defaults: %+v", cfg)
	}
	if cfg.HR.TokenURL != cfg.OAuth2TokenURL || cfg.HR.ClientID != "cid" {
		t.Fatalf("HR must default to the shared app: %+v", cfg.HR)
	}
	if mc, err := mysql.ParseDSN(cfg.DatabaseDSN); err != nil || mc.Loc != time.UTC {
		t.Fatalf("DSN location: %v %v", err, mc)
	}
	for _, want := range []string{"parseTime=true", "time_zone", "transaction_isolation", "sql_mode", "tls=true", "db.example:3306", "hris_swag_store"} {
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
		"STORE_TREASURY_WALLET_ADDRESS", "STORE_CONTACT_EMAIL", "STORE_WEB_URL", "DB_HOST"} {
		if !strings.Contains(err.Error(), v) {
			t.Errorf("error does not name %s: %v", v, err)
		}
	}
}

func TestLoadConfigRejectsMalformed(t *testing.T) {
	cases := map[string]map[string]string{
		"bad port":         {"PORT": "80a"},
		"bad duration":     {"REST_READ_TIMEOUT": "fast"},
		"bad threshold":    {"LOW_STOCK_THRESHOLD": "-1"},
		"bad tz":           {"STORE_TIMEZONE": "Mars/Base"},
		"http upstream":    {"TRANSACTION_SERVICE_BASE_URL": "http://ts.example"},
		"http token url":   {"OAUTH2_TOKEN_URL": "http://idp.example/token"},
		"http jwks":        {"AUTH_JWKS_ENDPOINT": "http://idp.example/jwks"},
		"email no from":    {"EMAIL_BASE_URL": "https://mail.example"},
		"validator off":    {"AUTH_TOKEN_VALIDATOR_ENABLED": "false"},
		"bad bool":         {"AUTH_TOKEN_VALIDATOR_ENABLED": "nope"},
		"bad database url": {"DATABASE_URL": "::::"},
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

func TestValidatorOffAllowedOnlyWithLoopbackUpstreams(t *testing.T) {
	env := baseEnv()
	env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
	env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
	env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
	env["EMAIL_BASE_URL"] = "http://localhost:8081"
	env["EMAIL_FROM_ADDRESS"] = "noreply@example.com"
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

func TestValidatorOffChecksPhotoStorage(t *testing.T) {
	local := func() map[string]string {
		env := baseEnv()
		env["AUTH_TOKEN_VALIDATOR_ENABLED"] = "false"
		env["TRANSACTION_SERVICE_BASE_URL"] = "http://localhost:8081"
		env["HR_ENTITY_BASE_URL"] = "http://127.0.0.1:8081/graphql"
		env["OAUTH2_TOKEN_URL"] = "http://localhost:8081/token"
		return env
	}

	env := local()
	env["ASSETS_ACCOUNT_URL"] = "http://127.0.0.1:10000/devstoreaccount1"
	env["ASSETS_ACCOUNT_KEY"] = "a2V5"
	if _, err := loadConfig(envFunc(env)); err != nil {
		t.Fatalf("local emulator refused: %v", err)
	}

	for name, tc := range map[string]struct{ url, key, want string }{
		"remote account":         {"https://swagstore.blob.core.windows.net", "", "ASSETS_ACCOUNT_URL"},
		"loopback without a key": {"https://127.0.0.1:10000", "", "Entra ID"},
	} {
		env := local()
		env["ASSETS_ACCOUNT_URL"] = tc.url
		if tc.key != "" {
			env["ASSETS_ACCOUNT_KEY"] = tc.key
		}
		_, err := loadConfig(envFunc(env))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to name %s", name, err, tc.want)
		}
	}
}

func TestDatabaseURLWins(t *testing.T) {
	env := baseEnv()
	delete(env, "DB_HOST")
	env["DATABASE_URL"] = "app:pw@tcp(127.0.0.1:3306)/swag_dev"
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

// EMAIL_DEBUG_RECIPIENTS is the switch of debug mail mode. Unset is production: no list, every email goes to its real
// recipients. Set, it must list at least one address and nothing else: a value that is empty or only spaces and
// commas would turn the switch off and send to real people, and a bad entry would be dropped without a word, so both
// stop the start, with an error that names the variable but not the entry (it may be an address). This holds whether
// email is configured or not.
func TestLoadConfigEmailDebugRecipients(t *testing.T) {
	for name, tc := range map[string]struct {
		value    *string // nil: unset
		emailOn  bool
		want     []string
		errParts []string // the error must hold each; none: no error
	}{
		"unset":                       {nil, true, nil, nil},
		"unset, email off":            {nil, false, nil, nil},
		"empty":                       {ptr(""), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS is set but lists no address"}},
		"empty, email off":            {ptr(""), false, nil, []string{"EMAIL_DEBUG_RECIPIENTS is set but lists no address"}},
		"spaces":                      {ptr("   "), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS is set but lists no address"}},
		"spaces and commas":           {ptr(" , "), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS is set but lists no address"}},
		"commas":                      {ptr(",,,"), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS is set but lists no address"}},
		"not an address":              {ptr("nobody-SECRET"), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS: entry 1 of 1 is not an email address"}},
		"a bad entry among good ones": {ptr("dev1@example.com, dev2@, dev3@example.com"), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS: entry 2 of 3 is not an email address"}},
		"a display name":              {ptr("Dev <dev@example.com>"), true, nil, []string{"EMAIL_DEBUG_RECIPIENTS: entry 1 of 1"}},
		"two bad entries":             {ptr("@example.com,dev@example.com,x"), true, nil, []string{"entry 1 of 3", "entry 3 of 3"}},
		"one address":                 {ptr("dev@example.com"), true, []string{"dev@example.com"}, nil},
		"addresses, spaces, a blank":  {ptr(" dev1@example.com, ,dev2@example.com ,"), true, []string{"dev1@example.com", "dev2@example.com"}, nil},
		"addresses, email off":        {ptr("dev@example.com"), false, []string{"dev@example.com"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			if tc.emailOn {
				env["EMAIL_BASE_URL"] = "https://mail.example"
				env["EMAIL_FROM_ADDRESS"] = "noreply@example.com"
			}
			if tc.value != nil {
				env["EMAIL_DEBUG_RECIPIENTS"] = *tc.value
			}
			cfg, err := loadConfig(envFunc(env))
			if len(tc.errParts) == 0 {
				if err != nil {
					t.Fatalf("loadConfig = %v, want it to load", err)
				}
				if !slices.Equal(cfg.EmailDebug, tc.want) {
					t.Fatalf("EmailDebug = %q, want %q", cfg.EmailDebug, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("loaded with EMAIL_DEBUG_RECIPIENTS=%q, want the start stopped", *tc.value)
			}
			for _, part := range tc.errParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error = %q, want it to hold %q", err, part)
				}
			}
			for _, leak := range []string{"SECRET", "dev2@", "dev@example.com", "@example.com"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error = %q, want it to name the variable, never its entries", err)
				}
			}
		})
	}
}

func ptr(s string) *string { return &s }

// "Set" is present in the environment, so an empty EMAIL_DEBUG_RECIPIENTS= line in .env sets the variable (loadDotEnv
// sets what the environment does not already hold) and stops the start, while a line that is commented out leaves it
// unset (production).
func TestLoadDotEnvEmptyDebugRecipientsIsSet(t *testing.T) {
	const key = "EMAIL_DEBUG_RECIPIENTS"
	lookup := func(k string) (string, bool) { // the base settings, and the variable as the environment holds it
		if k == key {
			return os.LookupEnv(k)
		}
		return envFunc(baseEnv())(k)
	}
	for name, tc := range map[string]struct {
		line    string
		stopped bool
	}{
		"an empty line":       {key + "=\n", true},
		"an empty quoted one": {key + "=\"\"\n", true},
		"commented out":       {"# " + key + "=\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(key, "") // restores the variable after the test
			os.Unsetenv(key)
			path := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(path, []byte(tc.line), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := loadDotEnv(path); err != nil {
				t.Fatal(err)
			}
			_, err := loadConfig(lookup)
			if stopped := err != nil && strings.Contains(err.Error(), key); stopped != tc.stopped {
				t.Fatalf(".env %q: loadConfig = %v, want the start stopped: %v", tc.line, err, tc.stopped)
			}
		})
	}
}

// With email configured and EMAIL_DEBUG_RECIPIENTS unset, emails go to their real recipients: that is production, and
// the start says so once, as a WARN. Debug mode, or no email at all, logs nothing.
func TestWarnLiveEmail(t *testing.T) {
	for name, tc := range map[string]struct {
		baseURL string
		debug   []string
		warns   bool
	}{
		"live":       {"https://mail.example", nil, true},
		"debug mode": {"https://mail.example", []string{"dev@example.com"}, false},
		"no email":   {"", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			cfg := &Config{Email: upstreamConfig{BaseURL: tc.baseURL}, EmailDebug: tc.debug}
			warnLiveEmail(cfg)
			got := buf.String()
			if !tc.warns {
				if got != "" {
					t.Fatalf("log = %q, want nothing", got)
				}
				return
			}
			if strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") ||
				!strings.Contains(got, "EMAIL_DEBUG_RECIPIENTS is unset: emails go to their real recipients") {
				t.Fatalf("log = %q, want one WARN that emails go to their real recipients", got)
			}
		})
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
	content := "# comment\nSWAG_TEST_A=from-file\nSWAG_TEST_B = \"quoted\"\nexport SWAG_TEST_C=c\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWAG_TEST_A", "from-env")
	os.Unsetenv("SWAG_TEST_B")
	os.Unsetenv("SWAG_TEST_C")
	defer os.Unsetenv("SWAG_TEST_B")
	defer os.Unsetenv("SWAG_TEST_C")

	if err := loadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SWAG_TEST_A") != "from-env" || os.Getenv("SWAG_TEST_B") != "quoted" || os.Getenv("SWAG_TEST_C") != "c" {
		t.Fatalf("A=%q B=%q C=%q", os.Getenv("SWAG_TEST_A"), os.Getenv("SWAG_TEST_B"), os.Getenv("SWAG_TEST_C"))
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
			key := "SWAG_TEST_QUOTE_" + string(rune('A'+i))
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

func TestAssetsConfigChecks(t *testing.T) {
	const azure = "https://acc.blob.core.windows.net"
	bad := map[string]map[string]string{
		"ASSETS_ACCOUNT_URL query":       {"ASSETS_ACCOUNT_URL": azure + "?x=1"},
		"ASSETS_ACCOUNT_URL path":        {"ASSETS_ACCOUNT_URL": azure + "/acc"},
		"ASSETS_ACCOUNT_URL http":        {"ASSETS_ACCOUNT_URL": "http://acc.blob.core.windows.net"},
		"ASSETS_CONTAINER":               {"ASSETS_ACCOUNT_URL": azure, "ASSETS_CONTAINER": "Swag--Assets"},
		"ASSETS_CONTAINER short":         {"ASSETS_ACCOUNT_URL": azure, "ASSETS_CONTAINER": "ab"},
		"ASSETS_ACCOUNT_KEY":             {"ASSETS_ACCOUNT_URL": azure, "ASSETS_ACCOUNT_KEY": "a2V5"},
		"ASSETS_ACCOUNT_KEY loopback":    {"ASSETS_ACCOUNT_URL": "http://127.0.0.1:10000/devstoreaccount1"},
		"AZURE_CLIENT_SECRET":            {"ASSETS_ACCOUNT_URL": azure, "AZURE_CLIENT_SECRET": "s"},
		"ASSETS_MAX_UPLOAD_BYTES":        {"ASSETS_MAX_UPLOAD_BYTES": "0"},
		"ASSETS_CONTAINER trailing dash": {"ASSETS_ACCOUNT_URL": azure, "ASSETS_CONTAINER": "photos-"},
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
	if cfg.Assets.AccountURL != "" || cfg.Assets.Container != "swag-store-assets" || cfg.MaxUploadBytes != 5242880 {
		t.Fatalf("defaults = %+v, %d", cfg.Assets, cfg.MaxUploadBytes)
	}

	for name, extra := range map[string]map[string]string{
		"emulator":         {"ASSETS_ACCOUNT_URL": "http://127.0.0.1:10000/devstoreaccount1", "ASSETS_ACCOUNT_KEY": "a2V5"},
		"app registration": {"ASSETS_ACCOUNT_URL": azure, "AZURE_TENANT_ID": "t", "AZURE_CLIENT_ID": "c", "AZURE_CLIENT_SECRET": "s"},
		"managed identity": {"ASSETS_ACCOUNT_URL": azure + "/"},
		"user-assigned":    {"ASSETS_ACCOUNT_URL": azure, "AZURE_CLIENT_ID": "c", "ASSETS_CONTAINER": "photos-2"},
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
		if cfg.Assets.AccountURL == "" || cfg.Assets.Timeout != cfg.UpstreamTimeout {
			t.Errorf("%s: assets = %+v", name, cfg.Assets)
		}
	}
}
