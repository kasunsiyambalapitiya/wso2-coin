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
	"log/slog"
	"net/url"
)

// warnDecodeOnly says at startup that tokens are decoded without a signature check, and, when the database is not
// on this machine, that a hand-made token can then act on that database's data: the server listens on 127.0.0.1
// only (ListenHost), so only someone on this machine can send one. A remote database is allowed in this mode for
// a run that debugs against Stage data (security review TM-6), over TLS, as DB_TLS=false is refused for it. It says
// nothing with the validator on.
func warnDecodeOnly(cfg *Config) {
	if cfg.Auth.ValidatorEnabled {
		return
	}
	slog.Warn("AUTH_TOKEN_VALIDATOR_ENABLED=false: tokens are decoded without a signature check (local only); listening on 127.0.0.1 only")
	if !cfg.DB.Loopback {
		slog.Warn("AUTH_TOKEN_VALIDATOR_ENABLED=false with a database that is not on this machine: any token made on this machine can read and change its data", "dbHost", cfg.DB.Host)
	}
}

// warnNoProductionHosts says at startup, outside production, that REWARDS_PRODUCTION_HOSTS is unset: nothing then
// checks that the upstreams and the database are not production's, so a component given a production URL or database
// by mistake uses it (and can pay real coins, email real employees or change production's data). Production ignores the setting, and a list turns the check on, so
// both say nothing. It does not stop startup.
func warnNoProductionHosts(cfg *Config) {
	if cfg.Environment == envProduction || len(cfg.ProductionHosts) > 0 {
		return
	}
	slog.Warn("REWARDS_PRODUCTION_HOSTS is not set: the upstreams and the database cannot be checked against production's hosts", "environment", cfg.Environment)
}

// logSecuritySettings writes one INFO line, security_settings, with the settings that decide who may call the
// service and where its data goes, so a value that differs between environments (a debug redirect that is off, a
// database reached without TLS, another environment's wallet) shows in the log (security review TM-7, TM-12). It
// starts with the environment (REWARDS_ENVIRONMENT) and whether the production-host check is on, with the number of
// hosts it checks against, not the hosts. It holds no secret, no person's address and no wallet address: hosts, ids,
// group names, counts (the abuse limits among them: how many waiting claims one person may have and how many reads a
// minute), and the last four characters of the treasury wallet. It also warns when DB_TLS=false cleared a tls= that
// DATABASE_URL asked for, which can only be for a database on this machine: loadConfig refuses DB_TLS=false for any
// other.
func logSecuritySettings(cfg *Config) {
	listen := cfg.ListenHost
	if listen == "" {
		listen = "all"
	}
	attrs := []any{
		"environment", cfg.Environment,
		"productionHostCheck", len(cfg.ProductionHosts) > 0,
		"productionHostCount", len(cfg.ProductionHosts),
		"listenHost", listen,
		"tokenValidator", cfg.Auth.ValidatorEnabled,
		"issuer", cfg.Auth.Issuer,
		"audiences", cfg.Auth.Audiences,
		"jwksHost", hostOf(cfg.JWKSEndpoint),
		"allowedDomains", cfg.Access.AllowedDomains,
		"peopleOpsGroups", cfg.Access.PeopleOpsGroups,
		"catalogManagerGroups", cfg.Access.CatalogManagerGroups,
		"houseGroups", cfg.Access.HouseGroups,
		"dbHost", cfg.DB.Host,
		"dbName", cfg.DB.Name,
		"dbTLS", cfg.DB.TLS,
		"oauth2ClientId", cfg.TransactionService.ClientID,
		"oauth2TokenHost", hostOf(cfg.OAuth2TokenURL),
		"transactionServiceHost", hostOf(cfg.TransactionService.BaseURL),
		"hrHost", hostOf(cfg.HR.BaseURL),
		"treasuryWalletEnding", lastFour(cfg.TreasuryWallet),
		"jobs", cfg.JobsEnabled,
		"email", cfg.Email.BaseURL != "",
		"emailHost", hostOf(cfg.Email.BaseURL),
		"emailRedirectRecipients", len(cfg.EmailDebug),
		"evidence", cfg.Evidence.AccountURL != "",
		"evidenceHost", hostOf(cfg.Evidence.AccountURL),
		"evidenceContainer", cfg.Evidence.Container,
		"evidenceRetentionDays", cfg.Evidence.RetentionDays,
		"webHost", hostOf(cfg.WebURL),
		"claimWindowDays", cfg.ClaimWindowDays,
		"maxWaitingClaims", cfg.MaxWaitingClaims,
		"readsPerMinute", cfg.ReadsPerMinute,
	}
	if cfg.HR.ClientID != cfg.TransactionService.ClientID {
		attrs = append(attrs, "hrClientId", cfg.HR.ClientID)
	}
	if cfg.HR.TokenURL != cfg.OAuth2TokenURL {
		attrs = append(attrs, "hrTokenHost", hostOf(cfg.HR.TokenURL))
	}
	slog.Info("security_settings", attrs...)
	if cfg.DB.TLSOverridden {
		slog.Warn("DB_TLS=false overrides the tls= setting in DATABASE_URL: the database connection is not encrypted", "dbHost", cfg.DB.Host)
	}
}

// hostOf is the host (and port) of a URL, and "" for an empty or unparsable one.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// lastFour is the last four characters of s, enough to tell two wallets apart in a log without naming either.
func lastFour(s string) string {
	if len(s) <= 4 {
		return ""
	}
	return s[len(s)-4:]
}
